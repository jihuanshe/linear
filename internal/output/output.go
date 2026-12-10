// Package output handles machine JSON formatting, explicit disk redirection
// (--output / --spill), --fields dot-path projection, and single-consumer stdin
// arbitration. It NEVER auto-spills --json output by default.
package output

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jihuanshe/linear/internal/clierr"
)

// Options control output formatting and explicit file emission.
type Options struct {
	Pretty       bool
	Fields       []string
	OutputPath   string
	SpillDir     string
	SpillExt     string // File extension for --spill files (e.g. ".json", ".jsonl", ".txt").
	DisallowDisk bool   // True for credentials, signed URLs, and failure receipts.
}

// IsTTY reports whether f is attached to a character terminal.
func IsTTY(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// MarshalJSON encodes v with HTML escaping disabled. Pretty prints with 2-space
// indentation for TTYs or compact single-line JSON for pipes, always ending in `\n`.
func MarshalJSON(v any, pretty bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if pretty {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EmitJSON writes v as JSON to stdout, --output, or --spill.
// `--json` never auto-spills unless OutputPath or SpillDir is explicitly set.
func EmitJSON(stdout io.Writer, v any, opts Options) error {
	if opts.OutputPath != "" && opts.SpillDir != "" {
		return clierr.Validation("Cannot use --output and --spill together.", "")
	}
	if opts.DisallowDisk && (opts.OutputPath != "" || opts.SpillDir != "") {
		return clierr.Validation(
			"This command's output cannot be written via --output or --spill.",
			"Read stdout directly instead of saving sensitive payloads to disk.",
		)
	}
	if len(opts.Fields) > 0 {
		projected, err := Project(v, opts.Fields)
		if err != nil {
			return err
		}
		v = projected
	}
	data, err := MarshalJSON(v, opts.Pretty)
	if err != nil {
		return clierr.Wrap(clierr.InternalError, "Failed to serialize JSON output.", "", err)
	}
	if opts.SpillExt == "" {
		opts.SpillExt = ".json"
	}
	return EmitBytes(stdout, data, opts)
}

// EmitBytes writes pre-encoded bytes to stdout, --output, or --spill.
func EmitBytes(stdout io.Writer, data []byte, opts Options) error {
	if opts.OutputPath != "" && opts.SpillDir != "" {
		return clierr.Validation("Cannot use --output and --spill together.", "")
	}
	if opts.DisallowDisk && (opts.OutputPath != "" || opts.SpillDir != "") {
		return clierr.Validation(
			"This command's output cannot be written via --output or --spill.",
			"Read stdout directly instead of saving sensitive payloads to disk.",
		)
	}
	if opts.OutputPath != "" {
		dir := filepath.Dir(opts.OutputPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return clierr.Wrap(clierr.InternalError, fmt.Sprintf("Failed to create directory %s.", dir), "", err)
			}
		}
		if err := os.WriteFile(opts.OutputPath, data, 0o600); err != nil {
			return clierr.Wrap(clierr.InternalError, fmt.Sprintf("Failed to write %s.", opts.OutputPath), "", err)
		}
		return nil
	}
	if opts.SpillDir != "" {
		_, statErr := os.Stat(opts.SpillDir)
		createdDir := os.IsNotExist(statErr)
		if createdDir {
			if err := os.MkdirAll(opts.SpillDir, 0o700); err != nil {
				return clierr.Wrap(clierr.InternalError, fmt.Sprintf("Failed to create spill directory %s.", opts.SpillDir), "", err)
			}
			if err := os.Chmod(opts.SpillDir, 0o700); err != nil {
				return clierr.Wrap(clierr.InternalError, fmt.Sprintf("Failed to set permissions on %s.", opts.SpillDir), "", err)
			}
		} else if statErr != nil {
			return clierr.Wrap(clierr.InternalError, fmt.Sprintf("Failed to inspect spill directory %s.", opts.SpillDir), "", statErr)
		}
		ext := opts.SpillExt
		if ext == "" {
			ext = ".txt"
		}
		f, err := os.CreateTemp(opts.SpillDir, "linear-*"+ext)
		if err != nil {
			return clierr.Wrap(clierr.InternalError, "Failed to create spill file.", "", err)
		}
		path := f.Name()
		_ = f.Chmod(0o600)
		_, wErr := f.Write(data)
		cErr := f.Close()
		if wErr != nil || cErr != nil {
			_ = os.Remove(path)
			if wErr != nil {
				return clierr.Wrap(clierr.InternalError, "Failed to write spill file.", "", wErr)
			}
			return clierr.Wrap(clierr.InternalError, "Failed to close spill file.", "", cErr)
		}
		sum := sha256.Sum256(data)
		summary := map[string]any{
			"path":   path,
			"bytes":  len(data),
			"sha256": hex.EncodeToString(sum[:]),
		}
		line, err := MarshalJSON(summary, opts.Pretty)
		if err != nil {
			return clierr.Wrap(clierr.InternalError, "Failed to encode spill summary.", "", err)
		}
		_, err = stdout.Write(line)
		return err
	}
	_, err := stdout.Write(data)
	return err
}

// ParseFields splits a comma-separated --fields flag and validates non-empty paths.
func ParseFields(spec string) ([]string, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, clierr.Validation("`--fields` must not be empty.", "Use comma-separated paths such as `--fields id,title,state.name`.")
	}
	parts := strings.Split(spec, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, clierr.Validation("--fields contains an empty field path.", "Use comma-separated paths such as `--fields id,title,state.name`.")
		}
		for _, seg := range strings.Split(p, ".") {
			if seg == "" {
				return nil, clierr.Validation(fmt.Sprintf("Invalid field path %q in --fields.", p), "Remove leading, trailing, or repeated dots.")
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// ValidateEnvelopedFields rejects --fields paths whose first segment is an
// envelope key on enveloped commands.
func ValidateEnvelopedFields(fields []string) error {
	for _, p := range fields {
		first, rest, hasDot := strings.Cut(p, ".")
		switch first {
		case "data", "nodes":
			suggestion := fmt.Sprintf("Omit `%s` and pass payload field paths directly (e.g. `--fields id,title`); envelope keys are always preserved.", first)
			if hasDot && rest != "" {
				suggestion = fmt.Sprintf("Drop the `%s.` prefix (use `%s` instead); paths are relative to the payload object and envelope keys are always preserved.", first, rest)
			}
			return clierr.Validation(
				fmt.Sprintf("Invalid `--fields` path %q: envelope key %q must not be used as a prefix.", p, first),
				suggestion,
			)
		case "meta", "ok", "effect", "pageInfo", "changes", "verification", "resolutions", "reconciliation":
			return clierr.Validation(
				fmt.Sprintf("Invalid `--fields` path %q: envelope key %q is always preserved and cannot be projected.", p, first),
				fmt.Sprintf("Remove %q from `--fields`; paths select fields inside the payload object and envelope keys (`meta`, `ok`, `effect`, `pageInfo`, etc.) are always preserved.", first),
			)
		}
	}
	return nil
}

// Project crops a JSON-serializable value to the requested dot-separated paths.
// For enveloped outputs (`{data, meta}`, `{ok, effect, data, ...}`, and
// `{nodes, pageInfo, ...}`), paths are relative to the payload object (`data`
// or each element of `nodes`) and envelope keys are always preserved.
// For flat top-level JSON objects (or arrays of objects), paths are relative to
// the top-level object.
func Project(v any, fields []string) (any, error) {
	raw, err := MarshalJSON(v, false)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return nil, err
	}
	if arr, isArr := decoded.([]any); isArr {
		projected := make([]any, len(arr))
		for i, item := range arr {
			if m, isObj := item.(map[string]any); isObj {
				projected[i] = pickPaths(m, fields)
			} else {
				projected[i] = item
			}
		}
		return projected, nil
	}
	obj, ok := decoded.(map[string]any)
	if !ok {
		return decoded, nil
	}
	if dataVal, hasData := obj["data"]; hasData {
		if metaVal, hasMeta := obj["meta"].(map[string]any); hasMeta {
			if dataObj, isObj := dataVal.(map[string]any); isObj {
				if err := ValidateEnvelopedFields(fields); err != nil {
					return nil, err
				}
				obj["data"] = pickPaths(dataObj, fields)
				metaCopy := make(map[string]any, len(metaVal)+1)
				for k, mv := range metaVal {
					metaCopy[k] = mv
				}
				metaCopy["fields"] = fields
				obj["meta"] = metaCopy
				return obj, nil
			}
		}
		if _, hasOK := obj["ok"].(bool); hasOK {
			if _, hasEffect := obj["effect"].(string); hasEffect {
				if err := ValidateEnvelopedFields(fields); err != nil {
					return nil, err
				}
				if dataObj, isObj := dataVal.(map[string]any); isObj {
					obj["data"] = pickPaths(dataObj, fields)
				}
				return obj, nil
			}
		}
	}
	if nodes, hasNodes := obj["nodes"].([]any); hasNodes {
		if _, hasPI := obj["pageInfo"]; hasPI {
			if err := ValidateEnvelopedFields(fields); err != nil {
				return nil, err
			}
			projectedNodes := make([]any, len(nodes))
			for i, item := range nodes {
				if m, isObj := item.(map[string]any); isObj {
					projectedNodes[i] = pickPaths(m, fields)
				} else {
					projectedNodes[i] = item
				}
			}
			obj["nodes"] = projectedNodes
			return obj, nil
		}
	}
	return pickPaths(obj, fields), nil
}

func pickPaths(src map[string]any, fields []string) map[string]any {
	dst := make(map[string]any)
	for _, path := range fields {
		copyPath(src, dst, strings.Split(path, "."))
	}
	return dst
}

func copyPath(src, dst map[string]any, segs []string) {
	if len(segs) == 0 {
		return
	}
	key := segs[0]
	val, exists := src[key]
	if !exists {
		return
	}
	if len(segs) == 1 {
		dst[key] = val
		return
	}
	if arrSrc, ok := val.([]any); ok {
		arrDst, ok := dst[key].([]any)
		if !ok || len(arrDst) != len(arrSrc) {
			arrDst = make([]any, len(arrSrc))
			for i, item := range arrSrc {
				if _, isObj := item.(map[string]any); isObj {
					arrDst[i] = make(map[string]any)
				} else {
					arrDst[i] = item
				}
			}
			dst[key] = arrDst
		}
		for i, item := range arrSrc {
			if mSrc, isObj := item.(map[string]any); isObj {
				if mDst, isDstObj := arrDst[i].(map[string]any); isDstObj {
					copyPath(mSrc, mDst, segs[1:])
				}
			}
		}
		return
	}
	childSrc, ok := val.(map[string]any)
	if !ok {
		return
	}
	childDst, ok := dst[key].(map[string]any)
	if !ok {
		childDst = make(map[string]any)
		dst[key] = childDst
	}
	copyPath(childSrc, childDst, segs[1:])
}

// StdinGuard ensures at most one `-` (stdin) consumer runs per invocation.
type StdinGuard struct {
	owner string
	r     io.Reader
	data  []byte
	read  bool
}

func NewStdinGuard(r io.Reader) *StdinGuard {
	return &StdinGuard{r: r}
}

// Claim reserves stdin for the named option/argument before any auth or network call.
func (g *StdinGuard) Claim(consumer string) error {
	if g.owner != "" {
		return clierr.Validation(
			fmt.Sprintf("At most one stdin (`-`) input is allowed per command (both %s and %s read stdin).", g.owner, consumer),
			"Pass one of the inputs via a file path or inline value instead of `-`.",
		)
	}
	g.owner = consumer
	return nil
}

// Read claims stdin (if not already claimed by the same consumer) and reads it fully.
func (g *StdinGuard) Read(consumer string) ([]byte, error) {
	if g.owner != consumer {
		if err := g.Claim(consumer); err != nil {
			return nil, err
		}
	}
	if g.read {
		return g.data, nil
	}
	b, err := io.ReadAll(g.r)
	if err != nil {
		return nil, clierr.Wrap(clierr.InternalError, "Failed to read stdin.", "", err)
	}
	g.data = b
	g.read = true
	return b, nil
}
