package cli

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jihuanshe/linear/internal/basis"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/types"
)

// ---------------------------------------------------------------------------
// issue update (Slice 1: single-ID protected read-modify-verify loop)

type IssueUpdateCmd struct {
	IDs []string `arg:"" name:"id" help:"One or more issue UUIDs, identifiers (e.g. ENG-42), or Linear URLs."`

	Title      string `name:"title" help:"Replace issue title."`
	Body       string `name:"body" help:"Replace issue description verbatim (maps to description; never expands @file or -)."`
	BodyFile   string `name:"body-file" help:"Read replacement issue description from file path or '-' (stdin)."`
	Edit       bool   `name:"edit" help:"Edit issue description in configured editor (single ID, non-JSON only)."`
	ReplaceOld string `name:"replace-old" help:"Unique literal substring to replace inside description."`
	ReplaceNew string `name:"replace-new" help:"Replacement text paired with --replace-old."`
	Priority   string `name:"priority" short:"p" help:"Set priority (0-4 or none|urgent|high|medium|low)."`
	Estimate   string `name:"estimate" help:"Set numeric estimate."`
	DueDate    string `name:"due-date" help:"Set due date (YYYY-MM-DD)."`
	State      string `name:"state" help:"Set workflow state by UUID or name."`
	Assignee   string `name:"assignee" help:"Set assignee by UUID, email, displayName, name, or 'self'."`
	Delegate   string `name:"delegate" help:"Set delegated agent by UUID, displayName, name, or email (app user)."`
	Team       string `name:"team" help:"Move issue to another team by UUID, key, or name."`
	Project    string `name:"project" help:"Set project by UUID, slugId, or name."`
	Parent     string `name:"parent" help:"Set parent issue by UUID, identifier, or URL."`
	Milestone  string `name:"milestone" help:"Set project milestone by UUID or name."`
	Cycle      string `name:"cycle" help:"Set cycle by UUID, number, name, or 'active'."`

	Label       []string `name:"label" help:"Replace full label set (requires --base-file or --unprotected)."`
	AddLabel    []string `name:"add-label" help:"Incrementally add label(s) by UUID or name."`
	RemoveLabel []string `name:"remove-label" help:"Incrementally remove label(s) by UUID or name."`

	ClearAssignee  bool `name:"clear-assignee" help:"Clear assignee."`
	ClearDelegate  bool `name:"clear-delegate" help:"Clear delegated agent."`
	ClearEstimate  bool `name:"clear-estimate" help:"Clear estimate."`
	ClearDueDate   bool `name:"clear-due-date" help:"Clear due date."`
	ClearProject   bool `name:"clear-project" help:"Clear project."`
	ClearParent    bool `name:"clear-parent" help:"Clear parent issue."`
	ClearMilestone bool `name:"clear-milestone" help:"Clear project milestone."`
	ClearCycle     bool `name:"clear-cycle" help:"Clear cycle."`

	IfMatch       []string `name:"if-match" help:"Basis token for observed-value check: field=token (e.g. description=v2:...)."`
	BaseFile      string   `name:"base-file" help:"Saved v2 get --json snapshot file path or '-' (stdin)."`
	Expect        []string `name:"expect" help:"Assert the current value of a discrete field: field=value (references by ID, empty for none; repeatable)."`
	ExpectField   []string `name:"expect-field" help:"Assert the field still matches --base-file (field name; repeatable)."`
	Unprotected   bool     `name:"unprotected" help:"Skip observed-value check (keeps domain checks)."`
	IncludeValues bool     `name:"include-values" help:"Include written values in change summary."`
}

func (c *IssueUpdateCmd) Help() string {
	return "Multi-ID mode accepts idempotent discrete field assignments (--title, --priority, --estimate, --due-date, --state, --assignee, --delegate, --team, --project, --parent, --milestone, --cycle), clear flags (--clear-*), and incremental label updates (--add-label, --remove-label); description edits, full --label replacement, and observed-value checks require a single ID."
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
	DelegateID         types.Nullable[string]   `json:"delegateId"`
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

func (c *IssueUpdateCmd) Run(rt *Runtime) error {
	if len(c.IDs) == 0 {
		return clierr.Validation("At least one issue identifier is required.", "")
	}
	for _, id := range c.IDs {
		if strings.TrimSpace(id) == "" {
			return clierr.Validation("Issue identifier must not be empty.", "")
		}
	}
	if err := validateBatchWriteFlags(rt, len(c.IDs) > 1); err != nil {
		return err
	}
	if len(c.IDs) > 1 {
		if rt.flagSet("body") || rt.flagSet("body-file") || c.Edit || rt.flagSet("replace-old") || rt.flagSet("replace-new") ||
			rt.flagSet("label") || rt.flagSet("base-file") || len(c.IfMatch) > 0 || len(c.Expect) > 0 || len(c.ExpectField) > 0 {
			return clierr.Validation(
				"Multi-ID `issue update` only supports idempotent discrete assignments and incremental `--add-label`/`--remove-label`.",
				"Update descriptions, full label sets, or guarded edits one issue at a time.",
			)
		}
	}
	prep, err := c.prepare(rt)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	if len(c.IDs) > 1 || rt.Root.JSONL {
		return runTargets(rt, c.IDs, func(id string) (any, clierr.Effect, error) {
			r, err := c.update(rt, client, prep, id)
			if err != nil {
				return nil, clierr.As(err).Effect, err
			}
			return r.Data, r.Effect, nil
		}, func(id string, eff clierr.Effect) string {
			return fmt.Sprintf("%s: %s", id, eff)
		}, func(id string, data any) string {
			if m, ok := data.(map[string]any); ok {
				if ident, _ := m["identifier"].(string); ident != "" {
					return ident
				}
			}
			return id
		})
	}
	r, err := c.update(rt, client, prep, c.IDs[0])
	if err != nil {
		return err
	}
	if rt.Root.JSON {
		return emitReceipt(rt, *r)
	}
	data := r.Data.(map[string]any)
	switch {
	case rt.Root.Quiet && r.Effect == clierr.EffectNone:
	case rt.Root.Quiet:
		_, err = fmt.Fprintln(rt.Stdout, data["identifier"])
	case r.Effect == clierr.EffectNone:
		_, err = fmt.Fprintf(rt.Stdout, "No changes for %s\n", rt.sanitizeLine(fmt.Sprint(data["identifier"])))
	default:
		_, err = fmt.Fprintf(rt.Stdout, "Updated %s: %s\n", rt.sanitizeLine(fmt.Sprint(data["identifier"])), rt.sanitizeLine(fmt.Sprint(data["title"])))
	}
	return err
}

type preparedIssueUpdate struct {
	hasTitle       bool
	hasBody        bool
	hasBodyFile    bool
	hasReplaceOld  bool
	hasPriority    bool
	hasEstimate    bool
	hasDueDate     bool
	hasState       bool
	hasAssignee    bool
	hasDelegate    bool
	hasTeam        bool
	hasProject     bool
	hasParent      bool
	hasMilestone   bool
	hasCycle       bool
	hasLabel       bool
	hasAddLabel    bool
	hasRemoveLabel bool
	hasBaseFile    bool
	fullBodyChange bool

	parsedPriority int
	parsedEstimate int
	ifMatchMap     map[string]string
	expectMap      map[string]string
	expectFields   []string
	baseDoc        *basis.BaseDocument
	desiredBody    string
}

// prepare validates all local flags, guards, and file/stdin inputs once before
// authentication or dispatching any target.
func (c *IssueUpdateCmd) prepare(rt *Runtime) (*preparedIssueUpdate, error) {
	p := &preparedIssueUpdate{
		hasTitle:       rt.flagSet("title"),
		hasBody:        rt.flagSet("body"),
		hasBodyFile:    rt.flagSet("body-file"),
		hasReplaceOld:  rt.flagSet("replace-old"),
		hasPriority:    rt.flagSet("priority"),
		hasEstimate:    rt.flagSet("estimate"),
		hasDueDate:     rt.flagSet("due-date"),
		hasState:       rt.flagSet("state"),
		hasAssignee:    rt.flagSet("assignee"),
		hasDelegate:    rt.flagSet("delegate"),
		hasTeam:        rt.flagSet("team"),
		hasProject:     rt.flagSet("project"),
		hasParent:      rt.flagSet("parent"),
		hasMilestone:   rt.flagSet("milestone"),
		hasCycle:       rt.flagSet("cycle"),
		hasLabel:       rt.flagSet("label"),
		hasAddLabel:    len(c.AddLabel) > 0,
		hasRemoveLabel: len(c.RemoveLabel) > 0,
		hasBaseFile:    rt.flagSet("base-file"),
	}
	hasReplaceNew := rt.flagSet("replace-new")

	// 1. Validate all local flag mutex rules before claiming auth or network.
	bodyModes := 0
	if p.hasBody {
		bodyModes++
	}
	if p.hasBodyFile {
		bodyModes++
	}
	if c.Edit {
		bodyModes++
	}
	if bodyModes > 1 {
		return nil, clierr.Validation("Use only one of `--body`, `--body-file`, or `--edit`.", "")
	}
	if c.Edit && (rt.Root.JSON || rt.Root.JSONL) {
		return nil, clierr.Validation("`--edit` cannot be used with `--json` or `--jsonl`.", "Provide `--body` or `--body-file` instead.")
	}
	if err := checkReplacePair(p.hasReplaceOld, hasReplaceNew, c.ReplaceOld, bodyModes > 0); err != nil {
		return nil, err
	}
	if p.hasLabel && (p.hasAddLabel || p.hasRemoveLabel) {
		return nil, clierr.Validation("Cannot combine `--label` (full replacement) with `--add-label` or `--remove-label`.", "")
	}
	if p.hasAssignee && c.ClearAssignee {
		return nil, clierr.Validation("Cannot combine `--assignee` and `--clear-assignee`.", "")
	}
	if p.hasDelegate && c.ClearDelegate {
		return nil, clierr.Validation("Cannot combine `--delegate` and `--clear-delegate`.", "")
	}
	if p.hasEstimate && c.ClearEstimate {
		return nil, clierr.Validation("Cannot combine `--estimate` and `--clear-estimate`.", "")
	}
	if p.hasDueDate && c.ClearDueDate {
		return nil, clierr.Validation("Cannot combine `--due-date` and `--clear-due-date`.", "")
	}
	if p.hasProject && c.ClearProject {
		return nil, clierr.Validation("Cannot combine `--project` and `--clear-project`.", "")
	}
	if p.hasMilestone && c.ClearProject {
		return nil, clierr.Validation("Cannot combine `--milestone` and `--clear-project`.", "Clear the project without setting a milestone, or pass `--project`.")
	}
	for _, pair := range []struct {
		set  bool
		flag string
		val  string
	}{
		{p.hasTitle, "--title", c.Title},
		{p.hasTeam, "--team", c.Team},
		{p.hasState, "--state", c.State},
		{p.hasAssignee, "--assignee", c.Assignee},
		{p.hasDelegate, "--delegate", c.Delegate},
		{p.hasProject, "--project", c.Project},
		{p.hasParent, "--parent", c.Parent},
		{p.hasMilestone, "--milestone", c.Milestone},
		{p.hasCycle, "--cycle", c.Cycle},
	} {
		if pair.set && strings.TrimSpace(pair.val) == "" {
			return nil, clierr.Validation(fmt.Sprintf("`%s` cannot be empty.", pair.flag), "Provide a non-empty value or use the corresponding `--clear-*` flag.")
		}
	}
	if p.hasParent && c.ClearParent {
		return nil, clierr.Validation("Cannot combine `--parent` and `--clear-parent`.", "")
	}
	if p.hasMilestone && c.ClearMilestone {
		return nil, clierr.Validation("Cannot combine `--milestone` and `--clear-milestone`.", "")
	}
	if p.hasCycle && c.ClearCycle {
		return nil, clierr.Validation("Cannot combine `--cycle` and `--clear-cycle`.", "")
	}

	if p.hasBaseFile && c.BaseFile == "" {
		return nil, clierr.Validation("`--base-file` cannot be empty.", "")
	}
	ifMatchMap, err := basis.ParseFieldPairs("--if-match", c.IfMatch)
	if err != nil {
		return nil, err
	}
	expectMap, expectFields, err := parseExpectFlags(c.Expect, c.ExpectField, p.hasBaseFile)
	if err != nil {
		return nil, err
	}
	if err := checkGuardMutex(c.Unprotected, c.IfMatch, c.BaseFile, append(append([]string(nil), c.Expect...), c.ExpectField...)); err != nil {
		return nil, err
	}
	// guardTextField rejects this too, but only after the first read.
	if _, ok := ifMatchMap["description"]; ok && p.hasBaseFile {
		return nil, clierr.Validation(
			"Cannot combine `--if-match description=...` and `--base-file` for the same field.",
			"Specify only one basis source.",
		)
	}
	if pr, ok := expectMap["priority"]; ok {
		if n, err := parsePriority(pr); err == nil {
			expectMap["priority"] = strconv.Itoa(n)
		}
	}
	if v, ok := expectMap["milestone"]; ok {
		if _, hasPM := expectMap["projectMilestone"]; !hasPM {
			expectMap["projectMilestone"] = v
		}
		delete(expectMap, "milestone")
	}
	for i, f := range expectFields {
		if f == "milestone" {
			expectFields[i] = "projectMilestone"
		}
	}
	p.ifMatchMap = ifMatchMap
	p.expectMap = expectMap
	p.expectFields = expectFields

	// Single stdin `-` consumer check BEFORE reading or authenticating.
	if p.hasBodyFile && c.BodyFile == "-" {
		if err := rt.StdinGuard.Claim("`--body-file -`"); err != nil {
			return nil, err
		}
	}
	if p.hasBaseFile && c.BaseFile == "-" {
		if err := rt.StdinGuard.Claim("`--base-file -`"); err != nil {
			return nil, err
		}
	}

	// Validate scalar input syntax locally.
	if p.hasPriority {
		pr, pErr := parsePriority(c.Priority)
		if pErr != nil {
			return nil, pErr
		}
		p.parsedPriority = pr
	}
	if p.hasEstimate {
		est, eErr := parseEstimate(c.Estimate)
		if eErr != nil {
			return nil, eErr
		}
		p.parsedEstimate = est
	}
	if p.hasDueDate {
		if _, dErr := time.Parse("2006-01-02", c.DueDate); dErr != nil {
			return nil, clierr.Validation(fmt.Sprintf("Invalid `--due-date` %q: expected YYYY-MM-DD.", c.DueDate), "")
		}
	}

	// Full long-text or full collection replacement requires an explicit guard (unless --edit captures the pre-edit snapshot).
	p.fullBodyChange = p.hasBody || p.hasBodyFile || c.Edit
	if (p.hasBody || p.hasBodyFile) && !c.Unprotected && !p.hasBaseFile && ifMatchMap["description"] == "" {
		return nil, clierr.Validation(
			"Updating `description` requires `--if-match description=<token>`, `--base-file <path|->`, or `--unprotected`.",
			"Read the issue first with `linear issue get <id> --json` and pass `meta.hashes.description` to `--if-match`.",
		)
	}
	if p.hasLabel && !c.Unprotected && !p.hasBaseFile {
		return nil, clierr.Validation(
			"Full label replacement (`--label`) requires `--base-file <path|->` or `--unprotected`.",
			"Use incremental `--add-label`/`--remove-label` to update labels without a basis file.",
		)
	}

	anyChange := p.hasTitle || p.fullBodyChange || p.hasReplaceOld || p.hasPriority || p.hasEstimate || c.ClearEstimate ||
		p.hasDueDate || c.ClearDueDate || p.hasState || p.hasAssignee || c.ClearAssignee || p.hasDelegate || c.ClearDelegate || p.hasTeam ||
		p.hasProject || c.ClearProject || p.hasParent || c.ClearParent || p.hasMilestone || c.ClearMilestone ||
		p.hasCycle || c.ClearCycle || p.hasLabel || p.hasAddLabel || p.hasRemoveLabel
	if !anyChange {
		return nil, clierr.Validation("No fields specified to update.", "Pass at least one field flag such as `--title`, `--priority`, or `--body`.")
	}

	// Read local files before auth/network.
	baseDoc, err := loadBaseFile(rt, c.BaseFile)
	if err != nil {
		return nil, err
	}
	p.baseDoc = baseDoc

	desiredBody, _, err := readTextInput(rt, "body", p.hasBody, c.Body, p.hasBodyFile, c.BodyFile, false, "")
	if err != nil {
		return nil, err
	}
	p.desiredBody = desiredBody
	return p, nil
}

// update applies the update to one issue and returns its receipt without printing it.
func (c *IssueUpdateCmd) update(rt *Runtime, client *graphql.Client, p *preparedIssueUpdate, targetID string) (*writeReceipt, error) {
	hasTitle := p.hasTitle
	hasBody := p.hasBody
	hasBodyFile := p.hasBodyFile
	hasReplaceOld := p.hasReplaceOld
	hasPriority := p.hasPriority
	hasEstimate := p.hasEstimate
	hasDueDate := p.hasDueDate
	hasState := p.hasState
	hasAssignee := p.hasAssignee
	hasDelegate := p.hasDelegate
	hasTeam := p.hasTeam
	hasProject := p.hasProject
	hasParent := p.hasParent
	hasMilestone := p.hasMilestone
	hasCycle := p.hasCycle
	hasLabel := p.hasLabel
	hasAddLabel := p.hasAddLabel
	hasRemoveLabel := p.hasRemoveLabel
	hasBaseFile := p.hasBaseFile
	fullBodyChange := p.fullBodyChange
	parsedPriority := p.parsedPriority
	parsedEstimate := p.parsedEstimate
	ifMatchMap := p.ifMatchMap
	expectMap := p.expectMap
	expectFields := p.expectFields
	baseDoc := p.baseDoc
	desiredBody := p.desiredBody

	// 2. Initial narrow read.
	snap, err := fetchIssueSnapshot(rt.InflightCtx, client, targetID)
	if err != nil {
		return nil, err
	}
	if err := checkArchivedWritable("issue", snap.Record.ArchivedAt, snap.Record.Trashed); err != nil {
		return nil, err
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
			return nil, eErr
		}
		desiredBody = edited
		didLookup = true
	}
	targetTeamID := ""
	if snap.Record.Team != nil {
		targetTeamID = snap.Record.Team.ID
	}
	var resolvedTeamID, resolvedStateID, resolvedAssigneeID, resolvedDelegateID, resolvedProjectID, resolvedParentID, resolvedMilestoneID, resolvedCycleID string
	var resolvedLabels, resolvedAddLabels, resolvedRemoveLabels []string

	if hasTeam {
		id, err := resolveTeamID(rt.InflightCtx, client, c.Team)
		if err != nil {
			return nil, err
		}
		resolvedTeamID = id
		targetTeamID = id
		didLookup = true
	}
	if hasEstimate && targetTeamID != "" {
		if err := validateTeamEstimate(rt.InflightCtx, client, targetTeamID, parsedEstimate); err != nil {
			return nil, err
		}
		didLookup = true
	}
	if hasState {
		id, err := resolveStateID(rt.InflightCtx, client, targetTeamID, c.State)
		if err != nil {
			return nil, err
		}
		resolvedStateID = id
		didLookup = true
	}
	if hasAssignee {
		id, err := resolveAssigneeID(rt.InflightCtx, client, c.Assignee)
		if err != nil {
			return nil, err
		}
		resolvedAssigneeID = id
		didLookup = true
	}
	if hasDelegate {
		id, err := resolveDelegateID(rt.InflightCtx, client, c.Delegate, true)
		if err != nil {
			return nil, err
		}
		resolvedDelegateID = id
		didLookup = true
	}
	var checkedProjectID, checkedTeamID string
	if hasProject {
		id, err := resolveProjectID(rt.InflightCtx, client, c.Project)
		if err != nil {
			return nil, err
		}
		if err := verifyProjectTeamMembership(rt.InflightCtx, client, id, targetTeamID); err != nil {
			return nil, err
		}
		resolvedProjectID = id
		checkedProjectID = id
		checkedTeamID = targetTeamID
		didLookup = true
	} else if hasTeam && !c.ClearProject && snap.Record.Project != nil {
		if err := verifyProjectTeamMembership(rt.InflightCtx, client, snap.Record.Project.ID, targetTeamID); err != nil {
			return nil, err
		}
		checkedProjectID = snap.Record.Project.ID
		checkedTeamID = targetTeamID
		didLookup = true
	}
	if hasParent {
		parentSnap, err := fetchIssueSnapshot(rt.InflightCtx, client, c.Parent)
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(parentSnap.Record.ID, snap.Record.ID) {
			return nil, clierr.Validation("An issue cannot be its own parent.", "")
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
			return nil, clierr.Validation("Cannot set `--milestone` on an issue with no project.", "Pass `--project` or assign the issue to a project first.")
		}
		milestoneSourceProjectID = projID
		id, err := resolveMilestoneID(rt.InflightCtx, client, projID, c.Milestone)
		if err != nil {
			return nil, err
		}
		resolvedMilestoneID = id
		didLookup = true
	}
	if hasCycle {
		id, err := resolveCycleID(rt.InflightCtx, client, targetTeamID, c.Cycle)
		if err != nil {
			return nil, err
		}
		resolvedCycleID = id
		didLookup = true
	}
	if hasLabel {
		ids, err := resolveLabelIDs(rt.InflightCtx, client, targetTeamID, c.Label)
		if err != nil {
			return nil, err
		}
		resolvedLabels = ids
		didLookup = true
	}
	if hasAddLabel {
		ids, err := resolveLabelIDs(rt.InflightCtx, client, targetTeamID, c.AddLabel)
		if err != nil {
			return nil, err
		}
		resolvedAddLabels = ids
		didLookup = true
	}
	if hasRemoveLabel {
		ids, err := resolveLabelIDs(rt.InflightCtx, client, targetTeamID, c.RemoveLabel)
		if err != nil {
			return nil, err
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
				return nil, clierr.Validation(fmt.Sprintf("Label %q cannot be both added and removed in the same update.", id), "Remove the overlapping label from `--add-label` or `--remove-label`.")
			}
		}
	}

	// Defense #4: Final narrow read whenever any intermediate lookup occurred.
	if didLookup {
		snap, err = fetchIssueSnapshot(rt.InflightCtx, client, snap.Record.ID)
		if err != nil {
			return nil, err
		}
		if err := checkArchivedWritable("issue", snap.Record.ArchivedAt, snap.Record.Trashed); err != nil {
			return nil, err
		}
		if hasMilestone && !hasProject {
			curProjID := ""
			if snap.Record.Project != nil {
				curProjID = snap.Record.Project.ID
			}
			if curProjID != milestoneSourceProjectID {
				return nil, clierr.Conflict(
					"Issue moved to a different project while resolving `--milestone`.",
					"Re-run the update against the issue's current project.",
				).WithDetails(map[string]any{"fields": []string{"project", "projectMilestone"}})
			}
		}
		if !hasTeam && (hasEstimate || hasState || hasCycle || hasLabel || hasAddLabel || hasRemoveLabel || checkedTeamID != "") {
			if snap.Record.Team != nil && !strings.EqualFold(snap.Record.Team.ID, targetTeamID) {
				return nil, clierr.Conflict(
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
				return nil, clierr.Conflict(
					"Issue project changed while checking target team membership.",
					"Re-run the update against the issue's current project, or pass `--clear-project`.",
				).WithDetails(map[string]any{"fields": []string{"project", "team"}})
			}
		}
	}

	// 4. Verify observed-value guards against the final observed snapshot.
	if baseDoc != nil {
		if err := baseDoc.ValidateBinding(snap.Org.ID, snap.Record.ID); err != nil {
			return nil, err
		}
	}
	if err := validateAllowedIfMatch(ifMatchMap, "description"); err != nil {
		return nil, err
	}
	descChange := textUntouched
	switch {
	case c.Edit || hasReplaceOld:
		descChange = textDerived
	case hasBody || hasBodyFile:
		descChange = textReplaced
	}
	if err := guardTextField(snap.Org.ID, "Issue", snap.Record.ID, "description", snap.Fields.Has("description"), snap.Record.Description, ifMatchMap, baseDoc, c.Unprotected, descChange); err != nil {
		return nil, err
	}
	issueLookup := func(f string) (string, bool) { return discreteIssueFieldString(&snap.Record, f) }
	if err := checkExpectValues(expectMap, issueLookup); err != nil {
		return nil, err
	}
	if err := checkBaseExpectFields(baseDoc, expectFields, issueLookup, snap.Fields); err != nil {
		return nil, err
	}
	if hasLabel {
		if err := checkBaseIDSet(baseDoc, "labels", snap.Record.labelIDs(), c.Unprotected); err != nil {
			return nil, err
		}
	}
	if hasMilestone && !hasProject {
		// The milestone was resolved within the base snapshot's project.
		if err := checkBaseExpectFields(baseDoc, []string{"project"}, issueLookup, snap.Fields); err != nil {
			return nil, err
		}
	}

	// 5. Compute minimal diff (`write` vs `unchanged`) using typed four-state input.
	var input issueUpdateInput
	var changes []changeEntry
	expectedScalars := map[string]any{}
	var expectedDescription *string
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
		}
	} else if hasReplaceOld {
		replaced, changed, err := applyReplaceOldNew(snap.Record.Description, c.ReplaceOld, c.ReplaceNew, "description")
		if err != nil {
			return nil, err
		}
		recordChange("description", changed, replaced)
		if changed {
			input.Description = types.ValueOf(replaced)
			cp := replaced
			expectedDescription = &cp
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
			expectedScalars["team"] = resolvedTeamID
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
			expectedScalars["state"] = resolvedStateID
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
			expectedScalars["assignee"] = resolvedAssigneeID
		}
	} else if c.ClearAssignee {
		same := snap.Record.Assignee == nil
		recordChange("assignee", !same, nil)
		if !same {
			input.AssigneeID = types.NullOf[string]()
			expectedScalars["assignee"] = nil
		}
	}
	if hasDelegate {
		cur := ""
		if snap.Record.Delegate != nil {
			cur = snap.Record.Delegate.ID
		}
		same := cur == resolvedDelegateID
		recordChange("delegate", !same, resolvedDelegateID)
		if !same {
			input.DelegateID = types.ValueOf(resolvedDelegateID)
			expectedScalars["delegate"] = resolvedDelegateID
		}
	} else if c.ClearDelegate {
		same := snap.Record.Delegate == nil
		recordChange("delegate", !same, nil)
		if !same {
			input.DelegateID = types.NullOf[string]()
			expectedScalars["delegate"] = nil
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
			expectedScalars["project"] = resolvedProjectID
		}
	} else if c.ClearProject {
		same := snap.Record.Project == nil
		recordChange("project", !same, nil)
		if !same {
			input.ProjectID = types.NullOf[string]()
			expectedScalars["project"] = nil
		}
		if snap.Record.ProjectMilestone != nil && !c.ClearMilestone {
			recordChange("projectMilestone", true, nil)
			input.ProjectMilestoneID = types.NullOf[string]()
			expectedScalars["projectMilestone"] = nil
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
			expectedScalars["parent"] = resolvedParentID
		}
	} else if c.ClearParent {
		same := snap.Record.Parent == nil
		recordChange("parent", !same, nil)
		if !same {
			input.ParentID = types.NullOf[string]()
			expectedScalars["parent"] = nil
		}
	}
	if hasMilestone {
		cur := ""
		if snap.Record.ProjectMilestone != nil {
			cur = snap.Record.ProjectMilestone.ID
		}
		same := cur == resolvedMilestoneID
		recordChange("projectMilestone", !same, resolvedMilestoneID)
		if !same {
			input.ProjectMilestoneID = types.ValueOf(resolvedMilestoneID)
			expectedScalars["projectMilestone"] = resolvedMilestoneID
		}
	} else if c.ClearMilestone {
		same := snap.Record.ProjectMilestone == nil
		recordChange("projectMilestone", !same, nil)
		if !same {
			input.ProjectMilestoneID = types.NullOf[string]()
			expectedScalars["projectMilestone"] = nil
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
			expectedScalars["cycle"] = resolvedCycleID
		}
	} else if c.ClearCycle {
		same := snap.Record.Cycle == nil
		recordChange("cycle", !same, nil)
		if !same {
			input.CycleID = types.NullOf[string]()
			expectedScalars["cycle"] = nil
		}
	}
	if hasLabel {
		same := types.SetEqual(snap.Record.labelIDs(), resolvedLabels)
		recordChange("labels", !same, resolvedLabels)
		if !same {
			input.LabelIDs = types.Some(resolvedLabels)
			expectedScalars["labels"] = types.UniqueSorted(resolvedLabels)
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
			expectedScalars["addedLabels"] = missing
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
			expectedScalars["removedLabels"] = present
		}
	}

	inputMap, err := types.InputToMap(input)
	if err != nil {
		return nil, clierr.Wrap(clierr.InternalError, "Failed to serialize IssueUpdateInput.", "", err)
	}
	if len(inputMap) == 0 {
		return &writeReceipt{Effect: clierr.EffectNone, Data: issueSummary(&snap.Record), Changes: changes}, nil
	}

	// 6. Dispatch mutation using the resolved UUID.
	var updated struct {
		Issue *struct {
			ID         string `json:"id"`
			Identifier string `json:"identifier"`
			Title      string `json:"title"`
			Priority   int    `json:"priority"`
			UpdatedAt  string `json:"updatedAt"`
		} `json:"issue"`
	}
	if err := mutate(rt, client, issueUpdateMutation, map[string]any{"id": snap.Record.ID, "input": inputMap}, "issueUpdate", "Issue update", &updated); err != nil {
		return nil, err
	}
	if updated.Issue == nil || !strings.EqualFold(updated.Issue.ID, snap.Record.ID) {
		return nil, receiptMismatch("Issue update")
	}

	// 7. Read-back verification with directional Markdown comparator for `description`.
	verStatus, rb := readBackWithBackoff(rt.InflightCtx, func(ctx context.Context) (string, issueReadBack) {
		return checkIssueWrite(ctx, client, snap.Record.ID, expectedScalars, expectedDescription)
	})
	if verStatus != "verified" {
		msg := fmt.Sprintf("Issue update applied, but read-back verification returned %q.", verStatus)
		if rb.err != nil {
			msg = fmt.Sprintf("Issue update applied, but read-back verification returned %q: %v", verStatus, rb.err)
		}
		return nil, verificationFailureError(
			msg,
			"Re-read the issue to inspect the stored fields before retrying.",
			verStatus,
			rb.different,
			rb.err,
		)
	}

	summary := map[string]any{
		"id":         updated.Issue.ID,
		"identifier": updated.Issue.Identifier,
		"title":      updated.Issue.Title,
		"priority":   updated.Issue.Priority,
		"updatedAt":  updated.Issue.UpdatedAt,
	}
	if rb.snap != nil {
		summary = issueSummary(&rb.snap.Record)
	}
	return &writeReceipt{Effect: clierr.EffectApplied, Data: summary, Changes: changes, Verification: &verification{Status: "verified", NormalizedFields: rb.normalized}}, nil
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

// issueReadBack is one read-back attempt of an issue update.
type issueReadBack struct {
	readBackDiff
	snap *issueSnapshot
	err  error
}

// checkIssueWrite compares one read-back against the written values; the
// description uses the directional Markdown round-trip comparator.
func checkIssueWrite(ctx context.Context, client *graphql.Client, issueID string, expectedScalars map[string]any, expectedDesc *string) (string, issueReadBack) {
	s, err := fetchIssueSnapshot(ctx, client, issueID)
	if err != nil {
		return "unavailable", issueReadBack{err: err}
	}
	r := issueReadBack{snap: s}
	if expectedDesc != nil {
		r.checkMarkdown("description", *expectedDesc, s.Record.Description)
	}
	for k, want := range expectedScalars {
		if !matchesExpectedIssueField(&s.Record, k, want) {
			r.different = append(r.different, k)
		}
	}
	return r.status(), r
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
	case "team":
		return r.Team != nil && r.Team.ID == want
	case "state":
		return r.State != nil && r.State.ID == want
	case "assignee":
		if want == nil {
			return r.Assignee == nil
		}
		return r.Assignee != nil && r.Assignee.ID == want
	case "delegate":
		if want == nil {
			return r.Delegate == nil
		}
		return r.Delegate != nil && r.Delegate.ID == want
	case "project":
		if want == nil {
			return r.Project == nil
		}
		return r.Project != nil && r.Project.ID == want
	case "parent":
		if want == nil {
			return r.Parent == nil
		}
		return r.Parent != nil && r.Parent.ID == want
	case "projectMilestone":
		if want == nil {
			return r.ProjectMilestone == nil
		}
		return r.ProjectMilestone != nil && r.ProjectMilestone.ID == want
	case "cycle":
		if want == nil {
			return r.Cycle == nil
		}
		return r.Cycle != nil && r.Cycle.ID == want
	case "labels":
		return types.SetEqual(r.labelIDs(), want.([]string))
	case "addedLabels":
		cur := r.labelIDs()
		for _, id := range want.([]string) {
			if !slices.Contains(cur, id) {
				return false
			}
		}
		return true
	case "removedLabels":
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

// discreteIssueFieldString returns a discrete field as compared by --expect and
// --expect-field: references by ID, absent values as "". The base-file key of
// `milestone` is `projectMilestone`, so both names are accepted.
func discreteIssueFieldString(r *issueRecord, field string) (string, bool) {
	switch field {
	case "title":
		return r.Title, true
	case "priority":
		return strconv.Itoa(r.Priority), true
	case "estimate":
		if r.Estimate == nil {
			return "", true
		}
		return strconv.Itoa(*r.Estimate), true
	case "dueDate":
		return strPtrVal(r.DueDate), true
	case "state":
		if r.State != nil {
			return r.State.ID, true
		}
	case "team":
		if r.Team != nil {
			return r.Team.ID, true
		}
	case "assignee":
		if r.Assignee != nil {
			return r.Assignee.ID, true
		}
	case "delegate":
		if r.Delegate != nil {
			return r.Delegate.ID, true
		}
	case "project":
		if r.Project != nil {
			return r.Project.ID, true
		}
	case "parent":
		if r.Parent != nil {
			return r.Parent.ID, true
		}
	case "milestone", "projectMilestone":
		if r.ProjectMilestone != nil {
			return r.ProjectMilestone.ID, true
		}
	case "cycle":
		if r.Cycle != nil {
			return r.Cycle.ID, true
		}
	default:
		return "", false
	}
	return "", true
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
