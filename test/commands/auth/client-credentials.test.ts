import {
  assertEquals,
  assertLess,
  assertMatch,
  assertNotMatch,
} from "@std/assert"
import { fromFileUrl } from "@std/path"
import {
  fixture as deliveryFixture,
  issue,
  manifest,
  update,
  WORKSPACE,
} from "../../delivery/fixture.ts"
import { checkpointPath } from "../../../src/delivery/checkpoint.ts"
import { MockLinearServer } from "../../utils/mock_linear_server.ts"

const main = fromFileUrl(new URL("../../../src/main.ts", import.meta.url))
const config = fromFileUrl(new URL("../../../deno.json", import.meta.url))
const decoder = new TextDecoder()

// Exercise the production process, including exits and signals. Only redirect
// the fixed OAuth origin; production has no configurable secret destination.
async function fixture(
  options: {
    tokenStatus?: number
    tokenType?: string
    accessToken?: string
    graphqlFailure?: boolean
    revokeStatus?: number
    alreadyRevoked?: boolean
    pause?: "token" | "graphql" | "revoke"
    graphqlEndpoint?: string
    mutationFailure?: "errors" | "payload" | "body"
    credentials?: string
    rejectedTokens?: number
    rejection?: "unauthenticated" | "missing-app-user" | "partial-data"
    onGraphql?: (request: {
      authorization: string | null
      body: string
    }) => Response | Promise<Response | undefined> | undefined
  },
  action: (f: {
    run: (args: string[], env?: Record<string, string>) => Deno.ChildProcess
    requests: { path: string; authorization: string | null; body: string }[]
    reached: Promise<void>
    release: () => void
  }) => Promise<void>,
) {
  const root = await Deno.makeTempDir()
  if (options.credentials != null) {
    await Deno.mkdir(`${root}/linear`)
    await Deno.writeTextFile(
      `${root}/linear/credentials.toml`,
      options.credentials,
    )
  }
  const requests: {
    path: string
    authorization: string | null
    body: string
  }[] = []
  const reached = Promise.withResolvers<void>()
  const release = Promise.withResolvers<void>()
  let rejectedTokens = options.rejectedTokens ?? 0
  const server = Deno.serve(
    { hostname: "127.0.0.1", port: 0, onListen() {} },
    async (request) => {
      const path = new URL(request.url).pathname
      const body = await request.text()
      requests.push({
        path,
        authorization: request.headers.get("authorization"),
        body,
      })
      if (
        path ===
          `/${
            options.pause === "graphql" ? "graphql" : `oauth/${options.pause}`
          }`
      ) {
        reached.resolve()
        await release.promise
      }
      if (path === "/oauth/token") {
        return Response.json(
          options.tokenStatus ? { error: "client-secret access-token" } : {
            access_token: rejectedTokens-- > 0
              ? "rejected-access-token"
              : options.accessToken ?? "access-token",
            token_type: options.tokenType ?? "Bearer",
            scope: new URLSearchParams(body).get("scope") ?? "read",
            expires_in: 2591999,
          },
          { status: options.tokenStatus ?? 200 },
        )
      }
      if (path === "/oauth/revoke") {
        return Response.json(
          options.revokeStatus
            ? {
              error: options.alreadyRevoked
                ? "Token has already been revoked."
                : "client-secret access-token",
            }
            : { success: true },
          {
            status: options.revokeStatus ?? 200,
          },
        )
      }
      if (path === "/graphql" && options.onGraphql) {
        const custom = await options.onGraphql({
          authorization: request.headers.get("authorization"),
          body,
        })
        if (custom) return custom
      }
      if (
        request.headers.get("authorization") === "Bearer rejected-access-token"
      ) {
        if (options.rejection === "partial-data") {
          return Response.json({
            data: { viewer: { id: "partial" } },
            errors: [{
              message: "Authentication required, not authenticated",
              extensions: { code: "AUTHENTICATION_ERROR" },
            }],
          }, { status: 401 })
        }
        return options.rejection === "missing-app-user"
          ? Response.json({
            errors: [{
              message: "Entity not found: User",
              extensions: { code: "INPUT_ERROR" },
            }],
          }, { status: 400 })
          : Response.json({
            errors: [{
              message: "Authentication required, not authenticated",
              extensions: { code: "AUTHENTICATION_ERROR" },
            }],
          }, { status: 401 })
      }
      if (
        options.mutationFailure &&
        /^\s*mutation\b/.test(JSON.parse(body).query)
      ) {
        if (options.mutationFailure === "body") return new Response("invalid")
        return Response.json(
          options.mutationFailure === "errors"
            ? {
              errors: [{
                message: "Not authorized",
                extensions: { code: "FORBIDDEN" },
              }],
            }
            : { data: { issueUpdate: { success: false, issue: null } } },
        )
      }
      if (options.graphqlEndpoint) {
        return await fetch(options.graphqlEndpoint, {
          method: "POST",
          headers: request.headers,
          body,
        })
      }
      return Response.json(
        options.graphqlFailure ? { errors: [{ message: "Denied" }] } : {
          data: {
            viewer: {
              id: "app-user",
              name: request.headers.get("authorization")?.startsWith("Bearer ")
                ? "Review Bot"
                : "Human",
              app:
                request.headers.get("authorization")?.startsWith("Bearer ") ??
                  false,
              organization: { id: "org", name: "Acme", urlKey: "acme" },
            },
          },
        },
      )
    },
  )
  const origin = `http://127.0.0.1:${server.addr.port}`
  const preload = `${root}/fetch.ts`
  await Deno.writeTextFile(
    preload,
    `
const original = globalThis.fetch
globalThis.fetch = (input, init) => {
  const url = String(input)
  return original(url.startsWith("https://api.linear.app/oauth/")
    ? url.replace("https://api.linear.app", ${
      JSON.stringify(origin)
    }) : input, init)
}
`,
  )
  const { denoDir } = JSON.parse(
    decoder.decode(
      (await new Deno.Command(Deno.execPath(), {
        args: ["info", "--json"],
        stdout: "piped",
      }).output()).stdout,
    ),
  ) as { denoDir: string }
  try {
    await action({
      run: (args, env = {}) =>
        new Deno.Command(Deno.execPath(), {
          args: [
            "run",
            "--allow-all",
            "--quiet",
            "--config",
            config,
            `--preload=${preload}`,
            main,
            ...args,
          ],
          cwd: root,
          clearEnv: true,
          env: {
            HOME: root,
            XDG_CONFIG_HOME: root,
            APPDATA: root,
            PATH: Deno.env.get("PATH") ?? "",
            DENO_DIR: denoDir,
            SystemRoot: Deno.env.get("SystemRoot") ?? "",
            LINEAR_CLIENT_ID: "client-id",
            LINEAR_CLIENT_SECRET: "client-secret",
            LINEAR_GRAPHQL_ENDPOINT: `${origin}/graphql`,
            LINEAR_DEBUG: "1",
            ...env,
          },
          stdin: "null",
          stdout: "piped",
          stderr: "piped",
        }).spawn(),
      requests,
      reached: reached.promise,
      release: () => release.resolve(),
    })
  } finally {
    release.resolve()
    await server.shutdown()
    await Deno.remove(root, { recursive: true })
  }
}

function noSecrets(result: Deno.CommandOutput) {
  assertNotMatch(
    decoder.decode(result.stdout) + decoder.decode(result.stderr),
    /client-secret|access-token/,
  )
}

Deno.test("stored login credentials outrank client credentials and environment API keys outrank both", async () => {
  await fixture({ mutationFailure: "errors" }, async ({ run, requests }) => {
    const login = await run([
      "auth",
      "login",
      "--plaintext",
      "--key",
      "human_key",
    ]).output()
    assertEquals(login.code, 0, decoder.decode(login.stderr))
    for (
      const selection of [
        "default",
        "workspace",
        "config",
        "partial",
        "scope",
        "api-key",
      ] as const
    ) {
      requests.length = 0
      const result = await run(
        [
          "auth",
          "whoami",
          "--json",
          ...(selection === "workspace" ? ["--workspace", "acme"] : []),
        ],
        selection === "config"
          ? { LINEAR_WORKSPACE: "acme" }
          : selection === "partial"
          ? { LINEAR_CLIENT_SECRET: "" }
          : selection === "scope"
          ? { LINEAR_CLIENT_SCOPE: "" }
          : selection === "api-key"
          ? { LINEAR_API_KEY: "environment-key" }
          : {},
      ).output()
      noSecrets(result)
      assertEquals(
        result.code,
        0,
        decoder.decode(result.stdout) + decoder.decode(result.stderr),
      )
      assertEquals(JSON.parse(decoder.decode(result.stdout)).app, false)
      assertEquals(JSON.parse(decoder.decode(result.stdout)).name, "Human")
      assertEquals(requests.map((r) => [r.path, r.authorization]), [[
        "/graphql",
        selection === "api-key" ? "environment-key" : "human_key",
      ]])
    }
    requests.length = 0
    const missing = await run([
      "auth",
      "whoami",
      "--json",
      "--workspace",
      "missing",
    ]).output()
    assertEquals(missing.code, 1)
    assertEquals(requests.length, 0)
    const denied = await run([
      "api",
      "mutation UpdateIssue { issueUpdate { success } }",
      "--unprotected",
    ]).output()
    assertEquals(denied.code, 1)
    assertNotMatch(
      decoder.decode(denied.stderr),
      /LINEAR_CLIENT_ID|read-only app/,
    )
    assertEquals(requests.map((r) => r.authorization), ["human_key"])
  })
  await fixture(
    { credentials: 'acme = "human_key"\n' },
    async ({ run, requests }) => {
      const result = await run(["auth", "whoami", "--json"]).output()
      assertEquals(result.code, 1)
      assertMatch(decoder.decode(result.stdout), /default workspace/)
      assertEquals(requests.length, 0)
    },
  )
})

Deno.test("delivery selects its saved workspace before client credentials", async () => {
  let logins = 0
  const original = issue()
  const delivery = await deliveryFixture({
    issues: [original],
    overrides: () => [{
      queryName: "AuthLoginViewer",
      response: () => ({
        data: {
          viewer: {
            name: "Human",
            email: "human@example.com",
            organization: {
              name: "Testing",
              urlKey: ++logins === 1 ? "other" : WORKSPACE.urlKey,
            },
          },
        },
      }),
    }],
  })
  try {
    await delivery.write(manifest([update(original)]))
    await fixture(
      { graphqlEndpoint: delivery.server.getEndpoint() },
      async ({ run, requests }) => {
        for (const key of ["other_key", "human_key"]) {
          const login = await run([
            "auth",
            "login",
            "--plaintext",
            "--key",
            key,
          ]).output()
          assertEquals(login.code, 0, decoder.decode(login.stderr))
        }
        for (const mode of ["plan", "apply"] as const) {
          requests.length = 0
          const result = await run([
            "issue",
            mode,
            "--file",
            delivery.path,
            "--json",
            ...(mode === "apply"
              ? ["--confirm-workspace", WORKSPACE.urlKey]
              : []),
          ]).output()
          assertEquals(
            result.code,
            0,
            decoder.decode(result.stdout) + decoder.decode(result.stderr),
          )
          assertEquals(
            requests.every((r) =>
              r.path === "/graphql" && r.authorization === "human_key"
            ),
            true,
          )
          assertEquals(delivery.mutations().length, mode === "apply" ? 1 : 0)
        }
      },
    )
  } finally {
    await delivery.cleanup()
  }
})

Deno.test("failed read-only app mutations identify their credential source and the human login alternative", async () => {
  for (const raw of [false, true]) {
    for (const failure of ["errors", "payload", "body"] as const) {
      if (raw && failure === "payload") continue
      const delivery = await deliveryFixture({ issues: [issue()] })
      try {
        await fixture({
          graphqlEndpoint: delivery.server.getEndpoint(),
          mutationFailure: failure,
        }, async ({ run, requests }) => {
          const result = await run(
            raw
              ? [
                "api",
                'mutation UpdateIssue { issueUpdate(id: "id", input: {title: "Changed"}) { success } }',
                "--unprotected",
              ]
              : [
                "issue",
                "update",
                "ENG-1001",
                "--title",
                "Changed",
                "--unprotected",
                "--json",
              ],
          ).output()
          noSecrets(result)
          assertEquals(result.code, 1)
          assertMatch(
            decoder.decode(result.stderr),
            /read-only app.*LINEAR_CLIENT_ID/,
          )
          assertMatch(
            decoder.decode(result.stderr),
            /LINEAR_API_KEY.*linear auth login/,
          )
          const json = JSON.parse(decoder.decode(result.stdout))
          if (raw && failure === "errors") {
            assertEquals(json, {
              errors: [{
                message: "Not authorized",
                extensions: { code: "FORBIDDEN" },
              }],
            })
          } else {
            assertEquals(json.effect, "unknown")
          }
          assertEquals(
            requests.filter((r) => r.path === "/oauth/token").length,
            1,
          )
          assertEquals(
            requests.filter((r) => r.path === "/oauth/revoke").length,
            1,
          )
        })
      } finally {
        await delivery.cleanup()
      }
    }
  }
  await fixture({ mutationFailure: "errors" }, async ({ run }) => {
    const result = await run([
      "api",
      "mutation UpdateIssue { issueUpdate { success } }",
      "--unprotected",
    ], { LINEAR_CLIENT_SCOPE: "read,write" }).output()
    assertEquals(result.code, 1)
    assertMatch(
      decoder.decode(result.stderr),
      /identity: app from LINEAR_CLIENT_ID/,
    )
    assertNotMatch(decoder.decode(result.stderr), /read-only/)
    noSecrets(result)
  })
})

Deno.test("OAuth delivery plan and apply verify the manifest workspace with the application principal", async () => {
  for (const mode of ["plan", "apply"] as const) {
    for (const mismatch of [false, true]) {
      const original = issue()
      const delivery = await deliveryFixture({ issues: [original] })
      const workspace = mismatch ? "other" : WORKSPACE.urlKey
      try {
        const item = update(original)
        item.base.organization = { ...WORKSPACE, urlKey: workspace }
        await delivery.write(manifest([item], workspace))
        await fixture(
          { graphqlEndpoint: delivery.server.getEndpoint() },
          async ({ run, requests }) => {
            const result = await run([
              "issue",
              mode,
              "--file",
              delivery.path,
              "--json",
              ...(mode === "apply" ? ["--confirm-workspace", workspace] : []),
            ]).output()
            noSecrets(result)
            assertEquals(
              result.code,
              mismatch ? 1 : 0,
              decoder.decode(result.stdout) + decoder.decode(result.stderr),
            )
            const json = JSON.parse(decoder.decode(result.stdout))
            if (mismatch) {
              assertMatch(
                json.error.message,
                /do not belong to delivery workspace/,
              )
            } else {
              assertEquals(
                mode === "plan" ? json.status : json.data.status,
                mode === "plan" ? "ready" : "completed",
              )
            }
            assertEquals(
              delivery.mutations().length,
              !mismatch && mode === "apply" ? 1 : 0,
            )
            assertEquals(
              delivery.server.graphqlAuthorizations.every((value) =>
                value === "Bearer access-token"
              ),
              true,
            )
            assertEquals(
              requests.filter((r) => r.path === "/oauth/token").length,
              1,
            )
            assertEquals(
              requests.filter((r) => r.path === "/oauth/revoke").length,
              1,
            )
          },
        )
      } finally {
        await delivery.cleanup()
      }
    }
  }
})

Deno.test({
  name:
    "OAuth cancellation preserves an in-flight delivery receipt and blocks the next mutation",
  ignore: Deno.build.os === "windows",
  fn: async () => {
    for (const signal of ["SIGINT", "SIGTERM"] as const) {
      const mutation = Promise.withResolvers<void>()
      const finishMutation = Promise.withResolvers<void>()
      const first = issue()
      const second = issue(1002)
      const delivery = await deliveryFixture({
        issues: [first, second],
        overrides: (state) => [{
          queryName: "UpdateIssue",
          response: async ({ variables }) => {
            const changed = state.patch(
              state.find(variables.id)!,
              variables.input as Record<string, unknown>,
            )
            mutation.resolve()
            await finishMutation.promise
            return { data: { issueUpdate: { success: true, issue: changed } } }
          },
        }],
      })
      try {
        await delivery.write(manifest([update(first), update(second)]))
        await fixture({
          pause: "revoke",
          graphqlEndpoint: delivery.server.getEndpoint(),
        }, async ({ run, reached, release, requests }) => {
          const child = run([
            "issue",
            "apply",
            "--file",
            delivery.path,
            "--confirm-workspace",
            WORKSPACE.urlKey,
            "--json",
          ], { LINEAR_CLIENT_SCOPE: "read,write" })
          const output = child.output()
          try {
            await Promise.race([
              mutation.promise,
              output.then(() => {
                throw new Error("Delivery exited before mutation")
              }),
            ])
            child.kill(signal)
            await reached
            finishMutation.resolve()
            // Wait until the receipt is persisted, then allow the command to
            // advance while revocation is deliberately still pending.
            for (let attempt = 0; attempt < 100; attempt++) {
              const ledger = JSON.parse(
                await Deno.readTextFile(checkpointPath(delivery.path)),
              )
              if (
                Object.values(ledger.items).some((item) =>
                  (item as { status: string }).status === "completed"
                )
              ) break
              await new Promise((resolve) => setTimeout(resolve, 20))
            }
            await new Promise((resolve) => setTimeout(resolve, 200))
            assertEquals(delivery.mutations().length, 1)
            assertEquals(delivery.state.find(second.id)?.title, second.title)
            const ledger = JSON.parse(
              await Deno.readTextFile(checkpointPath(delivery.path)),
            )
            assertEquals(
              Object.values(ledger.items).map((item) =>
                (item as { status: string }).status
              ),
              ["completed"],
            )
          } finally {
            finishMutation.resolve()
            release()
            const result = await output
            noSecrets(result)
            assertEquals(result.code, signal === "SIGINT" ? 130 : 143)
            assertEquals(
              requests.filter((r) => r.path === "/oauth/revoke").length,
              1,
            )
          }
        })
      } finally {
        finishMutation.resolve()
        await delivery.cleanup()
      }
    }
  },
})

Deno.test({
  name:
    "OAuth cancellation blocks the next raw API page while revocation is pending",
  ignore: Deno.build.os === "windows",
  fn: async () => {
    for (const signal of ["SIGINT", "SIGTERM"] as const) {
      const page = Promise.withResolvers<void>()
      const finishPage = Promise.withResolvers<void>()
      const server = new MockLinearServer([{
        queryName: "Pages",
        response: async ({ variables }) => {
          page.resolve()
          await finishPage.promise
          return {
            data: {
              issues: {
                nodes: [{ id: variables.after == null ? "one" : "two" }],
                pageInfo: {
                  hasNextPage: variables.after == null,
                  endCursor: "next",
                },
              },
            },
          }
        },
      }])
      server.start()
      try {
        await fixture({
          pause: "revoke",
          graphqlEndpoint: server.getEndpoint(),
        }, async ({ run, reached, release }) => {
          const child = run([
            "api",
            "query Pages($after: String) { issues(after: $after) { nodes { id } pageInfo { hasNextPage endCursor } } }",
            "--paginate",
          ])
          const output = child.output()
          try {
            await Promise.race([
              page.promise,
              output.then(() => {
                throw new Error("Raw API exited before first page")
              }),
            ])
            child.kill(signal)
            await reached
            finishPage.resolve()
            await new Promise((resolve) => setTimeout(resolve, 200))
            assertEquals(server.graphqlRequests.length, 1)
          } finally {
            finishPage.resolve()
            release()
            const result = await output
            noSecrets(result)
            assertEquals(result.code, signal === "SIGINT" ? 130 : 143)
          }
        })
      } finally {
        finishPage.resolve()
        await server.stop()
      }
    }
  },
})

Deno.test("client credentials authenticate typed and raw commands and revoke on success or failure", async () => {
  for (const raw of [false, true]) {
    for (const graphqlFailure of [false, true]) {
      await fixture({ graphqlFailure }, async ({ run, requests }) => {
        const result = await run(
          raw
            ? ["api", "query { viewer { id } }"]
            : ["auth", "whoami", "--json"],
        ).output()
        noSecrets(result)
        assertEquals(
          result.code,
          graphqlFailure ? 1 : 0,
          decoder.decode(result.stderr),
        )
        if (!graphqlFailure) {
          const json = JSON.parse(decoder.decode(result.stdout))
          assertEquals(
            raw ? json.data.viewer.app : json.app,
            true,
          )
        } else assertMatch(decoder.decode(result.stdout), /Denied/)
        assertEquals(requests.map((r) => r.path), [
          "/oauth/token",
          "/graphql",
          "/oauth/revoke",
        ])
        assertEquals(
          Object.fromEntries(new URLSearchParams(requests[0]!.body)),
          {
            client_id: "client-id",
            client_secret: "client-secret",
            grant_type: "client_credentials",
            scope: "read",
          },
        )
        assertEquals(requests[1]!.authorization, "Bearer access-token")
        assertEquals(
          Object.fromEntries(new URLSearchParams(requests[2]!.body)),
          {
            token: "access-token",
            token_type_hint: "access_token",
          },
        )
        assertEquals(requests[2]!.authorization, null)
      })
    }
  }
})

Deno.test("client credentials replace a token Linear rejects and resend only queries", async () => {
  for (
    const [rejection, args] of [
      ["unauthenticated", ["auth", "whoami", "--json"]],
      ["unauthenticated", ["api", "query { viewer { id } }"]],
      ["missing-app-user", ["auth", "whoami", "--json"]],
      ["missing-app-user", ["api", "query { viewer { id } }"]],
      [
        "unauthenticated",
        ["api", "mutation M { issueUpdate { success } }", "--unprotected"],
      ],
      [
        "missing-app-user",
        ["api", "mutation M { issueUpdate { success } }", "--unprotected"],
      ],
    ] as const
  ) {
    await fixture(
      { rejectedTokens: 1, rejection },
      async ({ run, requests }) => {
        const mutation = args[1].startsWith("mutation")
        const result = await run([...args], {
          LINEAR_CLIENT_SCOPE: "read,write",
        }).output()
        noSecrets(result)
        assertEquals(
          result.code,
          mutation ? 1 : 0,
          decoder.decode(result.stdout) + decoder.decode(result.stderr),
        )
        const revoked = (token: string) => [
          "/oauth/revoke",
          new URLSearchParams({ token, token_type_hint: "access_token" })
            .toString(),
        ]
        assertEquals(
          requests.map((r) => [
            r.path,
            r.path === "/oauth/revoke" ? r.body : r.authorization,
          ]),
          mutation && rejection === "missing-app-user"
            // Only an unauthenticated response proves a mutation's token bad.
            ? [
              ["/oauth/token", null],
              ["/graphql", "Bearer rejected-access-token"],
              revoked("rejected-access-token"),
            ]
            : mutation
            ? [
              ["/oauth/token", null],
              ["/graphql", "Bearer rejected-access-token"],
              ["/oauth/token", null],
              revoked("rejected-access-token"),
              revoked("access-token"),
            ]
            : !mutation && rejection === "missing-app-user"
            ? [
              ["/oauth/token", null],
              ["/graphql", "Bearer rejected-access-token"],
              ["/graphql", "Bearer rejected-access-token"],
              ["/oauth/token", null],
              ["/graphql", "Bearer access-token"],
              revoked("rejected-access-token"),
              revoked("access-token"),
            ]
            : [
              ["/oauth/token", null],
              ["/graphql", "Bearer rejected-access-token"],
              ["/oauth/token", null],
              ["/graphql", "Bearer access-token"],
              revoked("rejected-access-token"),
              revoked("access-token"),
            ],
        )
        if (!mutation && rejection === "missing-app-user") {
          assertEquals(
            JSON.parse(requests[2]!.body),
            { query: "query { viewer { id } }" },
          )
        }
      },
    )
  }
})

Deno.test("client credentials replace consecutive rejected tokens before giving up", async () => {
  for (const rejectedTokens of [3, 4]) {
    await fixture({ rejectedTokens }, async ({ run, requests }) => {
      const result = await run(["auth", "whoami", "--json"]).output()
      noSecrets(result)
      assertEquals(result.code, rejectedTokens === 3 ? 0 : 1)
      assertEquals(
        requests.filter((r) => r.path === "/oauth/token").length,
        4,
      )
      assertEquals(
        requests.filter((r) => r.path === "/oauth/revoke").length,
        4,
      )
    })
  }
})

Deno.test("client credentials keep a rejected response with partial data", async () => {
  await fixture(
    { rejectedTokens: 1, rejection: "partial-data" },
    async ({ run, requests }) => {
      const result = await run(["api", "query { viewer { id } }"]).output()
      noSecrets(result)
      assertEquals(result.code, 1)
      assertEquals(
        JSON.parse(decoder.decode(result.stdout)).data.viewer.id,
        "partial",
      )
      assertEquals(
        requests.filter((r) => r.path === "/oauth/token").length,
        1,
      )
    },
  )
})

Deno.test("client credentials distinguish a missing target user from a rejected token via viewer", async () => {
  const missingTarget = {
    data: null,
    errors: [{
      message: "Entity not found: User",
      path: ["target"],
      extensions: { code: "INPUT_ERROR" },
    }],
  }
  const targetQuery = 'query { target: user(id: "missing") { id } }'
  for (const rejectedTokens of [0, 1]) {
    await fixture({
      rejectedTokens,
      rejection: "missing-app-user",
      onGraphql: ({ authorization, body }) => {
        if (authorization !== "Bearer access-token") return undefined
        const parsed = JSON.parse(body) as { query: string }
        if (parsed.query === targetQuery) {
          return Response.json(missingTarget, { status: 400 })
        }
        return undefined
      },
    }, async ({ run, requests }) => {
      const result = await run(["api", targetQuery]).output()
      noSecrets(result)
      assertEquals(result.code, 1)
      assertEquals(JSON.parse(decoder.decode(result.stdout)), missingTarget)
      const graphqlQueries = requests
        .filter((r) => r.path === "/graphql")
        .map((r) => [
          r.authorization,
          (JSON.parse(r.body) as { query: string }).query,
        ])
      const expectedTokens = rejectedTokens + 1
      assertEquals(
        graphqlQueries.filter(([, query]) => query === targetQuery).length,
        expectedTokens,
      )
      assertEquals(
        graphqlQueries.filter(([, query]) =>
          query === "query { viewer { id } }"
        ).length,
        expectedTokens,
      )
      assertEquals(
        requests.filter((r) => r.path === "/oauth/token").length,
        expectedTokens,
      )
      assertEquals(
        requests.filter((r) => r.path === "/oauth/revoke").length,
        expectedTokens,
      )
    })
  }
})

Deno.test("client credentials return rate-limit receipt when Retry-After exceeds shared deadline after renewal", async () => {
  const rateLimit = {
    data: null,
    errors: [{ message: "Slow down", extensions: { code: "RATELIMITED" } }],
  }
  await fixture({
    rejectedTokens: 1,
    onGraphql: async ({ authorization }) => {
      if (authorization === "Bearer rejected-access-token") {
        await new Promise((resolve) => setTimeout(resolve, 1_500))
        return Response.json({
          errors: [{
            message: "Authentication required, not authenticated",
            extensions: { code: "AUTHENTICATION_ERROR" },
          }],
        }, { status: 401 })
      }
      return Response.json(rateLimit, {
        status: 429,
        headers: { "retry-after": "59" },
      })
    },
  }, async ({ run, requests }) => {
    const started = performance.now()
    const result = await run(["api", "query { viewer { id } }"]).output()
    const elapsed = performance.now() - started
    noSecrets(result)
    assertEquals(result.code, 1)
    assertLess(elapsed, 15_000)
    assertEquals(JSON.parse(decoder.decode(result.stdout)), rateLimit)
    assertEquals(
      requests.filter((r) => r.path === "/oauth/token").length,
      2,
    )
    assertEquals(
      requests.filter((r) => r.path === "/graphql").length,
      2,
    )
    assertEquals(
      requests.filter((r) => r.path === "/oauth/revoke").length,
      2,
    )
  })
})

Deno.test({
  name:
    "client credentials do not renew a rejected token once shutdown revocation has started",
  ignore: Deno.build.os === "windows",
  fn: async () => {
    const graphqlStarted = Promise.withResolvers<void>()
    const releaseGraphql = Promise.withResolvers<void>()
    await fixture({
      rejectedTokens: 1,
      pause: "revoke",
      onGraphql: async () => {
        graphqlStarted.resolve()
        await releaseGraphql.promise
        return undefined
      },
    }, async ({ run, reached, release, requests }) => {
      const child = run(["api", "query { viewer { id } }"])
      const output = child.output()
      try {
        await Promise.race([
          graphqlStarted.promise,
          output.then(() => {
            throw new Error("Child exited before GraphQL request")
          }),
        ])
        child.kill("SIGINT")
        await reached
        releaseGraphql.resolve()
        await new Promise((resolve) => setTimeout(resolve, 150))
      } finally {
        releaseGraphql.resolve()
        release()
        const result = await output
        noSecrets(result)
        assertEquals(result.code, 130)
        assertEquals(
          requests.filter((r) => r.path === "/oauth/token").length,
          1,
        )
        assertEquals(
          requests.filter((r) => r.path === "/graphql").length,
          1,
        )
        assertEquals(
          requests.filter((r) => r.path === "/oauth/revoke").length,
          1,
        )
      }
    })
  },
})

Deno.test("client credentials fail closed and never expose OAuth response bodies or auth key", async () => {
  for (
    const scenario of [
      "token",
      "type",
      "header",
      "revoke",
      "revoked400",
      "revoked401",
      "denied401",
      "partial",
      "scope",
      "emptyScope",
      "workspace",
      "key",
      "precedence",
      "help",
    ] as const
  ) {
    await fixture({
      tokenStatus: scenario === "token" ? 401 : undefined,
      tokenType: scenario === "type" ? "invalid" : undefined,
      accessToken: scenario === "header"
        ? "access-token\r\ninvalid"
        : undefined,
      revokeStatus: scenario === "revoke"
        ? 503
        : scenario === "revoked400"
        ? 400
        : ["revoked401", "denied401"].includes(scenario)
        ? 401
        : undefined,
      alreadyRevoked: ["revoked400", "revoked401"].includes(scenario),
    }, async ({ run, requests }) => {
      const result = await run(
        scenario === "key"
          ? ["auth", "key"]
          : scenario === "help"
          ? ["--help"]
          : [
            "auth",
            "whoami",
            "--json",
            ...(scenario === "workspace" ? ["--workspace", "acme"] : []),
          ],
        scenario === "partial"
          ? { LINEAR_CLIENT_SECRET: "" }
          : scenario === "precedence"
          ? { LINEAR_API_KEY: "existing-key" }
          : scenario === "scope"
          ? { LINEAR_CLIENT_SCOPE: "read,write" }
          : scenario === "emptyScope"
          ? { LINEAR_CLIENT_SCOPE: "" }
          : {},
      ).output()
      noSecrets(result)
      assertEquals(
        result.code,
        ["precedence", "help", "scope", "revoked400", "revoked401"].includes(
            scenario,
          )
          ? 0
          : 1,
        decoder.decode(result.stderr),
      )
      assertEquals(
        requests.map((r) => r.path),
        scenario === "token"
          ? ["/oauth/token"]
          : ["type", "header"].includes(scenario)
          ? ["/oauth/token", "/oauth/revoke"]
          : ["revoke", "scope", "revoked400", "revoked401", "denied401"]
              .includes(scenario)
          ? ["/oauth/token", "/graphql", "/oauth/revoke"]
          : scenario === "precedence"
          ? ["/graphql"]
          : [],
      )
      if (scenario === "precedence") {
        assertEquals(requests[0]!.authorization, "existing-key")
      }
      if (scenario === "scope") {
        assertEquals(
          new URLSearchParams(requests[0]!.body).get("scope"),
          "read,write",
        )
      }
    })
  }
})

for (const signal of ["SIGINT", "SIGTERM"] as const) {
  Deno.test({
    name:
      `client credentials revoke on ${signal} during token exchange, command, and cleanup`,
    ignore: Deno.build.os === "windows",
    fn: async () => {
      for (const pause of ["token", "graphql", "revoke"] as const) {
        await fixture(
          { pause },
          async ({ run, requests, reached, release }) => {
            const child = run(["auth", "whoami", "--json"])
            const output = child.output()
            await Promise.race([
              reached,
              output.then(() => {
                throw new Error(`Child exited before reaching ${pause}`)
              }),
            ])
            child.kill(signal)
            // Let the child receive the OS signal before unblocking its HTTP
            // response; otherwise a fast response can win the signal race.
            await new Promise((resolve) => setTimeout(resolve, 50))
            // A second signal must not interrupt the in-flight cleanup.
            if (pause !== "graphql") {
              child.kill(signal)
              await new Promise((resolve) => setTimeout(resolve, 50))
            }
            release()
            const result = await output
            noSecrets(result)
            assertEquals(result.code, signal === "SIGINT" ? 130 : 143)
            assertEquals(
              requests.filter((r) => r.path === "/oauth/revoke").length,
              1,
            )
            if (pause === "token") {
              assertEquals(requests.some((r) => r.path === "/graphql"), false)
            }
          },
        )
      }
    },
  })
}
