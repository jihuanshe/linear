// Package basis implements opaque observed-value guard tokens (`--if-match`)
// and v2 `--base-file` (`{data, meta}`) loading, projection rejection, and
// workspace/object binding checks per SPEC.md section 6.
package basis

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/types"
)

// ValueKind distinguishes missing keys, explicit nulls, empty strings, and
// non-empty strings so their tokens can never collide.
type ValueKind string

const (
	KindMissing ValueKind = "missing"
	KindNull    ValueKind = "null"
	KindEmpty   ValueKind = "empty"
	KindString  ValueKind = "string"
)

// TextToken mints an opaque v2 guard token bound to:
//
//	workspaceId + objectType + objectId + field + valueKind + sha256(rawUtf8Bytes)
func TextToken(workspaceID, objectType, objectID, field string, present bool, value *string) string {
	kind := KindMissing
	var raw []byte
	if present {
		if value == nil {
			kind = KindNull
		} else if *value == "" {
			kind = KindEmpty
		} else {
			kind = KindString
			raw = []byte(*value)
		}
	}
	contentSum := sha256.Sum256(raw)
	h := sha256.New()
	for _, part := range []string{
		"v2",
		workspaceID,
		objectType,
		objectID,
		field,
		string(kind),
		hex.EncodeToString(contentSum[:]),
	} {
		fmt.Fprintf(h, "%d:%s|", len(part), part)
	}
	return "v2:" + hex.EncodeToString(h.Sum(nil))
}

// BaseDocument is a parsed v2 `{data, meta}` entity snapshot from `--base-file`.
type BaseDocument struct {
	Data           types.PresenceMap
	OrganizationID string
	ObjectID       string
	Hashes         map[string]string
}

// ParseBaseDocument parses a v2 `get --json` `{data, meta}` payload and rejects
// field-projected snapshots (`meta.fields` non-empty).
func ParseBaseDocument(raw []byte) (*BaseDocument, error) {
	top, err := types.ParsePresenceMap(raw)
	if err != nil {
		return nil, clierr.Validation(
			"Invalid `--base-file` JSON: expected a `{data, meta}` object.",
			"Generate a basis file with `linear <domain> get <id> --json` without `--fields`.",
		)
	}
	rawData, hasData := top["data"]
	rawMeta, hasMeta := top["meta"]
	if !hasData || !hasMeta {
		return nil, clierr.Validation(
			"Invalid `--base-file` shape: missing `data` or `meta`.",
			"Use a v2 `linear <domain> get <id> --json` output file.",
		)
	}
	var meta struct {
		Organization struct {
			ID string `json:"id"`
		} `json:"organization"`
		Hashes map[string]string `json:"hashes"`
		Fields []string          `json:"fields"`
	}
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		return nil, clierr.Validation("Invalid `meta` object in `--base-file`.", "")
	}
	if len(meta.Fields) > 0 {
		return nil, clierr.Validation(
			"Cannot use a `--fields`-projected snapshot as `--base-file`.",
			"Re-read the full object without `--fields` before passing it to `--base-file`.",
		)
	}
	dataMap, err := types.ParsePresenceMap(rawData)
	if err != nil {
		return nil, clierr.Validation("Invalid `data` object in `--base-file`.", "")
	}
	var objID string
	if rawID, ok := dataMap["id"]; ok {
		_ = json.Unmarshal(rawID, &objID)
	}
	if meta.Organization.ID == "" || objID == "" {
		return nil, clierr.Validation(
			"`--base-file` must contain `meta.organization.id` and `data.id`.",
			"Capture the file from `linear <domain> get <id> --json`.",
		)
	}
	return &BaseDocument{
		Data:           dataMap,
		OrganizationID: meta.Organization.ID,
		ObjectID:       objID,
		Hashes:         meta.Hashes,
	}, nil
}

// ValidateBinding verifies the snapshot belongs to the active workspace and entity.
func (b *BaseDocument) ValidateBinding(workspaceID, objectID string) error {
	if b.OrganizationID != workspaceID {
		return clierr.Conflict(
			fmt.Sprintf("`--base-file` belongs to workspace %q, not active workspace %q.", b.OrganizationID, workspaceID),
			"Switch to the matching workspace or re-read the target object in the current workspace.",
		)
	}
	if b.ObjectID != objectID {
		return clierr.Conflict(
			fmt.Sprintf("`--base-file` is bound to object %q, not target object %q.", b.ObjectID, objectID),
			"Re-read the target object with `--json` and pass its own snapshot to `--base-file`.",
		)
	}
	return nil
}

// ParseFieldPairs parses repeatable `field=value` flags (such as `--if-match` or `--expect`).
func ParseFieldPairs(flagName string, items []string) (map[string]string, error) {
	out := make(map[string]string, len(items))
	for _, item := range items {
		eq := strings.IndexByte(item, '=')
		if eq <= 0 {
			return nil, clierr.Validation(
				fmt.Sprintf("Invalid %s entry %q: expected `field=value`.", flagName, item),
				fmt.Sprintf("Pass `%s <field>=<value>`.", flagName),
			)
		}
		field := strings.TrimSpace(item[:eq])
		val := item[eq+1:]
		if field == "" {
			return nil, clierr.Validation(fmt.Sprintf("Empty field name in %s %q.", flagName, item), "")
		}
		if _, dup := out[field]; dup {
			return nil, clierr.Validation(fmt.Sprintf("Duplicate field %q in %s.", field, flagName), "")
		}
		out[field] = val
	}
	return out, nil
}
