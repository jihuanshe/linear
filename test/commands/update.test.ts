import {
  assertEquals,
  assertMatch,
  assertNotMatch,
  assertRejects,
  assertStringIncludes,
  assertThrows,
} from "@std/assert"
import { encodeHex } from "@std/encoding/hex"
import { fromFileUrl, join } from "@std/path"
import {
  getSelfUpdateAssetName,
  isMiseManagedInstallation,
  updateStandaloneInstallation,
  updateWithMise,
} from "../../src/commands/update.ts"
import { CliError } from "../../src/utils/errors.ts"

async function writeExecutable(path: string, content: string): Promise<void> {
  await Deno.writeTextFile(path, content)
  if (Deno.build.os !== "windows") await Deno.chmod(path, 0o755)
}

async function sha256(data: Uint8Array<ArrayBuffer>): Promise<string> {
  return encodeHex(
    new Uint8Array(await crypto.subtle.digest("SHA-256", data)),
  )
}

Deno.test("update - selects release asset for each supported target", () => {
  assertEquals(
    getSelfUpdateAssetName("aarch64-apple-darwin"),
    "linear-self-update-aarch64-apple-darwin",
  )
  assertEquals(
    getSelfUpdateAssetName("x86_64-pc-windows-msvc"),
    "linear-self-update-x86_64-pc-windows-msvc.exe",
  )
  assertThrows(
    () => getSelfUpdateAssetName("riscv64-unknown-linux-gnu"),
    CliError,
    "Unsupported self-update target",
  )
})

Deno.test("update - detects the selected mise executable by identity", async () => {
  const root = await Deno.makeTempDir()
  try {
    const executable = join(root, "linear")
    const mise = join(root, "mise")
    await writeExecutable(executable, "old binary")
    await writeExecutable(
      mise,
      `#!/bin/sh\nprintf '%s\\n' '${executable}'\n`,
    )

    assertEquals(
      await isMiseManagedInstallation({
        executablePath: executable,
        miseExecutable: mise,
        miseInstallRoots: [],
      }),
      true,
    )
  } finally {
    await Deno.remove(root, { recursive: true })
  }
})

Deno.test("update - does not confuse an activated mise with ownership", async () => {
  const root = await Deno.makeTempDir()
  try {
    const executable = join(root, "standalone-linear")
    const selected = join(root, "mise-linear")
    const mise = join(root, "mise")
    await writeExecutable(executable, "standalone")
    await writeExecutable(selected, "managed")
    await writeExecutable(
      mise,
      `#!/bin/sh\nprintf '%s\\n' '${selected}'\n`,
    )

    assertEquals(
      await isMiseManagedInstallation({
        executablePath: executable,
        miseExecutable: mise,
        miseInstallRoots: [],
      }),
      false,
    )
  } finally {
    await Deno.remove(root, { recursive: true })
  }
})

Deno.test("update - never treats a likely mise install as standalone", async () => {
  const root = await Deno.makeTempDir()
  try {
    const installs = join(root, "mise", "installs")
    const executable = join(installs, "linear", "1", "bin", "linear")
    await Deno.mkdir(join(installs, "linear", "1", "bin"), {
      recursive: true,
    })
    await writeExecutable(executable, "managed")

    const error = await assertRejects(
      () =>
        isMiseManagedInstallation({
          executablePath: executable,
          miseExecutable: join(root, "missing-mise"),
          miseInstallRoots: [installs],
        }),
      CliError,
      "mise is unavailable",
    )
    assertStringIncludes(error.suggestion ?? "", "mise up")
  } finally {
    await Deno.remove(root, { recursive: true })
  }
})

Deno.test("update - explains a stale mise executable selection", async () => {
  const root = await Deno.realPath(await Deno.makeTempDir())
  try {
    const installs = join(root, "mise", "installs")
    const executable = join(installs, "linear", "1", "bin", "linear")
    const selected = join(installs, "linear", "2", "bin", "linear")
    const mise = join(root, "mise-bin")
    await Deno.mkdir(join(installs, "linear", "1", "bin"), {
      recursive: true,
    })
    await Deno.mkdir(join(installs, "linear", "2", "bin"), {
      recursive: true,
    })
    await writeExecutable(executable, "stale")
    await writeExecutable(selected, "selected")
    await writeExecutable(
      mise,
      `#!/bin/sh\nprintf '%s\\n' '${selected}'\n`,
    )

    const error = await assertRejects(
      () =>
        isMiseManagedInstallation({
          executablePath: executable,
          miseExecutable: mise,
          miseInstallRoots: [installs],
        }),
      CliError,
      "different mise version is active",
    )
    assertStringIncludes(
      error.suggestion ?? "",
      `Current executable: ${executable}`,
    )
    assertStringIncludes(error.suggestion ?? "", `mise selection: ${selected}`)
    assertStringIncludes(
      error.suggestion ?? "",
      "mise exec -- linear version --json",
    )
    assertStringIncludes(error.suggestion ?? "", "refresh PATH")
    assertStringIncludes(error.suggestion ?? "", "type -a linear")
    assertStringIncludes(error.suggestion ?? "", "cannot refresh the parent")
    assertStringIncludes(error.suggestion ?? "", "mise exec -- linear ...")
  } finally {
    await Deno.remove(root, { recursive: true })
  }
})

Deno.test("update - passes explicit bump intent to mise", async () => {
  if (Deno.build.os === "windows") return
  const root = await Deno.makeTempDir()
  try {
    const mise = join(root, "mise")
    const argsFile = join(root, "args")
    await writeExecutable(
      mise,
      `#!/bin/sh\nprintf '%s\\n' "$@" > '${argsFile}'\n`,
    )

    await updateWithMise(mise, true)
    assertEquals(
      await Deno.readTextFile(argsFile),
      "up\n--bump\ngithub:jihuanshe/linear\n",
    )
  } finally {
    await Deno.remove(root, { recursive: true })
  }
})

/** Fake mise that records `up` arguments and answers `outdated` with JSON. */
async function writeFakeMise(
  root: string,
  outdatedJson: string,
): Promise<{ mise: string; argsFile: string; outdatedArgsFile: string }> {
  const mise = join(root, "mise")
  const argsFile = join(root, "args")
  const outdatedArgsFile = join(root, "outdated-args")
  await writeExecutable(
    mise,
    `#!/bin/sh
if [ "$1" = outdated ]; then
  printf '%s\\n' "$@" > '${outdatedArgsFile}'
  cat <<'JSON'
${outdatedJson}
JSON
  exit 0
fi
printf '%s\\n' "$@" > '${argsFile}'
`,
  )
  return { mise, argsFile, outdatedArgsFile }
}

Deno.test("update - gives activation guidance after mise succeeds", async () => {
  if (Deno.build.os === "windows") return
  const root = await Deno.makeTempDir()
  const output: string[] = []
  const originalLog = console.log
  try {
    const { mise, argsFile, outdatedArgsFile } = await writeFakeMise(root, "{}")
    console.log = (...args: unknown[]) => output.push(args.join(" "))

    await updateWithMise(mise)

    assertEquals(
      await Deno.readTextFile(argsFile),
      "up\ngithub:jihuanshe/linear\n",
    )
    assertEquals(
      await Deno.readTextFile(outdatedArgsFile),
      "outdated\n--bump\n--json\ngithub:jihuanshe/linear\n",
    )
    const guidance = output.join("\n")
    assertStringIncludes(guidance, "current shell may still resolve")
    assertStringIncludes(guidance, "refresh PATH")
    assertStringIncludes(guidance, "type -a linear")
    assertStringIncludes(guidance, "mise exec -- linear ...")
    assertStringIncludes(guidance, "mise exec -- linear version --json")
  } finally {
    console.log = originalLog
    await Deno.remove(root, { recursive: true })
  }
})

Deno.test("update - rejects a mise update held back by a pinned version", async () => {
  if (Deno.build.os === "windows") return
  const root = await Deno.makeTempDir()
  const output: string[] = []
  const originalLog = console.log
  try {
    const { mise } = await writeFakeMise(
      root,
      JSON.stringify({
        "github:jihuanshe/linear": {
          name: "github:jihuanshe/linear",
          requested: "0.0.1-g1234567",
          current: "0.0.1-g1234567",
          bump: "0.0.2-gabcdef0",
          latest: "0.0.2-gabcdef0",
          source: {
            type: "mise.toml",
            path: "/home/me/.config/mise/config.toml",
          },
        },
      }),
    )
    console.log = (...args: unknown[]) => output.push(args.join(" "))

    const error = await assertRejects(
      () => updateWithMise(mise),
      CliError,
      'mise kept Linear CLI at 0.0.1-g1234567; 0.0.2-gabcdef0 is outside the configured version "0.0.1-g1234567"',
    )
    const suggestion = error.suggestion ?? ""
    assertStringIncludes(suggestion, "/home/me/.config/mise/config.toml")
    assertStringIncludes(suggestion, "linear update --bump")
    assertStringIncludes(
      suggestion,
      '"github:jihuanshe/linear" = { version = "latest", minimum_release_age = "0s" }',
    )
    assertEquals(output, [])
  } finally {
    console.log = originalLog
    await Deno.remove(root, { recursive: true })
  }
})

Deno.test("update - names an attestation trust root failure only from mise's final error", async () => {
  if (Deno.build.os === "windows") return
  const root = await Deno.makeTempDir()
  try {
    const debugTufLine =
      "DEBUG GitHub attestation verification method failed; continuing with other attestations: could not load the TUF trust root needed to verify the signature"
    const trustRootLine =
      "GitHub artifact attestations verification error for github:jihuanshe/linear@0.0.2: Verification failed: Trust root error: TUF error: TUF repository load failed: transport error"
    for (
      const [stderr, message] of [
        [
          `mise ✗ github:jihuanshe/linear@0.0.2  failed: ${trustRootLine}`,
          "failed to load the Sigstore trust root",
        ],
        [
          [
            debugTufLine,
            `mise ✗ github:jihuanshe/linear@0.0.2  7.6s · failed: ${trustRootLine}`,
            `mise ERROR Failed to install github:jihuanshe/linear@latest: ${trustRootLine}`,
            "mise ERROR Version: 2026.12.3 macos-arm64 (2026-12-04)",
            "mise ERROR Run with --verbose or MISE_VERBOSE=1 for more information",
            "installation failed; previous lockfiles were preserved",
          ].join("\n"),
          "failed to load the Sigstore trust root",
        ],
        [
          [
            debugTufLine,
            "Error:",
            "   0: Failed to install github:jihuanshe/linear@latest: GitHub artifact attestations verification error",
            "   1: Trust root error: TUF error: TUF repository load failed",
            "",
            "Location:",
            "   src/toolset/toolset_install.rs:682",
            "DEBUG exiting with code: 1",
          ].join("\n"),
          "failed to load the Sigstore trust root",
        ],
        [
          `mise \x1b[31mERROR\x1b[0m Failed to install github:jihuanshe/linear@latest: ${trustRootLine}`,
          "failed to load the Sigstore trust root",
        ],
        [
          "mise ERROR GitHub artifact attestations verification error: no attestation found",
          "mise exited with status 1",
        ],
        [
          [
            "INFO  github:jihuanshe/linear@0.0.2 [2/3] verify GitHub artifact attestations",
            debugTufLine,
            "INFO  github:jihuanshe/linear@0.0.2 verified GitHub artifact attestations",
            "mise ✗ github:jihuanshe/linear@0.0.2  failed: No space left on device",
            "mise ERROR Failed to install github:jihuanshe/linear@latest: No space left on device",
          ].join("\n"),
          "mise exited with status 1",
        ],
        [
          [
            debugTufLine,
            "Error:",
            "   0: Failed to install github:jihuanshe/linear@latest: No space left on device",
            "DEBUG exiting with code: 1",
          ].join("\n"),
          "mise exited with status 1",
        ],
        [
          [
            "mise ERROR GitHub artifact attestations verification error: no attestation found",
            "mise ERROR TUF cache directory is not writable",
          ].join("\n"),
          "mise exited with status 1",
        ],
      ]
    ) {
      const mise = join(root, "mise")
      const stderrFile = join(root, "stderr.txt")
      await Deno.writeTextFile(stderrFile, `${stderr}\n`)
      await writeExecutable(
        mise,
        `#!/bin/sh\ncat '${stderrFile}' >&2\nexit 1\n`,
      )
      for (const bump of [false, true]) {
        const error = await assertRejects(
          () => updateWithMise(mise, bump),
          CliError,
          message,
        )
        const suggestion = error.suggestion ?? ""
        if (message.startsWith("failed")) {
          assertStringIncludes(suggestion, "tuf-repo-cdn.sigstore.dev")
          assertStringIncludes(suggestion, "version is unchanged")
          assertStringIncludes(
            suggestion,
            bump ? "`linear update --bump`" : "`linear update`",
          )
          assertStringIncludes(
            suggestion,
            bump
              ? "`MISE_VERBOSE=1 mise up --bump github:jihuanshe/linear`"
              : "`MISE_VERBOSE=1 mise up github:jihuanshe/linear`",
          )
          if (!bump) assertNotMatch(suggestion, /--bump/)
        } else {
          assertStringIncludes(
            suggestion,
            bump
              ? "`mise up --bump github:jihuanshe/linear`"
              : "`mise up github:jihuanshe/linear`",
          )
        }
      }
    }
  } finally {
    await Deno.remove(root, { recursive: true })
  }
})

Deno.test("update - an explicit bump skips the pinned version check", async () => {
  if (Deno.build.os === "windows") return
  const root = await Deno.makeTempDir()
  const originalLog = console.log
  try {
    const { mise, outdatedArgsFile } = await writeFakeMise(root, "{}")
    console.log = () => {}

    await updateWithMise(mise, true)

    assertEquals(
      await Deno.stat(outdatedArgsFile).then(() => true, () => false),
      false,
    )
  } finally {
    console.log = originalLog
    await Deno.remove(root, { recursive: true })
  }
})

interface ReleaseServerOptions {
  version: string
  assetName: string
  binary: Uint8Array<ArrayBuffer>
  checksum?: string
}

function startReleaseServer(options: ReleaseServerOptions) {
  let origin = ""
  const server = Deno.serve(
    {
      hostname: "127.0.0.1",
      port: 0,
      onListen({ hostname, port }) {
        origin = `http://${hostname}:${port}`
      },
    },
    (request) => {
      const url = new URL(request.url)
      if (url.pathname === "/releases/latest") {
        return Response.redirect(
          `${origin}/releases/tag/${options.version}`,
          302,
        )
      }
      if (url.pathname === `/releases/tag/${options.version}`) {
        return new Response(null, { status: 200 })
      }
      if (
        url.pathname ===
          `/releases/download/${options.version}/${options.assetName}.sha256`
      ) {
        return new Response(
          `${options.checksum ?? "0".repeat(64)}  ${options.assetName}\n`,
        )
      }
      if (
        url.pathname ===
          `/releases/download/${options.version}/${options.assetName}`
      ) {
        return new Response(options.binary)
      }
      return new Response("not found", { status: 404 })
    },
  )
  return { server, releasesUrl: `${origin}/releases` }
}

Deno.test("update - replaces a standalone binary after checksum validation", async () => {
  const root = await Deno.makeTempDir()
  const assetName = "linear-self-update-x86_64-unknown-linux-gnu"
  const binary = new TextEncoder().encode("new binary")
  const release = startReleaseServer({
    version: "0.0.2-gabcdef0",
    assetName,
    binary,
    checksum: await sha256(binary),
  })
  try {
    const executable = join(root, "linear")
    await writeExecutable(executable, "old binary")

    const result = await updateStandaloneInstallation({
      executablePath: executable,
      currentVersion: "0.0.1-g1234567",
      target: "x86_64-unknown-linux-gnu",
      os: "linux",
      releasesUrl: release.releasesUrl,
    })

    assertEquals(result, { updated: true, version: "0.0.2-gabcdef0" })
    assertEquals(await Deno.readTextFile(executable), "new binary")
  } finally {
    await release.server.shutdown()
    await Deno.remove(root, { recursive: true })
  }
})

Deno.test("update - checksum mismatch preserves a standalone binary", async () => {
  const root = await Deno.makeTempDir()
  const assetName = "linear-self-update-x86_64-unknown-linux-gnu"
  const binary = new TextEncoder().encode("new binary")
  const release = startReleaseServer({
    version: "0.0.2-gabcdef0",
    assetName,
    binary,
  })
  try {
    const executable = join(root, "linear")
    await writeExecutable(executable, "old binary")

    const error = await assertRejects(
      () =>
        updateStandaloneInstallation({
          executablePath: executable,
          currentVersion: "0.0.1-g1234567",
          target: "x86_64-unknown-linux-gnu",
          os: "linux",
          releasesUrl: release.releasesUrl,
        }),
      CliError,
      "Checksum mismatch",
    )
    assertStringIncludes(error.suggestion ?? "", "was not changed")
    assertEquals(await Deno.readTextFile(executable), "old binary")
  } finally {
    await release.server.shutdown()
    await Deno.remove(root, { recursive: true })
  }
})

Deno.test("update - development entry point refuses self-update", async () => {
  const main = fromFileUrl(new URL("../../src/main.ts", import.meta.url))
  const result = await new Deno.Command(Deno.execPath(), {
    args: ["run", "--allow-all", "--quiet", main, "update"],
    stdout: "piped",
    stderr: "piped",
    clearEnv: true,
    env: {
      HOME: Deno.env.get("HOME") ?? "",
      PATH: Deno.env.get("PATH") ?? "",
      NO_COLOR: "1",
    },
  }).output()

  assertEquals(result.code, 1)
  assertEquals(new TextDecoder().decode(result.stdout), "")
  assertMatch(
    new TextDecoder().decode(result.stderr),
    /Development builds cannot update themselves/,
  )
})
