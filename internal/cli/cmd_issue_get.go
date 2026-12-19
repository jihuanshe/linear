package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

// ---------------------------------------------------------------------------
// issue get

type IssueGetCmd struct {
	ID      string `arg:"" help:"Issue UUID, identifier (e.g. ENG-42), or Linear URL."`
	Include string `name:"include" help:"Comma-separated connections: comments,history,relations (JSON: relations + inverseRelations),attachments,documents,children, or preset context (all except documents)."`
	Full    bool   `name:"full" help:"Include all optional nested connections."`
	Web     bool   `name:"web" help:"Open the issue in the default browser without fetching body/connections."`
}

// issueGetQuery reads one issue with its organization; inc picks the optional
// connections (nil reads scalars and labels only).
func issueGetQuery(inc map[string]bool) string {
	return fmt.Sprintf(`query GetIssue($id: String!) {
  organization { id name urlKey }
  issue(id: $id) { %s }
}`, buildIssueSelection(inc))
}

type issueSnapshot struct {
	Org    orgMeta
	Fields types.PresenceMap
	Record issueRecord
}

type issueRecord struct {
	ID            string  `json:"id"`
	Identifier    string  `json:"identifier"`
	Title         string  `json:"title"`
	Description   *string `json:"description"`
	Priority      int     `json:"priority"`
	PriorityLabel string  `json:"priorityLabel"`
	Estimate      *int    `json:"estimate"`
	DueDate       *string `json:"dueDate"`
	URL           string  `json:"url"`
	CreatedAt     string  `json:"createdAt"`
	UpdatedAt     string  `json:"updatedAt"`
	ArchivedAt    *string `json:"archivedAt"`
	Trashed       *bool   `json:"trashed"`
	Team          *struct {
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
	Delegate *struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
		Email       string `json:"email"`
		App         bool   `json:"app"`
	} `json:"delegate"`
	Creator *struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
	} `json:"creator"`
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
	raw, err := queryExec(ctx, client, issueGetQuery(nil), map[string]any{"id": normID})
	if err != nil {
		return nil, err
	}
	var env struct {
		Organization orgMeta         `json:"organization"`
		Issue        json.RawMessage `json:"issue"`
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
	// Read every label page so membership checks and read-back see the full set.
	if rec.Labels.PageInfo.HasNextPage {
		node := decodeRawMap(env.Issue)
		if err := hydrateIssueConnections(ctx, client, rec.ID, node, nil); err != nil {
			return nil, err
		}
		labels, _ := json.Marshal(node["labels"])
		if err := json.Unmarshal(labels, &rec.Labels); err != nil {
			return nil, clierr.Wrap(clierr.GraphQLError, "Failed to decode issue labels.", "", err)
		}
	}
	return &issueSnapshot{Org: env.Organization, Fields: pm, Record: rec}, nil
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
			`query IssueURL($id: String!) { organization { id name urlKey } issue(id: $id) { id identifier url } }`,
			map[string]any{"id": normID},
		)
		if err != nil {
			return err
		}
		var d struct {
			Organization orgMeta `json:"organization"`
			Issue        *struct {
				ID         string `json:"id"`
				Identifier string `json:"identifier"`
				URL        string `json:"url"`
			} `json:"issue"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Issue == nil {
			return clierr.NotFound(fmt.Sprintf("Issue %q not found.", c.ID), "")
		}
		return emitWebOpen(rt, d.Issue.URL, map[string]any{
			"id":         d.Issue.ID,
			"identifier": d.Issue.Identifier,
			"url":        d.Issue.URL,
		}, d.Organization)
	}

	raw, err := queryExec(rt.InflightCtx, client, issueGetQuery(inc), map[string]any{"id": normID})
	if err != nil {
		return err
	}
	var env struct {
		Organization orgMeta         `json:"organization"`
		Issue        json.RawMessage `json:"issue"`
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
	snap := &issueSnapshot{Org: env.Organization, Fields: pm, Record: rec}
	dataObj := decodeRawMap(env.Issue)
	if err := hydrateIssueConnections(rt.InflightCtx, client, rec.ID, dataObj, inc); err != nil {
		return err
	}

	var omitted []string
	for _, k := range allIssueOmitted {
		if !inc[k] {
			omitted = append(omitted, k)
		}
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, entityEnvelope{
			Data: dataObj,
			Meta: entityMeta{
				Organization: snap.Org,
				Hashes:       map[string]string{"description": snap.descriptionToken()},
				Omitted:      omitted,
			},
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
	delegate := ""
	if rec.Delegate != nil {
		delegate = rec.Delegate.Name
		if delegate == "" {
			delegate = rec.Delegate.DisplayName
		}
	}
	creator := ""
	if rec.Creator != nil {
		creator = rec.Creator.Name
		if creator == "" {
			creator = rec.Creator.DisplayName
		}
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
	for _, l := range viewOf[issueRecord](dataObj).Labels.Nodes {
		if l.Name != "" {
			labelNames = append(labelNames, l.Name)
		}
	}
	if len(labelNames) == 0 {
		for _, l := range rec.Labels.Nodes {
			labelNames = append(labelNames, l.Name)
		}
	}
	milestone := ""
	if rec.ProjectMilestone != nil {
		milestone = rec.ProjectMilestone.Name
	}
	cycle := ""
	if rec.Cycle != nil {
		cycle = strPtrVal(rec.Cycle.Name)
		if cycle == "" && rec.Cycle.Number > 0 {
			cycle = fmt.Sprintf("#%d", rec.Cycle.Number)
		}
	}
	var lifecycleFlags []string
	if rec.Trashed != nil && *rec.Trashed {
		lifecycleFlags = append(lifecycleFlags, "trashed")
	}
	if rec.ArchivedAt != nil && *rec.ArchivedAt != "" {
		lifecycleFlags = append(lifecycleFlags, "archived")
	}
	estimate := ""
	if rec.Estimate != nil {
		estimate = strconv.Itoa(*rec.Estimate)
	}
	due := ""
	if rec.DueDate != nil {
		due = *rec.DueDate
	}
	var blockedBy, blocks string
	if inc["relations"] {
		blockedBy, blocks = openBlockingSummaries(dataObj)
	}
	body := ""
	if rec.Description != nil {
		body = *rec.Description
	}
	fields := [][2]string{
		{"State", stateBadge},
		{"Lifecycle", strings.Join(lifecycleFlags, ", ")},
		{"Priority", st.SanitizeLine(rec.PriorityLabel)},
		{"Estimate", estimate},
		{"Assignee", st.SanitizeLine(assignee)},
		{"Delegate", st.SanitizeLine(delegate)},
		{"Creator", st.SanitizeLine(creator)},
		{"Project", st.SanitizeLine(project)},
		{"Milestone", st.SanitizeLine(milestone)},
		{"Cycle", st.SanitizeLine(cycle)},
		{"Parent", st.SanitizeLine(parent)},
		{"Labels", st.SanitizeLine(strings.Join(labelNames, ", "))},
		{"Due", st.SanitizeLine(due)},
		{"Blocked by", st.SanitizeLine(blockedBy)},
		{"Blocks", st.SanitizeLine(blocks)},
		{"Created", st.SanitizeLine(rec.CreatedAt)},
		{"Updated", st.SanitizeLine(rec.UpdatedAt)},
		{"URL", st.SanitizeLine(rec.URL)},
	}
	w, finish := imageView(rt, &st)
	defer finish()
	st.RenderCard(w, fmt.Sprintf("%s  %s", rec.Identifier, rec.Title), rec.URL, fields, body)
	if inc["comments"] {
		renderCommentThreads(st, w, dataObj, commentAuthorName)
	}
	renderIncludedSections(st, w, dataObj, inc, []includedSection{
		{key: "relations", connField: "relations", title: "Relations", headers: []string{"TYPE", "TARGET", "TITLE"}, maxWidths: []int{14, 14, 60}, row: func(s ui.Style, m map[string]any) []string {
			n := viewOf[linearNode](m)
			return s.SanitizeRow(n.Type, n.RelatedIssue.Identifier, n.RelatedIssue.Title)
		}},
		{key: "relations", connField: "inverseRelations", title: "Inverse Relations", headers: []string{"TYPE", "SOURCE", "TITLE"}, maxWidths: []int{14, 14, 60}, row: func(s ui.Style, m map[string]any) []string {
			n := viewOf[linearNode](m)
			return s.SanitizeRow(n.Type, n.Issue.Identifier, n.Issue.Title)
		}},
		{key: "children", connField: "children", title: "Sub-issues", headers: []string{"ID", "STATE", "TITLE"}, maxWidths: []int{14, 16, 60}, row: func(s ui.Style, m map[string]any) []string {
			n := viewOf[linearNode](m)
			return s.SanitizeRow(n.Identifier, n.State.Name, n.Title)
		}},
		{key: "attachments", connField: "attachments", title: "Attachments", headers: []string{"TITLE", "URL"}, maxWidths: []int{36, 60}, row: func(s ui.Style, m map[string]any) []string {
			n := viewOf[linearNode](m)
			return s.SanitizeRow(n.Title, n.URL)
		}},
		{key: "documents", connField: "documents", title: "Documents", headers: []string{"SLUG", "TITLE", "URL"}, maxWidths: []int{16, 36, 50}, row: func(s ui.Style, m map[string]any) []string {
			n := viewOf[linearNode](m)
			return s.SanitizeRow(n.SlugID, n.Title, n.URL)
		}},
		{key: "history", connField: "history", title: "History", headers: []string{"CREATED", "ACTOR", "CHANGE"}, maxWidths: []int{20, 20, 70}, row: func(s ui.Style, m map[string]any) []string {
			n := viewOf[linearNode](m)
			actor := n.Actor.Name
			if actor == "" {
				actor = n.BotActor.Name
			}
			if actor == "" {
				actor = n.BotActor.UserDisplayName
			}
			if actor == "" {
				actor = n.BotActor.Type
			}
			return s.SanitizeRow(n.CreatedAt, actor, summarizeHistory(m))
		}},
	})
	st.RenderFooter(w, "issue", rec.URL)
	return nil
}

type blockingIssueRef struct {
	Identifier string `json:"identifier"`
	State      *struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"state"`
}

type blockingRelationNode struct {
	Type         string            `json:"type"`
	Issue        *blockingIssueRef `json:"issue"`
	RelatedIssue *blockingIssueRef `json:"relatedIssue"`
}

func isClosedStateType(stateType string) bool {
	switch strings.ToLower(strings.TrimSpace(stateType)) {
	case "completed", "canceled", "duplicate":
		return true
	default:
		return false
	}
}

// openBlockingSummaries extracts unfinished `blocks` links from already-fetched
// `inverseRelations` (Blocked by) and `relations` (Blocks).
func openBlockingSummaries(dataObj map[string]any) (blockedBy, blocks string) {
	collect := func(connField string, pick func(blockingRelationNode) *blockingIssueRef) string {
		conn, _ := dataObj[connField].(map[string]any)
		rawNodes, _ := conn["nodes"].([]any)
		var out []string
		seen := map[string]bool{}
		for _, item := range rawNodes {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			n := viewOf[blockingRelationNode](m)
			if !strings.EqualFold(n.Type, "blocks") {
				continue
			}
			ref := pick(n)
			if ref == nil || ref.Identifier == "" {
				continue
			}
			if ref.State != nil && isClosedStateType(ref.State.Type) {
				continue
			}
			key := strings.ToUpper(ref.Identifier)
			if seen[key] {
				continue
			}
			seen[key] = true
			if ref.State != nil && ref.State.Name != "" {
				out = append(out, fmt.Sprintf("%s (%s)", ref.Identifier, ref.State.Name))
			} else {
				out = append(out, ref.Identifier)
			}
		}
		return strings.Join(out, ", ")
	}
	blockedBy = collect("inverseRelations", func(n blockingRelationNode) *blockingIssueRef { return n.Issue })
	blocks = collect("relations", func(n blockingRelationNode) *blockingIssueRef { return n.RelatedIssue })
	return blockedBy, blocks
}
