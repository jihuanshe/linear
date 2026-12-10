// Refreshes graphql/schema.graphql from Linear's public introspection endpoint.
// Usage: node graphql/sync-schema.ts [endpoint]
// The endpoint is the argument, else LINEAR_GRAPHQL_ENDPOINT, else Linear's API.
import { writeFile } from "node:fs/promises"
import {
  buildClientSchema,
  getIntrospectionQuery,
  GraphQLSchema,
  type IntrospectionQuery,
  printSchema,
} from "graphql"

const endpoint = process.argv[2] ||
  process.env.LINEAR_GRAPHQL_ENDPOINT ||
  "https://api.linear.app/graphql"
const res = await fetch(endpoint, {
  method: "POST",
  headers: { "Content-Type": "application/json", Accept: "application/json" },
  body: JSON.stringify({
    query: getIntrospectionQuery({ inputValueDeprecation: true }),
  }),
  signal: AbortSignal.timeout(60_000),
})
if (!res.ok) throw new Error(`Introspection failed with HTTP ${res.status}`)
const body = (await res.json()) as {
  data?: IntrospectionQuery
  errors?: { message: string }[]
}
if (body.errors?.length || !body.data) {
  throw new Error(
    `Introspection failed: ${body.errors?.[0]?.message ?? "missing data"}`,
  )
}
const target = new URL("schema.graphql", import.meta.url)
// Sort type definitions by name so upstream reordering does not churn the diff.
const config = buildClientSchema(body.data).toConfig()
const schema = new GraphQLSchema({
  ...config,
  types: [...config.types].sort((a, b) => a.name.localeCompare(b.name, "en")),
})
await writeFile(target, printSchema(schema) + "\n")
console.error(`Wrote ${target.pathname}`)
