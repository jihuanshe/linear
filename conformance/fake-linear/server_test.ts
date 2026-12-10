import assert from "node:assert/strict"
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import {
  API_KEY,
  BEARER_TOKEN,
  FakeLinear,
  OAUTH_CLIENT_ID,
  OAUTH_CLIENT_SECRET,
} from "./server.ts"
import { type Seed, Store } from "./store.ts"
import { parseCase } from "../runner/case.ts"
import { runCase } from "../runner/run.ts"

const world = JSON.parse(
  await readFile(new URL("../world.json", import.meta.url), "utf8"),
) as Seed

async function gql(
  endpoint: string,
  query: string,
  variables: Record<string, unknown> = {},
  auth: string = API_KEY,
) {
  const res = await fetch(endpoint, {
    method: "POST",
    headers: {
      "content-type": "application/json",
      authorization: auth,
    },
    body: JSON.stringify({ query, variables }),
  })
  return {
    status: res.status,
    headers: res.headers,
    body: await res.json() as any,
  }
}

test("fake-linear reports GAP for unimplemented id-taking mutations", async () => {
  const fake = new FakeLinear(new Store(world))
  await fake.start()
  try {
    const res = await gql(
      fake.endpoint,
      `mutation ($id: String!) { projectDelete(id: $id) { success } }`,
      { id: "00000000-0000-4000-8000-000000000001" },
    )
    assert.deepEqual(res.status, 500)
    assert.deepEqual(fake.gaps, [
      "fake: root field Mutation.projectDelete is not implemented",
    ])
  } finally {
    await fake.stop()
  }
})

test("fake-linear implements projectUpdate, initiativeUpdate, documentCreate and documentUpdate", async () => {
  const store = new Store(world, {
    ProjectStatus: [
      {
        id: "10000000-0000-4000-8000-000000000001",
        name: "Planned",
        type: "planned",
      },
      {
        id: "10000000-0000-4000-8000-000000000002",
        name: "Started",
        type: "started",
      },
    ],
    ProjectLabel: [
      { id: "11000000-0000-4000-8000-000000000001", name: "Core" },
    ],
    Project: [
      {
        id: "12000000-0000-4000-8000-000000000001",
        slugId: "proj00000001",
        name: "Alpha",
        description: "Old summary",
        content: "Old content",
        status: "10000000-0000-4000-8000-000000000001",
        teams: ["0c000000-0000-4000-8000-000000000001"],
      },
    ],
    Initiative: [
      {
        id: "13000000-0000-4000-8000-000000000001",
        slugId: "init00000001",
        name: "Roadmap",
        status: "Planned",
      },
    ],
  })
  const fake = new FakeLinear(store)
  await fake.start()
  try {
    // Reject >255 char project description without mutating state.
    const tooLong = await gql(
      fake.endpoint,
      `mutation ($id: String!, $input: ProjectUpdateInput!) {
        projectUpdate(id: $id, input: $input) { success project { id name } }
      }`,
      {
        id: "proj00000001",
        input: { name: "Changed", description: "x".repeat(256) },
      },
    )
    assert.deepEqual(tooLong.status, 200)
    assert.ok(tooLong.body.errors?.length === 1)
    assert.deepEqual(
      store.find("Project", "12000000-0000-4000-8000-000000000001")?.name,
      "Alpha",
    )

    // Valid projectUpdate by slugId.
    const pUp = await gql(
      fake.endpoint,
      `mutation ($id: String!, $input: ProjectUpdateInput!) {
        projectUpdate(id: $id, input: $input) {
          success
          project {
            id
            name
            description
            content
            status { id name }
            lead { id }
            teams { nodes { key } }
            labels { nodes { name } }
            url
          }
        }
      }`,
      {
        id: "proj00000001",
        input: {
          name: "Alpha v2",
          description: "Short summary",
          content: "Long markdown",
          statusId: "10000000-0000-4000-8000-000000000002",
          leadId: "0b000000-0000-4000-8000-000000000001",
          teamIds: [
            "0c000000-0000-4000-8000-000000000001",
            "0c000000-0000-4000-8000-000000000038",
          ],
          labelIds: ["11000000-0000-4000-8000-000000000001"],
        },
      },
    )
    assert.deepEqual(pUp.body.errors, undefined)
    assert.deepEqual(pUp.body.data.projectUpdate.project.name, "Alpha v2")
    assert.deepEqual(pUp.body.data.projectUpdate.project.teams.nodes.length, 2)
    assert.deepEqual(
      pUp.body.data.projectUpdate.project.labels.nodes[0].name,
      "Core",
    )

    // initiativeUpdate + organization field on Initiative.
    const iUp = await gql(
      fake.endpoint,
      `mutation ($id: String!, $input: InitiativeUpdateInput!) {
        initiativeUpdate(id: $id, input: $input) {
          success
          initiative { id name status content owner { id } organization { urlKey } }
        }
      }`,
      {
        id: "init00000001",
        input: {
          name: "Roadmap 2027",
          status: "Active",
          content: "Details",
          ownerId: "0b000000-0000-4000-8000-000000000001",
        },
      },
    )
    assert.deepEqual(iUp.body.errors, undefined)
    assert.deepEqual(
      iUp.body.data.initiativeUpdate.initiative.name,
      "Roadmap 2027",
    )
    assert.deepEqual(
      iUp.body.data.initiativeUpdate.initiative.organization.urlKey,
      "kadoraba",
    )

    // documentCreate + parent conflict + documentUpdate + Document.comments.
    const dBad = await gql(
      fake.endpoint,
      `mutation ($input: DocumentCreateInput!) {
        documentCreate(input: $input) { success document { id } }
      }`,
      {
        input: {
          title: "Bad",
          projectId: "proj00000001",
          initiativeId: "init00000001",
        },
      },
    )
    assert.ok(dBad.body.errors?.length === 1)

    const dCreate = await gql(
      fake.endpoint,
      `mutation ($input: DocumentCreateInput!) {
        documentCreate(input: $input) {
          success
          document { id slugId documentContentId title content project { id } }
        }
      }`,
      {
        input: {
          title: "Spec",
          content: "Anchor target",
          projectId: "proj00000001",
        },
      },
    )
    assert.deepEqual(dCreate.body.errors, undefined)
    const docId = dCreate.body.data.documentCreate.document.id
    const contentId =
      dCreate.body.data.documentCreate.document.documentContentId

    // Attach inline comment on documentContentId and verify Document.comments.
    const cRes = await gql(
      fake.endpoint,
      `mutation ($input: CommentCreateInput!) {
        commentCreate(input: $input) { success comment { id } }
      }`,
      {
        input: {
          documentContentId: contentId,
          body: "Inline",
          quotedText: "Anchor target",
        },
      },
    )
    assert.deepEqual(cRes.body.errors, undefined)

    const dUp = await gql(
      fake.endpoint,
      `mutation ($id: String!, $input: DocumentUpdateInput!) {
        documentUpdate(id: $id, input: $input) {
          success
          document { id title content comments { nodes { body quotedText } } }
        }
      }`,
      { id: docId, input: { title: "Spec v2", content: "Updated body" } },
    )
    assert.deepEqual(dUp.body.errors, undefined)
    assert.deepEqual(dUp.body.data.documentUpdate.document.title, "Spec v2")
    assert.deepEqual(dUp.body.data.documentUpdate.document.comments.nodes, [
      { body: "Inline", quotedText: "Anchor target" },
    ])
    assert.deepEqual(fake.gaps, [])
  } finally {
    await fake.stop()
  }
})

test("fake-linear supports rateLimitStatus, OAuth token/revoke, Bearer auth, partial complexity and request logs", async () => {
  const fake = new FakeLinear(new Store(world))
  await fake.start()
  const origin = new URL(fake.endpoint).origin
  try {
    // rateLimitStatus returns identifier so CLI redaction tests can catch leaks.
    const rl = await gql(
      fake.endpoint,
      `query { rateLimitStatus { identifier kind limits { type allowedAmount remainingAmount } } }`,
    )
    assert.deepEqual(rl.body.data.rateLimitStatus.identifier, API_KEY)
    assert.deepEqual(rl.body.data.rateLimitStatus.limits.length, 2)

    // Static Bearer token works.
    const bearerRes = await gql(
      fake.endpoint,
      `query { viewer { id } }`,
      {},
      `Bearer ${BEARER_TOKEN}`,
    )
    assert.deepEqual(bearerRes.status, 200)
    assert.deepEqual(fake.requests.at(-1)?.authScheme, "bearer")
    assert.deepEqual(fake.requests.at(-1)?.selected, ["id", "viewer"])

    // OAuth client_credentials issue -> use -> revoke -> rejected 401.
    const badClient = await fetch(`${origin}/oauth/token`, {
      method: "POST",
      headers: { "content-type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({
        grant_type: "client_credentials",
        client_id: "wrong",
        client_secret: "wrong",
      }),
    })
    assert.deepEqual(badClient.status, 401)
    await badClient.text()

    const tokRes = await fetch(`${origin}/oauth/token`, {
      method: "POST",
      headers: { "content-type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({
        grant_type: "client_credentials",
        client_id: OAUTH_CLIENT_ID,
        client_secret: OAUTH_CLIENT_SECRET,
        scope: "read,write",
      }),
    })
    assert.deepEqual(tokRes.status, 200)
    const tokJson = await tokRes.json() as { access_token: string }
    assert.deepEqual(fake.oauthSummary(), { issued: 1, revoked: 0, active: 1 })

    const okWithOAuth = await gql(
      fake.endpoint,
      `query { organization { urlKey } }`,
      {},
      `Bearer ${tokJson.access_token}`,
    )
    assert.deepEqual(okWithOAuth.status, 200)

    const revRes = await fetch(`${origin}/oauth/revoke`, {
      method: "POST",
      headers: { "content-type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({ token: tokJson.access_token }),
    })
    assert.deepEqual(revRes.status, 200)
    await revRes.text()
    assert.deepEqual(fake.oauthSummary(), { issued: 1, revoked: 1, active: 0 })

    const afterRevoke = await gql(
      fake.endpoint,
      `query { organization { urlKey } }`,
      {},
      `Bearer ${tokJson.access_token}`,
    )
    assert.deepEqual(afterRevoke.status, 401)

    // Partial complexity fault keeps partial data alongside error.
    fake.faults = [{
      on: "query:viewer",
      action: "partial",
      nullFields: ["organization"],
      errors: [{
        message: "Query too complex",
        extensions: { code: "RATELIMITED" },
      }],
    }]
    const partial = await gql(
      fake.endpoint,
      `query { viewer { id } organization { urlKey } }`,
    )
    assert.deepEqual(partial.status, 200)
    assert.deepEqual(
      partial.body.data.viewer.id,
      "0b000000-0000-4000-8000-000000000001",
    )
    assert.deepEqual(partial.body.data.organization, null)
    assert.deepEqual(partial.body.errors[0].message, "Query too complex")

    // HTTP 429 fault with Retry-After header.
    fake.faults = [{
      on: "query",
      action: "status",
      status: 429,
      headers: { "retry-after": "2" },
      body: {
        errors: [{ message: "Slow down", extensions: { code: "RATELIMITED" } }],
      },
    }]
    const limited = await gql(fake.endpoint, `query { viewer { id } }`)
    assert.deepEqual(limited.status, 429)
    assert.deepEqual(limited.headers.get("retry-after"), "2")
  } finally {
    await fake.stop()
  }
})

test("conformance runner supports !KEY unset, stdout.jsonl, request-count, requests.json and oauth.json", async () => {
  const tmp = await mkdtemp(join(tmpdir(), "linear-runner-probe-"))
  const stub = `${tmp}/stub.sh`
  await writeFile(
    stub,
    `#!/usr/bin/env bash
set -euo pipefail
if [[ -n "\${LINEAR_API_KEY+set}" ]]; then
  echo "LINEAR_API_KEY should have been unset" >&2
  exit 9
fi
tok="$(curl -sS -X POST "$LINEAR_ORIGIN/oauth/token" -d "grant_type=client_credentials&client_id=$LINEAR_CLIENT_ID&client_secret=$LINEAR_CLIENT_SECRET" | sed -n 's/.*"access_token":"\\([^"]*\\)".*/\\1/p')"
curl -sS -X POST "$LINEAR_GRAPHQL_ENDPOINT" -H "content-type: application/json" -H "authorization: Bearer $tok" -d '{"query":"query ($first: Int) { teams(first: $first) { nodes { key } } }","variables":{"first":1}}' >/dev/null
curl -sS -X POST "$LINEAR_ORIGIN/oauth/revoke" -d "token=$tok" >/dev/null
printf '{"id":"ENG-1","status":"completed"}\\n{"id":"ENG-2","status":"unattempted"}\\n'
`,
    { mode: 0o755 },
  )
  try {
    const txtar = `Verifies new v2 runner assertions.
-- env --
!LINEAR_API_KEY
LINEAR_CLIENT_ID=${OAUTH_CLIENT_ID}
LINEAR_CLIENT_SECRET=${OAUTH_CLIENT_SECRET}
LINEAR_ORIGIN={{ORIGIN}}
-- run --
linear stub-batch
-- stdout.jsonl --
[
  {"id": "ENG-1", "status": "completed"},
  {"id": "ENG-2", "status": "unattempted"}
]
-- request-count --
<=3
-- requests.json --
[
  {"...": true, "operation": "oauth", "path": "/oauth/token", "status": 200},
  {"...": true, "operation": "query", "fields": ["teams"], "selected": ["key", "nodes", "teams"], "variables": {"first": 1}, "authScheme": "bearer", "status": 200},
  {"...": true, "operation": "oauth", "path": "/oauth/revoke", "status": 200}
]
-- oauth.json --
{"issued": 1, "revoked": 1, "active": 0}
`
    const parsed = parseCase("probe.txtar", "probe", txtar)
    const res = await runCase(parsed, {
      binary: stub,
      world,
      vars: { TEAM: "ENG", RUN: "zrun" },
      update: false,
      timeoutMs: 10_000,
    })
    assert.deepEqual(res.status, "pass", res.messages.join("\n"))
  } finally {
    await rm(tmp, { recursive: true })
  }
})
