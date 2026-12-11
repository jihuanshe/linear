package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

var documentURLRe = regexp.MustCompile(`(?i)^https?://linear\.app/([^/]+)/document/([^/?#]+)(?:[/?#].*)?$`)

func parseDocumentRef(ref string) (id string, workspace string) {
	return parseSlugURLRef(ref, documentURLRe)
}

type DocumentCmd struct {
	List   DocumentListCmd   `cmd:"" outputs:"text,json,jsonl,quiet" help:"List documents."`
	Get    DocumentGetCmd    `cmd:"" outputs:"text,json,quiet" help:"Get a single document by ID, slug, or URL."`
	Create DocumentCreateCmd `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Create a document attached to a project, issue, or initiative."`
	Update DocumentUpdateCmd `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Update a document with inline-comment anchor guard."`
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

// documentRow is the typed view of a `document list` node (see teamRow).
type documentRow struct {
	ID        string `json:"id"`
	SlugID    string `json:"slugId"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Project   struct {
		Name string `json:"name"`
	} `json:"project"`
	Issue struct {
		Identifier string `json:"identifier"`
	} `json:"issue"`
	Initiative struct {
		Name string `json:"name"`
	} `json:"initiative"`
}

func (c *DocumentListCmd) Run(rt *Runtime) error {
	limit, fetchAll, err := parseLimitArgs(c.Limit, rt.flagSet("limit"), c.All)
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
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[passNode[documentRow]], error) {
		vars := map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived}
		if len(filter) > 0 {
			vars["filter"] = filter
		}
		raw, err := queryExec(ctx, client, documentListQuery, vars)
		if err != nil {
			return Connection[passNode[documentRow]]{}, err
		}
		var d struct {
			Organization orgMeta                           `json:"organization"`
			Documents    Connection[passNode[documentRow]] `json:"documents"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[documentRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid documents response.", "", err)
		}
		org = d.Organization
		return d.Documents, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, &listMeta{Organization: org}, func(n passNode[documentRow]) string {
		return n.View.ID
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, node := range nodes {
			n := &node.View
			parent := n.Project.Name
			if parent == "" {
				parent = n.Issue.Identifier
			}
			if parent == "" {
				parent = n.Initiative.Name
			}
			rows = append(rows, s.SanitizeRow(n.SlugID, n.Title, parent, n.UpdatedAt))
		}
		s.RenderTable(w, []string{"SLUG", "TITLE", "PARENT", "UPDATED"}, rows, []int{14, 40, 22, 24})
	})
}

var documentIncludeAllowed = []string{"comments"}

type DocumentGetCmd struct {
	ID      string `arg:"" help:"Document UUID, slug, or URL."`
	Include string `name:"include" help:"Comma-separated connections: comments."`
	Full    bool   `name:"full" help:"Include all optional sub-connections."`
	Web     bool   `name:"web" help:"Open document URL in browser (skips content fetch)."`
}

func (c *DocumentGetCmd) Run(rt *Runtime) error {
	inc, err := parseIncludeSet(c.Include, c.Full, documentIncludeAllowed)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	ref, urlWS := parseDocumentRef(c.ID)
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
		raw, err := queryExec(rt.InflightCtx, client, `query DocumentWeb($id: String!) {
  organization { id name urlKey }
  document(id: $id) { id slugId title url }
}`, map[string]any{"id": ref})
		if err != nil {
			return err
		}
		var d struct {
			Organization orgMeta               `json:"organization"`
			Document     *passNode[linearNode] `json:"document"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Document == nil {
			return clierr.NotFound(fmt.Sprintf("Document %q not found.", c.ID), "")
		}
		return emitWebOpen(rt, d.Document.View.URL, map[string]any{
			"id":     d.Document.View.ID,
			"slugId": d.Document.View.SlugID,
			"title":  d.Document.View.Title,
			"url":    d.Document.View.URL,
		}, d.Organization)
	}
	extra := ""
	if inc["comments"] {
		extra = "\n    comments(first: 50) { nodes { id body quotedText archivedAt resolvedAt createdAt updatedAt user { id name displayName } externalUser { id name displayName email } botActor { id name type subType userDisplayName } parent { id } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }"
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
	raw, err := queryExec(rt.InflightCtx, client, q, map[string]any{"id": ref})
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
	var view linearNode
	_ = json.Unmarshal(d.Document, &view)
	did := view.ID
	if inc["comments"] {
		sel := "id body quotedText archivedAt resolvedAt createdAt updatedAt user { id name displayName } externalUser { id name displayName email } botActor { id name type subType userDisplayName } parent { id }"
		if err := paginateSubConnection(rt.InflightCtx, client, "document", did, "comments", subConnectionQuery("document", "comments", sel), docObj); err != nil {
			return err
		}
	}
	contVal, contPres := presenceString(pm, "content")
	meta := entityMeta{
		Organization: d.Organization,
		Hashes: map[string]string{
			"content": basis.TextToken(d.Organization.ID, "Document", did, "content", contPres, contVal),
		},
		Omitted: omitUnselected(documentIncludeAllowed, inc),
	}
	return emitSingleEntity(rt, docObj, meta, did, func(s ui.Style, w io.Writer) {
		parent := view.Project.Name
		if parent == "" {
			parent = view.Issue.Identifier
		}
		if parent == "" {
			parent = view.Initiative.Name
		}
		fields := [][2]string{
			{"ID", s.SanitizeLine(did)},
			{"Slug", s.SanitizeLine(view.SlugID)},
			{"Parent", s.SanitizeLine(parent)},
			{"Updated", s.SanitizeLine(view.UpdatedAt)},
		}
		s.RenderCard(w, view.Title, view.URL, fields, view.Content)
		renderIncludedSections(s, w, docObj, inc, []includedSection{
			{
				key: "comments", connField: "comments", title: "Comments",
				headers: []string{"ID", "AUTHOR", "STATE", "CREATED", "BODY"}, maxWidths: []int{36, 16, 10, 24, 60},
				row: func(st ui.Style, m map[string]any) []string {
					n := viewOf[linearNode](m)
					author := n.User.DisplayName
					if author == "" {
						author = commentAuthorName(n)
					}
					// Any non-null resolvedAt counts, so this stays a raw read.
					state := "open"
					if m["resolvedAt"] != nil {
						state = "resolved"
					}
					return []string{st.SanitizeLine(n.ID), st.SanitizeLine(author), state, st.SanitizeLine(n.CreatedAt), st.SanitizeLine(n.Body)}
				},
			},
		})
	})
}

type DocumentCreateCmd struct {
	Title       string `name:"title" required:"" help:"Document title."`
	Content     string `name:"content" help:"Markdown content (literal text; does not read @file or '-')."`
	ContentFile string `name:"content-file" help:"Read Markdown content from file or '-'."`
	Edit        bool   `name:"edit" help:"Compose Markdown content in external editor."`
	Icon        string `name:"icon" help:"Optional icon name."`
	Project     string `name:"project" help:"Attach to project (exactly one of --project, --issue, or --initiative is required)."`
	Issue       string `name:"issue" help:"Attach to issue (exactly one of --project, --issue, or --initiative is required)."`
	Initiative  string `name:"initiative" help:"Attach to initiative (exactly one of --project, --issue, or --initiative is required)."`
}

const documentCreateMutation = `mutation CreateDocument($input: DocumentCreateInput!) {
  documentCreate(input: $input) {
    success
    document { id slugId title icon url createdAt updatedAt }
  }
}`

func (c *DocumentCreateCmd) Run(rt *Runtime) error {
	if strings.TrimSpace(c.Title) == "" {
		return clierr.Validation("`--title` must not be empty.", "")
	}
	for _, p := range []struct{ flag, val string }{
		{"project", c.Project},
		{"issue", c.Issue},
		{"initiative", c.Initiative},
	} {
		if rt.flagSet(p.flag) && strings.TrimSpace(p.val) == "" {
			return clierr.Validation(fmt.Sprintf("`--%s` must not be empty.", p.flag), "")
		}
	}
	parentCount := 0
	if strings.TrimSpace(c.Project) != "" {
		parentCount++
	}
	if strings.TrimSpace(c.Issue) != "" {
		parentCount++
	}
	if strings.TrimSpace(c.Initiative) != "" {
		parentCount++
	}
	if parentCount == 0 {
		return clierr.Validation(
			"A parent is required: specify exactly one of `--project`, `--issue`, or `--initiative`.",
			"Pass `--project <ref>`, `--issue <ref>`, or `--initiative <ref>`.",
		)
	}
	if parentCount > 1 {
		return clierr.Validation(
			"Specify exactly one of `--project`, `--issue`, or `--initiative`.",
			"A document must belong to exactly one parent entity.",
		)
	}
	content, hasContent, err := readTextInput(rt, "content", rt.flagSet("content"), c.Content, rt.flagSet("content-file"), c.ContentFile, c.Edit, "")
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	input := map[string]any{"title": c.Title}
	if hasContent {
		input["content"] = content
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
	var created struct {
		Document passNode[linearNode] `json:"document"`
	}
	if err := mutate(rt, client, documentCreateMutation, map[string]any{"input": input}, "documentCreate", "Document creation", &created); err != nil {
		return err
	}
	if created.Document.View.ID == "" {
		return receiptMismatch("Document creation")
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: created.Document})
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, created.Document.View.ID)
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Created document %s (%s)\n", rt.sanitizeLine(created.Document.View.Title), rt.sanitizeLine(created.Document.View.ID))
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
	normID, urlWS := parseDocumentRef(id)
	if urlWS != "" {
		activeWS, err := fetchActiveOrgURLKey(ctx, client)
		if err != nil {
			return nil, err
		}
		if err := checkWorkspaceURLMatch(id, urlWS, activeWS); err != nil {
			return nil, err
		}
	}
	raw, err := queryExec(ctx, client, `query DocumentSnap($id: String!) {
  organization { id name urlKey }
  document(id: $id) {
    id slugId title content icon archivedAt trashed
    project { id }
  }
}`, map[string]any{"id": normID})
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
	ID              string   `arg:"" help:"Document UUID, slug, or URL."`
	Title           string   `name:"title" help:"New document title."`
	Content         string   `name:"content" help:"New Markdown content (literal text; protected)."`
	ContentFile     string   `name:"content-file" help:"Read Markdown content from file or '-'."`
	Edit            bool     `name:"edit" help:"Edit Markdown content in external editor."`
	ReplaceOld      string   `name:"replace-old" help:"Unique literal substring in content to replace."`
	ReplaceNew      string   `name:"replace-new" help:"Replacement text for --replace-old."`
	Icon            string   `name:"icon" help:"New icon name."`
	ClearIcon       bool     `name:"clear-icon" help:"Clear icon."`
	Project         string   `name:"project" help:"Move document to project."`
	AllowAnchorLoss bool     `name:"allow-anchor-loss" help:"Allow replacing content even when active inline comment anchors exist."`
	IfMatch         []string `name:"if-match" help:"Basis token for observed-value check: field=token (e.g. content=v2:...; repeatable)."`
	BaseFile        string   `name:"base-file" help:"Saved v2 get --json file or '-'."`
	Expect          []string `name:"expect" help:"Assert the current value of a discrete field: field=value (references by ID, empty for none; repeatable)."`
	ExpectField     []string `name:"expect-field" help:"Assert the field still matches --base-file (field name; repeatable)."`
	Unprotected     bool     `name:"unprotected" help:"Skip observed-value check (never skips inline comment anchor guard)."`
}

const documentUpdateMutation = `mutation UpdateDocument($id: String!, $input: DocumentUpdateInput!) {
  documentUpdate(id: $id, input: $input) {
    success
    document { id slugId title icon url updatedAt }
  }
}`

func (c *DocumentUpdateCmd) Run(rt *Runtime) error {
	hasTitle := rt.flagSet("title")
	hasContent := rt.flagSet("content")
	hasContentFile := rt.flagSet("content-file")
	hasRepOld := rt.flagSet("replace-old")
	hasRepNew := rt.flagSet("replace-new")
	hasIcon := rt.flagSet("icon")
	hasProject := rt.flagSet("project")

	if hasTitle && strings.TrimSpace(c.Title) == "" {
		return clierr.Validation("`--title` must not be empty.", "")
	}
	if hasIcon && c.ClearIcon {
		return clierr.Validation("Cannot combine a field flag with its matching `--clear-*` flag.", "")
	}
	if err := checkReplacePair(hasRepOld, hasRepNew, c.ReplaceOld, hasContent, hasContentFile, c.Edit); err != nil {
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
	newCont, wantCont, err := readTextInput(rt, "content", hasContent, c.Content, hasContentFile, c.ContentFile, false, "")
	if err != nil {
		return err
	}
	if wantCont && newCont == "" {
		return clierr.Validation("Document `content` cannot be empty.", "Linear does not support clearing document `content` to empty.")
	}
	baseDoc, err := loadBaseFile(rt, c.BaseFile)
	if err != nil {
		return err
	}
	if !hasTitle && !wantCont && !c.Edit && !hasRepOld && !hasIcon && !c.ClearIcon && !hasProject {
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
		edited, _, err := readTextInput(rt, "content", false, "", false, "", true, strPtrVal(snap.Content))
		if err != nil {
			return err
		}
		if edited == "" {
			return clierr.Validation("Document `content` cannot be empty.", "Linear does not support clearing document `content` to empty.")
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
		rep, changed, err := applyReplaceOldNew(snap.Content, c.ReplaceOld, c.ReplaceNew, "content")
		if err != nil {
			return err
		}
		if rep == "" {
			return clierr.Validation("Document `content` cannot be empty.", "Linear does not support clearing document `content` to empty.")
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
		if err = checkBaseExpectFields(baseDoc, expectBaseFields, docLookup, snap.Raw); err != nil {
			return err
		}
	}
	_, cPres := snap.Raw["content"]
	contChange := textUntouched
	switch {
	case c.Edit || hasRepOld:
		contChange = textDerived
	case wantCont:
		contChange = textReplaced
	}
	if c.Edit && !c.Unprotected && basis.TextToken(snap.Org.ID, "Document", snap.ID, "content", cPres, snap.Content) != editTok {
		return clierr.Conflict("Document `content` changed while editing.", "Re-run `--edit` against the latest content.").
			WithDetails(map[string]any{"fields": []string{"content"}})
	}
	if err := guardTextField(snap.Org.ID, "Document", snap.ID, "content", cPres, snap.Content, ifMatchMap, baseDoc, c.Unprotected, contChange); err != nil {
		return err
	}
	if hasRepOld {
		rep, _, err := applyReplaceOldNew(snap.Content, c.ReplaceOld, c.ReplaceNew, "content")
		if err != nil {
			return err
		}
		if rep == "" {
			return clierr.Validation("Document `content` cannot be empty.", "Linear does not support clearing document `content` to empty.")
		}
		newCont = rep
		wantCont = true
	}

	input := map[string]any{}
	var changes []changeEntry
	addChange := func(field, verdict string) {
		changes = append(changes, changeEntry{Field: field, Verdict: verdict})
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
	}

	if len(input) == 0 {
		return emitUpdateResult(rt, clierr.EffectNone, map[string]any{"id": snap.ID, "slugId": snap.SlugID, "title": snap.Title}, changes, "", readBackDiff{}, snap.ID, fmt.Sprintf("No changes for document %s.", snap.Title))
	}
	var rcpt struct {
		Document passNode[linearNode] `json:"document"`
	}
	if err := mutate(rt, client, documentUpdateMutation, map[string]any{"id": snap.ID, "input": input}, "documentUpdate", "Document update", &rcpt); err != nil {
		return err
	}
	if rcpt.Document.View.ID == "" {
		return receiptMismatch("Document update")
	}
	verStatus, rb := readBackWithBackoff(rt.InflightCtx, func(ctx context.Context) (string, readBackDiff) {
		after, err := fetchDocumentSnapshot(ctx, client, snap.ID)
		if err != nil {
			return "unavailable", readBackDiff{}
		}
		var d readBackDiff
		if v, ok := input["title"].(string); ok && after.Title != v {
			d.different = append(d.different, "title")
		}
		if v, ok := input["content"].(string); ok {
			d.checkMarkdown("content", v, after.Content)
		}
		if v, exists := input["icon"]; exists {
			var wp *string
			if s, ok := v.(string); ok {
				wp = &s
			}
			if !strPtrEqual(after.Icon, wp) {
				d.different = append(d.different, "icon")
			}
		}
		if v, exists := input["projectId"]; exists {
			got := ""
			if after.Project != nil {
				got = after.Project.ID
			}
			want, _ := v.(string)
			if got != want {
				d.different = append(d.different, "project")
			}
		}
		return d.status(), d
	})
	return emitUpdateResult(rt, clierr.EffectApplied, rcpt.Document, changes, verStatus, rb, snap.ID, fmt.Sprintf("Updated document %s.", rcpt.Document.View.Title))
}
