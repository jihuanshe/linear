/**
 * Conformance runner outcomes that no case can observe: what --update keeps
 * failing, bindings, readbacks, unreported live leftovers, empty filters and
 * the live workspace check. A stub executable stands in for `linear`, so
 * nothing here reaches Linear.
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
 * `linear echo ...` prints its arguments, `linear sleep` hangs, `linear hang`
 * prints "ok" and exits 0 once terminated,
 * `linear auth whoami --json` reports the workspace named by LINEAR_API_KEY,
 * and anything else fails.
 */
const STUB = `#!/bin/sh
case "$1" in
  echo) shift; echo "$@" ;;
  sleep) exec sleep 10 ;;
  hang) trap 'exit 0' TERM; echo ok; sleep 10 >/dev/null 2>&1 & wait ;;
  auth) printf '{"organization":{"name":"%s","urlKey":"%s"}}\\n' "$LINEAR_API_KEY" "$LINEAR_API_KEY" ;;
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
    vars: { TEAM: "ENG", RUN: "zrun" },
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

test("conformance runner - readbacks check what cleanup left", async () => {
  await withStub(async (dir, binary) => {
    const base =
      `-- run --\nlinear echo ISSUE-1\n-- stdout --\n{{=ISSUE}}\n-- cleanup --\nlinear echo deleted\n`
    const matches = await runText(
      dir,
      binary,
      `${base}-- readback --\nlinear echo gone {{ISSUE}}\n-- stdout --\ngone ISSUE-1\n`,
    )
    assert.deepEqual(matches.result.status, "pass")
    for (
      const readback of [
        `-- readback --\nlinear echo gone {{ISSUE}}\n-- stdout --\nstill there\n`,
        `-- readback --\nlinear echo gone {{TYPO}}\n-- stdout --\n{{*}}\n`,
      ]
    ) {
      const { result } = await runText(dir, binary, base + readback)
      assert.deepEqual(result.status, "fail", readback)
      const messages = result.messages.join("\n")
      assert.ok(messages.includes("readback"), messages)
    }
    // Matching output and exit code do not count once the readback timed out.
    const hung = await runText(
      dir,
      binary,
      `-- run --\nlinear echo hi\n-- stdout --\nhi\n-- readback --\nlinear hang\n-- stdout --\nok\n`,
      { timeoutMs: 300 },
    )
    assert.deepEqual(hung.result.status, "fail")
    const messages = hung.result.messages.join("\n")
    assert.ok(messages.includes("timed out"), messages)
  })
})

test("conformance runner - live cleanup that cannot run is reported with the run prefix", async () => {
  await withStub(async (dir, binary) => {
    const { result } = await runText(
      dir,
      binary,
      `live: true\n-- run --\nlinear create\n-- stdout.json --\n{"id": "{{=ISSUE}}"}\n-- cleanup --\nlinear delete {{ISSUE}}\n`,
      { live: { apiKey: "stub" } },
    )
    assert.deepEqual(result.status, "fail")
    const messages = result.messages.join("\n")
    assert.ok(messages.includes("cleanup skipped"), messages)
    assert.ok(messages.includes("zrun"), messages)
  })
})

async function runMain(args: string[], env: Record<string, string> = {}) {
  const child = spawn(
    process.execPath,
    ["conformance/runner/main.ts", ...args],
    {
      cwd: repo,
      // Only what the runner needs; no Linear credential from the caller.
      env: {
        PATH: process.env.PATH ?? "",
        HOME: process.env.HOME ?? "",
        ...env,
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

test("conformance runner - live runs refuse any workspace but Kadoraba", async () => {
  await withStub(async (_dir, binary) => {
    // The stub reports the workspace named by the key it receives, so this
    // credential belongs to "other" and the caller names that workspace.
    const named = await runMain(["--binary", binary, "--live", "other"], {
      LINEAR_KADORABA_API_KEY: "other",
    })
    assert.deepEqual(named.code, 2)
    const reported = await runMain(["--binary", binary, "--live", "kadoraba"], {
      LINEAR_KADORABA_API_KEY: "other",
    })
    assert.deepEqual(reported.code, 2)
    assert.ok(reported.stderr.includes("reports workspace other"))
  })
})
