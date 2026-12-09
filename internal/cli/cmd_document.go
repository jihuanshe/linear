package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

type DocumentCmd struct {
	List   DocumentListCmd   `cmd:"" help:"List documents."`
	Get    DocumentGetCmd    `cmd:"" help:"Get a single document by ID or slug."`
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
