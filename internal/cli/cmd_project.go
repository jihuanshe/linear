package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	List   ProjectListCmd   `cmd:"" help:"List projects."`
	Get    ProjectGetCmd    `cmd:"" help:"Get a single project by ID, slug, or URL."`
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
