/**
 * Conformance runner outcomes that no case can observe: what --update keeps
 * failing, bindings and empty filters. A stub executable stands in for
 * `linear`, so nothing here reaches Linear.
 */
import assert from "node:assert/strict"
import { spawn } from "node:child_process"
import { readFileSync } from "node:fs"
import { chmod, mkdtemp, readFile, rm, writeFile } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import { parseCase } from "../../conformance/runner/case.ts"
import { collect, exitCode } from "../../conformance/runner/process.ts"
import { runCase, type RunOptions } from "../../conformance/runner/run.ts"

const repo = new URL("../..", import.meta.url).pathname
const world = JSON.parse(
  readFileSync(join(repo, "conformance/world.json"), "utf8"),
)
const SEED = JSON.stringify({
  Issue: [{
    id: "1a000000-0000-4000-8000-000000000001",
    identifier: "ENG-7",
    number: 7,
    team: "0c000000-0000-4000-8000-000000000001",
    state: "0d000000-0000-4000-8000-000000000002",
    title: "Old title",
    labels: [],
  }],
})

/**
 * `linear echo ...` prints its arguments, `linear sleep` hangs, and anything
 * else fails.
 */
const STUB = `#!/bin/sh
case "$1" in
  echo) shift; echo "$@" ;;
  sleep) exec sleep 10 ;;
  *) exit 1 ;;
esac
`

async function withStub(
  run: (dir: string, binary: string) => Promise<void>,
): Promise<void> {
  const dir = await mkdtemp(join(tmpdir(), "conformance-runner-test-"))
  const binary = join(dir, "linear")
  await writeFile(binary, STUB)
  await chmod(binary, 0o755)
  try {
    await run(dir, binary)
  } finally {
    await rm(dir, { recursive: true })
  }
}

async function runText(
  dir: string,
  binary: string,
  text: string,
  options: Partial<RunOptions> = {},
) {
  const path = join(dir, "case.txtar")
  await writeFile(path, text)
  const result = await runCase(parseCase(path, "case", text), {
    binary,
    world,
    update: false,
    timeoutMs: 10_000,
    ...options,
  })
  return { result, after: await readFile(path, "utf8") }
}

test("conformance runner - --update rewrites streams but keeps other failures failing", async () => {
  await withStub(async (dir, binary) => {
    const mixed = await runText(
      dir,
      binary,
      `-- run --\nlinear echo hi\n-- stdout --\nwrong\n-- mutations.json --\n{"issueUpdate": 1}\n`,
      { update: true },
    )
    assert.deepEqual(mixed.result.status, "fail")
    assert.ok(mixed.after.includes("-- stdout --\nhi\n"), mixed.after)

    const streamOnly = await runText(
      dir,
      binary,
      `-- run --\nlinear echo hi\n-- stdout --\nwrong\n`,
      { update: true },
    )
    assert.deepEqual(streamOnly.result.status, "pass")
    assert.ok(streamOnly.after.includes("-- stdout --\nhi\n"), streamOnly.after)

    const timeout = `-- run --\nlinear sleep\n-- stdout --\nwrong\n`
    const timedOut = await runText(dir, binary, timeout, {
      update: true,
      timeoutMs: 200,
    })
    assert.deepEqual(timedOut.result.status, "fail")
    assert.deepEqual(timedOut.after, timeout)
  })
})

test("conformance runner - state.json bindings reach later steps", async () => {
  await withStub(async (dir, binary) => {
    const { result } = await runText(
      dir,
      binary,
      `-- seed.json --\n${SEED}\n-- run --\nlinear echo first\n-- stdout --\nfirst\n-- state.json --\n{"Issue": [{"identifier": "{{=KEY}}"}]}\n-- run --\nlinear echo {{KEY}}\n-- stdout --\nENG-7\n`,
    )
    assert.deepEqual(result.status, "pass", result.messages.join("\n"))
  })
})

async function runMain(args: string[]) {
  const child = spawn(
    process.execPath,
    ["conformance/runner/main.ts", ...args],
    {
      cwd: repo,
      // Only what the runner needs; no Linear credential from the caller.
      env: {
        PATH: process.env.PATH ?? "",
        HOME: process.env.HOME ?? "",
      },
    },
  )
  const [code, , stderr] = await Promise.all([
    exitCode(child),
    collect(child.stdout),
    collect(child.stderr),
  ])
  return { code, stderr: new TextDecoder().decode(stderr) }
}

test("conformance runner - a filter that selects no cases fails", async () => {
  await withStub(async (_dir, binary) => {
    const { code, stderr } = await runMain([
      "--binary",
      binary,
      "--filter",
      "no-such-case",
    ])
    assert.deepEqual(code, 2)
    assert.ok(stderr.includes("selects no cases"), stderr)
  })
})
