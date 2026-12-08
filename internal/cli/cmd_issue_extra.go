package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/types"
	"github.com/jihuanshe/linear/internal/ui"
)

// ---------------------------------------------------------------------------
// issue create

type IssueCreateCmd struct {
	Team                 string   `name:"team" help:"Team key or UUID (defaults to configured team_key)."`
	Title                string   `name:"title" required:"" help:"Issue title."`
	Body                 string   `name:"body" help:"Issue description verbatim (never expands @file or -)."`
	BodyFile             string   `name:"body-file" help:"Read issue description from file path or '-' (stdin)."`
	Edit                 bool     `name:"edit" help:"Compose issue description in configured editor."`
	Priority             string   `name:"priority" short:"p" help:"Priority (0-4 or none|urgent|high|medium|low)."`
	Estimate             string   `name:"estimate" help:"Numeric estimate."`
	DueDate              string   `name:"due-date" help:"Due date (YYYY-MM-DD)."`
	State                string   `name:"state" help:"Workflow state UUID or name."`
	Assignee             string   `name:"assignee" help:"Assignee UUID, email, displayName, name, or 'self'."`
	Project              string   `name:"project" help:"Project UUID, slugId, or name."`
	Parent               string   `name:"parent" help:"Parent issue UUID, identifier, or URL."`
	Milestone            string   `name:"milestone" help:"Project milestone UUID or name."`
	Cycle                string   `name:"cycle" help:"Cycle UUID, number, name, or 'active'."`
	Label                []string `name:"label" help:"Attach label(s) by UUID or name."`
	NoUseDefaultTemplate bool     `name:"no-use-default-template" help:"Do not apply the team's default issue template."`
}

type issueCreateInput struct {
	TeamID             types.Optional[string]   `json:"teamId"`
	Title              types.Optional[string]   `json:"title"`
	Description        types.Optional[string]   `json:"description"`
	Priority           types.Optional[int]      `json:"priority"`
	Estimate           types.Optional[int]      `json:"estimate"`
	DueDate            types.Optional[string]   `json:"dueDate"`
	StateID            types.Optional[string]   `json:"stateId"`
	AssigneeID         types.Optional[string]   `json:"assigneeId"`
	ProjectID          types.Optional[string]   `json:"projectId"`
	ParentID           types.Optional[string]   `json:"parentId"`
	ProjectMilestoneID types.Optional[string]   `json:"projectMilestoneId"`
	CycleID            types.Optional[string]   `json:"cycleId"`
	LabelIDs           types.Optional[[]string] `json:"labelIds"`
	UseDefaultTemplate types.Optional[bool]     `json:"useDefaultTemplate"`
}

const issueCreateMutation = `mutation CreateIssue($input: IssueCreateInput!) {
  issueCreate(input: $input) {
    success
    issue {
      id identifier title priority url updatedAt createdAt
    }
  }
}`

func (c *IssueCreateCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	if strings.TrimSpace(c.Title) == "" {
		return clierr.Validation("`--title` must not be empty.", "")
	}
	hasBody := hasFlag(rt.Args, "--body")
	hasBodyFile := hasFlag(rt.Args, "--body-file")
	hasPriority := hasFlag(rt.Args, "--priority") || hasFlag(rt.Args, "-p")
	hasEstimate := hasFlag(rt.Args, "--estimate")
	hasDueDate := hasFlag(rt.Args, "--due-date")

	if hasBodyFile && c.BodyFile == "-" {
		if err := rt.StdinGuard.Claim("`--body-file -`"); err != nil {
			return err
		}
	}
	var inp issueCreateInput
	inp.Title = types.Some(c.Title)
	if hasPriority {
		p, err := parsePriority(c.Priority)
		if err != nil {
			return err
		}
		inp.Priority = types.Some(p)
	}
	if hasEstimate {
		est, err := strconv.Atoi(strings.TrimSpace(c.Estimate))
		if err != nil {
			return clierr.Validation(fmt.Sprintf("Invalid `--estimate` value %q: expected integer.", c.Estimate), "")
		}
		inp.Estimate = types.Some(est)
	}
	if hasDueDate {
		if _, err := time.Parse("2006-01-02", c.DueDate); err != nil {
			return clierr.Validation(fmt.Sprintf("Invalid `--due-date` %q: expected YYYY-MM-DD.", c.DueDate), "")
		}
		inp.DueDate = types.Some(c.DueDate)
	}
	if c.NoUseDefaultTemplate {
		inp.UseDefaultTemplate = types.Some(false)
	}
	bodyText, hasDesc, err := readTextInput(rt, "body", hasBody, c.Body, hasBodyFile, c.BodyFile, c.Edit, "")
	if err != nil {
		return err
	}
	if hasDesc {
		inp.Description = types.Some(bodyText)
	}

	for _, pair := range []struct {
		flag string
		val  string
	}{
		{"--team", c.Team},
		{"--assignee", c.Assignee},
		{"--project", c.Project},
		{"--state", c.State},
		{"--parent", c.Parent},
		{"--milestone", c.Milestone},
		{"--cycle", c.Cycle},
	} {
		if hasFlag(rt.Args, pair.flag) && strings.TrimSpace(pair.val) == "" {
			return clierr.Validation(fmt.Sprintf("`%s` cannot be empty.", pair.flag), "Provide a non-empty value or omit the flag.")
		}
	}

	cfg, err := rt.loadConfig()
	if err != nil {
		return err
	}
	teamRef := c.Team
	if teamRef == "" {
		teamRef = cfg.TeamKey
	}
	if teamRef == "" {
		return clierr.Validation("Missing `--team`.", "Pass `--team <key|uuid>` or configure `team_key` in `.linear.toml`.")
	}

	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	teamID, err := resolveTeamID(rt.InflightCtx, client, teamRef)
	if err != nil {
		return err
	}
	inp.TeamID = types.Some(teamID)

	var projectID string
	if c.Parent != "" {
		ps, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Parent)
		if err != nil {
			return err
		}
		inp.ParentID = types.Some(ps.Record.ID)
		if c.Project == "" && ps.Record.Project != nil {
			projectID = ps.Record.Project.ID
			inp.ProjectID = types.Some(projectID)
		}
	}
	if c.Project != "" {
		pid, err := resolveProjectID(rt.InflightCtx, client, c.Project)
		if err != nil {
			return err
		}
		if err := verifyProjectTeamMembership(rt.InflightCtx, client, pid, teamID); err != nil {
			return err
		}
		projectID = pid
		inp.ProjectID = types.Some(pid)
	} else if projectID != "" {
		if err := verifyProjectTeamMembership(rt.InflightCtx, client, projectID, teamID); err != nil {
			return err
		}
	}
	if c.Milestone != "" {
		if projectID == "" {
			return clierr.Validation("`--milestone` requires `--project` (or a parent issue with a project).", "")
		}
		mid, err := resolveMilestoneID(rt.InflightCtx, client, projectID, c.Milestone)
		if err != nil {
			return err
		}
		inp.ProjectMilestoneID = types.Some(mid)
	}
	if c.State != "" {
		sid, err := resolveStateID(rt.InflightCtx, client, teamID, c.State)
		if err != nil {
			return err
		}
		inp.StateID = types.Some(sid)
	}
	assigneeRef := c.Assignee
	if assigneeRef == "" && cfg.IssueCreateAssignSelf == "always" {
		assigneeRef = "self"
	}
	if assigneeRef != "" {
		uid, err := resolveUserID(rt.InflightCtx, client, assigneeRef)
		if err != nil {
			return err
		}
		inp.AssigneeID = types.Some(uid)
	}
	if c.Cycle != "" {
		cid, err := resolveCycleID(rt.InflightCtx, client, teamID, c.Cycle)
		if err != nil {
			return err
		}
		inp.CycleID = types.Some(cid)
	}
	if len(c.Label) > 0 {
		lids, err := resolveLabelIDs(rt.InflightCtx, client, teamID, c.Label)
		if err != nil {
			return err
		}
		inp.LabelIDs = types.Some(lids)
	}

	inputMap, err := types.InputToMap(inp)
	if err != nil {
		return clierr.Wrap(clierr.InternalError, "Failed to encode IssueCreateInput.", "", err)
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     issueCreateMutation,
		Variables: map[string]any{"input": inputMap},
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
		IssueCreate *struct {
			Success bool           `json:"success"`
			Issue   map[string]any `json:"issue"`
		} `json:"issueCreate"`
	}
	if err := raw.DecodeData(&mData); err != nil || mData.IssueCreate == nil || !mData.IssueCreate.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Issue creation receipt was not confirmed.", "Check Linear before retrying.").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if mData.IssueCreate.Issue == nil || strField(mData.IssueCreate.Issue, "id") == "" || len(raw.Errors) > 0 {
		msg := "Issue created, but receipt payload was incomplete."
		if len(raw.Errors) > 0 {
			msg = raw.Errors[0].Message
		}
		return clierr.New(clierr.VerificationError, msg, "").WithEffect(clierr.EffectApplied)
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"ok":     true,
			"effect": clierr.EffectApplied,
			"data":   mData.IssueCreate.Issue,
		}, rt.outputOptions(false))
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, strField(mData.IssueCreate.Issue, "identifier"))
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Created %s: %s\n", strField(mData.IssueCreate.Issue, "identifier"), strField(mData.IssueCreate.Issue, "title"))
	return err
}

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
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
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
	vars := map[string]any{"id": snap.Record.ID}
	if c.Permanent {
		vars["permanentlyDelete"] = true
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     issueDeleteMutation,
		Variables: vars,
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
		IssueDelete *struct {
			Success bool `json:"success"`
			Entity  *struct {
				ID string `json:"id"`
			} `json:"entity"`
		} `json:"issueDelete"`
	}
	if len(raw.Errors) > 0 || raw.DecodeData(&mData) != nil || mData.IssueDelete == nil || !mData.IssueDelete.Success ||
		(mData.IssueDelete.Entity != nil && mData.IssueDelete.Entity.ID != "" && !strings.EqualFold(mData.IssueDelete.Entity.ID, snap.Record.ID)) {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Issue deletion was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	data := map[string]any{
		"id":         snap.Record.ID,
		"identifier": snap.Record.Identifier,
		"permanent":  c.Permanent,
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"ok":     true,
			"effect": clierr.EffectApplied,
			"data":   data,
		}, rt.outputOptions(false))
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Deleted %s\n", snap.Record.Identifier)
	}
	return nil
}

// ---------------------------------------------------------------------------
// issue attach & issue link

type IssueAttachCmd struct {
	ID          string `arg:"" help:"Issue UUID, identifier, or URL."`
	File        string `arg:"" help:"Local file path to upload and attach."`
	Title       string `name:"title" help:"Attachment title (defaults to filename)."`
	Subtitle    string `name:"subtitle" help:"Optional attachment subtitle."`
	ContentType string `name:"content-type" help:"Override MIME content type."`
	Public      bool   `name:"public" help:"Upload as public asset."`
}

func (c *IssueAttachCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	fileBytes, err := os.ReadFile(c.File)
	if err != nil {
		return clierr.Validation(fmt.Sprintf("Failed to read file %q: %v", c.File, err), "")
	}
	filename := filepath.Base(c.File)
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
	if err := checkIssueWritable(snap); err != nil {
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
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query: `mutation AttachFile($input: AttachmentCreateInput!) {
  attachmentCreate(input: $input) {
    success
    attachment { id title subtitle url sourceType createdAt updatedAt }
  }
}`,
		Variables: map[string]any{"input": attInp},
	})
	if err != nil {
		ce := clierr.As(err)
		return ce.WithEffect(clierr.MergeEffect(ce.Effect, clierr.EffectApplied)).WithDetails(map[string]any{"assetUrl": uploaded.AssetURL})
	}
	var mData struct {
		AttachmentCreate *struct {
			Success    bool           `json:"success"`
			Attachment map[string]any `json:"attachment"`
		} `json:"attachmentCreate"`
	}
	if len(raw.Errors) > 0 || raw.DecodeData(&mData) != nil || mData.AttachmentCreate == nil || !mData.AttachmentCreate.Success || strField(mData.AttachmentCreate.Attachment, "id") == "" {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "File uploaded, but attachment creation was not confirmed.", "Re-read issue attachments before linking the uploaded asset URL with `linear issue link`.").
			WithEffect(clierr.EffectUnknown).WithDetails(map[string]any{"assetUrl": uploaded.AssetURL})
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"ok":     true,
			"effect": clierr.EffectApplied,
			"data":   mData.AttachmentCreate.Attachment,
		}, rt.outputOptions(false))
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, strField(mData.AttachmentCreate.Attachment, "id"))
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Attached %s to %s (%s)\n", title, snap.Record.Identifier, uploaded.AssetURL)
	return err
}

type IssueLinkCmd struct {
	ID       string `arg:"" help:"Issue UUID, identifier, or URL."`
	URL      string `arg:"" help:"External URL to link as an attachment."`
	Title    string `name:"title" help:"Optional attachment title."`
	Subtitle string `name:"subtitle" help:"Optional attachment subtitle."`
	Metadata string `name:"metadata" help:"Optional JSON object metadata (inline, @file, or '-')."`
}

func (c *IssueLinkCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	parsedURL, uErr := url.Parse(c.URL)
	if uErr != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return clierr.Validation(fmt.Sprintf("Invalid URL %q: must be a valid http:// or https:// URL with a host.", c.URL), "")
	}
	hasMeta := hasFlag(rt.Args, "--metadata")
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
	if err := checkIssueWritable(snap); err != nil {
		return err
	}
	var raw *graphql.RawResponse
	if c.Subtitle != "" || meta != nil {
		title := c.Title
		if title == "" {
			title = c.URL
		}
		inp := map[string]any{"issueId": snap.Record.ID, "url": c.URL, "title": title}
		if c.Subtitle != "" {
			inp["subtitle"] = c.Subtitle
		}
		if meta != nil {
			inp["metadata"] = meta
		}
		raw, err = client.Do(rt.InflightCtx, graphql.Request{
			Query:     `mutation CreateAttachment($input: AttachmentCreateInput!) { attachmentCreate(input: $input) { success attachment { id title subtitle url sourceType metadata createdAt updatedAt } } }`,
			Variables: map[string]any{"input": inp},
		})
	} else {
		vars := map[string]any{"issueId": snap.Record.ID, "url": c.URL}
		if c.Title != "" {
			vars["title"] = c.Title
		}
		raw, err = client.Do(rt.InflightCtx, graphql.Request{
			Query:     `mutation LinkURL($issueId: String!, $url: String!, $title: String) { attachmentLinkURL(issueId: $issueId, url: $url, title: $title) { success attachment { id title subtitle url sourceType createdAt updatedAt } } }`,
			Variables: vars,
		})
	}
	if err != nil {
		ce := clierr.As(err)
		rt.recordEffect(ce.Effect)
		return ce
	}
	if len(raw.Errors) > 0 && !raw.DataNonNil {
		return mutationErrorWithoutData(rt, raw)
	}
	var res map[string]*struct {
		Success    bool           `json:"success"`
		Attachment map[string]any `json:"attachment"`
	}
	if len(raw.Errors) > 0 || raw.DecodeData(&res) != nil {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Attachment link receipt was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	var att map[string]any
	confirmed := false
	for _, p := range res {
		if p != nil && p.Success && strField(p.Attachment, "id") != "" {
			confirmed = true
			att = p.Attachment
		}
	}
	if !confirmed {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Attachment link receipt was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectApplied, "data": att}, rt.outputOptions(false))
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, strField(att, "id"))
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Linked %s on %s\n", c.URL, snap.Record.Identifier)
	return err
}

// ---------------------------------------------------------------------------
// issue comment (7 leaves: list, get, add/create, update, delete, resolve, unresolve)

type IssueCommentCmd struct {
	List      CommentListCmd      `cmd:"" aliases:"ls" help:"List comments on an issue."`
	Get       CommentGetCmd       `cmd:"" aliases:"view" help:"Get a single comment with meta.hashes.body."`
	Add       CommentAddCmd       `cmd:"" aliases:"create" help:"Add a comment or thread reply to an issue."`
	Update    CommentUpdateCmd    `cmd:"" help:"Update a comment body with write protection."`
	Delete    CommentDeleteCmd    `cmd:"" help:"Delete a comment."`
	Resolve   CommentResolveCmd   `cmd:"" help:"Mark a root comment thread resolved."`
	Unresolve CommentUnresolveCmd `cmd:"" help:"Reopen a resolved comment thread."`
}

type CommentListCmd struct {
	Issue string `arg:"" help:"Issue UUID, identifier, or URL."`
	Limit int    `name:"limit" default:"50" help:"Maximum comments to return."`
	All   bool   `name:"all" help:"Fetch all comment pages."`
}

func (c *CommentListCmd) Run(rt *Runtime) error {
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
	ref, urlWS := parseIssueRef(c.Issue)
	if urlWS != "" {
		activeWS, err := fetchActiveOrgURLKey(rt.InflightCtx, client)
		if err != nil {
			return err
		}
		if err := checkWorkspaceURLMatch(c.Issue, urlWS, activeWS); err != nil {
			return err
		}
	}
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, `query IssueComments($id: String!, $first: Int, $after: String) {
  issue(id: $id) {
    comments(first: $first, after: $after) {
      nodes {
        id body quotedText url createdAt updatedAt editedAt resolvedAt
        parent { id }
        user { id name displayName }
        resolvingUser { id name displayName }
        resolvingComment { id }
      }
      pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
    }
  }
}`, map[string]any{"id": ref, "first": first, "after": after})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var data struct {
			Issue *struct {
				Comments Connection[map[string]any] `json:"comments"`
			} `json:"issue"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issue comments response.", "", err)
		}
		if data.Issue == nil {
			return Connection[map[string]any]{}, clierr.NotFound(fmt.Sprintf("Issue %q not found.", c.Issue), "")
		}
		return data.Issue.Comments, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, nil,
		func(n map[string]any) string { return strField(n, "id") },
		func(st ui.Style, w io.Writer) {
			rows := make([][]string, 0, len(nodes))
			for _, n := range nodes {
				author := nestedStr(n, "user", "displayName")
				if author == "" {
					author = "-"
				}
				state := "open"
				if n["resolvedAt"] != nil {
					state = "resolved"
				}
				rows = append(rows, []string{strField(n, "id"), author, state, strField(n, "createdAt"), strField(n, "body")})
			}
			st.RenderTable(w, []string{"ID", "AUTHOR", "STATE", "CREATED", "BODY"}, rows, []int{36, 16, 10, 24, 60})
		},
	)
}

type commentSnap struct {
	Org struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		URLKey string `json:"urlKey"`
	}
	Raw              json.RawMessage
	Fields           types.PresenceMap
	ID               string
	Body             *string
	Parent           *string
	Issue            *string
	ResolvedAt       *string
	ResolvingComment *string
}

func fetchCommentSnap(ctx context.Context, client *graphql.Client, id string) (*commentSnap, error) {
	raw, err := queryExec(ctx, client, `query GetComment($id: String!) {
  organization { id name urlKey }
  comment(id: $id) {
    id body quotedText url createdAt updatedAt editedAt resolvedAt archivedAt
    issue { id identifier }
    parent { id }
    user { id name displayName }
    resolvingUser { id name displayName }
    resolvingComment { id }
  }
}`, map[string]any{"id": id})
	if err != nil {
		return nil, err
	}
	var env struct {
		Organization struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			URLKey string `json:"urlKey"`
		} `json:"organization"`
		Comment json.RawMessage `json:"comment"`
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
		ResolvedAt *string `json:"resolvedAt"`
		Parent     *struct {
			ID string `json:"id"`
		} `json:"parent"`
		Issue *struct {
			ID string `json:"id"`
		} `json:"issue"`
		ResolvingComment *struct {
			ID string `json:"id"`
		} `json:"resolvingComment"`
	}
	_ = json.Unmarshal(env.Comment, &rec)
	cs := &commentSnap{Org: env.Organization, Raw: env.Comment, Fields: pm, ID: rec.ID, Body: rec.Body, ResolvedAt: rec.ResolvedAt}
	if rec.Parent != nil {
		cs.Parent = &rec.Parent.ID
	}
	if rec.Issue != nil {
		cs.Issue = &rec.Issue.ID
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
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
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
		return output.EmitJSON(rt.Stdout, map[string]any{
			"data": dataObj,
			"meta": map[string]any{
				"organization": cs.Org,
				"hashes":       map[string]string{"body": tok},
			},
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
	st.RenderCard(rt.Stdout, fmt.Sprintf("Comment %s", cs.ID), strField(dataObj, "url"), [][2]string{
		{"Author", nestedStr(dataObj, "user", "name")},
		{"Issue", nestedStr(dataObj, "issue", "identifier")},
		{"Created", strField(dataObj, "createdAt")},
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
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	hasBody := hasFlag(rt.Args, "--body")
	hasBodyFile := hasFlag(rt.Args, "--body-file")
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
	inp := map[string]any{
		"issueId": snap.Record.ID,
		"body":    body,
	}
	if c.Parent != "" {
		parent, err := fetchCommentSnap(rt.InflightCtx, client, c.Parent)
		if err != nil {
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
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     `mutation AddComment($input: CommentCreateInput!) { commentCreate(input: $input) { success comment { id url createdAt updatedAt issue { id identifier } parent { id } } } }`,
		Variables: map[string]any{"input": inp},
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
		CommentCreate *struct {
			Success bool           `json:"success"`
			Comment map[string]any `json:"comment"`
		} `json:"commentCreate"`
	}
	if err := raw.DecodeData(&mData); err != nil || mData.CommentCreate == nil || !mData.CommentCreate.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Comment creation receipt was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if mData.CommentCreate.Comment == nil || strField(mData.CommentCreate.Comment, "id") == "" || len(raw.Errors) > 0 {
		msg := "Comment created, but receipt lacked id."
		if len(raw.Errors) > 0 {
			msg = raw.Errors[0].Message
		}
		return clierr.New(clierr.VerificationError, msg, "").WithEffect(clierr.EffectApplied)
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectApplied, "data": mData.CommentCreate.Comment}, rt.outputOptions(false))
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, strField(mData.CommentCreate.Comment, "id"))
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Added comment %s on %s\n", strField(mData.CommentCreate.Comment, "id"), snap.Record.Identifier)
	return err
}

type CommentUpdateCmd struct {
	ID          string   `arg:"" help:"Comment UUID."`
	Body        string   `name:"body" help:"Replacement comment body verbatim."`
	BodyFile    string   `name:"body-file" help:"Read replacement comment body from file path or '-' (stdin)."`
	Edit        bool     `name:"edit" help:"Edit comment body in configured editor."`
	ReplaceOld  string   `name:"replace-old" help:"Unique literal substring to replace inside body."`
	ReplaceNew  string   `name:"replace-new" help:"Replacement text paired with --replace-old."`
	IfMatch     []string `name:"if-match" help:"Opaque observed-value token: body=<token>."`
	BaseFile    string   `name:"base-file" help:"v2 comment get --json snapshot path or '-' (stdin)."`
	Unprotected bool     `name:"unprotected" help:"Skip observed-value comparison."`
}

func (c *CommentUpdateCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	hasBody := hasFlag(rt.Args, "--body")
	hasBodyFile := hasFlag(rt.Args, "--body-file")
	hasRepOld := hasFlag(rt.Args, "--replace-old")
	hasRepNew := hasFlag(rt.Args, "--replace-new")
	hasBase := hasFlag(rt.Args, "--base-file")

	if hasRepOld != hasRepNew {
		return clierr.Validation("`--replace-old` and `--replace-new` must be specified together.", "")
	}
	if hasRepOld && c.ReplaceOld == "" {
		return clierr.Validation("`--replace-old` must not be empty.", "")
	}
	if hasRepOld && (hasBody || hasBodyFile || c.Edit) {
		return clierr.Validation("Cannot combine `--replace-old`/`--replace-new` with `--body`, `--body-file`, or `--edit`.", "")
	}
	if !hasBody && !hasBodyFile && !c.Edit && !hasRepOld {
		return clierr.Validation("Specify `--body`, `--body-file`, `--edit`, or `--replace-old`/`--replace-new`.", "")
	}
	ifMatch, err := basis.ParseFieldPairs("--if-match", c.IfMatch)
	if err != nil {
		return err
	}
	for field := range ifMatch {
		if field != "body" {
			return clierr.Validation(fmt.Sprintf("Unsupported `--if-match` field %q for Comment.", field), "Use `--if-match body=<token>`.")
		}
	}
	if c.Unprotected && (len(ifMatch) > 0 || hasBase) {
		return clierr.Validation("`--unprotected` cannot be combined with `--if-match` or `--base-file`.", "")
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
	var baseDoc *basis.BaseDocument
	if hasBase {
		var rawBase []byte
		if c.BaseFile == "-" {
			rawBase, err = rt.StdinGuard.Read("`--base-file -`")
		} else {
			rawBase, err = os.ReadFile(c.BaseFile)
		}
		if err != nil {
			return clierr.Validation(fmt.Sprintf("Failed to read `--base-file`: %v", err), "")
		}
		baseDoc, err = basis.ParseBaseDocument(rawBase)
		if err != nil {
			return err
		}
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
	}
	if baseDoc != nil {
		if err := baseDoc.ValidateBinding(cs.Org.ID, cs.ID); err != nil {
			return err
		}
		bv, ok, _ := baseDoc.Data.Decode("body")
		if !ok {
			return clierr.Validation("`--base-file` is missing `data.body`.", "")
		}
		cv, _, _ := cs.Fields.Decode("body")
		if !types.SemanticEqual(bv, cv) {
			return clierr.Conflict("Field \"body\" changed since `--base-file`.", "").WithDetails(map[string]any{"fields": []string{"body"}})
		}
	}
	if tok := ifMatch["body"]; tok != "" {
		curTok := basis.TextToken(cs.Org.ID, "Comment", cs.ID, "body", cs.Fields.Has("body"), cs.Body)
		if tok != curTok {
			return clierr.Conflict("Field \"body\" changed since `--if-match` token.", "").WithDetails(map[string]any{"fields": []string{"body"}})
		}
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
			return output.EmitJSON(rt.Stdout, map[string]any{
				"ok": true, "effect": clierr.EffectNone,
				"data":    map[string]any{"id": cs.ID},
				"changes": []changeEntry{{Field: "body", Verdict: "unchanged"}},
			}, rt.outputOptions(false))
		}
		return nil
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     `mutation UpdateComment($id: String!, $input: CommentUpdateInput!) { commentUpdate(id: $id, input: $input) { success comment { id updatedAt editedAt } } }`,
		Variables: map[string]any{"id": cs.ID, "input": map[string]any{"body": desired}},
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
		CommentUpdate *struct {
			Success bool           `json:"success"`
			Comment map[string]any `json:"comment"`
		} `json:"commentUpdate"`
	}
	if len(raw.Errors) > 0 || raw.DecodeData(&mData) != nil || mData.CommentUpdate == nil || !mData.CommentUpdate.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Comment update was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	// Exact read-back with bounded backoff (Comments are stored verbatim).
	vCtx, vCancel := context.WithTimeout(rt.InflightCtx, 10*time.Second)
	defer vCancel()
	verified := false
	var lastReadErr error
	for attempt := 0; ; attempt++ {
		after, rErr := fetchCommentSnap(vCtx, client, cs.ID)
		if rErr != nil {
			lastReadErr = rErr
			break
		}
		if after.Body != nil && *after.Body == desired {
			verified = true
			break
		}
		if attempt >= len(readBackWaits) || vCtx.Err() != nil {
			break
		}
		tm := time.NewTimer(readBackWaits[attempt])
		select {
		case <-tm.C:
		case <-vCtx.Done():
			tm.Stop()
		}
		if vCtx.Err() != nil {
			break
		}
	}
	if !verified {
		msg := "Comment updated, but exact read-back verification failed."
		if lastReadErr != nil {
			msg = fmt.Sprintf("Comment updated, but exact read-back verification failed: %v", lastReadErr)
		}
		return clierr.New(clierr.VerificationError, msg, "").WithEffect(clierr.EffectApplied)
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"ok": true, "effect": clierr.EffectApplied,
			"data":         mData.CommentUpdate.Comment,
			"changes":      []changeEntry{{Field: "body", Verdict: "write"}},
			"verification": map[string]any{"status": "verified"},
		}, rt.outputOptions(false))
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Updated comment %s\n", cs.ID)
	}
	return nil
}

type CommentDeleteCmd struct {
	ID  string `arg:"" help:"Comment UUID."`
	Yes bool   `name:"yes" short:"y" help:"Confirm deletion without prompting."`
}

func (c *CommentDeleteCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	if err := confirmDelete(rt, c.Yes, fmt.Sprintf("Delete comment %s?", c.ID)); err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     `mutation DeleteComment($id: String!) { commentDelete(id: $id) { success entityId } }`,
		Variables: map[string]any{"id": c.ID},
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
		CommentDelete *struct {
			Success  bool   `json:"success"`
			EntityID string `json:"entityId"`
		} `json:"commentDelete"`
	}
	if len(raw.Errors) > 0 || raw.DecodeData(&mData) != nil || mData.CommentDelete == nil || !mData.CommentDelete.Success ||
		(mData.CommentDelete.EntityID != "" && !strings.EqualFold(mData.CommentDelete.EntityID, c.ID)) {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Comment deletion was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectApplied, "data": map[string]any{"id": c.ID}}, rt.outputOptions(false))
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Deleted comment %s\n", c.ID)
	}
	return nil
}

type CommentResolveCmd struct {
	ID               string `arg:"" help:"Root comment UUID."`
	ResolvingComment string `name:"resolving-comment" help:"Optional reply comment UUID explaining the resolution."`
}

func (c *CommentResolveCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	hasResolving := hasFlag(rt.Args, "--resolving-comment")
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
	}
	if cs.ResolvedAt != nil && *cs.ResolvedAt != "" {
		curRC := ""
		if cs.ResolvingComment != nil {
			curRC = *cs.ResolvingComment
		}
		if resolvingID == "" || strings.EqualFold(resolvingID, curRC) {
			data := map[string]any{"id": cs.ID, "resolvedAt": *cs.ResolvedAt}
			if curRC != "" {
				data["resolvingComment"] = map[string]any{"id": curRC}
			}
			if rt.Root.JSON {
				return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectNone, "data": data}, rt.outputOptions(false))
			}
			if !rt.Root.Quiet {
				_, _ = fmt.Fprintf(rt.Stdout, "Comment %s already resolved\n", cs.ID)
			}
			return nil
		}
		return clierr.Validation(
			"Thread is already resolved with a different resolving comment.",
			"Read the current resolution before explicitly unresolving it.",
		)
	}
	vars := map[string]any{"id": cs.ID}
	if resolvingID != "" {
		vars["resolvingCommentId"] = resolvingID
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     `mutation ResolveComment($id: String!, $resolvingCommentId: String) { commentResolve(id: $id, resolvingCommentId: $resolvingCommentId) { success comment { id resolvedAt resolvingComment { id } } } }`,
		Variables: vars,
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
		CommentResolve *struct {
			Success bool           `json:"success"`
			Comment map[string]any `json:"comment"`
		} `json:"commentResolve"`
	}
	if len(raw.Errors) > 0 || raw.DecodeData(&mData) != nil || mData.CommentResolve == nil || !mData.CommentResolve.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Comment resolve was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if mData.CommentResolve.Comment == nil || strField(mData.CommentResolve.Comment, "resolvedAt") == "" {
		return clierr.New(clierr.VerificationError, "Comment resolve succeeded, but returned comment lacked `resolvedAt`.", "").WithEffect(clierr.EffectApplied)
	}
	if cid := strField(mData.CommentResolve.Comment, "id"); cid != "" && !strings.EqualFold(cid, cs.ID) {
		return clierr.New(clierr.VerificationError, "Comment resolve returned a different comment ID.", "").WithEffect(clierr.EffectApplied)
	}
	if resolvingID != "" {
		if gotRC := nestedStr(mData.CommentResolve.Comment, "resolvingComment", "id"); gotRC != "" && !strings.EqualFold(gotRC, resolvingID) {
			return clierr.New(clierr.VerificationError, "Comment resolve returned a different `resolvingComment` ID.", "").WithEffect(clierr.EffectApplied)
		}
	}
	if err := verifyCommentResolution(rt.InflightCtx, client, cs.ID, true, resolvingID); err != nil {
		return err
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectApplied, "data": mData.CommentResolve.Comment}, rt.outputOptions(false))
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Resolved comment %s\n", cs.ID)
	}
	return nil
}

type CommentUnresolveCmd struct {
	ID string `arg:"" help:"Root comment UUID."`
}

func (c *CommentUnresolveCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	cs, err := fetchCommentSnap(rt.InflightCtx, client, c.ID)
	if err != nil {
		return err
	}
	if cs.ResolvedAt == nil || *cs.ResolvedAt == "" {
		if rt.Root.JSON {
			return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectNone, "data": map[string]any{"id": cs.ID, "resolvedAt": nil}}, rt.outputOptions(false))
		}
		if !rt.Root.Quiet {
			_, _ = fmt.Fprintf(rt.Stdout, "Comment %s already open\n", cs.ID)
		}
		return nil
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     `mutation UnresolveComment($id: String!) { commentUnresolve(id: $id) { success comment { id resolvedAt } } }`,
		Variables: map[string]any{"id": cs.ID},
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
		CommentUnresolve *struct {
			Success bool           `json:"success"`
			Comment map[string]any `json:"comment"`
		} `json:"commentUnresolve"`
	}
	if len(raw.Errors) > 0 || raw.DecodeData(&mData) != nil || mData.CommentUnresolve == nil || !mData.CommentUnresolve.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Comment unresolve was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if mData.CommentUnresolve.Comment == nil || strField(mData.CommentUnresolve.Comment, "resolvedAt") != "" {
		return clierr.New(clierr.VerificationError, "Comment unresolve succeeded, but comment still reports `resolvedAt`.", "").WithEffect(clierr.EffectApplied)
	}
	if cid := strField(mData.CommentUnresolve.Comment, "id"); cid != "" && !strings.EqualFold(cid, cs.ID) {
		return clierr.New(clierr.VerificationError, "Comment unresolve returned a different comment ID.", "").WithEffect(clierr.EffectApplied)
	}
	if err := verifyCommentResolution(rt.InflightCtx, client, cs.ID, false, ""); err != nil {
		return err
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectApplied, "data": mData.CommentUnresolve.Comment}, rt.outputOptions(false))
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Reopened comment %s\n", c.ID)
	}
	return nil
}

func verifyCommentResolution(parentCtx context.Context, client *graphql.Client, commentID string, wantResolved bool, wantResolvingID string) error {
	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	defer cancel()
	var lastErr error
	for attempt := 0; ; attempt++ {
		after, err := fetchCommentSnap(ctx, client, commentID)
		if err != nil {
			lastErr = err
			break
		}
		isResolved := after.ResolvedAt != nil && *after.ResolvedAt != ""
		if wantResolved {
			if isResolved && (wantResolvingID == "" || (after.ResolvingComment != nil && strings.EqualFold(*after.ResolvingComment, wantResolvingID))) {
				return nil
			}
		} else if !isResolved {
			return nil
		}
		if attempt >= len(readBackWaits) || ctx.Err() != nil {
			break
		}
		tm := time.NewTimer(readBackWaits[attempt])
		select {
		case <-tm.C:
		case <-ctx.Done():
			tm.Stop()
		}
		if ctx.Err() != nil {
			break
		}
	}
	action := "resolve"
	if !wantResolved {
		action = "unresolve"
	}
	msg := fmt.Sprintf("Comment %s applied, but read-back verification did not observe the updated resolution state.", action)
	if lastErr != nil {
		msg = fmt.Sprintf("Comment %s applied, but read-back verification failed: %v", action, lastErr)
	}
	return clierr.New(clierr.VerificationError, msg, "Re-read the comment before retrying.").WithEffect(clierr.EffectApplied)
}

// ---------------------------------------------------------------------------
// issue relation (3 leaves: list, add, delete)

type IssueRelationCmd struct {
	List   RelationListCmd   `cmd:"" aliases:"ls" help:"List outgoing and incoming relations on an issue."`
	Add    RelationAddCmd    `cmd:"" help:"Add a typed relation between two issues (idempotent)."`
	Delete RelationDeleteCmd `cmd:"" help:"Delete a typed relation between two issues (idempotent)."`
}

type relationEdge struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Direction    string         `json:"direction"`
	Issue        map[string]any `json:"issue,omitempty"`
	RelatedIssue map[string]any `json:"relatedIssue,omitempty"`
}

func fetchAllIssueRelations(ctx context.Context, client *graphql.Client, issueID string) ([]relationEdge, error) {
	out, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, `query OutRelations($id: String!, $first: Int, $after: String) {
  issue(id: $id) {
    relations(first: $first, after: $after) {
      nodes { id type issue { id identifier title } relatedIssue { id identifier title } }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": issueID, "first": first, "after": after})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Issue *struct {
				Relations Connection[map[string]any] `json:"relations"`
			} `json:"issue"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issue relations response.", "", err)
		}
		if d.Issue == nil {
			return Connection[map[string]any]{}, clierr.NotFound(fmt.Sprintf("Issue %q not found.", issueID), "")
		}
		return d.Issue.Relations, nil
	})
	if err != nil {
		return nil, err
	}
	inc, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, `query InRelations($id: String!, $first: Int, $after: String) {
  issue(id: $id) {
    inverseRelations(first: $first, after: $after) {
      nodes { id type issue { id identifier title } relatedIssue { id identifier title } }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": issueID, "first": first, "after": after})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Issue *struct {
				InverseRelations Connection[map[string]any] `json:"inverseRelations"`
			} `json:"issue"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issue relations response.", "", err)
		}
		if d.Issue == nil {
			return Connection[map[string]any]{}, clierr.NotFound(fmt.Sprintf("Issue %q not found.", issueID), "")
		}
		return d.Issue.InverseRelations, nil
	})
	if err != nil {
		return nil, err
	}
	edges := make([]relationEdge, 0, len(out)+len(inc))
	for _, n := range out {
		im, _ := n["issue"].(map[string]any)
		rm, _ := n["relatedIssue"].(map[string]any)
		edges = append(edges, relationEdge{ID: strField(n, "id"), Type: strField(n, "type"), Direction: "outgoing", Issue: im, RelatedIssue: rm})
	}
	for _, n := range inc {
		im, _ := n["issue"].(map[string]any)
		rm, _ := n["relatedIssue"].(map[string]any)
		edges = append(edges, relationEdge{ID: strField(n, "id"), Type: strField(n, "type"), Direction: "incoming", Issue: im, RelatedIssue: rm})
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

type RelationListCmd struct {
	Issue string `arg:"" help:"Issue UUID, identifier, or URL."`
}

func (c *RelationListCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	snap, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Issue)
	if err != nil {
		return err
	}
	edges, err := fetchAllIssueRelations(rt.InflightCtx, client, snap.Record.ID)
	if err != nil {
		return err
	}
	pi := PageInfo{HasNextPage: false, HasPreviousPage: false}
	meta := map[string]any{"issue": map[string]any{"id": snap.Record.ID, "identifier": snap.Record.Identifier}}
	return emitList(rt, edges, pi, meta,
		func(e relationEdge) string { return e.ID },
		func(st ui.Style, w io.Writer) {
			rows := make([][]string, 0, len(edges))
			for _, e := range edges {
				label := e.Type
				other := strField(e.RelatedIssue, "identifier")
				title := strField(e.RelatedIssue, "title")
				if e.Direction == "incoming" {
					if e.Type == "blocks" {
						label = "blocked-by"
					}
					other = strField(e.Issue, "identifier")
					title = strField(e.Issue, "title")
				}
				rows = append(rows, []string{label, other, title, e.ID})
			}
			st.RenderTable(w, []string{"RELATION", "ISSUE", "TITLE", "ID"}, rows, []int{12, 12, 60, 36})
		},
	)
}

type RelationAddCmd struct {
	Issue   string `arg:"" help:"Source issue UUID, identifier, or URL."`
	Type    string `arg:"" help:"Relation type: blocks, blocked-by, related, duplicate, similar."`
	Related string `arg:"" help:"Target issue UUID, identifier, or URL."`
}

func (c *RelationAddCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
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
	fromID, toID := src.Record.ID, dst.Record.ID
	if flipped {
		fromID, toID = dst.Record.ID, src.Record.ID
	}
	edges, err := fetchAllIssueRelations(rt.InflightCtx, client, src.Record.ID)
	if err != nil {
		return err
	}
	for _, e := range edges {
		eidFrom := strField(e.Issue, "id")
		eidTo := strField(e.RelatedIssue, "id")
		betweenPair := (eidFrom == src.Record.ID && eidTo == dst.Record.ID) || (eidFrom == dst.Record.ID && eidTo == src.Record.ID)
		if !betweenPair {
			continue
		}
		same := e.Type == apiType && ((eidFrom == fromID && eidTo == toID) || apiType == "related" || apiType == "similar")
		if same {
			if rt.Root.JSON {
				return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectNone, "data": e}, rt.outputOptions(false))
			}
			return nil
		}
		return clierr.Conflict(
			fmt.Sprintf("Cannot add %s %s %s: conflicting relation (%s) already exists.", src.Record.Identifier, c.Type, dst.Record.Identifier, e.Type),
			"Delete the existing relation explicitly before adding a different type or direction.",
		)
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     `mutation AddRelation($input: IssueRelationCreateInput!) { issueRelationCreate(input: $input) { success issueRelation { id type issue { id identifier title } relatedIssue { id identifier title } } } }`,
		Variables: map[string]any{"input": map[string]any{"issueId": fromID, "relatedIssueId": toID, "type": apiType}},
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
		IssueRelationCreate *struct {
			Success       bool           `json:"success"`
			IssueRelation map[string]any `json:"issueRelation"`
		} `json:"issueRelationCreate"`
	}
	if len(raw.Errors) > 0 || raw.DecodeData(&mData) != nil || mData.IssueRelationCreate == nil || !mData.IssueRelationCreate.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Relation creation was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if mData.IssueRelationCreate.IssueRelation == nil ||
		strField(mData.IssueRelationCreate.IssueRelation, "id") == "" ||
		!strings.EqualFold(nestedStr(mData.IssueRelationCreate.IssueRelation, "issue", "id"), fromID) ||
		!strings.EqualFold(nestedStr(mData.IssueRelationCreate.IssueRelation, "relatedIssue", "id"), toID) {
		return clierr.New(clierr.VerificationError, "Relation was created, but returned receipt did not match.", "").WithEffect(clierr.EffectApplied)
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectApplied, "data": mData.IssueRelationCreate.IssueRelation}, rt.outputOptions(false))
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
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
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
		eidFrom := strField(e.Issue, "id")
		eidTo := strField(e.RelatedIssue, "id")
		if e.Type == apiType && ((eidFrom == fromID && eidTo == toID) || ((apiType == "related" || apiType == "similar") && eidFrom == toID && eidTo == fromID)) {
			match = e
			break
		}
	}
	if match == nil {
		if rt.Root.JSON {
			return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectNone, "data": map[string]any{"deleted": false}}, rt.outputOptions(false))
		}
		return nil
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     `mutation DeleteRelation($id: String!) { issueRelationDelete(id: $id) { success entityId } }`,
		Variables: map[string]any{"id": match.ID},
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
		IssueRelationDelete *struct {
			Success bool `json:"success"`
		} `json:"issueRelationDelete"`
	}
	if err := raw.DecodeData(&mData); err != nil || mData.IssueRelationDelete == nil || !mData.IssueRelationDelete.Success {
		rt.recordEffect(clierr.EffectUnknown)
		return clierr.New(clierr.GraphQLError, "Relation deletion was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": clierr.EffectApplied, "data": map[string]any{"id": match.ID}}, rt.outputOptions(false))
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
