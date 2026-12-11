package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/types"
)

// ---------------------------------------------------------------------------
// issue create

type IssueCreateCmd struct {
	Team                 string   `name:"team" help:"Team key, name, or UUID (defaults to configured team_key)."`
	Title                string   `name:"title" required:"" help:"Issue title."`
	Body                 string   `name:"body" help:"Issue description verbatim (maps to description; never expands @file or -)."`
	BodyFile             string   `name:"body-file" help:"Read issue description from file path or '-' (stdin)."`
	Edit                 bool     `name:"edit" help:"Compose issue description in configured editor."`
	Priority             string   `name:"priority" short:"p" help:"Priority (0-4 or none|urgent|high|medium|low)."`
	Estimate             string   `name:"estimate" help:"Numeric estimate."`
	DueDate              string   `name:"due-date" help:"Due date (YYYY-MM-DD)."`
	State                string   `name:"state" help:"Workflow state UUID or name."`
	Assignee             string   `name:"assignee" help:"Assignee UUID, email, displayName, name, or 'self'."`
	Delegate             string   `name:"delegate" help:"Delegated agent UUID, displayName, name, or email (app user)."`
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
	DelegateID         types.Optional[string]   `json:"delegateId"`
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
	if strings.TrimSpace(c.Title) == "" {
		return clierr.Validation("`--title` must not be empty.", "")
	}
	hasBody := rt.flagSet("body")
	hasBodyFile := rt.flagSet("body-file")
	hasPriority := rt.flagSet("priority")
	hasEstimate := rt.flagSet("estimate")
	hasDueDate := rt.flagSet("due-date")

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
	var parsedEstimate int
	if hasEstimate {
		est, err := parseEstimate(c.Estimate)
		if err != nil {
			return err
		}
		parsedEstimate = est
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
		{"team", c.Team},
		{"assignee", c.Assignee},
		{"delegate", c.Delegate},
		{"project", c.Project},
		{"state", c.State},
		{"parent", c.Parent},
		{"milestone", c.Milestone},
		{"cycle", c.Cycle},
	} {
		if rt.flagSet(pair.flag) && strings.TrimSpace(pair.val) == "" {
			return clierr.Validation(fmt.Sprintf("`--%s` cannot be empty.", pair.flag), "Provide a non-empty value or omit the flag.")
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
	if hasEstimate {
		if err := validateTeamEstimate(rt.InflightCtx, client, teamID, parsedEstimate); err != nil {
			return err
		}
	}

	var projectID string
	if c.Parent != "" {
		ps, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Parent)
		if err != nil {
			return err
		}
		if err := checkArchivedWritable("parent issue", ps.Record.ArchivedAt, ps.Record.Trashed); err != nil {
			return err
		}
		inp.ParentID = types.Some(ps.Record.ID)
		if c.Project == "" && ps.Record.Project != nil {
			belongs, err := projectBelongsToTeam(rt.InflightCtx, client, ps.Record.Project.ID, teamID)
			if err != nil {
				return err
			}
			if belongs {
				projectID = ps.Record.Project.ID
				inp.ProjectID = types.Some(projectID)
			}
		}
	}
	if c.Project != "" {
		pid, err := resolveProjectID(rt.InflightCtx, client, c.Project)
		if err != nil {
			return err
		}
		belongs, err := projectBelongsToTeam(rt.InflightCtx, client, pid, teamID)
		if err != nil {
			return err
		}
		if !belongs {
			return clierr.Validation(
				fmt.Sprintf("Project %q does not belong to target team %q.", pid, teamID),
				"Choose a project associated with `--team`, or omit `--project`.",
			)
		}
		projectID = pid
		inp.ProjectID = types.Some(pid)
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
		uid, err := resolveAssigneeID(rt.InflightCtx, client, assigneeRef)
		if err != nil {
			return err
		}
		inp.AssigneeID = types.Some(uid)
	}
	if c.Delegate != "" {
		did, err := resolveDelegateID(rt.InflightCtx, client, c.Delegate, true)
		if err != nil {
			return err
		}
		inp.DelegateID = types.Some(did)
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
	var rcpt struct {
		Issue passNode[issueRecord] `json:"issue"`
	}
	if err := mutate(rt, client, issueCreateMutation, map[string]any{"input": inputMap}, "issueCreate", "Issue creation", &rcpt); err != nil {
		return err
	}
	if rcpt.Issue.View.ID == "" {
		return receiptMismatch("Issue creation")
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: rcpt.Issue})
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, rcpt.Issue.View.Identifier)
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Created %s: %s\n", rt.sanitizeLine(rcpt.Issue.View.Identifier), rt.sanitizeLine(rcpt.Issue.View.Title))
	return err
}
