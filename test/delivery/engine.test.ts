import { assertEquals, assertRejects, assertStringIncludes } from "@std/assert"
import { join } from "@std/path"
import { stub } from "@std/testing/mock"
import {
  type ApplyContext,
  applyManifest,
  planManifest,
} from "../../src/delivery/engine.ts"
import {
  checkpointPath,
  loadCheckpoint,
} from "../../src/delivery/checkpoint.ts"
import {
  type LoadedManifest,
  loadManifest,
} from "../../src/delivery/manifest.ts"
import {
  errorResult,
  ValidationError,
  WriteError,
} from "../../src/utils/errors.ts"
import { formatPlan } from "../../src/commands/issue/issue-plan.ts"
import {
  connection,
  create,
  fixture,
  issue,
  LABEL,
  manifest,
  OTHER_LABEL,
  OTHER_TEAM,
  OTHER_USER,
  STATE,
  update,
  USER,
  WORKSPACE,
} from "./fixture.ts"

const apply = (
  loaded: LoadedManifest,
  options: Partial<Omit<ApplyContext, "loaded">> = {},
) =>
  applyManifest({
    loaded,
    verificationTimeoutMs: 1000,
    verificationDelay: () => Promise.resolve(),
    ...options,
  })

Deno.test("delivery production plan is read-only and CLI apply exposes one machine result", async () => {
  const original = issue()
  const f = await fixture({ issues: [original] })
  try {
    const loaded = await f.load(manifest([update(original)]))
    const plan = await planManifest({ loaded })
    assertEquals(plan.status, "ready")
    assertEquals(plan.issues[0].fields[0].verdict, "write")
    assertEquals(f.mutations().length, 0)
    assertEquals(await loadCheckpoint(f.path), null)
    const cliPlan = await f.cli("plan")
    assertEquals(cliPlan.success, true, cliPlan.stderr)
    assertEquals(cliPlan.json().status, "ready")
    assertEquals(await loadCheckpoint(f.path), null)
    assertEquals(
      (await Array.fromAsync(Deno.readDir(f.dir))).map((entry) => entry.name),
      ["delivery.json"],
      "plan must not create a lock, ledger or temporary file",
    )
    const cliApply = await f.cli("apply")
    assertEquals(cliApply.success, true, cliApply.stdout + cliApply.stderr)
    assertEquals(cliApply.json().ok, true)
    assertEquals(cliApply.json().effect, "applied")
    assertEquals(cliApply.json().data.status, "completed")
    assertEquals(f.mutations().length, 1)
  } finally {
    await f.cleanup()
  }
})

for (const assignee of ["", " \n"]) {
  Deno.test(`dedicated writes and delivery reject explicit blank assignee ${JSON.stringify(assignee)} instead of defaulting to self`, async () => {
    const original = issue()
    const f = await fixture({ issues: [original] })
    try {
      await f.write(manifest([{
        operation: "create",
        set: { title: "Explicit assignee", team: "ENG", assignee },
      }]))
      const commands = [
        [
          "create",
          "--title",
          "Explicit assignee",
          "--team",
          "ENG",
          "--assignee",
          assignee,
          "--no-interactive",
        ],
        [
          "update",
          original.identifier,
          "--title",
          "Changed",
          "--assignee",
          assignee,
          "--unprotected",
        ],
        ["plan", "--file", f.path],
        ["apply", "--file", f.path, "--confirm-workspace", WORKSPACE.urlKey],
      ]
      for (const args of commands) {
        const result = await new Deno.Command(Deno.execPath(), {
          args: [
            "run",
            "--allow-all",
            "--quiet",
            "src/main.ts",
            "issue",
            ...args,
            "--json",
          ],
          env: {
            LINEAR_GRAPHQL_ENDPOINT: f.server.getEndpoint(),
            LINEAR_API_KEY: "test-token",
            LINEAR_ISSUE_CREATE_ASSIGN_SELF: "always",
            NO_COLOR: "1",
          },
          stdin: "null",
          stdout: "piped",
          stderr: "piped",
        }).output()
        const stdout = new TextDecoder().decode(result.stdout)
        assertEquals(result.code, 1, stdout)
        assertStringIncludes(stdout, "User reference cannot be empty")
        assertEquals(
          JSON.parse(stdout).effect,
          args[0] === "plan" ? undefined : "none",
        )
      }
      assertEquals(f.mutations(), [])
      assertEquals(f.queries("GetViewerId"), [])
    } finally {
      await f.cleanup()
    }
  })
}

Deno.test("delivery plan summarizes create text and referenced files without duplicate body dumps", async () => {
  const f = await fixture({ issues: [issue(1002)] })
  try {
    await Deno.writeTextFile(
      join(f.dir, "description.md"),
      "Preview body that should stay in its file",
    )
    await Deno.writeTextFile(
      join(f.dir, "comment.md"),
      "Evidence caption that should stay in its file",
    )
    await Deno.writeFile(join(f.dir, "image.png"), new Uint8Array([1, 2, 3]))
    await Deno.writeFile(join(f.dir, "replay.yrp"), new Uint8Array([4, 5, 6]))
    const loaded = await f.load(manifest([{
      operation: "create",
      set: {
        title: "Preview title",
        team: "ENG",
        descriptionFile: "description.md",
        priority: 2,
      },
      comments: [{
        bodyFile: "comment.md",
        files: [{ path: "image.png" }],
        public: true,
      }],
      attachments: [{ kind: "file", path: "replay.yrp", title: "Raw replay" }],
      relations: [{ type: "related", issue: "ENG-1002" }],
    }]))
    const plan = await planManifest({ loaded })
    assertEquals(plan.status, "ready")
    assertEquals(plan.issues[0].fields, [])
    for (const output of [JSON.stringify(plan), formatPlan(plan)]) {
      assertStringIncludes(output, "Preview title")
      assertStringIncludes(output, "description.md")
      assertStringIncludes(output, "comment.md")
      assertEquals(output.includes("Preview body that should"), false)
      assertEquals(output.includes("Evidence caption that should"), false)
    }
    assertEquals(plan.files.length, 4)
    assertEquals(f.mutations().length, 0)
    assertEquals(await loadCheckpoint(f.path), null)
  } finally {
    await f.cleanup()
  }
})

for (
  const when of ["before-plan", "after-plan", "during-resolution"] as const
) {
  Deno.test(`delivery rejects original-value drift ${when} without writing`, async () => {
    const original = issue()
    const f = await fixture({
      issues: [original],
      overrides: (state) =>
        when === "during-resolution"
          ? [{
            queryName: "LookupUserById",
            response: () => {
              state.find(original.id)!.title = "Concurrent title"
              return { data: { users: connection([USER]) } }
            },
          }]
          : [],
    })
    try {
      const loaded = await f.load(
        manifest([
          update(original, {
            title: "Desired title",
            ...(when === "during-resolution" ? { assignee: USER.id } : {}),
          }),
        ]),
      )
      if (when === "before-plan") {
        f.state.find(original.id)!.title = "Concurrent title"
      }
      if (when !== "during-resolution") {
        const plan = await planManifest({ loaded })
        assertEquals(plan.status, when === "before-plan" ? "conflict" : "ready")
      }
      if (when === "after-plan") {
        f.state.find(original.id)!.title = "Concurrent title"
      }
      const result = await apply(loaded)
      assertEquals(result.status, "conflict")
      assertEquals(result.effect, "none")
      assertEquals(f.mutations().length, 0)
    } finally {
      await f.cleanup()
    }
  })
}

Deno.test("delivery guards each Issue immediately before its own mutation", async () => {
  const first = issue(), second = issue(1002)
  const f = await fixture({
    issues: [first, second],
    overrides: (
      state,
    ) => [{
      queryName: "UpdateIssue",
      response: ({ variables }) => {
        const changed = state.patch(
          state.find(variables.id)!,
          variables.input as Record<string, unknown>,
        )
        state.find(second.id)!.title = "Changed while first Issue was updated"
        return { data: { issueUpdate: { success: true, issue: changed } } }
      },
    }],
  })
  try {
    const result = await apply(
      await f.load(manifest([update(first), update(second)])),
    )
    assertEquals(result.status, "conflict")
    assertEquals(result.summary.applied, 1)
    assertEquals(f.mutations().map((request) => request.variables.id), [
      first.id,
    ])
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery no-op writes nothing and mixed input omits fields already at their desired value", async () => {
  const original = issue()
  const f = await fixture({ issues: [original] })
  try {
    const noop = await apply(
      await f.load(manifest([update(original, { title: original.title })])),
    )
    assertEquals(noop.status, "completed")
    assertEquals(noop.effect, "none")
    assertEquals(f.mutations().length, 0)
    const mixedPath = join(f.dir, "mixed.json")
    await Deno.writeTextFile(
      mixedPath,
      JSON.stringify(
        manifest([update(original, { title: original.title, priority: 1 })]),
      ),
    )
    const result = await apply(await loadManifest(mixedPath))
    assertEquals(result.status, "completed")
    assertEquals(f.mutations()[0].variables.input, { priority: 1 })
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery extra dependencies still block an already-satisfied target", async () => {
  const original = issue()
  const f = await fixture({
    issues: [
      issue(1001, {
        title: "Desired title",
        description: "Discussion changed",
      }),
    ],
  })
  try {
    const result = await apply(
      await f.load(
        manifest([{ ...update(original), expectFields: ["description"] }]),
      ),
    )
    assertEquals(result.status, "conflict")
    assertEquals(f.mutations().length, 0)
  } finally {
    await f.cleanup()
  }
})

for (
  const [baseText, currentText] of [
    ["https://example.com/_v1_", "https://example.com/*v1*"],
    ["a | b\nc | d", "a | b\n--- | ---\nc | d"],
    ["```ts\nconst x = 1\n```", "```ts\nconst x = 2\n```"],
    ["first  \nsecond", "first\nsecond"],
  ] as const
) {
  Deno.test(`delivery strict Markdown basis rejects changed literal text: ${baseText.slice(0, 24)}`, async () => {
    const original = issue(1001, { description: baseText })
    const f = await fixture({
      issues: [issue(1001, { description: currentText })],
    })
    try {
      const loaded = await f.load(
        manifest([update(original, { description: "Desired" })]),
      )
      assertEquals((await planManifest({ loaded })).status, "conflict")
      assertEquals((await apply(loaded)).status, "conflict")
      assertEquals(f.mutations().length, 0)
    } finally {
      await f.cleanup()
    }
  })
}

Deno.test("delivery preserves explicit null basis and verifies stable reference IDs after renaming", async () => {
  const original = issue(1001, { description: null, assignee: USER })
  const f = await fixture({
    issues: [
      issue(1001, {
        description: null,
        assignee: { ...USER, name: "Renamed", displayName: "renamed" },
      }),
    ],
  })
  try {
    const result = await apply(
      await f.load(
        manifest([
          update(original, { description: "Body", assignee: USER.id }),
        ]),
      ),
    )
    assertEquals(result.status, "completed")
    assertEquals(f.mutations()[0].variables.input, { description: "Body" })
    const checkpoint = (await loadCheckpoint(f.path))!
    assertEquals(
      Object.values(checkpoint.items)[0].expected?.assigneeId,
      USER.id,
    )
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery does not accept a different assignee UUID with the same display name", async () => {
  const original = issue(1001, { assignee: USER })
  const f = await fixture({ issues: [issue(1001, { assignee: OTHER_USER })] })
  try {
    const result = await apply(
      await f.load(manifest([update(original, { unassign: true })])),
    )
    assertEquals(result.status, "conflict")
    assertEquals(f.mutations().length, 0)
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery refuses incomplete label sets before any write", async () => {
  const original = issue()
  const f = await fixture({
    issues: [
      issue(1001, {
        labels: {
          nodes: [LABEL],
          pageInfo: { hasNextPage: true, endCursor: null },
        },
      }),
    ],
  })
  try {
    const loaded = await f.load(
      manifest([update(original, { label: ["Feature"] })]),
    )
    assertEquals((await planManifest({ loaded })).status, "failed")
    assertEquals((await apply(loaded)).status, "stopped-on-failure")
    assertEquals(f.mutations().length, 0)
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery creates once, threads its UUID through comments, attachments and relations, and resumes without replay", async () => {
  const related = issue(1002)
  const f = await fixture({ issues: [related] })
  try {
    const loaded = await f.load(
      manifest([{
        ...create(),
        comments: [{ body: "Evidence" }],
        attachments: [{ kind: "url", url: "https://example.com/proof" }],
        relations: [{ type: "related", issue: related.identifier }],
      }]),
    )
    const result = await apply(loaded)
    assertEquals(result.status, "completed")
    assertEquals(result.summary.applied, 4)
    const created = [...f.state.issues.values()].find((value) =>
      value.id !== related.id
    )!
    assertEquals(result.createdIdentifiers, { "0": created.identifier })
    assertEquals([...f.state.comments.values()][0].issue.id, created.id)
    assertEquals([...f.state.attachments.values()][0].issue.id, created.id)
    assertEquals(f.state.relations[0].issueId, created.id)
    const count = f.mutations().length
    const resumed = await apply(loaded)
    assertEquals(resumed.status, "completed")
    assertEquals(resumed.summary.skipped, 4)
    assertEquals(resumed.createdIdentifiers, result.createdIdentifiers)
    assertEquals(f.mutations().length, count)
    assertEquals(
      Object.hasOwn((await loadCheckpoint(f.path))!, "createdIdentifiers"),
      false,
    )
  } finally {
    await f.cleanup()
  }
})

for (const operation of ["create", "update"] as const) {
  Deno.test(`delivery ${operation} relation conflicts are checked before its field mutation`, async () => {
    const original = issue(), related = issue(1002)
    const f = await fixture({ issues: [original, related] })
    try {
      if (operation === "update") {
        f.state.relations.push({
          id: "existing",
          type: "blocks",
          issueId: original.id,
          relatedIssueId: related.id,
        })
      }
      const relations = operation === "create"
        ? [{ type: "blocks", issue: related.identifier }, {
          type: "related",
          issue: related.identifier,
        }]
        : [{ type: "related", issue: related.identifier }]
      const loaded = await f.load(
        manifest([{
          ...(operation === "create" ? create() : update(original)),
          relations,
        }]),
      )
      assertEquals((await planManifest({ loaded })).status, "failed")
      const result = await apply(loaded)
      assertEquals(result.status, "stopped-on-failure")
      assertEquals(result.effect, "none")
      assertEquals(f.mutations().length, 0)
    } finally {
      await f.cleanup()
    }
  })
}

Deno.test("delivery equivalent and repeated relations keep real receipts without duplicate mutations", async () => {
  const original = issue(), related = issue(1002)
  const f = await fixture({ issues: [original, related] })
  try {
    const loaded = await f.load(
      manifest([{
        operation: "update",
        identifier: original.identifier,
        relations: [{ type: "related", issue: related.identifier }, {
          type: "related",
          issue: related.identifier,
        }],
      }]),
    )
    const result = await apply(loaded)
    assertEquals(result.status, "completed")
    assertEquals(f.mutations().length, 1)
    assertEquals(
      result.items.filter((item) => item.kind === "relation").map((item) =>
        item.receipt
      ),
      [{ kind: "relation", id: "relation-1" }, {
        kind: "relation",
        id: "relation-1",
      }],
    )
    assertEquals((await apply(loaded)).status, "completed")
    assertEquals(f.mutations().length, 1)
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery preserves partial success and resumes failed work without repeating the created Issue", async () => {
  let blocked = true
  const f = await fixture({
    overrides: () => [{
      queryName: "GetWriteTeamByKey",
      variables: { key: "OPS" },
      response: () =>
        blocked
          ? { errors: [{ message: "Team temporarily unreadable" }] }
          : { data: { teams: connection([OTHER_TEAM]) } },
    }],
  })
  try {
    const loaded = await f.load(
      manifest([create("First"), create("Second", "OPS")]),
    )
    const first = await apply(loaded)
    assertEquals(first.status, "stopped-on-failure")
    assertEquals(first.effect, "applied")
    assertEquals(first.summary.applied, 1)
    assertEquals(first.summary.failed, 1)
    assertEquals(first.summary.unknown, 0)
    blocked = false
    const resumed = await apply(loaded)
    assertEquals(resumed.status, "completed")
    assertEquals(resumed.summary.skipped, 1)
    assertEquals(resumed.summary.applied, 1)
    assertEquals(f.mutations().length, 2)
    assertEquals(
      [...f.state.issues.values()].filter((value) => value.title === "First")
        .length,
      1,
    )
  } finally {
    await f.cleanup()
  }
})

for (const continueOnFailure of [false, true]) {
  Deno.test(`delivery continue=${continueOnFailure} only crosses a proven pre-write failure`, async () => {
    const first = issue(), second = issue(1002), third = issue(1003)
    const f = await fixture({
      issues: [first, second, third],
      overrides: (state) => [{
        queryName: "GetIssueForWrite",
        response: ({ variables }) =>
          state.find(variables.id)?.id === second.id
            ? { errors: [{ message: "Read denied" }] }
            : {
              data: {
                organization: state.organization,
                issue: state.find(variables.id),
              },
            },
      }],
    })
    try {
      const result = await apply(
        await f.load(manifest([update(first), update(second), update(third)])),
        { continueOnFailure },
      )
      assertEquals(
        result.status,
        continueOnFailure ? "completed-with-failures" : "stopped-on-failure",
      )
      assertEquals(result.summary.unknown, 0)
      assertEquals(
        f.mutations().map((request) => request.variables.id),
        continueOnFailure ? [first.id, third.id] : [first.id],
      )
    } finally {
      await f.cleanup()
    }
  })
}

for (
  const mode of [
    "graphql-errors",
    "success-false",
    "missing-payload",
    "missing-id",
    "missing-identifier",
  ] as const
) {
  Deno.test(`delivery ${mode} preserves uncertainty and stops even with continue enabled`, async () => {
    const f = await fixture({
      overrides: (
        state,
      ) => [{
        queryName: "CreateIssue",
        response: ({ variables }) => {
          const created = state.newIssue(
            variables.input as Record<string, unknown>,
          )
          if (mode === "graphql-errors") {
            return {
              data: { issueCreate: { success: true, issue: created } },
              errors: [{ message: "Uncertain fixture response" }],
            }
          }
          if (mode === "success-false") {
            return { data: { issueCreate: { success: false } } }
          }
          if (mode === "missing-payload") return { data: {} }
          return {
            data: {
              issueCreate: {
                success: true,
                issue: mode === "missing-id"
                  ? { identifier: created.identifier }
                  : { id: created.id },
              },
            },
          }
        },
      }],
    })
    try {
      const loaded = await f.load(
        manifest([create("First"), create("Must not execute")]),
      )
      const result = await apply(loaded, { continueOnFailure: true })
      assertEquals(result.status, "stopped-on-unknown")
      assertEquals(result.summary.unknown, 1)
      assertEquals(result.summary.unattempted, 1)
      assertEquals(
        result.effect,
        ["graphql-errors", "missing-id", "missing-identifier"].includes(mode)
          ? "applied"
          : "unknown",
      )
      assertEquals(f.mutations().length, 1)
      const checkpoint = (await loadCheckpoint(f.path))!
      assertEquals(Object.values(checkpoint.items)[0].status, "unknown")
      assertEquals(Object.values(checkpoint.items)[0].effect, result.effect)
      if (mode === "graphql-errors") {
        assertStringIncludes(JSON.stringify(checkpoint), "ENG-2001")
      }
      await assertRejects(
        () => apply(loaded, { continueOnFailure: true }),
        ValidationError,
        "unknown",
      )
      assertEquals(f.mutations().length, 1)
    } finally {
      await f.cleanup()
    }
  })
}

Deno.test("delivery saves an in-flight unknown before the server receives a mutation", async () => {
  let path = ""
  let observed = false
  const f = await fixture({
    overrides: (
      state,
    ) => [{
      queryName: "CreateIssue",
      response: async ({ variables }) => {
        const checkpoint = JSON.parse(
          await Deno.readTextFile(checkpointPath(path)),
        )
        assertEquals(
          Object.values(checkpoint.items).map((entry) =>
            (entry as { status: string }).status
          ),
          ["unknown"],
        )
        observed = true
        return {
          data: {
            issueCreate: {
              success: true,
              issue: state.newIssue(variables.input as Record<string, unknown>),
            },
          },
        }
      },
    }],
  })
  path = f.path
  try {
    const result = await apply(await f.load(manifest([create()])))
    assertEquals(result.status, "completed")
    assertEquals(observed, true)
    assertEquals(
      Object.values((await loadCheckpoint(path))!.items)[0].status,
      "completed",
    )
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery persistence failure after acknowledgement preserves the receipt and blocks replay", async () => {
  const f = await fixture()
  try {
    const loaded = await f.load(manifest([create()]))
    const rename = Deno.rename
    let calls = 0
    const intercept = stub(Deno, "rename", (from, to) => {
      if (++calls === 2) {
        return Promise.reject(
          new Deno.errors.PermissionDenied("Completion checkpoint denied"),
        )
      }
      return rename(from, to)
    })
    let result: unknown
    try {
      result = await apply(loaded)
    } catch (error) {
      result = errorResult(error)
    } finally {
      intercept.restore()
    }
    assertEquals((result as { effect: string }).effect, "applied")
    assertStringIncludes(JSON.stringify(result), "ENG-2001")
    assertEquals(f.mutations().length, 1)
    assertEquals(
      Object.values((await loadCheckpoint(f.path))!.items)[0].status,
      "unknown",
    )
    await assertRejects(() => apply(loaded), ValidationError, "unknown")
    assertEquals(f.mutations().length, 1)
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery cannot emit a mutation when its initial checkpoint cannot be synced", async () => {
  const f = await fixture()
  try {
    const loaded = await f.load(manifest([create()]))
    const intercept = stub(
      Deno.FsFile.prototype,
      "sync",
      () =>
        Promise.reject(
          new Deno.errors.PermissionDenied("Checkpoint sync denied"),
        ),
    )
    try {
      const error = await assertRejects(() => apply(loaded), WriteError)
      assertEquals(error.effect, "none")
    } finally {
      intercept.restore()
    }
    assertEquals(f.mutations().length, 0)
    assertEquals(await loadCheckpoint(f.path), null)
    using probe = await Deno.open(`${checkpointPath(f.path)}.lock`, {
      read: true,
      write: true,
    })
    assertEquals(
      await probe.tryLock(true),
      true,
      "persistence throw releases lock",
    )
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery retains a completed upload when a comment fails before sending and does not upload it again", async () => {
  const original = issue()
  const f = await fixture({ issues: [original] })
  try {
    const body = "\uFEFF  Evidence  \r\n    code\r\n\\n\r\n"
    await Deno.writeFile(
      join(f.dir, "proof]draft.yrp"),
      new Uint8Array([1, 2, 3]),
    )
    await Deno.writeFile(join(f.dir, "screenshot.png"), new Uint8Array([4, 5]))
    const loaded = await f.load(
      manifest([{
        operation: "update",
        identifier: original.identifier,
        comments: [{
          body,
          files: [{ path: "proof]draft.yrp" }, { path: "screenshot.png" }],
        }],
      }]),
    )
    const first = await apply(loaded, {
      onProgress: (line) => {
        if (line.startsWith("add comment")) {
          throw new ValidationError("Local comment gate")
        }
      },
    })
    assertEquals(first.status, "stopped-on-failure")
    assertEquals(first.summary.unknown, 0)
    assertEquals(f.server.uploadRequests.length, 2)
    assertEquals(f.state.comments.size, 0)
    const checkpoint = (await loadCheckpoint(f.path))!
    assertEquals(
      Object.values(checkpoint.items).find((entry) =>
        entry.receipt?.kind === "upload"
      )?.status,
      "completed",
    )
    assertEquals(
      JSON.stringify(checkpoint).includes("fixture-upload-secret"),
      false,
    )
    assertEquals(JSON.stringify(checkpoint).includes("uploadUrl"), false)
    const resumed = await apply(loaded)
    assertEquals(resumed.status, "completed")
    assertEquals(f.server.uploadRequests.length, 2)
    assertEquals(f.state.comments.size, 1)
    assertEquals(
      [...f.state.comments.values()][0].body,
      body + "\n\n[proof\\]draft.yrp](https://uploads.linear.app/file-1)" +
        "\n\n![screenshot.png](https://uploads.linear.app/file-2)",
    )
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery upload remains recorded when a sent comment becomes unknown, and resume stays blocked", async () => {
  const original = issue()
  const f = await fixture({
    issues: [original],
    overrides: () => [{
      queryName: "AddComment",
      response: { errors: [{ message: "Comment response uncertain" }] },
    }],
  })
  try {
    await Deno.writeFile(join(f.dir, "proof.yrp"), new Uint8Array([1, 2, 3]))
    const loaded = await f.load(
      manifest([{
        operation: "update",
        identifier: original.identifier,
        comments: [{ body: "Evidence", files: [{ path: "proof.yrp" }] }],
      }]),
    )
    assertEquals((await apply(loaded)).status, "stopped-on-unknown")
    const checkpoint = (await loadCheckpoint(f.path))!
    assertEquals(
      Object.values(checkpoint.items).find((entry) =>
        entry.receipt?.kind === "upload"
      )?.status,
      "completed",
    )
    await assertRejects(() => apply(loaded), ValidationError, "unknown")
    assertEquals(f.server.uploadRequests.length, 1)
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery resume rechecks pending relation targets before sending a failed comment", async () => {
  const original = issue(), related = issue(1002)
  const f = await fixture({ issues: [original, related] })
  try {
    const loaded = await f.load(
      manifest([{
        operation: "update",
        identifier: original.identifier,
        comments: [{ body: "Do not send until preflight passes" }],
        relations: [{ type: "related", issue: related.identifier }],
      }]),
    )
    assertEquals(
      (await apply(loaded, {
        onProgress: (line) => {
          if (line.startsWith("add comment")) {
            throw new ValidationError("Local comment gate")
          }
        },
      })).status,
      "stopped-on-failure",
    )
    f.state.issues.delete(related.id)
    const resumed = await apply(loaded)
    assertEquals(resumed.status, "stopped-on-failure")
    assertEquals(f.state.comments.size, 0)
    assertEquals(f.mutations().length, 0)
  } finally {
    await f.cleanup()
  }
})

for (const change of ["insert", "remove", "edit"] as const) {
  Deno.test(`delivery resume rejects ${change} of previously completed intent`, async () => {
    const f = await fixture()
    try {
      const value = manifest([create("First"), create("Second")])
      assertEquals((await apply(await f.load(value))).status, "completed")
      const revised = change === "insert"
        ? manifest([create("Inserted"), ...value.issues])
        : change === "remove"
        ? manifest(value.issues.slice(1))
        : manifest([create("Edited"), value.issues[1]])
      const count = f.mutations().length
      const before = await Deno.readTextFile(checkpointPath(f.path))
      await assertRejects(
        async () => await apply(await f.load(revised)),
        ValidationError,
        "completed entries",
      )
      assertEquals(f.mutations().length, count)
      assertEquals(await Deno.readTextFile(checkpointPath(f.path)), before)
    } finally {
      await f.cleanup()
    }
  })
}

Deno.test("delivery resume permits appending new work while keeping completed receipts", async () => {
  const f = await fixture()
  try {
    assertEquals(
      (await apply(await f.load(manifest([create("First")])))).status,
      "completed",
    )
    const resumed = await apply(
      await f.load(manifest([create("First"), create("Second")])),
    )
    assertEquals(resumed.status, "completed")
    assertEquals(resumed.summary.skipped, 1)
    assertEquals(f.mutations().length, 2)
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery refuses old manifests and old or corrupt ledgers without erasing records", async () => {
  const f = await fixture()
  try {
    const old =
      '{"schemaVersion":1,"createdIdentifiers":{"0":"ENG-7"},"items":{"old":{"status":"applied"}}}'
    await Deno.writeTextFile(checkpointPath(f.path), old)
    await f.write({ ...manifest([create()]), schemaVersion: 1 })
    const cli = await f.cli("apply")
    assertEquals(cli.code, 1)
    assertStringIncludes(cli.stdout, "retired")
    assertEquals(f.server.graphqlRequests.length, 0)
    const loaded = await f.load(manifest([create()]))
    await assertRejects(() => apply(loaded), ValidationError, "v1")
    assertEquals(await Deno.readTextFile(checkpointPath(f.path)), old)
    await Deno.writeTextFile(checkpointPath(f.path), "{")
    await assertRejects(() => apply(loaded), ValidationError, "not valid JSON")
    assertEquals(await Deno.readTextFile(checkpointPath(f.path)), "{")
    assertEquals(f.mutations().length, 0)
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery validates the entire batch's files before performing an earlier create", async () => {
  const f = await fixture()
  try {
    await f.write(
      manifest([create("Must not run"), {
        operation: "update",
        identifier: issue().identifier,
        comments: [{ body: "Evidence", files: [{ path: "missing.yrp" }] }],
      }]),
    )
    for (const mode of ["plan", "apply"] as const) {
      const result = await f.cli(mode)
      assertEquals(result.code, 1)
      assertStringIncludes(result.stdout, "missing.yrp")
      assertEquals(f.server.graphqlRequests.length, 0)
      assertEquals(f.server.uploadRequests.length, 0)
    }
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery refuses a changed file before uploading and preserves already-completed field work", async () => {
  const original = issue()
  const f = await fixture({ issues: [original] })
  try {
    const path = join(f.dir, "proof.yrp")
    await Deno.writeFile(path, new Uint8Array([1, 2, 3]))
    const loaded = await f.load(
      manifest([{
        ...update(original),
        comments: [{ body: "Evidence", files: [{ path: "proof.yrp" }] }],
      }]),
    )
    const result = await apply(loaded, {
      onProgress: (line) => {
        if (line.startsWith("upload ")) {
          Deno.writeFileSync(path, new Uint8Array([9, 8, 7]))
        }
      },
    })
    assertEquals(result.status, "stopped-on-failure")
    assertEquals(result.effect, "applied")
    assertEquals(f.mutations().length, 1)
    assertEquals(f.server.uploadRequests.length, 0)
    assertEquals(result.items[0].status, "applied")
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery rejects mismatched credential workspace and duplicate resolved aliases before mutation", async () => {
  const original = issue()
  const f = await fixture({ issues: [original] })
  try {
    const loaded = await f.load(manifest([update(original)]))
    f.state.organization.urlKey = "another"
    await assertRejects(() => apply(loaded), ValidationError, "do not belong")
    f.state.organization.urlKey = WORKSPACE.urlKey
    f.state.aliases.set("OLD-1001", original.id)
    const aliases = await f.load(manifest([
      {
        operation: "update",
        identifier: original.identifier,
        comments: [{ body: "One" }],
      },
      {
        operation: "update",
        identifier: "OLD-1001",
        comments: [{ body: "Two" }],
      },
    ]))
    await assertRejects(() => apply(aliases), ValidationError, "same Issue")
    assertEquals(f.mutations().length, 0)
    assertEquals(await loadCheckpoint(f.path), null)
  } finally {
    await f.cleanup()
  }
})

for (const mode of ["archived", "trashed", "missing-identifier"] as const) {
  Deno.test(`delivery treats ${mode} target reads as no-effect failures and may continue other Issues`, async () => {
    const original = issue(), other = issue(1002)
    const invalid = issue(
      1001,
      mode === "archived"
        ? { archivedAt: "2026-09-10T00:00:00Z" }
        : mode === "trashed"
        ? { trashed: true }
        : { identifier: "" },
    )
    const f = await fixture({ issues: [invalid, other] })
    try {
      f.state.aliases.set(original.identifier, invalid.id)
      const loaded = await f.load(manifest([
        {
          operation: "update",
          identifier: original.identifier,
          comments: [{ body: "Do not write" }],
        },
        {
          operation: "update",
          identifier: other.identifier,
          comments: [{ body: "Allowed" }],
        },
      ]))
      const result = await apply(loaded, { continueOnFailure: true })
      assertEquals(result.status, "completed-with-failures")
      assertEquals(result.summary.unknown, 0)
      assertEquals(result.items[0].effect, "none")
      assertEquals(f.mutations().length, 1)
      assertEquals([...f.state.comments.values()][0].issue.id, other.id)
    } finally {
      await f.cleanup()
    }
  })
}

Deno.test("delivery never retargets an explicit UUID when an unprotected read returns another object", async () => {
  const original = issue(), other = issue(1002)
  const f = await fixture({
    issues: [original, other],
    overrides: (
      state,
    ) => [{
      queryName: "GetIssueForWrite",
      variables: { id: original.id },
      response: () => ({
        data: { organization: WORKSPACE, issue: state.find(other.id) },
      }),
    }],
  })
  try {
    const loaded = await f.load(
      manifest([{
        operation: "update",
        identifier: original.id,
        set: { title: "Do not retarget" },
        unprotected: true,
      }]),
    )
    const result = await apply(loaded)
    assertEquals(result.effect, "none")
    assertEquals(result.summary.failed, 1)
    assertEquals(f.mutations().length, 0)
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery keeps state and label identities stable while pruning renamed no-op fields", async () => {
  const original = issue()
  const f = await fixture({
    issues: [
      issue(1001, {
        state: { ...STATE, name: "Renamed state" },
        labels: connection([{ ...LABEL, name: "Renamed label" }]),
      }),
    ],
  })
  try {
    const result = await apply(
      await f.load(
        manifest([
          update(original, { state: STATE.id, label: [LABEL.id], priority: 1 }),
        ]),
      ),
    )
    assertEquals(result.status, "completed")
    assertEquals(f.mutations()[0].variables.input, { priority: 1 })
  } finally {
    await f.cleanup()
  }
})

for (
  const sample of [
    {
      name: "Linear link and simple-list formatting",
      desired:
        "情况已确认。\n\n+++ 来源与接手\n\n- [来源](https://example.com/反馈)\n\n- [修复单](https://example.com/case)\n\n+++\n",
      actual:
        "情况已确认。\n\n+++ 来源与接手\n\n* [来源](<https://example.com/%E5%8F%8D%E9%A6%88>)\n* [修复单](<https://example.com/case>)\n\n+++",
      matches: true,
    },
    {
      name: "changed link destination",
      desired: "[来源](https://example.com/a%2Fb)",
      actual: "[来源](<https://example.com/a/b>)",
      matches: false,
    },
    {
      name: "mixed unordered list markers in a source section",
      desired:
        "+++ 来源与接手\n\n- [反馈](https://example.com/反馈)\n\n* [修复单](https://example.com/case)\n+ [相关工作](https://example.com/issue)\n\n+++",
      actual:
        "+++ 来源与接手\n\n* [反馈](<https://example.com/%E5%8F%8D%E9%A6%88>)\n* [修复单](<https://example.com/case>)\n* [相关工作](<https://example.com/issue>)\n\n+++",
      matches: true,
    },
    {
      name: "mixed unordered list markers with nested items",
      desired: "- 父项\n  + 子项\n  * 另一子项\n* 下一项",
      actual: "* 父项\n  * 子项\n  * 另一子项\n* 下一项",
      matches: true,
    },
    {
      name: "thematic break removed from a list item",
      desired: "* ---\n  说明",
      actual: "---\n说明",
      matches: false,
    },
    {
      name: "mixed list markers preserving a thematic break inside an item",
      desired: "* ---\n  说明\n+ 后续",
      actual: "+ ---\n  说明\n+ 后续",
      matches: true,
    },
    {
      name: "nested item promoted to a sibling",
      desired: "- 父项\n  + 子项\n* 下一项",
      actual: "* 父项\n* 子项\n* 下一项",
      matches: false,
    },
    {
      name: "list marker text inside a code block",
      desired: "```markdown\n- 原文\n* 原文\n```",
      actual: "```markdown\n* 原文\n* 原文\n```",
      matches: false,
    },
    {
      name: "paragraph separating unordered lists",
      desired: "- 第一项\n\n说明\n\n* 第二项",
      actual: "* 第一项\n* 第二项\n\n说明",
      matches: false,
    },
    {
      name: "ordered lists with a numbering reset",
      desired: "1. 第一项\n1) 第二项",
      actual: "1. 第一项\n2. 第二项",
      matches: false,
    },
    {
      name: "changed task completion among mixed list markers",
      desired: "- [ ] 第一项\n* [x] 第二项",
      actual: "* [x] 第一项\n* [x] 第二项",
      matches: false,
    },
    {
      name: "paragraph boundaries",
      desired: "第一段\n\n第二段",
      actual: "第一段\n第二段",
      matches: false,
    },
    {
      name: "distinct percent-encoded path segments",
      desired: "[来源](https://example.com/a%252Fb)",
      actual: "[来源](https://example.com/a%2Fb)",
      matches: false,
    },
    {
      name: "distinct percent-encoded query values",
      desired: "[来源](https://example.com/?q=%2526)",
      actual: "[来源](https://example.com/?q=%26)",
      matches: false,
    },
    {
      name: "explicit line breaks",
      desired: "第一行  \n第二行",
      actual: "第一行\n第二行",
      matches: false,
    },
    {
      name: "code whitespace",
      desired: "```python\nif ready:\n    run()\n```",
      actual: "```python\nif ready:\nrun()\n```",
      matches: false,
    },
    {
      name: "multiple paragraphs in a list item",
      desired: "* 第一段\n\n  第二段\n* 下一项",
      actual: "* 第一段\n  第二段\n* 下一项",
      matches: false,
    },
    {
      name: "task completion",
      desired: "* [ ] 验证发布",
      actual: "* [x] 验证发布",
      matches: false,
    },
    {
      name: "identical bytes",
      desired: "* 原文",
      actual: "* 原文",
      matches: true,
      exact: true,
    },
    {
      name: "an auto-linked bare domain",
      desired: "部署在 notes.jihuanshe.com 上。\n",
      actual: "部署在 [notes.jihuanshe.com](<http://notes.jihuanshe.com>) 上。",
      matches: true,
    },
    {
      name: "an auto-linked bare domain with a non-ASCII path",
      desired: "notes.jihuanshe.com/中文",
      actual:
        "[notes.jihuanshe.com/中文](<http://notes.jihuanshe.com/%E4%B8%AD%E6%96%87>)",
      matches: true,
    },
    {
      name: "a written www literal",
      desired: "见 www.jihuanshe.com",
      actual: "见 [www.jihuanshe.com](<http://www.jihuanshe.com>)",
      matches: true,
    },
    {
      name: "list markers, angle-bracket links and a trailing newline",
      desired: "- a\n- [文档](https://notes.jihuanshe.com/a)\n",
      actual: "* a\n* [文档](<https://notes.jihuanshe.com/a>)",
      matches: true,
    },
    {
      name: "an explicit domain link beside an auto-linked one",
      desired:
        "[notes.jihuanshe.com](http://notes.jihuanshe.com) 和 docs.jihuanshe.com\n",
      actual:
        "[notes.jihuanshe.com](<http://notes.jihuanshe.com>) 和 [docs.jihuanshe.com](<http://docs.jihuanshe.com>)",
      matches: true,
    },
    {
      name: "an auto-link with text other than its URL",
      desired: "notes.jihuanshe.com",
      actual: "[笔记](<http://notes.jihuanshe.com>)",
      matches: false,
    },
    {
      name: "an explicit dotless link read back bare",
      desired: "[intranet](http://intranet)",
      actual: "intranet",
      matches: false,
    },
    {
      name: "an explicit domain link read back bare",
      desired: "[notes.jihuanshe.com](http://notes.jihuanshe.com)",
      actual: "notes.jihuanshe.com",
      matches: false,
    },
    {
      name: "an https link over a bare domain",
      desired: "notes.jihuanshe.com",
      actual: "[notes.jihuanshe.com](<https://notes.jihuanshe.com>)",
      matches: false,
    },
    {
      name: "an auto-link to another domain",
      desired: "notes.jihuanshe.com",
      actual: "[notes.jihuanshe.com](<http://other.jihuanshe.com>)",
      matches: false,
    },
    {
      name: "an auto-link over part of a domain",
      desired: "notes.jihuanshe.com",
      actual: "notes.[jihuanshe.com](<http://jihuanshe.com>)",
      matches: false,
    },
    {
      name: "an auto-link that stops before the end of a domain",
      desired: "notes.jihuanshe.com.cn",
      actual: "[notes.jihuanshe.com](<http://notes.jihuanshe.com>).cn",
      matches: false,
    },
    {
      name: "an auto-link that drops a query",
      desired: "notes.jihuanshe.com?tab=history",
      actual: "[notes.jihuanshe.com](<http://notes.jihuanshe.com>)?tab=history",
      matches: false,
    },
    {
      name: "an auto-link that drops a fragment",
      desired: "notes.jihuanshe.com#a",
      actual: "[notes.jihuanshe.com](<http://notes.jihuanshe.com>)#a",
      matches: false,
    },
    {
      name: "an auto-link that drops a port",
      desired: "notes.jihuanshe.com:8080",
      actual: "[notes.jihuanshe.com](<http://notes.jihuanshe.com>):8080",
      matches: false,
    },
    {
      name: "an auto-link that drops a route fragment",
      desired: "notes.jihuanshe.com#/settings",
      actual: "[notes.jihuanshe.com](<http://notes.jihuanshe.com>)#/settings",
      matches: false,
    },
    {
      name: "an auto-link that drops a non-ASCII fragment",
      desired: "notes.jihuanshe.com#设置",
      actual: "[notes.jihuanshe.com](<http://notes.jihuanshe.com>)#设置",
      matches: false,
    },
    {
      name: "an auto-linked domain before sentence punctuation",
      desired:
        "见 notes.jihuanshe.com: 说明。另见 docs.jihuanshe.com.\n\n是 a.jihuanshe.com?",
      actual:
        "见 [notes.jihuanshe.com](<http://notes.jihuanshe.com>): 说明。另见 [docs.jihuanshe.com](<http://docs.jihuanshe.com>).\n\n是 [a.jihuanshe.com](<http://a.jihuanshe.com>)?",
      matches: true,
    },
    {
      name: "bold text split around inline code",
      desired: "- 范围\n- **黑名单（`2015`）**\n",
      actual: "* 范围\n* **黑名单（**`2015`**）**",
      matches: true,
    },
    {
      name: "bold text split around inline code between spaces",
      desired: "**对 `2015` 生效**",
      actual: "**对** `2015` **生效**",
      matches: true,
    },
    {
      name: "bold text holding only inline code",
      desired: "**`2015`**",
      actual: "`2015`",
      matches: true,
    },
    {
      name: "edited text beside split bold code",
      desired: "**黑名单（`2015`）**",
      actual: "**白名单（**`2015`**）**",
      matches: false,
    },
    {
      name: "edited code inside split bold text",
      desired: "**黑名单（`2015`）**",
      actual: "**黑名单（**`2016`**）**",
      matches: false,
    },
    {
      name: "lost bold text around inline code",
      desired: "**黑名单（`2015`）**",
      actual: "黑名单（`2015`）",
      matches: false,
    },
    {
      name: "dropped table column alignment",
      desired:
        "| 项目 | 数量 | 说明 |\n| :--- | ---: | :---: |\n| 示例 | 1 | a |\n",
      actual: "| 项目 | 数量 | 说明 |\n| -- | -- | -- |\n| 示例 | 1 | a |",
      matches: true,
    },
    {
      name: "a changed table cell",
      desired: "| 项目 | 数量 |\n| --- | ---: |\n| 示例 | 1 |",
      actual: "| 项目 | 数量 |\n| -- | -- |\n| 示例 | 2 |",
      matches: false,
    },
    {
      name: "a dropped table column",
      desired: "| 项目 | 数量 |\n| --- | ---: |\n| 示例 | 1 |",
      actual: "| 项目 |\n| -- |\n| 示例 |",
      matches: false,
    },
    {
      name: "a dropped table row",
      desired: "| 项目 | 数量 |\n| --- | ---: |\n| 示例 | 1 |\n| 其他 | 2 |",
      actual: "| 项目 | 数量 |\n| -- | -- |\n| 示例 | 1 |",
      matches: false,
    },
    {
      name: "a changed bare domain",
      desired: "见 notes.jihuanshe.com",
      actual: "见 docs.jihuanshe.com",
      matches: false,
    },
  ] as {
    name: string
    desired: string
    actual: string
    matches: boolean
    exact?: boolean
  }[]
) {
  Deno.test(`delivery description read-back compares ${sample.name}`, async () => {
    const original = issue()
    const f = await fixture({
      issues: [original],
      overrides: (state) => [{
        queryName: "GetIssueForWrite",
        response: ({ variables }, history) => {
          const value = state.find(variables.id)
          const written = history.some((request) =>
            request.query.includes("mutation UpdateIssue")
          )
          return {
            data: {
              organization: WORKSPACE,
              issue: written ? { ...value, description: sample.actual } : value,
            },
          }
        },
      }],
    })
    try {
      const loaded = await f.load(manifest([update(original, {
        description: sample.desired,
      })]))
      const result = await apply(loaded)
      assertEquals(
        result.status,
        sample.matches ? "completed" : "applied-unverified",
      )
      assertEquals(
        result.verification[0].status,
        sample.matches ? "verified" : "different",
      )
      assertEquals(
        result.verification[0].normalizedFields,
        sample.matches && !sample.exact ? ["description"] : undefined,
      )
      assertEquals(result.effect, "applied")
      assertEquals(f.mutations()[0].variables.input, {
        description: sample.desired,
      })
      const resumed = await apply(loaded)
      assertEquals(resumed.status, result.status)
      assertEquals(resumed.effect, "none")
      assertEquals(resumed.summary.skipped, 1)
      assertEquals(f.mutations().length, 1)
    } finally {
      await f.cleanup()
    }
  })
}

Deno.test("delivery original Markdown comparison stays exact before writing", async () => {
  const original = issue(1001, { description: "[来源](https://example.com)" })
  const f = await fixture({
    issues: [{ ...original, description: "[来源](<https://example.com>)" }],
  })
  try {
    const result = await apply(
      await f.load(manifest([update(original, { description: "新结论" })])),
    )
    assertEquals(result.status, "conflict")
    assertEquals(f.mutations().length, 0)
  } finally {
    await f.cleanup()
  }
})

for (const mode of ["different", "unavailable"] as const) {
  Deno.test(`delivery acknowledged writes remain recorded after ${mode} read-back and are not replayed`, async () => {
    const original = issue()
    let failing = true
    const f = await fixture({
      issues: [original],
      overrides: (
        state,
      ) => [{
        queryName: "GetIssueForWrite",
        response: ({ variables }, history) => {
          const value = state.find(variables.id)
          if (
            failing &&
            history.some((request) =>
              request.query.includes("mutation UpdateIssue")
            )
          ) {
            return mode === "unavailable"
              ? { errors: [{ message: "Read-back denied" }] }
              : {
                data: {
                  organization: WORKSPACE,
                  issue: { ...value, title: "Server formatting differs" },
                },
              }
          }
          return { data: { organization: WORKSPACE, issue: value } }
        },
      }],
    })
    try {
      const loaded = await f.load(manifest([update(original)]))
      const result = await apply(loaded)
      assertEquals(result.status, "applied-unverified")
      assertEquals(result.effect, "applied")
      assertEquals(result.verification[0].status, mode)
      assertEquals(
        Object.values((await loadCheckpoint(f.path))!.items)[0].status,
        "completed",
      )
      const again = await apply(loaded)
      assertEquals(again.status, "applied-unverified")
      assertEquals(again.summary.skipped, 1)
      failing = false
      assertEquals((await apply(loaded)).status, "completed")
      assertEquals(f.mutations().length, 1)
    } finally {
      await f.cleanup()
    }
  })
}

Deno.test("delivery reports a missing receipted comment without dumping the GraphQL request or replaying it", async () => {
  const original = issue()
  let missing = false
  const f = await fixture({
    issues: [original],
    overrides: (state) => [{
      queryName: "GetDeliveryCommentReceipt",
      response: ({ variables }) =>
        missing
          ? {
            errors: [{
              message: "Entity not found: Comment",
              extensions: {
                userPresentableMessage: "Could not find referenced Comment.",
              },
            }],
          }
          : { data: { comment: state.comments.get(String(variables.id)) } },
    }],
  })
  try {
    const loaded = await f.load(manifest([{
      operation: "update",
      identifier: original.identifier,
      comments: [{ body: "Confirmed comment" }],
    }]))
    assertEquals((await apply(loaded)).status, "completed")
    missing = true
    const result = await apply(loaded)
    assertEquals(result.status, "applied-unverified")
    assertEquals(result.summary.skipped, 2)
    assertEquals(
      result.verification[0].detail,
      "Read-back unavailable: Could not find referenced Comment. Confirmed writes will not be repeated.",
    )
    assertEquals(f.mutations().length, 1)
    assertEquals(
      Object.values((await loadCheckpoint(f.path))!.items).map((item) =>
        item.status
      ),
      ["completed", "completed"],
    )
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery retries delayed visibility reads, never the acknowledged mutation", async () => {
  const original = issue()
  let reads = 0
  const f = await fixture({
    issues: [original],
    overrides: (
      state,
    ) => [{
      queryName: "GetIssueForWrite",
      response: ({ variables }, history) => {
        const written = history.some((request) =>
          request.query.includes("mutation UpdateIssue")
        )
        return {
          data: {
            organization: WORKSPACE,
            issue: written && ++reads < 3 ? original : state.find(variables.id),
          },
        }
      },
    }],
  })
  try {
    const result = await apply(await f.load(manifest([update(original)])))
    assertEquals(result.status, "completed")
    assertEquals(reads, 3)
    assertEquals(f.mutations().length, 1)
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery read-back deadline cancels only the read and preserves applied state", async () => {
  const original = issue()
  const f = await fixture({
    issues: [original],
    overrides: (
      state,
    ) => [{
      queryName: "GetIssueForWrite",
      response: async ({ variables }, history) => {
        if (
          history.some((request) =>
            request.query.includes("mutation UpdateIssue")
          )
        ) await new Promise((resolve) => setTimeout(resolve, 100))
        return {
          data: { organization: WORKSPACE, issue: state.find(variables.id) },
        }
      },
    }],
  })
  try {
    const result = await apply(await f.load(manifest([update(original)])), {
      verificationTimeoutMs: 20,
    })
    assertEquals(result.status, "applied-unverified")
    assertEquals(result.verification[0].status, "unavailable")
    assertStringIncludes(result.verification[0].detail ?? "", "timed out")
    assertEquals(result.effect, "applied")
    assertEquals(f.mutations().length, 1)
    assertEquals(
      Object.values((await loadCheckpoint(f.path))!.items)[0].status,
      "completed",
    )
    await new Promise((resolve) => setTimeout(resolve, 110))
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery rejects label removal that became invalid after plan without recording unknown", async () => {
  const original = issue(1001, { labels: connection([LABEL, OTHER_LABEL]) })
  const f = await fixture({ issues: [original] })
  try {
    const loaded = await f.load(manifest([{
      ...update(original, {
        title: "Must not be written",
        removeLabel: [LABEL.name, OTHER_LABEL.name],
      }),
      comments: [{ body: "Must not be appended" }],
    }]))
    assertEquals((await planManifest({ loaded })).status, "ready")
    f.state.find(original.id)!.labels = connection([LABEL])
    const result = await f.cli("apply")
    assertEquals(result.success, false)
    assertEquals(result.json().effect, "none")
    assertEquals(result.json().data.summary.failed, 1)
    assertEquals(result.json().data.summary.unknown, 0)
    assertEquals(result.json().data.summary.unattempted, 1)
    assertStringIncludes(result.stdout, "Cannot remove labels that are not on")
    assertEquals(f.mutations(), [])
    assertEquals(f.state.find(original.id)!.title, original.title)
    assertEquals(f.state.find(original.id)!.labels.nodes, [LABEL])
    const entries = Object.values((await loadCheckpoint(f.path))!.items)
    assertEquals(entries.map(({ status, effect }) => ({ status, effect })), [
      { status: "failed", effect: "none" },
    ])
    const plan = await planManifest({ loaded })
    assertEquals(plan.status, "failed")
    assertEquals(plan.issues[0].error?.error.code, "ValidationError")
  } finally {
    await f.cleanup()
  }
})

for (const mode of ["add", "remove"] as const) {
  Deno.test(`delivery verifies native ${mode}Label membership and resume does not reapply the increment`, async () => {
    const original = issue(1001, {
      labels: connection(mode === "add" ? [] : [LABEL]),
    })
    let visible = false
    const f = await fixture({
      issues: [original],
      overrides: (
        state,
      ) => [{
        queryName: "GetIssueForWrite",
        response: ({ variables }, history) => {
          const value = state.find(variables.id)
          if (
            !visible &&
            history.some((request) =>
              request.query.includes("mutation UpdateIssue")
            )
          ) {
            return {
              data: {
                organization: WORKSPACE,
                issue: { ...value, labels: original.labels },
              },
            }
          }
          return { data: { organization: WORKSPACE, issue: value } }
        },
      }],
    })
    try {
      const loaded = await f.load(
        manifest([{
          operation: "update",
          identifier: original.identifier,
          set: mode === "add"
            ? { addLabel: ["Bug"] }
            : { removeLabel: ["Bug"] },
        }]),
      )
      const result = await apply(loaded)
      assertEquals(result.status, "applied-unverified")
      assertEquals(result.verification[0].status, "different")
      const key = mode === "add" ? "addedLabelIds" : "removedLabelIds"
      assertEquals(f.mutations()[0].variables.input, { [key]: [LABEL.id] })
      assertEquals(
        Object.values((await loadCheckpoint(f.path))!.items)[0].expected?.[key],
        [LABEL.id],
      )
      visible = true
      f.state.find(original.id)!.labels.nodes.push(OTHER_LABEL) // Unrelated members do not invalidate an incremental request.
      assertEquals((await apply(loaded)).status, "completed")
      assertEquals(f.mutations().length, 1)
    } finally {
      await f.cleanup()
    }
  })
}

Deno.test("delivery submits captured description and comment bytes without refreshing files after loading", async () => {
  const original = issue()
  const f = await fixture({ issues: [original] })
  try {
    const description = "\uFEFF \r\n    Captured description\r\n\\n\r\n ",
      body = "\uFEFF \r\nCaptured comment  \r\n\\n\r\n "
    await Deno.writeTextFile(join(f.dir, "description.md"), description)
    await Deno.writeTextFile(join(f.dir, "comment.md"), body)
    const loaded = await f.load(
      manifest([{
        ...update(original, { descriptionFile: "description.md" }),
        comments: [{ bodyFile: "comment.md" }],
      }]),
    )
    await Deno.writeTextFile(join(f.dir, "description.md"), "Changed file")
    await Deno.writeTextFile(join(f.dir, "comment.md"), "Changed file")
    assertEquals((await apply(loaded)).status, "completed")
    assertEquals(f.state.find(original.id)!.description, description)
    assertEquals([...f.state.comments.values()][0].body, body)
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery verification cannot prove absence of a write racing after the final read", async () => {
  const original = issue()
  let raced = false
  const f = await fixture({
    issues: [original],
    overrides: (
      state,
    ) => [{
      queryName: "UpdateIssue",
      response: ({ variables }) => {
        const target = state.find(variables.id)!
        target.title = "Concurrent edit after the final observed value"
        raced = true
        return {
          data: {
            issueUpdate: {
              success: true,
              issue: state.patch(
                target,
                variables.input as Record<string, unknown>,
              ),
            },
          },
        }
      },
    }],
  })
  try {
    const result = await apply(await f.load(manifest([update(original)])))
    assertEquals(raced, true)
    assertEquals(result.status, "completed")
    assertEquals(result.verification[0].status, "verified")
    assertEquals(f.state.find(original.id)!.title, "Desired title")
    assertEquals(f.mutations().length, 1) // Client observation is not a server CAS.
  } finally {
    await f.cleanup()
  }
})

Deno.test("delivery resume checks that its recorded Issue is still active before pending content", async () => {
  const original = issue()
  const f = await fixture({ issues: [original] })
  try {
    const loaded = await f.load(
      manifest([{
        operation: "update",
        identifier: original.identifier,
        comments: [{ body: "Pending" }],
      }]),
    )
    const first = await apply(loaded, {
      onProgress: (line) => {
        if (line.startsWith("add comment")) {
          throw new ValidationError("Local comment gate")
        }
      },
    })
    assertEquals(first.status, "stopped-on-failure")
    f.state.find(original.id)!.archivedAt = "2026-09-10T00:00:00Z"
    const resumed = await apply(loaded)
    assertEquals(resumed.status, "stopped-on-failure")
    assertEquals(f.mutations().length, 0)
    assertEquals(
      Object.values((await loadCheckpoint(f.path))!.items)[0].status,
      "completed",
    )
  } finally {
    await f.cleanup()
  }
})

for (const kind of ["comment", "attachment", "relation"] as const) {
  Deno.test(`delivery resumed ${kind} receipt verification detects missing objects without replay`, async () => {
    const original = issue(), related = issue(1002)
    const f = await fixture({ issues: [original, related] })
    try {
      const content = kind === "comment"
        ? { comments: [{ body: "Evidence" }] }
        : kind === "attachment"
        ? { attachments: [{ kind: "url", url: "https://example.com/proof" }] }
        : { relations: [{ type: "related", issue: related.identifier }] }
      const loaded = await f.load(
        manifest([{
          operation: "update",
          identifier: original.identifier,
          ...content,
        }]),
      )
      assertEquals((await apply(loaded)).status, "completed")
      if (kind === "comment") f.state.comments.clear()
      else if (kind === "attachment") f.state.attachments.clear()
      else f.state.relations = []
      const resumed = await apply(loaded)
      assertEquals(resumed.status, "applied-unverified")
      assertEquals(resumed.verification[0].status, "different")
      assertEquals(f.mutations().length, 1)
      assertEquals(
        Object.values((await loadCheckpoint(f.path))!.items).every((item) =>
          item.status === "completed"
        ),
        true,
      )
    } finally {
      await f.cleanup()
    }
  })
}
