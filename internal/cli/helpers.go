package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/editor"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/ui"
)

// nextCursorStrict advances cursor pagination and rejects empty or repeated cursors.
func nextCursorStrict(hasNextPage bool, endCursor *string, seen map[string]struct{}, label string) (*string, bool, error) {
	if !hasNextPage {
		return nil, false, nil
	}
	if endCursor == nil || strings.TrimSpace(*endCursor) == "" {
		return nil, false, clierr.Wrap(
			clierr.GraphQLError,
			fmt.Sprintf("Pagination error on %s: hasNextPage is true without endCursor.", label),
			"",
			fmt.Errorf("pagination: target=%s hasNextPage=true endCursor=<empty>", label),
		)
	}
	c := *endCursor
	if _, dup := seen[c]; dup {
		return nil, false, clierr.Wrap(
			clierr.GraphQLError,
			fmt.Sprintf("Pagination error on %s: repeated endCursor %q.", label, c),
			"",
			fmt.Errorf("pagination: target=%s repeated_cursor=%q seen_count=%d", label, c, len(seen)),
		)
	}
	seen[c] = struct{}{}
	return &c, true, nil
}

// PageInfo matches the GraphQL connection PageInfo object without renaming fields.
type PageInfo struct {
	HasNextPage     bool    `json:"hasNextPage"`
	HasPreviousPage bool    `json:"hasPreviousPage"`
	StartCursor     *string `json:"startCursor"`
	EndCursor       *string `json:"endCursor"`
}

// Connection wraps a single GraphQL page result for generic pagination.
type Connection[T any] struct {
	Nodes    []T      `json:"nodes"`
	PageInfo PageInfo `json:"pageInfo"`
}

// fetchAllPages pulls pages via `fetch(after, pageSize)` up to `limit` items
// (or all pages when `fetchAll` is true).
func fetchAllPages[T any](
	ctx context.Context,
	limit int,
	fetchAll bool,
	defaultPage int,
	fetch func(ctx context.Context, after *string, first int) (Connection[T], error),
) ([]T, PageInfo, error) {
	if defaultPage <= 0 {
		defaultPage = 50
	}
	var all []T
	var cursor *string
	seen := map[string]struct{}{}
	var firstPI, lastPI PageInfo
	hasAnyPage := false
	hasFirstNonEmpty := false
	for {
		first := defaultPage
		if !fetchAll && limit > 0 {
			rem := limit - len(all)
			if rem <= 0 {
				break
			}
			if rem < first {
				first = rem
			}
		}
		page, err := fetch(ctx, cursor, first)
		if err != nil {
			return nil, PageInfo{}, err
		}
		if !hasAnyPage {
			firstPI = page.PageInfo
			hasAnyPage = true
		}
		if !hasFirstNonEmpty && len(page.Nodes) > 0 {
			firstPI = page.PageInfo
			hasFirstNonEmpty = true
		}
		all = append(all, page.Nodes...)
		lastPI = page.PageInfo
		if !fetchAll && limit > 0 && len(all) >= limit {
			if len(all) > limit {
				all = all[:limit]
				lastPI.HasNextPage = true
			}
			break
		}
		if !page.PageInfo.HasNextPage {
			break
		}
		if page.PageInfo.EndCursor == nil || *page.PageInfo.EndCursor == "" {
			return nil, PageInfo{}, clierr.Wrap(
				clierr.GraphQLError,
				"Upstream reported hasNextPage=true with empty endCursor.",
				"",
				fmt.Errorf("pagination: collected=%d hasNextPage=true endCursor=<empty>", len(all)),
			)
		}
		next := *page.PageInfo.EndCursor
		if _, dup := seen[next]; dup {
			return nil, PageInfo{}, clierr.Wrap(
				clierr.GraphQLError,
				fmt.Sprintf("Pagination aborted: repeated cursor %q.", next),
				"",
				fmt.Errorf("pagination: collected=%d repeated_cursor=%q seen_count=%d", len(all), next, len(seen)),
			)
		}
		seen[next] = struct{}{}
		cursor = &next
	}
	if hasAnyPage {
		lastPI.StartCursor = firstPI.StartCursor
		lastPI.HasPreviousPage = firstPI.HasPreviousPage
	}
	if all == nil {
		all = []T{}
	}
	return all, lastPI, nil
}

// parseLimitArgs enforces SPEC.md section 3: default 50, rejects `--limit 0`
// or negative values, and rejects combining `--limit` with `--all`.
func parseLimitArgs(limit int, hasLimit, all bool) (int, bool, error) {
	if hasLimit && all {
		return 0, false, clierr.Validation("Cannot combine `--limit` and `--all`.", "Specify either a positive `--limit <n>` or `--all`.")
	}
	if hasLimit && limit <= 0 {
		return 0, false, clierr.Validation(
			fmt.Sprintf("Invalid `--limit` value %d: must be a positive integer.", limit),
			"Pass `--all` to fetch every page instead of `--limit 0`.",
		)
	}
	if all {
		return 0, true, nil
	}
	if !hasLimit {
		return 50, false, nil
	}
	return limit, false, nil
}

// emitList writes `{nodes, pageInfo, meta?}` for `--json`, one node per line
// for `--jsonl`, quiet lines for `-q`, or runs `renderText` for human mode.
func emitList[T any](
	rt *Runtime,
	nodes []T,
	pi PageInfo,
	meta *listMeta,
	quietLine func(T) string,
	renderText func(style ui.Style, w io.Writer),
) error {
	if nodes == nil {
		nodes = []T{}
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, listEnvelope[T]{Nodes: nodes, PageInfo: pi, Meta: meta}, rt.outputOptions(false))
	}
	if rt.Root.JSONL {
		var buf bytes.Buffer
		for _, node := range nodes {
			var item any = node
			if len(rt.Fields) > 0 {
				proj, err := output.Project(item, rt.Fields)
				if err != nil {
					return err
				}
				item = proj
			}
			line, err := output.MarshalJSON(item, false)
			if err != nil {
				return clierr.Wrap(clierr.InternalError, "Failed to encode JSONL node.", "", err)
			}
			if rt.Root.Output != "" || rt.Root.Spill != "" {
				buf.Write(line)
			} else {
				if _, err := rt.Stdout.Write(line); err != nil {
					return err
				}
				flushWriter(rt.Stdout)
			}
		}
		if rt.Root.Output != "" || rt.Root.Spill != "" {
			opts := rt.outputOptions(false)
			opts.SpillExt = ".jsonl"
			return output.EmitBytes(rt.Stdout, buf.Bytes(), opts)
		}
		return nil
	}
	if rt.Root.Quiet {
		for _, node := range nodes {
			_, _ = fmt.Fprintln(rt.Stdout, quietLine(node))
		}
		return nil
	}
	renderText(ui.NewStyle(rt.StdoutTTY), rt.Stdout)
	if pi.HasNextPage {
		_, _ = fmt.Fprintln(rt.Stderr, "Note: more items exist; pass `--all` or a higher `--limit` to fetch more.")
	}
	return nil
}

type batchReceipt struct {
	ID     string               `json:"id"`
	Status string               `json:"status"` // completed | failed | unknown | unattempted
	Effect clierr.Effect        `json:"effect"`
	Data   any                  `json:"data,omitempty"`
	Error  *clierr.ErrorPayload `json:"error,omitempty"`
}

// stopBatch marks a target failure that leaves state shared with later targets
// unconfirmed; runTargets reports it and leaves the rest unattempted.
type stopBatch struct{ error }

func (e stopBatch) Unwrap() error { return e.error }

// validateBatchWriteFlags rejects flags incompatible with multi-ID or streaming
// batch writes before any auth, network, or remote mutation occurs.
func validateBatchWriteFlags(rt *Runtime, multiID bool) error {
	if multiID && rt.Root.JSON {
		return clierr.Validation(
			"Multi-target batch writes do not support `--json`.",
			"Use `--jsonl` for streaming NDJSON output.",
		)
	}
	if multiID || rt.Root.JSONL {
		if rt.flagSet("output") || rt.Root.Output != "" {
			return clierr.Validation(
				"Batch writes do not support `--output` (`-o`).",
				"Read streamed output directly from stdout.",
			)
		}
		if rt.flagSet("spill") || rt.Root.Spill != "" {
			return clierr.Validation(
				"Batch writes do not support `--spill`.",
				"Read streamed output directly from stdout.",
			)
		}
		if rt.flagSet("fields") || len(rt.Fields) > 0 {
			return clierr.Validation(
				"Batch writes do not support `--fields`.",
				"Omit `--fields` when running multi-target or `--jsonl` batch writes.",
			)
		}
	}
	return nil
}

// runTargets applies doOne to each target in order (SPEC §4.6). `--jsonl` mode
// streams one NDJSON receipt per target, flushed before the next dispatch;
// `--quiet` prints one identifier per applied target; text mode prints textLine
// for each success and a diagnostic for each failure on stderr. A failure
// continues with the next target; an unknown effect or a signal stops
// dispatching and reports the rest as unattempted, as does a stopBatch failure.
func runTargets(
	rt *Runtime,
	targets []string,
	doOne func(string) (any, clierr.Effect, error),
	textLine func(string, clierr.Effect) string,
	quietLine func(string, any) string,
) error {
	machine := rt.Root.JSONL
	unattempted := func(rest []string) {
		if machine {
			for _, t := range rest {
				_ = emitBatchLine(rt.Stdout, batchReceipt{ID: t, Status: "unattempted", Effect: clierr.EffectNone})
			}
		}
	}
	var firstErr *clierr.Error
	for i, t := range targets {
		if rt.DispatchCtx.Err() != nil {
			unattempted(targets[i:])
			break
		}
		data, eff, err := doOne(t)
		rt.recordEffect(eff)
		if err == nil {
			if machine {
				if wErr := emitBatchLine(rt.Stdout, batchReceipt{ID: t, Status: "completed", Effect: eff, Data: data}); wErr != nil {
					return wErr
				}
			} else if rt.Root.Quiet {
				if eff == clierr.EffectApplied {
					_, _ = fmt.Fprintln(rt.Stdout, quietLine(t, data))
				}
			} else {
				_, _ = fmt.Fprintln(rt.Stdout, rt.sanitizeLine(textLine(t, eff)))
			}
			continue
		}
		ce := clierr.As(err)
		ce.Effect = clierr.MergeEffect(ce.Effect, eff)
		if firstErr == nil {
			firstErr = ce
		}
		ep := ce.Envelope().Error
		if ce.Effect == clierr.EffectUnknown {
			if machine {
				_ = emitBatchLine(rt.Stdout, batchReceipt{ID: t, Status: "unknown", Effect: clierr.EffectUnknown, Error: &ep})
			} else {
				_, _ = fmt.Fprintf(rt.Stderr, "%s: unknown (%s); stopping remaining %d item(s)\n", t, ce.Message, len(targets)-i-1)
			}
			unattempted(targets[i+1:])
			return &rawExitError{code: 7}
		}
		_, stop := errors.AsType[stopBatch](err)
		if machine {
			_ = emitBatchLine(rt.Stdout, batchReceipt{ID: t, Status: "failed", Effect: ce.Effect, Error: &ep})
		} else if stop {
			_, _ = fmt.Fprintf(rt.Stderr, "%s: failed (%s); stopping remaining %d item(s)\n", t, ce.Message, len(targets)-i-1)
		} else {
			_, _ = fmt.Fprintf(rt.Stderr, "%s: failed (%s)\n", t, ce.Message)
		}
		if stop {
			unattempted(targets[i+1:])
			break
		}
	}
	if firstErr == nil {
		return nil
	}
	if rt.effect == clierr.EffectApplied {
		return &rawExitError{code: 8}
	}
	return &rawExitError{code: firstErr.ExitCode()}
}

// emitBatchLine serializes one compact NDJSON receipt and immediately flushes
// stdout BEFORE the caller may dispatch the next remote mutation.
func emitBatchLine(w io.Writer, rec batchReceipt) error {
	line, err := output.MarshalJSON(rec, false)
	if err != nil {
		return err
	}
	if _, err := w.Write(line); err != nil {
		return err
	}
	flushWriter(w)
	return nil
}

func flushWriter(w io.Writer) {
	if f, ok := w.(interface{ Flush() error }); ok {
		_ = f.Flush()
	}
	// Note: *os.File writes unbuffered directly via write(2) syscall in Go, so
	// pipes immediately deliver each line to the reader without Sync().
}

// readLinesSpec reads newline-delimited non-empty entries from a file or `-`.
func readLinesSpec(flagName, spec string, guard *output.StdinGuard) ([]string, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, clierr.Validation(fmt.Sprintf("%s path must not be empty.", flagName), "")
	}
	var raw []byte
	var err error
	if spec == "-" {
		raw, err = guard.Read(fmt.Sprintf("`%s -`", flagName))
	} else {
		raw, err = os.ReadFile(spec)
	}
	if err != nil {
		return nil, clierr.Validation(fmt.Sprintf("Failed to read %s %q: %v", flagName, spec, err), "")
	}
	var out []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

// readTextInput reads verbatim text from --<flag>, --<flag>-file <path|->, or --edit.
// Literal text flags NEVER parse `@file` or `-`.
func readTextInput(
	rt *Runtime,
	flagLabel string,
	hasInline bool, inlineVal string,
	hasFile bool, fileSpec string,
	useEdit bool, initialForEdit string,
) (string, bool, error) {
	count := 0
	if hasInline {
		count++
	}
	if hasFile {
		count++
	}
	if useEdit {
		count++
	}
	if count > 1 {
		return "", false, clierr.Validation(
			fmt.Sprintf("Use only one of `--%s`, `--%s-file`, or `--edit`.", flagLabel, flagLabel),
			"",
		)
	}
	if hasInline {
		return inlineVal, true, nil
	}
	if hasFile {
		var raw []byte
		var err error
		if fileSpec == "-" {
			raw, err = rt.StdinGuard.Read(fmt.Sprintf("`--%s-file -`", flagLabel))
		} else {
			raw, err = os.ReadFile(fileSpec)
		}
		if err != nil {
			return "", false, clierr.Validation(fmt.Sprintf("Failed to read `--%s-file` %q: %v", flagLabel, fileSpec, err), "")
		}
		if !utf8.Valid(raw) {
			return "", false, clierr.Validation(fmt.Sprintf("Invalid UTF-8 bytes in `--%s-file` %q.", flagLabel, fileSpec), "Encode text files as valid UTF-8.")
		}
		return string(raw), true, nil
	}
	if useEdit {
		if rt.Root.JSON || rt.Root.JSONL {
			return "", false, clierr.Validation(
				"`--edit` cannot be used with `--json` or `--jsonl`.",
				fmt.Sprintf("Provide `--%s` or `--%s-file` instead.", flagLabel, flagLabel),
			)
		}
		edited, err := editor.Edit(initialForEdit, func(k string) string {
			v, _ := rt.mergedEnv(k)
			return v
		}, rt.Stdin, rt.realStdout(), rt.Stderr)
		if err != nil {
			return "", false, err
		}
		return edited, true, nil
	}
	return "", false, nil
}

// applyReplaceOldNew performs exact unique literal substring replacement.
func applyReplaceOldNew(current *string, oldStr, newStr, field string) (string, bool, error) {
	cur := ""
	if current != nil {
		cur = *current
	}
	count := strings.Count(cur, oldStr)
	if count == 0 {
		return "", false, clierr.Conflict(
			fmt.Sprintf("`--replace-old` did not match any text in `%s`.", field),
			"Re-read the object with `--json` and provide an exact unique substring.",
		).WithDetails(map[string]any{"fields": []string{field}, "matches": 0})
	}
	if count > 1 {
		return "", false, clierr.Conflict(
			fmt.Sprintf("`--replace-old` matched %d places in `%s`; expected exactly 1.", count, field),
			"Include more surrounding context in `--replace-old` so the match is unique.",
		).WithDetails(map[string]any{"fields": []string{field}, "matches": count})
	}
	replaced := strings.Replace(cur, oldStr, newStr, 1)
	return replaced, replaced != cur, nil
}

// isComplexityErrorWithoutData reports true ONLY for explicit GraphQL query
// complexity errors with NO partial `data` (never HTTP 429 rate-limiting).
func isComplexityErrorWithoutData(raw *graphql.RawResponse) bool {
	if raw == nil || raw.DataNonNil || raw.StatusCode == 429 || len(raw.Errors) == 0 {
		return false
	}
	for _, e := range raw.Errors {
		msg := strings.ToLower(e.Message)
		if strings.Contains(msg, "complex") || strings.Contains(msg, "query complexity") {
			return true
		}
	}
	return false
}

// confirmDelete permits destructive deletion with `--yes` or interactive confirmation.
func confirmDelete(rt *Runtime, yes bool, prompt string) error {
	if yes {
		return nil
	}
	if f, ok := rt.Stdin.(*os.File); !ok || !output.IsTTY(f) || rt.Root.JSON || rt.Root.JSONL {
		return clierr.Validation(
			"Deleting requires `--yes` in non-interactive or JSON mode.",
			"Re-run with `--yes` to confirm deletion.",
		)
	}
	if v, _ := rt.mergedEnv("LINEAR_PROMPT_DISABLED"); v == "1" {
		return clierr.Validation("Deleting requires `--yes` when LINEAR_PROMPT_DISABLED=1.", "")
	}
	_, _ = fmt.Fprintf(rt.Stderr, "%s [y/N]: ", prompt)
	line, _ := bufio.NewReader(rt.Stdin).ReadString('\n')
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans != "y" && ans != "yes" {
		return clierr.Validation("Deletion cancelled.", "")
	}
	return nil
}

func openBrowser(rawURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	if err := cmd.Start(); err != nil {
		return clierr.Wrap(clierr.InternalError, fmt.Sprintf("Failed to open browser for %s.", rawURL), "", err)
	}
	return nil
}

func decodeRawMap(raw json.RawMessage) map[string]any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	_ = dec.Decode(&m)
	return m
}

// viewOf decodes the typed view of a pass-through node already held as a map,
// such as a sub-connection node after paginateSubConnection appended later
// pages. A field missing from m or of the wrong JSON type stays zero.
func viewOf[V any](m map[string]any) V {
	var v V
	if b, err := json.Marshal(m); err == nil {
		_ = json.Unmarshal(b, &v)
	}
	return v
}

func parseIncludeSet(spec string, full bool, allowed []string) (map[string]bool, error) {
	out := map[string]bool{}
	if full {
		for _, a := range allowed {
			out[a] = true
		}
		return out, nil
	}
	if strings.TrimSpace(spec) == "" {
		return out, nil
	}
	allowedSet := map[string]bool{}
	for _, a := range allowed {
		allowedSet[a] = true
	}
	for part := range strings.SplitSeq(spec, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		if !allowedSet[p] {
			return nil, clierr.Validation(
				fmt.Sprintf("Unknown `--include` value %q.", p),
				fmt.Sprintf("Allowed values: %s", strings.Join(allowed, ", ")),
			)
		}
		out[p] = true
	}
	return out, nil
}

func queryExec(ctx context.Context, client *graphql.Client, query string, vars map[string]any) (*graphql.RawResponse, error) {
	raw, err := client.Do(ctx, graphql.Request{Query: query, Variables: vars})
	if err != nil {
		return nil, err
	}
	if len(raw.Errors) > 0 {
		return raw, clierr.Wrap(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "", raw.DebugError())
	}
	return raw, nil
}

// hasSubfieldError reports whether any GraphQL error occurred inside a nested
// selection (path length > 1), which means a mutation resolver already ran and
// non-null error bubbling collapsed `data` to null.
func hasSubfieldError(errs []graphql.GraphQLErrorItem) bool {
	for _, e := range errs {
		if len(e.Path) > 1 {
			return true
		}
	}
	return false
}

// mutationErrorWithoutData translates a GraphQL mutation response with errors
// and null/missing `data`, preserving `effect: unknown` (exit 7) whenever a
// nested receipt field failed after the root mutation resolver executed.
func mutationErrorWithoutData(rt *Runtime, raw *graphql.RawResponse) error {
	reportOAuthWriteHint(rt)
	code := graphql.ClassifyErrors(raw)
	msg := raw.Errors[0].Message
	if hasSubfieldError(raw.Errors) {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.Wrap(
			code,
			msg,
			"A receipt subfield failed after mutation execution; inspect Linear before retrying.",
			raw.DebugError(),
		).WithEffect(clierr.EffectUnknown)
	}
	return clierr.Wrap(code, msg, "", raw.DebugError())
}

// mutate dispatches one mutation and judges its receipt the same way for every
// command (SPEC §5, applied wins): a transport error keeps its classified
// effect, errors without data go through mutationErrorWithoutData, a missing or
// false `data.<field>.success` is unknown, and `success: true` is applied — any
// GraphQL error next to it then becomes VerificationError. On success it
// decodes `data.<field>` into receipt (when non-nil). what names the write in
// messages, e.g. "Comment deletion".
func mutate(rt *Runtime, client *graphql.Client, query string, vars map[string]any, field, what string, receipt any) error {
	raw, err := client.Do(rt.InflightCtx, graphql.Request{Query: query, Variables: vars})
	if err != nil {
		ce := clierr.As(err)
		rt.recordEffect(ce.Effect)
		return ce
	}
	if len(raw.Errors) > 0 && !raw.DataNonNil {
		return mutationErrorWithoutData(rt, raw)
	}
	var data map[string]json.RawMessage
	var ack struct {
		Success bool `json:"success"`
	}
	if raw.DecodeData(&data) != nil || json.Unmarshal(data[field], &ack) != nil || !ack.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.Wrap(clierr.GraphQLError, what+" was not confirmed.", "Inspect Linear before retrying this write.", raw.DebugError()).
			WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if len(raw.Errors) > 0 {
		return clierr.Wrap(clierr.VerificationError, fmt.Sprintf("%s succeeded, but Linear also returned an error: %s", what, raw.Errors[0].Message),
			"Inspect Linear to confirm the final state before retrying.", raw.DebugError()).WithEffect(clierr.EffectApplied)
	}
	if receipt != nil {
		if err := json.Unmarshal(data[field], receipt); err != nil {
			return clierr.Wrap(clierr.VerificationError, what+" succeeded, but the receipt payload was invalid.", "", err).
				WithEffect(clierr.EffectApplied)
		}
	}
	return nil
}

// receiptMismatch reports an applied write whose receipt payload is incomplete or mismatched.
func receiptMismatch(what string) error {
	return clierr.New(clierr.VerificationError, what+" succeeded, but the receipt payload was incomplete or mismatched.",
		"Inspect Linear to confirm the final state before retrying.").WithEffect(clierr.EffectApplied)
}

// recordRawMutationEffect inspects a raw `linear api` mutation envelope and
// records confirmed (`applied`) or ambiguous subfield (`unknown`) effects
// BEFORE attempting stdout / `--output` / `--spill` emission.
func recordRawMutationEffect(rt *Runtime, raw *graphql.RawResponse) {
	if raw == nil {
		return
	}
	if raw.DataNonNil {
		var dataMap map[string]json.RawMessage
		if err := raw.DecodeData(&dataMap); err == nil {
			for _, fieldRaw := range dataMap {
				if len(fieldRaw) == 0 || string(bytes.TrimSpace(fieldRaw)) == "null" {
					continue
				}
				var obj map[string]any
				if json.Unmarshal(fieldRaw, &obj) == nil {
					if ok, has := obj["success"].(bool); has {
						if ok {
							rt.recordEffect(clierr.EffectApplied)
						}
						continue
					}
					rt.recordEffect(clierr.EffectApplied)
				}
			}
		}
		if len(raw.Errors) > 0 && hasSubfieldError(raw.Errors) && rt.effect == clierr.EffectNone {
			rt.recordEffect(clierr.EffectUnknown)
		}
		return
	}
	if hasSubfieldError(raw.Errors) {
		rt.recordEffect(clierr.EffectUnknown)
	}
}

// validateCalendarDate checks that val is a strict YYYY-MM-DD calendar date.
func validateCalendarDate(flag, val string) error {
	if len(val) == 10 {
		if t, err := time.Parse("2006-01-02", val); err == nil && t.Format("2006-01-02") == val {
			return nil
		}
	}
	return clierr.Validation(
		fmt.Sprintf("Invalid `%s` %q: expected a valid YYYY-MM-DD calendar date.", flag, val),
		"Pass a real calendar date in YYYY-MM-DD format, e.g. 2026-03-15.",
	)
}

func emitWebOpen(rt *Runtime, u string, data map[string]any, org orgMeta) error {
	if err := openBrowser(u); err != nil {
		return err
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, entityEnvelope{
			Data: data,
			Meta: entityMeta{Organization: org},
		}, rt.outputOptions(false))
	}
	if !rt.Root.Quiet {
		_, err := fmt.Fprintln(rt.Stdout, rt.sanitizeLine(u))
		return err
	}
	return nil
}

func verificationFailureError(msg, suggestion, verStatus string, fields []string, cause error) *clierr.Error {
	details := map[string]any{"verification": verStatus}
	if len(fields) > 0 {
		sorted := slices.Clone(fields)
		slices.Sort(sorted)
		details["fields"] = sorted
	}
	if cause != nil {
		details["cause"] = cause.Error()
	}
	return clierr.New(clierr.VerificationError, msg, suggestion).
		WithEffect(clierr.EffectApplied).
		WithDetails(details)
}
