package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/schemautil"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

var issueIdentRe = regexp.MustCompile(`^([A-Za-z0-9]+)-(\d+)$`)

const issueScalarFields = `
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
  delegate { id name displayName email app }
  creator { id name displayName }
  project { id name slugId }
  projectMilestone { id name }
  cycle { id number name }
  parent { id identifier title }
`

// issueConnection is a nested Issue list. Its first page is read inline with the issue and later pages by
// hydrateIssueConnections; both build the selection here, so the two reads always return the same fields.
type issueConnection struct {
	include string // --include name; empty means always read
	field   string
	args    string // extra connection arguments
	nodes   string
}

var issueConnections = []issueConnection{
	{"", "labels", "", `id name color`},
	{"comments", "comments", "", `id body quotedText createdAt updatedAt editedAt resolvedAt url
      parent { id }
      user { id name displayName email }
      externalUser { id name displayName email }
      botActor { id name type subType userDisplayName }
      resolvingUser { id name displayName }
      resolvingComment { id }`},
	{"history", "history", "includeArchived: true", `id createdAt updatedAt trashed archived autoArchived autoClosed updatedDescription
      fromTitle toTitle fromPriority toPriority fromDueDate toDueDate fromEstimate toEstimate
      addedLabelIds removedLabelIds
      actor { id name displayName email }
      botActor { id name type subType userDisplayName }
      fromState { id name type }
      toState { id name type }
      fromAssignee { id name displayName }
      toAssignee { id name displayName }
      fromDelegate { id name displayName }
      toDelegate { id name displayName }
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
      relationChanges { identifier type }`},
	{"relations", "relations", "", `id type relatedIssue { id identifier title state { id name type } }`},
	{"relations", "inverseRelations", "", `id type issue { id identifier title state { id name type } }`},
	{"attachments", "attachments", "", `id title subtitle url sourceType metadata createdAt updatedAt`},
	{"documents", "documents", "", `id slugId title url updatedAt`},
	{"children", "children", "", `id identifier title priority state { id name type }`},
}

func (c issueConnection) wanted(inc map[string]bool) bool { return c.include == "" || inc[c.include] }

// selection renders the connection with `first` items after `after` (a GraphQL value or variable, or empty).
func (c issueConnection) selection(first int, after string) string {
	args := fmt.Sprintf("first: %d", first)
	if after != "" {
		args += ", after: " + after
	}
	if c.args != "" {
		args += ", " + c.args
	}
	return fmt.Sprintf(`
  %s(%s) {
    nodes {
      %s
    }
    pageInfo { hasNextPage endCursor }
  }`, c.field, args, c.nodes)
}

// continuationQuery reads one later page of the connection for the issue in `$id`.
func (c issueConnection) continuationQuery() string {
	return fmt.Sprintf(`query ($id: String!, $after: String) { issue(id: $id) { %s } }`, strings.TrimSpace(c.selection(100, "$after")))
}

func buildIssueSelection(inc map[string]bool) string {
	var b strings.Builder
	b.WriteString(issueScalarFields)
	for _, c := range issueConnections {
		if c.wanted(inc) {
			b.WriteString(c.selection(50, ""))
		}
	}
	return b.String()
}

// hydrateIssueConnections paginates any included sub-connection with hasNextPage=true
// so callers get complete nested lists while preserving `{nodes, pageInfo}`.
func hydrateIssueConnections(ctx context.Context, client *graphql.Client, issueID string, node map[string]any, inc map[string]bool) error {
	if issueID == "" {
		return nil
	}
	for _, c := range issueConnections {
		if !c.wanted(inc) {
			continue
		}
		if err := paginateSubConnection(ctx, client, "issue", issueID, c.field, c.continuationQuery(), node); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// issue list (filters, --filter offline schema validation, --id/--id-file,
// --url/--url-file, --include/--full, complexity-only split)

type IssueListCmd struct {
	ID              []string `name:"id" sep:"none" help:"Read specific issue ID, identifier, or URL with reconciliation (repeatable)."`
	IDFile          string   `name:"id-file" help:"Read newline-separated issue IDs from file path or '-' (stdin)."`
	URL             []string `name:"url" sep:"none" help:"Match exact Linear issue or attachment URL (repeatable)."`
	URLFile         string   `name:"url-file" help:"Read newline-separated issue or attachment URLs from file path or '-' (stdin)."`
	Include         string   `name:"include" help:"Comma-separated connections: comments,history,relations (JSON: relations + inverseRelations),attachments,documents,children, or preset context (all except documents)."`
	Full            bool     `name:"full" help:"Include all optional nested connections."`
	Filter          string   `name:"filter" help:"Raw GraphQL IssueFilter as JSON, @file, or '-' (validated offline)."`
	Team            string   `name:"team" help:"Filter by team key, name, or UUID."`
	AllTeams        bool     `name:"all-teams" help:"Search across all teams (ignore configured team_key)."`
	Project         string   `name:"project" help:"Filter by project UUID, slugId, or name."`
	State           []string `name:"state" help:"Filter by workflow state name or UUID (repeatable)."`
	StateType       []string `name:"state-type" help:"Filter by state type: triage, backlog, unstarted, started, completed, canceled, duplicate."`
	Priority        string   `name:"priority" short:"p" help:"Filter by priority (0-4 or none|urgent|high|medium|low)."`
	Assignee        string   `name:"assignee" help:"Filter by assignee UUID, email, displayName, name, or 'self'."`
	Delegate        string   `name:"delegate" help:"Filter by delegated agent UUID, displayName, name, or email (app user)."`
	Unassigned      bool     `name:"unassigned" help:"Only include unassigned issues."`
	Label           []string `name:"label" help:"Filter by label name or UUID (repeatable, matches any)."`
	Cycle           string   `name:"cycle" help:"Filter by cycle number, name, UUID, or 'active'."`
	Milestone       string   `name:"milestone" help:"Filter by milestone name or UUID."`
	UpdatedSince    string   `name:"updated-since" help:"Filter issues updated at or after ISO 8601 date or timestamp (YYYY-MM-DD or RFC 3339, e.g. 2026-01-01T00:00:00Z)."`
	Sort            string   `name:"sort" help:"Sort order: manual, priority, created, updated, state."`
	IncludeArchived bool     `name:"include-archived" help:"Include archived issues."`
	Limit           int      `name:"limit" default:"50" help:"Maximum items to return (default 50; pass --all for every page)."`
	All             bool     `name:"all" help:"Fetch all matching pages."`
}

func (c *IssueListCmd) Run(rt *Runtime) error {
	hasIDFile := rt.flagSet("id-file")
	hasURLFile := rt.flagSet("url-file")
	hasFilter := rt.flagSet("filter")
	hasLimit := rt.flagSet("limit")
	hasPriority := rt.flagSet("priority")
	hasUpdatedSince := rt.flagSet("updated-since")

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
			hasPriority || c.Assignee != "" || c.Delegate != "" || c.Unassigned || len(c.Label) > 0 || c.Cycle != "" || c.Milestone != "" ||
			hasUpdatedSince || c.Sort != "" || c.IncludeArchived || hasLimit || c.All {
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

	var stateTypes []any
	if rt.flagSet("state-type") && len(c.StateType) == 0 {
		return clierr.Validation("`--state-type` cannot be empty.", fmt.Sprintf("Use one of: %s.", strings.Join(validStateTypes, ", ")))
	}
	if len(c.StateType) > 0 {
		parsed, err := parseStateTypes(c.StateType)
		if err != nil {
			return err
		}
		stateTypes = parsed
	}
	if rt.flagSet("state") && len(c.State) == 0 {
		return clierr.Validation("`--state` cannot be empty.", "Pass a workflow state name or UUID.")
	}
	for _, s := range c.State {
		if strings.TrimSpace(s) == "" {
			return clierr.Validation("`--state` cannot be empty.", "Pass a workflow state name or UUID.")
		}
	}
	if rt.flagSet("label") && len(c.Label) == 0 {
		return clierr.Validation("`--label` cannot be empty.", "Pass a label name or UUID.")
	}
	for _, l := range c.Label {
		if strings.TrimSpace(l) == "" {
			return clierr.Validation("`--label` cannot be empty.", "Pass a label name or UUID.")
		}
	}
	if rt.flagSet("delegate") && strings.TrimSpace(c.Delegate) == "" {
		return clierr.Validation("`--delegate` cannot be empty.", "Pass an agent UUID, displayName, name, or email.")
	}
	if hasUpdatedSince {
		if err := validateUpdatedSince(c.UpdatedSince); err != nil {
			return err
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
	var teamID string
	if teamRef != "" {
		tid, err := resolveTeamID(rt.InflightCtx, client, teamRef)
		if err != nil {
			return err
		}
		teamID = tid
		andClauses = append(andClauses, map[string]any{"team": map[string]any{"id": map[string]any{"eq": tid}}})
	}
	if c.Project != "" {
		pid, err := resolveProjectID(rt.InflightCtx, client, c.Project)
		if err != nil {
			return err
		}
		andClauses = append(andClauses, map[string]any{"project": map[string]any{"id": map[string]any{"eq": pid}}})
	}
	if len(c.State) > 0 {
		sids, err := resolveStateFilterIDs(rt.InflightCtx, client, teamID, c.State)
		if err != nil {
			return err
		}
		if len(sids) == 1 {
			andClauses = append(andClauses, map[string]any{"state": map[string]any{"id": map[string]any{"eq": sids[0]}}})
		} else {
			idsAny := make([]any, len(sids))
			for i, id := range sids {
				idsAny[i] = id
			}
			andClauses = append(andClauses, map[string]any{"state": map[string]any{"id": map[string]any{"in": idsAny}}})
		}
	}
	if len(stateTypes) > 0 {
		andClauses = append(andClauses, map[string]any{"state": map[string]any{"type": map[string]any{"in": stateTypes}}})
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
	if c.Delegate != "" {
		did, err := resolveDelegateID(rt.InflightCtx, client, c.Delegate, false)
		if err != nil {
			return err
		}
		andClauses = append(andClauses, map[string]any{"delegate": map[string]any{"id": map[string]any{"eq": did}}})
	}
	if len(c.Label) > 0 {
		lids, err := resolveLabelFilterIDs(rt.InflightCtx, client, teamID, c.Label)
		if err != nil {
			return err
		}
		if len(lids) == 1 {
			andClauses = append(andClauses, map[string]any{"labels": map[string]any{"some": map[string]any{"id": map[string]any{"eq": lids[0]}}}})
		} else {
			idsAny := make([]any, len(lids))
			for i, id := range lids {
				idsAny[i] = id
			}
			andClauses = append(andClauses, map[string]any{"labels": map[string]any{"some": map[string]any{"id": map[string]any{"in": idsAny}}}})
		}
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
	if hasUpdatedSince {
		andClauses = append(andClauses, map[string]any{"updatedAt": map[string]any{"gte": strings.TrimSpace(c.UpdatedSince)}})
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
  organization { id name urlKey }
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
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, pageSize, func(ctx context.Context, after *string, first int) (Connection[passNode[issueRow]], error) {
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
				return Connection[passNode[issueRow]]{}, err
			}
			if isComplexityErrorWithoutData(raw) && curFirst > 1 {
				curFirst = max(1, curFirst/2)
				activePageSize = curFirst
				continue
			}
			break
		}
		if len(raw.Errors) > 0 {
			return Connection[passNode[issueRow]]{}, clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			Organization orgMeta                        `json:"organization"`
			Issues       Connection[passNode[issueRow]] `json:"issues"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[passNode[issueRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issues response.", "", err)
		}
		if data.Organization.ID != "" {
			org = data.Organization
		}
		return data.Issues, nil
	})
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if err := hydrateIssueConnections(rt.InflightCtx, client, n.View.ID, n.Raw, inc); err != nil {
			return err
		}
	}
	var meta *listMeta
	if org.ID != "" {
		meta = &listMeta{Organization: org}
	}
	return emitList(rt, nodes, pi, meta,
		func(n passNode[issueRow]) string { return n.View.Identifier },
		func(st ui.Style, w io.Writer) { renderIssueTable(st, w, nodes) },
	)
}

func runIssueBatchByID(rt *Runtime, client *graphql.Client, rawInputs []string, inc map[string]bool, strictURLMode bool) error {
	sel := buildIssueSelection(inc)
	foundByUUID := map[string]passNode[issueRow]{}
	foundByIdent := map[string]passNode[issueRow]{}

	// Verify workspace slug for any Linear issue URL before stripping it.
	hasAnyURL := false
	for _, raw := range rawInputs {
		if _, ws := parseIssueRef(raw); ws != "" {
			hasAnyURL = true
			break
		}
	}
	var batchOrg orgMeta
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
			return checkWorkspaceURLMatch(raw, urlWS, activeWS)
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

	recordNode := func(n passNode[issueRow]) {
		id := n.View.ID
		ident := n.View.Identifier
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
  organization { id name urlKey }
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
				Organization orgMeta                        `json:"organization"`
				Issues       Connection[passNode[issueRow]] `json:"issues"`
			}
			if err := raw.DecodeData(&data); err != nil {
				return clierr.Wrap(clierr.GraphQLError, "Invalid batch issues response.", "", err)
			}
			if data.Organization.ID != "" {
				batchOrg = data.Organization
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
	foundByExtURL := map[string][]passNode[issueRow]{}
	if len(extURLs) > 0 {
		extQuery := fmt.Sprintf(`query BatchIssuesByAttachmentURL($filter: IssueFilter, $first: Int, $after: String) {
  organization { id name urlKey }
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
					Organization orgMeta `json:"organization"`
					Issues       struct {
						Nodes    []passNode[issueRow] `json:"nodes"`
						PageInfo struct {
							HasNextPage bool    `json:"hasNextPage"`
							EndCursor   *string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"issues"`
				}
				if err := raw.DecodeData(&data); err != nil {
					return clierr.Wrap(clierr.GraphQLError, "Invalid attachment URL lookup response.", "", err)
				}
				if data.Organization.ID != "" {
					batchOrg = data.Organization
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
	foundByRaw := map[string]passNode[issueRow]{}
	seenLeft := map[string]bool{}
	for i, norm := range normInputs {
		if isExtURL[i] {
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
		q := fmt.Sprintf(`query LookupSingleIssue($id: String!) { organization { id name urlKey } issue(id: $id) { %s } }`, sel)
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
			Organization orgMeta            `json:"organization"`
			Issue        passNode[issueRow] `json:"issue"`
		}
		if err := raw.DecodeData(&data); err == nil {
			if data.Organization.ID != "" {
				batchOrg = data.Organization
			}
			if data.Issue.Raw != nil {
				recordNode(data.Issue)
				foundByRaw[lk] = data.Issue
			}
		}
	}

	// 4. Build ordered deduplicated nodes, resolutions, and reconciliation.
	nodes := make([]passNode[issueRow], 0, len(rawInputs))
	emittedUUID := map[string]bool{}
	resolutions := make([]issueResolution, 0, len(rawInputs))
	notFound := 0
	duplicates := 0

	for i, orig := range rawInputs {
		if isExtURL[i] {
			matched := foundByExtURL[normInputs[i]]
			if len(matched) == 0 {
				notFound++
				resolutions = append(resolutions, issueResolution{Input: orig, Status: "not_found"})
				continue
			}
			for _, node := range matched {
				uid := node.View.ID
				ident := node.View.Identifier
				res := issueResolution{Input: orig, Status: "found", ID: uid, Identifier: ident}
				if emittedUUID[uid] {
					duplicates++
					res.AliasOf = ident
				} else {
					emittedUUID[uid] = true
					if err := hydrateIssueConnections(rt.InflightCtx, client, uid, node.Raw, inc); err != nil {
						return err
					}
					nodes = append(nodes, node)
				}
				resolutions = append(resolutions, res)
			}
			continue
		}
		lk := strings.ToLower(normInputs[i])
		node, ok := foundByUUID[lk]
		if !ok {
			node, ok = foundByIdent[lk]
		}
		if !ok {
			node, ok = foundByRaw[lk]
		}
		if !ok {
			notFound++
			resolutions = append(resolutions, issueResolution{Input: orig, Status: "not_found"})
			continue
		}
		uid := node.View.ID
		ident := node.View.Identifier
		res := issueResolution{Input: orig, Status: "found", ID: uid, Identifier: ident}
		if !strings.EqualFold(normInputs[i], ident) && !strings.EqualFold(normInputs[i], uid) {
			res.AliasOf = ident
		}
		if emittedUUID[uid] {
			duplicates++
		} else {
			emittedUUID[uid] = true
			if err := hydrateIssueConnections(rt.InflightCtx, client, uid, node.Raw, inc); err != nil {
				return err
			}
			nodes = append(nodes, node)
		}
		resolutions = append(resolutions, res)
	}

	pi := PageInfo{
		HasNextPage:     false,
		HasPreviousPage: false,
	}
	var batchMeta *listMeta
	if batchOrg.ID != "" {
		batchMeta = &listMeta{Organization: batchOrg}
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, issueBatch{
			Nodes:       nodes,
			PageInfo:    pi,
			Meta:        batchMeta,
			Resolutions: resolutions,
			Reconciliation: reconciliation{
				Requested:   len(rawInputs),
				UniqueFound: len(nodes),
				NotFound:    notFound,
				Duplicates:  duplicates,
			},
		}, rt.outputOptions(false))
	}
	if err := emitList(rt, nodes, pi, batchMeta,
		func(n passNode[issueRow]) string { return n.View.Identifier },
		func(st ui.Style, w io.Writer) { renderIssueTable(st, w, nodes) },
	); err != nil {
		return err
	}
	if !rt.Root.Quiet {
		for _, res := range resolutions {
			if res.Status == "not_found" {
				_, _ = fmt.Fprintf(rt.Stderr, "not found: %s\n", res.Input)
			}
		}
	}
	return nil
}

var validStateTypes = []string{"triage", "backlog", "unstarted", "started", "completed", "canceled", "duplicate"}

func parseStateTypes(raw []string) ([]any, error) {
	out := make([]any, 0, len(raw))
	for _, st := range raw {
		norm := strings.ToLower(strings.TrimSpace(st))
		if !slices.Contains(validStateTypes, norm) {
			return nil, clierr.Validation(
				fmt.Sprintf("Invalid `--state-type` value %q.", st),
				fmt.Sprintf("Use one of: %s.", strings.Join(validStateTypes, ", ")),
			)
		}
		out = append(out, norm)
	}
	return out, nil
}

func validateUpdatedSince(raw string) error {
	s := strings.TrimSpace(raw)
	if _, err := time.Parse("2006-01-02", s); err == nil {
		return nil
	}
	if _, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return nil
	}
	return clierr.Validation(
		fmt.Sprintf("Invalid `--updated-since` value %q: expected ISO 8601 date or timestamp.", raw),
		"Use YYYY-MM-DD or RFC 3339 (for example 2026-01-01 or 2026-01-01T00:00:00Z).",
	)
}

func resolveStateFilterIDs(ctx context.Context, client *graphql.Client, teamID string, refs []string) ([]string, error) {
	type stateNode struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	var states []stateNode
	var err error
	if teamID != "" {
		states, _, err = fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[stateNode], error) {
			raw, err := queryExec(ctx, client, `query TeamStates($id: String!, $after: String) {
  team(id: $id) {
    states(first: 100, after: $after) {
      nodes { id name }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": teamID, "after": after})
			if err != nil {
				return Connection[stateNode]{}, err
			}
			var data struct {
				Team *struct {
					States Connection[stateNode] `json:"states"`
				} `json:"team"`
			}
			if err := raw.DecodeData(&data); err != nil || data.Team == nil {
				return Connection[stateNode]{}, clierr.NotFound(fmt.Sprintf("Team %q not found.", teamID), "")
			}
			return data.Team.States, nil
		})
	} else {
		states, _, err = fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[stateNode], error) {
			raw, err := queryExec(ctx, client, `query AllWorkflowStates($after: String) {
  workflowStates(first: 100, after: $after) {
    nodes { id name }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"after": after})
			if err != nil {
				return Connection[stateNode]{}, err
			}
			var data struct {
				WorkflowStates Connection[stateNode] `json:"workflowStates"`
			}
			if err := raw.DecodeData(&data); err != nil {
				return Connection[stateNode]{}, clierr.Wrap(clierr.GraphQLError, "Invalid workflowStates response.", "", err)
			}
			return data.WorkflowStates, nil
		})
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ref := range refs {
		matched := false
		for _, s := range states {
			if strings.EqualFold(s.ID, ref) || strings.EqualFold(s.Name, ref) {
				out = append(out, s.ID)
				matched = true
			}
		}
		if !matched {
			if teamID != "" {
				return nil, clierr.NotFound(fmt.Sprintf("Workflow state %q not found in team.", ref), "")
			}
			return nil, clierr.NotFound(fmt.Sprintf("Workflow state %q not found.", ref), "")
		}
	}
	return types.UniqueSorted(out), nil
}

func resolveLabelFilterIDs(ctx context.Context, client *graphql.Client, teamID string, refs []string) ([]string, error) {
	type labelNode struct {
		ID         string  `json:"id"`
		Name       string  `json:"name"`
		ArchivedAt *string `json:"archivedAt"`
		Team       *struct {
			ID string `json:"id"`
		} `json:"team"`
	}
	var out []string
	var names []string
	for _, ref := range types.UniqueSorted(refs) {
		if !uuidRe.MatchString(ref) {
			names = append(names, ref)
			continue
		}
		raw, err := queryExec(ctx, client, `query LabelFilterByID($id: String!) {
  issueLabel(id: $id) { id archivedAt team { id } }
}`, map[string]any{"id": ref})
		if err != nil {
			return nil, err
		}
		var data struct {
			IssueLabel *labelNode `json:"issueLabel"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return nil, clierr.Wrap(clierr.GraphQLError, "Invalid issueLabel response.", "", err)
		}
		label := data.IssueLabel
		if label == nil || label.ID == "" || (teamID != "" && label.Team != nil && !strings.EqualFold(label.Team.ID, teamID)) {
			return nil, clierr.NotFound(fmt.Sprintf("Label %q not found.", ref), "")
		}
		out = append(out, label.ID)
	}
	if len(names) == 0 {
		return types.UniqueSorted(out), nil
	}
	all, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[labelNode], error) {
		raw, err := queryExec(ctx, client, `query LabelsFilterPage($after: String) {
  issueLabels(first: 100, after: $after) {
    nodes { id name archivedAt team { id } }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"after": after})
		if err != nil {
			return Connection[labelNode]{}, err
		}
		var data struct {
			IssueLabels Connection[labelNode] `json:"issueLabels"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[labelNode]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issueLabels response.", "", err)
		}
		return data.IssueLabels, nil
	})
	if err != nil {
		return nil, err
	}
	for _, ref := range names {
		matched := false
		for _, l := range all {
			if l.ArchivedAt != nil {
				continue
			}
			if teamID != "" && l.Team != nil && !strings.EqualFold(l.Team.ID, teamID) {
				continue
			}
			if strings.EqualFold(l.Name, ref) {
				out = append(out, l.ID)
				matched = true
			}
		}
		if !matched {
			return nil, clierr.NotFound(fmt.Sprintf("Label %q not found.", ref), "")
		}
	}
	return types.UniqueSorted(out), nil
}

// issueRow is the typed view of an issue list, search or batch node: only the
// fields the table, quiet output and batch reconciliation read (see teamRow).
type issueRow struct {
	ID            string `json:"id"`
	Identifier    string `json:"identifier"`
	Title         string `json:"title"`
	URL           string `json:"url"`
	PriorityLabel string `json:"priorityLabel"`
	State         *struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"state"`
	Assignee *struct {
		DisplayName string `json:"displayName"`
	} `json:"assignee"`
}

func renderIssueTable(st ui.Style, w io.Writer, nodes []passNode[issueRow]) {
	rows := make([][]string, 0, len(nodes))
	for _, n := range nodes {
		r := &n.View
		ident := r.Identifier
		if r.URL != "" {
			ident = st.Link(r.URL, ident)
		} else {
			ident = st.SanitizeLine(ident)
		}
		var stateType, stateName string
		if r.State != nil {
			stateType, stateName = r.State.Type, r.State.Name
		}
		stateLabel := st.StatusBadge(stateType, stateName)
		prio := r.PriorityLabel
		if prio == "" {
			prio = fmt.Sprintf("%v", n.Raw["priority"])
		}
		assignee := "-"
		if r.Assignee != nil && r.Assignee.DisplayName != "" {
			assignee = r.Assignee.DisplayName
		}
		rows = append(rows, []string{ident, stateLabel, st.SanitizeLine(prio), st.SanitizeLine(assignee), st.SanitizeLine(r.Title)})
	}
	st.RenderTable(w, []string{"ID", "STATE", "PRIORITY", "ASSIGNEE", "TITLE"}, rows, []int{0, 20, 12, 18, 80})
}

// ---------------------------------------------------------------------------
// issue search (cross-team by default; classifies search rate-limit text)

type IssueSearchCmd struct {
	Query           string `arg:"" help:"Full-text search query (cross-team by default)."`
	Team            string `name:"team" help:"Optional team key, name, or UUID to scope search."`
	IncludeArchived bool   `name:"include-archived" help:"Include archived issues."`
	IncludeComments bool   `name:"include-comments" help:"Also search comment bodies."`
	Limit           int    `name:"limit" default:"50" help:"Maximum results to return."`
	All             bool   `name:"all" help:"Fetch all result pages."`
}

const issueSearchQuery = `query SearchIssues($term: String!, $filter: IssueFilter, $includeArchived: Boolean, $includeComments: Boolean, $first: Int, $after: String) {
  organization { id name urlKey }
  searchIssues(term: $term, filter: $filter, includeArchived: $includeArchived, includeComments: $includeComments, first: $first, after: $after) {
    nodes {
      id identifier title priority priorityLabel url updatedAt archivedAt
      team { id key name }
      state { id name type }
      assignee { id name displayName }
      delegate { id name displayName email app }
      project { id name slugId }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`

func (c *IssueSearchCmd) Run(rt *Runtime) error {
	if strings.TrimSpace(c.Query) == "" {
		return clierr.Validation("Search query must not be empty.", "")
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, rt.flagSet("limit"), c.All)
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
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[passNode[issueRow]], error) {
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
			return Connection[passNode[issueRow]]{}, err
		}
		var data struct {
			Organization orgMeta                        `json:"organization"`
			SearchIssues Connection[passNode[issueRow]] `json:"searchIssues"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[passNode[issueRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid searchIssues response.", "", err)
		}
		if data.Organization.ID != "" {
			org = data.Organization
		}
		return data.SearchIssues, nil
	})
	if err != nil {
		return err
	}
	var meta *listMeta
	if org.ID != "" {
		meta = &listMeta{Organization: org}
	}
	return emitList(rt, nodes, pi, meta,
		func(n passNode[issueRow]) string { return n.View.Identifier },
		func(st ui.Style, w io.Writer) { renderIssueTable(st, w, nodes) },
	)
}

// summarizeHistory reads the typed history fields; the priorities are
// numbers printed as decoded, so they stay raw map reads.
func summarizeHistory(m map[string]any) string {
	n := viewOf[linearNode](m)
	var parts []string
	if n.Trashed {
		parts = append(parts, "trashed")
	}
	if s := n.ToState.Name; s != "" {
		parts = append(parts, fmt.Sprintf("state: %s -> %s", n.FromState.Name, s))
	}
	if t := n.ToTitle; t != "" {
		parts = append(parts, fmt.Sprintf("title -> %s", t))
	}
	if m["toPriority"] != nil {
		parts = append(parts, fmt.Sprintf("priority: %v -> %v", m["fromPriority"], m["toPriority"]))
	}
	if a := n.ToAssignee.DisplayName; a != "" {
		parts = append(parts, fmt.Sprintf("assignee -> %s", a))
	}
	if d := n.ToDelegate.DisplayName; d != "" {
		parts = append(parts, fmt.Sprintf("delegate -> %s", d))
	} else if d := n.ToDelegate.Name; d != "" {
		parts = append(parts, fmt.Sprintf("delegate -> %s", d))
	} else if d := n.FromDelegate.DisplayName; d != "" {
		parts = append(parts, fmt.Sprintf("delegate removed: %s", d))
	} else if d := n.FromDelegate.Name; d != "" {
		parts = append(parts, fmt.Sprintf("delegate removed: %s", d))
	}
	if pr := n.ToProject.Name; pr != "" {
		parts = append(parts, fmt.Sprintf("project -> %s", pr))
	} else if pr := n.FromProject.Name; pr != "" {
		parts = append(parts, fmt.Sprintf("project removed: %s", pr))
	}
	if len(parts) == 0 {
		return "updated"
	}
	return strings.Join(parts, "; ")
}

// issueBatch is the `--json` shape of `issue list --id` (SPEC §4.4).
type issueBatch struct {
	Nodes          []passNode[issueRow] `json:"nodes"`
	PageInfo       PageInfo             `json:"pageInfo"`
	Meta           *listMeta            `json:"meta,omitempty"`
	Resolutions    []issueResolution    `json:"resolutions"`
	Reconciliation reconciliation       `json:"reconciliation"`
}

type issueResolution struct {
	Input      string `json:"input"`
	Status     string `json:"status"`
	ID         string `json:"id,omitempty"`
	Identifier string `json:"identifier,omitempty"`
	AliasOf    string `json:"aliasOf,omitempty"`
}

type reconciliation struct {
	Requested   int `json:"requested"`
	UniqueFound int `json:"uniqueFound"`
	NotFound    int `json:"notFound"`
	Duplicates  int `json:"duplicates"`
}
