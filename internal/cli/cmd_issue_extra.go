package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

// ---------------------------------------------------------------------------
// issue delete

type IssueDeleteCmd struct {
	ID        string `arg:"" help:"Issue UUID, identifier, or URL."`
	Permanent bool   `name:"permanent" help:"Permanently delete instead of moving to trash."`
	Yes       bool   `name:"yes" short:"y" help:"Confirm deletion without prompting."`
}

const issueDeleteMutation = `mutation DeleteIssue($id: String!, $permanentlyDelete: Boolean) {
  issueDelete(id: $id, permanentlyDelete: $permanentlyDelete) {
    success
    entity { id }
  }
}`

func (c *IssueDeleteCmd) Run(rt *Runtime) error {
	if err := confirmDelete(rt, c.Yes, fmt.Sprintf("Delete issue %s?", c.ID)); err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	snap, err := fetchIssueSnapshot(rt.InflightCtx, client, c.ID)
	if err != nil {
		return err
	}
	if !c.Permanent && snap.Record.Trashed != nil && *snap.Record.Trashed {
		data := map[string]any{
			"id":         snap.Record.ID,
			"identifier": snap.Record.Identifier,
			"permanent":  false,
		}
		if rt.Root.JSON {
			return emitReceipt(rt, writeReceipt{Effect: clierr.EffectNone, Data: data})
		}
		if !rt.Root.Quiet {
			_, _ = fmt.Fprintf(rt.Stdout, "Issue %s already trashed\n", snap.Record.Identifier)
		}
		return nil
	}
	vars := map[string]any{"id": snap.Record.ID}
	if c.Permanent {
		vars["permanentlyDelete"] = true
	}
	var deleted struct {
		Entity *struct {
			ID string `json:"id"`
		} `json:"entity"`
	}
	if err := mutate(rt, client, issueDeleteMutation, vars, "issueDelete", "Issue deletion", &deleted); err != nil {
		return err
	}
	if deleted.Entity != nil && deleted.Entity.ID != "" && !strings.EqualFold(deleted.Entity.ID, snap.Record.ID) {
		return receiptMismatch("Issue deletion")
	}
	data := map[string]any{
		"id":         snap.Record.ID,
		"identifier": snap.Record.Identifier,
		"permanent":  c.Permanent,
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: data})
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Deleted %s\n", snap.Record.Identifier)
	}
	return nil
}

// ---------------------------------------------------------------------------
// issue attach

type IssueAttachCmd struct {
	ID          string `arg:"" help:"Issue UUID, identifier, or URL."`
	Target      string `arg:"" help:"Local file to upload, or an http(s) URL to link."`
	Title       string `name:"title" help:"Attachment title (for files defaults to filename; for URLs omit to let Linear fetch or default the page title)."`
	Subtitle    string `name:"subtitle" help:"Optional attachment subtitle."`
	ContentType string `name:"content-type" help:"Override MIME content type (file only)."`
	Public      bool   `name:"public" help:"Upload as public asset (file only)."`
	Metadata    string `name:"metadata" help:"JSON object metadata, inline, @file, or '-' (URL only)."`
}

// urlSchemeRe matches RFC 3986 schemes of length >= 2 (avoiding single-letter Windows drive prefixes like C:\).
var urlSchemeRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]+):`)

func (c *IssueAttachCmd) Run(rt *Runtime) error {
	if rt.flagSet("title") && strings.TrimSpace(c.Title) == "" {
		return clierr.Validation("`--title` cannot be empty.", "Provide a non-empty title or omit `--title`.")
	}
	if m := urlSchemeRe.FindStringSubmatch(strings.TrimSpace(c.Target)); m != nil {
		scheme := strings.ToLower(m[1])
		if scheme != "http" && scheme != "https" {
			return clierr.Validation(
				fmt.Sprintf("Unsupported URL scheme %q in %q: only http and https URLs are supported.", scheme, c.Target),
				"Pass an http(s) URL to link, or a local file path to upload (prefix relative paths containing ':' with './').",
			)
		}
		if strings.ContainsFunc(c.Target, unicode.IsSpace) {
			return clierr.Validation(
				fmt.Sprintf("Invalid URL %q: URL must not contain whitespace.", c.Target),
				"Percent-encode spaces (e.g. `%20`) or remove whitespace.",
			)
		}
		u, err := url.Parse(c.Target)
		if err != nil {
			return clierr.Validation(fmt.Sprintf("Invalid URL %q: %v", c.Target, err), "")
		}
		if u.Host == "" {
			return clierr.Validation(fmt.Sprintf("Invalid URL %q: missing host.", c.Target), "")
		}
		if rt.flagSet("content-type") || rt.flagSet("public") {
			return clierr.Validation("`--content-type` and `--public` apply only to file uploads.", "")
		}
		return c.linkURL(rt)
	}
	if rt.flagSet("metadata") {
		return clierr.Validation("`--metadata` applies only to URL attachments.", "")
	}
	fileBytes, err := os.ReadFile(c.Target)
	if err != nil {
		return clierr.Validation(fmt.Sprintf("Failed to read file %q: %v", c.Target, err), "")
	}
	filename := filepath.Base(c.Target)
	contentType := c.ContentType
	if contentType == "" {
		contentType = mime.TypeByExtension(filepath.Ext(filename))
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	}
	title := c.Title
	if title == "" {
		title = filename
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	snap, err := fetchIssueSnapshot(rt.InflightCtx, client, c.ID)
	if err != nil {
		return err
	}
	if err := checkArchivedWritable("issue", snap.Record.ArchivedAt, snap.Record.Trashed); err != nil {
		return err
	}
	uploaded, err := performFileUpload(rt, client, filename, contentType, fileBytes, c.Public)
	if err != nil {
		return err
	}
	// Preserve independent upload receipt; if attachmentCreate fails after upload,
	// effect is still `applied` so callers know the file was uploaded.
	rt.recordEffect(clierr.EffectApplied)

	attInp := map[string]any{
		"issueId": snap.Record.ID,
		"url":     uploaded.AssetURL,
		"title":   title,
	}
	if c.Subtitle != "" {
		attInp["subtitle"] = c.Subtitle
	}
	var att struct {
		Attachment passNode[linearNode] `json:"attachment"`
	}
	err = mutate(rt, client, `mutation AttachFile($input: AttachmentCreateInput!) {
  attachmentCreate(input: $input) {
    success
    attachment { id title subtitle url sourceType createdAt updatedAt }
  }
}`, map[string]any{"input": attInp}, "attachmentCreate", "Attachment creation", &att)
	if err == nil && att.Attachment.View.ID == "" {
		err = receiptMismatch("Attachment creation")
	}
	if err != nil {
		// The upload itself already applied; keep the asset URL so callers can link it.
		ce := clierr.As(err)
		return ce.WithEffect(clierr.MergeEffect(ce.Effect, clierr.EffectApplied)).WithDetails(map[string]any{"assetUrl": uploaded.AssetURL})
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: att.Attachment})
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, att.Attachment.View.ID)
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Attached %s to %s (%s)\n", rt.sanitizeLine(title), rt.sanitizeLine(snap.Record.Identifier), rt.sanitizeLine(uploaded.AssetURL))
	return err
}

type attachmentRow struct {
	ID         string         `json:"id"`
	Title      string         `json:"title"`
	Subtitle   *string        `json:"subtitle"`
	URL        string         `json:"url"`
	SourceType *string        `json:"sourceType"`
	Metadata   map[string]any `json:"metadata"`
}

func jsonMapEqual(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ab, bb)
}

func findIssueAttachmentByURL(ctx context.Context, client *graphql.Client, issueID, targetURL string) (*passNode[attachmentRow], error) {
	match := func(n passNode[attachmentRow]) bool { return n.View.URL == targetURL }
	nodes, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[passNode[attachmentRow]], error) {
		raw, err := queryExec(ctx, client, `query IssueAttachmentsByURL($id: String!, $first: Int, $after: String) {
  issue(id: $id) {
    attachments(first: $first, after: $after) {
      nodes { id title subtitle url sourceType metadata createdAt updatedAt }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": issueID, "first": first, "after": after})
		if err != nil {
			return Connection[passNode[attachmentRow]]{}, err
		}
		var d struct {
			Issue *struct {
				Attachments Connection[passNode[attachmentRow]] `json:"attachments"`
			} `json:"issue"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[attachmentRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issue attachments response.", "", err)
		}
		if d.Issue == nil {
			return Connection[passNode[attachmentRow]]{}, clierr.NotFound(fmt.Sprintf("Issue %q not found.", issueID), "")
		}
		return stopAtMatch(d.Issue.Attachments, match), nil
	})
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(nodes, match); i >= 0 {
		n := nodes[i]
		return &n, nil
	}
	return nil, nil
}

func (c *IssueAttachCmd) linkURL(rt *Runtime) error {
	hasTitle := rt.flagSet("title")
	hasSubtitle := rt.flagSet("subtitle")
	hasMeta := rt.flagSet("metadata")
	if hasMeta && c.Metadata == "-" {
		if err := rt.StdinGuard.Claim("`--metadata -`"); err != nil {
			return err
		}
	}
	var meta map[string]any
	if hasMeta {
		m, err := readJSONObjectSpec("--metadata", c.Metadata, rt.StdinGuard)
		if err != nil {
			return err
		}
		meta = m
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	snap, err := fetchIssueSnapshot(rt.InflightCtx, client, c.ID)
	if err != nil {
		return err
	}
	if err := checkArchivedWritable("issue", snap.Record.ArchivedAt, snap.Record.Trashed); err != nil {
		return err
	}
	existing, err := findIssueAttachmentByURL(rt.InflightCtx, client, snap.Record.ID, c.Target)
	if err != nil {
		return err
	}

	const createAttachmentMutation = `mutation CreateAttachment($input: AttachmentCreateInput!) { attachmentCreate(input: $input) { success attachment { id title subtitle url sourceType metadata createdAt updatedAt } } }`
	const linkURLMutation = `mutation LinkURL($issueId: String!, $url: String!, $title: String) { attachmentLinkURL(issueId: $issueId, url: $url, title: $title) { success attachment { id title subtitle url sourceType metadata createdAt updatedAt } } }`

	var query, field string
	var vars map[string]any
	updatingExisting := false
	if existing != nil {
		titleChanged := hasTitle && c.Title != existing.View.Title
		subtitleChanged := hasSubtitle && c.Subtitle != strPtrVal(existing.View.Subtitle)
		metaChanged := hasMeta && !jsonMapEqual(meta, existing.View.Metadata)
		if !titleChanged && !subtitleChanged && !metaChanged {
			if rt.Root.JSON {
				return emitReceipt(rt, writeReceipt{Effect: clierr.EffectNone, Data: *existing})
			}
			if rt.Root.Quiet {
				_, err = fmt.Fprintln(rt.Stdout, existing.View.ID)
				return err
			}
			_, err = fmt.Fprintf(rt.Stdout, "Already linked %s on %s\n", c.Target, snap.Record.Identifier)
			return err
		}
		updatingExisting = true
		title := existing.View.Title
		if titleChanged {
			title = c.Title
		}
		if title == "" {
			title = c.Target
		}
		inp := map[string]any{"issueId": snap.Record.ID, "url": c.Target, "title": title}
		if subtitleChanged {
			if c.Subtitle == "" {
				inp["subtitle"] = nil
			} else {
				inp["subtitle"] = c.Subtitle
			}
		}
		if metaChanged {
			inp["metadata"] = meta
		}
		query = createAttachmentMutation
		field = "attachmentCreate"
		vars = map[string]any{"input": inp}
	} else if c.Subtitle != "" || meta != nil {
		title := c.Title
		if title == "" {
			title = c.Target
		}
		inp := map[string]any{"issueId": snap.Record.ID, "url": c.Target, "title": title}
		if c.Subtitle != "" {
			inp["subtitle"] = c.Subtitle
		}
		if meta != nil {
			inp["metadata"] = meta
		}
		query = createAttachmentMutation
		field = "attachmentCreate"
		vars = map[string]any{"input": inp}
	} else {
		query = linkURLMutation
		field = "attachmentLinkURL"
		vars = map[string]any{"issueId": snap.Record.ID, "url": c.Target}
		if c.Title != "" {
			vars["title"] = c.Title
		}
	}
	var linked struct {
		Attachment passNode[linearNode] `json:"attachment"`
	}
	if err := mutate(rt, client, query, vars, field, "Attachment link", &linked); err != nil {
		return err
	}
	att := linked.Attachment
	if att.View.ID == "" {
		return receiptMismatch("Attachment link")
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: att})
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, att.View.ID)
		return err
	}
	if updatingExisting {
		_, err = fmt.Fprintf(rt.Stdout, "Updated attachment %s on %s\n", c.Target, snap.Record.Identifier)
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Linked %s on %s\n", c.Target, snap.Record.Identifier)
	return err
}

// ---------------------------------------------------------------------------
// issue comment (5 leaves: get, add, update, delete, resolve)

type IssueCommentCmd struct {
	Get     CommentGetCmd     `cmd:"" outputs:"text,json,quiet" help:"Get a single comment with meta.hashes.body."`
	Add     CommentAddCmd     `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Add a comment or thread reply to an issue."`
	Update  CommentUpdateCmd  `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Update a comment body with write protection."`
	Delete  CommentDeleteCmd  `cmd:"" outputs:"text,json,quiet" writes:"true" interactive:"true" help:"Delete a comment."`
	Resolve CommentResolveCmd `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Resolve a root comment thread, or reopen it with --reopen."`
}

type commentSnap struct {
	Org              orgMeta
	Raw              json.RawMessage
	Fields           types.PresenceMap
	ID               string
	Body             *string
	ArchivedAt       *string
	Parent           *string
	Issue            *string
	IssueArchivedAt  *string
	IssueTrashed     *bool
	ResolvedAt       *string
	ResolvingComment *string
}

func (cs *commentSnap) checkWritable() error {
	if err := checkArchivedWritable("comment", cs.ArchivedAt, nil); err != nil {
		return err
	}
	return checkArchivedWritable("issue", cs.IssueArchivedAt, cs.IssueTrashed)
}

func fetchCommentSnap(ctx context.Context, client *graphql.Client, id string) (*commentSnap, error) {
	raw, err := queryExec(ctx, client, `query GetComment($id: String!) {
  organization { id name urlKey }
  comment(id: $id) {
    id body quotedText url createdAt updatedAt editedAt resolvedAt archivedAt
    issue { id identifier archivedAt trashed }
    parent { id }
    user { id name displayName }
    externalUser { id name displayName email }
    botActor { id name type subType userDisplayName }
    resolvingUser { id name displayName }
    resolvingComment { id }
  }
}`, map[string]any{"id": id})
	if err != nil {
		return nil, err
	}
	var env struct {
		Organization orgMeta         `json:"organization"`
		Comment      json.RawMessage `json:"comment"`
	}
	if err := raw.DecodeData(&env); err != nil {
		return nil, clierr.Wrap(clierr.GraphQLError, "Invalid comment response.", "", err)
	}
	if len(env.Comment) == 0 || string(env.Comment) == "null" {
		return nil, clierr.NotFound(fmt.Sprintf("Comment %q not found.", id), "")
	}
	pm, err := types.ParsePresenceMap(env.Comment)
	if err != nil {
		return nil, err
	}
	var rec struct {
		ID         string  `json:"id"`
		Body       *string `json:"body"`
		ArchivedAt *string `json:"archivedAt"`
		ResolvedAt *string `json:"resolvedAt"`
		Parent     *struct {
			ID string `json:"id"`
		} `json:"parent"`
		Issue *struct {
			ID         string  `json:"id"`
			ArchivedAt *string `json:"archivedAt"`
			Trashed    *bool   `json:"trashed"`
		} `json:"issue"`
		ResolvingComment *struct {
			ID string `json:"id"`
		} `json:"resolvingComment"`
	}
	_ = json.Unmarshal(env.Comment, &rec)
	cs := &commentSnap{
		Org:        env.Organization,
		Raw:        env.Comment,
		Fields:     pm,
		ID:         rec.ID,
		Body:       rec.Body,
		ArchivedAt: rec.ArchivedAt,
		ResolvedAt: rec.ResolvedAt,
	}
	if rec.Parent != nil {
		cs.Parent = &rec.Parent.ID
	}
	if rec.Issue != nil {
		cs.Issue = &rec.Issue.ID
		cs.IssueArchivedAt = rec.Issue.ArchivedAt
		cs.IssueTrashed = rec.Issue.Trashed
	}
	if rec.ResolvingComment != nil {
		cs.ResolvingComment = &rec.ResolvingComment.ID
	}
	return cs, nil
}

type CommentGetCmd struct {
	ID string `arg:"" help:"Comment UUID."`
}

func (c *CommentGetCmd) Run(rt *Runtime) error {
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	cs, err := fetchCommentSnap(rt.InflightCtx, client, c.ID)
	if err != nil {
		return err
	}
	tok := basis.TextToken(cs.Org.ID, "Comment", cs.ID, "body", cs.Fields.Has("body"), cs.Body)
	dataObj := decodeRawMap(cs.Raw)
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, entityEnvelope{
			Data: dataObj,
			Meta: entityMeta{Organization: cs.Org, Hashes: map[string]string{"body": tok}},
		}, rt.outputOptions(false))
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, cs.ID)
		return err
	}
	st := ui.NewStyle(rt.StdoutTTY)
	body := ""
	if cs.Body != nil {
		body = *cs.Body
	}
	var view linearNode
	_ = json.Unmarshal(cs.Raw, &view)
	st.RenderCard(rt.Stdout, fmt.Sprintf("Comment %s", cs.ID), view.URL, [][2]string{
		{"Author", st.SanitizeLine(commentAuthorName(view))},
		{"Issue", st.SanitizeLine(view.Issue.Identifier)},
		{"Created", st.SanitizeLine(view.CreatedAt)},
	}, body)
	return nil
}

type CommentAddCmd struct {
	Issue      string `arg:"" help:"Issue UUID, identifier, or URL."`
	Body       string `name:"body" help:"Comment body verbatim (never expands @file or -)."`
	BodyFile   string `name:"body-file" help:"Read comment body from file path or '-' (stdin)."`
	Edit       bool   `name:"edit" help:"Compose comment body in configured editor."`
	Parent     string `name:"parent" help:"Reply to a root comment UUID."`
	QuotedText string `name:"quoted-text" help:"Optional quoted text snippet."`
}

func (c *CommentAddCmd) Run(rt *Runtime) error {
	hasBody := rt.flagSet("body")
	hasBodyFile := rt.flagSet("body-file")
	if hasBodyFile && c.BodyFile == "-" {
		if err := rt.StdinGuard.Claim("`--body-file -`"); err != nil {
			return err
		}
	}
	body, hasText, err := readTextInput(rt, "body", hasBody, c.Body, hasBodyFile, c.BodyFile, c.Edit, "")
	if err != nil {
		return err
	}
	if !hasText || strings.TrimSpace(body) == "" {
		return clierr.Validation("Comment body must not be empty.", "Pass `--body`, `--body-file <path|->`, or `--edit`.")
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	snap, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Issue)
	if err != nil {
		return err
	}
	if err := checkArchivedWritable("issue", snap.Record.ArchivedAt, snap.Record.Trashed); err != nil {
		return err
	}
	inp := map[string]any{
		"issueId": snap.Record.ID,
		"body":    body,
	}
	if c.Parent != "" {
		parent, err := fetchCommentSnap(rt.InflightCtx, client, c.Parent)
		if err != nil {
			return err
		}
		if err := parent.checkWritable(); err != nil {
			return err
		}
		if parent.Parent != nil {
			return clierr.Validation("Cannot reply to a nested reply; pass the thread's root comment ID.", "")
		}
		if parent.Issue != nil && *parent.Issue != snap.Record.ID {
			return clierr.Validation("Parent comment belongs to a different issue.", "")
		}
		inp["parentId"] = parent.ID
	}
	if c.QuotedText != "" {
		inp["quotedText"] = c.QuotedText
	}
	var rcpt struct {
		Comment passNode[linearNode] `json:"comment"`
	}
	if err := mutate(rt, client, `mutation AddComment($input: CommentCreateInput!) { commentCreate(input: $input) { success comment { id url createdAt updatedAt issue { id identifier } parent { id } } } }`, map[string]any{"input": inp}, "commentCreate", "Comment creation", &rcpt); err != nil {
		return err
	}
	if rcpt.Comment.View.ID == "" {
		return receiptMismatch("Comment creation")
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: rcpt.Comment})
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, rcpt.Comment.View.ID)
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Added comment %s on %s\n", rcpt.Comment.View.ID, snap.Record.Identifier)
	return err
}

type CommentUpdateCmd struct {
	ID          string   `arg:"" help:"Comment UUID."`
	Body        string   `name:"body" help:"Replacement comment body verbatim."`
	BodyFile    string   `name:"body-file" help:"Read replacement comment body from file path or '-' (stdin)."`
	Edit        bool     `name:"edit" help:"Edit comment body in configured editor."`
	ReplaceOld  string   `name:"replace-old" help:"Unique literal substring to replace inside body."`
	ReplaceNew  string   `name:"replace-new" help:"Replacement text paired with --replace-old."`
	IfMatch     []string `name:"if-match" help:"Basis token for observed-value check: body=<token>."`
	BaseFile    string   `name:"base-file" help:"Saved v2 comment get --json snapshot path or '-' (stdin)."`
	Unprotected bool     `name:"unprotected" help:"Skip observed-value check."`
}

func (c *CommentUpdateCmd) Run(rt *Runtime) error {
	hasBody := rt.flagSet("body")
	hasBodyFile := rt.flagSet("body-file")
	hasRepOld := rt.flagSet("replace-old")
	hasRepNew := rt.flagSet("replace-new")
	hasBase := rt.flagSet("base-file")

	if err := checkReplacePair(hasRepOld, hasRepNew, c.ReplaceOld, hasBody, hasBodyFile, c.Edit); err != nil {
		return err
	}
	if !hasBody && !hasBodyFile && !c.Edit && !hasRepOld {
		return clierr.Validation("Specify `--body`, `--body-file`, `--edit`, or `--replace-old`/`--replace-new`.", "")
	}
	ifMatch, err := basis.ParseFieldPairs("--if-match", c.IfMatch)
	if err != nil {
		return err
	}
	if err := validateAllowedIfMatch(ifMatch, "body"); err != nil {
		return err
	}
	if hasBase && c.BaseFile == "" {
		return clierr.Validation("`--base-file` cannot be empty.", "")
	}
	if err := checkGuardMutex(c.Unprotected, c.IfMatch, c.BaseFile, nil); err != nil {
		return err
	}
	if hasBase && ifMatch["body"] != "" {
		return clierr.Validation("Cannot combine `--if-match body=...` with `--base-file`.", "")
	}
	if (hasBody || hasBodyFile) && !c.Unprotected && !hasBase && ifMatch["body"] == "" {
		return clierr.Validation("Updating comment `body` requires `--if-match body=<token>`, `--base-file`, or `--unprotected`.", "")
	}
	if hasBodyFile && c.BodyFile == "-" {
		if err := rt.StdinGuard.Claim("`--body-file -`"); err != nil {
			return err
		}
	}
	if hasBase && c.BaseFile == "-" {
		if err := rt.StdinGuard.Claim("`--base-file -`"); err != nil {
			return err
		}
	}
	baseDoc, err := loadBaseFile(rt, c.BaseFile)
	if err != nil {
		return err
	}
	var desired string
	if hasBody || hasBodyFile {
		desired, _, err = readTextInput(rt, "body", hasBody, c.Body, hasBodyFile, c.BodyFile, false, "")
		if err != nil {
			return err
		}
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	cs, err := fetchCommentSnap(rt.InflightCtx, client, c.ID)
	if err != nil {
		return err
	}
	if err := cs.checkWritable(); err != nil {
		return err
	}
	if c.Edit {
		initBody := ""
		if cs.Body != nil {
			initBody = *cs.Body
		}
		if !c.Unprotected && !hasBase && ifMatch["body"] == "" {
			ifMatch["body"] = basis.TextToken(cs.Org.ID, "Comment", cs.ID, "body", cs.Fields.Has("body"), cs.Body)
		}
		desired, _, err = readTextInput(rt, "body", false, "", false, "", true, initBody)
		if err != nil {
			return err
		}
		// Final narrow read after editor closes.
		cs, err = fetchCommentSnap(rt.InflightCtx, client, cs.ID)
		if err != nil {
			return err
		}
		if err := cs.checkWritable(); err != nil {
			return err
		}
	}
	if baseDoc != nil {
		if err := baseDoc.ValidateBinding(cs.Org.ID, cs.ID); err != nil {
			return err
		}
	}
	bodyChange := textReplaced
	if c.Edit || hasRepOld {
		bodyChange = textDerived
	}
	if err := guardTextField(cs.Org.ID, "Comment", cs.ID, "body", cs.Fields.Has("body"), cs.Body, ifMatch, baseDoc, c.Unprotected, bodyChange); err != nil {
		return err
	}
	if hasRepOld {
		rep, _, err := applyReplaceOldNew(cs.Body, c.ReplaceOld, c.ReplaceNew, "body")
		if err != nil {
			return err
		}
		desired = rep
	}
	if strings.TrimSpace(desired) == "" {
		return clierr.Validation("Comment body cannot be empty or whitespace-only.", "Provide non-empty comment text.")
	}
	if cs.Body != nil && *cs.Body == desired {
		if rt.Root.JSON {
			return emitReceipt(rt, writeReceipt{Effect: clierr.EffectNone, Data: map[string]any{"id": cs.ID}, Changes: []changeEntry{{Field: "body", Verdict: "unchanged"}}})
		}
		return nil
	}
	var rcpt struct {
		Comment map[string]any `json:"comment"`
	}
	if err := mutate(rt, client, `mutation UpdateComment($id: String!, $input: CommentUpdateInput!) { commentUpdate(id: $id, input: $input) { success comment { id updatedAt editedAt } } }`, map[string]any{"id": cs.ID, "input": map[string]any{"body": desired}}, "commentUpdate", "Comment update", &rcpt); err != nil {
		return err
	}
	// Markdown round-trip read-back with bounded backoff.
	type commentReadBack struct {
		readBackDiff
		err error
	}
	verStatus, rb := readBackWithBackoff(rt.InflightCtx, func(ctx context.Context) (string, commentReadBack) {
		after, err := fetchCommentSnap(ctx, client, cs.ID)
		if err != nil {
			return "unavailable", commentReadBack{err: err}
		}
		var r commentReadBack
		r.checkMarkdown("body", desired, after.Body)
		return r.status(), r
	})
	if verStatus != "verified" {
		msg := "Comment updated, but read-back verification failed."
		if rb.err != nil {
			msg = fmt.Sprintf("Comment updated, but read-back verification failed: %v", rb.err)
		}
		return verificationFailureError(msg, "Re-read the comment to inspect the stored body before retrying.", verStatus, rb.different, rb.err)
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: rcpt.Comment, Changes: []changeEntry{{Field: "body", Verdict: "write"}}, Verification: &verification{Status: "verified", NormalizedFields: rb.normalized}})
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, cs.ID)
		return err
	}
	_, _ = fmt.Fprintf(rt.Stdout, "Updated comment %s\n", cs.ID)
	return nil
}

type CommentDeleteCmd struct {
	ID  string `arg:"" help:"Comment UUID."`
	Yes bool   `name:"yes" short:"y" help:"Confirm deletion without prompting."`
}

func (c *CommentDeleteCmd) Run(rt *Runtime) error {
	if err := confirmDelete(rt, c.Yes, fmt.Sprintf("Delete comment %s?", c.ID)); err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	var deleted struct {
		EntityID string `json:"entityId"`
	}
	if err := mutate(rt, client, `mutation DeleteComment($id: String!) { commentDelete(id: $id) { success entityId } }`, map[string]any{"id": c.ID}, "commentDelete", "Comment deletion", &deleted); err != nil {
		return err
	}
	if deleted.EntityID != "" && !strings.EqualFold(deleted.EntityID, c.ID) {
		return receiptMismatch("Comment deletion")
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: map[string]any{"id": c.ID}})
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Deleted comment %s\n", c.ID)
	}
	return nil
}

type CommentResolveCmd struct {
	ID               string `arg:"" help:"Root comment UUID."`
	ResolvingComment string `name:"resolving-comment" help:"Optional reply comment UUID explaining the resolution."`
	Reopen           bool   `name:"reopen" help:"Reopen a resolved thread instead of resolving it."`
}

func (c *CommentResolveCmd) Run(rt *Runtime) error {
	hasResolving := rt.flagSet("resolving-comment")
	if c.Reopen {
		if hasResolving {
			return clierr.Validation("`--reopen` cannot be combined with `--resolving-comment`.", "")
		}
		return reopenComment(rt, c.ID)
	}
	if hasResolving && strings.TrimSpace(c.ResolvingComment) == "" {
		return clierr.Validation("Comment ID cannot be empty.", "Pass a reply comment UUID from this thread.")
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	cs, err := fetchCommentSnap(rt.InflightCtx, client, c.ID)
	if err != nil {
		return err
	}
	if err := cs.checkWritable(); err != nil {
		return err
	}
	if cs.Parent != nil {
		return clierr.Validation("Only root thread comments can be resolved.", "")
	}
	resolvingID := strings.TrimSpace(c.ResolvingComment)
	if resolvingID != "" {
		if strings.EqualFold(resolvingID, cs.ID) {
			return clierr.Validation(
				"Resolving comment must be a reply in this thread.",
				"Pass a reply comment UUID created with `--parent <root-comment-id>`.",
			)
		}
		rc, err := fetchCommentSnap(rt.InflightCtx, client, resolvingID)
		if err != nil {
			return err
		}
		if err := rc.checkWritable(); err != nil {
			return err
		}
		if rc.Parent == nil || !strings.EqualFold(*rc.Parent, cs.ID) || (cs.Issue != nil && rc.Issue != nil && !strings.EqualFold(*rc.Issue, *cs.Issue)) {
			return clierr.Validation(
				"Resolving comment must be a reply in this thread.",
				"Pass a reply comment UUID whose parent is this root comment.",
			)
		}
		resolvingID = rc.ID
		// Final narrow read after looking up the resolving reply.
		cs, err = fetchCommentSnap(rt.InflightCtx, client, cs.ID)
		if err != nil {
			return err
		}
		if err := cs.checkWritable(); err != nil {
			return err
		}
	}
	if cs.ResolvedAt != nil && *cs.ResolvedAt != "" {
		curRC := ""
		if cs.ResolvingComment != nil {
			curRC = *cs.ResolvingComment
		}
		if resolvingID == "" || strings.EqualFold(resolvingID, curRC) {
			data := map[string]any{
				"id":               cs.ID,
				"resolvedAt":       *cs.ResolvedAt,
				"resolvingComment": nil,
			}
			if curRC != "" {
				data["resolvingComment"] = map[string]any{"id": curRC}
			}
			if rt.Root.JSON {
				return emitReceipt(rt, writeReceipt{Effect: clierr.EffectNone, Data: data})
			}
			if !rt.Root.Quiet {
				_, _ = fmt.Fprintf(rt.Stdout, "Comment %s already resolved\n", cs.ID)
			}
			return nil
		}
		msg := "Thread is already resolved without a resolving comment."
		if curRC != "" {
			msg = fmt.Sprintf("Thread is already resolved with a different resolving comment (%s).", curRC)
		}
		return clierr.Conflict(
			msg,
			"Reopen the thread first with `linear issue comment resolve <id> --reopen` before setting a new resolving comment.",
		)
	}
	vars := map[string]any{"id": cs.ID}
	if resolvingID != "" {
		vars["resolvingCommentId"] = resolvingID
	}
	var rcpt struct {
		Comment passNode[linearNode] `json:"comment"`
	}
	if err := mutate(rt, client, `mutation ResolveComment($id: String!, $resolvingCommentId: String) { commentResolve(id: $id, resolvingCommentId: $resolvingCommentId) { success comment { id resolvedAt resolvingComment { id } } } }`, vars, "commentResolve", "Comment resolve", &rcpt); err != nil {
		return err
	}
	if rcpt.Comment.Raw == nil || rcpt.Comment.View.ResolvedAt == "" {
		return verificationFailureError("Comment resolve succeeded, but returned comment lacked `resolvedAt`.", "Re-read the comment before retrying.", "different", []string{"resolvedAt"}, nil)
	}
	if cid := rcpt.Comment.View.ID; cid != "" && !strings.EqualFold(cid, cs.ID) {
		return verificationFailureError("Comment resolve returned a different comment ID.", "Re-read the comment before retrying.", "different", []string{"id"}, nil)
	}
	if resolvingID != "" {
		if gotRC := rcpt.Comment.View.ResolvingComment.ID; gotRC != "" && !strings.EqualFold(gotRC, resolvingID) {
			return verificationFailureError("Comment resolve returned a different `resolvingComment` ID.", "Re-read the comment before retrying.", "different", []string{"resolvingComment"}, nil)
		}
	}
	if err := verifyCommentResolution(rt.InflightCtx, client, cs.ID, true, resolvingID); err != nil {
		return err
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: rcpt.Comment})
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Resolved comment %s\n", cs.ID)
	}
	return nil
}

func reopenComment(rt *Runtime, id string) error {
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	cs, err := fetchCommentSnap(rt.InflightCtx, client, id)
	if err != nil {
		return err
	}
	if err := cs.checkWritable(); err != nil {
		return err
	}
	if cs.ResolvedAt == nil || *cs.ResolvedAt == "" {
		if rt.Root.JSON {
			return emitReceipt(rt, writeReceipt{Effect: clierr.EffectNone, Data: map[string]any{"id": cs.ID, "resolvedAt": nil}})
		}
		if !rt.Root.Quiet {
			_, _ = fmt.Fprintf(rt.Stdout, "Comment %s already open\n", cs.ID)
		}
		return nil
	}
	var rcpt struct {
		Comment passNode[linearNode] `json:"comment"`
	}
	if err := mutate(rt, client, `mutation UnresolveComment($id: String!) { commentUnresolve(id: $id) { success comment { id resolvedAt } } }`, map[string]any{"id": cs.ID}, "commentUnresolve", "Comment unresolve", &rcpt); err != nil {
		return err
	}
	if rcpt.Comment.Raw == nil || rcpt.Comment.View.ResolvedAt != "" {
		return verificationFailureError("Comment unresolve succeeded, but comment still reports `resolvedAt`.", "Re-read the comment before retrying.", "different", []string{"resolvedAt"}, nil)
	}
	if cid := rcpt.Comment.View.ID; cid != "" && !strings.EqualFold(cid, cs.ID) {
		return verificationFailureError("Comment unresolve returned a different comment ID.", "Re-read the comment before retrying.", "different", []string{"id"}, nil)
	}
	if err := verifyCommentResolution(rt.InflightCtx, client, cs.ID, false, ""); err != nil {
		return err
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: rcpt.Comment})
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Reopened comment %s\n", cs.ID)
	}
	return nil
}

func verifyCommentResolution(parentCtx context.Context, client *graphql.Client, commentID string, wantResolved bool, wantResolvingID string) error {
	type resCheck struct {
		fields []string
		err    error
	}
	status, res := readBackWithBackoff(parentCtx, func(ctx context.Context) (string, resCheck) {
		after, err := fetchCommentSnap(ctx, client, commentID)
		if err != nil {
			return "unavailable", resCheck{err: err}
		}
		isResolved := after.ResolvedAt != nil && *after.ResolvedAt != ""
		var diff []string
		if wantResolved {
			if !isResolved {
				diff = append(diff, "resolvedAt")
			}
			if wantResolvingID != "" && (after.ResolvingComment == nil || !strings.EqualFold(*after.ResolvingComment, wantResolvingID)) {
				diff = append(diff, "resolvingComment")
			}
		} else if isResolved {
			diff = append(diff, "resolvedAt")
		}
		if len(diff) == 0 {
			return "verified", resCheck{}
		}
		return "different", resCheck{fields: diff}
	})
	if status == "verified" {
		return nil
	}
	action := "resolve"
	if !wantResolved {
		action = "unresolve"
	}
	msg := fmt.Sprintf("Comment %s applied, but read-back verification did not observe the updated resolution state.", action)
	if res.err != nil {
		msg = fmt.Sprintf("Comment %s applied, but read-back verification failed: %v", action, res.err)
	}
	return verificationFailureError(msg, "Re-read the comment before retrying.", status, res.fields, res.err)
}

// ---------------------------------------------------------------------------
// issue relation (2 leaves: add, delete)

type IssueRelationCmd struct {
	Add    RelationAddCmd    `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Add a typed relation between two issues (idempotent; conflicting existing relations on the pair return ConflictError)."`
	Delete RelationDeleteCmd `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Delete a typed relation between two issues (idempotent)."`
}

type relationEdge struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Issue        map[string]any `json:"issue,omitempty"`
	RelatedIssue map[string]any `json:"relatedIssue,omitempty"`
	// issueID and relatedIssueID are the typed reads of Issue.id and
	// RelatedIssue.id; unexported, so the JSON output is unchanged.
	issueID, relatedIssueID string
}

// relationRow is the typed view of a relation node (see teamRow).
type relationRow struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Issue struct {
		ID string `json:"id"`
	} `json:"issue"`
	RelatedIssue struct {
		ID string `json:"id"`
	} `json:"relatedIssue"`
}

func fetchAllIssueRelations(ctx context.Context, client *graphql.Client, issueID string) ([]relationEdge, error) {
	out, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[passNode[relationRow]], error) {
		raw, err := queryExec(ctx, client, `query OutRelations($id: String!, $first: Int, $after: String) {
  issue(id: $id) {
    relations(first: $first, after: $after) {
      nodes { id type issue { id identifier title } relatedIssue { id identifier title } }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": issueID, "first": first, "after": after})
		if err != nil {
			return Connection[passNode[relationRow]]{}, err
		}
		var d struct {
			Issue *struct {
				Relations Connection[passNode[relationRow]] `json:"relations"`
			} `json:"issue"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[relationRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issue relations response.", "", err)
		}
		if d.Issue == nil {
			return Connection[passNode[relationRow]]{}, clierr.NotFound(fmt.Sprintf("Issue %q not found.", issueID), "")
		}
		return d.Issue.Relations, nil
	})
	if err != nil {
		return nil, err
	}
	inc, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[passNode[relationRow]], error) {
		raw, err := queryExec(ctx, client, `query InRelations($id: String!, $first: Int, $after: String) {
  issue(id: $id) {
    inverseRelations(first: $first, after: $after) {
      nodes { id type issue { id identifier title } relatedIssue { id identifier title } }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": issueID, "first": first, "after": after})
		if err != nil {
			return Connection[passNode[relationRow]]{}, err
		}
		var d struct {
			Issue *struct {
				InverseRelations Connection[passNode[relationRow]] `json:"inverseRelations"`
			} `json:"issue"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[relationRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issue relations response.", "", err)
		}
		if d.Issue == nil {
			return Connection[passNode[relationRow]]{}, clierr.NotFound(fmt.Sprintf("Issue %q not found.", issueID), "")
		}
		return d.Issue.InverseRelations, nil
	})
	if err != nil {
		return nil, err
	}
	edges := make([]relationEdge, 0, len(out)+len(inc))
	edge := func(n passNode[relationRow]) relationEdge {
		im, _ := n.Raw["issue"].(map[string]any)
		rm, _ := n.Raw["relatedIssue"].(map[string]any)
		return relationEdge{ID: n.View.ID, Type: n.View.Type, Issue: im, RelatedIssue: rm,
			issueID: n.View.Issue.ID, relatedIssueID: n.View.RelatedIssue.ID}
	}
	for _, n := range out {
		edges = append(edges, edge(n))
	}
	for _, n := range inc {
		edges = append(edges, edge(n))
	}
	return edges, nil
}

func normalizeRelationType(raw string) (apiType string, flipped bool, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "blocks":
		return "blocks", false, nil
	case "blocked-by", "blocked_by":
		return "blocks", true, nil
	case "related":
		return "related", false, nil
	case "duplicate":
		return "duplicate", false, nil
	case "similar":
		return "similar", false, nil
	default:
		return "", false, clierr.Validation(
			fmt.Sprintf("Invalid relation type %q.", raw),
			"Use one of: blocks, blocked-by, related, duplicate, similar.",
		)
	}
}

type RelationAddCmd struct {
	Issue   string `arg:"" help:"Source issue UUID, identifier, or URL."`
	Type    string `arg:"" help:"Relation type: blocks, blocked-by, related, duplicate, or similar (deprecated)."`
	Related string `arg:"" help:"Target issue UUID, identifier, or URL."`
}

func (c *RelationAddCmd) Run(rt *Runtime) error {
	apiType, flipped, err := normalizeRelationType(c.Type)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	src, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Issue)
	if err != nil {
		return err
	}
	dst, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Related)
	if err != nil {
		return err
	}
	if src.Record.ID == dst.Record.ID {
		return clierr.Validation("An issue cannot be related to itself.", "")
	}
	if err := checkArchivedWritable("issue", src.Record.ArchivedAt, src.Record.Trashed); err != nil {
		return err
	}
	if err := checkArchivedWritable("issue", dst.Record.ArchivedAt, dst.Record.Trashed); err != nil {
		return err
	}
	fromID, toID := src.Record.ID, dst.Record.ID
	if flipped {
		fromID, toID = dst.Record.ID, src.Record.ID
	}
	edges, err := fetchAllIssueRelations(rt.InflightCtx, client, src.Record.ID)
	if err != nil {
		return err
	}
	for _, e := range edges {
		eidFrom, eidTo := e.issueID, e.relatedIssueID
		betweenPair := (eidFrom == src.Record.ID && eidTo == dst.Record.ID) || (eidFrom == dst.Record.ID && eidTo == src.Record.ID)
		if !betweenPair {
			continue
		}
		same := e.Type == apiType && ((eidFrom == fromID && eidTo == toID) || apiType == "related" || apiType == "similar")
		if same {
			if rt.Root.JSON {
				return emitReceipt(rt, writeReceipt{Effect: clierr.EffectNone, Data: e})
			}
			return nil
		}
		return clierr.Conflict(
			fmt.Sprintf("Cannot add %s %s %s: conflicting relation (%s) already exists.", src.Record.Identifier, c.Type, dst.Record.Identifier, e.Type),
			"Delete the existing relation explicitly before adding a different type or direction.",
		)
	}
	var rcpt struct {
		IssueRelation passNode[linearNode] `json:"issueRelation"`
	}
	if err := mutate(rt, client, `mutation AddRelation($input: IssueRelationCreateInput!) { issueRelationCreate(input: $input) { success issueRelation { id type issue { id identifier title } relatedIssue { id identifier title } } } }`, map[string]any{"input": map[string]any{"issueId": fromID, "relatedIssueId": toID, "type": apiType}}, "issueRelationCreate", "Relation creation", &rcpt); err != nil {
		return err
	}
	if rel := rcpt.IssueRelation.View; rcpt.IssueRelation.Raw == nil ||
		rel.ID == "" ||
		!strings.EqualFold(rel.Issue.ID, fromID) ||
		!strings.EqualFold(rel.RelatedIssue.ID, toID) {
		return clierr.New(clierr.VerificationError, "Relation was created, but returned receipt did not match.", "").WithEffect(clierr.EffectApplied)
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: rcpt.IssueRelation})
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Added relation: %s %s %s\n", src.Record.Identifier, c.Type, dst.Record.Identifier)
	}
	return nil
}

type RelationDeleteCmd struct {
	Issue   string `arg:"" help:"Source issue UUID, identifier, or URL."`
	Type    string `arg:"" help:"Relation type: blocks, blocked-by, related, duplicate, similar."`
	Related string `arg:"" help:"Target issue UUID, identifier, or URL."`
}

func (c *RelationDeleteCmd) Run(rt *Runtime) error {
	apiType, flipped, err := normalizeRelationType(c.Type)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	src, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Issue)
	if err != nil {
		return err
	}
	dst, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Related)
	if err != nil {
		return err
	}
	fromID, toID := src.Record.ID, dst.Record.ID
	if flipped {
		fromID, toID = dst.Record.ID, src.Record.ID
	}
	edges, err := fetchAllIssueRelations(rt.InflightCtx, client, src.Record.ID)
	if err != nil {
		return err
	}
	var match *relationEdge
	for i := range edges {
		e := &edges[i]
		eidFrom, eidTo := e.issueID, e.relatedIssueID
		if e.Type == apiType && ((eidFrom == fromID && eidTo == toID) || ((apiType == "related" || apiType == "similar") && eidFrom == toID && eidTo == fromID)) {
			match = e
			break
		}
	}
	if match == nil {
		if rt.Root.JSON {
			return emitReceipt(rt, writeReceipt{Effect: clierr.EffectNone, Data: map[string]any{"deleted": false}})
		}
		return nil
	}
	var rcpt struct {
	}
	if err := mutate(rt, client, `mutation DeleteRelation($id: String!) { issueRelationDelete(id: $id) { success entityId } }`, map[string]any{"id": match.ID}, "issueRelationDelete", "Relation deletion", &rcpt); err != nil {
		return err
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: map[string]any{"id": match.ID, "deleted": true}})
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Deleted relation %s\n", match.ID)
	}
	return nil
}

func reportOAuthWriteHint(rt *Runtime) {
	if rt.principal != nil && rt.principal.OAuth != nil {
		_, _ = fmt.Fprintln(rt.Stderr, rt.principal.OAuth.WriteFailureHint())
	}
}
