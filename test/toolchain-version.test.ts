import assert from "node:assert/strict"
import { spawnSync } from "node:child_process"
import { readFile, stat } from "node:fs/promises"
import { test } from "node:test"

test("go.mod matches pinned go version in mise.toml", async () => {
  const mise = await readFile("mise.toml", "utf8")
  const miseMatch = mise.match(/^go\s*=\s*"([^"]+)"/m)
  if (miseMatch == null) {
    throw new Error("mise.toml lacks a pinned go version")
  }
  const goMod = await readFile("go.mod", "utf8")
  const modMatch = goMod.match(/^go\s+([0-9]+\.[0-9]+(?:\.[0-9]+)?)/m)
  if (modMatch == null) {
    throw new Error("go.mod lacks a go directive")
  }
  assert.deepEqual(
    modMatch[1],
    miseMatch[1],
    `go.mod (${modMatch[1]}) must match mise.toml go = "${miseMatch[1]}"`,
  )
})

test("mise native lock sidecars are tracked", async () => {
  const decoder = new TextDecoder()
  const result = spawnSync("mise", ["lock", "--sidecars", "--json"])
  assert.equal(result.status, 0, decoder.decode(result.stderr))
  const inventory: {
    lockfile: string
    sidecars: { path: string; graph: string }[]
  }[] = JSON.parse(decoder.decode(result.stdout))
  const lock = inventory.find(({ lockfile }) => lockfile === "mise.lock")
  assert.ok(lock, "mise.lock is missing from the native lock inventory")

  for (const { path, graph } of lock.sidecars) {
    assert.deepEqual(
      graph,
      "aube",
      "Add tracking checks for the new graph format",
    )
    const files = ["package.json", "aube-lock.yaml"].map((file) =>
      `${path}/${file}`
    )
    for (const file of files) {
      assert.ok(
        (await stat(file)).isFile(),
        `Native lock asset is not a file: ${file}`,
      )
    }
    const tracked = spawnSync("git", [
      "ls-files",
      "--error-unmatch",
      "--",
      ...files,
    ])
    assert.equal(tracked.status, 0, decoder.decode(tracked.stderr))
  }
})
