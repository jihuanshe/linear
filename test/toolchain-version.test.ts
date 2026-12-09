import { assert, assertEquals } from "@std/assert"

Deno.test("go.mod matches pinned go version in mise.toml", async () => {
  const mise = await Deno.readTextFile("mise.toml")
  const miseMatch = mise.match(/^go\s*=\s*"([^"]+)"/m)
  if (miseMatch == null) {
    throw new Error("mise.toml lacks a pinned go version")
  }
  const goMod = await Deno.readTextFile("go.mod")
  const modMatch = goMod.match(/^go\s+([0-9]+\.[0-9]+(?:\.[0-9]+)?)/m)
  if (modMatch == null) {
    throw new Error("go.mod lacks a go directive")
  }
  assertEquals(
    modMatch[1],
    miseMatch[1],
    `go.mod (${modMatch[1]}) must match mise.toml go = "${miseMatch[1]}"`,
  )
})

Deno.test("mise native lock sidecars are tracked", async () => {
  const decoder = new TextDecoder()
  const result = await new Deno.Command("mise", {
    args: ["lock", "--sidecars", "--json"],
  }).output()
  assertEquals(result.code, 0, decoder.decode(result.stderr))
  const inventory: {
    lockfile: string
    sidecars: { path: string; graph: string }[]
  }[] = JSON.parse(decoder.decode(result.stdout))
  const lock = inventory.find(({ lockfile }) => lockfile === "mise.lock")
  assert(lock, "mise.lock is missing from the native lock inventory")

  for (const { path, graph } of lock.sidecars) {
    assertEquals(graph, "aube", "Add tracking checks for the new graph format")
    const files = ["package.json", "aube-lock.yaml"].map((file) =>
      `${path}/${file}`
    )
    for (const file of files) {
      assert(
        (await Deno.stat(file)).isFile,
        `Native lock asset is not a file: ${file}`,
      )
    }
    const tracked = await new Deno.Command("git", {
      args: ["ls-files", "--error-unmatch", "--", ...files],
    }).output()
    assertEquals(tracked.code, 0, decoder.decode(tracked.stderr))
  }
})
