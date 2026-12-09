package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/markdown"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

var (
	issueURLRe    = regexp.MustCompile(`(?i)^https?://linear\.app/([^/]+)/issue/([A-Z0-9]+-\d+)(?:[/?#].*)?$`)
	uuidRe        = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	readBackWaits = []time.Duration{
		250 * time.Millisecond,
		500 * time.Millisecond,
		1000 * time.Millisecond,
		2000 * time.Millisecond,
	}
)

var allIssueOmitted = []string{
	"comments",
	"history",
	"relations",
	"attachments",
	"documents",
	"children",
	"context",
}

// parseIssueIncludeSet expands `context` into the connections it stands for, so
// selection, hydration, rendering, and meta.omitted all see the same set.
func parseIssueIncludeSet(spec string, full bool) (map[string]bool, error) {
	inc, err := parseIncludeSet(spec, full, allIssueOmitted)
	if err != nil || !inc["context"] {
		return inc, err
	}
	for _, k := range []string{"comments", "history", "relations", "attachments", "children"} {
		inc[k] = true
	}
	return inc, nil
}

type IssueCmd struct {
	List     IssueListCmd     `cmd:"" aliases:"ls" help:"List, filter, or batch-read issues by --id/--url."`
	Get      IssueGetCmd      `cmd:"" aliases:"view" help:"Get a single issue by ID, identifier, or URL."`
	Search   IssueSearchCmd   `cmd:"" help:"Full-text search issues (cross-team by default)."`
	Create   IssueCreateCmd   `cmd:"" help:"Create a new issue non-interactively (or with --edit)."`
	Update   IssueUpdateCmd   `cmd:"" help:"Update one issue (protected) or multiple issues (idempotent NDJSON batch)."`
	Delete   IssueDeleteCmd   `cmd:"" help:"Trash or permanently delete an issue."`
	History  IssueHistoryCmd  `cmd:"" help:"List change history for an issue."`
	Attach   IssueAttachCmd   `cmd:"" help:"Upload a local file and attach it to an issue."`
	Link     IssueLinkCmd     `cmd:"" help:"Link an external URL as an issue attachment."`
	Comment  IssueCommentCmd  `cmd:"" help:"Manage issue comments."`
	Relation IssueRelationCmd `cmd:"" help:"Manage issue relations."`
}

func parseIssueRef(ref string) (id string, workspace string) {
	ref = strings.TrimSpace(ref)
	if m := issueURLRe.FindStringSubmatch(ref); m != nil {
		return strings.ToUpper(m[2]), strings.ToLower(m[1])
	}
	return ref, ""
}

func checkWorkspaceURLMatch(rawRef, urlWorkspace, activeOrgURLKey string) error {
	if urlWorkspace == "" || activeOrgURLKey == "" {
		return nil
	}
	if !strings.EqualFold(urlWorkspace, activeOrgURLKey) {
		return clierr.Conflict(
			fmt.Sprintf("URL %q belongs to workspace %q, not active workspace %q.", rawRef, urlWorkspace, activeOrgURLKey),
			"Switch `--workspace` to match the URL or pass an identifier from the active workspace.",
		)
	}
	return nil
}

func fetchActiveOrgURLKey(ctx context.Context, client *graphql.Client) (string, error) {
	raw, err := queryExec(ctx, client, `query ActiveOrgURLKey { organization { urlKey } }`, nil)
	if err != nil {
		return "", err
	}
	var d struct {
		Organization struct {
			URLKey string `json:"urlKey"`
		} `json:"organization"`
	}
	if err := raw.DecodeData(&d); err != nil {
		return "", clierr.Wrap(clierr.GraphQLError, "Invalid organization response.", "", err)
	}
	return d.Organization.URLKey, nil
}

// ---------------------------------------------------------------------------
// issue get

type IssueGetCmd struct {
	ID      string `arg:"" help:"Issue UUID, identifier (e.g. ENG-42), or Linear URL."`
	Include string `name:"include" help:"Comma-separated connections: comments,history,relations,attachments,documents,children,context."`
	Full    bool   `name:"full" help:"Include all optional nested connections."`
	Web     bool   `name:"web" help:"Open the issue in the default browser without fetching body/connections."`
}

const issueGetQuery = `query GetIssue($id: String!) {
  organization {
    id
    name
    urlKey
  }
  issue(id: $id) {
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
    team {
      id
      key
      name
    }
    state {
      id
      name
      type
      color
    }
    assignee {
      id
      name
      displayName
      email
    }
    creator {
      id
      name
      displayName
    }
    project {
      id
      name
      slugId
    }
    projectMilestone {
      id
      name
    }
    cycle {
      id
      number
      name
    }
    parent {
      id
      identifier
      title
    }
    labels {
      nodes {
        id
        name
        color
      }
      pageInfo {
        hasNextPage
        endCursor
      }
    }
  }
}`

type issueSnapshot struct {
	Org struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		URLKey string `json:"urlKey"`
	}
	RawIssue json.RawMessage
	Fields   types.PresenceMap
	Record   issueRecord
}

type issueRecord struct {
	ID          string  `json:"id"`
	Identifier  string  `json:"identifier"`
	Title       string  `json:"title"`
	Description *string `json:"description"`
	Priority    int     `json:"priority"`
	Estimate    *int    `json:"estimate"`
	DueDate     *string `json:"dueDate"`
	URL         string  `json:"url"`
	UpdatedAt   string  `json:"updatedAt"`
	ArchivedAt  *string `json:"archivedAt"`
	Trashed     *bool   `json:"trashed"`
	Team        *struct {
		ID   string `json:"id"`
		Key  string `json:"key"`
		Name string `json:"name"`
	} `json:"team"`
	State *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"state"`
	Assignee *struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
	} `json:"assignee"`
	Project *struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		SlugID string `json:"slugId"`
	} `json:"project"`
	ProjectMilestone *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"projectMilestone"`
	Cycle *struct {
		ID     string  `json:"id"`
		Number int     `json:"number"`
		Name   *string `json:"name"`
	} `json:"cycle"`
	Parent *struct {
		ID         string `json:"id"`
		Identifier string `json:"identifier"`
	} `json:"parent"`
	Labels struct {
		Nodes []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"nodes"`
		PageInfo struct {
			HasNextPage bool    `json:"hasNextPage"`
			EndCursor   *string `json:"endCursor"`
		} `json:"pageInfo"`
	} `json:"labels"`
}

func (r *issueRecord) labelIDs() []string {
	ids := make([]string, 0, len(r.Labels.Nodes))
	for _, n := range r.Labels.Nodes {
		ids = append(ids, n.ID)
	}
	return ids
}

func fetchIssueSnapshot(ctx context.Context, client *graphql.Client, idOrKey string) (*issueSnapshot, error) {
	normID, urlWS := parseIssueRef(idOrKey)
	if urlWS != "" {
		activeWS, err := fetchActiveOrgURLKey(ctx, client)
		if err != nil {
			return nil, err
		}
		if err := checkWorkspaceURLMatch(idOrKey, urlWS, activeWS); err != nil {
			return nil, err
		}
	}
	raw, err := client.Do(ctx, graphql.Request{
		Query:     issueGetQuery,
		Variables: map[string]any{"id": normID},
	})
	if err != nil {
		return nil, err
	}
	if len(raw.Errors) > 0 {
		return nil, clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
	}
	var env struct {
		Organization struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			URLKey string `json:"urlKey"`
		} `json:"organization"`
		Issue json.RawMessage `json:"issue"`
	}
	if err := raw.DecodeData(&env); err != nil {
		return nil, clierr.Wrap(clierr.GraphQLError, "Invalid issue response.", "", err)
	}
	if err := checkWorkspaceURLMatch(idOrKey, urlWS, env.Organization.URLKey); err != nil {
		return nil, err
	}
	if len(env.Issue) == 0 || string(env.Issue) == "null" {
		return nil, clierr.NotFound(fmt.Sprintf("Issue %q not found.", idOrKey), "")
	}
	pm, err := types.ParsePresenceMap(env.Issue)
	if err != nil {
		return nil, clierr.Wrap(clierr.GraphQLError, "Invalid issue object.", "", err)
	}
	var rec issueRecord
	if err := json.Unmarshal(env.Issue, &rec); err != nil {
		return nil, clierr.Wrap(clierr.GraphQLError, "Failed to decode issue fields.", "", err)
	}
	// Paginate remaining issue labels so multi-page membership checks (e.g.
	// --remove-label / --add-label / read-back) never miss labels beyond page 1.
	if rec.Labels.PageInfo.HasNextPage {
		seen := map[string]struct{}{}
		for rec.Labels.PageInfo.HasNextPage {
			if rec.Labels.PageInfo.EndCursor == nil || *rec.Labels.PageInfo.EndCursor == "" {
				return nil, clierr.New(clierr.GraphQLError, "issue.labels reported hasNextPage=true with empty endCursor.", "")
			}
			cur := *rec.Labels.PageInfo.EndCursor
			if _, dup := seen[cur]; dup {
				return nil, clierr.New(clierr.GraphQLError, fmt.Sprintf("issue.labels pagination repeated cursor %q.", cur), "")
			}
			seen[cur] = struct{}{}
			lRaw, lErr := queryExec(ctx, client, `query IssueLabelsPage($id: String!, $after: String) {
  issue(id: $id) {
    labels(first: 100, after: $after) {
      nodes { id name }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": rec.ID, "after": cur})
			if lErr != nil {
				return nil, lErr
			}
			var lData struct {
				Issue *struct {
					Labels struct {
						Nodes []struct {
							ID   string `json:"id"`
							Name string `json:"name"`
						} `json:"nodes"`
						PageInfo struct {
							HasNextPage bool    `json:"hasNextPage"`
							EndCursor   *string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"labels"`
				} `json:"issue"`
			}
			if err := lRaw.DecodeData(&lData); err != nil || lData.Issue == nil {
				return nil, clierr.New(clierr.GraphQLError, "Invalid issue.labels continuation page.", "")
			}
			rec.Labels.Nodes = append(rec.Labels.Nodes, lData.Issue.Labels.Nodes...)
			rec.Labels.PageInfo = lData.Issue.Labels.PageInfo
		}
	}
	return &issueSnapshot{
		Org:      env.Organization,
		RawIssue: env.Issue,
		Fields:   pm,
		Record:   rec,
	}, nil
}

func (s *issueSnapshot) descriptionToken() string {
	return basis.TextToken(
		s.Org.ID,
		"Issue",
		s.Record.ID,
		"description",
		s.Fields.Has("description"),
		s.Record.Description,
	)
}

func (c *IssueGetCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	if strings.TrimSpace(c.ID) == "" {
		return clierr.Validation("Issue identifier must not be empty.", "")
	}
	inc, err := parseIssueIncludeSet(c.Include, c.Full)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	normID, urlWS := parseIssueRef(c.ID)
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
		raw, err := queryExec(rt.InflightCtx, client,
			`query IssueURL($id: String!) { issue(id: $id) { id identifier url } }`,
			map[string]any{"id": normID},
		)
		if err != nil {
			return err
		}
		var d struct {
			Issue *struct {
				ID         string `json:"id"`
				Identifier string `json:"identifier"`
				URL        string `json:"url"`
			} `json:"issue"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Issue == nil {
			return clierr.NotFound(fmt.Sprintf("Issue %q not found.", c.ID), "")
		}
		if err := openBrowser(d.Issue.URL); err != nil {
			return err
		}
		if rt.Root.JSON {
			return output.EmitJSON(rt.Stdout, map[string]any{"url": d.Issue.URL, "identifier": d.Issue.Identifier}, rt.outputOptions(false))
		}
		if !rt.Root.Quiet {
			_, _ = fmt.Fprintln(rt.Stdout, d.Issue.URL)
		}
		return nil
	}

	sel := buildIssueSelection(inc)
	q := fmt.Sprintf(`query GetIssue($id: String!) {
  organization { id name urlKey }
  issue(id: $id) { %s }
}`, sel)
	raw, err := queryExec(rt.InflightCtx, client, q, map[string]any{"id": normID})
	if err != nil {
		return err
	}
	var env struct {
		Organization struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			URLKey string `json:"urlKey"`
		} `json:"organization"`
		Issue json.RawMessage `json:"issue"`
	}
	if err := raw.DecodeData(&env); err != nil {
		return clierr.Wrap(clierr.GraphQLError, "Invalid issue response.", "", err)
	}
	if len(env.Issue) == 0 || string(env.Issue) == "null" {
		return clierr.NotFound(fmt.Sprintf("Issue %q not found.", c.ID), "")
	}
	pm, err := types.ParsePresenceMap(env.Issue)
	if err != nil {
		return clierr.Wrap(clierr.GraphQLError, "Invalid issue object.", "", err)
	}
	var rec issueRecord
	if err := json.Unmarshal(env.Issue, &rec); err != nil {
		return clierr.Wrap(clierr.GraphQLError, "Failed to decode issue fields.", "", err)
	}
	snap := &issueSnapshot{Org: env.Organization, RawIssue: env.Issue, Fields: pm, Record: rec}
	dataObj := decodeRawMap(env.Issue)
	if err := hydrateIssueConnections(rt.InflightCtx, client, dataObj, inc); err != nil {
		return err
	}

	var omitted []string
	for _, k := range allIssueOmitted {
		if !inc[k] {
			omitted = append(omitted, k)
		}
	}
	if rt.Root.JSON {
		meta := map[string]any{
			"organization": snap.Org,
			"hashes": map[string]string{
				"description": snap.descriptionToken(),
			},
		}
		if len(omitted) > 0 {
			meta["omitted"] = omitted
		}
		return output.EmitJSON(rt.Stdout, map[string]any{
			"data": dataObj,
			"meta": meta,
		}, rt.outputOptions(false))
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, rec.Identifier)
		return err
	}
	st := ui.NewStyle(rt.StdoutTTY)
	stateBadge := "-"
	if rec.State != nil {
		stateBadge = st.StatusBadge(rec.State.Type, rec.State.Name)
	}
	assignee := "Unassigned"
	if rec.Assignee != nil {
		assignee = rec.Assignee.Name
	}
	project := ""
	if rec.Project != nil {
		project = rec.Project.Name
	}
	parent := ""
	if rec.Parent != nil {
		parent = rec.Parent.Identifier
	}
	var labelNames []string
	if lm, ok := dataObj["labels"].(map[string]any); ok {
		if nodes, ok := lm["nodes"].([]any); ok {
			for _, rawN := range nodes {
				if nm, ok := rawN.(map[string]any); ok {
					if name := strField(nm, "name"); name != "" {
						labelNames = append(labelNames, name)
					}
				}
			}
		}
	}
	if len(labelNames) == 0 {
		for _, l := range rec.Labels.Nodes {
			labelNames = append(labelNames, l.Name)
		}
	}
	milestone := nestedStr(dataObj, "projectMilestone", "name")
	cycle := nestedStr(dataObj, "cycle", "name")
	if cycle == "" {
		if cm, ok := dataObj["cycle"].(map[string]any); ok {
			if num, ok := cm["number"].(float64); ok && num > 0 {
				cycle = fmt.Sprintf("#%d", int(num))
			}
		}
	}
	var lifecycleFlags []string
	if rec.Trashed != nil && *rec.Trashed {
		lifecycleFlags = append(lifecycleFlags, "trashed")
	}
	if rec.ArchivedAt != nil && *rec.ArchivedAt != "" {
		lifecycleFlags = append(lifecycleFlags, "archived")
	}
	due := ""
	if rec.DueDate != nil {
		due = *rec.DueDate
	}
	body := ""
	if rec.Description != nil {
		body = *rec.Description
	}
	fields := [][2]string{
		{"State", stateBadge},
		{"Lifecycle", strings.Join(lifecycleFlags, ", ")},
		{"Priority", strField(dataObj, "priorityLabel")},
		{"Assignee", assignee},
		{"Project", project},
		{"Milestone", milestone},
		{"Cycle", cycle},
		{"Parent", parent},
		{"Labels", strings.Join(labelNames, ", ")},
		{"Due", due},
		{"URL", rec.URL},
	}
	st.RenderCard(rt.Stdout, fmt.Sprintf("%s  %s", rec.Identifier, rec.Title), rec.URL, fields, body)
	renderIncludedSections(st, rt.Stdout, dataObj, inc, []includedSection{
		{key: "comments", connField: "comments", title: "Comments", headers: []string{"ID", "AUTHOR", "CREATED", "BODY"}, maxWidths: []int{36, 20, 20, 60}, row: func(_ ui.Style, n map[string]any) []string {
			author := nestedStr(n, "user", "name")
			if author == "" {
				author = nestedStr(n, "botActor", "name")
			}
			return []string{strField(n, "id"), author, strField(n, "createdAt"), strings.SplitN(strField(n, "body"), "\n", 2)[0]}
		}},
		{key: "relations", connField: "relations", title: "Relations", headers: []string{"TYPE", "TARGET", "TITLE"}, maxWidths: []int{14, 14, 60}, row: func(_ ui.Style, n map[string]any) []string {
			return []string{strField(n, "type"), nestedStr(n, "relatedIssue", "identifier"), nestedStr(n, "relatedIssue", "title")}
		}},
		{key: "relations", connField: "inverseRelations", title: "Inverse Relations", headers: []string{"TYPE", "SOURCE", "TITLE"}, maxWidths: []int{14, 14, 60}, row: func(_ ui.Style, n map[string]any) []string {
			return []string{strField(n, "type"), nestedStr(n, "issue", "identifier"), nestedStr(n, "issue", "title")}
		}},
		{key: "children", connField: "children", title: "Sub-issues", headers: []string{"ID", "STATE", "TITLE"}, maxWidths: []int{14, 16, 60}, row: func(_ ui.Style, n map[string]any) []string {
			return []string{strField(n, "identifier"), nestedStr(n, "state", "name"), strField(n, "title")}
		}},
		{key: "attachments", connField: "attachments", title: "Attachments", headers: []string{"TITLE", "URL"}, maxWidths: []int{36, 60}, row: func(_ ui.Style, n map[string]any) []string {
			return []string{strField(n, "title"), strField(n, "url")}
		}},
		{key: "documents", connField: "documents", title: "Documents", headers: []string{"SLUG", "TITLE", "URL"}, maxWidths: []int{16, 36, 50}, row: func(_ ui.Style, n map[string]any) []string {
			return []string{strField(n, "slugId"), strField(n, "title"), strField(n, "url")}
		}},
		{key: "history", connField: "history", title: "History", headers: []string{"CREATED", "ACTOR", "FROM STATE", "TO STATE"}, maxWidths: []int{20, 20, 18, 18}, row: func(_ ui.Style, n map[string]any) []string {
			return []string{strField(n, "createdAt"), nestedStr(n, "actor", "name"), nestedStr(n, "fromState", "name"), nestedStr(n, "toState", "name")}
		}},
	})
	return nil
}

// ---------------------------------------------------------------------------
// issue update (Slice 1: single-ID protected read-modify-verify loop)

type IssueUpdateCmd struct {
	IDs []string `arg:"" name:"id" help:"One or more issue UUIDs, identifiers (e.g. ENG-42), or Linear URLs."`

	Title      string `name:"title" help:"Replace issue title."`
	Body       string `name:"body" help:"Replace issue description verbatim (never expands @file or -)."`
	BodyFile   string `name:"body-file" help:"Read replacement issue description from file path or '-' (stdin)."`
	Edit       bool   `name:"edit" help:"Edit issue description in configured editor (single ID, non-JSON only)."`
	ReplaceOld string `name:"replace-old" help:"Unique literal substring to replace inside description."`
	ReplaceNew string `name:"replace-new" help:"Replacement text paired with --replace-old."`
	Priority   string `name:"priority" short:"p" help:"Set priority (0-4 or none|urgent|high|medium|low)."`
	Estimate   string `name:"estimate" help:"Set numeric estimate."`
	DueDate    string `name:"due-date" help:"Set due date (YYYY-MM-DD)."`
	State      string `name:"state" help:"Set workflow state by UUID or name."`
	Assignee   string `name:"assignee" help:"Set assignee by UUID, email, displayName, name, or 'self'."`
	Team       string `name:"team" help:"Move issue to another team by UUID or key."`
	Project    string `name:"project" help:"Set project by UUID, slugId, or name."`
	Parent     string `name:"parent" help:"Set parent issue by UUID, identifier, or URL."`
	Milestone  string `name:"milestone" help:"Set project milestone by UUID or name."`
	Cycle      string `name:"cycle" help:"Set cycle by UUID or number."`

	Label       []string `name:"label" help:"Replace full label set (requires --base-file or --unprotected)."`
	AddLabel    []string `name:"add-label" help:"Incrementally add label(s) by UUID or name."`
	RemoveLabel []string `name:"remove-label" help:"Incrementally remove label(s) by UUID or name."`

	Unassign       bool `name:"unassign" help:"Clear assignee."`
	ClearEstimate  bool `name:"clear-estimate" help:"Clear estimate."`
	ClearDueDate   bool `name:"clear-due-date" help:"Clear due date."`
	ClearProject   bool `name:"clear-project" help:"Clear project."`
	ClearParent    bool `name:"clear-parent" help:"Clear parent issue."`
	ClearMilestone bool `name:"clear-milestone" help:"Clear project milestone."`
	ClearCycle     bool `name:"clear-cycle" help:"Clear cycle."`

	IfMatch       []string `name:"if-match" help:"Opaque observed-value token: field=token (e.g. description=v2:...)."`
	BaseFile      string   `name:"base-file" help:"v2 get --json snapshot file path or '-' (stdin)."`
	Expect        []string `name:"expect" help:"Assert current discrete field value: field=value."`
	ExpectField   []string `name:"expect-field" help:"Assert discrete field matches --base-file."`
	Unprotected   bool     `name:"unprotected" help:"Skip observed-value guards (keeps domain checks)."`
	IncludeValues bool     `name:"include-values" help:"Include written values in change summary."`
}

// issueUpdateInput is strictly typed with Optional/Nullable four-state fields
// so typoed GraphQL keys cannot exist and null vs unset vs "" vs [] stay exact.
type issueUpdateInput struct {
	Title              types.Optional[string]   `json:"title"`
	Description        types.Nullable[string]   `json:"description"`
	Priority           types.Optional[int]      `json:"priority"`
	Estimate           types.Nullable[int]      `json:"estimate"`
	DueDate            types.Nullable[string]   `json:"dueDate"`
	StateID            types.Optional[string]   `json:"stateId"`
	AssigneeID         types.Nullable[string]   `json:"assigneeId"`
	TeamID             types.Optional[string]   `json:"teamId"`
	ProjectID          types.Nullable[string]   `json:"projectId"`
	ParentID           types.Nullable[string]   `json:"parentId"`
	ProjectMilestoneID types.Nullable[string]   `json:"projectMilestoneId"`
	CycleID            types.Nullable[string]   `json:"cycleId"`
	LabelIDs           types.Optional[[]string] `json:"labelIds"`
	AddedLabelIDs      types.Optional[[]string] `json:"addedLabelIds"`
	RemovedLabelIDs    types.Optional[[]string] `json:"removedLabelIds"`
}

const issueUpdateMutation = `mutation UpdateIssue($id: String!, $input: IssueUpdateInput!) {
  issueUpdate(id: $id, input: $input) {
    success
    issue {
      id
      identifier
      title
      priority
      updatedAt
    }
  }
}`

type changeEntry struct {
	Field   string `json:"field"`
	Verdict string `json:"verdict"`
	Value   any    `json:"value,omitempty"`
}

func (c *IssueUpdateCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	if len(c.IDs) == 0 {
		return clierr.Validation("At least one issue identifier is required.", "")
	}
	for _, id := range c.IDs {
		if strings.TrimSpace(id) == "" {
			return clierr.Validation("Issue identifier must not be empty.", "")
		}
	}
	if len(c.IDs) > 1 {
		return c.runBatch(rt)
	}
	return c.runSingle(rt, c.IDs[0], rt.Root.JSONL)
}

func (c *IssueUpdateCmd) runBatch(rt *Runtime) error {
	hasBody := hasFlag(rt.Args, "--body")
	hasBodyFile := hasFlag(rt.Args, "--body-file")
	hasReplaceOld := hasFlag(rt.Args, "--replace-old")
	hasReplaceNew := hasFlag(rt.Args, "--replace-new")
	hasLabel := hasFlag(rt.Args, "--label")
	hasBaseFile := hasFlag(rt.Args, "--base-file")
	if hasBody || hasBodyFile || c.Edit || hasReplaceOld || hasReplaceNew || hasLabel || hasBaseFile || len(c.IfMatch) > 0 || len(c.Expect) > 0 || len(c.ExpectField) > 0 {
		return clierr.Validation(
			"Multi-ID `issue update` only supports idempotent discrete assignments and incremental `--add-label`/`--remove-label`.",
			"Update descriptions, full label sets, or guarded edits one issue at a time.",
		)
	}
	var anyCompleted, anyFailed, anyUnknown bool
	var firstErr *clierr.Error
	machine := rt.Root.JSON || rt.Root.JSONL

	for i, id := range c.IDs {
		if rt.DispatchCtx.Err() != nil {
			for _, rem := range c.IDs[i:] {
				if machine {
					_ = emitBatchLine(rt.Stdout, batchReceipt{ID: rem, Status: "unattempted", Effect: clierr.EffectNone})
				}
			}
			break
		}
		resData, eff, err := c.executeOne(rt, id)
		rt.recordEffect(eff)
		if err != nil {
			ce := clierr.As(err)
			ce.Effect = clierr.MergeEffect(ce.Effect, eff)
			if firstErr == nil {
				firstErr = ce
			}
			ep := ce.Envelope().Error
			if ce.Effect == clierr.EffectUnknown {
				anyUnknown = true
				if machine {
					_ = emitBatchLine(rt.Stdout, batchReceipt{ID: id, Status: "unknown", Effect: clierr.EffectUnknown, Error: &ep})
					for _, rem := range c.IDs[i+1:] {
						_ = emitBatchLine(rt.Stdout, batchReceipt{ID: rem, Status: "unattempted", Effect: clierr.EffectNone})
					}
				} else {
					_, _ = fmt.Fprintf(rt.Stderr, "%s: unknown (%s); stopping remaining %d item(s)\n", id, ce.Message, len(c.IDs)-i-1)
				}
				return &rawExitError{code: 7}
			}
			anyFailed = true
			if machine {
				_ = emitBatchLine(rt.Stdout, batchReceipt{ID: id, Status: "failed", Effect: ce.Effect, Error: &ep})
			} else {
				_, _ = fmt.Fprintf(rt.Stderr, "%s: failed (%s)\n", id, ce.Message)
			}
			continue
		}
		anyCompleted = true
		if machine {
			// Flush receipt BEFORE dispatching the next issue's mutation.
			if wErr := emitBatchLine(rt.Stdout, batchReceipt{ID: id, Status: "completed", Effect: eff, Data: resData}); wErr != nil {
				return wErr
			}
		} else if !rt.Root.Quiet {
			_, _ = fmt.Fprintf(rt.Stdout, "%s: %s\n", id, eff)
		}
	}
	if anyUnknown {
		return &rawExitError{code: 7}
	}
	if anyFailed {
		if anyCompleted || rt.effect == clierr.EffectApplied {
			return &rawExitError{code: 8}
		}
		if machine {
			return &rawExitError{code: firstErr.ExitCode()}
		}
		return firstErr
	}
	return nil
}

func (c *IssueUpdateCmd) runSingle(rt *Runtime, id string, asJSONL bool) error {
	if asJSONL {
		data, eff, err := c.executeOne(rt, id)
		rt.recordEffect(eff)
		if err != nil {
			ce := clierr.As(err)
			ce.Effect = clierr.MergeEffect(ce.Effect, eff)
			ep := ce.Envelope().Error
			status := "failed"
			if ce.Effect == clierr.EffectUnknown {
				status = "unknown"
			}
			_ = emitBatchLine(rt.Stdout, batchReceipt{ID: id, Status: status, Effect: ce.Effect, Error: &ep})
			return &rawExitError{code: ce.ExitCode()}
		}
		return emitBatchLine(rt.Stdout, batchReceipt{ID: id, Status: "completed", Effect: eff, Data: data})
	}
	return c.runSingleStandard(rt, id)
}

func (c *IssueUpdateCmd) executeOne(rt *Runtime, id string) (map[string]any, clierr.Effect, error) {
	var capture bytes.Buffer
	subRT := *rt
	subRT.Stdout = &capture
	subRT.Root = &Root{JSON: true, Workspace: rt.Root.Workspace, Timeout: rt.Root.Timeout}
	subRT.effect = clierr.EffectNone
	subRT.Fields = nil
	err := c.runSingleStandard(&subRT, id)
	if err != nil {
		return nil, subRT.effect, err
	}
	var env struct {
		Effect clierr.Effect  `json:"effect"`
		Data   map[string]any `json:"data"`
	}
	_ = json.Unmarshal(capture.Bytes(), &env)
	return env.Data, env.Effect, nil
}

func (c *IssueUpdateCmd) runSingleStandard(rt *Runtime, targetID string) error {
	hasTitle := hasFlag(rt.Args, "--title")
	hasBody := hasFlag(rt.Args, "--body")
	hasBodyFile := hasFlag(rt.Args, "--body-file")
	hasReplaceOld := hasFlag(rt.Args, "--replace-old")
	hasReplaceNew := hasFlag(rt.Args, "--replace-new")
	hasPriority := hasFlag(rt.Args, "--priority") || hasFlag(rt.Args, "-p")
	hasEstimate := hasFlag(rt.Args, "--estimate")
	hasDueDate := hasFlag(rt.Args, "--due-date")
	hasState := hasFlag(rt.Args, "--state")
	hasAssignee := hasFlag(rt.Args, "--assignee")
	hasTeam := hasFlag(rt.Args, "--team")
	hasProject := hasFlag(rt.Args, "--project")
	hasParent := hasFlag(rt.Args, "--parent")
	hasMilestone := hasFlag(rt.Args, "--milestone")
	hasCycle := hasFlag(rt.Args, "--cycle")
	hasLabel := hasFlag(rt.Args, "--label")
	hasAddLabel := len(c.AddLabel) > 0
	hasRemoveLabel := len(c.RemoveLabel) > 0
	hasBaseFile := hasFlag(rt.Args, "--base-file")

	// 1. Validate all local flag mutex rules before claiming auth or network.
	bodyModes := 0
	if hasBody {
		bodyModes++
	}
	if hasBodyFile {
		bodyModes++
	}
	if c.Edit {
		bodyModes++
	}
	if bodyModes > 1 {
		return clierr.Validation("Use only one of `--body`, `--body-file`, or `--edit`.", "")
	}
	if c.Edit && (rt.Root.JSON || rt.Root.JSONL) {
		return clierr.Validation("`--edit` cannot be used with `--json` or `--jsonl`.", "Provide `--body` or `--body-file` instead.")
	}
	if hasReplaceOld != hasReplaceNew {
		return clierr.Validation("`--replace-old` and `--replace-new` must be specified together.", "")
	}
	if hasReplaceOld && c.ReplaceOld == "" {
		return clierr.Validation("`--replace-old` must not be empty.", "")
	}
	if hasReplaceOld && bodyModes > 0 {
		return clierr.Validation("Cannot combine `--replace-old`/`--replace-new` with `--body`, `--body-file`, or `--edit`.", "")
	}
	if hasLabel && (hasAddLabel || hasRemoveLabel) {
		return clierr.Validation("Cannot combine `--label` (full replacement) with `--add-label` or `--remove-label`.", "")
	}
	if hasAssignee && c.Unassign {
		return clierr.Validation("Cannot combine `--assignee` and `--unassign`.", "")
	}
	if hasEstimate && c.ClearEstimate {
		return clierr.Validation("Cannot combine `--estimate` and `--clear-estimate`.", "")
	}
	if hasDueDate && c.ClearDueDate {
		return clierr.Validation("Cannot combine `--due-date` and `--clear-due-date`.", "")
	}
	if hasProject && c.ClearProject {
		return clierr.Validation("Cannot combine `--project` and `--clear-project`.", "")
	}
	if hasMilestone && c.ClearProject {
		return clierr.Validation("Cannot combine `--milestone` and `--clear-project`.", "Clear the project without setting a milestone, or pass `--project`.")
	}
	for _, pair := range []struct {
		set  bool
		flag string
		val  string
	}{
		{hasTitle, "--title", c.Title},
		{hasTeam, "--team", c.Team},
		{hasState, "--state", c.State},
		{hasAssignee, "--assignee", c.Assignee},
		{hasProject, "--project", c.Project},
		{hasParent, "--parent", c.Parent},
		{hasMilestone, "--milestone", c.Milestone},
		{hasCycle, "--cycle", c.Cycle},
	} {
		if pair.set && strings.TrimSpace(pair.val) == "" {
			return clierr.Validation(fmt.Sprintf("`%s` cannot be empty.", pair.flag), "Provide a non-empty value or use the corresponding `--clear-*` / `--unassign` flag.")
		}
	}
	if hasParent && c.ClearParent {
		return clierr.Validation("Cannot combine `--parent` and `--clear-parent`.", "")
	}
	if hasMilestone && c.ClearMilestone {
		return clierr.Validation("Cannot combine `--milestone` and `--clear-milestone`.", "")
	}
	if hasCycle && c.ClearCycle {
		return clierr.Validation("Cannot combine `--cycle` and `--clear-cycle`.", "")
	}

	ifMatchMap, err := basis.ParseFieldPairs("--if-match", c.IfMatch)
	if err != nil {
		return err
	}
	expectMap, err := basis.ParseFieldPairs("--expect", c.Expect)
	if err != nil {
		return err
	}
	if c.Unprotected && (len(ifMatchMap) > 0 || hasBaseFile || len(expectMap) > 0 || len(c.ExpectField) > 0) {
		return clierr.Validation(
			"`--unprotected` cannot be combined with `--if-match`, `--base-file`, `--expect`, or `--expect-field`.",
			"Remove `--unprotected` to enforce observed-value checks.",
		)
	}
	if len(c.ExpectField) > 0 && !hasBaseFile {
		return clierr.Validation("`--expect-field` requires `--base-file`.", "")
	}
	if hasBaseFile && len(ifMatchMap) > 0 {
		for field := range ifMatchMap {
			if field == "description" {
				return clierr.Validation(
					"Cannot specify both `--if-match description=...` and `--base-file`.",
					"Choose either `--if-match` or `--base-file`.",
				)
			}
		}
	}

	// Single stdin `-` consumer check BEFORE reading or authenticating.
	if hasBodyFile && c.BodyFile == "-" {
		if err := rt.StdinGuard.Claim("`--body-file -`"); err != nil {
			return err
		}
	}
	if hasBaseFile && c.BaseFile == "-" {
		if err := rt.StdinGuard.Claim("`--base-file -`"); err != nil {
			return err
		}
	}

	// Validate scalar input syntax locally.
	var parsedPriority int
	if hasPriority {
		p, pErr := parsePriority(c.Priority)
		if pErr != nil {
			return pErr
		}
		parsedPriority = p
	}
	var parsedEstimate int
	if hasEstimate {
		est, eErr := strconv.Atoi(strings.TrimSpace(c.Estimate))
		if eErr != nil {
			return clierr.Validation(fmt.Sprintf("Invalid `--estimate` value %q: expected integer.", c.Estimate), "")
		}
		parsedEstimate = est
	}
	if hasDueDate {
		if _, dErr := time.Parse("2006-01-02", c.DueDate); dErr != nil {
			return clierr.Validation(fmt.Sprintf("Invalid `--due-date` %q: expected YYYY-MM-DD.", c.DueDate), "")
		}
	}

	// Full long-text or full collection replacement requires an explicit guard (unless --edit captures the pre-edit snapshot).
	fullBodyChange := hasBody || hasBodyFile || c.Edit
	if (hasBody || hasBodyFile) && !c.Unprotected && !hasBaseFile && ifMatchMap["description"] == "" {
		return clierr.Validation(
			"Updating `description` requires `--if-match description=<token>`, `--base-file <path|->`, or `--unprotected`.",
			"Read the issue first with `linear issue get <id> --json` and pass `meta.hashes.description` to `--if-match`.",
		)
	}
	if hasLabel && !c.Unprotected && !hasBaseFile {
		return clierr.Validation(
			"Full label replacement (`--label`) requires `--base-file <path|->` or `--unprotected`.",
			"Use incremental `--add-label`/`--remove-label` to update labels without a basis file.",
		)
	}

	anyChange := hasTitle || fullBodyChange || hasReplaceOld || hasPriority || hasEstimate || c.ClearEstimate ||
		hasDueDate || c.ClearDueDate || hasState || hasAssignee || c.Unassign || hasTeam ||
		hasProject || c.ClearProject || hasParent || c.ClearParent || hasMilestone || c.ClearMilestone ||
		hasCycle || c.ClearCycle || hasLabel || hasAddLabel || hasRemoveLabel
	if !anyChange {
		return clierr.Validation("No fields specified to update.", "Pass at least one field flag such as `--title`, `--priority`, or `--body`.")
	}

	// Read local files before auth/network.
	var baseDoc *basis.BaseDocument
	if hasBaseFile {
		var rawBase []byte
		if c.BaseFile == "-" {
			rawBase, err = rt.StdinGuard.Read("`--base-file -`")
		} else {
			rawBase, err = os.ReadFile(c.BaseFile)
		}
		if err != nil {
			return clierr.Validation(fmt.Sprintf("Failed to read `--base-file` %q: %v", c.BaseFile, err), "")
		}
		baseDoc, err = basis.ParseBaseDocument(rawBase)
		if err != nil {
			return err
		}
	}

	var desiredBody string
	if hasBody {
		// Verbatim: NEVER interpret `@file` or `-`.
		desiredBody = c.Body
	} else if hasBodyFile {
		var rawBody []byte
		if c.BodyFile == "-" {
			rawBody, err = rt.StdinGuard.Read("`--body-file -`")
		} else {
			rawBody, err = os.ReadFile(c.BodyFile)
		}
		if err != nil {
			return clierr.Validation(fmt.Sprintf("Failed to read `--body-file` %q: %v", c.BodyFile, err), "")
		}
		if !utf8.Valid(rawBody) {
			return clierr.Validation(fmt.Sprintf("Invalid UTF-8 bytes in `--body-file` %q.", c.BodyFile), "Encode text files as valid UTF-8.")
		}
		desiredBody = string(rawBody)
	}

	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}

	// 2. Initial narrow read.
	snap, err := fetchIssueSnapshot(rt.InflightCtx, client, targetID)
	if err != nil {
		return err
	}
	if err := checkIssueWritable(snap); err != nil {
		return err
	}

	// 3. Resolve named references or editor session (triggers mandatory final narrow read afterwards).
	didLookup := false
	if c.Edit {
		initial := ""
		if snap.Record.Description != nil {
			initial = *snap.Record.Description
		}
		if !c.Unprotected && !hasBaseFile && ifMatchMap["description"] == "" {
			ifMatchMap["description"] = snap.descriptionToken()
		}
		edited, _, eErr := readTextInput(rt, "body", false, "", false, "", true, initial)
		if eErr != nil {
			return eErr
		}
		desiredBody = edited
		didLookup = true
	}
	targetTeamID := ""
	if snap.Record.Team != nil {
		targetTeamID = snap.Record.Team.ID
	}
	var resolvedTeamID, resolvedStateID, resolvedAssigneeID, resolvedProjectID, resolvedParentID, resolvedMilestoneID, resolvedCycleID string
	var resolvedLabels, resolvedAddLabels, resolvedRemoveLabels []string

	if hasTeam {
		id, err := resolveTeamID(rt.InflightCtx, client, c.Team)
		if err != nil {
			return err
		}
		resolvedTeamID = id
		targetTeamID = id
		didLookup = true
	}
	if hasState {
		id, err := resolveStateID(rt.InflightCtx, client, targetTeamID, c.State)
		if err != nil {
			return err
		}
		resolvedStateID = id
		didLookup = true
	}
	if hasAssignee {
		id, err := resolveUserID(rt.InflightCtx, client, c.Assignee)
		if err != nil {
			return err
		}
		resolvedAssigneeID = id
		didLookup = true
	}
	var checkedProjectID, checkedTeamID string
	if hasProject {
		id, err := resolveProjectID(rt.InflightCtx, client, c.Project)
		if err != nil {
			return err
		}
		if err := verifyProjectTeamMembership(rt.InflightCtx, client, id, targetTeamID); err != nil {
			return err
		}
		resolvedProjectID = id
		checkedProjectID = id
		checkedTeamID = targetTeamID
		didLookup = true
	} else if hasTeam && !c.ClearProject && snap.Record.Project != nil {
		if err := verifyProjectTeamMembership(rt.InflightCtx, client, snap.Record.Project.ID, targetTeamID); err != nil {
			return err
		}
		checkedProjectID = snap.Record.Project.ID
		checkedTeamID = targetTeamID
		didLookup = true
	}
	if hasParent {
		parentSnap, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Parent)
		if err != nil {
			return err
		}
		resolvedParentID = parentSnap.Record.ID
		didLookup = true
	}
	var milestoneSourceProjectID string
	if hasMilestone {
		projID := resolvedProjectID
		if projID == "" && snap.Record.Project != nil {
			projID = snap.Record.Project.ID
		}
		if projID == "" {
			return clierr.Validation("Cannot set `--milestone` on an issue with no project.", "Pass `--project` or assign the issue to a project first.")
		}
		milestoneSourceProjectID = projID
		id, err := resolveMilestoneID(rt.InflightCtx, client, projID, c.Milestone)
		if err != nil {
			return err
		}
		resolvedMilestoneID = id
		didLookup = true
	}
	if hasCycle {
		id, err := resolveCycleID(rt.InflightCtx, client, targetTeamID, c.Cycle)
		if err != nil {
			return err
		}
		resolvedCycleID = id
		didLookup = true
	}
	if hasLabel {
		ids, err := resolveLabelIDs(rt.InflightCtx, client, targetTeamID, c.Label)
		if err != nil {
			return err
		}
		resolvedLabels = ids
		didLookup = true
	}
	if hasAddLabel {
		ids, err := resolveLabelIDs(rt.InflightCtx, client, targetTeamID, c.AddLabel)
		if err != nil {
			return err
		}
		resolvedAddLabels = ids
		didLookup = true
	}
	if hasRemoveLabel {
		ids, err := resolveLabelIDs(rt.InflightCtx, client, targetTeamID, c.RemoveLabel)
		if err != nil {
			return err
		}
		resolvedRemoveLabels = ids
		didLookup = true
	}
	if len(resolvedAddLabels) > 0 && len(resolvedRemoveLabels) > 0 {
		rmSet := make(map[string]struct{}, len(resolvedRemoveLabels))
		for _, id := range resolvedRemoveLabels {
			rmSet[strings.ToLower(id)] = struct{}{}
		}
		for _, id := range resolvedAddLabels {
			if _, overlap := rmSet[strings.ToLower(id)]; overlap {
				return clierr.Validation(fmt.Sprintf("Label %q cannot be both added and removed in the same update.", id), "Remove the overlapping label from `--add-label` or `--remove-label`.")
			}
		}
	}

	// Defense #4: Final narrow read whenever any intermediate lookup occurred.
	if didLookup {
		snap, err = fetchIssueSnapshot(rt.InflightCtx, client, snap.Record.ID)
		if err != nil {
			return err
		}
		if err := checkIssueWritable(snap); err != nil {
			return err
		}
		if hasMilestone && !hasProject {
			curProjID := ""
			if snap.Record.Project != nil {
				curProjID = snap.Record.Project.ID
			}
			if curProjID != milestoneSourceProjectID {
				return clierr.Conflict(
					"Issue moved to a different project while resolving `--milestone`.",
					"Re-run the update against the issue's current project.",
				).WithDetails(map[string]any{"fields": []string{"project", "milestone"}})
			}
		}
		if !hasTeam && (hasState || hasCycle || hasLabel || hasAddLabel || hasRemoveLabel || checkedTeamID != "") {
			if snap.Record.Team != nil && !strings.EqualFold(snap.Record.Team.ID, targetTeamID) {
				return clierr.Conflict(
					"Issue moved to a different team while resolving team-scoped references.",
					"Re-run the update against the issue's current team.",
				).WithDetails(map[string]any{"fields": []string{"team"}})
			}
		}
		if hasTeam && !hasProject && !c.ClearProject {
			curProjID := ""
			if snap.Record.Project != nil {
				curProjID = snap.Record.Project.ID
			}
			if curProjID != "" && !strings.EqualFold(curProjID, checkedProjectID) {
				return clierr.Conflict(
					"Issue project changed while checking target team membership.",
					"Re-run the update against the issue's current project, or pass `--clear-project`.",
				).WithDetails(map[string]any{"fields": []string{"project", "team"}})
			}
		}
	}

	// 4. Verify observed-value guards against the final observed snapshot.
	if baseDoc != nil {
		if err := baseDoc.ValidateBinding(snap.Org.ID, snap.Record.ID); err != nil {
			return err
		}
	}
	if tok, ok := ifMatchMap["description"]; ok {
		currentTok := snap.descriptionToken()
		if tok != currentTok {
			return clierr.Conflict(
				"Field \"description\" changed since the provided `--if-match` token.",
				"Re-read the issue with `linear issue get <id> --json` and retry with the latest `meta.hashes.description`.",
			).WithDetails(map[string]any{"fields": []string{"description"}})
		}
	}
	for field := range ifMatchMap {
		if field != "description" {
			return clierr.Validation(
				fmt.Sprintf("Unsupported `--if-match` field %q for Issue.", field),
				"Use `--if-match description=<token>` for long text, or `--expect <field>=<value>` for discrete fields.",
			)
		}
	}
	if err := verifyExpectFlags(snap, expectMap); err != nil {
		return err
	}
	if baseDoc != nil {
		var checkFields []string
		if fullBodyChange {
			checkFields = append(checkFields, "description")
		}
		if hasLabel {
			checkFields = append(checkFields, "labels")
		}
		if hasMilestone && !hasProject {
			checkFields = append(checkFields, "project")
		}
		checkFields = append(checkFields, c.ExpectField...)
		if err := verifyBaseFields(snap, baseDoc, checkFields); err != nil {
			return err
		}
	}

	// 5. Compute minimal diff (`write` vs `unchanged`) using typed four-state input.
	var input issueUpdateInput
	var changes []changeEntry
	expectedScalars := map[string]any{}
	var expectedDescription *string
	hasExpectedDesc := false
	recordChange := func(field string, write bool, val any) {
		v := "unchanged"
		if write {
			v = "write"
		}
		entry := changeEntry{Field: field, Verdict: v}
		if c.IncludeValues {
			entry.Value = val
		}
		changes = append(changes, entry)
	}

	if hasTitle {
		same := snap.Record.Title == c.Title
		recordChange("title", !same, c.Title)
		if !same {
			input.Title = types.Some(c.Title)
			expectedScalars["title"] = c.Title
		}
	}
	if fullBodyChange {
		cur := ""
		hasCur := snap.Record.Description != nil
		if hasCur {
			cur = *snap.Record.Description
		}
		// Exact byte comparison before write (never normalize pre-write guards).
		same := hasCur && cur == desiredBody
		recordChange("description", !same, desiredBody)
		if !same {
			input.Description = types.ValueOf(desiredBody)
			cp := desiredBody
			expectedDescription = &cp
			hasExpectedDesc = true
		}
	} else if hasReplaceOld {
		cur := ""
		if snap.Record.Description != nil {
			cur = *snap.Record.Description
		}
		count := strings.Count(cur, c.ReplaceOld)
		if count == 0 {
			return clierr.Conflict(
				"`--replace-old` did not match any text in `description`.",
				"Re-read the issue with `--json` and provide an exact unique substring.",
			).WithDetails(map[string]any{"fields": []string{"description"}, "matches": 0})
		}
		if count > 1 {
			return clierr.Conflict(
				fmt.Sprintf("`--replace-old` matched %d places in `description`; expected exactly 1.", count),
				"Include more surrounding context in `--replace-old` so the match is unique.",
			).WithDetails(map[string]any{"fields": []string{"description"}, "matches": count})
		}
		replaced := strings.Replace(cur, c.ReplaceOld, c.ReplaceNew, 1)
		same := replaced == cur
		recordChange("description", !same, replaced)
		if !same {
			input.Description = types.ValueOf(replaced)
			cp := replaced
			expectedDescription = &cp
			hasExpectedDesc = true
		}
	}
	if hasPriority {
		same := snap.Record.Priority == parsedPriority
		recordChange("priority", !same, parsedPriority)
		if !same {
			input.Priority = types.Some(parsedPriority)
			expectedScalars["priority"] = parsedPriority
		}
	}
	if hasEstimate {
		same := snap.Record.Estimate != nil && *snap.Record.Estimate == parsedEstimate
		recordChange("estimate", !same, parsedEstimate)
		if !same {
			input.Estimate = types.ValueOf(parsedEstimate)
			expectedScalars["estimate"] = parsedEstimate
		}
	} else if c.ClearEstimate {
		same := snap.Record.Estimate == nil
		recordChange("estimate", !same, nil)
		if !same {
			input.Estimate = types.NullOf[int]()
			expectedScalars["estimate"] = nil
		}
	}
	if hasDueDate {
		same := snap.Record.DueDate != nil && *snap.Record.DueDate == c.DueDate
		recordChange("dueDate", !same, c.DueDate)
		if !same {
			input.DueDate = types.ValueOf(c.DueDate)
			expectedScalars["dueDate"] = c.DueDate
		}
	} else if c.ClearDueDate {
		same := snap.Record.DueDate == nil
		recordChange("dueDate", !same, nil)
		if !same {
			input.DueDate = types.NullOf[string]()
			expectedScalars["dueDate"] = nil
		}
	}
	if hasTeam {
		cur := ""
		if snap.Record.Team != nil {
			cur = snap.Record.Team.ID
		}
		same := cur == resolvedTeamID
		recordChange("team", !same, resolvedTeamID)
		if !same {
			input.TeamID = types.Some(resolvedTeamID)
			expectedScalars["teamId"] = resolvedTeamID
		}
	}
	if hasState {
		cur := ""
		if snap.Record.State != nil {
			cur = snap.Record.State.ID
		}
		same := cur == resolvedStateID
		recordChange("state", !same, resolvedStateID)
		if !same {
			input.StateID = types.Some(resolvedStateID)
			expectedScalars["stateId"] = resolvedStateID
		}
	}
	if hasAssignee {
		cur := ""
		if snap.Record.Assignee != nil {
			cur = snap.Record.Assignee.ID
		}
		same := cur == resolvedAssigneeID
		recordChange("assignee", !same, resolvedAssigneeID)
		if !same {
			input.AssigneeID = types.ValueOf(resolvedAssigneeID)
			expectedScalars["assigneeId"] = resolvedAssigneeID
		}
	} else if c.Unassign {
		same := snap.Record.Assignee == nil
		recordChange("assignee", !same, nil)
		if !same {
			input.AssigneeID = types.NullOf[string]()
			expectedScalars["assigneeId"] = nil
		}
	}
	if hasProject {
		cur := ""
		if snap.Record.Project != nil {
			cur = snap.Record.Project.ID
		}
		same := cur == resolvedProjectID
		recordChange("project", !same, resolvedProjectID)
		if !same {
			input.ProjectID = types.ValueOf(resolvedProjectID)
			expectedScalars["projectId"] = resolvedProjectID
		}
	} else if c.ClearProject {
		same := snap.Record.Project == nil
		recordChange("project", !same, nil)
		if !same {
			input.ProjectID = types.NullOf[string]()
			expectedScalars["projectId"] = nil
		}
		if snap.Record.ProjectMilestone != nil && !c.ClearMilestone {
			recordChange("milestone", true, nil)
			input.ProjectMilestoneID = types.NullOf[string]()
			expectedScalars["projectMilestoneId"] = nil
		}
	}
	if hasParent {
		cur := ""
		if snap.Record.Parent != nil {
			cur = snap.Record.Parent.ID
		}
		same := cur == resolvedParentID
		recordChange("parent", !same, resolvedParentID)
		if !same {
			input.ParentID = types.ValueOf(resolvedParentID)
			expectedScalars["parentId"] = resolvedParentID
		}
	} else if c.ClearParent {
		same := snap.Record.Parent == nil
		recordChange("parent", !same, nil)
		if !same {
			input.ParentID = types.NullOf[string]()
			expectedScalars["parentId"] = nil
		}
	}
	if hasMilestone {
		cur := ""
		if snap.Record.ProjectMilestone != nil {
			cur = snap.Record.ProjectMilestone.ID
		}
		same := cur == resolvedMilestoneID
		recordChange("milestone", !same, resolvedMilestoneID)
		if !same {
			input.ProjectMilestoneID = types.ValueOf(resolvedMilestoneID)
			expectedScalars["projectMilestoneId"] = resolvedMilestoneID
		}
	} else if c.ClearMilestone {
		same := snap.Record.ProjectMilestone == nil
		recordChange("milestone", !same, nil)
		if !same {
			input.ProjectMilestoneID = types.NullOf[string]()
			expectedScalars["projectMilestoneId"] = nil
		}
	}
	if hasCycle {
		cur := ""
		if snap.Record.Cycle != nil {
			cur = snap.Record.Cycle.ID
		}
		same := cur == resolvedCycleID
		recordChange("cycle", !same, resolvedCycleID)
		if !same {
			input.CycleID = types.ValueOf(resolvedCycleID)
			expectedScalars["cycleId"] = resolvedCycleID
		}
	} else if c.ClearCycle {
		same := snap.Record.Cycle == nil
		recordChange("cycle", !same, nil)
		if !same {
			input.CycleID = types.NullOf[string]()
			expectedScalars["cycleId"] = nil
		}
	}
	if hasLabel {
		same := types.SetEqual(snap.Record.labelIDs(), resolvedLabels)
		recordChange("labels", !same, resolvedLabels)
		if !same {
			input.LabelIDs = types.Some(resolvedLabels)
			expectedScalars["labelIds"] = types.UniqueSorted(resolvedLabels)
		}
	}
	if hasAddLabel {
		curSet := snap.Record.labelIDs()
		var missing []string
		for _, id := range types.UniqueSorted(resolvedAddLabels) {
			if !slices.Contains(curSet, id) {
				missing = append(missing, id)
			}
		}
		recordChange("addedLabels", len(missing) > 0, missing)
		if len(missing) > 0 {
			input.AddedLabelIDs = types.Some(missing)
			expectedScalars["addedLabelIds"] = missing
		}
	}
	if hasRemoveLabel {
		curSet := snap.Record.labelIDs()
		var present []string
		for _, id := range types.UniqueSorted(resolvedRemoveLabels) {
			if slices.Contains(curSet, id) {
				present = append(present, id)
			}
		}
		recordChange("removedLabels", len(present) > 0, present)
		if len(present) > 0 {
			input.RemovedLabelIDs = types.Some(present)
			expectedScalars["removedLabelIds"] = present
		}
	}

	inputMap, err := types.InputToMap(input)
	if err != nil {
		return clierr.Wrap(clierr.InternalError, "Failed to serialize IssueUpdateInput.", "", err)
	}
	if len(inputMap) == 0 {
		summary := issueSummary(&snap.Record)
		if rt.Root.JSON {
			return output.EmitJSON(rt.Stdout, map[string]any{
				"ok":      true,
				"effect":  clierr.EffectNone,
				"data":    summary,
				"changes": changes,
			}, rt.outputOptions(false))
		}
		if !rt.Root.Quiet {
			_, _ = fmt.Fprintf(rt.Stdout, "No changes for %s\n", snap.Record.Identifier)
		}
		return nil
	}

	// 6. Dispatch mutation using the resolved UUID.
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query: issueUpdateMutation,
		Variables: map[string]any{
			"id":    snap.Record.ID,
			"input": inputMap,
		},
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
		IssueUpdate *struct {
			Success bool `json:"success"`
			Issue   *struct {
				ID         string `json:"id"`
				Identifier string `json:"identifier"`
				Title      string `json:"title"`
				Priority   int    `json:"priority"`
				UpdatedAt  string `json:"updatedAt"`
			} `json:"issue"`
		} `json:"issueUpdate"`
	}
	if err := raw.DecodeData(&mData); err != nil || mData.IssueUpdate == nil || !mData.IssueUpdate.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(
			clierr.GraphQLError,
			"Issue update mutation receipt was not confirmed.",
			"Re-read the issue before retrying this write.",
		).WithEffect(clierr.EffectUnknown)
	}

	// Mutation is confirmed on Linear from this point on.
	rt.recordEffect(clierr.EffectApplied)

	if mData.IssueUpdate.Issue == nil || mData.IssueUpdate.Issue.ID == "" || !strings.EqualFold(mData.IssueUpdate.Issue.ID, snap.Record.ID) || len(raw.Errors) > 0 {
		msg := "Issue update succeeded, but the receipt payload was incomplete or mismatched."
		if len(raw.Errors) > 0 {
			msg = raw.Errors[0].Message
		}
		return clierr.New(clierr.VerificationError, msg, "").WithEffect(clierr.EffectApplied)
	}

	// 7. Read-back verification with directional Markdown comparator for `description`.
	verStatus, normFields, diffFields, verifySnap, verErr := verifyIssueWrite(rt.InflightCtx, client, snap.Record.ID, expectedScalars, hasExpectedDesc, expectedDescription)
	if verStatus != "verified" {
		msg := fmt.Sprintf("Issue update applied, but read-back verification returned %q.", verStatus)
		details := map[string]any{
			"status":          verStatus,
			"differentFields": diffFields,
		}
		if verErr != nil {
			msg = fmt.Sprintf("Issue update applied, but read-back verification returned %q: %v", verStatus, verErr)
			details["cause"] = verErr.Error()
		}
		return clierr.New(
			clierr.VerificationError,
			msg,
			"Re-read the issue to inspect the stored fields before retrying.",
		).WithEffect(clierr.EffectApplied).WithDetails(details)
	}

	summary := map[string]any{
		"id":         mData.IssueUpdate.Issue.ID,
		"identifier": mData.IssueUpdate.Issue.Identifier,
		"title":      mData.IssueUpdate.Issue.Title,
		"priority":   mData.IssueUpdate.Issue.Priority,
		"updatedAt":  mData.IssueUpdate.Issue.UpdatedAt,
	}
	if verifySnap != nil {
		summary = issueSummary(&verifySnap.Record)
	}
	verification := map[string]any{"status": "verified"}
	if len(normFields) > 0 {
		verification["normalizedFields"] = normFields
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"ok":           true,
			"effect":       clierr.EffectApplied,
			"data":         summary,
			"changes":      changes,
			"verification": verification,
		}, rt.outputOptions(false))
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, summary["identifier"])
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Updated %s: %s\n", summary["identifier"], summary["title"])
	return err
}

func issueSummary(r *issueRecord) map[string]any {
	return map[string]any{
		"id":         r.ID,
		"identifier": r.Identifier,
		"title":      r.Title,
		"priority":   r.Priority,
		"updatedAt":  r.UpdatedAt,
	}
}

func checkIssueWritable(snap *issueSnapshot) error {
	if snap.Record.Trashed != nil && *snap.Record.Trashed {
		return clierr.Conflict(
			fmt.Sprintf("Issue %s is in the trash and cannot be updated.", snap.Record.Identifier),
			"Restore the issue in Linear before updating it.",
		)
	}
	if snap.Record.ArchivedAt != nil && *snap.Record.ArchivedAt != "" {
		return clierr.Conflict(
			fmt.Sprintf("Issue %s is archived and cannot be updated.", snap.Record.Identifier),
			"Unarchive the issue before updating it.",
		)
	}
	return nil
}

func verifyIssueWrite(
	parentCtx context.Context,
	client *graphql.Client,
	issueID string,
	expectedScalars map[string]any,
	hasExpectedDesc bool,
	expectedDesc *string,
) (status string, normalized []string, different []string, lastSnap *issueSnapshot, lastErr error) {
	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	defer cancel()

	checkOnce := func() (string, []string, []string, *issueSnapshot, error) {
		s, err := fetchIssueSnapshot(ctx, client, issueID)
		if err != nil {
			return "unavailable", nil, nil, nil, err
		}
		var norm, diff []string
		if hasExpectedDesc && expectedDesc != nil {
			if s.Record.Description == nil {
				diff = append(diff, "description")
			} else {
				switch markdown.Compare(*expectedDesc, *s.Record.Description) {
				case markdown.Exact:
				case markdown.Normalized:
					norm = append(norm, "description")
				default:
					diff = append(diff, "description")
				}
			}
		}
		for k, want := range expectedScalars {
			if !matchesExpectedIssueField(&s.Record, k, want) {
				diff = append(diff, k)
			}
		}
		if len(diff) > 0 {
			return "different", norm, diff, s, nil
		}
		return "verified", norm, nil, s, nil
	}

	status, normalized, different, lastSnap, lastErr = checkOnce()
	for _, wait := range readBackWaits {
		if status != "different" || ctx.Err() != nil {
			break
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return status, normalized, different, lastSnap, ctx.Err()
		}
		status, normalized, different, lastSnap, lastErr = checkOnce()
	}
	return status, normalized, different, lastSnap, lastErr
}

func matchesExpectedIssueField(r *issueRecord, key string, want any) bool {
	switch key {
	case "title":
		return r.Title == want
	case "priority":
		return r.Priority == want
	case "estimate":
		if want == nil {
			return r.Estimate == nil
		}
		return r.Estimate != nil && *r.Estimate == want
	case "dueDate":
		if want == nil {
			return r.DueDate == nil
		}
		return r.DueDate != nil && *r.DueDate == want
	case "teamId":
		return r.Team != nil && r.Team.ID == want
	case "stateId":
		return r.State != nil && r.State.ID == want
	case "assigneeId":
		if want == nil {
			return r.Assignee == nil
		}
		return r.Assignee != nil && r.Assignee.ID == want
	case "projectId":
		if want == nil {
			return r.Project == nil
		}
		return r.Project != nil && r.Project.ID == want
	case "parentId":
		if want == nil {
			return r.Parent == nil
		}
		return r.Parent != nil && r.Parent.ID == want
	case "projectMilestoneId":
		if want == nil {
			return r.ProjectMilestone == nil
		}
		return r.ProjectMilestone != nil && r.ProjectMilestone.ID == want
	case "cycleId":
		if want == nil {
			return r.Cycle == nil
		}
		return r.Cycle != nil && r.Cycle.ID == want
	case "labelIds":
		return types.SetEqual(r.labelIDs(), want.([]string))
	case "addedLabelIds":
		cur := r.labelIDs()
		for _, id := range want.([]string) {
			if !slices.Contains(cur, id) {
				return false
			}
		}
		return true
	case "removedLabelIds":
		cur := r.labelIDs()
		for _, id := range want.([]string) {
			if slices.Contains(cur, id) {
				return false
			}
		}
		return true
	}
	return false
}

func verifyExpectFlags(snap *issueSnapshot, expects map[string]string) error {
	var conflicts []string
	for field, want := range expects {
		actual, ok := discreteIssueFieldString(&snap.Record, field)
		if !ok {
			return clierr.Validation(fmt.Sprintf("Unsupported `--expect` field %q for Issue.", field), "")
		}
		if field == "priority" {
			if p, err := parsePriority(want); err == nil {
				want = strconv.Itoa(p)
			}
		}
		if actual != want {
			conflicts = append(conflicts, field)
		}
	}
	if len(conflicts) > 0 {
		slices.Sort(conflicts)
		return clierr.Conflict(
			fmt.Sprintf("Expected field value mismatch on: %s.", strings.Join(conflicts, ", ")),
			"Re-read the issue with `--json` and update `--expect` values.",
		).WithDetails(map[string]any{"fields": conflicts})
	}
	return nil
}

func discreteIssueFieldString(r *issueRecord, field string) (string, bool) {
	switch field {
	case "title":
		return r.Title, true
	case "priority":
		return strconv.Itoa(r.Priority), true
	case "estimate":
		if r.Estimate == nil {
			return "null", true
		}
		return strconv.Itoa(*r.Estimate), true
	case "dueDate":
		if r.DueDate == nil {
			return "null", true
		}
		return *r.DueDate, true
	case "state":
		if r.State == nil {
			return "null", true
		}
		return r.State.Name, true
	case "team":
		if r.Team == nil {
			return "null", true
		}
		return r.Team.Key, true
	case "assignee":
		if r.Assignee == nil {
			return "null", true
		}
		return r.Assignee.ID, true
	case "project":
		if r.Project == nil {
			return "null", true
		}
		return r.Project.ID, true
	case "parent":
		if r.Parent == nil {
			return "null", true
		}
		return r.Parent.Identifier, true
	case "milestone":
		if r.ProjectMilestone == nil {
			return "null", true
		}
		return r.ProjectMilestone.ID, true
	case "cycle":
		if r.Cycle == nil {
			return "null", true
		}
		return r.Cycle.ID, true
	default:
		return "", false
	}
}

func verifyBaseFields(snap *issueSnapshot, baseDoc *basis.BaseDocument, fields []string) error {
	var conflicts []string
	for _, field := range types.UniqueSorted(fields) {
		switch field {
		case "description":
			baseVal, present, err := baseDoc.Data.Decode("description")
			if err != nil || !present {
				return clierr.Validation("`--base-file` is missing `data.description`.", "")
			}
			curVal, curPresent, _ := snap.Fields.Decode("description")
			if !curPresent || !types.SemanticEqual(baseVal, curVal) {
				conflicts = append(conflicts, "description")
			}
		case "labels":
			rawBase, ok := baseDoc.Data["labels"]
			if !ok {
				return clierr.Validation("`--base-file` is missing `data.labels`.", "")
			}
			var baseLabels struct {
				Nodes []struct {
					ID string `json:"id"`
				} `json:"nodes"`
			}
			if err := json.Unmarshal(rawBase, &baseLabels); err != nil {
				return clierr.Validation("Invalid `data.labels` in `--base-file`.", "")
			}
			ids := make([]string, 0, len(baseLabels.Nodes))
			for _, n := range baseLabels.Nodes {
				ids = append(ids, n.ID)
			}
			if !types.SetEqual(ids, snap.Record.labelIDs()) {
				conflicts = append(conflicts, "labels")
			}
		default:
			key := field
			if key == "milestone" {
				key = "projectMilestone"
			}
			baseVal, present, err := baseDoc.Data.Decode(key)
			if err != nil || !present {
				return clierr.Validation(fmt.Sprintf("`--base-file` is missing `data.%s`.", key), "")
			}
			curVal, curPresent, _ := snap.Fields.Decode(key)
			if !curPresent || !types.SemanticEqual(extractIDOrScalar(baseVal), extractIDOrScalar(curVal)) {
				conflicts = append(conflicts, field)
			}
		}
	}
	if len(conflicts) > 0 {
		return clierr.Conflict(
			fmt.Sprintf("Field(s) changed since `--base-file`: %s.", strings.Join(conflicts, ", ")),
			"Re-read the issue with `linear issue get <id> --json` and retry with the updated snapshot.",
		).WithDetails(map[string]any{"fields": conflicts})
	}
	return nil
}

func extractIDOrScalar(v any) any {
	if m, ok := v.(map[string]any); ok {
		if id, hasID := m["id"]; hasID {
			return id
		}
	}
	return v
}

func parsePriority(raw string) (int, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "none":
		return 0, nil
	case "1", "urgent":
		return 1, nil
	case "2", "high":
		return 2, nil
	case "3", "medium":
		return 3, nil
	case "4", "low":
		return 4, nil
	default:
		return 0, clierr.Validation(
			fmt.Sprintf("Invalid `--priority` value %q.", raw),
			"Use 0-4 or one of: none, urgent, high, medium, low.",
		)
	}
}

// ---------------------------------------------------------------------------
// Reference resolvers (all scoped to the active target team where applicable)

func resolveTeamID(ctx context.Context, client *graphql.Client, ref string) (string, error) {
	raw, err := client.Do(ctx, graphql.Request{
		Query:     `query LookupTeam($id: String!) { team(id: $id) { id key } }`,
		Variables: map[string]any{"id": ref},
	})
	if err != nil {
		return "", err
	}
	if len(raw.Errors) > 0 {
		return "", clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
	}
	var data struct {
		Team *struct {
			ID string `json:"id"`
		} `json:"team"`
	}
	if err := raw.DecodeData(&data); err != nil || data.Team == nil {
		return "", clierr.NotFound(fmt.Sprintf("Team %q not found.", ref), "")
	}
	return data.Team.ID, nil
}

func resolveStateID(ctx context.Context, client *graphql.Client, teamID, ref string) (string, error) {
	var cursor *string
	seenStateCursors := map[string]struct{}{}
	for {
		raw, err := client.Do(ctx, graphql.Request{
			Query: `query TeamStates($id: String!, $after: String) {
  team(id: $id) {
    states(first: 100, after: $after) {
      nodes { id name }
      pageInfo { hasNextPage endCursor }
    }
  }
}`,
			Variables: map[string]any{"id": teamID, "after": cursor},
		})
		if err != nil {
			return "", err
		}
		if len(raw.Errors) > 0 {
			return "", clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			Team *struct {
				States struct {
					Nodes []struct {
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"nodes"`
					PageInfo struct {
						HasNextPage bool    `json:"hasNextPage"`
						EndCursor   *string `json:"endCursor"`
					} `json:"pageInfo"`
				} `json:"states"`
			} `json:"team"`
		}
		if err := raw.DecodeData(&data); err != nil || data.Team == nil {
			return "", clierr.NotFound(fmt.Sprintf("Workflow state %q not found.", ref), "")
		}
		for _, s := range data.Team.States.Nodes {
			if strings.EqualFold(s.ID, ref) || strings.EqualFold(s.Name, ref) {
				return s.ID, nil
			}
		}
		next, more, cErr := nextCursorStrict(data.Team.States.PageInfo.HasNextPage, data.Team.States.PageInfo.EndCursor, seenStateCursors, "team.states")
		if cErr != nil {
			return "", cErr
		}
		if !more {
			break
		}
		cursor = next
	}
	return "", clierr.NotFound(fmt.Sprintf("Workflow state %q not found in target team.", ref), "")
}

func resolveUserID(ctx context.Context, client *graphql.Client, ref string) (string, error) {
	if strings.EqualFold(ref, "self") || strings.EqualFold(ref, "me") {
		raw, err := client.Do(ctx, graphql.Request{Query: `query { viewer { id } }`})
		if err != nil {
			return "", err
		}
		if len(raw.Errors) > 0 {
			return "", clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			Viewer struct {
				ID string `json:"id"`
			} `json:"viewer"`
		}
		if err := raw.DecodeData(&data); err != nil || data.Viewer.ID == "" {
			return "", clierr.NotFound("Could not resolve viewer.", "")
		}
		return data.Viewer.ID, nil
	}
	if uuidRe.MatchString(ref) {
		raw, err := client.Do(ctx, graphql.Request{
			Query:     `query LookupUser($id: String!) { user(id: $id) { id } }`,
			Variables: map[string]any{"id": ref},
		})
		if err != nil {
			return "", err
		}
		if len(raw.Errors) > 0 {
			return "", clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			User *struct {
				ID string `json:"id"`
			} `json:"user"`
		}
		if err := raw.DecodeData(&data); err != nil || data.User == nil {
			return "", clierr.NotFound(fmt.Sprintf("User %q not found.", ref), "")
		}
		return data.User.ID, nil
	}
	var cursor *string
	seenCursors := map[string]struct{}{}
	var emailMatches, displayMatches, nameMatches []string
	for {
		raw, err := client.Do(ctx, graphql.Request{
			Query: `query UsersPage($after: String) {
  users(first: 100, after: $after) {
    nodes { id name displayName email }
    pageInfo { hasNextPage endCursor }
  }
}`,
			Variables: map[string]any{"after": cursor},
		})
		if err != nil {
			return "", err
		}
		if len(raw.Errors) > 0 {
			return "", clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			Users struct {
				Nodes []struct {
					ID          string `json:"id"`
					Name        string `json:"name"`
					DisplayName string `json:"displayName"`
					Email       string `json:"email"`
				} `json:"nodes"`
				PageInfo struct {
					HasNextPage bool    `json:"hasNextPage"`
					EndCursor   *string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"users"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return "", clierr.Wrap(clierr.GraphQLError, "Invalid users response.", "", err)
		}
		for _, u := range data.Users.Nodes {
			if strings.EqualFold(u.Email, ref) {
				emailMatches = append(emailMatches, u.ID)
			} else if strings.EqualFold(u.DisplayName, ref) {
				displayMatches = append(displayMatches, u.ID)
			} else if strings.EqualFold(u.Name, ref) {
				nameMatches = append(nameMatches, u.ID)
			}
		}
		next, more, cErr := nextCursorStrict(data.Users.PageInfo.HasNextPage, data.Users.PageInfo.EndCursor, seenCursors, "users")
		if cErr != nil {
			return "", cErr
		}
		if !more {
			break
		}
		cursor = next
	}
	matches := emailMatches
	if len(matches) == 0 {
		matches = displayMatches
	}
	if len(matches) == 0 {
		matches = nameMatches
	}
	if len(matches) == 0 {
		return "", clierr.NotFound(fmt.Sprintf("User %q not found.", ref), "")
	}
	if len(matches) > 1 {
		return "", clierr.New(clierr.AmbiguousError, fmt.Sprintf("Multiple users matched %q.", ref), "Pass the user's exact email or UUID.")
	}
	return matches[0], nil
}

func resolveProjectID(ctx context.Context, client *graphql.Client, ref string) (string, error) {
	norm, urlWS := parseProjectRef(ref)
	if urlWS != "" {
		activeWS, err := fetchActiveOrgURLKey(ctx, client)
		if err != nil {
			return "", err
		}
		if err := checkWorkspaceURLMatch(ref, urlWS, activeWS); err != nil {
			return "", err
		}
	}
	ref = norm
	if uuidRe.MatchString(ref) {
		raw, err := client.Do(ctx, graphql.Request{
			Query:     `query LookupProject($id: String!) { project(id: $id) { id } }`,
			Variables: map[string]any{"id": ref},
		})
		if err != nil {
			return "", err
		}
		if len(raw.Errors) > 0 {
			return "", clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			Project *struct {
				ID string `json:"id"`
			} `json:"project"`
		}
		if err := raw.DecodeData(&data); err != nil || data.Project == nil {
			return "", clierr.NotFound(fmt.Sprintf("Project %q not found.", ref), "")
		}
		return data.Project.ID, nil
	}
	var cursor *string
	seenCursors := map[string]struct{}{}
	var matches []string
	for {
		raw, err := client.Do(ctx, graphql.Request{
			Query: `query ProjectsPage($after: String) {
  projects(first: 100, after: $after) {
    nodes { id slugId name }
    pageInfo { hasNextPage endCursor }
  }
}`,
			Variables: map[string]any{"after": cursor},
		})
		if err != nil {
			return "", err
		}
		if len(raw.Errors) > 0 {
			return "", clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			Projects struct {
				Nodes []struct {
					ID     string `json:"id"`
					SlugID string `json:"slugId"`
					Name   string `json:"name"`
				} `json:"nodes"`
				PageInfo struct {
					HasNextPage bool    `json:"hasNextPage"`
					EndCursor   *string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"projects"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return "", clierr.Wrap(clierr.GraphQLError, "Invalid projects response.", "", err)
		}
		for _, p := range data.Projects.Nodes {
			if strings.EqualFold(p.SlugID, ref) || strings.EqualFold(p.Name, ref) {
				matches = append(matches, p.ID)
			}
		}
		next, more, cErr := nextCursorStrict(data.Projects.PageInfo.HasNextPage, data.Projects.PageInfo.EndCursor, seenCursors, "projects")
		if cErr != nil {
			return "", cErr
		}
		if !more {
			break
		}
		cursor = next
	}
	if len(matches) == 0 {
		return "", clierr.NotFound(fmt.Sprintf("Project %q not found.", ref), "")
	}
	if len(matches) > 1 {
		return "", clierr.New(clierr.AmbiguousError, fmt.Sprintf("Multiple projects matched %q.", ref), "Pass the project's UUID or slugId.")
	}
	return matches[0], nil
}

func verifyProjectTeamMembership(ctx context.Context, client *graphql.Client, projectID, teamID string) error {
	if projectID == "" || teamID == "" {
		return nil
	}
	var cursor *string
	seenCursors := map[string]struct{}{}
	for {
		raw, err := client.Do(ctx, graphql.Request{
			Query: `query ProjectTeamsCheck($id: String!, $after: String) {
  project(id: $id) {
    id
    teams(first: 100, after: $after) {
      nodes { id }
      pageInfo { hasNextPage endCursor }
    }
  }
}`,
			Variables: map[string]any{"id": projectID, "after": cursor},
		})
		if err != nil {
			return err
		}
		if len(raw.Errors) > 0 {
			return clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			Project *struct {
				ID    string `json:"id"`
				Teams struct {
					Nodes []struct {
						ID string `json:"id"`
					} `json:"nodes"`
					PageInfo struct {
						HasNextPage bool    `json:"hasNextPage"`
						EndCursor   *string `json:"endCursor"`
					} `json:"pageInfo"`
				} `json:"teams"`
			} `json:"project"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return clierr.Wrap(clierr.GraphQLError, "Invalid project teams response.", "", err)
		}
		if data.Project == nil {
			return clierr.NotFound(fmt.Sprintf("Project %q not found.", projectID), "")
		}
		for _, t := range data.Project.Teams.Nodes {
			if strings.EqualFold(t.ID, teamID) {
				return nil
			}
		}
		next, more, cErr := nextCursorStrict(data.Project.Teams.PageInfo.HasNextPage, data.Project.Teams.PageInfo.EndCursor, seenCursors, "project.teams")
		if cErr != nil {
			return cErr
		}
		if !more {
			break
		}
		cursor = next
	}
	return clierr.Validation(
		fmt.Sprintf("Project %q does not belong to target team %q.", projectID, teamID),
		"Choose a project associated with the issue's team, or pass `--clear-project` when moving teams.",
	)
}

func resolveMilestoneID(ctx context.Context, client *graphql.Client, projectID, ref string) (string, error) {
	var cursor *string
	seenCursors := map[string]struct{}{}
	for {
		raw, err := client.Do(ctx, graphql.Request{
			Query: `query ProjectMilestones($id: String!, $after: String) {
  project(id: $id) {
    projectMilestones(first: 100, after: $after) {
      nodes { id name }
      pageInfo { hasNextPage endCursor }
    }
  }
}`,
			Variables: map[string]any{"id": projectID, "after": cursor},
		})
		if err != nil {
			return "", err
		}
		if len(raw.Errors) > 0 {
			return "", clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			Project *struct {
				ProjectMilestones struct {
					Nodes []struct {
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"nodes"`
					PageInfo struct {
						HasNextPage bool    `json:"hasNextPage"`
						EndCursor   *string `json:"endCursor"`
					} `json:"pageInfo"`
				} `json:"projectMilestones"`
			} `json:"project"`
		}
		if err := raw.DecodeData(&data); err != nil || data.Project == nil {
			return "", clierr.NotFound(fmt.Sprintf("Milestone %q not found.", ref), "")
		}
		for _, m := range data.Project.ProjectMilestones.Nodes {
			if strings.EqualFold(m.ID, ref) || strings.EqualFold(m.Name, ref) {
				return m.ID, nil
			}
		}
		next, more, cErr := nextCursorStrict(data.Project.ProjectMilestones.PageInfo.HasNextPage, data.Project.ProjectMilestones.PageInfo.EndCursor, seenCursors, "project.projectMilestones")
		if cErr != nil {
			return "", cErr
		}
		if !more {
			break
		}
		cursor = next
	}
	return "", clierr.NotFound(fmt.Sprintf("Milestone %q not found in project.", ref), "")
}

func resolveCycleID(ctx context.Context, client *graphql.Client, teamID, ref string) (string, error) {
	var cursor *string
	seenCursors := map[string]struct{}{}
	for {
		raw, err := client.Do(ctx, graphql.Request{
			Query: `query TeamCycles($id: String!, $after: String) {
  team(id: $id) {
    cycles(first: 100, after: $after) {
      nodes { id number name isActive }
      pageInfo { hasNextPage endCursor }
    }
  }
}`,
			Variables: map[string]any{"id": teamID, "after": cursor},
		})
		if err != nil {
			return "", err
		}
		if len(raw.Errors) > 0 {
			return "", clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			Team *struct {
				Cycles struct {
					Nodes []struct {
						ID       string  `json:"id"`
						Number   int     `json:"number"`
						Name     *string `json:"name"`
						IsActive bool    `json:"isActive"`
					} `json:"nodes"`
					PageInfo struct {
						HasNextPage bool    `json:"hasNextPage"`
						EndCursor   *string `json:"endCursor"`
					} `json:"pageInfo"`
				} `json:"cycles"`
			} `json:"team"`
		}
		if err := raw.DecodeData(&data); err != nil || data.Team == nil {
			return "", clierr.NotFound(fmt.Sprintf("Cycle %q not found.", ref), "")
		}
		for _, cy := range data.Team.Cycles.Nodes {
			if strings.EqualFold(ref, "active") && cy.IsActive {
				return cy.ID, nil
			}
			if strings.EqualFold(cy.ID, ref) || strconv.Itoa(cy.Number) == ref || (cy.Name != nil && strings.EqualFold(*cy.Name, ref)) {
				return cy.ID, nil
			}
		}
		next, more, cErr := nextCursorStrict(data.Team.Cycles.PageInfo.HasNextPage, data.Team.Cycles.PageInfo.EndCursor, seenCursors, "team.cycles")
		if cErr != nil {
			return "", cErr
		}
		if !more {
			break
		}
		cursor = next
	}
	return "", clierr.NotFound(fmt.Sprintf("Cycle %q not found in target team.", ref), "")
}

func resolveLabelIDs(ctx context.Context, client *graphql.Client, teamID string, refs []string) ([]string, error) {
	type labelNode struct {
		ID         string  `json:"id"`
		Name       string  `json:"name"`
		IsGroup    bool    `json:"isGroup"`
		ArchivedAt *string `json:"archivedAt"`
		Team       *struct {
			ID string `json:"id"`
		} `json:"team"`
	}
	out := make([]string, 0, len(refs))
	var names []string
	for _, ref := range types.UniqueSorted(refs) {
		if strings.TrimSpace(ref) == "" {
			return nil, clierr.Validation("Label reference cannot be empty.", "")
		}
		if !uuidRe.MatchString(ref) {
			names = append(names, ref)
			continue
		}
		raw, err := queryExec(ctx, client, `query LabelByID($id: String!) {
  issueLabel(id: $id) { id isGroup archivedAt team { id } }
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
		if label == nil || label.ID == "" || label.ArchivedAt != nil || (label.Team != nil && !strings.EqualFold(label.Team.ID, teamID)) {
			return nil, clierr.NotFound(fmt.Sprintf("Label %q not found for target team.", ref), "")
		}
		if label.IsGroup {
			return nil, clierr.Validation(fmt.Sprintf("Label %q is a label group and cannot be assigned to an issue.", ref), "Select a child label instead.")
		}
		out = append(out, label.ID)
	}
	if len(names) == 0 {
		return types.UniqueSorted(out), nil
	}

	var all []labelNode
	var cursor *string
	seenCursors := map[string]struct{}{}
	for {
		raw, err := client.Do(ctx, graphql.Request{
			Query: `query LabelsPage($after: String) {
  issueLabels(first: 100, after: $after) {
    nodes { id name isGroup archivedAt team { id } }
    pageInfo { hasNextPage endCursor }
  }
}`,
			Variables: map[string]any{"after": cursor},
		})
		if err != nil {
			return nil, err
		}
		if len(raw.Errors) > 0 {
			return nil, clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
		}
		var data struct {
			IssueLabels struct {
				Nodes    []labelNode `json:"nodes"`
				PageInfo struct {
					HasNextPage bool    `json:"hasNextPage"`
					EndCursor   *string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"issueLabels"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return nil, clierr.Wrap(clierr.GraphQLError, "Invalid issueLabels response.", "", err)
		}
		all = append(all, data.IssueLabels.Nodes...)
		next, more, cErr := nextCursorStrict(data.IssueLabels.PageInfo.HasNextPage, data.IssueLabels.PageInfo.EndCursor, seenCursors, "issueLabels")
		if cErr != nil {
			return nil, cErr
		}
		if !more {
			break
		}
		cursor = next
	}

	for _, ref := range names {
		var matches []labelNode
		for _, l := range all {
			if l.ArchivedAt != nil {
				continue
			}
			if l.Team != nil && !strings.EqualFold(l.Team.ID, teamID) {
				continue
			}
			if strings.EqualFold(l.Name, ref) {
				matches = append(matches, l)
			}
		}
		if len(matches) == 0 {
			return nil, clierr.NotFound(fmt.Sprintf("Label %q not found for target team.", ref), "")
		}
		if len(matches) > 1 {
			return nil, clierr.New(clierr.AmbiguousError, fmt.Sprintf("Multiple labels matched %q.", ref), "Pass the label UUID.")
		}
		if matches[0].IsGroup {
			return nil, clierr.Validation(fmt.Sprintf("Label %q is a label group and cannot be assigned to an issue.", ref), "Select a child label instead.")
		}
		out = append(out, matches[0].ID)
	}
	return types.UniqueSorted(out), nil
}
