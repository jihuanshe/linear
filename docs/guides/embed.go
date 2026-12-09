// Package guideassets embeds the single-source-of-truth Markdown guides.
package guideassets

import "embed"

// Files embeds every retained guide Markdown file under docs/guides/.
//
//go:embed *.md
var Files embed.FS
