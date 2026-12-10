/**
 * Run the executable on a pseudo-terminal and drive it like a user.
 *
 * A `tty` section is a script of `expect <text>` lines, which wait until the
 * terminal shows the text, and `send <keys>` lines, which type keys. Keys may
 * use \r, \n, \t, \e (escape), \xHH and \\. The pseudo-terminal comes from the
 * system `script` utility (util-linux or BSD), started through bash; stdout
 * and stderr share it, so the transcript is reported as stdout with terminal
 * control sequences removed.
 */
import { spawn } from "node:child_process"
import { once } from "node:events"
import { collect, exitCode } from "./process.ts"

export interface TtyOutput {
  code: number
  stdout: string
  stderr: string
  timedOut: boolean
  problem?: string
}

const EXPECT_TIMEOUT_MS = 10_000

export function decodeKeys(text: string): string {
  return text.replace(
    /\\(r|n|t|e|\\|x([0-9a-fA-F]{2}))/g,
    (_, c: string, hex?: string) => {
      if (hex != null) return String.fromCharCode(parseInt(hex, 16))
      return { r: "\r", n: "\n", t: "\t", e: "\x1b", "\\": "\\" }[c]!
    },
  )
}

const ESC = "\u001b"
const BEL = "\u0007"
// Built from strings: lint rejects control characters in regex literals.
const OSC = new RegExp(`${ESC}\\][^${BEL}${ESC}]*(?:${BEL}|${ESC}\\\\)`, "g")
const CSI = new RegExp(`${ESC}\\[[0-9;?]*[ -/]*[@-~]`, "g")
const OTHER_ESCAPE = new RegExp(`${ESC}[@-_]`, "g")

/** Remove terminal control sequences and normalize line endings. */
export function cleanTranscript(raw: string): string {
  return raw
    .replace(OSC, "")
    .replace(CSI, "")
    .replace(OTHER_ESCAPE, "")
    .replace(/\r\n/g, "\n")
    .replace(/\r/g, "\n")
}

function shellQuote(word: string): string {
  return `'${word.replaceAll("'", `'\\''`)}'`
}

export function ttySupported(): boolean {
  return process.platform === "linux" || process.platform === "darwin"
}

export async function executeTty(
  binary: string,
  argv: string[],
  env: Record<string, string>,
  cwd: string,
  script: string,
  timeoutMs: number,
): Promise<TtyOutput> {
  // A fixed terminal size keeps prompt layout reproducible.
  const command = `stty cols 120 rows 40; exec ${
    [binary, ...argv].map(shellQuote).join(" ")
  }`
  const args = process.platform === "linux"
    ? ["-qec", command, "/dev/null"]
    : ["-q", "/dev/null", "sh", "-c", command]
  const signal = AbortSignal.timeout(timeoutMs)
  // Node connects a child's stdin through a socket, which BSD script rejects
  // ("tcgetattr/ioctl: Operation not supported on socket"; FIFOs fail the
  // same way). bash relays stdin through an anonymous pipe and then becomes
  // script, so killing the child still kills script.
  const child = spawn(
    "bash",
    ["-c", 'exec script "$@" < <(exec cat)', "bash", ...args],
    {
      cwd,
      // A pseudo-terminal advertises a real terminal type, whatever the pipes had.
      env: { ...env, TERM: "xterm-256color" },
      stdio: ["pipe", "pipe", "pipe"],
      signal,
    },
  )
  child.stdin.on("error", () => {})
  // A child that cannot start fails this step instead of the whole run.
  await once(child, "spawn")
  const status = exitCode(child)
  const stderr = collect(child.stderr)

  let raw = ""
  const decoder = new TextDecoder()
  const reading = (async () => {
    for await (const chunk of child.stdout) {
      raw += decoder.decode(chunk, { stream: true })
    }
  })()
  let problem: string | undefined
  let cursor = 0
  for (const line of script.split("\n")) {
    if (line.trim() === "") continue
    const [verb, ...rest] = line.split(" ")
    const text = rest.join(" ")
    if (verb === "expect") {
      const deadline = Date.now() + EXPECT_TIMEOUT_MS
      let index = -1
      while ((index = cleanTranscript(raw).indexOf(text, cursor)) < 0) {
        if (Date.now() > deadline || signal.aborted) break
        await new Promise((resolve) => setTimeout(resolve, 25))
      }
      if (index < 0) {
        problem = `tty: did not see ${JSON.stringify(text)}`
        break
      }
      cursor = index + text.length
      // Let the prompt switch the terminal to raw mode before typing.
      await new Promise((resolve) => setTimeout(resolve, 50))
    } else if (verb === "send") {
      try {
        // The relay outlives script, so a write alone would not fail.
        if (child.exitCode != null || child.signalCode != null) {
          throw new Error("exited")
        }
        await new Promise<void>((resolve, reject) =>
          child.stdin.write(
            decodeKeys(text),
            (error) => error == null ? resolve() : reject(error),
          )
        )
        // One key per terminal read, as when a person types.
        await new Promise((resolve) => setTimeout(resolve, 30))
      } catch {
        problem = `tty: the executable exited before ${
          JSON.stringify(text)
        } was sent`
        break
      }
    } else {
      problem = `tty: unknown line ${JSON.stringify(line)}`
      break
    }
  }
  if (problem != null) {
    try {
      child.kill("SIGKILL")
    } catch { /* already exited */ }
  }
  child.stdin.end()
  const code = await status
  await reading
  await stderr
  return {
    code,
    stdout: cleanTranscript(raw),
    stderr: "",
    timedOut: signal.aborted,
    problem,
  }
}
