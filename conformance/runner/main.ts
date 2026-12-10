/**
 * Run the conformance cases against a `linear` executable.
 *
 *   node conformance/runner/main.ts --binary /abs/path/linear
 *   ... --filter issue/ --jobs 4 --update
 */
import { glob, readFile } from "node:fs/promises"
import { availableParallelism } from "node:os"
import { join, relative, resolve } from "node:path"
import { parseArgs } from "node:util"
import { type Case, parseCase } from "./case.ts"
import { type CaseResult, runCase, type RunOptions } from "./run.ts"

const root = resolve(import.meta.dirname!, "..")

const usage =
  "usage: main.ts --binary <path> [--filter <text>] [--jobs <n>] [--update]"
let args
try {
  args = parseArgs({
    options: {
      binary: { type: "string" },
      filter: { type: "string" },
      jobs: { type: "string" },
      timeout: { type: "string" },
      update: { type: "boolean", default: false },
      verbose: { type: "boolean", default: false },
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
  update: args.update,
  timeoutMs: Number(args.timeout ?? 30_000),
}

const jobs = Number(args.jobs ?? availableParallelism())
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
      const mark = { pass: "ok  ", fail: "FAIL", gap: "GAP " }[result.status]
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
console.log(
  `\n${count("pass")} passed, ${count("fail")} failed, ${
    count("gap")
  } fake gaps (${cases.length} cases, ${jobs} jobs, ${
    ((performance.now() - started) / 1000).toFixed(1)
  }s)`,
)
// Let stdout drain before exiting.
process.exitCode = count("fail") + count("gap") > 0 ? 1 : 0
