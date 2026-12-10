/**
 * HTTP front end of the fake Linear API.
 *
 * Requests are validated against Linear's published schema and executed
 * against the in-memory store. The request log records operation types and
 * root fields: the public API surface, not the client's operation names.
 * Fault rules let a case break the transport around a matching request.
 */
import {
  buildSchema,
  execute,
  type FragmentDefinitionNode,
  getDirectiveValues,
  getVariableValues,
  type GraphQLError,
  GraphQLIncludeDirective,
  type GraphQLSchema,
  GraphQLSkipDirective,
  Kind,
  type OperationDefinitionNode,
  parse,
  type SelectionNode,
  type SelectionSetNode,
  validate,
  type VariableValues,
  visit,
} from "graphql"
import { createHash } from "node:crypto"
import { readFileSync } from "node:fs"
import {
  createServer,
  type IncomingMessage,
  type Server,
  type ServerResponse,
} from "node:http"
import type { AddressInfo } from "node:net"
import { type Context, fieldResolver, typeResolver } from "./resolve.ts"
import { rootValue } from "./root.ts"
import { LinearError } from "./errors.ts"
import type { Seed, Store } from "./store.ts"

export const API_KEY = "lin_api_conformance"
export const BEARER_TOKEN = "lin_oauth_conformance"
export const OAUTH_CLIENT_ID = "fake-client-id"
export const OAUTH_CLIENT_SECRET = "fake-client-secret"

let schemaCache: GraphQLSchema | undefined
export function linearSchema(): GraphQLSchema {
  schemaCache ??= buildSchema(
    readFileSync(
      new URL("../../graphql/schema.graphql", import.meta.url),
      "utf8",
    ),
  )
  return schemaCache
}

export interface LoggedRequest {
  operation: "query" | "mutation" | "invalid" | "oauth"
  path: string
  fields: string[]
  selected: string[]
  variables: Record<string, unknown>
  authScheme: "api_key" | "bearer" | "none"
  status: number
}

export interface OAuthSummary {
  issued: number
  revoked: number
  active: number
}

/**
 * A transport fault applied to the nth request matching `on`
 * (`query`, `mutation`, `mutation:issueUpdate`, ...).
 */
export interface FaultRule {
  on: string
  /** Also require the document to select a field with this name anywhere. */
  selects?: string
  /** Count only requests after the step's first mutation. */
  after?: "mutation"
  nth?: number
  times?: number
  /**
   * `status` returns `status`/`body` without executing.
   * `partial` executes and merges `errors` into the GraphQL response (for
   *   example complexity errors alongside partial `data`).
   * `drop-before` closes the connection without executing.
   * `drop-after` executes, then closes the connection without a response.
   * `stall` executes, sends headers and part of the body, then stalls.
   * `stale` answers from the data as it was before the latest mutation, like
   * a read replica that has not caught up.
   * `patch` applies `seed` to the data, as a concurrent edit, then proceeds.
   * `patch-after` answers the request first, then applies `seed`: an edit
   * made right after the executable read something.
   */
  action:
    | "status"
    | "partial"
    | "drop-before"
    | "drop-after"
    | "stall"
    | "stale"
    | "patch"
    | "patch-after"
  /** Records merged into the data by the `patch` action. */
  seed?: Seed
  /** GraphQL errors appended by the `partial` action. */
  errors?: unknown[]
  /** Optional root response keys nulled out by `partial`. */
  nullFields?: string[]
  status?: number
  body?: unknown
  headers?: Record<string, string>
}

export class FakeLinear {
  readonly requests: LoggedRequest[] = []
  readonly gaps: string[] = []
  #faults: FaultRule[] = []
  #mutatedSinceFaults = false

  /** The current step's fault rules; counting starts over with each set. */
  get faults(): FaultRule[] {
    return this.#faults
  }

  set faults(rules: FaultRule[]) {
    for (const rule of rules) {
      if (rule.action === "stale" && !rule.on.startsWith("query")) {
        throw new Error(`fault: stale applies to queries, not ${rule.on}`)
      }
    }
    this.#faults = rules
    this.#beforeMutation = undefined
    this.#seen.clear()
    this.#mutatedSinceFaults = false
  }
  #attempts = 0
  #seen = new Map<FaultRule, number>()
  /** The data just before the latest mutation, for `stale` reads. */
  #beforeMutation?: Store
  #server?: Server
  #port?: number
  #stalls = new Set<ReadableStreamDefaultController<Uint8Array>>()
  /** Responses withheld by upload stalls, released when the fake stops. */
  #pending = new Set<() => void>()
  #oauthCounter = 0
  #oauthIssued = 0
  #oauthRevoked = 0
  #activeTokens = new Set<string>([BEARER_TOKEN])

  readonly store: Store

  constructor(store: Store) {
    this.store = store
    for (const row of store.all("OAuthToken")) {
      if (typeof row.token === "string" && row.revoked !== true) {
        this.#activeTokens.add(row.token)
      }
    }
  }

  oauthSummary(): OAuthSummary {
    return {
      issued: this.#oauthIssued,
      revoked: this.#oauthRevoked,
      // Exclude the static default BEARER_TOKEN from dynamic issued count.
      active: [...this.#activeTokens].filter((t) => t !== BEARER_TOKEN).length,
    }
  }

  #authorize(header: string | null): "api_key" | "bearer" | null {
    if (header == null || header === "") return null
    if (header === API_KEY) return "api_key"
    if (header.startsWith("Bearer ")) {
      const token = header.slice("Bearer ".length)
      if (this.#activeTokens.has(token)) return "bearer"
    }
    return null
  }

  get endpoint(): string {
    return `http://127.0.0.1:${this.#port}/graphql`
  }

  async start(): Promise<void> {
    const server = createServer((req, res) => {
      // Count on arrival: a client may cancel before sending the body.
      this.#attempts++
      void serve(server, req, res, (request) => this.#handle(request))
    })
    // Never close an idle keep-alive connection on a timer.
    server.keepAliveTimeout = 0
    this.#server = server
    await new Promise<void>((resolve, reject) => {
      server.once("error", reject)
      server.listen(0, "127.0.0.1", () => {
        server.off("error", reject)
        this.#port = (server.address() as AddressInfo).port
        resolve()
      })
    })
  }

  async stop(): Promise<void> {
    for (const release of this.#pending) release()
    for (const controller of this.#stalls) {
      try {
        controller.error(new Error("stopped"))
      } catch { /* already closed */ }
    }
    const server = this.#server
    if (server == null || !server.listening) return
    // Let in-flight responses finish, then close every connection.
    await new Promise<void>((resolve) => {
      server.close(() => resolve())
      server.closeIdleConnections()
    })
  }

  /** Every HTTP request received, including ones rejected before GraphQL. */
  get attempts(): number {
    return this.#attempts
  }

  mutationCounts(since = 0): Record<string, number> {
    const counts: Record<string, number> = {}
    for (const request of this.requests.slice(since)) {
      if (request.operation !== "mutation") continue
      for (const field of request.fields) {
        counts[field] = (counts[field] ?? 0) + 1
      }
    }
    return counts
  }

  snapshot(): Seed {
    return this.store.snapshot()
  }

  #fault(
    operation: string,
    fields: string[],
    selected: Set<string>,
  ): FaultRule | undefined {
    for (const rule of this.#faults) {
      const [kind, field] = rule.on.split(":")
      if (kind !== operation || (field != null && !fields.includes(field))) {
        continue
      }
      if (rule.selects != null && !selected.has(rule.selects)) continue
      if (rule.after === "mutation" && !this.#mutatedSinceFaults) continue
      const seen = (this.#seen.get(rule) ?? 0) + 1
      this.#seen.set(rule, seen)
      const nth = rule.nth ?? 1
      if (seen >= nth && seen < nth + (rule.times ?? 1)) return rule
    }
    return undefined
  }

  async #handle(request: Request): Promise<Response> {
    const url = new URL(request.url)
    if (request.method === "PUT" && url.pathname.startsWith("/upload/")) {
      return await this.#upload(url.pathname.slice("/upload/".length), request)
    }
    if (request.method === "POST" && url.pathname === "/oauth/token") {
      return await this.#oauthToken(request)
    }
    if (request.method === "POST" && url.pathname === "/oauth/revoke") {
      return await this.#oauthRevoke(request)
    }
    if (request.method !== "POST" || url.pathname !== "/graphql") {
      return new Response("Not Found", { status: 404 })
    }
    const rawAuth = request.headers.get("authorization")
    const authScheme = this.#authorize(rawAuth)
    if (authScheme == null) {
      return json(401, {
        errors: [{
          message: "Authentication required, not authenticated",
          extensions: {
            type: "authentication error",
            code: "AUTHENTICATION_ERROR",
            statusCode: 401,
            userError: true,
            userPresentableMessage:
              "You need to authenticate to access this operation.",
          },
        }],
      })
    }
    const body = await request.json() as {
      query: string
      variables?: Record<string, unknown>
      operationName?: string
    }
    const variables = body.variables ?? {}
    const schema = linearSchema()
    let document
    try {
      document = parse(body.query)
    } catch (error) {
      return this.#log(
        "invalid",
        "/graphql",
        [],
        [],
        variables,
        authScheme,
        json(400, {
          errors: [{
            message: (error as Error).message,
            extensions: { code: "GRAPHQL_PARSE_FAILED", type: "graphql error" },
          }],
        }),
      )
    }
    const validation = validate(schema, document)
    if (validation.length > 0) {
      return this.#log(
        "invalid",
        "/graphql",
        [],
        [],
        variables,
        authScheme,
        json(400, {
          errors: validation.map((error) => ({
            message: error.message,
            locations: error.locations,
            extensions: {
              code: "GRAPHQL_VALIDATION_FAILED",
              type: "graphql error",
              userError: true,
            },
          })),
        }),
      )
    }
    const operation = document.definitions.find((
      definition,
    ): definition is OperationDefinitionNode =>
      definition.kind === Kind.OPERATION_DEFINITION &&
      (body.operationName == null ||
        definition.name?.value === body.operationName)
    )
    const kind = operation?.operation === "mutation" ? "mutation" : "query"
    const fragments = new Map(
      document.definitions
        .filter((definition): definition is FragmentDefinitionNode =>
          definition.kind === Kind.FRAGMENT_DEFINITION
        )
        .map((fragment) => [fragment.name.value, fragment]),
    )
    const coerced = operation == null ? undefined : getVariableValues(
      schema,
      operation.variableDefinitions ?? [],
      variables,
    ).variableValues
    const fields = operation == null
      ? []
      : [...rootFields(operation.selectionSet, fragments, coerced).values()]

    const selected = new Set<string>()
    visit(document, {
      Field: (node) => {
        selected.add(node.name.value)
      },
    })
    const selectedList = [...selected].sort()
    const fault = this.#fault(kind, fields, selected)
    if (fault?.action === "status") {
      return this.#log(
        kind,
        "/graphql",
        fields,
        selectedList,
        variables,
        authScheme,
        json(fault.status ?? 500, fault.body ?? {}, fault.headers),
      )
    }
    if (fault?.action === "drop-before") {
      return this.#log(
        kind,
        "/graphql",
        fields,
        selectedList,
        variables,
        authScheme,
        dropped(),
      )
    }
    if (fault?.action === "patch" && fault.seed != null) {
      this.store.patch(fault.seed)
    }

    if (kind === "mutation") {
      // Only stale reads need the data as it was before this write.
      if (this.#faults.some((rule) => rule.action === "stale")) {
        this.#beforeMutation = this.store.clone()
      }
      this.#mutatedSinceFaults = true
    }
    const store = fault?.action === "stale" && this.#beforeMutation != null
      ? this.#beforeMutation
      : this.store
    const ctx: Context = {
      store,
      schema,
      origin: new URL(this.endpoint).origin,
      authHeader: rawAuth ?? undefined,
    }
    const result = await execute({
      schema,
      document,
      variableValues: variables,
      operationName: body.operationName,
      contextValue: ctx,
      rootValue: rootValue(),
      fieldResolver,
      typeResolver,
    })
    const errors = (result as { errors?: readonly GraphQLError[] }).errors ?? []
    for (const error of errors) {
      if (!(error.originalError instanceof LinearError)) {
        this.gaps.push(error.message)
      }
    }
    if (errors.some((error) => !(error.originalError instanceof LinearError))) {
      return this.#log(
        kind,
        "/graphql",
        fields,
        selectedList,
        variables,
        authScheme,
        json(500, {
          errors: errors.map((error) => ({
            message: `fake-linear: ${error.message}`,
          })),
        }),
      )
    }

    if (fault?.action === "drop-after") {
      return this.#log(
        kind,
        "/graphql",
        fields,
        selectedList,
        variables,
        authScheme,
        dropped(),
      )
    }
    if (fault?.action === "patch-after" && fault.seed != null) {
      this.store.patch(fault.seed)
    }
    const formattedErrors: unknown[] = errors.map((error) => ({
      message: error.message,
      path: error.path,
      locations: error.locations,
      extensions: error.extensions,
    }))
    const dataObj = (result as { data?: Record<string, unknown> | null }).data
    if (fault?.action === "partial") {
      if (dataObj != null && Array.isArray(fault.nullFields)) {
        for (const key of fault.nullFields) {
          if (key in dataObj) dataObj[key] = null
        }
      }
      formattedErrors.push(
        ...(fault.errors ?? [{
          message: "Query is too complex to execute.",
          extensions: { code: "RATELIMITED", type: "ratelimited" },
        }]),
      )
    }
    const payload = {
      ...(result as object),
      errors: formattedErrors.length > 0 ? formattedErrors : undefined,
    }
    if (fault?.action === "stall") {
      const text = JSON.stringify(payload)
      const stream = new ReadableStream<Uint8Array>({
        start: (controller) => {
          this.#stalls.add(controller)
          controller.enqueue(new TextEncoder().encode(text.slice(0, 8)))
        },
      })
      return this.#log(
        kind,
        "/graphql",
        fields,
        selectedList,
        variables,
        authScheme,
        streamed(stream, {
          status: 200,
          headers: { "content-type": "application/json" },
        }),
      )
    }
    return this.#log(
      kind,
      "/graphql",
      fields,
      selectedList,
      variables,
      authScheme,
      json(
        fault?.action === "partial" ? (fault.status ?? 200) : 200,
        payload,
        fault?.headers,
      ),
    )
  }

  /**
   * Accept a signed upload once. The executable must send the headers the
   * grant returned; whether it also sent its Linear credential is recorded.
   */
  async #upload(id: string, request: Request): Promise<Response> {
    const upload = this.store.find("Upload", id)
    const body = new Uint8Array(await request.arrayBuffer())
    const fault = this.#fault("upload", [], new Set())
    if (fault?.action === "status") {
      return json(fault.status ?? 500, fault.body ?? {}, fault.headers)
    }
    if (fault?.action === "patch" && fault.seed != null) {
      this.store.patch(fault.seed)
    }
    // A dropped upload response is not modeled; refuse rather than pretend.
    if (fault?.action === "drop-before" || fault?.action === "drop-after") {
      throw new Error(`fake: ${fault.action} is not supported for uploads`)
    }
    if (upload == null || upload.received === true) {
      return new Response("Forbidden", { status: 403 })
    }
    if (request.headers.get("x-fake-upload") !== id) {
      return new Response("Missing signed headers", { status: 403 })
    }
    upload.received = true
    upload.receivedContentType = request.headers.get("content-type")
    upload.receivedSize = body.byteLength
    upload.sentAuthorization = request.headers.has("authorization")
    upload.sha256 = createHash("sha256").update(body).digest("hex")
    upload.text = new TextDecoder("utf-8", { fatal: false }).decode(body)
    if (fault?.action === "patch-after" && fault.seed != null) {
      this.store.patch(fault.seed)
    }
    if (fault?.action === "stall") {
      // The upload is stored, but no response ever arrives.
      await new Promise<void>((resolve) => this.#pending.add(resolve))
      return new Response(null, { status: 504 })
    }
    return new Response(null, { status: 200 })
  }

  async #parseOAuthParams(request: Request): Promise<Record<string, string>> {
    const contentType = request.headers.get("content-type") ?? ""
    const text = await request.text()
    if (contentType.includes("application/json")) {
      const parsed = JSON.parse(text || "{}") as Record<string, unknown>
      return Object.fromEntries(
        Object.entries(parsed).map(([k, v]) => [k, String(v ?? "")]),
      )
    }
    return Object.fromEntries(new URLSearchParams(text).entries())
  }

  async #oauthToken(request: Request): Promise<Response> {
    const params = await this.#parseOAuthParams(request)
    const fault = this.#fault("oauth", ["token"], new Set())
    if (fault?.action === "status") {
      return this.#log(
        "oauth",
        "/oauth/token",
        ["token"],
        [],
        { grant_type: params.grant_type ?? "", scope: params.scope ?? "" },
        "none",
        json(fault.status ?? 500, fault.body ?? {}, fault.headers),
      )
    }
    if (fault?.action === "drop-before") {
      return this.#log(
        "oauth",
        "/oauth/token",
        ["token"],
        [],
        {},
        "none",
        dropped(),
      )
    }
    if (params.grant_type !== "client_credentials") {
      return this.#log(
        "oauth",
        "/oauth/token",
        ["token"],
        [],
        { grant_type: params.grant_type ?? "" },
        "none",
        json(400, { error: "unsupported_grant_type" }),
      )
    }
    const clients = this.store.all("OAuthClient")
    const valid = clients.length > 0
      ? clients.some((c) =>
        c.clientId === params.client_id &&
        c.clientSecret === params.client_secret
      )
      : params.client_id === OAUTH_CLIENT_ID &&
        params.client_secret === OAUTH_CLIENT_SECRET
    if (!valid) {
      return this.#log(
        "oauth",
        "/oauth/token",
        ["token"],
        [],
        { grant_type: params.grant_type },
        "none",
        json(401, { error: "invalid_client" }),
      )
    }
    this.#oauthCounter++
    this.#oauthIssued++
    const token = `lin_oauth_fake_${this.#oauthCounter}`
    this.#activeTokens.add(token)
    if (fault?.action === "drop-after") {
      return this.#log(
        "oauth",
        "/oauth/token",
        ["token"],
        [],
        {},
        "none",
        dropped(),
      )
    }
    return this.#log(
      "oauth",
      "/oauth/token",
      ["token"],
      [],
      { grant_type: params.grant_type, scope: params.scope ?? "read" },
      "none",
      json(200, {
        access_token: token,
        token_type: "Bearer",
        expires_in: 3600,
        scope: params.scope ?? "read",
      }),
    )
  }

  async #oauthRevoke(request: Request): Promise<Response> {
    const params = await this.#parseOAuthParams(request)
    const authHeader = request.headers.get("authorization")
    const token = params.token ||
      (authHeader?.startsWith("Bearer ") ? authHeader.slice(7) : "")
    const fault = this.#fault("oauth", ["revoke"], new Set())
    if (fault?.action === "status") {
      return this.#log(
        "oauth",
        "/oauth/revoke",
        ["revoke"],
        [],
        {},
        authHeader?.startsWith("Bearer ") ? "bearer" : "none",
        json(fault.status ?? 500, fault.body ?? {}, fault.headers),
      )
    }
    if (token !== "" && this.#activeTokens.delete(token)) {
      this.#oauthRevoked++
    }
    return this.#log(
      "oauth",
      "/oauth/revoke",
      ["revoke"],
      [],
      {},
      authHeader?.startsWith("Bearer ") ? "bearer" : "none",
      json(200, { success: true }),
    )
  }

  #log(
    operation: LoggedRequest["operation"],
    path: string,
    fields: string[],
    selected: string[],
    variables: Record<string, unknown>,
    authScheme: LoggedRequest["authScheme"],
    response: Response,
  ): Response {
    this.requests.push({
      operation,
      path,
      fields,
      selected,
      variables,
      authScheme,
      status: response.status,
    })
    return response
  }
}

/** Whether `@skip` and `@include` keep a selection, as execution decides. */
function included(
  selection: SelectionNode,
  variables: VariableValues | undefined,
): boolean {
  // Invalid variables fail the whole operation in execute().
  if (variables == null) return true
  const skip = getDirectiveValues(GraphQLSkipDirective, selection, variables)
  const include = getDirectiveValues(
    GraphQLIncludeDirective,
    selection,
    variables,
  )
  return skip?.if !== true && include?.if !== false
}

/**
 * Root fields that execute, by response key, through inline fragments and
 * fragment spreads. Selections with the same response key execute once.
 */
function rootFields(
  selectionSet: SelectionSetNode,
  fragments: Map<string, FragmentDefinitionNode>,
  variables: VariableValues | undefined,
  fields = new Map<string, string>(),
): Map<string, string> {
  for (const selection of selectionSet.selections) {
    if (!included(selection, variables)) continue
    if (selection.kind === Kind.FIELD) {
      const key = selection.alias?.value ?? selection.name.value
      fields.set(key, selection.name.value)
    } else if (selection.kind === Kind.INLINE_FRAGMENT) {
      rootFields(selection.selectionSet, fragments, variables, fields)
    } else {
      // Validation has already rejected unknown and cyclic fragments.
      const fragment = fragments.get(selection.name.value)
      if (fragment != null) {
        rootFields(fragment.selectionSet, fragments, variables, fields)
      }
    }
  }
  return fields
}

/** Headers arrive, then the connection fails before a complete body. */
function dropped(): Response {
  const stream = new ReadableStream<Uint8Array>({
    start: (controller) => controller.error(new Error("connection dropped")),
  })
  return streamed(stream, {
    status: 200,
    headers: { "content-type": "application/json" },
  })
}

/** Responses sent as they are produced: chunked, headers first. */
const streamedResponses = new WeakSet<Response>()

function streamed(
  stream: ReadableStream<Uint8Array>,
  init: ResponseInit,
): Response {
  const response = new Response(stream, init)
  streamedResponses.add(response)
  return response
}

/**
 * Bridge node:http to the fetch-style handler. On the wire, a complete body goes out with content-length; a streamed body sends its
 * headers at once, then chunks, and an error in the stream cuts the
 * connection. A handler that throws answers 500 with an empty body.
 */
async function serve(
  server: Server,
  req: IncomingMessage,
  res: ServerResponse,
  handle: (request: Request) => Promise<Response>,
): Promise<void> {
  let response: Response
  try {
    const chunks: Buffer[] = []
    for await (const chunk of req) chunks.push(chunk as Buffer)
    const headers = new Headers()
    for (let i = 0; i < req.rawHeaders.length; i += 2) {
      headers.append(req.rawHeaders[i], req.rawHeaders[i + 1])
    }
    const hasBody = req.method !== "GET" && req.method !== "HEAD"
    response = await handle(
      new Request(
        new URL(req.url ?? "/", `http://127.0.0.1:${req.socket.localPort}`),
        {
          method: req.method,
          headers,
          body: hasBody ? Buffer.concat(chunks) : undefined,
        },
      ),
    )
  } catch {
    // Injected connection drops surface here; they are intended.
    if (!res.headersSent) res.writeHead(500, { "content-length": "0" })
    res.end()
    return
  }
  const headers: Record<string, string> = {}
  response.headers.forEach((value, name) => {
    headers[name] = value
  })
  // While stopping, a response that finishes closes its connection.
  if (!server.listening) headers.connection = "close"
  if (response.body == null || !streamedResponses.has(response)) {
    const body = Buffer.from(await response.arrayBuffer())
    headers["content-length"] = String(body.byteLength)
    res.writeHead(response.status, headers)
    res.end(body)
    return
  }
  res.writeHead(response.status, headers)
  res.flushHeaders()
  try {
    for await (const chunk of response.body) {
      await new Promise<void>((resolve, reject) =>
        res.write(chunk, (error) => error == null ? resolve() : reject(error))
      )
    }
    res.end()
  } catch {
    res.socket?.destroy()
  }
}

function json(
  status: number,
  body: unknown,
  headers: Record<string, string> = {},
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json", ...headers },
  })
}
