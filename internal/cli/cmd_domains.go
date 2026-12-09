package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

// ---------------------------------------------------------------------------
// Shared domain protection & read-back helpers

type orgMeta struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	URLKey string `json:"urlKey,omitempty"`
}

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
	if !equalIDSet(baseIDs, currentIDs) {
		return clierr.Conflict(
			fmt.Sprintf("Field %q changed since `--base-file` was captured.", field),
			"Re-read the object with `--json` and retry.",
		).WithDetails(map[string]any{"fields": []string{field}})
	}
	return nil
}

func equalIDSet(a, b []string) bool {
	sa := dedupSorted(a)
	sb := dedupSorted(b)
	return slices.Equal(sa, sb)
}

func dedupSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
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

func splitExpectFlags(expects []string, expectFields []string, hasBase bool) (map[string]string, []string, error) {
	pairs := append([]string(nil), expects...)
	var bareFields []string
	for _, ef := range expectFields {
		ef = strings.TrimSpace(ef)
		if ef == "" {
			return nil, nil, clierr.Validation("`--expect-field` cannot be empty.", "")
		}
		if strings.Contains(ef, "=") {
			pairs = append(pairs, ef)
		} else {
			if !hasBase {
				return nil, nil, clierr.Validation(
					fmt.Sprintf("`--expect-field %s` requires `--base-file`.", ef),
					"Pass `--base-file <path>` to compare against a saved snapshot, or use `--expect <field>=<value>`.",
				)
			}
			bareFields = append(bareFields, ef)
		}
	}
	parsed, err := basis.ParseFieldPairs("--expect", pairs)
	if err != nil {
		return nil, nil, err
	}
	return parsed, bareFields, nil
}

func checkBaseExpectFields(baseDoc *basis.BaseDocument, fields []string, lookup func(string) (string, bool)) error {
	if baseDoc == nil || len(fields) == 0 {
		return nil
	}
	for _, f := range fields {
		got, ok := lookup(f)
		if !ok {
			return clierr.Validation(fmt.Sprintf("Unknown field %q in `--expect-field`.", f), "")
		}
		rawVal, present, err := baseDoc.Data.Decode(f)
		if err != nil || !present {
			return clierr.Validation(fmt.Sprintf("`--base-file` is missing field `data.%s` required by `--expect-field`.", f), "")
		}
		want := ""
		switch v := rawVal.(type) {
		case nil:
			want = ""
		case string:
			want = v
		case map[string]any:
			if id, ok := v["id"].(string); ok {
				want = id
			} else {
				return clierr.Validation(fmt.Sprintf("`--base-file` field `data.%s` is missing `id`.", f), "")
			}
		default:
			want = fmt.Sprint(v)
		}
		if got != want {
			return clierr.Conflict(
				fmt.Sprintf("Field %q changed since `--base-file` (expected %q, observed %q).", f, want, got),
				"Re-read the object with `--json` and retry.",
			).WithDetails(map[string]any{"fields": []string{f}})
		}
	}
	return nil
}

func checkExpectValues(expects map[string]string, lookup func(string) (string, bool)) error {
	for k, want := range expects {
		got, ok := lookup(k)
		if !ok {
			return clierr.Validation(fmt.Sprintf("Unknown field %q in `--expect`/`--expect-field`.", k), "")
		}
		if got != want {
			return clierr.Conflict(
				fmt.Sprintf("Expected field %q to be %q, but observed %q.", k, want, got),
				"Re-read the object with `--json` and retry.",
			).WithDetails(map[string]any{"fields": []string{k}})
		}
	}
	return nil
}

func verifyExactWithBackoff(parentCtx context.Context, checkOnce func(ctx context.Context) (string, []string)) (string, []string) {
	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	defer cancel()
	status, diff := checkOnce(ctx)
	for _, wait := range readBackWaits {
		if status != "different" || ctx.Err() != nil {
			break
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return status, diff
		}
		status, diff = checkOnce(ctx)
	}
	return status, diff
}

func emitSingleEntity(rt *Runtime, data map[string]any, meta map[string]any, quietVal string, render func(ui.Style, io.Writer)) error {
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"data": data,
			"meta": meta,
		}, rt.outputOptions(false))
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
	changes []map[string]any,
	verStatus string,
	diffFields []string,
	quietVal string,
	textMsg string,
) error {
	if effect == clierr.EffectApplied && verStatus != "verified" {
		msg := "Write was confirmed, but read-back verification could not confirm final state."
		if verStatus == "different" {
			msg = fmt.Sprintf("Write was confirmed, but read-back differed on: %s.", strings.Join(diffFields, ", "))
		}
		return clierr.New(clierr.VerificationError, msg, "Inspect the object with `--json` to reconcile.").
			WithEffect(clierr.EffectApplied).
			WithDetails(map[string]any{"verification": verStatus, "fields": diffFields})
	}
	if rt.Root.JSON {
		env := map[string]any{
			"ok":      true,
			"effect":  effect,
			"data":    data,
			"changes": changes,
		}
		if effect == clierr.EffectApplied {
			env["verification"] = map[string]any{"status": verStatus}
		}
		return output.EmitJSON(rt.Stdout, env, rt.outputOptions(false))
	}
	if rt.Root.Quiet {
		_, err := fmt.Fprintln(rt.Stdout, quietVal)
		return err
	}
	_, err := fmt.Fprintln(rt.Stdout, textMsg)
	return err
}

func validateAllowedIfMatch(ifMatch map[string]string, allowed ...string) error {
	for field := range ifMatch {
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

func omitUnselected(allowed []string, inc map[string]bool) []string {
	var omitted []string
	for _, k := range allowed {
		if !inc[k] {
			omitted = append(omitted, k)
		}
	}
	return omitted
}

func paginateSubConnection(
	ctx context.Context,
	client *graphql.Client,
	rootField, id, connField, nodeFields string,
	initial map[string]any,
) error {
	rawConn, ok := initial[connField].(map[string]any)
	if !ok || rawConn == nil {
		return nil
	}
	piMap, _ := rawConn["pageInfo"].(map[string]any)
	hasNext, _ := piMap["hasNextPage"].(bool)
	if !hasNext {
		return nil
	}
	nodes, _ := rawConn["nodes"].([]any)
	endCursor, _ := piMap["endCursor"].(string)
	seen := map[string]struct{}{}
	q := fmt.Sprintf(`query Cont($id: String!, $after: String) {
  %s(id: $id) {
    %s(first: 50, after: $after) {
      nodes { %s }
      pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
    }
  }
}`, rootField, connField, nodeFields)
	for hasNext {
		if endCursor == "" {
			return clierr.New(clierr.GraphQLError, fmt.Sprintf("%s.%s reported hasNextPage=true with empty endCursor.", rootField, connField), "")
		}
		if _, dup := seen[endCursor]; dup {
			return clierr.New(clierr.GraphQLError, fmt.Sprintf("%s.%s pagination repeated cursor %q.", rootField, connField, endCursor), "")
		}
		seen[endCursor] = struct{}{}
		raw, err := queryExec(ctx, client, q, map[string]any{"id": id, "after": endCursor})
		if err != nil {
			return err
		}
		var top map[string]map[string]map[string]any
		if err := raw.DecodeData(&top); err != nil {
			return clierr.Wrap(clierr.GraphQLError, "Invalid continuation page.", "", err)
		}
		nextConn := top[rootField][connField]
		if nextConn == nil {
			break
		}
		if more, ok := nextConn["nodes"].([]any); ok {
			nodes = append(nodes, more...)
		}
		piMap, _ = nextConn["pageInfo"].(map[string]any)
		hasNext, _ = piMap["hasNextPage"].(bool)
		endCursor, _ = piMap["endCursor"].(string)
	}
	rawConn["nodes"] = nodes
	rawConn["pageInfo"] = piMap
	return nil
}

// ---------------------------------------------------------------------------
// project (3 leaves: list, get, update)

type ProjectCmd struct {
	List   ProjectListCmd   `cmd:"" aliases:"ls" help:"List projects."`
	Get    ProjectGetCmd    `cmd:"" aliases:"view" help:"Get a single project by ID, slug, or URL."`
	Update ProjectUpdateCmd `cmd:"" help:"Update a project with observed-value protection."`
}

type ProjectListCmd struct {
	Team            string `name:"team" help:"Filter by team key, name, or UUID."`
	Status          string `name:"status" help:"Filter by project status name or UUID."`
	Lead            string `name:"lead" help:"Filter by lead user email, name, or UUID."`
	IncludeArchived bool   `name:"include-archived" help:"Include archived projects."`
	Limit           int    `name:"limit" default:"50" help:"Maximum projects to return (positive integer)."`
	All             bool   `name:"all" help:"Fetch all pages."`
}

const projectListQuery = `query ListProjects($first: Int, $after: String, $includeArchived: Boolean, $filter: ProjectFilter) {
  organization { id name urlKey }
  projects(first: $first, after: $after, includeArchived: $includeArchived, filter: $filter) {
    nodes {
      id slugId name description url startDate targetDate createdAt updatedAt archivedAt trashed
      status { id name type color }
      lead { id name displayName email }
      teams(first: 20) {
        nodes { id key name }
        pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
      }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`

func (c *ProjectListCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, hasFlag(rt.Args, "--limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	filter := map[string]any{}
	if c.Team != "" {
		tid, err := resolveTeamID(rt.InflightCtx, client, c.Team)
		if err != nil {
			return err
		}
		filter["accessibleTeams"] = map[string]any{"some": map[string]any{"id": map[string]any{"eq": tid}}}
	}
	if c.Status != "" {
		sid, err := resolveProjectStatusID(rt.InflightCtx, client, c.Status)
		if err != nil {
			return err
		}
		filter["status"] = map[string]any{"id": map[string]any{"eq": sid}}
	}
	if c.Lead != "" {
		uid, err := resolveUserID(rt.InflightCtx, client, c.Lead)
		if err != nil {
			return err
		}
		filter["lead"] = map[string]any{"id": map[string]any{"eq": uid}}
	}
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		vars := map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived}
		if len(filter) > 0 {
			vars["filter"] = filter
		}
		raw, err := queryExec(ctx, client, projectListQuery, vars)
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta                    `json:"organization"`
			Projects     Connection[map[string]any] `json:"projects"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid projects response.", "", err)
		}
		org = d.Organization
		return d.Projects, nil
	})
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if err := paginateSubConnection(rt.InflightCtx, client, "project", strField(n, "id"), "teams", "id key name", n); err != nil {
			return err
		}
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org}, func(n map[string]any) string {
		return strField(n, "id")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			st := s.StatusBadge(nestedStr(n, "status", "type"), nestedStr(n, "status", "name"))
			lead := nestedStr(n, "lead", "displayName")
			if lead == "" {
				lead = nestedStr(n, "lead", "name")
			}
			rows = append(rows, []string{strField(n, "slugId"), strField(n, "name"), st, lead, strField(n, "targetDate")})
		}
		s.RenderTable(w, []string{"SLUG", "NAME", "STATUS", "LEAD", "TARGET"}, rows, []int{14, 36, 18, 18, 12})
	})
}

var projectIncludeAllowed = []string{"teams", "updates", "issues", "labels", "milestones", "documents"}

type ProjectGetCmd struct {
	ID      string `arg:"" help:"Project UUID, slug, or URL."`
	Include string `name:"include" help:"Comma-separated connections: teams,updates,issues,labels,milestones,documents."`
	Full    bool   `name:"full" help:"Include all optional sub-connections."`
	Web     bool   `name:"web" help:"Open project URL in browser (skips content fetch)."`
}

func parseProjectRef(ref string) (id string, workspace string) {
	ref = strings.TrimSpace(ref)
	if m := projectURLRe.FindStringSubmatch(ref); m != nil {
		slug := m[2]
		if idx := strings.LastIndexByte(slug, '-'); idx >= 0 && len(slug)-idx-1 == 12 {
			slug = slug[idx+1:]
		}
		return slug, strings.ToLower(m[1])
	}
	return ref, ""
}

func (c *ProjectGetCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	inc, err := parseIncludeSet(c.Include, c.Full, projectIncludeAllowed)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	ref, urlWS := parseProjectRef(c.ID)
	if urlWS != "" {
		activeWS, err := fetchActiveOrgURLKey(rt.InflightCtx, client)
		if err != nil {
			return err
		}
		if err := checkWorkspaceURLMatch(c.ID, urlWS, activeWS); err != nil {
			return err
		}
	}
	if c.Web {
		raw, err := queryExec(rt.InflightCtx, client, `query ProjectWeb($id: String!) {
  project(id: $id) { id slugId name url }
}`, map[string]any{"id": ref})
		if err != nil {
			return err
		}
		var d struct {
			Project map[string]any `json:"project"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Project == nil {
			return clierr.NotFound(fmt.Sprintf("Project %q not found.", c.ID), "")
		}
		u := strField(d.Project, "url")
		if err := openBrowser(u); err != nil {
			return err
		}
		_, err = fmt.Fprintln(rt.Stdout, u)
		return err
	}
	var extra strings.Builder
	if inc["teams"] {
		extra.WriteString("\n    teams(first: 50) { nodes { id key name } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }")
	}
	if inc["updates"] {
		extra.WriteString("\n    projectUpdates(first: 50) { nodes { id slugId body health url createdAt updatedAt user { id name displayName } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }")
	}
	if inc["issues"] {
		extra.WriteString("\n    issues(first: 50) { nodes { id identifier title priority url state { id name type } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }")
	}
	if inc["labels"] {
		extra.WriteString("\n    labels(first: 50) { nodes { id name color } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }")
	}
	if inc["milestones"] {
		extra.WriteString("\n    projectMilestones(first: 50) { nodes { id name targetDate status description } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }")
	}
	if inc["documents"] {
		extra.WriteString("\n    documents(first: 50) { nodes { id slugId title url updatedAt } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }")
	}
	q := fmt.Sprintf(`query GetProject($id: String!) {
  organization { id name urlKey }
  project(id: $id) {
    id slugId name description content url startDate targetDate color icon health createdAt updatedAt archivedAt trashed
    status { id name type color }
    lead { id name displayName email }%s
  }
}`, extra.String())
	raw, err := queryExec(rt.InflightCtx, client, q, map[string]any{"id": ref})
	if err != nil {
		return err
	}
	var d struct {
		Organization orgMeta         `json:"organization"`
		Project      json.RawMessage `json:"project"`
	}
	if err := raw.DecodeData(&d); err != nil || len(d.Project) == 0 || string(d.Project) == "null" {
		return clierr.NotFound(fmt.Sprintf("Project %q not found.", c.ID), "")
	}
	pm, err := types.ParsePresenceMap(d.Project)
	if err != nil {
		return clierr.Wrap(clierr.GraphQLError, "Invalid project payload.", "", err)
	}
	proj := decodeRawMap(d.Project)
	pid := strField(proj, "id")
	// Paginate requested sub-connections individually without re-fetching content.
	type subSpec struct{ key, field, sel string }
	for _, sub := range []subSpec{
		{"teams", "teams", "id key name"},
		{"updates", "projectUpdates", "id slugId body health url createdAt updatedAt user { id name displayName }"},
		{"issues", "issues", "id identifier title priority url state { id name type }"},
		{"labels", "labels", "id name color"},
		{"milestones", "projectMilestones", "id name targetDate status description"},
		{"documents", "documents", "id slugId title url updatedAt"},
	} {
		if inc[sub.key] {
			if err := paginateSubConnection(rt.InflightCtx, client, "project", pid, sub.field, sub.sel, proj); err != nil {
				return err
			}
		}
	}
	descVal, descPres := presenceString(pm, "description")
	contVal, contPres := presenceString(pm, "content")
	meta := map[string]any{
		"organization": d.Organization,
		"hashes": map[string]string{
			"description": basis.TextToken(d.Organization.ID, "Project", pid, "description", descPres, descVal),
			"content":     basis.TextToken(d.Organization.ID, "Project", pid, "content", contPres, contVal),
		},
	}
	if omitted := omitUnselected(projectIncludeAllowed, inc); len(omitted) > 0 {
		meta["omitted"] = omitted
	}
	return emitSingleEntity(rt, proj, meta, pid, func(s ui.Style, w io.Writer) {
		fields := [][2]string{
			{"ID", pid},
			{"Slug", strField(proj, "slugId")},
			{"Status", s.StatusBadge(nestedStr(proj, "status", "type"), nestedStr(proj, "status", "name"))},
			{"Lead", nestedStr(proj, "lead", "displayName")},
			{"Start", strField(proj, "startDate")},
			{"Target", strField(proj, "targetDate")},
			{"Summary", strField(proj, "description")},
		}
		s.RenderCard(w, strField(proj, "name"), strField(proj, "url"), fields, strField(proj, "content"))
		renderIncludedSections(s, w, proj, inc, []includedSection{
			{
				key: "teams", connField: "teams", title: "Teams",
				headers: []string{"KEY", "NAME", "ID"}, maxWidths: []int{10, 32, 38},
				row: func(_ ui.Style, n map[string]any) []string {
					return []string{strField(n, "key"), strField(n, "name"), strField(n, "id")}
				},
			},
			{
				key: "updates", connField: "projectUpdates", title: "Updates",
				headers: []string{"CREATED", "HEALTH", "AUTHOR", "BODY"}, maxWidths: []int{24, 12, 18, 60},
				row: func(_ ui.Style, n map[string]any) []string {
					author := nestedStr(n, "user", "displayName")
					if author == "" {
						author = nestedStr(n, "user", "name")
					}
					return []string{strField(n, "createdAt"), strField(n, "health"), author, strField(n, "body")}
				},
			},
			{
				key: "issues", connField: "issues", title: "Issues",
				headers: []string{"KEY", "STATE", "TITLE"}, maxWidths: []int{12, 18, 56},
				row: func(st ui.Style, n map[string]any) []string {
					return []string{strField(n, "identifier"), st.StatusBadge(nestedStr(n, "state", "type"), nestedStr(n, "state", "name")), strField(n, "title")}
				},
			},
			{
				key: "labels", connField: "labels", title: "Labels",
				headers: []string{"NAME", "COLOR", "ID"}, maxWidths: []int{28, 10, 38},
				row: func(_ ui.Style, n map[string]any) []string {
					return []string{strField(n, "name"), strField(n, "color"), strField(n, "id")}
				},
			},
			{
				key: "milestones", connField: "projectMilestones", title: "Milestones",
				headers: []string{"NAME", "STATUS", "TARGET", "ID"}, maxWidths: []int{30, 14, 12, 38},
				row: func(_ ui.Style, n map[string]any) []string {
					return []string{strField(n, "name"), strField(n, "status"), strField(n, "targetDate"), strField(n, "id")}
				},
			},
			{
				key: "documents", connField: "documents", title: "Documents",
				headers: []string{"SLUG", "TITLE", "UPDATED"}, maxWidths: []int{14, 44, 24},
				row: func(_ ui.Style, n map[string]any) []string {
					return []string{strField(n, "slugId"), strField(n, "title"), strField(n, "updatedAt")}
				},
			},
		})
	})
}

func presenceString(pm types.PresenceMap, key string) (*string, bool) {
	raw, ok := pm[key]
	if !ok {
		return nil, false
	}
	if string(raw) == "null" {
		return nil, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, true
	}
	return &s, true
}

type projectSnapshot struct {
	Org     orgMeta
	Raw     types.PresenceMap
	ID      string
	SlugID  string
	Name    string
	Desc    *string
	Content *string
	Start   *string
	Target  *string
	Status  *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	Lead *struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	ArchivedAt *string
	Trashed    *bool
	TeamIDs    []string
	LabelIDs   []string
}

func fetchProjectSnapshot(ctx context.Context, client *graphql.Client, id string, withTeams, withLabels bool) (*projectSnapshot, error) {
	normID, urlWS := parseProjectRef(id)
	if urlWS != "" {
		activeWS, err := fetchActiveOrgURLKey(ctx, client)
		if err != nil {
			return nil, err
		}
		if err := checkWorkspaceURLMatch(id, urlWS, activeWS); err != nil {
			return nil, err
		}
	}
	var extra strings.Builder
	if withTeams {
		extra.WriteString("\n    teams(first: 100) { nodes { id } pageInfo { hasNextPage endCursor } }")
	}
	if withLabels {
		extra.WriteString("\n    labels(first: 100) { nodes { id } pageInfo { hasNextPage endCursor } }")
	}
	q := fmt.Sprintf(`query ProjectSnap($id: String!) {
  organization { id name urlKey }
  project(id: $id) {
    id slugId name description content startDate targetDate archivedAt trashed
    status { id name }
    lead { id name email }%s
  }
}`, extra.String())
	raw, err := queryExec(ctx, client, q, map[string]any{"id": normID})
	if err != nil {
		return nil, err
	}
	var d struct {
		Organization orgMeta         `json:"organization"`
		Project      json.RawMessage `json:"project"`
	}
	if err := raw.DecodeData(&d); err != nil || len(d.Project) == 0 || string(d.Project) == "null" {
		return nil, clierr.NotFound(fmt.Sprintf("Project %q not found.", id), "")
	}
	pm, err := types.ParsePresenceMap(d.Project)
	if err != nil {
		return nil, clierr.Wrap(clierr.GraphQLError, "Invalid project response.", "", err)
	}
	var rec struct {
		ID         string  `json:"id"`
		SlugID     string  `json:"slugId"`
		Name       string  `json:"name"`
		Desc       *string `json:"description"`
		Content    *string `json:"content"`
		Start      *string `json:"startDate"`
		Target     *string `json:"targetDate"`
		ArchivedAt *string `json:"archivedAt"`
		Trashed    *bool   `json:"trashed"`
		Status     *struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"status"`
		Lead *struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"lead"`
	}
	_ = json.Unmarshal(d.Project, &rec)
	snap := &projectSnapshot{
		Org: d.Organization, Raw: pm, ID: rec.ID, SlugID: rec.SlugID, Name: rec.Name,
		Desc: rec.Desc, Content: rec.Content, Start: rec.Start, Target: rec.Target,
		Status: rec.Status, Lead: rec.Lead, ArchivedAt: rec.ArchivedAt, Trashed: rec.Trashed,
	}
	m := decodeRawMap(d.Project)
	if withTeams {
		if err := paginateSubConnection(ctx, client, "project", rec.ID, "teams", "id", m); err != nil {
			return nil, err
		}
		snap.TeamIDs = extractConnIDs(m, "teams")
	}
	if withLabels {
		if err := paginateSubConnection(ctx, client, "project", rec.ID, "labels", "id", m); err != nil {
			return nil, err
		}
		snap.LabelIDs = extractConnIDs(m, "labels")
	}
	return snap, nil
}

func extractConnIDs(m map[string]any, field string) []string {
	conn, _ := m[field].(map[string]any)
	nodes, _ := conn["nodes"].([]any)
	out := make([]string, 0, len(nodes))
	for _, item := range nodes {
		if nm, ok := item.(map[string]any); ok {
			if id := strField(nm, "id"); id != "" {
				out = append(out, id)
			}
		}
	}
	return out
}

func resolveProjectStatusID(ctx context.Context, client *graphql.Client, ref string) (string, error) {
	if uuidRe.MatchString(ref) {
		return ref, nil
	}
	nodes, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, `query ProjectStatuses($first: Int, $after: String) {
  projectStatuses(first: $first, after: $after) {
    nodes { id name type }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"first": first, "after": after})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			ProjectStatuses Connection[map[string]any] `json:"projectStatuses"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, err
		}
		return d.ProjectStatuses, nil
	})
	if err != nil {
		return "", err
	}
	var matched []string
	for _, n := range nodes {
		if strings.EqualFold(strField(n, "name"), ref) {
			matched = append(matched, strField(n, "id"))
		}
	}
	if len(matched) == 0 {
		return "", clierr.NotFound(fmt.Sprintf("Project status %q not found.", ref), "")
	}
	if len(matched) > 1 {
		return "", clierr.New(clierr.AmbiguousError, fmt.Sprintf("Project status %q matched multiple statuses.", ref), "Pass an explicit status UUID.")
	}
	return matched[0], nil
}

func resolveProjectLabelIDs(ctx context.Context, client *graphql.Client, refs []string) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	allUUID := true
	for _, r := range refs {
		if !uuidRe.MatchString(r) {
			allUUID = false
			break
		}
	}
	if allUUID {
		return append([]string(nil), refs...), nil
	}
	nodes, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, `query ProjectLabels($first: Int, $after: String) {
  projectLabels(first: $first, after: $after) {
    nodes { id name }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"first": first, "after": after})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			ProjectLabels Connection[map[string]any] `json:"projectLabels"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, err
		}
		return d.ProjectLabels, nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		if uuidRe.MatchString(ref) {
			out = append(out, ref)
			continue
		}
		var hits []string
		for _, n := range nodes {
			if strings.EqualFold(strField(n, "name"), ref) {
				hits = append(hits, strField(n, "id"))
			}
		}
		if len(hits) == 0 {
			return nil, clierr.NotFound(fmt.Sprintf("Project label %q not found.", ref), "")
		}
		if len(hits) > 1 {
			return nil, clierr.New(clierr.AmbiguousError, fmt.Sprintf("Project label %q matched multiple labels.", ref), "Pass an explicit label UUID.")
		}
		out = append(out, hits[0])
	}
	return out, nil
}

type ProjectUpdateCmd struct {
	ID              string   `arg:"" help:"Project UUID, slug, or URL."`
	Name            string   `name:"name" help:"New project name."`
	Description     string   `name:"description" help:"New short description (literal text, <= 255 chars; protected)."`
	DescriptionFile string   `name:"description-file" help:"Read short description from file or '-'."`
	Content         string   `name:"content" help:"New Markdown content (literal text; protected)."`
	ContentFile     string   `name:"content-file" help:"Read Markdown content from file or '-'."`
	Edit            bool     `name:"edit" help:"Edit project Markdown content in external editor."`
	ReplaceOld      string   `name:"replace-old" help:"Unique literal substring in content to replace."`
	ReplaceNew      string   `name:"replace-new" help:"Replacement text for --replace-old."`
	StartDate       string   `name:"start-date" help:"Planned start date (YYYY-MM-DD)."`
	ClearStartDate  bool     `name:"clear-start-date" help:"Clear start date."`
	TargetDate      string   `name:"target-date" help:"Planned target date (YYYY-MM-DD)."`
	ClearTargetDate bool     `name:"clear-target-date" help:"Clear target date."`
	Status          string   `name:"status" help:"Project status name or UUID."`
	Lead            string   `name:"lead" help:"Lead user email, name, or UUID."`
	ClearLead       bool     `name:"clear-lead" help:"Clear project lead."`
	Team            []string `name:"team" help:"Replace full team set (protected; repeatable)."`
	AddTeam         []string `name:"add-team" help:"Add team(s) incrementally (repeatable)."`
	RemoveTeam      []string `name:"remove-team" help:"Remove team(s) incrementally (repeatable)."`
	Label           []string `name:"label" help:"Replace full project label set (protected; repeatable)."`
	AddLabel        []string `name:"add-label" help:"Add project label(s) incrementally (repeatable)."`
	RemoveLabel     []string `name:"remove-label" help:"Remove project label(s) incrementally (repeatable)."`
	IfMatch         []string `name:"if-match" help:"Opaque observed-value token (<field>=<token>; repeatable)."`
	BaseFile        string   `name:"base-file" help:"Saved v2 get --json file or '-'."`
	Expect          []string `name:"expect" help:"Expected discrete field value (<field>=<value>; repeatable)."`
	ExpectField     []string `name:"expect-field" help:"Verify field matches --base-file (<field>) or explicit value (<field>=<value>)."`
	Unprotected     bool     `name:"unprotected" help:"Skip observed-value basis checks (keeps domain guards)."`
}

const projectUpdateMutation = `mutation UpdateProject($id: String!, $input: ProjectUpdateInput!) {
  projectUpdate(id: $id, input: $input) {
    success
    project { id slugId name description url startDate targetDate updatedAt }
  }
}`

const projectAddLabelMutation = `mutation ProjectAddLabel($id: String!, $labelId: String!) {
  projectAddLabel(id: $id, labelId: $labelId) {
    success
    project { id slugId name description url startDate targetDate updatedAt }
  }
}`

const projectRemoveLabelMutation = `mutation ProjectRemoveLabel($id: String!, $labelId: String!) {
  projectRemoveLabel(id: $id, labelId: $labelId) {
    success
    project { id slugId name description url startDate targetDate updatedAt }
  }
}`

func (c *ProjectUpdateCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	hasName := hasFlag(rt.Args, "--name")
	hasDesc := hasFlag(rt.Args, "--description")
	hasDescFile := hasFlag(rt.Args, "--description-file")
	hasCont := hasFlag(rt.Args, "--content")
	hasContFile := hasFlag(rt.Args, "--content-file")
	hasRepOld := hasFlag(rt.Args, "--replace-old")
	hasRepNew := hasFlag(rt.Args, "--replace-new")
	hasStart := hasFlag(rt.Args, "--start-date")
	hasTarget := hasFlag(rt.Args, "--target-date")
	hasStatus := hasFlag(rt.Args, "--status")
	hasLead := hasFlag(rt.Args, "--lead")
	hasTeam := hasFlag(rt.Args, "--team")
	hasAddTeam := len(c.AddTeam) > 0
	hasRemTeam := len(c.RemoveTeam) > 0
	hasLabel := hasFlag(rt.Args, "--label")
	hasAddLabel := len(c.AddLabel) > 0
	hasRemLabel := len(c.RemoveLabel) > 0

	if hasStart && c.ClearStartDate {
		return clierr.Validation("Cannot combine `--start-date` and `--clear-start-date`.", "")
	}
	if hasTarget && c.ClearTargetDate {
		return clierr.Validation("Cannot combine `--target-date` and `--clear-target-date`.", "")
	}
	if hasLead && c.ClearLead {
		return clierr.Validation("Cannot combine `--lead` and `--clear-lead`.", "")
	}
	if hasTeam && (hasAddTeam || hasRemTeam) {
		return clierr.Validation("Cannot combine `--team` with `--add-team` or `--remove-team`.", "")
	}
	if hasLabel && (hasAddLabel || hasRemLabel) {
		return clierr.Validation("Cannot combine `--label` with `--add-label` or `--remove-label`.", "")
	}
	if err := checkReplacePair(hasRepOld, hasRepNew, c.ReplaceOld, hasCont, hasContFile, c.Edit); err != nil {
		return err
	}
	allExpects := append(append([]string(nil), c.Expect...), c.ExpectField...)
	if err := checkGuardMutex(c.Unprotected, c.IfMatch, c.BaseFile, allExpects); err != nil {
		return err
	}
	ifMatchMap, err := basis.ParseFieldPairs("--if-match", c.IfMatch)
	if err != nil {
		return err
	}
	expectMap, expectBaseFields, err := splitExpectFlags(c.Expect, c.ExpectField, c.BaseFile != "")
	if err != nil {
		return err
	}
	newDesc, wantDesc, err := readTextInput(rt, "description", hasDesc, c.Description, hasDescFile, c.DescriptionFile, false, "")
	if err != nil {
		return err
	}
	if wantDesc && utf8.RuneCountInString(newDesc) > 255 {
		return clierr.Validation(
			fmt.Sprintf("Project `--description` length is %d characters; maximum is 255.", utf8.RuneCountInString(newDesc)),
			"Put longer Markdown text in `--content` / `--content-file`.",
		)
	}
	newCont, wantCont, err := readTextInput(rt, "content", hasCont, c.Content, hasContFile, c.ContentFile, false, "")
	if err != nil {
		return err
	}
	baseDoc, err := loadBaseFile(rt, c.BaseFile)
	if err != nil {
		return err
	}
	needTeams := hasTeam || hasAddTeam || hasRemTeam
	needLabels := hasLabel || hasAddLabel || hasRemLabel
	if !hasName && !wantDesc && !wantCont && !c.Edit && !hasRepOld && !hasStart && !c.ClearStartDate && !hasTarget && !c.ClearTargetDate && !hasStatus && !hasLead && !c.ClearLead && !needTeams && !needLabels {
		return clierr.Validation("No update fields specified.", "Pass at least one field flag to update.")
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	snap, err := fetchProjectSnapshot(rt.InflightCtx, client, c.ID, needTeams, needLabels)
	if err != nil {
		return err
	}
	if err := checkArchivedWritable("project", snap.ArchivedAt, snap.Trashed); err != nil {
		return err
	}
	if baseDoc != nil {
		if err := baseDoc.ValidateBinding(snap.Org.ID, snap.ID); err != nil {
			return err
		}
	}

	didSideStep := false
	var editTok string
	if c.Edit {
		_, cPres := snap.Raw["content"]
		editTok = basis.TextToken(snap.Org.ID, "Project", snap.ID, "content", cPres, snap.Content)
		edited, _, err := readTextInput(rt, "content", false, "", false, "", true, strPtrVal(snap.Content))
		if err != nil {
			return err
		}
		newCont = edited
		wantCont = true
		didSideStep = true
	}

	var statusID, leadID string
	if hasStatus {
		statusID, err = resolveProjectStatusID(rt.InflightCtx, client, c.Status)
		if err != nil {
			return err
		}
		didSideStep = true
	}
	if hasLead {
		leadID, err = resolveUserID(rt.InflightCtx, client, c.Lead)
		if err != nil {
			return err
		}
		didSideStep = true
	}
	resolveTeams := func(refs []string) ([]string, error) {
		out := make([]string, 0, len(refs))
		for _, r := range refs {
			tid, err := resolveTeamID(rt.InflightCtx, client, r)
			if err != nil {
				return nil, err
			}
			out = append(out, tid)
		}
		return out, nil
	}
	var teamSet, addTeamIDs, remTeamIDs, labelSet, addLabelIDs, remLabelIDs []string
	if hasTeam {
		if teamSet, err = resolveTeams(c.Team); err != nil {
			return err
		}
		didSideStep = true
	}
	if hasAddTeam {
		if addTeamIDs, err = resolveTeams(c.AddTeam); err != nil {
			return err
		}
		didSideStep = true
	}
	if hasRemTeam {
		if remTeamIDs, err = resolveTeams(c.RemoveTeam); err != nil {
			return err
		}
		didSideStep = true
	}
	if hasLabel {
		if labelSet, err = resolveProjectLabelIDs(rt.InflightCtx, client, c.Label); err != nil {
			return err
		}
		didSideStep = true
	}
	if hasAddLabel {
		if addLabelIDs, err = resolveProjectLabelIDs(rt.InflightCtx, client, c.AddLabel); err != nil {
			return err
		}
		didSideStep = true
	}
	if hasRemLabel {
		if remLabelIDs, err = resolveProjectLabelIDs(rt.InflightCtx, client, c.RemoveLabel); err != nil {
			return err
		}
		didSideStep = true
	}

	// Final narrow read whenever lookups or external editor ran.
	if didSideStep {
		snap, err = fetchProjectSnapshot(rt.InflightCtx, client, snap.ID, needTeams, needLabels)
		if err != nil {
			return err
		}
		if err := checkArchivedWritable("project", snap.ArchivedAt, snap.Trashed); err != nil {
			return err
		}
	}
	if len(expectMap) > 0 || len(expectBaseFields) > 0 {
		projLookup := func(f string) (string, bool) {
			switch f {
			case "name":
				return snap.Name, true
			case "startDate":
				return strPtrVal(snap.Start), true
			case "targetDate":
				return strPtrVal(snap.Target), true
			case "status":
				if snap.Status == nil {
					return "", true
				}
				return snap.Status.ID, true
			case "lead":
				if snap.Lead == nil {
					return "", true
				}
				return snap.Lead.ID, true
			default:
				return "", false
			}
		}
		if err = checkExpectValues(expectMap, projLookup); err != nil {
			return err
		}
		if err = checkBaseExpectFields(baseDoc, expectBaseFields, projLookup); err != nil {
			return err
		}
	}
	if err := validateAllowedIfMatch(ifMatchMap, "description", "content"); err != nil {
		return err
	}
	if wantDesc {
		_, dPres := snap.Raw["description"]
		if err := checkTextFieldGuard(snap.Org.ID, "Project", snap.ID, "description", dPres, snap.Desc, ifMatchMap, baseDoc, c.Unprotected); err != nil {
			return err
		}
	} else if _, hasTok := ifMatchMap["description"]; hasTok && !c.Unprotected {
		_, dPres := snap.Raw["description"]
		if err := checkTextFieldGuard(snap.Org.ID, "Project", snap.ID, "description", dPres, snap.Desc, ifMatchMap, baseDoc, false); err != nil {
			return err
		}
	}
	if c.Edit && !c.Unprotected {
		_, cPres := snap.Raw["content"]
		curTok := basis.TextToken(snap.Org.ID, "Project", snap.ID, "content", cPres, snap.Content)
		if curTok != editTok {
			return clierr.Conflict("Project `content` changed while editing.", "Re-run `--edit` against the latest content.").
				WithDetails(map[string]any{"fields": []string{"content"}})
		}
	} else if wantCont {
		_, cPres := snap.Raw["content"]
		if err := checkTextFieldGuard(snap.Org.ID, "Project", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, c.Unprotected); err != nil {
			return err
		}
	} else if _, hasTok := ifMatchMap["content"]; hasTok && !c.Unprotected {
		_, cPres := snap.Raw["content"]
		if err := checkTextFieldGuard(snap.Org.ID, "Project", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, false); err != nil {
			return err
		}
	}
	if hasRepOld {
		if baseDoc != nil && !c.Unprotected {
			if _, hasTok := ifMatchMap["content"]; !hasTok {
				_, cPres := snap.Raw["content"]
				if err := checkTextFieldGuard(snap.Org.ID, "Project", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, false); err != nil {
					return err
				}
			}
		}
		rep, _, err := applyReplaceOldNew(snap.Content, c.ReplaceOld, c.ReplaceNew, "content")
		if err != nil {
			return err
		}
		newCont = rep
		wantCont = true
	}
	if hasTeam {
		if err := checkBaseIDSet(baseDoc, "teams", snap.TeamIDs, c.Unprotected); err != nil {
			return err
		}
	}
	if hasLabel {
		if err := checkBaseIDSet(baseDoc, "labels", snap.LabelIDs, c.Unprotected); err != nil {
			return err
		}
	}

	input := map[string]any{}
	var changes []map[string]any
	addChange := func(field, verdict string) {
		changes = append(changes, map[string]any{"field": field, "verdict": verdict})
	}
	if hasName {
		if c.Name != snap.Name {
			input["name"] = c.Name
			addChange("name", "write")
		} else {
			addChange("name", "unchanged")
		}
	}
	if wantDesc {
		if snap.Desc == nil || *snap.Desc != newDesc {
			input["description"] = newDesc
			addChange("description", "write")
		} else {
			addChange("description", "unchanged")
		}
	}
	if wantCont {
		if snap.Content == nil || *snap.Content != newCont {
			input["content"] = newCont
			addChange("content", "write")
		} else {
			addChange("content", "unchanged")
		}
	}
	if hasStart {
		if snap.Start == nil || *snap.Start != c.StartDate {
			input["startDate"] = c.StartDate
			addChange("startDate", "write")
		} else {
			addChange("startDate", "unchanged")
		}
	} else if c.ClearStartDate {
		if snap.Start != nil {
			input["startDate"] = nil
			addChange("startDate", "write")
		} else {
			addChange("startDate", "unchanged")
		}
	}
	if hasTarget {
		if snap.Target == nil || *snap.Target != c.TargetDate {
			input["targetDate"] = c.TargetDate
			addChange("targetDate", "write")
		} else {
			addChange("targetDate", "unchanged")
		}
	} else if c.ClearTargetDate {
		if snap.Target != nil {
			input["targetDate"] = nil
			addChange("targetDate", "write")
		} else {
			addChange("targetDate", "unchanged")
		}
	}
	if hasStatus {
		cur := ""
		if snap.Status != nil {
			cur = snap.Status.ID
		}
		if cur != statusID {
			input["statusId"] = statusID
			addChange("status", "write")
		} else {
			addChange("status", "unchanged")
		}
	}
	if hasLead {
		cur := ""
		if snap.Lead != nil {
			cur = snap.Lead.ID
		}
		if cur != leadID {
			input["leadId"] = leadID
			addChange("lead", "write")
		} else {
			addChange("lead", "unchanged")
		}
	} else if c.ClearLead {
		if snap.Lead != nil {
			input["leadId"] = nil
			addChange("lead", "write")
		} else {
			addChange("lead", "unchanged")
		}
	}
	var wantTeams []string
	if needTeams {
		if hasTeam {
			wantTeams = dedupSorted(teamSet)
			if wantTeams == nil {
				wantTeams = []string{}
			}
		} else {
			wantTeams = applyIDSetDelta(snap.TeamIDs, addTeamIDs, remTeamIDs)
		}
		if !equalIDSet(snap.TeamIDs, wantTeams) {
			input["teamIds"] = wantTeams
			addChange("teams", "write")
		} else {
			addChange("teams", "unchanged")
		}
	}
	var wantLabels []string
	var labelsToAdd, labelsToRemove []string
	if hasLabel {
		wantLabels = dedupSorted(labelSet)
		if wantLabels == nil {
			wantLabels = []string{}
		}
		if !equalIDSet(snap.LabelIDs, wantLabels) {
			input["labelIds"] = wantLabels
			addChange("labels", "write")
		} else {
			addChange("labels", "unchanged")
		}
	} else {
		// Use native incremental projectAddLabel / projectRemoveLabel mutations
		// instead of rewriting full `labelIds`, preserving concurrent label edits.
		remSet := map[string]bool{}
		for _, id := range remLabelIDs {
			remSet[id] = true
		}
		if hasAddLabel {
			for _, id := range dedupSorted(addLabelIDs) {
				if !remSet[id] && !slices.Contains(snap.LabelIDs, id) {
					labelsToAdd = append(labelsToAdd, id)
				}
			}
			if len(labelsToAdd) > 0 {
				addChange("addedLabels", "write")
			} else {
				addChange("addedLabels", "unchanged")
			}
		}
		if hasRemLabel {
			for _, id := range dedupSorted(remLabelIDs) {
				if slices.Contains(snap.LabelIDs, id) {
					labelsToRemove = append(labelsToRemove, id)
				}
			}
			if len(labelsToRemove) > 0 {
				addChange("removedLabels", "write")
			} else {
				addChange("removedLabels", "unchanged")
			}
		}
	}

	if len(input) == 0 && len(labelsToAdd) == 0 && len(labelsToRemove) == 0 {
		return emitUpdateResult(rt, clierr.EffectNone, map[string]any{"id": snap.ID, "slugId": snap.SlugID, "name": snap.Name}, changes, "", nil, snap.ID, fmt.Sprintf("No changes for project %s.", snap.Name))
	}
	var updatedProj map[string]any
	if len(input) > 0 {
		raw, err := client.Do(rt.InflightCtx, graphql.Request{
			Query:     projectUpdateMutation,
			Variables: map[string]any{"id": snap.ID, "input": input},
		})
		if err != nil {
			ce := clierr.As(err)
			rt.recordEffect(ce.Effect)
			return ce
		}
		if len(raw.Errors) > 0 && !raw.DataNonNil {
			return mutationErrorWithoutData(rt, raw)
		}
		var mData struct {
			ProjectUpdate *struct {
				Success bool           `json:"success"`
				Project map[string]any `json:"project"`
			} `json:"projectUpdate"`
		}
		if err := raw.DecodeData(&mData); err != nil || mData.ProjectUpdate == nil || !mData.ProjectUpdate.Success {
			rt.recordEffect(clierr.EffectUnknown)
			return clierr.New(clierr.GraphQLError, "Project update receipt was not confirmed.", "Inspect the project before retrying.").WithEffect(clierr.EffectUnknown)
		}
		rt.recordEffect(clierr.EffectApplied)
		if len(raw.Errors) > 0 || mData.ProjectUpdate.Project == nil || strField(mData.ProjectUpdate.Project, "id") == "" {
			return clierr.New(clierr.VerificationError, "Project updated, but receipt payload was incomplete.", "").WithEffect(clierr.EffectApplied)
		}
		updatedProj = mData.ProjectUpdate.Project
	}
	runLabelMut := func(query, field, labelID string) error {
		raw, err := client.Do(rt.InflightCtx, graphql.Request{
			Query:     query,
			Variables: map[string]any{"id": snap.ID, "labelId": labelID},
		})
		if err != nil {
			ce := clierr.As(err)
			rt.recordEffect(ce.Effect)
			return ce
		}
		if len(raw.Errors) > 0 && !raw.DataNonNil {
			return mutationErrorWithoutData(rt, raw)
		}
		var mMap map[string]*struct {
			Success bool           `json:"success"`
			Project map[string]any `json:"project"`
		}
		if err := raw.DecodeData(&mMap); err != nil || mMap[field] == nil || !mMap[field].Success {
			rt.recordEffect(clierr.EffectUnknown)
			return clierr.New(clierr.GraphQLError, fmt.Sprintf("%s receipt was not confirmed.", field), "Inspect the project before retrying.").WithEffect(clierr.EffectUnknown)
		}
		rt.recordEffect(clierr.EffectApplied)
		if len(raw.Errors) > 0 || mMap[field].Project == nil || strField(mMap[field].Project, "id") == "" {
			return clierr.New(clierr.VerificationError, fmt.Sprintf("%s succeeded, but receipt payload was incomplete.", field), "").WithEffect(clierr.EffectApplied)
		}
		updatedProj = mMap[field].Project
		return nil
	}
	for _, lid := range labelsToAdd {
		if err := runLabelMut(projectAddLabelMutation, "projectAddLabel", lid); err != nil {
			return err
		}
	}
	for _, lid := range labelsToRemove {
		if err := runLabelMut(projectRemoveLabelMutation, "projectRemoveLabel", lid); err != nil {
			return err
		}
	}
	// Exact read-back (no Issue Markdown normalization). For incremental labels,
	// verify target label membership so concurrent collaborators' labels stay intact.
	checkLabelsAfter := input["labelIds"] != nil || len(labelsToAdd) > 0 || len(labelsToRemove) > 0
	verStatus, diffFields := verifyExactWithBackoff(rt.InflightCtx, func(ctx context.Context) (string, []string) {
		after, err := fetchProjectSnapshot(ctx, client, snap.ID, input["teamIds"] != nil, checkLabelsAfter)
		if err != nil {
			return "unavailable", nil
		}
		var diff []string
		if v, ok := input["name"].(string); ok && after.Name != v {
			diff = append(diff, "name")
		}
		if v, ok := input["description"].(string); ok && (after.Desc == nil || *after.Desc != v) {
			diff = append(diff, "description")
		}
		if v, ok := input["content"].(string); ok && (after.Content == nil || *after.Content != v) {
			diff = append(diff, "content")
		}
		if v, exists := input["startDate"]; exists {
			var wp *string
			if s, ok := v.(string); ok {
				wp = &s
			}
			if !strPtrEqual(after.Start, wp) {
				diff = append(diff, "startDate")
			}
		}
		if v, exists := input["targetDate"]; exists {
			var wp *string
			if s, ok := v.(string); ok {
				wp = &s
			}
			if !strPtrEqual(after.Target, wp) {
				diff = append(diff, "targetDate")
			}
		}
		if v, ok := input["statusId"].(string); ok && (after.Status == nil || after.Status.ID != v) {
			diff = append(diff, "status")
		}
		if v, exists := input["leadId"]; exists {
			got := ""
			if after.Lead != nil {
				got = after.Lead.ID
			}
			want, _ := v.(string)
			if got != want {
				diff = append(diff, "lead")
			}
		}
		if _, exists := input["teamIds"]; exists && !equalIDSet(after.TeamIDs, wantTeams) {
			diff = append(diff, "teams")
		}
		if _, exists := input["labelIds"]; exists && !equalIDSet(after.LabelIDs, wantLabels) {
			diff = append(diff, "labels")
		}
		for _, lid := range labelsToAdd {
			if !slices.Contains(after.LabelIDs, lid) {
				diff = append(diff, "addedLabels")
				break
			}
		}
		for _, lid := range labelsToRemove {
			if slices.Contains(after.LabelIDs, lid) {
				diff = append(diff, "removedLabels")
				break
			}
		}
		if len(diff) > 0 {
			return "different", diff
		}
		return "verified", nil
	})
	return emitUpdateResult(rt, clierr.EffectApplied, updatedProj, changes, verStatus, diffFields, snap.ID, fmt.Sprintf("Updated project %s.", strField(updatedProj, "name")))
}

// ---------------------------------------------------------------------------
// initiative (3 leaves: list, get, update)

type InitiativeCmd struct {
	List   InitiativeListCmd   `cmd:"" aliases:"ls" help:"List initiatives."`
	Get    InitiativeGetCmd    `cmd:"" aliases:"view" help:"Get a single initiative by ID or slug."`
	Update InitiativeUpdateCmd `cmd:"" help:"Update an initiative with observed-value protection."`
}

type InitiativeListCmd struct {
	Status          string `name:"status" help:"Filter by status (Active, Canceled, Completed, Planned, Proposed)."`
	Owner           string `name:"owner" help:"Filter by owner email, name, or UUID."`
	IncludeArchived bool   `name:"include-archived" help:"Include archived initiatives."`
	Limit           int    `name:"limit" default:"50" help:"Maximum initiatives to return."`
	All             bool   `name:"all" help:"Fetch all pages."`
}

func parseInitiativeStatus(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "active":
		return "Active", nil
	case "canceled", "cancelled":
		return "Canceled", nil
	case "completed":
		return "Completed", nil
	case "planned":
		return "Planned", nil
	case "proposed":
		return "Proposed", nil
	default:
		return "", clierr.Validation(fmt.Sprintf("Invalid initiative status %q.", raw), "Use one of: Active, Canceled, Completed, Planned, Proposed.")
	}
}

const initiativeListQuery = `query ListInitiatives($first: Int, $after: String, $includeArchived: Boolean, $filter: InitiativeFilter) {
  organization { id name urlKey }
  initiatives(first: $first, after: $after, includeArchived: $includeArchived, filter: $filter) {
    nodes {
      id slugId name description url status targetDate color icon createdAt updatedAt archivedAt trashed
      owner { id name displayName email }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`

func (c *InitiativeListCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, hasFlag(rt.Args, "--limit"), c.All)
	if err != nil {
		return err
	}
	filter := map[string]any{}
	if c.Status != "" {
		st, err := parseInitiativeStatus(c.Status)
		if err != nil {
			return err
		}
		filter["status"] = map[string]any{"eq": st}
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	if c.Owner != "" {
		uid, err := resolveUserID(rt.InflightCtx, client, c.Owner)
		if err != nil {
			return err
		}
		filter["owner"] = map[string]any{"id": map[string]any{"eq": uid}}
	}
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		vars := map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived}
		if len(filter) > 0 {
			vars["filter"] = filter
		}
		raw, err := queryExec(ctx, client, initiativeListQuery, vars)
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta                    `json:"organization"`
			Initiatives  Connection[map[string]any] `json:"initiatives"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid initiatives response.", "", err)
		}
		org = d.Organization
		return d.Initiatives, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org}, func(n map[string]any) string {
		return strField(n, "id")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			owner := nestedStr(n, "owner", "displayName")
			if owner == "" {
				owner = nestedStr(n, "owner", "name")
			}
			rows = append(rows, []string{strField(n, "slugId"), strField(n, "name"), strField(n, "status"), owner, strField(n, "targetDate")})
		}
		s.RenderTable(w, []string{"SLUG", "NAME", "STATUS", "OWNER", "TARGET"}, rows, []int{14, 36, 14, 18, 12})
	})
}

var initiativeIncludeAllowed = []string{"projects", "updates", "documents"}

type InitiativeGetCmd struct {
	ID      string `arg:"" help:"Initiative UUID or slug."`
	Include string `name:"include" help:"Comma-separated connections: projects,updates,documents."`
	Full    bool   `name:"full" help:"Include all optional sub-connections."`
	Web     bool   `name:"web" help:"Open initiative URL in browser (skips content fetch)."`
}

func (c *InitiativeGetCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	inc, err := parseIncludeSet(c.Include, c.Full, initiativeIncludeAllowed)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	if c.Web {
		raw, err := queryExec(rt.InflightCtx, client, `query InitiativeWeb($id: String!) {
  initiative(id: $id) { id slugId name url }
}`, map[string]any{"id": c.ID})
		if err != nil {
			return err
		}
		var d struct {
			Initiative map[string]any `json:"initiative"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Initiative == nil {
			return clierr.NotFound(fmt.Sprintf("Initiative %q not found.", c.ID), "")
		}
		u := strField(d.Initiative, "url")
		if err := openBrowser(u); err != nil {
			return err
		}
		_, err = fmt.Fprintln(rt.Stdout, u)
		return err
	}
	var extra strings.Builder
	if inc["projects"] {
		extra.WriteString("\n    projects(first: 50) { nodes { id slugId name url status { id name type } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }")
	}
	if inc["updates"] {
		extra.WriteString("\n    initiativeUpdates(first: 50) { nodes { id slugId body health url createdAt updatedAt user { id name displayName } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }")
	}
	if inc["documents"] {
		extra.WriteString("\n    documents(first: 50) { nodes { id slugId title url updatedAt } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }")
	}
	q := fmt.Sprintf(`query GetInitiative($id: String!) {
  organization { id name urlKey }
  initiative(id: $id) {
    id slugId name description content url status targetDate color icon createdAt updatedAt archivedAt trashed
    owner { id name displayName email }%s
  }
}`, extra.String())
	raw, err := queryExec(rt.InflightCtx, client, q, map[string]any{"id": c.ID})
	if err != nil {
		return err
	}
	var d struct {
		Organization orgMeta         `json:"organization"`
		Initiative   json.RawMessage `json:"initiative"`
	}
	if err := raw.DecodeData(&d); err != nil || len(d.Initiative) == 0 || string(d.Initiative) == "null" {
		return clierr.NotFound(fmt.Sprintf("Initiative %q not found.", c.ID), "")
	}
	pm, err := types.ParsePresenceMap(d.Initiative)
	if err != nil {
		return clierr.Wrap(clierr.GraphQLError, "Invalid initiative payload.", "", err)
	}
	initObj := decodeRawMap(d.Initiative)
	iid := strField(initObj, "id")
	// Each sub-connection continues independently without re-fetching `content`
	// or resetting finished connections' cursors.
	for _, sub := range []struct{ key, field, sel string }{
		{"projects", "projects", "id slugId name url status { id name type }"},
		{"updates", "initiativeUpdates", "id slugId body health url createdAt updatedAt user { id name displayName }"},
		{"documents", "documents", "id slugId title url updatedAt"},
	} {
		if inc[sub.key] {
			if err := paginateSubConnection(rt.InflightCtx, client, "initiative", iid, sub.field, sub.sel, initObj); err != nil {
				return err
			}
		}
	}
	descVal, descPres := presenceString(pm, "description")
	contVal, contPres := presenceString(pm, "content")
	meta := map[string]any{
		"organization": d.Organization,
		"hashes": map[string]string{
			"description": basis.TextToken(d.Organization.ID, "Initiative", iid, "description", descPres, descVal),
			"content":     basis.TextToken(d.Organization.ID, "Initiative", iid, "content", contPres, contVal),
		},
	}
	if omitted := omitUnselected(initiativeIncludeAllowed, inc); len(omitted) > 0 {
		meta["omitted"] = omitted
	}
	return emitSingleEntity(rt, initObj, meta, iid, func(s ui.Style, w io.Writer) {
		fields := [][2]string{
			{"ID", iid},
			{"Slug", strField(initObj, "slugId")},
			{"Status", strField(initObj, "status")},
			{"Owner", nestedStr(initObj, "owner", "displayName")},
			{"Target", strField(initObj, "targetDate")},
			{"Summary", strField(initObj, "description")},
		}
		s.RenderCard(w, strField(initObj, "name"), strField(initObj, "url"), fields, strField(initObj, "content"))
		renderIncludedSections(s, w, initObj, inc, []includedSection{
			{
				key: "projects", connField: "projects", title: "Projects",
				headers: []string{"SLUG", "NAME", "STATUS"}, maxWidths: []int{14, 40, 18},
				row: func(st ui.Style, n map[string]any) []string {
					return []string{strField(n, "slugId"), strField(n, "name"), st.StatusBadge(nestedStr(n, "status", "type"), nestedStr(n, "status", "name"))}
				},
			},
			{
				key: "updates", connField: "initiativeUpdates", title: "Updates",
				headers: []string{"CREATED", "HEALTH", "AUTHOR", "BODY"}, maxWidths: []int{24, 12, 18, 60},
				row: func(_ ui.Style, n map[string]any) []string {
					author := nestedStr(n, "user", "displayName")
					if author == "" {
						author = nestedStr(n, "user", "name")
					}
					return []string{strField(n, "createdAt"), strField(n, "health"), author, strField(n, "body")}
				},
			},
			{
				key: "documents", connField: "documents", title: "Documents",
				headers: []string{"SLUG", "TITLE", "UPDATED"}, maxWidths: []int{14, 44, 24},
				row: func(_ ui.Style, n map[string]any) []string {
					return []string{strField(n, "slugId"), strField(n, "title"), strField(n, "updatedAt")}
				},
			},
		})
	})
}

type initiativeSnapshot struct {
	Org        orgMeta
	Raw        types.PresenceMap
	ID         string
	SlugID     string
	Name       string
	Desc       *string
	Content    *string
	Status     string
	Target     *string
	Color      *string
	Icon       *string
	ArchivedAt *string
	Trashed    *bool
	Owner      *struct {
		ID string `json:"id"`
	}
}

func fetchInitiativeSnapshot(ctx context.Context, client *graphql.Client, id string) (*initiativeSnapshot, error) {
	raw, err := queryExec(ctx, client, `query InitiativeSnap($id: String!) {
  organization { id name urlKey }
  initiative(id: $id) {
    id slugId name description content status targetDate color icon archivedAt trashed
    owner { id }
  }
}`, map[string]any{"id": id})
	if err != nil {
		return nil, err
	}
	var d struct {
		Organization orgMeta         `json:"organization"`
		Initiative   json.RawMessage `json:"initiative"`
	}
	if err := raw.DecodeData(&d); err != nil || len(d.Initiative) == 0 || string(d.Initiative) == "null" {
		return nil, clierr.NotFound(fmt.Sprintf("Initiative %q not found.", id), "")
	}
	pm, err := types.ParsePresenceMap(d.Initiative)
	if err != nil {
		return nil, clierr.Wrap(clierr.GraphQLError, "Invalid initiative response.", "", err)
	}
	var rec struct {
		ID         string  `json:"id"`
		SlugID     string  `json:"slugId"`
		Name       string  `json:"name"`
		Desc       *string `json:"description"`
		Content    *string `json:"content"`
		Status     string  `json:"status"`
		Target     *string `json:"targetDate"`
		Color      *string `json:"color"`
		Icon       *string `json:"icon"`
		ArchivedAt *string `json:"archivedAt"`
		Trashed    *bool   `json:"trashed"`
		Owner      *struct {
			ID string `json:"id"`
		} `json:"owner"`
	}
	_ = json.Unmarshal(d.Initiative, &rec)
	return &initiativeSnapshot{
		Org: d.Organization, Raw: pm, ID: rec.ID, SlugID: rec.SlugID, Name: rec.Name,
		Desc: rec.Desc, Content: rec.Content, Status: rec.Status, Target: rec.Target,
		Color: rec.Color, Icon: rec.Icon, ArchivedAt: rec.ArchivedAt, Trashed: rec.Trashed, Owner: rec.Owner,
	}, nil
}

type InitiativeUpdateCmd struct {
	ID              string   `arg:"" help:"Initiative UUID or slug."`
	Name            string   `name:"name" help:"New initiative name."`
	Description     string   `name:"description" help:"New short description (literal text; protected)."`
	DescriptionFile string   `name:"description-file" help:"Read short description from file or '-'."`
	Content         string   `name:"content" help:"New Markdown content (literal text; protected)."`
	ContentFile     string   `name:"content-file" help:"Read Markdown content from file or '-'."`
	Edit            bool     `name:"edit" help:"Edit initiative Markdown content in external editor."`
	ReplaceOld      string   `name:"replace-old" help:"Unique literal substring in content to replace."`
	ReplaceNew      string   `name:"replace-new" help:"Replacement text for --replace-old."`
	Status          string   `name:"status" help:"Status (Active, Canceled, Completed, Planned, Proposed)."`
	TargetDate      string   `name:"target-date" help:"Planned target date (YYYY-MM-DD)."`
	ClearTargetDate bool     `name:"clear-target-date" help:"Clear target date."`
	Color           string   `name:"color" help:"Color hex string."`
	ClearColor      bool     `name:"clear-color" help:"Clear color."`
	Icon            string   `name:"icon" help:"Icon name."`
	ClearIcon       bool     `name:"clear-icon" help:"Clear icon."`
	Owner           string   `name:"owner" help:"Owner user email, name, or UUID."`
	ClearOwner      bool     `name:"clear-owner" help:"Clear owner."`
	IfMatch         []string `name:"if-match" help:"Opaque observed-value token (<field>=<token>; repeatable)."`
	BaseFile        string   `name:"base-file" help:"Saved v2 get --json file or '-'."`
	Expect          []string `name:"expect" help:"Expected discrete field value (<field>=<value>; repeatable)."`
	ExpectField     []string `name:"expect-field" help:"Verify field matches --base-file (<field>) or explicit value (<field>=<value>)."`
	Unprotected     bool     `name:"unprotected" help:"Skip observed-value basis checks (keeps domain guards)."`
}

const initiativeUpdateMutation = `mutation UpdateInitiative($id: String!, $input: InitiativeUpdateInput!) {
  initiativeUpdate(id: $id, input: $input) {
    success
    initiative { id slugId name description status targetDate color icon url updatedAt }
  }
}`

func (c *InitiativeUpdateCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	hasName := hasFlag(rt.Args, "--name")
	hasDesc := hasFlag(rt.Args, "--description")
	hasDescFile := hasFlag(rt.Args, "--description-file")
	hasCont := hasFlag(rt.Args, "--content")
	hasContFile := hasFlag(rt.Args, "--content-file")
	hasRepOld := hasFlag(rt.Args, "--replace-old")
	hasRepNew := hasFlag(rt.Args, "--replace-new")
	hasStatus := hasFlag(rt.Args, "--status")
	hasTarget := hasFlag(rt.Args, "--target-date")
	hasColor := hasFlag(rt.Args, "--color")
	hasIcon := hasFlag(rt.Args, "--icon")
	hasOwner := hasFlag(rt.Args, "--owner")

	if (hasTarget && c.ClearTargetDate) || (hasColor && c.ClearColor) || (hasIcon && c.ClearIcon) || (hasOwner && c.ClearOwner) {
		return clierr.Validation("Cannot combine a field flag with its matching `--clear-*` flag.", "")
	}
	if err := checkReplacePair(hasRepOld, hasRepNew, c.ReplaceOld, hasCont, hasContFile, c.Edit); err != nil {
		return err
	}
	allExpects := append(append([]string(nil), c.Expect...), c.ExpectField...)
	if err := checkGuardMutex(c.Unprotected, c.IfMatch, c.BaseFile, allExpects); err != nil {
		return err
	}
	ifMatchMap, err := basis.ParseFieldPairs("--if-match", c.IfMatch)
	if err != nil {
		return err
	}
	expectMap, expectBaseFields, err := splitExpectFlags(c.Expect, c.ExpectField, c.BaseFile != "")
	if err != nil {
		return err
	}
	var normStatus string
	if hasStatus {
		normStatus, err = parseInitiativeStatus(c.Status)
		if err != nil {
			return err
		}
	}
	newDesc, wantDesc, err := readTextInput(rt, "description", hasDesc, c.Description, hasDescFile, c.DescriptionFile, false, "")
	if err != nil {
		return err
	}
	newCont, wantCont, err := readTextInput(rt, "content", hasCont, c.Content, hasContFile, c.ContentFile, false, "")
	if err != nil {
		return err
	}
	baseDoc, err := loadBaseFile(rt, c.BaseFile)
	if err != nil {
		return err
	}
	if !hasName && !wantDesc && !wantCont && !c.Edit && !hasRepOld && !hasStatus && !hasTarget && !c.ClearTargetDate && !hasColor && !c.ClearColor && !hasIcon && !c.ClearIcon && !hasOwner && !c.ClearOwner {
		return clierr.Validation("No update fields specified.", "Pass at least one field flag to update.")
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	snap, err := fetchInitiativeSnapshot(rt.InflightCtx, client, c.ID)
	if err != nil {
		return err
	}
	if err := checkArchivedWritable("initiative", snap.ArchivedAt, snap.Trashed); err != nil {
		return err
	}
	if baseDoc != nil {
		if err := baseDoc.ValidateBinding(snap.Org.ID, snap.ID); err != nil {
			return err
		}
	}
	didSideStep := false
	var editTok string
	if c.Edit {
		_, cPres := snap.Raw["content"]
		editTok = basis.TextToken(snap.Org.ID, "Initiative", snap.ID, "content", cPres, snap.Content)
		edited, _, err := readTextInput(rt, "content", false, "", false, "", true, strPtrVal(snap.Content))
		if err != nil {
			return err
		}
		newCont = edited
		wantCont = true
		didSideStep = true
	}
	var ownerID string
	if hasOwner {
		ownerID, err = resolveUserID(rt.InflightCtx, client, c.Owner)
		if err != nil {
			return err
		}
		didSideStep = true
	}
	if didSideStep {
		snap, err = fetchInitiativeSnapshot(rt.InflightCtx, client, snap.ID)
		if err != nil {
			return err
		}
		if err := checkArchivedWritable("initiative", snap.ArchivedAt, snap.Trashed); err != nil {
			return err
		}
	}
	if len(expectMap) > 0 || len(expectBaseFields) > 0 {
		initLookup := func(f string) (string, bool) {
			switch f {
			case "name":
				return snap.Name, true
			case "status":
				return snap.Status, true
			case "targetDate":
				return strPtrVal(snap.Target), true
			case "color":
				return strPtrVal(snap.Color), true
			case "icon":
				return strPtrVal(snap.Icon), true
			case "owner":
				if snap.Owner == nil {
					return "", true
				}
				return snap.Owner.ID, true
			default:
				return "", false
			}
		}
		if err = checkExpectValues(expectMap, initLookup); err != nil {
			return err
		}
		if err = checkBaseExpectFields(baseDoc, expectBaseFields, initLookup); err != nil {
			return err
		}
	}
	if err := validateAllowedIfMatch(ifMatchMap, "description", "content"); err != nil {
		return err
	}
	if wantDesc {
		_, dPres := snap.Raw["description"]
		if err := checkTextFieldGuard(snap.Org.ID, "Initiative", snap.ID, "description", dPres, snap.Desc, ifMatchMap, baseDoc, c.Unprotected); err != nil {
			return err
		}
	} else if _, hasTok := ifMatchMap["description"]; hasTok && !c.Unprotected {
		_, dPres := snap.Raw["description"]
		if err := checkTextFieldGuard(snap.Org.ID, "Initiative", snap.ID, "description", dPres, snap.Desc, ifMatchMap, baseDoc, false); err != nil {
			return err
		}
	}
	if c.Edit && !c.Unprotected {
		_, cPres := snap.Raw["content"]
		if basis.TextToken(snap.Org.ID, "Initiative", snap.ID, "content", cPres, snap.Content) != editTok {
			return clierr.Conflict("Initiative `content` changed while editing.", "Re-run `--edit` against the latest content.").
				WithDetails(map[string]any{"fields": []string{"content"}})
		}
	} else if wantCont {
		_, cPres := snap.Raw["content"]
		if err := checkTextFieldGuard(snap.Org.ID, "Initiative", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, c.Unprotected); err != nil {
			return err
		}
	} else if _, hasTok := ifMatchMap["content"]; hasTok && !c.Unprotected {
		_, cPres := snap.Raw["content"]
		if err := checkTextFieldGuard(snap.Org.ID, "Initiative", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, false); err != nil {
			return err
		}
	}
	if hasRepOld {
		if baseDoc != nil && !c.Unprotected {
			if _, hasTok := ifMatchMap["content"]; !hasTok {
				_, cPres := snap.Raw["content"]
				if err := checkTextFieldGuard(snap.Org.ID, "Initiative", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, false); err != nil {
					return err
				}
			}
		}
		rep, _, err := applyReplaceOldNew(snap.Content, c.ReplaceOld, c.ReplaceNew, "content")
		if err != nil {
			return err
		}
		newCont = rep
		wantCont = true
	}

	input := map[string]any{}
	var changes []map[string]any
	addChange := func(field, verdict string) {
		changes = append(changes, map[string]any{"field": field, "verdict": verdict})
	}
	if hasName {
		if c.Name != snap.Name {
			input["name"] = c.Name
			addChange("name", "write")
		} else {
			addChange("name", "unchanged")
		}
	}
	if wantDesc {
		if snap.Desc == nil || *snap.Desc != newDesc {
			input["description"] = newDesc
			addChange("description", "write")
		} else {
			addChange("description", "unchanged")
		}
	}
	if wantCont {
		if snap.Content == nil || *snap.Content != newCont {
			input["content"] = newCont
			addChange("content", "write")
		} else {
			addChange("content", "unchanged")
		}
	}
	if hasStatus {
		if normStatus != snap.Status {
			input["status"] = normStatus
			addChange("status", "write")
		} else {
			addChange("status", "unchanged")
		}
	}
	setNullable := func(field, key string, has bool, val string, clear bool, cur *string) {
		if has {
			if cur == nil || *cur != val {
				input[key] = val
				addChange(field, "write")
			} else {
				addChange(field, "unchanged")
			}
		} else if clear {
			if cur != nil {
				input[key] = nil
				addChange(field, "write")
			} else {
				addChange(field, "unchanged")
			}
		}
	}
	setNullable("targetDate", "targetDate", hasTarget, c.TargetDate, c.ClearTargetDate, snap.Target)
	setNullable("color", "color", hasColor, c.Color, c.ClearColor, snap.Color)
	setNullable("icon", "icon", hasIcon, c.Icon, c.ClearIcon, snap.Icon)
	var curOwner *string
	if snap.Owner != nil {
		id := snap.Owner.ID
		curOwner = &id
	}
	setNullable("owner", "ownerId", hasOwner, ownerID, c.ClearOwner, curOwner)

	if len(input) == 0 {
		return emitUpdateResult(rt, clierr.EffectNone, map[string]any{"id": snap.ID, "slugId": snap.SlugID, "name": snap.Name}, changes, "", nil, snap.ID, fmt.Sprintf("No changes for initiative %s.", snap.Name))
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     initiativeUpdateMutation,
		Variables: map[string]any{"id": snap.ID, "input": input},
	})
	if err != nil {
		ce := clierr.As(err)
		rt.recordEffect(ce.Effect)
		return ce
	}
	if len(raw.Errors) > 0 && !raw.DataNonNil {
		return mutationErrorWithoutData(rt, raw)
	}
	var mData struct {
		InitiativeUpdate *struct {
			Success    bool           `json:"success"`
			Initiative map[string]any `json:"initiative"`
		} `json:"initiativeUpdate"`
	}
	if err := raw.DecodeData(&mData); err != nil || mData.InitiativeUpdate == nil || !mData.InitiativeUpdate.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Initiative update receipt was not confirmed.", "Inspect the initiative before retrying.").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if len(raw.Errors) > 0 || mData.InitiativeUpdate.Initiative == nil || strField(mData.InitiativeUpdate.Initiative, "id") == "" {
		return clierr.New(clierr.VerificationError, "Initiative updated, but receipt payload was incomplete.", "").WithEffect(clierr.EffectApplied)
	}
	verStatus, diffFields := verifyExactWithBackoff(rt.InflightCtx, func(ctx context.Context) (string, []string) {
		after, err := fetchInitiativeSnapshot(ctx, client, snap.ID)
		if err != nil {
			return "unavailable", nil
		}
		var diff []string
		if v, ok := input["name"].(string); ok && after.Name != v {
			diff = append(diff, "name")
		}
		if v, ok := input["description"].(string); ok && (after.Desc == nil || *after.Desc != v) {
			diff = append(diff, "description")
		}
		if v, ok := input["content"].(string); ok && (after.Content == nil || *after.Content != v) {
			diff = append(diff, "content")
		}
		if v, ok := input["status"].(string); ok && after.Status != v {
			diff = append(diff, "status")
		}
		chk := func(key, field string, cur *string) {
			if v, ok := input[key]; ok {
				var wp *string
				if s, isStr := v.(string); isStr {
					wp = &s
				}
				if !strPtrEqual(cur, wp) {
					diff = append(diff, field)
				}
			}
		}
		chk("targetDate", "targetDate", after.Target)
		chk("color", "color", after.Color)
		chk("icon", "icon", after.Icon)
		var ao *string
		if after.Owner != nil {
			id := after.Owner.ID
			ao = &id
		}
		chk("ownerId", "owner", ao)
		if len(diff) > 0 {
			return "different", diff
		}
		return "verified", nil
	})
	return emitUpdateResult(rt, clierr.EffectApplied, mData.InitiativeUpdate.Initiative, changes, verStatus, diffFields, snap.ID, fmt.Sprintf("Updated initiative %s.", strField(mData.InitiativeUpdate.Initiative, "name")))
}

// ---------------------------------------------------------------------------
// document (4 leaves: list, get, create, update)

type DocumentCmd struct {
	List   DocumentListCmd   `cmd:"" aliases:"ls" help:"List documents."`
	Get    DocumentGetCmd    `cmd:"" aliases:"view" help:"Get a single document by ID or slug."`
	Create DocumentCreateCmd `cmd:"" help:"Create a document."`
	Update DocumentUpdateCmd `cmd:"" help:"Update a document with inline-comment anchor guard."`
}

type DocumentListCmd struct {
	Project         string `name:"project" help:"Filter by project UUID, slug, or name."`
	Issue           string `name:"issue" help:"Filter by issue UUID or identifier."`
	Initiative      string `name:"initiative" help:"Filter by initiative UUID or slug."`
	IncludeArchived bool   `name:"include-archived" help:"Include archived documents."`
	Limit           int    `name:"limit" default:"50" help:"Maximum documents to return."`
	All             bool   `name:"all" help:"Fetch all pages."`
}

const documentListQuery = `query ListDocuments($first: Int, $after: String, $includeArchived: Boolean, $filter: DocumentFilter) {
  organization { id name urlKey }
  documents(first: $first, after: $after, includeArchived: $includeArchived, filter: $filter) {
    nodes {
      id slugId title icon url createdAt updatedAt archivedAt trashed
      project { id slugId name }
      issue { id identifier title }
      initiative { id slugId name }
      creator { id name displayName }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`

func (c *DocumentListCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, hasFlag(rt.Args, "--limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	filter := map[string]any{}
	if c.Project != "" {
		pid, err := resolveProjectID(rt.InflightCtx, client, c.Project)
		if err != nil {
			return err
		}
		filter["project"] = map[string]any{"id": map[string]any{"eq": pid}}
	}
	if c.Issue != "" {
		s, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Issue)
		if err != nil {
			return err
		}
		filter["issue"] = map[string]any{"id": map[string]any{"eq": s.Record.ID}}
	}
	if c.Initiative != "" {
		snap, err := fetchInitiativeSnapshot(rt.InflightCtx, client, c.Initiative)
		if err != nil {
			return err
		}
		filter["initiative"] = map[string]any{"id": map[string]any{"eq": snap.ID}}
	}
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		vars := map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived}
		if len(filter) > 0 {
			vars["filter"] = filter
		}
		raw, err := queryExec(ctx, client, documentListQuery, vars)
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta                    `json:"organization"`
			Documents    Connection[map[string]any] `json:"documents"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid documents response.", "", err)
		}
		org = d.Organization
		return d.Documents, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org}, func(n map[string]any) string {
		return strField(n, "id")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			parent := nestedStr(n, "project", "name")
			if parent == "" {
				parent = nestedStr(n, "issue", "identifier")
			}
			if parent == "" {
				parent = nestedStr(n, "initiative", "name")
			}
			rows = append(rows, []string{strField(n, "slugId"), strField(n, "title"), parent, strField(n, "updatedAt")})
		}
		s.RenderTable(w, []string{"SLUG", "TITLE", "PARENT", "UPDATED"}, rows, []int{14, 40, 22, 24})
	})
}

var documentIncludeAllowed = []string{"comments"}

type DocumentGetCmd struct {
	ID      string `arg:"" help:"Document UUID or slug."`
	Include string `name:"include" help:"Comma-separated connections: comments."`
	Full    bool   `name:"full" help:"Include all optional sub-connections."`
	Web     bool   `name:"web" help:"Open document URL in browser (skips content fetch)."`
}

func (c *DocumentGetCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	inc, err := parseIncludeSet(c.Include, c.Full, documentIncludeAllowed)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	if c.Web {
		raw, err := queryExec(rt.InflightCtx, client, `query DocumentWeb($id: String!) {
  document(id: $id) { id slugId title url }
}`, map[string]any{"id": c.ID})
		if err != nil {
			return err
		}
		var d struct {
			Document map[string]any `json:"document"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Document == nil {
			return clierr.NotFound(fmt.Sprintf("Document %q not found.", c.ID), "")
		}
		u := strField(d.Document, "url")
		if err := openBrowser(u); err != nil {
			return err
		}
		_, err = fmt.Fprintln(rt.Stdout, u)
		return err
	}
	extra := ""
	if inc["comments"] {
		extra = "\n    comments(first: 50) { nodes { id body quotedText archivedAt resolvedAt createdAt updatedAt user { id name displayName } parent { id } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }"
	}
	q := fmt.Sprintf(`query GetDocument($id: String!) {
  organization { id name urlKey }
  document(id: $id) {
    id slugId title content icon color url createdAt updatedAt archivedAt trashed
    project { id slugId name }
    issue { id identifier title }
    initiative { id slugId name }
    creator { id name displayName }%s
  }
}`, extra)
	raw, err := queryExec(rt.InflightCtx, client, q, map[string]any{"id": c.ID})
	if err != nil {
		return err
	}
	var d struct {
		Organization orgMeta         `json:"organization"`
		Document     json.RawMessage `json:"document"`
	}
	if err := raw.DecodeData(&d); err != nil || len(d.Document) == 0 || string(d.Document) == "null" {
		return clierr.NotFound(fmt.Sprintf("Document %q not found.", c.ID), "")
	}
	pm, err := types.ParsePresenceMap(d.Document)
	if err != nil {
		return clierr.Wrap(clierr.GraphQLError, "Invalid document payload.", "", err)
	}
	docObj := decodeRawMap(d.Document)
	did := strField(docObj, "id")
	if inc["comments"] {
		sel := "id body quotedText archivedAt resolvedAt createdAt updatedAt user { id name displayName } parent { id }"
		if err := paginateSubConnection(rt.InflightCtx, client, "document", did, "comments", sel, docObj); err != nil {
			return err
		}
	}
	contVal, contPres := presenceString(pm, "content")
	meta := map[string]any{
		"organization": d.Organization,
		"hashes": map[string]string{
			"content": basis.TextToken(d.Organization.ID, "Document", did, "content", contPres, contVal),
		},
	}
	if omitted := omitUnselected(documentIncludeAllowed, inc); len(omitted) > 0 {
		meta["omitted"] = omitted
	}
	return emitSingleEntity(rt, docObj, meta, did, func(s ui.Style, w io.Writer) {
		parent := nestedStr(docObj, "project", "name")
		if parent == "" {
			parent = nestedStr(docObj, "issue", "identifier")
		}
		if parent == "" {
			parent = nestedStr(docObj, "initiative", "name")
		}
		fields := [][2]string{
			{"ID", did},
			{"Slug", strField(docObj, "slugId")},
			{"Parent", parent},
			{"Updated", strField(docObj, "updatedAt")},
		}
		s.RenderCard(w, strField(docObj, "title"), strField(docObj, "url"), fields, strField(docObj, "content"))
		renderIncludedSections(s, w, docObj, inc, []includedSection{
			{
				key: "comments", connField: "comments", title: "Comments",
				headers: []string{"ID", "AUTHOR", "STATE", "CREATED", "BODY"}, maxWidths: []int{36, 16, 10, 24, 60},
				row: func(_ ui.Style, n map[string]any) []string {
					author := nestedStr(n, "user", "displayName")
					if author == "" {
						author = nestedStr(n, "user", "name")
					}
					state := "open"
					if n["resolvedAt"] != nil {
						state = "resolved"
					}
					return []string{strField(n, "id"), author, state, strField(n, "createdAt"), strField(n, "body")}
				},
			},
		})
	})
}

type DocumentCreateCmd struct {
	Title      string `name:"title" required:"" help:"Document title."`
	Body       string `name:"body" help:"Markdown body (literal text; does not read @file or '-')."`
	BodyFile   string `name:"body-file" help:"Read Markdown body from file or '-'."`
	Edit       bool   `name:"edit" help:"Compose Markdown body in external editor."`
	Icon       string `name:"icon" help:"Optional icon name."`
	Project    string `name:"project" help:"Attach to project (mutually exclusive with --issue/--initiative)."`
	Issue      string `name:"issue" help:"Attach to issue (mutually exclusive with --project/--initiative)."`
	Initiative string `name:"initiative" help:"Attach to initiative (mutually exclusive with --project/--issue)."`
}

const documentCreateMutation = `mutation CreateDocument($input: DocumentCreateInput!) {
  documentCreate(input: $input) {
    success
    document { id slugId title icon url createdAt updatedAt }
  }
}`

func (c *DocumentCreateCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	if strings.TrimSpace(c.Title) == "" {
		return clierr.Validation("`--title` must not be empty.", "")
	}
	parentCount := 0
	if c.Project != "" {
		parentCount++
	}
	if c.Issue != "" {
		parentCount++
	}
	if c.Initiative != "" {
		parentCount++
	}
	if parentCount > 1 {
		return clierr.Validation(
			"Specify at most one of `--project`, `--issue`, or `--initiative`.",
			"A document can belong to at most one parent entity.",
		)
	}
	body, hasBody, err := readTextInput(rt, "body", hasFlag(rt.Args, "--body"), c.Body, hasFlag(rt.Args, "--body-file"), c.BodyFile, c.Edit, "")
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	input := map[string]any{"title": c.Title}
	if hasBody {
		input["content"] = body
	}
	if c.Icon != "" {
		input["icon"] = c.Icon
	}
	if c.Project != "" {
		pid, err := resolveProjectID(rt.InflightCtx, client, c.Project)
		if err != nil {
			return err
		}
		input["projectId"] = pid
	}
	if c.Issue != "" {
		s, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Issue)
		if err != nil {
			return err
		}
		input["issueId"] = s.Record.ID
	}
	if c.Initiative != "" {
		snap, err := fetchInitiativeSnapshot(rt.InflightCtx, client, c.Initiative)
		if err != nil {
			return err
		}
		input["initiativeId"] = snap.ID
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     documentCreateMutation,
		Variables: map[string]any{"input": input},
	})
	if err != nil {
		ce := clierr.As(err)
		rt.recordEffect(ce.Effect)
		return ce
	}
	if len(raw.Errors) > 0 && !raw.DataNonNil {
		return mutationErrorWithoutData(rt, raw)
	}
	var mData struct {
		DocumentCreate *struct {
			Success  bool           `json:"success"`
			Document map[string]any `json:"document"`
		} `json:"documentCreate"`
	}
	if err := raw.DecodeData(&mData); err != nil || mData.DocumentCreate == nil || !mData.DocumentCreate.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Document creation receipt was not confirmed.", "Check Linear before retrying.").
			WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if mData.DocumentCreate.Document == nil || strField(mData.DocumentCreate.Document, "id") == "" || len(raw.Errors) > 0 {
		msg := "Document created, but receipt payload was incomplete or missing identity."
		if len(raw.Errors) > 0 {
			msg = raw.Errors[0].Message
		}
		return clierr.New(clierr.VerificationError, msg, "Inspect the workspace documents before retrying.").
			WithEffect(clierr.EffectApplied)
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"ok":     true,
			"effect": clierr.EffectApplied,
			"data":   mData.DocumentCreate.Document,
		}, rt.outputOptions(false))
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, strField(mData.DocumentCreate.Document, "id"))
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Created document %s (%s)\n", strField(mData.DocumentCreate.Document, "title"), strField(mData.DocumentCreate.Document, "id"))
	return err
}

type documentSnapshot struct {
	Org        orgMeta
	Raw        types.PresenceMap
	ID         string
	SlugID     string
	Title      string
	Content    *string
	Icon       *string
	ArchivedAt *string
	Trashed    *bool
	Project    *struct {
		ID string `json:"id"`
	}
}

func fetchDocumentSnapshot(ctx context.Context, client *graphql.Client, id string) (*documentSnapshot, error) {
	raw, err := queryExec(ctx, client, `query DocumentSnap($id: String!) {
  organization { id name urlKey }
  document(id: $id) {
    id slugId title content icon archivedAt trashed
    project { id }
  }
}`, map[string]any{"id": id})
	if err != nil {
		return nil, err
	}
	var d struct {
		Organization orgMeta         `json:"organization"`
		Document     json.RawMessage `json:"document"`
	}
	if err := raw.DecodeData(&d); err != nil || len(d.Document) == 0 || string(d.Document) == "null" {
		return nil, clierr.NotFound(fmt.Sprintf("Document %q not found.", id), "")
	}
	pm, err := types.ParsePresenceMap(d.Document)
	if err != nil {
		return nil, clierr.Wrap(clierr.GraphQLError, "Invalid document response.", "", err)
	}
	var rec struct {
		ID         string  `json:"id"`
		SlugID     string  `json:"slugId"`
		Title      string  `json:"title"`
		Content    *string `json:"content"`
		Icon       *string `json:"icon"`
		ArchivedAt *string `json:"archivedAt"`
		Trashed    *bool   `json:"trashed"`
		Project    *struct {
			ID string `json:"id"`
		} `json:"project"`
	}
	_ = json.Unmarshal(d.Document, &rec)
	return &documentSnapshot{
		Org: d.Organization, Raw: pm, ID: rec.ID, SlugID: rec.SlugID, Title: rec.Title,
		Content: rec.Content, Icon: rec.Icon, ArchivedAt: rec.ArchivedAt, Trashed: rec.Trashed, Project: rec.Project,
	}, nil
}

func findActiveDocumentCommentAnchors(ctx context.Context, client *graphql.Client, docID string) ([]string, error) {
	nodes, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[struct {
		ID         string  `json:"id"`
		QuotedText *string `json:"quotedText"`
		ArchivedAt *string `json:"archivedAt"`
		ResolvedAt *string `json:"resolvedAt"`
	}], error) {
		raw, err := queryExec(ctx, client, `query DocumentCommentAnchors($id: String!, $first: Int, $after: String) {
  document(id: $id) {
    comments(first: $first, after: $after) {
      nodes { id quotedText archivedAt resolvedAt }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": docID, "first": first, "after": after})
		if err != nil {
			return Connection[struct {
				ID         string  `json:"id"`
				QuotedText *string `json:"quotedText"`
				ArchivedAt *string `json:"archivedAt"`
				ResolvedAt *string `json:"resolvedAt"`
			}]{}, err
		}
		var d struct {
			Document *struct {
				Comments Connection[struct {
					ID         string  `json:"id"`
					QuotedText *string `json:"quotedText"`
					ArchivedAt *string `json:"archivedAt"`
					ResolvedAt *string `json:"resolvedAt"`
				}] `json:"comments"`
			} `json:"document"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Document == nil {
			return Connection[struct {
				ID         string  `json:"id"`
				QuotedText *string `json:"quotedText"`
				ArchivedAt *string `json:"archivedAt"`
				ResolvedAt *string `json:"resolvedAt"`
			}]{}, clierr.NotFound(fmt.Sprintf("Document %q not found.", docID), "")
		}
		return d.Document.Comments, nil
	})
	if err != nil {
		return nil, err
	}
	var blocking []string
	for _, n := range nodes {
		if (n.ArchivedAt == nil || *n.ArchivedAt == "") && (n.ResolvedAt == nil || *n.ResolvedAt == "") && n.QuotedText != nil && *n.QuotedText != "" {
			blocking = append(blocking, n.ID)
		}
	}
	return blocking, nil
}

type DocumentUpdateCmd struct {
	ID              string   `arg:"" help:"Document UUID or slug."`
	Title           string   `name:"title" help:"New document title."`
	Body            string   `name:"body" help:"New Markdown content (literal text; protected)."`
	BodyFile        string   `name:"body-file" help:"Read Markdown content from file or '-'."`
	Edit            bool     `name:"edit" help:"Edit Markdown content in external editor."`
	ReplaceOld      string   `name:"replace-old" help:"Unique literal substring in content to replace."`
	ReplaceNew      string   `name:"replace-new" help:"Replacement text for --replace-old."`
	Icon            string   `name:"icon" help:"New icon name."`
	ClearIcon       bool     `name:"clear-icon" help:"Clear icon."`
	Project         string   `name:"project" help:"Move document to project."`
	ClearProject    bool     `name:"clear-project" help:"Detach document from project."`
	AllowAnchorLoss bool     `name:"allow-anchor-loss" help:"Allow replacing content even when active inline comment anchors exist."`
	IfMatch         []string `name:"if-match" help:"Opaque observed-value token (<field>=<token>; repeatable)."`
	BaseFile        string   `name:"base-file" help:"Saved v2 get --json file or '-'."`
	Expect          []string `name:"expect" help:"Expected discrete field value (<field>=<value>; repeatable)."`
	ExpectField     []string `name:"expect-field" help:"Verify field matches --base-file (<field>) or explicit value (<field>=<value>)."`
	Unprotected     bool     `name:"unprotected" help:"Skip observed-value basis checks (NEVER skips inline comment anchor guard)."`
}

const documentUpdateMutation = `mutation UpdateDocument($id: String!, $input: DocumentUpdateInput!) {
  documentUpdate(id: $id, input: $input) {
    success
    document { id slugId title icon url updatedAt }
  }
}`

func (c *DocumentUpdateCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	hasTitle := hasFlag(rt.Args, "--title")
	hasBody := hasFlag(rt.Args, "--body")
	hasBodyFile := hasFlag(rt.Args, "--body-file")
	hasRepOld := hasFlag(rt.Args, "--replace-old")
	hasRepNew := hasFlag(rt.Args, "--replace-new")
	hasIcon := hasFlag(rt.Args, "--icon")
	hasProject := hasFlag(rt.Args, "--project")

	if (hasIcon && c.ClearIcon) || (hasProject && c.ClearProject) {
		return clierr.Validation("Cannot combine a field flag with its matching `--clear-*` flag.", "")
	}
	if err := checkReplacePair(hasRepOld, hasRepNew, c.ReplaceOld, hasBody, hasBodyFile, c.Edit); err != nil {
		return err
	}
	allExpects := append(append([]string(nil), c.Expect...), c.ExpectField...)
	if err := checkGuardMutex(c.Unprotected, c.IfMatch, c.BaseFile, allExpects); err != nil {
		return err
	}
	ifMatchMap, err := basis.ParseFieldPairs("--if-match", c.IfMatch)
	if err != nil {
		return err
	}
	expectMap, expectBaseFields, err := splitExpectFlags(c.Expect, c.ExpectField, c.BaseFile != "")
	if err != nil {
		return err
	}
	newCont, wantCont, err := readTextInput(rt, "body", hasBody, c.Body, hasBodyFile, c.BodyFile, false, "")
	if err != nil {
		return err
	}
	baseDoc, err := loadBaseFile(rt, c.BaseFile)
	if err != nil {
		return err
	}
	if !hasTitle && !wantCont && !c.Edit && !hasRepOld && !hasIcon && !c.ClearIcon && !hasProject && !c.ClearProject {
		return clierr.Validation("No update fields specified.", "Pass at least one field flag to update.")
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	snap, err := fetchDocumentSnapshot(rt.InflightCtx, client, c.ID)
	if err != nil {
		return err
	}
	if err := checkArchivedWritable("document", snap.ArchivedAt, snap.Trashed); err != nil {
		return err
	}
	if baseDoc != nil {
		if err := baseDoc.ValidateBinding(snap.Org.ID, snap.ID); err != nil {
			return err
		}
	}
	didSideStep := false
	var editTok string
	if c.Edit {
		_, cPres := snap.Raw["content"]
		editTok = basis.TextToken(snap.Org.ID, "Document", snap.ID, "content", cPres, snap.Content)
		edited, _, err := readTextInput(rt, "body", false, "", false, "", true, strPtrVal(snap.Content))
		if err != nil {
			return err
		}
		newCont = edited
		wantCont = true
		didSideStep = true
	}
	var projID string
	if hasProject {
		projID, err = resolveProjectID(rt.InflightCtx, client, c.Project)
		if err != nil {
			return err
		}
		didSideStep = true
	}

	// Re-read after editor or project lookup BEFORE deciding whether `content`
	// changes, so concurrent edits made during lookup cannot skip anchor checks.
	if didSideStep {
		snap, err = fetchDocumentSnapshot(rt.InflightCtx, client, snap.ID)
		if err != nil {
			return err
		}
		if err := checkArchivedWritable("document", snap.ArchivedAt, snap.Trashed); err != nil {
			return err
		}
	}

	// Inline comment anchor guard: whenever content is actually changing on the
	// latest snapshot and `--allow-anchor-loss` is absent, ALWAYS check active
	// quoted comments — even when `--unprotected` is set!
	contentWillChange := false
	if wantCont && (snap.Content == nil || *snap.Content != newCont) {
		contentWillChange = true
	} else if hasRepOld {
		_, changed, err := applyReplaceOldNew(snap.Content, c.ReplaceOld, c.ReplaceNew, "content")
		if err != nil {
			return err
		}
		if changed {
			contentWillChange = true
		}
	}
	if contentWillChange && !c.AllowAnchorLoss {
		blocking, err := findActiveDocumentCommentAnchors(rt.InflightCtx, client, snap.ID)
		if err != nil {
			return err
		}
		if len(blocking) > 0 {
			return clierr.Conflict(
				fmt.Sprintf("Refusing to overwrite document `content`: %d active inline comment anchor(s) would be lost.", len(blocking)),
				"Resolve the inline comments first or re-run with `--allow-anchor-loss` (`--unprotected` does not bypass this guard).",
			).WithDetails(map[string]any{"fields": []string{"content"}, "commentIds": blocking})
		}
		// Mandatory final narrow read after anchor pagination.
		snap, err = fetchDocumentSnapshot(rt.InflightCtx, client, snap.ID)
		if err != nil {
			return err
		}
		if err := checkArchivedWritable("document", snap.ArchivedAt, snap.Trashed); err != nil {
			return err
		}
	}
	if err := validateAllowedIfMatch(ifMatchMap, "content"); err != nil {
		return err
	}
	if len(expectMap) > 0 || len(expectBaseFields) > 0 {
		docLookup := func(f string) (string, bool) {
			switch f {
			case "title":
				return snap.Title, true
			case "icon":
				return strPtrVal(snap.Icon), true
			case "project":
				if snap.Project == nil {
					return "", true
				}
				return snap.Project.ID, true
			default:
				return "", false
			}
		}
		if err = checkExpectValues(expectMap, docLookup); err != nil {
			return err
		}
		if err = checkBaseExpectFields(baseDoc, expectBaseFields, docLookup); err != nil {
			return err
		}
	}
	if c.Edit && !c.Unprotected {
		_, cPres := snap.Raw["content"]
		if basis.TextToken(snap.Org.ID, "Document", snap.ID, "content", cPres, snap.Content) != editTok {
			return clierr.Conflict("Document `content` changed while editing.", "Re-run `--edit` against the latest content.").
				WithDetails(map[string]any{"fields": []string{"content"}})
		}
	} else if wantCont {
		_, cPres := snap.Raw["content"]
		if err := checkTextFieldGuard(snap.Org.ID, "Document", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, c.Unprotected); err != nil {
			return err
		}
	} else if _, hasTok := ifMatchMap["content"]; hasTok && !c.Unprotected {
		_, cPres := snap.Raw["content"]
		if err := checkTextFieldGuard(snap.Org.ID, "Document", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, false); err != nil {
			return err
		}
	}
	if hasRepOld {
		if baseDoc != nil && !c.Unprotected {
			if _, hasTok := ifMatchMap["content"]; !hasTok {
				_, cPres := snap.Raw["content"]
				if err := checkTextFieldGuard(snap.Org.ID, "Document", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, false); err != nil {
					return err
				}
			}
		}
		rep, _, err := applyReplaceOldNew(snap.Content, c.ReplaceOld, c.ReplaceNew, "content")
		if err != nil {
			return err
		}
		newCont = rep
		wantCont = true
	}

	input := map[string]any{}
	var changes []map[string]any
	addChange := func(field, verdict string) {
		changes = append(changes, map[string]any{"field": field, "verdict": verdict})
	}
	if hasTitle {
		if c.Title != snap.Title {
			input["title"] = c.Title
			addChange("title", "write")
		} else {
			addChange("title", "unchanged")
		}
	}
	if wantCont {
		if snap.Content == nil || *snap.Content != newCont {
			input["content"] = newCont
			addChange("content", "write")
		} else {
			addChange("content", "unchanged")
		}
	}
	if hasIcon {
		if snap.Icon == nil || *snap.Icon != c.Icon {
			input["icon"] = c.Icon
			addChange("icon", "write")
		} else {
			addChange("icon", "unchanged")
		}
	} else if c.ClearIcon {
		if snap.Icon != nil {
			input["icon"] = nil
			addChange("icon", "write")
		} else {
			addChange("icon", "unchanged")
		}
	}
	if hasProject {
		cur := ""
		if snap.Project != nil {
			cur = snap.Project.ID
		}
		if cur != projID {
			input["projectId"] = projID
			addChange("project", "write")
		} else {
			addChange("project", "unchanged")
		}
	} else if c.ClearProject {
		if snap.Project != nil {
			input["projectId"] = nil
			addChange("project", "write")
		} else {
			addChange("project", "unchanged")
		}
	}

	if len(input) == 0 {
		return emitUpdateResult(rt, clierr.EffectNone, map[string]any{"id": snap.ID, "slugId": snap.SlugID, "title": snap.Title}, changes, "", nil, snap.ID, fmt.Sprintf("No changes for document %s.", snap.Title))
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     documentUpdateMutation,
		Variables: map[string]any{"id": snap.ID, "input": input},
	})
	if err != nil {
		ce := clierr.As(err)
		rt.recordEffect(ce.Effect)
		return ce
	}
	if len(raw.Errors) > 0 && !raw.DataNonNil {
		return mutationErrorWithoutData(rt, raw)
	}
	var mData struct {
		DocumentUpdate *struct {
			Success  bool           `json:"success"`
			Document map[string]any `json:"document"`
		} `json:"documentUpdate"`
	}
	if err := raw.DecodeData(&mData); err != nil || mData.DocumentUpdate == nil || !mData.DocumentUpdate.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Document update receipt was not confirmed.", "Inspect the document before retrying.").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if len(raw.Errors) > 0 || mData.DocumentUpdate.Document == nil || strField(mData.DocumentUpdate.Document, "id") == "" {
		return clierr.New(clierr.VerificationError, "Document updated, but receipt payload was incomplete.", "").WithEffect(clierr.EffectApplied)
	}
	verStatus, diffFields := verifyExactWithBackoff(rt.InflightCtx, func(ctx context.Context) (string, []string) {
		after, err := fetchDocumentSnapshot(ctx, client, snap.ID)
		if err != nil {
			return "unavailable", nil
		}
		var diff []string
		if v, ok := input["title"].(string); ok && after.Title != v {
			diff = append(diff, "title")
		}
		if v, ok := input["content"].(string); ok && (after.Content == nil || *after.Content != v) {
			diff = append(diff, "content")
		}
		if v, exists := input["icon"]; exists {
			var wp *string
			if s, ok := v.(string); ok {
				wp = &s
			}
			if !strPtrEqual(after.Icon, wp) {
				diff = append(diff, "icon")
			}
		}
		if v, exists := input["projectId"]; exists {
			got := ""
			if after.Project != nil {
				got = after.Project.ID
			}
			want, _ := v.(string)
			if got != want {
				diff = append(diff, "project")
			}
		}
		if len(diff) > 0 {
			return "different", diff
		}
		return "verified", nil
	})
	return emitUpdateResult(rt, clierr.EffectApplied, mData.DocumentUpdate.Document, changes, verStatus, diffFields, snap.ID, fmt.Sprintf("Updated document %s.", strField(mData.DocumentUpdate.Document, "title")))
}

// ---------------------------------------------------------------------------
// team (2), user (1), label (1)

type TeamCmd struct {
	List   TeamListCmd   `cmd:"" aliases:"ls" help:"List teams."`
	States TeamStatesCmd `cmd:"" help:"List workflow states for a team."`
}

type TeamListCmd struct {
	IncludeArchived bool `name:"include-archived" help:"Include archived teams."`
	Limit           int  `name:"limit" default:"50" help:"Maximum teams to return."`
	All             bool `name:"all" help:"Fetch all pages."`
}

const teamListQuery = `query ListTeams($first: Int, $after: String, $includeArchived: Boolean) {
  organization { id name urlKey }
  teams(first: $first, after: $after, includeArchived: $includeArchived) {
    nodes {
      id key name description triageEnabled archivedAt createdAt updatedAt
      defaultIssueState { id name type }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`

func (c *TeamListCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, hasFlag(rt.Args, "--limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, teamListQuery, map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta                    `json:"organization"`
			Teams        Connection[map[string]any] `json:"teams"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid teams response.", "", err)
		}
		org = d.Organization
		return d.Teams, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org}, func(n map[string]any) string {
		return strField(n, "key")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			triage := "no"
			if b, _ := n["triageEnabled"].(bool); b {
				triage = "yes"
			}
			rows = append(rows, []string{strField(n, "key"), strField(n, "name"), triage, nestedStr(n, "defaultIssueState", "name")})
		}
		s.RenderTable(w, []string{"KEY", "NAME", "TRIAGE", "DEFAULT STATE"}, rows, []int{10, 32, 8, 18})
	})
}

type TeamStatesCmd struct {
	Team  string `arg:"" help:"Team key, name, or UUID."`
	Limit int    `name:"limit" default:"50" help:"Maximum workflow states to return."`
	All   bool   `name:"all" help:"Fetch all pages."`
}

const teamStatesQuery = `query TeamStates($id: String!, $first: Int, $after: String) {
  organization { id name urlKey }
  team(id: $id) {
    id key name triageEnabled
    defaultIssueState { id name type }
    states(first: $first, after: $after) {
      nodes { id name type position color description archivedAt }
      pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
    }
  }
}`

func (c *TeamStatesCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, hasFlag(rt.Args, "--limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	tid, err := resolveTeamID(rt.InflightCtx, client, c.Team)
	if err != nil {
		return err
	}
	var org orgMeta
	var teamMeta map[string]any
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, teamStatesQuery, map[string]any{"id": tid, "first": first, "after": after})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta `json:"organization"`
			Team         *struct {
				ID                string                     `json:"id"`
				Key               string                     `json:"key"`
				Name              string                     `json:"name"`
				TriageEnabled     bool                       `json:"triageEnabled"`
				DefaultIssueState any                        `json:"defaultIssueState"`
				States            Connection[map[string]any] `json:"states"`
			} `json:"team"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Team == nil {
			return Connection[map[string]any]{}, clierr.NotFound(fmt.Sprintf("Team %q not found.", c.Team), "")
		}
		org = d.Organization
		teamMeta = map[string]any{
			"id":                d.Team.ID,
			"key":               d.Team.Key,
			"name":              d.Team.Name,
			"triageEnabled":     d.Team.TriageEnabled,
			"defaultIssueState": d.Team.DefaultIssueState,
		}
		return d.Team.States, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org, "team": teamMeta}, func(n map[string]any) string {
		return strField(n, "id")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			rows = append(rows, []string{s.StatusBadge(strField(n, "type"), strField(n, "name")), strField(n, "type"), fmt.Sprint(n["position"]), strField(n, "id")})
		}
		s.RenderTable(w, []string{"NAME", "TYPE", "POSITION", "ID"}, rows, []int{24, 14, 10, 38})
	})
}

type UserCmd struct {
	List UserListCmd `cmd:"" aliases:"ls" help:"List workspace users."`
}

type UserListCmd struct {
	IncludeDisabled bool `name:"include-disabled" help:"Include disabled/deactivated users."`
	WithTeams       bool `name:"with-teams" help:"Include each user's team memberships."`
	Limit           int  `name:"limit" default:"50" help:"Maximum users to return."`
	All             bool `name:"all" help:"Fetch all pages."`
}

func (c *UserListCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, hasFlag(rt.Args, "--limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	extra := ""
	if c.WithTeams {
		extra = "\n      teams(first: 50) { nodes { id key name } pageInfo { hasNextPage endCursor } }"
	}
	q := fmt.Sprintf(`query ListUsers($first: Int, $after: String, $includeDisabled: Boolean) {
  organization { id name urlKey }
  users(first: $first, after: $after, includeDisabled: $includeDisabled) {
    nodes {
      id name displayName email active admin guest isMe disableReason lastSeen url createdAt updatedAt%s
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`, extra)
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, q, map[string]any{"first": first, "after": after, "includeDisabled": c.IncludeDisabled})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta                    `json:"organization"`
			Users        Connection[map[string]any] `json:"users"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid users response.", "", err)
		}
		org = d.Organization
		return d.Users, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org}, func(n map[string]any) string {
		return strField(n, "id")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			active := "active"
			if b, ok := n["active"].(bool); ok && !b {
				active = "disabled"
				if r := strField(n, "disableReason"); r != "" {
					active += " (" + r + ")"
				}
			}
			rows = append(rows, []string{strField(n, "displayName"), strField(n, "name"), strField(n, "email"), active, strField(n, "lastSeen")})
		}
		s.RenderTable(w, []string{"DISPLAY", "NAME", "EMAIL", "STATUS", "LAST SEEN"}, rows, []int{18, 22, 28, 20, 24})
	})
}

type LabelCmd struct {
	List LabelListCmd `cmd:"" aliases:"ls" help:"List issue labels."`
}

type LabelListCmd struct {
	Team            string `name:"team" help:"Filter by team key, name, or UUID."`
	IncludeArchived bool   `name:"include-archived" help:"Include archived labels."`
	Limit           int    `name:"limit" default:"50" help:"Maximum labels to return."`
	All             bool   `name:"all" help:"Fetch all pages."`
}

const labelListQuery = `query ListLabels($first: Int, $after: String, $includeArchived: Boolean, $filter: IssueLabelFilter) {
  organization { id name urlKey }
  issueLabels(first: $first, after: $after, includeArchived: $includeArchived, filter: $filter) {
    nodes {
      id name color description isGroup archivedAt createdAt updatedAt
      parent { id name }
      team { id key name }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`

func (c *LabelListCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, hasFlag(rt.Args, "--limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	filter := map[string]any{}
	if c.Team != "" {
		tid, err := resolveTeamID(rt.InflightCtx, client, c.Team)
		if err != nil {
			return err
		}
		filter["team"] = map[string]any{"id": map[string]any{"eq": tid}}
	}
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		vars := map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived}
		if len(filter) > 0 {
			vars["filter"] = filter
		}
		raw, err := queryExec(ctx, client, labelListQuery, vars)
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta                    `json:"organization"`
			IssueLabels  Connection[map[string]any] `json:"issueLabels"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issueLabels response.", "", err)
		}
		org = d.Organization
		return d.IssueLabels, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org}, func(n map[string]any) string {
		return strField(n, "id")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			scope := nestedStr(n, "team", "key")
			if scope == "" {
				scope = "workspace"
			}
			rows = append(rows, []string{strField(n, "name"), scope, strField(n, "color"), strField(n, "description")})
		}
		s.RenderTable(w, []string{"NAME", "SCOPE", "COLOR", "DESCRIPTION"}, rows, []int{26, 12, 10, 40})
	})
}
