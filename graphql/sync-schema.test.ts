import assert from "node:assert/strict"
import { spawn } from "node:child_process"
import { copyFile, mkdir, mkdtemp, rm } from "node:fs/promises"
import { createServer, type Server } from "node:http"
import type { AddressInfo } from "node:net"
import { join } from "node:path"
import { test } from "node:test"

// Each endpoint answers introspection with a GraphQL error, so the script
// exits non-zero before it would rewrite graphql/schema.graphql.
async function endpoint(): Promise<
  { url: string; hits: () => number; server: Server }
> {
  let hits = 0
  const server = createServer((req, res) => {
    hits++
    req.resume()
    res.setHeader("Content-Type", "application/json")
    res.end(JSON.stringify({ errors: [{ message: "probe" }] }))
  })
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve))
  const { port } = server.address() as AddressInfo
  return { url: `http://127.0.0.1:${port}/graphql`, hits: () => hits, server }
}

// Runs a copy of the script from a scratch directory inside the checkout (so
// `graphql` still resolves from node_modules); it can only write next to the
// copy, never over the tracked graphql/schema.graphql.
async function runSync(
  args: string[],
  env: Record<string, string>,
): Promise<number | null> {
  await mkdir("outputs", { recursive: true })
  const dir = await mkdtemp(join("outputs", "sync-schema-"))
  try {
    await copyFile("graphql/sync-schema.ts", join(dir, "sync-schema.ts"))
    return await spawnScript(join(dir, "sync-schema.ts"), args, env)
  } finally {
    await rm(dir, { recursive: true, force: true })
  }
}

function spawnScript(
  script: string,
  args: string[],
  env: Record<string, string>,
): Promise<number | null> {
  return new Promise((resolve) => {
    const child = spawn(process.execPath, [script, ...args], {
      env: { ...process.env, ...env },
      stdio: "ignore",
    })
    child.on("exit", resolve)
  })
}

test("sync-schema reads LINEAR_GRAPHQL_ENDPOINT, and an explicit argument wins over it", async () => {
  const configured = await endpoint()
  const explicit = await endpoint()
  try {
    assert.notEqual(
      await runSync([], { LINEAR_GRAPHQL_ENDPOINT: configured.url }),
      0,
    )
    assert.equal(configured.hits(), 1)

    assert.notEqual(
      await runSync([explicit.url], {
        LINEAR_GRAPHQL_ENDPOINT: configured.url,
      }),
      0,
    )
    assert.equal(explicit.hits(), 1)
    assert.equal(configured.hits(), 1)
  } finally {
    configured.server.close()
    explicit.server.close()
  }
})
