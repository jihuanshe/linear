package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

var (
	initiativeURLRe = regexp.MustCompile(`(?i)^https?://linear\.app/([^/]+)/initiative/([^/?#]+)(?:[/?#].*)?$`)
	hexColorRe      = regexp.MustCompile(`^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)
)

func parseInitiativeRef(ref string) (id string, workspace string) {
	return parseSlugURLRef(ref, initiativeURLRe)
}

func validateHexColor(flag, val string) error {
	if hexColorRe.MatchString(val) {
		return nil
	}
	return clierr.Validation(
		fmt.Sprintf("Invalid `%s` %q: expected a hex color (#RGB or #RRGGBB).", flag, val),
		"Pass a hexadecimal color string such as #5E6AD2 or #f00.",
	)
}

type InitiativeCmd struct {
	List   InitiativeListCmd   `cmd:"" outputs:"text,json,jsonl,quiet" help:"List initiatives."`
	Get    InitiativeGetCmd    `cmd:"" outputs:"text,json,quiet" help:"Get a single initiative by ID, slug, or URL."`
	Update InitiativeUpdateCmd `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Update an initiative with observed-value protection."`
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

// initiativeRow is the typed view of an `initiative list` node (see teamRow).
type initiativeRow struct {
	ID         string `json:"id"`
	SlugID     string `json:"slugId"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	TargetDate string `json:"targetDate"`
	Owner      struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
	} `json:"owner"`
}

func (c *InitiativeListCmd) Run(rt *Runtime) error {
	limit, fetchAll, err := parseLimitArgs(c.Limit, rt.flagSet("limit"), c.All)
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
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[passNode[initiativeRow]], error) {
		vars := map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived}
		if len(filter) > 0 {
			vars["filter"] = filter
		}
		raw, err := queryExec(ctx, client, initiativeListQuery, vars)
		if err != nil {
			return Connection[passNode[initiativeRow]]{}, err
		}
		var d struct {
			Organization orgMeta                             `json:"organization"`
			Initiatives  Connection[passNode[initiativeRow]] `json:"initiatives"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[initiativeRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid initiatives response.", "", err)
		}
		org = d.Organization
		return d.Initiatives, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, &listMeta{Organization: org}, func(n passNode[initiativeRow]) string {
		return n.View.ID
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, node := range nodes {
			n := &node.View
			owner := n.Owner.DisplayName
			if owner == "" {
				owner = n.Owner.Name
			}
			rows = append(rows, s.SanitizeRow(n.SlugID, n.Name, n.Status, owner, n.TargetDate))
		}
		s.RenderTable(w, []string{"SLUG", "NAME", "STATUS", "OWNER", "TARGET"}, rows, []int{14, 36, 14, 18, 12})
	})
}

var initiativeIncludeAllowed = []string{"projects", "updates", "documents"}

type InitiativeGetCmd struct {
	ID      string `arg:"" help:"Initiative UUID, slug, or URL."`
	Include string `name:"include" help:"Comma-separated connections: projects,updates (JSON: initiativeUpdates),documents."`
	Full    bool   `name:"full" help:"Include all optional sub-connections."`
	Web     bool   `name:"web" help:"Open initiative URL in browser (skips content fetch)."`
}

func (c *InitiativeGetCmd) Run(rt *Runtime) error {
	inc, err := parseIncludeSet(c.Include, c.Full, initiativeIncludeAllowed)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	ref, urlWS := parseInitiativeRef(c.ID)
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
		raw, err := queryExec(rt.InflightCtx, client, `query InitiativeWeb($id: String!) {
  organization { id name urlKey }
  initiative(id: $id) { id slugId name url }
}`, map[string]any{"id": ref})
		if err != nil {
			return err
		}
		var d struct {
			Organization orgMeta               `json:"organization"`
			Initiative   *passNode[linearNode] `json:"initiative"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Initiative == nil {
			return clierr.NotFound(fmt.Sprintf("Initiative %q not found.", c.ID), "")
		}
		return emitWebOpen(rt, d.Initiative.View.URL, map[string]any{
			"id":     d.Initiative.View.ID,
			"slugId": d.Initiative.View.SlugID,
			"name":   d.Initiative.View.Name,
			"url":    d.Initiative.View.URL,
		}, d.Organization)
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
	raw, err := queryExec(rt.InflightCtx, client, q, map[string]any{"id": ref})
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
	var view enumStatusNode
	_ = json.Unmarshal(d.Initiative, &view)
	iid := view.ID
	// Each sub-connection continues independently without re-fetching `content`
	// or resetting finished connections' cursors.
	for _, sub := range []struct{ key, field, sel string }{
		{"projects", "projects", "id slugId name url status { id name type }"},
		{"updates", "initiativeUpdates", "id slugId body health url createdAt updatedAt user { id name displayName }"},
		{"documents", "documents", "id slugId title url updatedAt"},
	} {
		if inc[sub.key] {
			if err := paginateSubConnection(rt.InflightCtx, client, "initiative", iid, sub.field, subConnectionQuery("initiative", sub.field, sub.sel), initObj); err != nil {
				return err
			}
		}
	}
	descVal, descPres := presenceString(pm, "description")
	contVal, contPres := presenceString(pm, "content")
	meta := entityMeta{
		Organization: d.Organization,
		Hashes: map[string]string{
			"description": basis.TextToken(d.Organization.ID, "Initiative", iid, "description", descPres, descVal),
			"content":     basis.TextToken(d.Organization.ID, "Initiative", iid, "content", contPres, contVal),
		},
		Omitted: omitUnselected(initiativeIncludeAllowed, inc),
	}
	return emitSingleEntity(rt, initObj, meta, iid, func(s ui.Style, w io.Writer) {
		fields := [][2]string{
			{"ID", s.SanitizeLine(iid)},
			{"Slug", s.SanitizeLine(view.SlugID)},
			{"Status", s.SanitizeLine(view.Status)},
			{"Owner", s.SanitizeLine(view.Owner.DisplayName)},
			{"Target", s.SanitizeLine(view.TargetDate)},
			{"Summary", s.SanitizeLine(view.Description)},
		}
		s.RenderCard(w, view.Name, view.URL, fields, view.Content)
		renderIncludedSections(s, w, initObj, inc, []includedSection{
			{
				key: "projects", connField: "projects", title: "Projects",
				headers: []string{"SLUG", "NAME", "STATUS"}, maxWidths: []int{14, 40, 18},
				row: func(st ui.Style, m map[string]any) []string {
					n := viewOf[objectStatusNode](m)
					return []string{st.SanitizeLine(n.SlugID), st.SanitizeLine(n.Name), st.StatusBadge(n.Status.Type, n.Status.Name)}
				},
			},
			{
				key: "updates", connField: "initiativeUpdates", title: "Updates",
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
				key: "documents", connField: "documents", title: "Documents",
				headers: []string{"SLUG", "TITLE", "UPDATED"}, maxWidths: []int{14, 44, 24},
				row: func(st ui.Style, m map[string]any) []string {
					n := viewOf[linearNode](m)
					return st.SanitizeRow(n.SlugID, n.Title, n.UpdatedAt)
				},
			},
		})
		s.RenderFooter(w, "initiative", view.URL)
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
	normID, urlWS := parseInitiativeRef(id)
	if urlWS != "" {
		activeWS, err := fetchActiveOrgURLKey(ctx, client)
		if err != nil {
			return nil, err
		}
		if err := checkWorkspaceURLMatch(id, urlWS, activeWS); err != nil {
			return nil, err
		}
	}
	raw, err := queryExec(ctx, client, `query InitiativeSnap($id: String!) {
  organization { id name urlKey }
  initiative(id: $id) {
    id slugId name description content status targetDate color icon archivedAt trashed
    owner { id }
  }
}`, map[string]any{"id": normID})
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
	ID              string   `arg:"" help:"Initiative UUID, slug, or URL."`
	Name            string   `name:"name" help:"New initiative name."`
	Description     string   `name:"description" help:"New short description (literal text, <= 255 chars; protected)."`
	DescriptionFile string   `name:"description-file" help:"Read short description from file or '-'."`
	Content         string   `name:"content" help:"New Markdown content (literal text; protected)."`
	ContentFile     string   `name:"content-file" help:"Read Markdown content from file or '-'."`
	Edit            bool     `name:"edit" help:"Edit initiative Markdown content in external editor."`
	ReplaceOld      string   `name:"replace-old" help:"Unique literal substring in content to replace."`
	ReplaceNew      string   `name:"replace-new" help:"Replacement text for --replace-old."`
	Status          string   `name:"status" help:"Status (Active, Canceled, Completed, Planned, Proposed)."`
	TargetDate      string   `name:"target-date" help:"Planned target date (YYYY-MM-DD)."`
	ClearTargetDate bool     `name:"clear-target-date" help:"Clear target date."`
	Color           string   `name:"color" help:"Color hex string (#RGB or #RRGGBB)."`
	ClearColor      bool     `name:"clear-color" help:"Clear color."`
	Icon            string   `name:"icon" help:"Icon name."`
	ClearIcon       bool     `name:"clear-icon" help:"Clear icon."`
	Owner           string   `name:"owner" help:"Owner user email, name, UUID, or 'self'."`
	ClearOwner      bool     `name:"clear-owner" help:"Clear owner."`
	IfMatch         []string `name:"if-match" help:"Basis token for observed-value check: field=token (e.g. description=v2:..., content=v2:...; repeatable)."`
	BaseFile        string   `name:"base-file" help:"Saved v2 get --json file or '-'."`
	Expect          []string `name:"expect" help:"Assert the current value of a discrete field: field=value (references by ID, empty for none; repeatable)."`
	ExpectField     []string `name:"expect-field" help:"Assert the field still matches --base-file (field name; repeatable)."`
	Unprotected     bool     `name:"unprotected" help:"Skip observed-value check (keeps domain guards)."`
}

const initiativeUpdateMutation = `mutation UpdateInitiative($id: String!, $input: InitiativeUpdateInput!) {
  initiativeUpdate(id: $id, input: $input) {
    success
    initiative { id slugId name description status targetDate color icon url updatedAt }
  }
}`

func (c *InitiativeUpdateCmd) Run(rt *Runtime) error {
	hasName := rt.flagSet("name")
	hasDesc := rt.flagSet("description")
	hasDescFile := rt.flagSet("description-file")
	hasCont := rt.flagSet("content")
	hasContFile := rt.flagSet("content-file")
	hasRepOld := rt.flagSet("replace-old")
	hasRepNew := rt.flagSet("replace-new")
	hasStatus := rt.flagSet("status")
	hasTarget := rt.flagSet("target-date")
	hasColor := rt.flagSet("color")
	hasIcon := rt.flagSet("icon")
	hasOwner := rt.flagSet("owner")

	if hasName && strings.TrimSpace(c.Name) == "" {
		return clierr.Validation("`--name` must not be empty.", "")
	}
	if (hasTarget && c.ClearTargetDate) || (hasColor && c.ClearColor) || (hasIcon && c.ClearIcon) || (hasOwner && c.ClearOwner) {
		return clierr.Validation("Cannot combine a field flag with its matching `--clear-*` flag.", "")
	}
	if hasTarget {
		if err := validateCalendarDate("--target-date", c.TargetDate); err != nil {
			return err
		}
	}
	if hasColor {
		if err := validateHexColor("--color", c.Color); err != nil {
			return err
		}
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
	if wantDesc && utf8.RuneCountInString(newDesc) > 255 {
		return clierr.Validation(
			fmt.Sprintf("Initiative `--description` length is %d characters; maximum is 255.", utf8.RuneCountInString(newDesc)),
			"Put longer Markdown text in `--content` / `--content-file`.",
		)
	}
	newCont, wantCont, err := readTextInput(rt, "content", hasCont, c.Content, hasContFile, c.ContentFile, false, "")
	if err != nil {
		return err
	}
	if wantCont && newCont == "" {
		return clierr.Validation("Initiative `content` cannot be empty.", "Linear does not support clearing initiative `content` to empty.")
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
		if edited == "" {
			return clierr.Validation("Initiative `content` cannot be empty.", "Linear does not support clearing initiative `content` to empty.")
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
		if err = checkBaseExpectFields(baseDoc, expectBaseFields, initLookup, snap.Raw); err != nil {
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
	if err := guardTextField(snap.Org.ID, "Initiative", snap.ID, "description", dPres, snap.Desc, ifMatchMap, baseDoc, c.Unprotected, descChange); err != nil {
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
	if c.Edit && !c.Unprotected && basis.TextToken(snap.Org.ID, "Initiative", snap.ID, "content", cPres, snap.Content) != editTok {
		return clierr.Conflict("Initiative `content` changed while editing.", "Re-run `--edit` against the latest content.").
			WithDetails(map[string]any{"fields": []string{"content"}})
	}
	if err := guardTextField(snap.Org.ID, "Initiative", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, c.Unprotected, contChange); err != nil {
		return err
	}
	if hasRepOld {
		rep, _, err := applyReplaceOldNew(snap.Content, c.ReplaceOld, c.ReplaceNew, "content")
		if err != nil {
			return err
		}
		if rep == "" {
			return clierr.Validation("Initiative `content` cannot be empty.", "Linear does not support clearing initiative `content` to empty.")
		}
		newCont = rep
		wantCont = true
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
		return emitUpdateResult(rt, clierr.EffectNone, map[string]any{"id": snap.ID, "slugId": snap.SlugID, "name": snap.Name}, changes, "", readBackDiff{}, snap.ID, fmt.Sprintf("No changes for initiative %s.", snap.Name))
	}
	var rcpt struct {
		Initiative passNode[linearNode] `json:"initiative"`
	}
	if err := mutate(rt, client, initiativeUpdateMutation, map[string]any{"id": snap.ID, "input": input}, "initiativeUpdate", "Initiative update", &rcpt); err != nil {
		return err
	}
	if rcpt.Initiative.View.ID == "" {
		return receiptMismatch("Initiative update")
	}
	verStatus, rb := readBackWithBackoff(rt.InflightCtx, func(ctx context.Context) (string, readBackDiff) {
		after, err := fetchInitiativeSnapshot(ctx, client, snap.ID)
		if err != nil {
			return "unavailable", readBackDiff{}
		}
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
		if v, ok := input["status"].(string); ok && after.Status != v {
			d.different = append(d.different, "status")
		}
		chk := func(key, field string, cur *string) {
			if v, ok := input[key]; ok {
				var wp *string
				if s, isStr := v.(string); isStr {
					wp = &s
				}
				if !strPtrEqual(cur, wp) {
					d.different = append(d.different, field)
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
		return d.status(), d
	})
	return emitUpdateResult(rt, clierr.EffectApplied, rcpt.Initiative, changes, verStatus, rb, snap.ID, fmt.Sprintf("Updated initiative %s.", rcpt.Initiative.View.Name))
}
