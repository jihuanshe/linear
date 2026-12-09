package cli

import (
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/output"
)

// orgMeta identifies the workspace that owns an entity.
type orgMeta struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	URLKey string `json:"urlKey,omitempty"`
}

// entityEnvelope is the `--json` shape of single-entity reads (SPEC §4.1).
type entityEnvelope struct {
	Data any        `json:"data"`
	Meta entityMeta `json:"meta"`
}

type entityMeta struct {
	Organization orgMeta           `json:"organization"`
	Hashes       map[string]string `json:"hashes"`
	Omitted      []string          `json:"omitted,omitempty"`
}

// listEnvelope is the `--json` shape of list commands (SPEC §4.3).
type listEnvelope[T any] struct {
	Nodes    []T       `json:"nodes"`
	PageInfo PageInfo  `json:"pageInfo"`
	Meta     *listMeta `json:"meta,omitempty"`
}

type listMeta struct {
	Organization orgMeta   `json:"organization"`
	Team         *teamMeta `json:"team,omitempty"`
}

// writeReceipt is the `--json` success shape of writes (SPEC §4.5).
type writeReceipt struct {
	OK           bool          `json:"ok"`
	Effect       clierr.Effect `json:"effect"`
	Data         any           `json:"data"`
	Changes      []changeEntry `json:"changes,omitempty"`
	Verification *verification `json:"verification,omitempty"`
}

type changeEntry struct {
	Field   string `json:"field"`
	Verdict string `json:"verdict"`
	Value   any    `json:"value,omitempty"`
}

type verification struct {
	Status           string   `json:"status"`
	NormalizedFields []string `json:"normalizedFields,omitempty"`
}

func emitReceipt(rt *Runtime, r writeReceipt) error {
	r.OK = true
	return output.EmitJSON(rt.Stdout, r, rt.outputOptions(false))
}
