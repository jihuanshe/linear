package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

type ProjectCmd struct {
	List   ProjectListCmd   `cmd:"" outputs:"text,json,jsonl,quiet" help:"List projects."`
	Get    ProjectGetCmd    `cmd:"" outputs:"text,json,quiet" help:"Get a single project by ID, slug, or URL."`
	Update ProjectUpdateCmd `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Update a project with observed-value protection."`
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

// projectRow is the typed view of a `project list` node (see teamRow).
type projectRow struct {
	ID         string `json:"id"`
	SlugID     string `json:"slugId"`
	Name       string `json:"name"`
	TargetDate string `json:"targetDate"`
	Status     struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"status"`
	Lead struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
	} `json:"lead"`
}

func (c *ProjectListCmd) Run(rt *Runtime) error {
	limit, fetchAll, err := parseLimitArgs(c.Limit, rt.flagSet("limit"), c.All)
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
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[passNode[projectRow]], error) {
		vars := map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived}
		if len(filter) > 0 {
			vars["filter"] = filter
		}
		raw, err := queryExec(ctx, client, projectListQuery, vars)
		if err != nil {
			return Connection[passNode[projectRow]]{}, err
		}
		var d struct {
			Organization orgMeta                          `json:"organization"`
			Projects     Connection[passNode[projectRow]] `json:"projects"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[projectRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid projects response.", "", err)
		}
		org = d.Organization
		return d.Projects, nil
	})
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if err := paginateSubConnection(rt.InflightCtx, client, "project", n.View.ID, "teams", subConnectionQuery("project", "teams", "id key name"), n.Raw); err != nil {
			return err
		}
	}
	return emitList(rt, nodes, pi, &listMeta{Organization: org}, func(n passNode[projectRow]) string {
		return n.View.ID
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, node := range nodes {
			n := &node.View
			st := s.StatusBadge(n.Status.Type, n.Status.Name)
			lead := n.Lead.DisplayName
			if lead == "" {
				lead = n.Lead.Name
			}
			rows = append(rows, []string{s.SanitizeLine(n.SlugID), s.SanitizeLine(n.Name), st, s.SanitizeLine(lead), s.SanitizeLine(n.TargetDate)})
		}
		s.RenderTable(w, []string{"SLUG", "NAME", "STATUS", "LEAD", "TARGET"}, rows, []int{14, 36, 18, 18, 12})
	})
}

var projectIncludeAllowed = []string{"teams", "updates", "issues", "labels", "milestones", "documents"}

type ProjectGetCmd struct {
	ID      string `arg:"" help:"Project UUID, slug, or URL."`
	Include string `name:"include" help:"Comma-separated connections: teams,updates (JSON: projectUpdates),issues,labels,milestones (JSON: projectMilestones),documents."`
	Full    bool   `name:"full" help:"Include all optional sub-connections."`
	Web     bool   `name:"web" help:"Open project URL in browser (skips content fetch)."`
}

func parseSlugURLRef(ref string, re *regexp.Regexp) (id string, workspace string) {
	ref = strings.TrimSpace(ref)
	if m := re.FindStringSubmatch(ref); m != nil {
		slug := m[2]
		if !uuidRe.MatchString(slug) {
			if idx := strings.LastIndexByte(slug, '-'); idx >= 0 && len(slug)-idx-1 == 12 {
				slug = slug[idx+1:]
			}
		}
		return slug, strings.ToLower(m[1])
	}
	return ref, ""
}

func parseProjectRef(ref string) (id string, workspace string) {
	return parseSlugURLRef(ref, projectURLRe)
}

func (c *ProjectGetCmd) Run(rt *Runtime) error {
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
  organization { id name urlKey }
  project(id: $id) { id slugId name url }
}`, map[string]any{"id": ref})
		if err != nil {
			return err
		}
		var d struct {
			Organization orgMeta               `json:"organization"`
			Project      *passNode[linearNode] `json:"project"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Project == nil {
			return clierr.NotFound(fmt.Sprintf("Project %q not found.", c.ID), "")
		}
		return emitWebOpen(rt, d.Project.View.URL, map[string]any{
			"id":     d.Project.View.ID,
			"slugId": d.Project.View.SlugID,
			"name":   d.Project.View.Name,
			"url":    d.Project.View.URL,
		}, d.Organization)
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
	var view objectStatusNode
	_ = json.Unmarshal(d.Project, &view)
	pid := view.ID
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
			if err := paginateSubConnection(rt.InflightCtx, client, "project", pid, sub.field, subConnectionQuery("project", sub.field, sub.sel), proj); err != nil {
				return err
			}
		}
	}
	descVal, descPres := presenceString(pm, "description")
	contVal, contPres := presenceString(pm, "content")
	meta := entityMeta{
		Organization: d.Organization,
		Hashes: map[string]string{
			"description": basis.TextToken(d.Organization.ID, "Project", pid, "description", descPres, descVal),
			"content":     basis.TextToken(d.Organization.ID, "Project", pid, "content", contPres, contVal),
		},
		Omitted: omitUnselected(projectIncludeAllowed, inc),
	}
	return emitSingleEntity(rt, proj, meta, pid, func(s ui.Style, w io.Writer) {
		fields := [][2]string{
			{"ID", s.SanitizeLine(pid)},
			{"Slug", s.SanitizeLine(view.SlugID)},
			{"Status", s.StatusBadge(view.Status.Type, view.Status.Name)},
			{"Lead", s.SanitizeLine(view.Lead.DisplayName)},
			{"Start", s.SanitizeLine(view.StartDate)},
			{"Target", s.SanitizeLine(view.TargetDate)},
			{"Summary", s.SanitizeLine(view.Description)},
		}
		s.RenderCard(w, view.Name, view.URL, fields, view.Content)
		renderIncludedSections(s, w, proj, inc, []includedSection{
			{
				key: "teams", connField: "teams", title: "Teams",
				headers: []string{"KEY", "NAME", "ID"}, maxWidths: []int{10, 32, 38},
				row: func(st ui.Style, m map[string]any) []string {
					n := viewOf[linearNode](m)
					return st.SanitizeRow(n.Key, n.Name, n.ID)
				},
			},
			{
				key: "updates", connField: "projectUpdates", title: "Updates",
				headers: []string{"CREATED", "HEALTH", "AUTHOR", "BODY"}, maxWidths: []int{24, 12, 18, 60},
				row: func(st ui.Style, m map[string]any) []string {
					n := viewOf[linearNode](m)
					author := n.User.DisplayName
					if author == "" {
						author = n.User.Name
					}
					return st.SanitizeRow(n.CreatedAt, n.Health, author, n.Body)
				},
			},
			{
				key: "issues", connField: "issues", title: "Issues",
				headers: []string{"KEY", "STATE", "TITLE"}, maxWidths: []int{12, 18, 56},
				row: func(st ui.Style, m map[string]any) []string {
					n := viewOf[linearNode](m)
					return []string{st.SanitizeLine(n.Identifier), st.StatusBadge(n.State.Type, n.State.Name), st.SanitizeLine(n.Title)}
				},
			},
			{
				key: "labels", connField: "labels", title: "Labels",
				headers: []string{"NAME", "COLOR", "ID"}, maxWidths: []int{28, 10, 38},
				row: func(st ui.Style, m map[string]any) []string {
					n := viewOf[linearNode](m)
					return st.SanitizeRow(n.Name, n.Color, n.ID)
				},
			},
			{
				key: "milestones", connField: "projectMilestones", title: "Milestones",
				headers: []string{"NAME", "STATUS", "TARGET", "ID"}, maxWidths: []int{30, 14, 12, 38},
				row: func(st ui.Style, m map[string]any) []string {
					n := viewOf[enumStatusNode](m)
					return st.SanitizeRow(n.Name, n.Status, n.TargetDate, n.ID)
				},
			},
			{
				key: "documents", connField: "documents", title: "Documents",
				headers: []string{"SLUG", "TITLE", "UPDATED"}, maxWidths: []int{14, 44, 24},
				row: func(st ui.Style, m map[string]any) []string {
					n := viewOf[linearNode](m)
					return st.SanitizeRow(n.SlugID, n.Title, n.UpdatedAt)
				},
			},
		})
		s.RenderFooter(w, "project", view.URL)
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
		if err := paginateSubConnection(ctx, client, "project", rec.ID, "teams", subConnectionQuery("project", "teams", "id"), m); err != nil {
			return nil, err
		}
		snap.TeamIDs = extractConnIDs(m, "teams")
	}
	if withLabels {
		if err := paginateSubConnection(ctx, client, "project", rec.ID, "labels", subConnectionQuery("project", "labels", "id"), m); err != nil {
			return nil, err
		}
		snap.LabelIDs = extractConnIDs(m, "labels")
	}
	return snap, nil
}

func extractConnIDs(m map[string]any, field string) []string {
	conn, _ := m[field].(map[string]any)
	nodes := viewOf[Connection[linearRef]](conn).Nodes
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n.ID != "" {
			out = append(out, n.ID)
		}
	}
	return out
}

// idNameRow is the typed view of a node matched by name.
type idNameRow struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func resolveProjectStatusID(ctx context.Context, client *graphql.Client, ref string) (string, error) {
	if uuidRe.MatchString(ref) {
		return ref, nil
	}
	nodes, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[passNode[idNameRow]], error) {
		raw, err := queryExec(ctx, client, `query ProjectStatuses($first: Int, $after: String) {
  projectStatuses(first: $first, after: $after) {
    nodes { id name type }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"first": first, "after": after})
		if err != nil {
			return Connection[passNode[idNameRow]]{}, err
		}
		var d struct {
			ProjectStatuses Connection[passNode[idNameRow]] `json:"projectStatuses"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[idNameRow]]{}, err
		}
		return d.ProjectStatuses, nil
	})
	if err != nil {
		return "", err
	}
	var matched []string
	for _, n := range nodes {
		if strings.EqualFold(n.View.Name, ref) {
			matched = append(matched, n.View.ID)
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
	nodes, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[passNode[idNameRow]], error) {
		raw, err := queryExec(ctx, client, `query ProjectLabels($first: Int, $after: String) {
  projectLabels(first: $first, after: $after) {
    nodes { id name }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"first": first, "after": after})
		if err != nil {
			return Connection[passNode[idNameRow]]{}, err
		}
		var d struct {
			ProjectLabels Connection[passNode[idNameRow]] `json:"projectLabels"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[idNameRow]]{}, err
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
			if strings.EqualFold(n.View.Name, ref) {
				hits = append(hits, n.View.ID)
			}
		}
		if len(hits) == 0 {
			return nil, clierr.NotFound(
				fmt.Sprintf("Project label %q not found.", ref),
				"Project labels are separate from issue labels (`linear label list` lists issue labels only).",
			)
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
	Lead            string   `name:"lead" help:"Lead user email, name, UUID, or 'self'."`
	ClearLead       bool     `name:"clear-lead" help:"Clear project lead."`
	Team            []string `name:"team" help:"Replace full team set (protected; repeatable)."`
	AddTeam         []string `name:"add-team" help:"Add team(s) incrementally (repeatable)."`
	RemoveTeam      []string `name:"remove-team" help:"Remove team(s) incrementally (repeatable)."`
	Label           []string `name:"label" help:"Replace full project label set (protected; repeatable)."`
	AddLabel        []string `name:"add-label" help:"Add project label(s) incrementally (repeatable)."`
	RemoveLabel     []string `name:"remove-label" help:"Remove project label(s) incrementally (repeatable)."`
	IfMatch         []string `name:"if-match" help:"Basis token for observed-value check: field=token (e.g. description=v2:..., content=v2:...; repeatable)."`
	BaseFile        string   `name:"base-file" help:"Saved v2 get --json file or '-'."`
	Expect          []string `name:"expect" help:"Assert the current value of a discrete field: field=value (references by ID, empty for none; repeatable)."`
	ExpectField     []string `name:"expect-field" help:"Assert the field still matches --base-file (field name; repeatable)."`
	Unprotected     bool     `name:"unprotected" help:"Skip observed-value check (keeps domain guards)."`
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

func checkAddRemoveOverlap(kind, addFlag, remFlag string, adds, rems []string) error {
	if len(adds) == 0 || len(rems) == 0 {
		return nil
	}
	rmSet := make(map[string]struct{}, len(rems))
	for _, r := range rems {
		k := strings.ToLower(strings.TrimSpace(r))
		if k != "" {
			rmSet[k] = struct{}{}
		}
	}
	for _, a := range adds {
		trimmed := strings.TrimSpace(a)
		k := strings.ToLower(trimmed)
		if k == "" {
			continue
		}
		if _, overlap := rmSet[k]; overlap {
			return clierr.Validation(
				fmt.Sprintf("%s %q cannot be both added and removed in the same update.", kind, trimmed),
				fmt.Sprintf("Remove the overlapping %s from `%s` or `%s`.", strings.ToLower(kind), addFlag, remFlag),
			)
		}
	}
	return nil
}

func (c *ProjectUpdateCmd) Run(rt *Runtime) error {
	hasName := rt.flagSet("name")
	hasDesc := rt.flagSet("description")
	hasDescFile := rt.flagSet("description-file")
	hasCont := rt.flagSet("content")
	hasContFile := rt.flagSet("content-file")
	hasRepOld := rt.flagSet("replace-old")
	hasRepNew := rt.flagSet("replace-new")
	hasStart := rt.flagSet("start-date")
	hasTarget := rt.flagSet("target-date")
	hasStatus := rt.flagSet("status")
	hasLead := rt.flagSet("lead")
	hasTeam := rt.flagSet("team")
	hasAddTeam := len(c.AddTeam) > 0
	hasRemTeam := len(c.RemoveTeam) > 0
	hasLabel := rt.flagSet("label")
	hasAddLabel := len(c.AddLabel) > 0
	hasRemLabel := len(c.RemoveLabel) > 0

	if hasName && strings.TrimSpace(c.Name) == "" {
		return clierr.Validation("`--name` must not be empty.", "")
	}
	if hasStart && c.ClearStartDate {
		return clierr.Validation("Cannot combine `--start-date` and `--clear-start-date`.", "")
	}
	if hasTarget && c.ClearTargetDate {
		return clierr.Validation("Cannot combine `--target-date` and `--clear-target-date`.", "")
	}
	if hasStart {
		if err := validateCalendarDate("--start-date", c.StartDate); err != nil {
			return err
		}
	}
	if hasTarget {
		if err := validateCalendarDate("--target-date", c.TargetDate); err != nil {
			return err
		}
	}
	if hasStart && hasTarget && c.StartDate > c.TargetDate {
		return clierr.Validation(
			fmt.Sprintf("Project `--start-date` (%s) must not be after `--target-date` (%s).", c.StartDate, c.TargetDate),
			"Provide a start date on or before the target date.",
		)
	}
	if hasLead && c.ClearLead {
		return clierr.Validation("Cannot combine `--lead` and `--clear-lead`.", "")
	}
	if hasTeam && (hasAddTeam || hasRemTeam) {
		return clierr.Validation("Cannot combine `--team` with `--add-team` or `--remove-team`.", "")
	}
	if hasTeam {
		nonEmpty := false
		for _, t := range c.Team {
			if strings.TrimSpace(t) != "" {
				nonEmpty = true
				break
			}
		}
		if !nonEmpty {
			return clierr.Validation("A project must belong to at least one team.", "Pass at least one team key, name, or UUID to `--team`.")
		}
	}
	if err := checkAddRemoveOverlap("Team", "--add-team", "--remove-team", c.AddTeam, c.RemoveTeam); err != nil {
		return err
	}
	if hasLabel && (hasAddLabel || hasRemLabel) {
		return clierr.Validation("Cannot combine `--label` with `--add-label` or `--remove-label`.", "")
	}
	if err := checkAddRemoveOverlap("Project label", "--add-label", "--remove-label", c.AddLabel, c.RemoveLabel); err != nil {
		return err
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
	expectMap, expectBaseFields, err := parseExpectFlags(c.Expect, c.ExpectField, c.BaseFile != "")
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
	if wantCont && newCont == "" {
		return clierr.Validation("Project `content` cannot be empty.", "Linear does not support clearing project `content` to empty.")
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
		if edited == "" {
			return clierr.Validation("Project `content` cannot be empty.", "Linear does not support clearing project `content` to empty.")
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
	if err := checkAddRemoveOverlap("Team", "--add-team", "--remove-team", addTeamIDs, remTeamIDs); err != nil {
		return err
	}
	if err := checkAddRemoveOverlap("Project label", "--add-label", "--remove-label", addLabelIDs, remLabelIDs); err != nil {
		return err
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
	if hasStart || hasTarget {
		effStart := strPtrVal(snap.Start)
		if hasStart {
			effStart = c.StartDate
		} else if c.ClearStartDate {
			effStart = ""
		}
		effTarget := strPtrVal(snap.Target)
		if hasTarget {
			effTarget = c.TargetDate
		} else if c.ClearTargetDate {
			effTarget = ""
		}
		if effStart != "" && effTarget != "" && effStart > effTarget {
			return clierr.Validation(
				fmt.Sprintf("Effective project `startDate` (%s) must not be after `targetDate` (%s).", effStart, effTarget),
				"Update both dates together or clear the conflicting date.",
			)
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
		if err = checkBaseExpectFields(baseDoc, expectBaseFields, projLookup, snap.Raw); err != nil {
			return err
		}
	}
	if err := validateAllowedIfMatch(ifMatchMap, "description", "content"); err != nil {
		return err
	}
	descChange := textUntouched
	if wantDesc {
		descChange = textReplaced
	}
	_, dPres := snap.Raw["description"]
	if err := guardTextField(snap.Org.ID, "Project", snap.ID, "description", dPres, snap.Desc, ifMatchMap, baseDoc, c.Unprotected, descChange); err != nil {
		return err
	}
	_, cPres := snap.Raw["content"]
	contChange := textUntouched
	switch {
	case c.Edit || hasRepOld:
		contChange = textDerived
	case wantCont:
		contChange = textReplaced
	}
	if c.Edit && !c.Unprotected && basis.TextToken(snap.Org.ID, "Project", snap.ID, "content", cPres, snap.Content) != editTok {
		return clierr.Conflict("Project `content` changed while editing.", "Re-run `--edit` against the latest content.").
			WithDetails(map[string]any{"fields": []string{"content"}})
	}
	if err := guardTextField(snap.Org.ID, "Project", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, c.Unprotected, contChange); err != nil {
		return err
	}
	if hasRepOld {
		rep, _, err := applyReplaceOldNew(snap.Content, c.ReplaceOld, c.ReplaceNew, "content")
		if err != nil {
			return err
		}
		if rep == "" {
			return clierr.Validation("Project `content` cannot be empty.", "Linear does not support clearing project `content` to empty.")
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
	var changes []changeEntry
	addChange := func(field, verdict string) {
		changes = append(changes, changeEntry{Field: field, Verdict: verdict})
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
			wantTeams = types.UniqueSorted(teamSet)
			if wantTeams == nil {
				wantTeams = []string{}
			}
		} else {
			wantTeams = applyIDSetDelta(snap.TeamIDs, addTeamIDs, remTeamIDs)
		}
		if len(wantTeams) == 0 {
			return clierr.Validation("A project must belong to at least one team.", "Keep at least one team on the project or pass `--add-team` with another team.")
		}
		if !types.SetEqual(snap.TeamIDs, wantTeams) {
			input["teamIds"] = wantTeams
			addChange("teams", "write")
		} else {
			addChange("teams", "unchanged")
		}
	}
	var wantLabels []string
	var labelsToAdd, labelsToRemove []string
	if hasLabel {
		wantLabels = types.UniqueSorted(labelSet)
		if wantLabels == nil {
			wantLabels = []string{}
		}
		if !types.SetEqual(snap.LabelIDs, wantLabels) {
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
			for _, id := range types.UniqueSorted(addLabelIDs) {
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
			for _, id := range types.UniqueSorted(remLabelIDs) {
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
		return emitUpdateResult(rt, clierr.EffectNone, map[string]any{"id": snap.ID, "slugId": snap.SlugID, "name": snap.Name}, changes, "", readBackDiff{}, snap.ID, fmt.Sprintf("No changes for project %s.", snap.Name))
	}
	var updatedProj passNode[linearNode]
	if len(input) > 0 {
		var rcpt struct {
			Project passNode[linearNode] `json:"project"`
		}
		if err := mutate(rt, client, projectUpdateMutation, map[string]any{"id": snap.ID, "input": input}, "projectUpdate", "Project update", &rcpt); err != nil {
			return err
		}
		if rcpt.Project.View.ID == "" {
			return receiptMismatch("Project update")
		}
		updatedProj = rcpt.Project
	}
	runLabelMut := func(query, field, labelID string) error {
		var rcpt struct {
			Project *passNode[linearNode] `json:"project"`
		}
		if err := mutate(rt, client, query, map[string]any{"id": snap.ID, "labelId": labelID}, field, field, &rcpt); err != nil {
			return err
		}
		if rcpt.Project != nil {
			if rcpt.Project.View.ID == "" {
				return receiptMismatch(field)
			}
			updatedProj = *rcpt.Project
		}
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
	// Read-back: `content` uses the Markdown round-trip comparator, other fields
	// compare exactly. For incremental labels, verify target label membership so
	// concurrent collaborators' labels stay intact.
	checkLabelsAfter := input["labelIds"] != nil || len(labelsToAdd) > 0 || len(labelsToRemove) > 0
	var afterSnap *projectSnapshot
	verStatus, rb := readBackWithBackoff(rt.InflightCtx, func(ctx context.Context) (string, readBackDiff) {
		after, err := fetchProjectSnapshot(ctx, client, snap.ID, input["teamIds"] != nil, checkLabelsAfter)
		if err != nil {
			return "unavailable", readBackDiff{}
		}
		afterSnap = after
		var d readBackDiff
		if v, ok := input["name"].(string); ok && after.Name != v {
			d.different = append(d.different, "name")
		}
		if v, ok := input["description"].(string); ok && (after.Desc == nil || *after.Desc != v) {
			d.different = append(d.different, "description")
		}
		if v, ok := input["content"].(string); ok {
			d.checkMarkdown("content", v, after.Content)
		}
		if v, exists := input["startDate"]; exists {
			var wp *string
			if s, ok := v.(string); ok {
				wp = &s
			}
			if !strPtrEqual(after.Start, wp) {
				d.different = append(d.different, "startDate")
			}
		}
		if v, exists := input["targetDate"]; exists {
			var wp *string
			if s, ok := v.(string); ok {
				wp = &s
			}
			if !strPtrEqual(after.Target, wp) {
				d.different = append(d.different, "targetDate")
			}
		}
		if v, ok := input["statusId"].(string); ok && (after.Status == nil || after.Status.ID != v) {
			d.different = append(d.different, "status")
		}
		if v, exists := input["leadId"]; exists {
			got := ""
			if after.Lead != nil {
				got = after.Lead.ID
			}
			want, _ := v.(string)
			if got != want {
				d.different = append(d.different, "lead")
			}
		}
		if _, exists := input["teamIds"]; exists && !types.SetEqual(after.TeamIDs, wantTeams) {
			d.different = append(d.different, "teams")
		}
		if _, exists := input["labelIds"]; exists && !types.SetEqual(after.LabelIDs, wantLabels) {
			d.different = append(d.different, "labels")
		}
		for _, lid := range labelsToAdd {
			if !slices.Contains(after.LabelIDs, lid) {
				d.different = append(d.different, "addedLabels")
				break
			}
		}
		for _, lid := range labelsToRemove {
			if slices.Contains(after.LabelIDs, lid) {
				d.different = append(d.different, "removedLabels")
				break
			}
		}
		return d.status(), d
	})
	var outData any = updatedProj
	projName := updatedProj.View.Name
	if updatedProj.View.ID == "" {
		src := snap
		if afterSnap != nil {
			src = afterSnap
		}
		outData = map[string]any{"id": src.ID, "slugId": src.SlugID, "name": src.Name}
		projName = src.Name
	}
	return emitUpdateResult(rt, clierr.EffectApplied, outData, changes, verStatus, rb, snap.ID, fmt.Sprintf("Updated project %s.", projName))
}
