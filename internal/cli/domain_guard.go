package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/markdown"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

func loadBaseFile(rt *Runtime, path string) (*basis.BaseDocument, error) {
	if path == "" {
		return nil, nil
	}
	var raw []byte
	var err error
	if path == "-" {
		raw, err = rt.StdinGuard.Read("`--base-file -`")
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, clierr.Validation(fmt.Sprintf("Failed to read `--base-file` %q: %v", path, err), "")
	}
	return basis.ParseBaseDocument(raw)
}

func checkGuardMutex(unprotected bool, ifMatch []string, baseFile string, expects []string) error {
	if unprotected && (len(ifMatch) > 0 || baseFile != "" || len(expects) > 0) {
		return clierr.Validation(
			"`--unprotected` cannot be combined with `--if-match`, `--base-file`, or `--expect`/`--expect-field`.",
			"Choose either observed-value guards or `--unprotected`.",
		)
	}
	return nil
}

func checkReplacePair(hasOld, hasNew bool, oldStr string, conflicts ...bool) error {
	if hasOld != hasNew {
		return clierr.Validation("`--replace-old` and `--replace-new` must be supplied together.", "")
	}
	if !hasOld {
		return nil
	}
	if oldStr == "" {
		return clierr.Validation("`--replace-old` must not be empty.", "")
	}
	for _, c := range conflicts {
		if c {
			return clierr.Validation("Cannot combine `--replace-old`/`--replace-new` with full text replacement or `--edit`.", "")
		}
	}
	return nil
}

func checkTextFieldGuard(
	orgID, objType, objID, field string,
	present bool, cur *string,
	ifMatch map[string]string,
	baseDoc *basis.BaseDocument,
	unprotected bool,
) error {
	if unprotected {
		return nil
	}
	tok, hasTok := ifMatch[field]
	if hasTok && baseDoc != nil {
		return clierr.Validation(
			fmt.Sprintf("Cannot combine `--if-match %s=...` and `--base-file` for the same field.", field),
			"Specify only one basis source.",
		)
	}
	curTok := basis.TextToken(orgID, objType, objID, field, present, cur)
	if hasTok {
		if tok != curTok {
			return clierr.Conflict(
				fmt.Sprintf("Field %q changed since the provided `--if-match` token.", field),
				"Re-read the object with `--json` and retry with the latest `meta.hashes` token.",
			).WithDetails(map[string]any{"fields": []string{field}})
		}
		return nil
	}
	if baseDoc != nil {
		if h, ok := baseDoc.Hashes[field]; ok && h != "" {
			if h != curTok {
				return clierr.Conflict(
					fmt.Sprintf("Field %q changed since `--base-file` was captured.", field),
					"Re-read the object with `--json` and update `--base-file`.",
				).WithDetails(map[string]any{"fields": []string{field}})
			}
			return nil
		}
		baseRaw, basePresent := baseDoc.Data[field]
		var basePtr *string
		if basePresent && string(baseRaw) != "null" {
			var s string
			if err := json.Unmarshal(baseRaw, &s); err != nil {
				return clierr.Validation(fmt.Sprintf("Invalid %q field in `--base-file`.", field), "")
			}
			basePtr = &s
		}
		baseTok := basis.TextToken(orgID, objType, objID, field, basePresent, basePtr)
		if baseTok != curTok {
			return clierr.Conflict(
				fmt.Sprintf("Field %q changed since `--base-file` was captured.", field),
				"Re-read the object with `--json` and update `--base-file`.",
			).WithDetails(map[string]any{"fields": []string{field}})
		}
		return nil
	}
	return clierr.Validation(
		fmt.Sprintf("Replacing protected field %q requires `--if-match %s=<token>`, `--base-file <path>`, or `--unprotected`.", field, field),
		fmt.Sprintf("Read the token from `linear %s get <id> --json` under `meta.hashes.%s`.", strings.ToLower(objType), field),
	)
}

// textChange says how an update touches a protected text field.
type textChange int

const (
	textUntouched textChange = iota
	textReplaced             // full replacement: a basis is mandatory
	textDerived              // --edit / --replace-old: derived from the current value
)

// guardTextField applies the observed-value guard for one protected text field.
// A full replacement always needs a basis; derived and untouched fields are
// still checked against any basis the caller gave explicitly (an untouched
// field only against its own --if-match token).
func guardTextField(
	orgID, objType, objID, field string,
	present bool, cur *string,
	ifMatch map[string]string,
	baseDoc *basis.BaseDocument,
	unprotected bool,
	change textChange,
) error {
	_, hasTok := ifMatch[field]
	if change != textReplaced && !hasTok && (change != textDerived || baseDoc == nil) {
		return nil
	}
	return checkTextFieldGuard(orgID, objType, objID, field, present, cur, ifMatch, baseDoc, unprotected)
}

func checkBaseIDSet(baseDoc *basis.BaseDocument, field string, currentIDs []string, unprotected bool) error {
	if unprotected {
		return nil
	}
	if baseDoc == nil {
		return clierr.Validation(
			fmt.Sprintf("Full replacement of `%s` requires `--base-file <path>` or `--unprotected`.", field),
			fmt.Sprintf("Use incremental `--add-*`/`--remove-*` flags to update `%s` without a base file.", field),
		)
	}
	raw, ok := baseDoc.Data[field]
	if !ok {
		return clierr.Validation(
			fmt.Sprintf("`--base-file` is missing `data.%s` required for full replacement.", field),
			fmt.Sprintf("Re-read with `--include %s --json` to capture `%s`.", field, field),
		)
	}
	var conn struct {
		Nodes []struct {
			ID string `json:"id"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &conn); err != nil {
		return clierr.Validation(fmt.Sprintf("Invalid `data.%s` connection in `--base-file`.", field), "")
	}
	baseIDs := make([]string, 0, len(conn.Nodes))
	for _, n := range conn.Nodes {
		if n.ID != "" {
			baseIDs = append(baseIDs, n.ID)
		}
	}
	if !types.SetEqual(baseIDs, currentIDs) {
		return clierr.Conflict(
			fmt.Sprintf("Field %q changed since `--base-file` was captured.", field),
			"Re-read the object with `--json` and retry.",
		).WithDetails(map[string]any{"fields": []string{field}})
	}
	return nil
}

func applyIDSetDelta(current, add, remove []string) []string {
	rm := make(map[string]struct{}, len(remove))
	for _, id := range remove {
		rm[id] = struct{}{}
	}
	seen := make(map[string]struct{}, len(current)+len(add))
	var out []string
	for _, id := range current {
		if _, drop := rm[id]; drop {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	for _, id := range add {
		if _, drop := rm[id]; drop {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func strPtrVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func strPtrEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func checkArchivedWritable(kind string, archivedAt *string, trashed *bool) error {
	if (archivedAt != nil && *archivedAt != "") || (trashed != nil && *trashed) {
		return clierr.Conflict(
			fmt.Sprintf("Cannot update archived or trashed %s.", kind),
			"Restore the object in Linear before modifying it.",
		)
	}
	return nil
}

// parseExpectFlags parses `--expect field=value` pairs and bare
// `--expect-field field` names; the latter are compared against --base-file.
func parseExpectFlags(expects, expectFields []string, hasBase bool) (map[string]string, []string, error) {
	parsed, err := basis.ParseFieldPairs("--expect", expects)
	if err != nil {
		return nil, nil, err
	}
	fields := make([]string, 0, len(expectFields))
	for _, ef := range expectFields {
		ef = strings.TrimSpace(ef)
		switch {
		case ef == "":
			return nil, nil, clierr.Validation("`--expect-field` cannot be empty.", "")
		case strings.Contains(ef, "="):
			return nil, nil, clierr.Validation(
				fmt.Sprintf("`--expect-field` takes a field name, got %q.", ef),
				"Use `--expect <field>=<value>` to assert an explicit value.",
			)
		case !hasBase:
			return nil, nil, clierr.Validation(
				fmt.Sprintf("`--expect-field %s` requires `--base-file`.", ef),
				"Pass `--base-file <path>` to compare against a saved snapshot, or use `--expect <field>=<value>`.",
			)
		}
		fields = append(fields, ef)
	}
	return parsed, fields, nil
}

// checkBaseExpectFields compares each `--expect-field` against --base-file
// using the final read's raw fields: a key missing from the read differs from
// an explicit value (null included), references compare by `id`, and scalars
// compare by JSON value (2 equals 2.0, not "2"). lookup only validates names.
func checkBaseExpectFields(baseDoc *basis.BaseDocument, fields []string, lookup func(string) (string, bool), current types.PresenceMap) error {
	if baseDoc == nil || len(fields) == 0 {
		return nil
	}
	idOrScalar := func(v any) any {
		if m, ok := v.(map[string]any); ok {
			return m["id"]
		}
		return v
	}
	for _, f := range fields {
		if _, ok := lookup(f); !ok {
			return clierr.Validation(fmt.Sprintf("Unknown field %q in `--expect-field`.", f), "")
		}
		want, present, err := baseDoc.Data.Decode(f)
		if err != nil || !present {
			return clierr.Validation(fmt.Sprintf("`--base-file` is missing field `data.%s` required by `--expect-field`.", f), "")
		}
		if m, ok := want.(map[string]any); ok {
			if _, ok := m["id"].(string); !ok {
				return clierr.Validation(fmt.Sprintf("`--base-file` field `data.%s` is missing `id`.", f), "")
			}
		}
		got, curPresent, _ := current.Decode(f)
		if !curPresent || !types.SemanticEqual(idOrScalar(want), idOrScalar(got)) {
			return clierr.Conflict(
				fmt.Sprintf("Field %q changed since `--base-file` (expected %v, observed %v).", f, idOrScalar(want), idOrScalar(got)),
				"Re-read the object with `--json` and retry.",
			).WithDetails(map[string]any{"fields": []string{f}})
		}
	}
	return nil
}

// checkExpectValues rejects any unsupported field first (exit 2), then
// reports every stale field in name order in one conflict.
func checkExpectValues(expects map[string]string, lookup func(string) (string, bool)) error {
	keys := slices.Sorted(maps.Keys(expects))
	got := make(map[string]string, len(keys))
	for _, k := range keys {
		v, ok := lookup(k)
		if !ok {
			return clierr.Validation(fmt.Sprintf("Unknown field %q in `--expect`/`--expect-field`.", k), "")
		}
		got[k] = v
	}
	var stale, parts []string
	for _, k := range keys {
		if got[k] != expects[k] {
			stale = append(stale, k)
			parts = append(parts, fmt.Sprintf("%q expected %q, observed %q", k, expects[k], got[k]))
		}
	}
	if len(stale) == 0 {
		return nil
	}
	return clierr.Conflict(
		fmt.Sprintf("Expected field values changed: %s.", strings.Join(parts, "; ")),
		"Re-read the object with `--json` and retry.",
	).WithDetails(map[string]any{"fields": stale})
}

// readBackDiff is one read-back attempt: fields that differ from what was
// written, and Markdown fields Linear stored in an equivalent rewritten form.
type readBackDiff struct {
	different, normalized []string
}

// checkMarkdown compares a Markdown long-text field read back after a write
// with the written value using the directional round-trip comparator.
func (d *readBackDiff) checkMarkdown(field, written string, actual *string) {
	result := markdown.Different
	if actual != nil {
		result = markdown.Compare(written, *actual)
	}
	switch result {
	case markdown.Exact:
	case markdown.Normalized:
		d.normalized = append(d.normalized, field)
	default:
		d.different = append(d.different, field)
	}
}

func (d readBackDiff) status() string {
	if len(d.different) > 0 {
		return "different"
	}
	return "verified"
}

var readBackWaits = []time.Duration{
	250 * time.Millisecond,
	500 * time.Millisecond,
	1000 * time.Millisecond,
	2000 * time.Millisecond,
}

var readBackBudget = 10 * time.Second

// readBackWithBackoff runs checkOnce until it reports a status other than
// "different" ("verified", "unavailable", ...), waiting readBackWaits between
// attempts within readBackBudget. If a later attempt fails or exhausts the
// budget after an earlier read-back observed "different", it returns
// "different" with that last differing result; "unavailable" is returned only
// when no read-back succeeded.
func readBackWithBackoff[R any](parentCtx context.Context, checkOnce func(ctx context.Context) (string, R)) (string, R) {
	ctx, cancel := context.WithTimeout(parentCtx, readBackBudget)
	defer cancel()
	status, res := checkOnce(ctx)
	var lastDiff R
	hasDiff := status == "different"
	if hasDiff {
		lastDiff = res
	}
	for _, wait := range readBackWaits {
		if status != "different" || ctx.Err() != nil {
			break
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return "different", lastDiff
		}
		status, res = checkOnce(ctx)
		if status == "different" {
			lastDiff = res
			hasDiff = true
		}
	}
	if status != "verified" && hasDiff {
		return "different", lastDiff
	}
	return status, res
}

func emitSingleEntity(rt *Runtime, data map[string]any, meta entityMeta, quietVal string, render func(ui.Style, io.Writer)) error {
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, entityEnvelope{Data: data, Meta: meta}, rt.outputOptions(false))
	}
	if rt.Root.Quiet {
		_, err := fmt.Fprintln(rt.Stdout, quietVal)
		return err
	}
	render(ui.NewStyle(rt.StdoutTTY), rt.Stdout)
	return nil
}

func emitUpdateResult(
	rt *Runtime,
	effect clierr.Effect,
	data any,
	changes []changeEntry,
	verStatus string,
	rb readBackDiff,
	quietVal string,
	textMsg string,
) error {
	if effect == clierr.EffectApplied && verStatus != "verified" {
		msg := "Write was confirmed, but read-back verification could not confirm final state."
		if verStatus == "different" {
			slices.Sort(rb.different)
			msg = fmt.Sprintf("Write was confirmed, but read-back differed on: %s.", strings.Join(rb.different, ", "))
		}
		return verificationFailureError(msg, "Inspect the object with `--json` to reconcile.", verStatus, rb.different, nil)
	}
	if rt.Root.JSON {
		r := writeReceipt{Effect: effect, Data: data, Changes: changes}
		if effect == clierr.EffectApplied {
			r.Verification = &verification{Status: verStatus, NormalizedFields: rb.normalized}
		}
		return emitReceipt(rt, r)
	}
	if rt.Root.Quiet {
		if effect == clierr.EffectApplied {
			_, err := fmt.Fprintln(rt.Stdout, quietVal)
			return err
		}
		return nil
	}
	_, err := fmt.Fprintln(rt.Stdout, rt.sanitizeLine(textMsg))
	return err
}

func validateAllowedIfMatch(ifMatch map[string]string, allowed ...string) error {
	for _, field := range slices.Sorted(maps.Keys(ifMatch)) {
		if !slices.Contains(allowed, field) {
			return clierr.Validation(
				fmt.Sprintf("Unsupported `--if-match` field %q.", field),
				fmt.Sprintf("Allowed `--if-match` fields: %s.", strings.Join(allowed, ", ")),
			)
		}
	}
	return nil
}

type includedSection struct {
	key       string
	connField string
	title     string
	headers   []string
	maxWidths []int
	row       func(s ui.Style, n map[string]any) []string
}

func renderIncludedSections(s ui.Style, w io.Writer, entity map[string]any, inc map[string]bool, sections []includedSection) {
	for _, sec := range sections {
		if !inc[sec.key] {
			continue
		}
		conn, _ := entity[sec.connField].(map[string]any)
		rawNodes, _ := conn["nodes"].([]any)
		_, _ = fmt.Fprintf(w, "\n%s (%d)\n", s.Bold(sec.title), len(rawNodes))
		if len(rawNodes) == 0 {
			_, _ = fmt.Fprintln(w, "  (none)")
			continue
		}
		rows := make([][]string, 0, len(rawNodes))
		for _, item := range rawNodes {
			if m, ok := item.(map[string]any); ok {
				rows = append(rows, sec.row(s, m))
			}
		}
		s.RenderTable(w, sec.headers, rows, sec.maxWidths)
	}
}

// renderCommentThreads renders comments grouped into chronological threads
// (top-level comments ordered by createdAt ascending, replies indented beneath
// their parent), marking resolved threads with `[resolved]` and showing any
// `quotedText` passage as a quote block above the comment body.
func renderCommentThreads(s ui.Style, w io.Writer, entity map[string]any, authorFn func(linearNode) string) {
	conn, _ := entity["comments"].(map[string]any)
	rawNodes, _ := conn["nodes"].([]any)
	_, _ = fmt.Fprintf(w, "\n%s (%d)\n", s.Bold("Comments"), len(rawNodes))
	if len(rawNodes) == 0 {
		_, _ = fmt.Fprintln(w, "  (none)")
		return
	}
	if authorFn == nil {
		authorFn = commentAuthorName
	}
	type commentItem struct {
		id         string
		parentID   string
		author     string
		createdAt  string
		body       string
		quotedText string
		resolved   bool
	}
	items := make([]commentItem, 0, len(rawNodes))
	knownIDs := make(map[string]bool, len(rawNodes))
	for _, raw := range rawNodes {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		n := viewOf[linearNode](m)
		// Any non-null resolvedAt counts as resolved.
		resolved := m["resolvedAt"] != nil && fmt.Sprint(m["resolvedAt"]) != ""
		it := commentItem{
			id:         n.ID,
			parentID:   n.Parent.ID,
			author:     authorFn(n),
			createdAt:  n.CreatedAt,
			body:       n.Body,
			quotedText: n.QuotedText,
			resolved:   resolved,
		}
		items = append(items, it)
		if it.id != "" {
			knownIDs[it.id] = true
		}
	}
	var roots []commentItem
	children := make(map[string][]commentItem)
	for _, it := range items {
		if it.parentID != "" && knownIDs[it.parentID] && it.parentID != it.id {
			children[it.parentID] = append(children[it.parentID], it)
		} else {
			roots = append(roots, it)
		}
	}
	sortByCreated := func(list []commentItem) {
		slices.SortStableFunc(list, func(a, b commentItem) int {
			return strings.Compare(a.createdAt, b.createdAt)
		})
	}
	sortByCreated(roots)
	for pid := range children {
		sortByCreated(children[pid])
	}
	visited := make(map[string]bool, len(items))
	var renderItem func(it commentItem, depth int)
	renderItem = func(it commentItem, depth int) {
		if it.id != "" {
			if visited[it.id] {
				return
			}
			visited[it.id] = true
		}
		indent := strings.Repeat("  ", depth)
		bodyIndent := strings.Repeat("  ", depth+1)
		author := it.author
		if author == "" {
			author = "(unknown)"
		}
		var header strings.Builder
		header.WriteString(indent)
		header.WriteString(s.Bold(s.SanitizeLine(author)))
		if it.createdAt != "" {
			header.WriteString(s.Dim(" · " + s.SanitizeLine(it.createdAt)))
		}
		if it.resolved {
			header.WriteString("  ")
			header.WriteString(s.Color("32", "[resolved]"))
		}
		if it.id != "" {
			header.WriteString("  ")
			header.WriteString(s.Dim("(" + s.SanitizeLine(it.id) + ")"))
		}
		_, _ = fmt.Fprintf(w, "\n%s\n", header.String())
		if strings.TrimSpace(it.quotedText) != "" {
			qt := strings.TrimRight(s.SanitizeBody(it.quotedText), "\n")
			for line := range strings.SplitSeq(qt, "\n") {
				line = strings.TrimSuffix(line, "\r")
				if line == "" {
					_, _ = fmt.Fprintf(w, "%s%s\n", bodyIndent, s.Dim(">"))
				} else {
					_, _ = fmt.Fprintf(w, "%s%s\n", bodyIndent, s.Dim("> "+line))
				}
			}
		}
		body := strings.TrimRight(s.MarkdownBody(it.body, len(bodyIndent)), "\n")
		if body != "" {
			for line := range strings.SplitSeq(body, "\n") {
				if line == "" {
					_, _ = fmt.Fprintln(w)
				} else {
					_, _ = fmt.Fprintf(w, "%s%s\n", bodyIndent, line)
				}
			}
		}
		for _, child := range children[it.id] {
			renderItem(child, depth+1)
		}
	}
	for _, root := range roots {
		renderItem(root, 0)
	}
	for _, it := range items {
		if it.id != "" && !visited[it.id] {
			renderItem(it, 0)
		}
	}
}

func omitUnselected(allowed []string, inc map[string]bool) []string {
	var omitted []string
	for _, k := range allowed {
		if !inc[k] {
			omitted = append(omitted, k)
		}
	}
	return omitted
}

// subConnectionQuery reads one later page of `<rootField>(id).<connField>`,
// selecting nodeFields.
func subConnectionQuery(rootField, connField, nodeFields string) string {
	return fmt.Sprintf(`query Cont($id: String!, $after: String) {
  %s(id: $id) {
    %s(first: 50, after: $after) {
      nodes { %s }
      pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
    }
  }
}`, rootField, connField, nodeFields)
}

// paginateSubConnection appends every remaining page of initial[connField]
// using query (which selects `<rootField>.<connField>`), keeping the
// `{nodes, pageInfo}` shape. Empty or repeated cursors and a continuation
// page without the connection fail instead of truncating.
func paginateSubConnection(
	ctx context.Context,
	client *graphql.Client,
	rootField, id, connField, query string,
	initial map[string]any,
) error {
	rawConn, ok := initial[connField].(map[string]any)
	if !ok || rawConn == nil {
		return nil
	}
	piMap, _ := rawConn["pageInfo"].(map[string]any)
	hasNext, _ := piMap["hasNextPage"].(bool)
	nodes, _ := rawConn["nodes"].([]any)
	endCursor, _ := piMap["endCursor"].(string)
	seen := map[string]struct{}{}
	for hasNext {
		if endCursor == "" {
			return clierr.New(clierr.GraphQLError, fmt.Sprintf("%s.%s reported hasNextPage=true with empty endCursor.", rootField, connField), "")
		}
		if _, dup := seen[endCursor]; dup {
			return clierr.New(clierr.GraphQLError, fmt.Sprintf("%s.%s pagination repeated cursor %q.", rootField, connField, endCursor), "")
		}
		seen[endCursor] = struct{}{}
		raw, err := queryExec(ctx, client, query, map[string]any{"id": id, "after": endCursor})
		if err != nil {
			return err
		}
		var top map[string]map[string]*struct {
			Nodes    []any          `json:"nodes"`
			PageInfo map[string]any `json:"pageInfo"`
		}
		if err := raw.DecodeData(&top); err != nil {
			return clierr.Wrap(clierr.GraphQLError, "Invalid continuation page.", "", err)
		}
		conn := top[rootField][connField]
		if conn == nil {
			return clierr.New(clierr.GraphQLError, fmt.Sprintf("%s.%s continuation page returned no connection.", rootField, connField), "Re-run the read; the object may have been deleted or become inaccessible.")
		}
		nodes = append(nodes, conn.Nodes...)
		piMap = conn.PageInfo
		hasNext, _ = piMap["hasNextPage"].(bool)
		endCursor, _ = piMap["endCursor"].(string)
	}
	rawConn["nodes"] = nodes
	rawConn["pageInfo"] = piMap
	return nil
}
