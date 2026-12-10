/**
 * Run the conformance cases against a `linear` executable.
 *
 *   node conformance/runner/main.ts --binary /abs/path/linear
 *   ... --filter issue/ --jobs 4 --update --slow
 *   ... --live kadoraba   (real API; needs LINEAR_KADORABA_API_KEY)
 */
import { spawn } from "node:child_process"
import { glob, mkdtemp, readFile, rm } from "node:fs/promises"
import { availableParallelism, tmpdir } from "node:os"
import { join, relative, resolve } from "node:path"
import { parseArgs } from "node:util"
import { type Case, parseCase } from "./case.ts"
import { collect, exitCode } from "./process.ts"
import { type CaseResult, runCase, type RunOptions } from "./run.ts"

const root = resolve(import.meta.dirname!, "..")

const usage =
  "usage: main.ts --binary <path> [--filter <text>] [--jobs <n>] [--update] [--live kadoraba]"
let args
try {
  args = parseArgs({
    options: {
      binary: { type: "string" },
      filter: { type: "string" },
      jobs: { type: "string" },
      live: { type: "string" },
      timeout: { type: "string" },
      update: { type: "boolean", default: false },
      verbose: { type: "boolean", default: false },
      slow: { type: "boolean", default: false },
    },
    allowPositionals: true,
  }).values
} catch (error) {
  console.error(`${(error as Error).message}\n${usage}`)
  process.exit(2)
}
if (args.binary == null) {
  console.error(usage)
  process.exit(2)
}
const binary = resolve(args.binary)

const cases: Case[] = []
for await (const entry of glob("cases/**/*.txtar", { cwd: root })) {
  const path = join(root, entry)
  const name = relative(join(root, "cases"), path).replace(/\.txtar$/, "")
  if (args.filter != null && !name.includes(args.filter)) continue
  cases.push(parseCase(path, name, await readFile(path, "utf8")))
}
cases.sort((a, b) => a.name.localeCompare(b.name))
if (cases.length === 0) {
  console.error(
    args.filter == null
      ? "no conformance cases found"
      : `--filter ${JSON.stringify(args.filter)} selects no cases`,
  )
  process.exit(2)
}

const options: RunOptions = {
  binary,
  world: JSON.parse(await readFile(join(root, "world.json"), "utf8")),
  vars: { TEAM: "ENG", OTHER_TEAM: "P38IT", RUN: "zrun" },
  update: args.update,
  slow: args.slow,
  timeoutMs: Number(args.timeout ?? 30_000),
}

if (args.live != null) {
  // Live runs create and delete issues, so they only ever target Kadoraba.
  if (args.live !== "kadoraba") {
    console.error("--live only accepts kadoraba")
    process.exit(2)
  }
  const apiKey = process.env.LINEAR_KADORABA_API_KEY
  if (apiKey == null || apiKey === "") {
    console.error("--live needs LINEAR_KADORABA_API_KEY")
    process.exit(2)
  }
  // Confirm the workspace with the exact executable before any write.
  const home = await mkdtemp(join(tmpdir(), "linear-conformance-whoami-"))
  const child = spawn(binary, ["auth", "whoami", "--json"], {
    env: {
      PATH: process.env.PATH ?? "",
      HOME: home,
      LINEAR_API_KEY: apiKey,
    },
    stdio: ["inherit", "pipe", "ignore"],
  })
  const [code, stdout] = await Promise.all([
    exitCode(child),
    collect(child.stdout),
  ])
  await rm(home, { recursive: true })
  const organization = code === 0
    ? JSON.parse(new TextDecoder().decode(stdout)).organization
    : undefined
  if (
    organization?.name !== "Kadoraba" && organization?.urlKey !== "kadoraba"
  ) {
    console.error(
      `refusing live run: executable reports workspace ${
        organization?.urlKey ?? "(none)"
      }, expected kadoraba`,
    )
    process.exit(2)
  }
  options.live = { apiKey }
  options.vars.RUN = `cf${Date.now().toString(36)}`
  options.update = false
}

const jobs = Number(
  args.jobs ?? (args.live != null ? 4 : availableParallelism()),
)
const results: CaseResult[] = []
let next = 0
const started = performance.now()
await Promise.all(
  Array.from({ length: Math.max(1, jobs) }, async () => {
    while (next < cases.length) {
      const testCase = cases[next++]
      let result: CaseResult
      try {
        result = await runCase(testCase, options)
      } catch (error) {
        result = {
          name: testCase.name,
          status: "fail",
          messages: [String((error as Error).stack ?? error)],
          durationMs: 0,
        }
      }
      results.push(result)
      const mark =
        { pass: "ok  ", fail: "FAIL", skip: "skip", gap: "GAP " }[result.status]
      if (result.status !== "pass" || args.verbose || result.updated) {
        console.log(`${mark} ${result.name} (${result.durationMs}ms)`)
        for (const message of result.messages) {
          console.log(message.replace(/^/gm, "     "))
        }
      }
    }
  }),
)

const count = (status: CaseResult["status"]) =>
  results.filter((r) => r.status === status).length
const liveNotRun = options.live == null ? cases.filter((c) => c.live).length : 0
console.log(
  `\n${count("pass")} passed, ${count("fail")} failed, ${
    count("gap")
  } fake gaps, ${
    count("skip")
  } skipped, ${liveNotRun} live-not-run (${cases.length} cases, ${jobs} jobs, ${
    ((performance.now() - started) / 1000).toFixed(1)
  }s)`,
)
// Let stdout drain before exiting.
process.exitCode = count("fail") + count("gap") > 0 ? 1 : 0
