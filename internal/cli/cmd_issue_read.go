package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/schemautil"
	"github.com/jihuanshe/linear/internal/ui"
)

var issueIdentRe = regexp.MustCompile(`^([A-Za-z0-9]+)-(\d+)$`)

const issueBaseFields = `
  id
  identifier
  number
  title
  description
  priority
  priorityLabel
  estimate
  dueDate
  url
  branchName
  createdAt
  updatedAt
  archivedAt
  startedAt
  completedAt
  canceledAt
  trashed
  team { id key name }
  state { id name type color }
  assignee { id name displayName email }
  creator { id name displayName }
  project { id name slugId }
  projectMilestone { id name }
  cycle { id number name }
  parent { id identifier title }
  labels {
    nodes { id name color }
    pageInfo { hasNextPage endCursor }
  }
`

func buildIssueSelection(inc map[string]bool) string {
	var b strings.Builder
	b.WriteString(issueBaseFields)
	if inc["comments"] {
		b.WriteString(`
  comments(first: 50) {
    nodes {
      id body quotedText createdAt updatedAt editedAt resolvedAt url
      parent { id }
      user { id name displayName }
      resolvingUser { id name displayName }
      resolvingComment { id }
    }
    pageInfo { hasNextPage endCursor }
  }`)
	}
	if inc["history"] {
		b.WriteString(`
  history(first: 50, includeArchived: true) {
    nodes {
      id createdAt trashed fromTitle toTitle fromPriority toPriority
      actor { id name displayName }
      fromState { id name type }
      toState { id name type }
      fromAssignee { id name displayName }
      toAssignee { id name displayName }
    }
    pageInfo { hasNextPage endCursor }
  }`)
	}
	if inc["relations"] {
		b.WriteString(`
  relations(first: 50) {
    nodes { id type relatedIssue { id identifier title state { id name type } } }
    pageInfo { hasNextPage endCursor }
  }
  inverseRelations(first: 50) {
    nodes { id type issue { id identifier title state { id name type } } }
    pageInfo { hasNextPage endCursor }
  }`)
	}
	if inc["attachments"] {
		b.WriteString(`
  attachments(first: 50) {
    nodes { id title subtitle url sourceType metadata createdAt updatedAt }
    pageInfo { hasNextPage endCursor }
  }`)
	}
	if inc["documents"] {
		b.WriteString(`
  documents(first: 50) {
    nodes { id slugId title url updatedAt }
    pageInfo { hasNextPage endCursor }
  }`)
	}
	if inc["children"] {
		b.WriteString(`
  children(first: 50) {
    nodes { id identifier title priority state { id name type } }
    pageInfo { hasNextPage endCursor }
  }`)
	}
	return b.String()
}

// hydrateIssueConnections paginates any included sub-connection with hasNextPage=true
// so callers get complete nested lists while preserving `{nodes, pageInfo}`.
func hydrateIssueConnections(ctx context.Context, client *graphql.Client, node map[string]any, inc map[string]bool) error {
	issueID := strField(node, "id")
	if issueID == "" {
		return nil
	}
	type subSpec struct {
		key   string
		query string
	}
	specs := []subSpec{
		{"labels", `query ($id: String!, $after: String) { issue(id: $id) { conn: labels(first: 100, after: $after) { nodes { id name color } pageInfo { hasNextPage endCursor } } } }`},
	}
	if inc["comments"] {
		specs = append(specs, subSpec{"comments", `query ($id: String!, $after: String) { issue(id: $id) { conn: comments(first: 100, after: $after) { nodes { id body quotedText createdAt updatedAt editedAt resolvedAt url parent { id } user { id name displayName } resolvingUser { id name displayName } resolvingComment { id } } pageInfo { hasNextPage endCursor } } } }`})
	}
	if inc["history"] {
		specs = append(specs, subSpec{"history", `query ($id: String!, $after: String) { issue(id: $id) { conn: history(first: 100, after: $after, includeArchived: true) { nodes { id createdAt trashed fromTitle toTitle fromPriority toPriority actor { id name displayName } fromState { id name type } toState { id name type } fromAssignee { id name displayName } toAssignee { id name displayName } } pageInfo { hasNextPage endCursor } } } }`})
	}
	if inc["relations"] {
		specs = append(specs,
			subSpec{"relations", `query ($id: String!, $after: String) { issue(id: $id) { conn: relations(first: 100, after: $after) { nodes { id type relatedIssue { id identifier title state { id name type } } } pageInfo { hasNextPage endCursor } } } }`},
			subSpec{"inverseRelations", `query ($id: String!, $after: String) { issue(id: $id) { conn: inverseRelations(first: 100, after: $after) { nodes { id type issue { id identifier title state { id name type } } } pageInfo { hasNextPage endCursor } } } }`},
		)
	}
	if inc["attachments"] {
		specs = append(specs, subSpec{"attachments", `query ($id: String!, $after: String) { issue(id: $id) { conn: attachments(first: 100, after: $after) { nodes { id title subtitle url sourceType metadata createdAt updatedAt } pageInfo { hasNextPage endCursor } } } }`})
	}
	if inc["documents"] {
		specs = append(specs, subSpec{"documents", `query ($id: String!, $after: String) { issue(id: $id) { conn: documents(first: 100, after: $after) { nodes { id slugId title url updatedAt } pageInfo { hasNextPage endCursor } } } }`})
	}
	if inc["children"] {
		specs = append(specs, subSpec{"children", `query ($id: String!, $after: String) { issue(id: $id) { conn: children(first: 100, after: $after) { nodes { id identifier title priority state { id name type } } pageInfo { hasNextPage endCursor } } } }`})
	}
	for _, sp := range specs {
		conn, _ := node[sp.key].(map[string]any)
		if conn == nil {
			continue
		}
		pi, _ := conn["pageInfo"].(map[string]any)
		if hasNext, _ := pi["hasNextPage"].(bool); !hasNext {
			continue
		}
		cursorStr, _ := pi["endCursor"].(string)
		if cursorStr == "" {
			return clierr.New(clierr.GraphQLError, fmt.Sprintf("issue.%s reported hasNextPage=true with empty endCursor.", sp.key), "")
		}
		existing, _ := conn["nodes"].([]any)
		seen := map[string]struct{}{cursorStr: {}}
		cursor := cursorStr
		for {
			raw, err := queryExec(ctx, client, sp.query, map[string]any{"id": issueID, "after": cursor})
			if err != nil {
				return err
			}
			var data struct {
				Issue *struct {
					Conn struct {
						Nodes    []any          `json:"nodes"`
						PageInfo map[string]any `json:"pageInfo"`
					} `json:"conn"`
				} `json:"issue"`
			}
			if err := raw.DecodeData(&data); err != nil || data.Issue == nil {
				return clierr.New(clierr.GraphQLError, fmt.Sprintf("Invalid issue.%s continuation page.", sp.key), "")
			}
			existing = append(existing, data.Issue.Conn.Nodes...)
			pi = data.Issue.Conn.PageInfo
			if more, _ := pi["hasNextPage"].(bool); !more {
				break
			}
			next, _ := pi["endCursor"].(string)
			if next == "" {
				return clierr.New(clierr.GraphQLError, fmt.Sprintf("issue.%s reported hasNextPage=true with empty endCursor.", sp.key), "")
			}
			if _, dup := seen[next]; dup {
				return clierr.New(clierr.GraphQLError, fmt.Sprintf("issue.%s pagination repeated cursor %q.", sp.key, next), "")
			}
			seen[next] = struct{}{}
			cursor = next
		}
		conn["nodes"] = existing
		conn["pageInfo"] = pi
	}
	return nil
}

// ---------------------------------------------------------------------------
// issue list (filters, --filter offline schema validation, --id/--id-file,
// --url/--url-file, --include/--full, complexity-only split)

type IssueListCmd struct {
	ID              []string `name:"id" sep:"none" help:"Read specific issue ID(s), identifier(s), or URL(s) with reconciliation."`
	IDFile          string   `name:"id-file" help:"Read newline-separated issue IDs from file path or '-' (stdin)."`
	URL             []string `name:"url" sep:"none" help:"Match exact Linear issue or attachment URL(s)."`
	URLFile         string   `name:"url-file" help:"Read newline-separated issue or attachment URLs from file path or '-' (stdin)."`
	Include         string   `name:"include" help:"Comma-separated connections: comments,history,relations,attachments,documents,children,context."`
	Full            bool     `name:"full" help:"Include all optional nested connections."`
	Filter          string   `name:"filter" help:"Raw GraphQL IssueFilter as JSON, @file, or '-' (validated offline)."`
	Team            string   `name:"team" help:"Filter by team key or UUID."`
	AllTeams        bool     `name:"all-teams" help:"Search across all teams (ignore configured team_key)."`
	Project         string   `name:"project" help:"Filter by project UUID, slugId, or name."`
	State           []string `name:"state" help:"Filter by workflow state name (repeatable)."`
	StateType       []string `name:"state-type" help:"Filter by state type: backlog,unstarted,started,completed,canceled,triage."`
	Priority        string   `name:"priority" help:"Filter by priority (0-4 or none|urgent|high|medium|low)."`
	Assignee        string   `name:"assignee" help:"Filter by assignee UUID, email, displayName, name, or 'self'."`
	Unassigned      bool     `name:"unassigned" help:"Only include unassigned issues."`
	Label           []string `name:"label" help:"Filter by label name (repeatable, matches any)."`
	Cycle           string   `name:"cycle" help:"Filter by cycle number, UUID, or 'active'."`
	Milestone       string   `name:"milestone" help:"Filter by milestone name or UUID."`
	UpdatedSince    string   `name:"updated-since" help:"Filter issues updated at or after ISO 8601 timestamp."`
	Sort            string   `name:"sort" help:"Sort order: manual, priority, created, updated, state."`
	IncludeArchived bool     `name:"include-archived" help:"Include archived issues."`
	Limit           int      `name:"limit" default:"50" help:"Maximum items to return (default 50; pass --all for every page)."`
	All             bool     `name:"all" help:"Fetch all matching pages."`
}

func (c *IssueListCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	hasIDFile := hasFlag(rt.Args, "--id-file")
	hasURLFile := hasFlag(rt.Args, "--url-file")
	hasFilter := hasFlag(rt.Args, "--filter")
	hasLimit := hasFlag(rt.Args, "--limit")
	hasPriority := hasFlag(rt.Args, "--priority")

	if hasIDFile && c.IDFile == "-" {
		if err := rt.StdinGuard.Claim("`--id-file -`"); err != nil {
			return err
		}
	}
	if hasURLFile && c.URLFile == "-" {
		if err := rt.StdinGuard.Claim("`--url-file -`"); err != nil {
			return err
		}
	}
	if hasFilter && c.Filter == "-" {
		if err := rt.StdinGuard.Claim("`--filter -`"); err != nil {
			return err
		}
	}
	if c.Assignee != "" && c.Unassigned {
		return clierr.Validation("Cannot combine `--assignee` and `--unassigned`.", "")
	}
	if c.Team != "" && c.AllTeams {
		return clierr.Validation("Cannot combine `--team` and `--all-teams`.", "")
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, hasLimit, c.All)
	if err != nil {
		return err
	}
	inc, err := parseIssueIncludeSet(c.Include, c.Full)
	if err != nil {
		return err
	}

	var priorityVal int
	if hasPriority {
		p, pErr := parsePriority(c.Priority)
		if pErr != nil {
			return pErr
		}
		priorityVal = p
	}

	var rawFilter map[string]any
	if hasFilter {
		f, fErr := readJSONObjectSpec("--filter", c.Filter, rt.StdinGuard)
		if fErr != nil {
			return fErr
		}
		if err := schemautil.ValidateInputObject("IssueFilter", f); err != nil {
			return err
		}
		rawFilter = f
	}

	ids := append([]string(nil), c.ID...)
	if hasIDFile {
		more, err := readLinesSpec("--id-file", c.IDFile, rt.StdinGuard)
		if err != nil {
			return err
		}
		ids = append(ids, more...)
	}
	urls := append([]string(nil), c.URL...)
	if hasURLFile {
		more, err := readLinesSpec("--url-file", c.URLFile, rt.StdinGuard)
		if err != nil {
			return err
		}
		urls = append(urls, more...)
	}
	if len(ids) > 0 && len(urls) > 0 {
		return clierr.Validation("Cannot combine `--id`/`--id-file` with `--url`/`--url-file`.", "")
	}

	isBatchLookup := len(ids) > 0 || hasIDFile || len(urls) > 0 || hasURLFile
	if isBatchLookup {
		if hasFilter || c.Team != "" || c.AllTeams || c.Project != "" || len(c.State) > 0 || len(c.StateType) > 0 ||
			hasPriority || c.Assignee != "" || c.Unassigned || len(c.Label) > 0 || c.Cycle != "" || c.Milestone != "" ||
			c.UpdatedSince != "" || c.Sort != "" || c.IncludeArchived || hasLimit || c.All {
			return clierr.Validation(
				"Cannot combine `--id`/`--id-file`/`--url`/`--url-file` with list filter, sort, or limit flags.",
				"Run direct ID/URL lookup on its own (with optional `--include`/`--full`), or query with filter flags instead.",
			)
		}
		for _, group := range [][]string{ids, urls} {
			for _, raw := range group {
				norm, _ := parseIssueRef(raw)
				if m := issueIdentRe.FindStringSubmatch(norm); m != nil {
					num, err := strconv.Atoi(m[2])
					if err != nil || num <= 0 {
						return clierr.Validation(fmt.Sprintf("Invalid issue identifier %q: issue number must be positive.", raw), "")
					}
				}
			}
		}
		for _, raw := range urls {
			if u, err := url.Parse(strings.TrimSpace(raw)); err != nil || u.Scheme == "" || u.Hostname() == "" {
				return clierr.Validation(fmt.Sprintf("Invalid URL %q.", raw), "Pass an absolute URL including its scheme, for example https://example.com/objects/123.")
			}
		}
	}

	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	cfg, err := rt.loadConfig()
	if err != nil {
		return err
	}

	if len(ids) > 0 || hasIDFile {
		return runIssueBatchByID(rt, client, ids, inc, false)
	}
	if len(urls) > 0 || hasURLFile {
		return runIssueBatchByID(rt, client, urls, inc, true)
	}

	// Build IssueFilter combining sugar flags with optional --filter.
	var andClauses []any
	if rawFilter != nil {
		andClauses = append(andClauses, rawFilter)
	}
	teamRef := c.Team
	if teamRef == "" && !c.AllTeams && rawFilter == nil && cfg.TeamKey != "" {
		teamRef = cfg.TeamKey
	}
	if teamRef != "" {
		if uuidRe.MatchString(teamRef) {
			andClauses = append(andClauses, map[string]any{"team": map[string]any{"id": map[string]any{"eq": teamRef}}})
		} else {
			andClauses = append(andClauses, map[string]any{"team": map[string]any{"key": map[string]any{"eqIgnoreCase": teamRef}}})
		}
	}
	if c.Project != "" {
		if uuidRe.MatchString(c.Project) {
			andClauses = append(andClauses, map[string]any{"project": map[string]any{"id": map[string]any{"eq": c.Project}}})
		} else {
			andClauses = append(andClauses, map[string]any{"project": map[string]any{
				"or": []any{
					map[string]any{"slugId": map[string]any{"eqIgnoreCase": c.Project}},
					map[string]any{"name": map[string]any{"eqIgnoreCase": c.Project}},
				},
			}})
		}
	}
	if len(c.State) > 0 {
		if len(c.State) == 1 {
			andClauses = append(andClauses, map[string]any{"state": map[string]any{"name": map[string]any{"eqIgnoreCase": c.State[0]}}})
		} else {
			ors := make([]any, 0, len(c.State))
			for _, s := range c.State {
				ors = append(ors, map[string]any{"name": map[string]any{"eqIgnoreCase": s}})
			}
			andClauses = append(andClauses, map[string]any{"state": map[string]any{"or": ors}})
		}
	}
	if len(c.StateType) > 0 {
		typesAny := make([]any, 0, len(c.StateType))
		for _, st := range c.StateType {
			typesAny = append(typesAny, strings.ToLower(strings.TrimSpace(st)))
		}
		andClauses = append(andClauses, map[string]any{"state": map[string]any{"type": map[string]any{"in": typesAny}}})
	}
	if hasPriority {
		andClauses = append(andClauses, map[string]any{"priority": map[string]any{"eq": priorityVal}})
	}
	if c.Unassigned {
		andClauses = append(andClauses, map[string]any{"assignee": map[string]any{"null": true}})
	} else if c.Assignee != "" {
		uid, err := resolveUserID(rt.InflightCtx, client, c.Assignee)
		if err != nil {
			return err
		}
		andClauses = append(andClauses, map[string]any{"assignee": map[string]any{"id": map[string]any{"eq": uid}}})
	}
	if len(c.Label) > 0 {
		ors := make([]any, 0, len(c.Label))
		for _, l := range c.Label {
			if uuidRe.MatchString(l) {
				ors = append(ors, map[string]any{"id": map[string]any{"eq": l}})
			} else {
				ors = append(ors, map[string]any{"name": map[string]any{"eqIgnoreCase": l}})
			}
		}
		andClauses = append(andClauses, map[string]any{"labels": map[string]any{"some": map[string]any{"or": ors}}})
	}
	if c.Cycle != "" {
		if strings.EqualFold(c.Cycle, "active") {
			andClauses = append(andClauses, map[string]any{"cycle": map[string]any{"isActive": map[string]any{"eq": true}}})
		} else if uuidRe.MatchString(c.Cycle) {
			andClauses = append(andClauses, map[string]any{"cycle": map[string]any{"id": map[string]any{"eq": c.Cycle}}})
		} else if num, nErr := strconv.Atoi(c.Cycle); nErr == nil {
			andClauses = append(andClauses, map[string]any{"cycle": map[string]any{"number": map[string]any{"eq": num}}})
		} else {
			andClauses = append(andClauses, map[string]any{"cycle": map[string]any{"name": map[string]any{"eqIgnoreCase": c.Cycle}}})
		}
	}
	if c.Milestone != "" {
		if uuidRe.MatchString(c.Milestone) {
			andClauses = append(andClauses, map[string]any{"projectMilestone": map[string]any{"id": map[string]any{"eq": c.Milestone}}})
		} else {
			andClauses = append(andClauses, map[string]any{"projectMilestone": map[string]any{"name": map[string]any{"eqIgnoreCase": c.Milestone}}})
		}
	}
	if c.UpdatedSince != "" {
		andClauses = append(andClauses, map[string]any{"updatedAt": map[string]any{"gte": c.UpdatedSince}})
	}

	var filterArg map[string]any
	if len(andClauses) == 1 {
		filterArg = andClauses[0].(map[string]any)
	} else if len(andClauses) > 1 {
		filterArg = map[string]any{"and": andClauses}
	}

	sortMode := c.Sort
	if sortMode == "" {
		sortMode = cfg.IssueSort
	}
	var orderBy any
	var sortArg any
	switch strings.ToLower(sortMode) {
	case "", "updated":
		orderBy = "updatedAt"
	case "created":
		orderBy = "createdAt"
	case "priority":
		sortArg = []map[string]any{{"priority": map[string]any{"order": "Descending", "nulls": "last"}}}
	case "manual":
		sortArg = []map[string]any{{"manual": map[string]any{"order": "Ascending", "nulls": "last"}}}
	case "state":
		sortArg = []map[string]any{{"workflowState": map[string]any{"order": "Ascending", "nulls": "last"}}}
	default:
		return clierr.Validation(fmt.Sprintf("Invalid `--sort` value %q.", sortMode), "Use one of: manual, priority, created, updated, state.")
	}

	sel := buildIssueSelection(inc)
	query := fmt.Sprintf(`query ListIssues($filter: IssueFilter, $first: Int, $after: String, $includeArchived: Boolean, $orderBy: PaginationOrderBy, $sort: [IssueSortInput!]) {
  issues(filter: $filter, first: $first, after: $after, includeArchived: $includeArchived, orderBy: $orderBy, sort: $sort) {
    nodes { %s }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`, sel)

	pageSize := 50
	if len(inc) > 0 {
		pageSize = 25
	}
	activePageSize := pageSize
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, pageSize, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		curFirst := min(first, activePageSize)
		var raw *graphql.RawResponse
		var err error
		for {
			vars := map[string]any{
				"filter":          filterArg,
				"first":           curFirst,
				"after":           after,
				"includeArchived": c.IncludeArchived,
				"orderBy":         orderBy,
				"sort":            sortArg,
			}
			raw, err = client.Do(ctx, graphql.Request{Query: query, Variables: vars})
			if err != nil {
				return Connection[map[string]any]{}, err
			}
			if isComplexityErrorWithoutData(raw) && curFirst > 1 {
				curFirst = max(1, curFirst/2)
				activePageSize = curFirst
				continue
			}
			break
		}
		if len(raw.Errors) > 0 {
			return Connection[map[string]any]{}, clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			Issues Connection[map[string]any] `json:"issues"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issues response.", "", err)
		}
		return data.Issues, nil
	})
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if err := hydrateIssueConnections(rt.InflightCtx, client, n, inc); err != nil {
			return err
		}
	}
	return emitList(rt, nodes, pi, nil,
		func(n map[string]any) string { return strField(n, "identifier") },
		func(st ui.Style, w io.Writer) { renderIssueTable(st, w, nodes) },
	)
}

func runIssueBatchByID(rt *Runtime, client *graphql.Client, rawInputs []string, inc map[string]bool, strictURLMode bool) error {
	sel := buildIssueSelection(inc)
	foundByUUID := map[string]map[string]any{}
	foundByIdent := map[string]map[string]any{}

	// Verify workspace slug for any Linear issue URL before stripping it.
	hasAnyURL := false
	for _, raw := range rawInputs {
		if _, ws := parseIssueRef(raw); ws != "" {
			hasAnyURL = true
			break
		}
	}
	var activeWS string
	if hasAnyURL {
		ws, err := fetchActiveOrgURLKey(rt.InflightCtx, client)
		if err != nil {
			return err
		}
		activeWS = ws
	}

	// Deduplicate lookup keys while keeping original input list for reconciliation.
	var uuids []string
	var extURLs []string
	byTeamNums := map[string][]int{}
	seenNorm := map[string]bool{}
	seenExtURL := map[string]bool{}
	normInputs := make([]string, len(rawInputs))
	foreignURL := make([]bool, len(rawInputs))
	isExtURL := make([]bool, len(rawInputs))
	for i, raw := range rawInputs {
		norm, urlWS := parseIssueRef(raw)
		if strictURLMode && urlWS == "" {
			// External (non-Linear-issue) URL: query via exact attachment URL match.
			trimmed := strings.TrimSpace(raw)
			isExtURL[i] = true
			normInputs[i] = trimmed
			if trimmed != "" && !seenExtURL[trimmed] {
				seenExtURL[trimmed] = true
				extURLs = append(extURLs, trimmed)
			}
			continue
		}
		if urlWS != "" && activeWS != "" && !strings.EqualFold(urlWS, activeWS) {
			if !strictURLMode {
				return checkWorkspaceURLMatch(raw, urlWS, activeWS)
			}
			foreignURL[i] = true
			normInputs[i] = strings.TrimSpace(raw)
			continue
		}
		normInputs[i] = norm
		key := strings.ToLower(norm)
		if seenNorm[key] {
			continue
		}
		seenNorm[key] = true
		if uuidRe.MatchString(norm) {
			uuids = append(uuids, norm)
		} else if m := issueIdentRe.FindStringSubmatch(norm); m != nil {
			num, err := strconv.Atoi(m[2])
			if err != nil || num <= 0 {
				return clierr.Validation(fmt.Sprintf("Invalid issue identifier %q: issue number must be positive.", raw), "")
			}
			tk := strings.ToUpper(m[1])
			byTeamNums[tk] = append(byTeamNums[tk], num)
		}
	}

	recordNode := func(n map[string]any) {
		id := strField(n, "id")
		ident := strField(n, "identifier")
		if id != "" {
			foundByUUID[strings.ToLower(id)] = n
		}
		if ident != "" {
			foundByIdent[strings.ToLower(ident)] = n
		}
	}

	// Complexity-splitting batch query helper (NEVER splits on HTTP 429 or partial data).
	// Tightens `first` to the current batch size (and shrinks further if a single
	// chunk still triggers query-complexity rejection).
	var queryFilterChunk func(items []any, pageSize int, buildFilter func([]any) map[string]any) error
	queryFilterChunk = func(items []any, pageSize int, buildFilter func([]any) map[string]any) error {
		if len(items) == 0 {
			return nil
		}
		if pageSize <= 0 {
			pageSize = 1
		}
		if pageSize > len(items) {
			pageSize = len(items)
		}
		q := fmt.Sprintf(`query BatchIssues($filter: IssueFilter, $first: Int, $after: String) {
  issues(filter: $filter, first: $first, after: $after, includeArchived: true) {
    nodes { %s }
    pageInfo { hasNextPage endCursor }
  }
}`, sel)
		var cursor *string
		seenCursors := map[string]struct{}{}
		for {
			raw, err := client.Do(rt.InflightCtx, graphql.Request{
				Query: q,
				Variables: map[string]any{
					"filter": buildFilter(items),
					"first":  pageSize,
					"after":  cursor,
				},
			})
			if err != nil {
				return err
			}
			if isComplexityErrorWithoutData(raw) {
				if len(items) > 1 {
					mid := len(items) / 2
					if err := queryFilterChunk(items[:mid], min(pageSize, mid), buildFilter); err != nil {
						return err
					}
					return queryFilterChunk(items[mid:], min(pageSize, len(items)-mid), buildFilter)
				}
				if pageSize > 1 {
					return queryFilterChunk(items, max(1, pageSize/2), buildFilter)
				}
			}
			if len(raw.Errors) > 0 {
				return clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
			}
			var data struct {
				Issues Connection[map[string]any] `json:"issues"`
			}
			if err := raw.DecodeData(&data); err != nil {
				return clierr.Wrap(clierr.GraphQLError, "Invalid batch issues response.", "", err)
			}
			for _, n := range data.Issues.Nodes {
				recordNode(n)
			}
			if !data.Issues.PageInfo.HasNextPage {
				break
			}
			if data.Issues.PageInfo.EndCursor == nil || *data.Issues.PageInfo.EndCursor == "" {
				return clierr.New(clierr.GraphQLError, "Batch issues reported hasNextPage=true with empty endCursor.", "")
			}
			c := *data.Issues.PageInfo.EndCursor
			if _, dup := seenCursors[c]; dup {
				return clierr.New(clierr.GraphQLError, fmt.Sprintf("Batch issues pagination repeated cursor %q.", c), "")
			}
			seenCursors[c] = struct{}{}
			cursor = &c
		}
		return nil
	}

	// 1. Batch UUIDs.
	for start := 0; start < len(uuids); start += 100 {
		end := min(start+100, len(uuids))
		items := make([]any, end-start)
		for i, id := range uuids[start:end] {
			items[i] = id
		}
		if err := queryFilterChunk(items, len(items), func(sub []any) map[string]any {
			return map[string]any{"id": map[string]any{"in": sub}}
		}); err != nil {
			return err
		}
	}

	// 2. Batch TEAM-NUM identifiers grouped by team key.
	for teamKey, nums := range byTeamNums {
		for start := 0; start < len(nums); start += 100 {
			end := min(start+100, len(nums))
			items := make([]any, end-start)
			for i, n := range nums[start:end] {
				items[i] = n
			}
			tk := teamKey
			if err := queryFilterChunk(items, len(items), func(sub []any) map[string]any {
				return map[string]any{
					"team":   map[string]any{"key": map[string]any{"eqIgnoreCase": tk}},
					"number": map[string]any{"in": sub},
				}
			}); err != nil {
				return err
			}
		}
	}

	// 2b. External attachment URL exact lookup via IssueFilter.attachments.some.url.eq.
	foundByExtURL := map[string][]map[string]any{}
	if len(extURLs) > 0 {
		extQuery := fmt.Sprintf(`query BatchIssuesByAttachmentURL($filter: IssueFilter, $first: Int, $after: String) {
  issues(filter: $filter, first: $first, after: $after, includeArchived: true) {
    nodes { %s }
    pageInfo { hasNextPage endCursor }
  }
}`, sel)
		for _, targetURL := range extURLs {
			var cursor *string
			seenCursors := map[string]struct{}{}
			curFirst := 50
			for {
				raw, err := client.Do(rt.InflightCtx, graphql.Request{
					Query: extQuery,
					Variables: map[string]any{
						"filter": map[string]any{
							"attachments": map[string]any{
								"some": map[string]any{
									"url": map[string]any{"eq": targetURL},
								},
							},
						},
						"first": curFirst,
						"after": cursor,
					},
				})
				if err != nil {
					return err
				}
				if isComplexityErrorWithoutData(raw) && curFirst > 1 {
					curFirst = max(1, curFirst/2)
					continue
				}
				if len(raw.Errors) > 0 {
					return clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
				}
				var data struct {
					Issues struct {
						Nodes    []map[string]any `json:"nodes"`
						PageInfo struct {
							HasNextPage bool    `json:"hasNextPage"`
							EndCursor   *string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"issues"`
				}
				if err := raw.DecodeData(&data); err != nil {
					return clierr.Wrap(clierr.GraphQLError, "Invalid attachment URL lookup response.", "", err)
				}
				for _, n := range data.Issues.Nodes {
					recordNode(n)
					foundByExtURL[targetURL] = append(foundByExtURL[targetURL], n)
				}
				next, more, cErr := nextCursorStrict(data.Issues.PageInfo.HasNextPage, data.Issues.PageInfo.EndCursor, seenCursors, "issues(attachmentURL)")
				if cErr != nil {
					return cErr
				}
				if !more {
					break
				}
				cursor = next
			}
		}
	}

	// 3. Fallback single/moved-identifier resolution (handles previousIdentifiers).
	foundByRaw := map[string]map[string]any{}
	seenLeft := map[string]bool{}
	for i, norm := range normInputs {
		if foreignURL[i] || isExtURL[i] {
			continue
		}
		lk := strings.ToLower(norm)
		if _, ok := foundByUUID[lk]; ok {
			continue
		}
		if _, ok := foundByIdent[lk]; ok {
			continue
		}
		if seenLeft[lk] {
			continue
		}
		seenLeft[lk] = true
		q := fmt.Sprintf(`query LookupSingleIssue($id: String!) { issue(id: $id) { %s } }`, sel)
		raw, err := client.Do(rt.InflightCtx, graphql.Request{
			Query:     q,
			Variables: map[string]any{"id": norm},
		})
		if err != nil {
			return err
		}
		if len(raw.Errors) > 0 {
			code := graphql.ClassifyErrors(raw)
			if code == clierr.NotFoundError {
				continue
			}
			return clierr.New(code, raw.Errors[0].Message, "")
		}
		var data struct {
			Issue map[string]any `json:"issue"`
		}
		if err := raw.DecodeData(&data); err == nil && data.Issue != nil {
			recordNode(data.Issue)
			foundByRaw[lk] = data.Issue
		}
	}

	// 4. Build ordered deduplicated nodes, resolutions, and reconciliation.
	nodes := make([]map[string]any, 0, len(rawInputs))
	emittedUUID := map[string]bool{}
	resolutions := make([]map[string]any, 0, len(rawInputs))
	notFound := 0
	duplicates := 0

	for i, orig := range rawInputs {
		if foreignURL[i] {
			notFound++
			resolutions = append(resolutions, map[string]any{
				"input":  orig,
				"status": "not_found",
			})
			continue
		}
		if isExtURL[i] {
			matched := foundByExtURL[normInputs[i]]
			if len(matched) == 0 {
				notFound++
				resolutions = append(resolutions, map[string]any{
					"input":  orig,
					"status": "not_found",
				})
				continue
			}
			for _, node := range matched {
				uid := strField(node, "id")
				ident := strField(node, "identifier")
				res := map[string]any{
					"input":      orig,
					"status":     "found",
					"id":         uid,
					"identifier": ident,
				}
				if emittedUUID[uid] {
					duplicates++
					res["aliasOf"] = ident
				} else {
					emittedUUID[uid] = true
					if err := hydrateIssueConnections(rt.InflightCtx, client, node, inc); err != nil {
						return err
					}
					nodes = append(nodes, node)
				}
				resolutions = append(resolutions, res)
			}
			continue
		}
		lk := strings.ToLower(normInputs[i])
		node := foundByUUID[lk]
		if node == nil {
			node = foundByIdent[lk]
		}
		if node == nil {
			node = foundByRaw[lk]
		}
		if node == nil {
			notFound++
			resolutions = append(resolutions, map[string]any{
				"input":  orig,
				"status": "not_found",
			})
			continue
		}
		uid := strField(node, "id")
		ident := strField(node, "identifier")
		res := map[string]any{
			"input":      orig,
			"status":     "found",
			"id":         uid,
			"identifier": ident,
		}
		if emittedUUID[uid] {
			duplicates++
			res["aliasOf"] = ident
		} else {
			emittedUUID[uid] = true
			if !strings.EqualFold(normInputs[i], ident) && !strings.EqualFold(normInputs[i], uid) {
				res["aliasOf"] = ident
			}
			if err := hydrateIssueConnections(rt.InflightCtx, client, node, inc); err != nil {
				return err
			}
			nodes = append(nodes, node)
		}
		resolutions = append(resolutions, res)
	}

	var startC, endC *string
	if len(nodes) > 0 {
		s := strField(nodes[0], "id")
		e := strField(nodes[len(nodes)-1], "id")
		startC = &s
		endC = &e
	}
	pi := PageInfo{
		HasNextPage:     false,
		HasPreviousPage: false,
		StartCursor:     startC,
		EndCursor:       endC,
	}
	recon := map[string]any{
		"requested":   len(rawInputs),
		"uniqueFound": len(nodes),
		"notFound":    notFound,
		"duplicates":  duplicates,
	}

	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"nodes":          nodes,
			"pageInfo":       pi,
			"resolutions":    resolutions,
			"reconciliation": recon,
		}, rt.outputOptions(false))
	}
	return emitList(rt, nodes, pi, nil,
		func(n map[string]any) string { return strField(n, "identifier") },
		func(st ui.Style, w io.Writer) { renderIssueTable(st, w, nodes) },
	)
}

func renderIssueTable(st ui.Style, w io.Writer, nodes []map[string]any) {
	rows := make([][]string, 0, len(nodes))
	for _, n := range nodes {
		ident := strField(n, "identifier")
		if u := strField(n, "url"); u != "" {
			ident = st.Link(u, ident)
		}
		stateLabel := st.StatusBadge(nestedStr(n, "state", "type"), nestedStr(n, "state", "name"))
		prio := strField(n, "priorityLabel")
		if prio == "" {
			prio = fmt.Sprintf("%v", n["priority"])
		}
		assignee := nestedStr(n, "assignee", "displayName")
		if assignee == "" {
			assignee = "-"
		}
		rows = append(rows, []string{ident, stateLabel, prio, assignee, strField(n, "title")})
	}
	st.RenderTable(w, []string{"ID", "STATE", "PRIORITY", "ASSIGNEE", "TITLE"}, rows, []int{0, 20, 12, 18, 80})
}

// ---------------------------------------------------------------------------
// issue search (cross-team by default; classifies search rate-limit text)

type IssueSearchCmd struct {
	Query           string `arg:"" help:"Full-text search query (cross-team by default)."`
	Team            string `name:"team" help:"Optional team key or UUID to scope search."`
	IncludeArchived bool   `name:"include-archived" help:"Include archived issues."`
	IncludeComments bool   `name:"search-comments" help:"Also search comment bodies."`
	Limit           int    `name:"limit" default:"50" help:"Maximum results to return."`
	All             bool   `name:"all" help:"Fetch all result pages."`
}

const issueSearchQuery = `query SearchIssues($term: String!, $filter: IssueFilter, $includeArchived: Boolean, $includeComments: Boolean, $first: Int, $after: String) {
  searchIssues(term: $term, filter: $filter, includeArchived: $includeArchived, includeComments: $includeComments, first: $first, after: $after) {
    nodes {
      id identifier title priority priorityLabel url updatedAt archivedAt
      team { id key name }
      state { id name type }
      assignee { id name displayName }
      project { id name slugId }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`

func (c *IssueSearchCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	if strings.TrimSpace(c.Query) == "" {
		return clierr.Validation("Search query must not be empty.", "")
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, hasFlag(rt.Args, "--limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	var filter map[string]any
	if c.Team != "" {
		id, err := resolveTeamID(rt.InflightCtx, client, c.Team)
		if err != nil {
			return err
		}
		// Linear's `searchIssues.teamId` only boosts ranking; use `filter` to strictly restrict team results.
		filter = map[string]any{"team": map[string]any{"id": map[string]any{"eq": id}}}
	}
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		vars := map[string]any{
			"term":            c.Query,
			"includeArchived": c.IncludeArchived,
			"includeComments": c.IncludeComments,
			"first":           first,
			"after":           after,
		}
		if filter != nil {
			vars["filter"] = filter
		}
		raw, err := queryExec(ctx, client, issueSearchQuery, vars)
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var data struct {
			SearchIssues Connection[map[string]any] `json:"searchIssues"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid searchIssues response.", "", err)
		}
		return data.SearchIssues, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, nil,
		func(n map[string]any) string { return strField(n, "identifier") },
		func(st ui.Style, w io.Writer) { renderIssueTable(st, w, nodes) },
	)
}

// ---------------------------------------------------------------------------
// issue history

type IssueHistoryCmd struct {
	ID    string `arg:"" help:"Issue UUID, identifier, or URL."`
	Limit int    `name:"limit" default:"50" help:"Maximum history entries to return."`
	All   bool   `name:"all" help:"Fetch all history pages."`
}

const issueHistoryQuery = `query IssueHistory($id: String!, $first: Int, $after: String) {
  issue(id: $id) {
    id
    identifier
    history(first: $first, after: $after, includeArchived: true) {
      nodes {
        id createdAt updatedAt trashed archived autoArchived autoClosed updatedDescription
        fromTitle toTitle fromPriority toPriority fromDueDate toDueDate fromEstimate toEstimate
        addedLabelIds removedLabelIds
        actor { id name displayName }
        botActor { id name }
        fromState { id name type }
        toState { id name type }
        fromAssignee { id name displayName }
        toAssignee { id name displayName }
        fromProject { id name }
        toProject { id name }
        fromProjectMilestone { id name }
        toProjectMilestone { id name }
        fromCycle { id number name }
        toCycle { id number name }
        fromParent { id identifier }
        toParent { id identifier }
        fromTeam { id key }
        toTeam { id key }
        attachment { id title url }
        relationChanges { identifier type }
      }
      pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
    }
  }
}`

func (c *IssueHistoryCmd) Run(rt *Runtime) error {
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
	ref, urlWS := parseIssueRef(c.ID)
	if urlWS != "" {
		activeWS, err := fetchActiveOrgURLKey(rt.InflightCtx, client)
		if err != nil {
			return err
		}
		if err := checkWorkspaceURLMatch(c.ID, urlWS, activeWS); err != nil {
			return err
		}
	}
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, issueHistoryQuery, map[string]any{
			"id": ref, "first": first, "after": after,
		})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var data struct {
			Issue *struct {
				History Connection[map[string]any] `json:"history"`
			} `json:"issue"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issue history response.", "", err)
		}
		if data.Issue == nil {
			return Connection[map[string]any]{}, clierr.NotFound(fmt.Sprintf("Issue %q not found.", c.ID), "")
		}
		return data.Issue.History, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, nil,
		func(n map[string]any) string { return strField(n, "id") },
		func(st ui.Style, w io.Writer) {
			rows := make([][]string, 0, len(nodes))
			for _, n := range nodes {
				actor := nestedStr(n, "actor", "displayName")
				if actor == "" {
					actor = "system"
				}
				summary := summarizeHistory(n)
				rows = append(rows, []string{strField(n, "createdAt"), actor, summary})
			}
			st.RenderTable(w, []string{"TIME", "ACTOR", "CHANGE"}, rows, []int{24, 18, 70})
		},
	)
}

func summarizeHistory(n map[string]any) string {
	var parts []string
	if t, _ := n["trashed"].(bool); t {
		parts = append(parts, "trashed")
	}
	if s := nestedStr(n, "toState", "name"); s != "" {
		parts = append(parts, fmt.Sprintf("state: %s -> %s", nestedStr(n, "fromState", "name"), s))
	}
	if t := strField(n, "toTitle"); t != "" {
		parts = append(parts, fmt.Sprintf("title -> %s", t))
	}
	if n["toPriority"] != nil {
		parts = append(parts, fmt.Sprintf("priority: %v -> %v", n["fromPriority"], n["toPriority"]))
	}
	if a := nestedStr(n, "toAssignee", "displayName"); a != "" {
		parts = append(parts, fmt.Sprintf("assignee -> %s", a))
	}
	if len(parts) == 0 {
		return "updated"
	}
	return strings.Join(parts, "; ")
}
