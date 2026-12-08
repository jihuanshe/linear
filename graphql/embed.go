// Package graphqlassets embeds the single-source-of-truth Linear GraphQL SDL.
package graphqlassets

import _ "embed"

// SchemaSDL is the exact bundled graphql/schema.graphql text.
//
//go:embed schema.graphql
var SchemaSDL string
