import type { ChildProcess } from "node:child_process"
import { constants } from "node:os"
import type { Readable } from "node:stream"

/**
 * The child's exit code once its output has closed. A child killed by a
 * signal reports 128 plus the signal number, as a shell does. A child that
 * cannot start rejects; one stopped by its abort signal does not.
 */
export function exitCode(child: ChildProcess): Promise<number> {
  return new Promise((resolve, reject) => {
    child.on("error", (error) => {
      if (error.name !== "AbortError") reject(error)
    })
    child.on("close", (code, signal) => {
      resolve(code ?? 128 + (signal == null ? 0 : constants.signals[signal]))
    })
  })
}

/** Everything a stream yields, as bytes. */
export async function collect(stream: Readable): Promise<Buffer> {
  return Buffer.concat(await stream.toArray())
}
