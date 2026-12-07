import { ClientError, GraphQLClient } from "graphql-request"
import {
  getCliWorkspace,
  getOption,
  loadConfig,
  loadEnvironment,
} from "../config.ts"
import { getCredentialApiKey, getWorkspaces } from "../credentials.ts"
import denoConfig from "../../deno.json" with { type: "json" }
import { AuthError, ValidationError, WriteError } from "./errors.ts"
import {
  abortable,
  deadline,
  graphqlFetch,
  graphQLOperation,
  type RequestDeadline,
  requestTimeoutMs,
} from "./graphql-transport.ts"
import { LINEAR_API_ENDPOINT } from "../const.ts"
import { AsyncLocalStorage } from "node:async_hooks"
import { ClientCredentialsSession } from "./oauth.ts"
import { CommandExit } from "./process-exit.ts"

export { ClientError }

// One invocation resolves its credentials once. A login/config change during
// a long apply must not swap the principal after workspace verification.
interface Invocation {
  active: boolean
  client?: GraphQLClient
  apiKey?: Promise<string | undefined>
  oauth?: ClientCredentialsSession
}

const invocationClient = new AsyncLocalStorage<Invocation>()

export function withGraphQLContext<T>(action: () => Promise<T>): Promise<T> {
  const invocation: Invocation = {
    active: true,
  }
  return invocationClient.run(invocation, async () => {
    try {
      return await action()
    } finally {
      await invocation.oauth?.close()
      // The cache belongs to this awaited invocation. A still-reachable async
      // context must not lend its finished invocation's principal to later work.
      invocation.active = false
      invocation.client = undefined
      invocation.apiKey = undefined
    }
  })
}

function workspaceCredentialNotFound(workspace: string): Error {
  return new AuthError(`Workspace "${workspace}" not found in credentials`, {
    suggestion:
      "Run `linear auth list` to see configured workspaces, or `linear auth login` to add it.",
  })
}

/**
 * Get the resolved API key following the precedence chain:
 * 1. LINEAR_API_KEY env var (conflicts with --workspace)
 * 2. --workspace flag → credentials lookup
 * 3. LINEAR_WORKSPACE or project's workspace config → credentials lookup
 * 4. default workspace from credentials file
 * 5. LINEAR_CLIENT_ID + LINEAR_CLIENT_SECRET
 */
async function resolveApiKey(forDisplay = false): Promise<string | undefined> {
  // Reject obsolete/invalid selected configuration even if an env key exists.
  loadConfig()
  const cliWorkspace = getCliWorkspace()
  const envApiKey = Deno.env.get("LINEAR_API_KEY")

  // Error if both LINEAR_API_KEY and --workspace are set
  if (envApiKey != null && cliWorkspace != null) {
    throw new AuthError(
      "Cannot use --workspace flag when LINEAR_API_KEY environment variable is set. " +
        "Either unset LINEAR_API_KEY or remove the --workspace flag.",
      {
        suggestion:
          "To keep using the environment credential, remove --workspace and run linear auth whoami --json to confirm organization.urlKey before continuing. To use stored workspace credentials instead, unset LINEAR_API_KEY and remove it from any loaded .env, then retain --workspace.",
      },
    )
  }

  if (envApiKey != null) {
    if (envApiKey.trim() === "") throw new AuthError("LINEAR_API_KEY is empty")
    return envApiKey
  }

  if (cliWorkspace != null) {
    if (cliWorkspace === "") {
      throw new ValidationError("--workspace must not be empty")
    }
    const key = await getCredentialApiKey(cliWorkspace)
    if (key) return key
    throw workspaceCredentialNotFound(cliWorkspace)
  }

  const projectWorkspace = getOption("workspace")
  if (projectWorkspace != null) {
    const key = await getCredentialApiKey(projectWorkspace)
    if (key) return key
    throw workspaceCredentialNotFound(projectWorkspace)
  }

  const storedKey = await getCredentialApiKey()
  if (storedKey) return storedKey
  if (getWorkspaces().length > 0) {
    throw new AuthError(
      "No default workspace is selected for saved credentials",
      {
        suggestion:
          "Run `linear auth default <workspace>` or select a saved workspace with --workspace; list them with `linear auth list`.",
      },
    )
  }

  const clientId = Deno.env.get("LINEAR_CLIENT_ID")
  const clientSecret = Deno.env.get("LINEAR_CLIENT_SECRET")
  if (clientId != null || clientSecret != null) {
    if (!clientId?.trim() || !clientSecret?.trim()) {
      throw new AuthError(
        "Set both LINEAR_CLIENT_ID and LINEAR_CLIENT_SECRET to non-empty values",
      )
    }
    if (forDisplay) {
      throw new AuthError("auth key does not expose temporary OAuth tokens", {
        suggestion:
          "Run the desired command directly; the CLI manages its temporary token.",
      })
    }
    const scope = Deno.env.get("LINEAR_CLIENT_SCOPE") ?? "read"
    if (!scope.trim()) {
      throw new AuthError("LINEAR_CLIENT_SCOPE must not be empty")
    }
    const invocation = invocationClient.getStore()
    if (!invocation?.active) {
      throw new AuthError(
        "OAuth client credentials require a command invocation",
      )
    }
    invocation.oauth ??= new ClientCredentialsSession()
    return await invocation.oauth.authorization(clientId, clientSecret, scope)
  }
}

/** Resolve once per invocation, shared by typed requests and attachment fetches. */
export function getResolvedApiKey(
  options: { forDisplay?: boolean } = {},
): Promise<string | undefined> {
  getGraphQLCancellationSignal()?.throwIfAborted()
  if (options.forDisplay) return resolveApiKey(true)
  const invocation = invocationClient.getStore()
  if (!invocation?.active) return resolveApiKey()
  return invocation.apiKey ??= resolveApiKey()
}

/** Cancellation stops new dispatches without discarding in-flight receipts. */
export function getGraphQLCancellationSignal(): AbortSignal | undefined {
  return invocationClient.getStore()?.oauth?.signal
}

type TokenRejection = "rejected" | "missing-user" | "none"

const viewerProbeBody = JSON.stringify({ query: "query { viewer { id } }" })

/**
 * Linear can issue a client-credentials token that never authenticates. It
 * answers with HTTP 401 or, on some queries, with an `Entity not found: User`
 * input error for the token's own app user. Because `user(id:)` returns the
 * same error for a missing target user, `missing-user` must be confirmed with
 * `viewer` before renewing.
 */
async function classifyTokenRejection(
  response: Response,
  query: boolean,
): Promise<TokenRejection> {
  if (response.status !== 401 && (!query || response.status !== 400)) {
    return "none"
  }
  try {
    const { data, errors } = await response.clone().json()
    // Never discard partial data by replaying the request.
    if (data != null) return "none"
    if (response.status === 401) return "rejected"
    return Array.isArray(errors) && errors.length > 0 &&
        errors.every((error) =>
          error?.extensions?.code === "INPUT_ERROR" &&
          error.message === "Entity not found: User"
        )
      ? "missing-user"
      : "none"
  } catch {
    return response.status === 401 ? "rejected" : "none"
  }
}

async function confirmsRejectedToken(
  input: RequestInfo | URL,
  headers: Headers,
  callerSignal: AbortSignal | null | undefined,
  dispatchSignal: AbortSignal | undefined,
  budget: RequestDeadline,
): Promise<boolean> {
  if (
    dispatchSignal?.aborted || budget.signal.aborted ||
    performance.now() >= budget.end
  ) return false
  const probeHeaders = new Headers({
    "Content-Type": "application/json",
    Authorization: headers.get("Authorization")!,
  })
  const userAgent = headers.get("User-Agent")
  if (userAgent != null) probeHeaders.set("User-Agent", userAgent)
  try {
    const probe = await graphqlFetch(
      input instanceof Request ? input.url : input,
      { method: "POST", headers: probeHeaders, body: viewerProbeBody },
      dispatchSignal,
      { deadline: budget, maxAttempts: 1 },
    )
    return await classifyTokenRejection(probe, true) !== "none"
  } catch (error) {
    if (callerSignal?.aborted) throw error
    return false
  }
}

/**
 * Shared GraphQL dispatch for typed and raw requests. When Linear rejects a
 * client-credentials token, the invocation switches to a new token and a
 * query is sent again; a mutation is never resent. A token issued right after
 * the rejected one can be rejected too, so later replacements wait first.
 */
export async function fetchGraphQL(
  input: RequestInfo | URL,
  init: RequestInit,
): Promise<Response> {
  const signal = getGraphQLCancellationSignal()
  const invocation = invocationClient.getStore()
  if (invocation?.oauth == null || !invocation.active) {
    return graphqlFetch(input, init, signal)
  }
  // Renewals, viewer checks, waits and resends share one deadline.
  const callerSignal = init.signal ??
    (input instanceof Request ? input.signal : null)
  using overall = deadline(callerSignal, requestTimeoutMs)
  const query = !(input instanceof Request) &&
    graphQLOperation(init.body) === "query"
  const headers = new Headers(init.headers)
  let response = await graphqlFetch(input, init, signal, { deadline: overall })
  for (let renewal = 0; renewal < 3; renewal++) {
    const rejected = headers.get("Authorization")
    // After cancellation no new token is issued: cleanup has already chosen
    // which token to revoke.
    if (rejected == null || signal?.aborted || !invocation.active) {
      return response
    }
    const rejection = await classifyTokenRejection(response, query)
    if (rejection === "none") return response
    const wait = renewal * 1_000
    if (query && wait >= overall.end - performance.now()) return response
    if (
      rejection === "missing-user" &&
      !await confirmsRejectedToken(
        input,
        headers,
        callerSignal,
        signal,
        overall,
      )
    ) return response
    if (renewal > 0) {
      if (wait >= overall.end - performance.now()) return response
      let timer: ReturnType<typeof setTimeout> | undefined
      try {
        await abortable(
          new Promise<void>((resolve) => timer = setTimeout(resolve, wait)),
          AbortSignal.any([overall.signal, ...(signal ? [signal] : [])]),
        )
      } finally {
        clearTimeout(timer)
      }
    }
    if (
      signal?.aborted || !invocation.active ||
      (query && performance.now() >= overall.end)
    ) return response
    const renewed = invocation.oauth.renew(rejected)
    if (renewed == null) return response
    invocation.apiKey = renewed
    if (!query) {
      // Keep the mutation's receipt; a failed exchange fails the next request.
      renewed.catch(() => {})
      return response
    }
    headers.set("Authorization", await abortable(renewed, overall.signal))
    response = await graphqlFetch(
      input,
      { ...init, headers },
      signal,
      { deadline: overall },
    )
  }
  return response
}

/** Keep identity diagnostics off stdout, including for raw GraphQL results. */
export function reportClientCredentialsWriteFailure(): void {
  invocationClient.getStore()?.oauth?.reportWriteFailure()
}

/**
 * Get the GraphQL endpoint URL.
 */
export function getGraphQLEndpoint(): string {
  loadEnvironment()
  return Deno.env.get("LINEAR_GRAPHQL_ENDPOINT") || LINEAR_API_ENDPOINT
}

function createClient(
  apiKey?: string | (() => Promise<string>),
): GraphQLClient {
  return new GraphQLClient(getGraphQLEndpoint(), {
    headers: {
      ...(typeof apiKey === "string" ? { Authorization: apiKey } : {}),
      "User-Agent": `jihuanshe-linear/${denoConfig.version}`,
    },
    fetch: async (input, init) => {
      // Authentication and local validation happen before the dispatch boundary.
      // They must never become an unknown mutation or trigger transport retries.
      if (typeof apiKey === "function") {
        const key = await apiKey()
        const headers = new Headers(init?.headers)
        headers.set("Authorization", key)
        init = { ...init, headers }
      }
      // All typed requests use GraphQL JSON. Classify before transport so a
      // fetch exception after sending a mutation is never called zero-effect.
      const operation = graphQLOperation(init?.body)
      const mutation = operation === "mutation" || operation == null
      try {
        const response = await fetchGraphQL(input, init ?? {})
        if (!mutation) return response
        // Transport has already bounded and buffered the receipt. Invalid JSON
        // or a missing receipt after headers is still an unknown mutation.
        const text = await response.text()
        const decoded: unknown = JSON.parse(text)
        const envelope = decoded != null && typeof decoded === "object" &&
            !Array.isArray(decoded)
          ? decoded as { data?: unknown; errors?: unknown }
          : undefined
        const hasErrors = Array.isArray(envelope?.errors) &&
          envelope.errors.length > 0
        if (
          envelope == null ||
          (!hasErrors &&
            (envelope.data == null || typeof envelope.data !== "object" ||
              Array.isArray(envelope.data)))
        ) {
          throw new WriteError(
            "Mutation response did not contain GraphQL data",
            {
              effect: "unknown",
              data: decoded,
              suggestion:
                "Reconcile the remote outcome before retrying this write.",
            },
          )
        }
        if (
          hasErrors || !response.ok ||
          Object.values(envelope.data ?? {}).some((payload) =>
            payload != null && typeof payload === "object" &&
            "success" in payload && payload.success === false
          )
        ) reportClientCredentialsWriteFailure()
        return new Response(text, {
          status: response.status,
          statusText: response.statusText,
          headers: response.headers,
        })
      } catch (cause) {
        if (cause instanceof CommandExit) throw cause
        if (!mutation) throw cause
        reportClientCredentialsWriteFailure()
        if (cause instanceof WriteError) throw cause
        throw new WriteError("Mutation response was not received", {
          effect: "unknown",
          cause,
          suggestion:
            "Reconcile the remote outcome before retrying this write.",
        })
      }
    },
  })
}

/**
 * Create a GraphQL client with an explicit API key.
 * Use this when you need to validate a specific key (e.g., during auth login).
 */
export function createGraphQLClient(apiKey: string): GraphQLClient {
  return createClient(apiKey)
}

/** Create an unauthenticated client for public GraphQL operations. */
export function createPublicGraphQLClient(): GraphQLClient {
  return createClient()
}

export function getGraphQLClient(): GraphQLClient {
  const invocation = invocationClient.getStore()
  if (invocation?.active && invocation.client != null) return invocation.client
  // Read the invocation's key for every request: it changes when Linear
  // rejects a client-credentials token.
  const client = createClient(async () => {
    const apiKey = await getResolvedApiKey()
    if (!apiKey) {
      throw new AuthError("No API key configured", {
        suggestion: "Set LINEAR_API_KEY or run `linear auth login`.",
      })
    }
    return apiKey
  })
  if (invocation?.active) invocation.client = client
  return client
}
