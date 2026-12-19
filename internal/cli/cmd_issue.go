package cli

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/types"
)

var (
	issueURLRe = regexp.MustCompile(`(?i)^https?://linear\.app/([^/]+)/issue/([A-Z0-9]+-\d+)(?:[/?#].*)?$`)
	uuidRe     = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

var allIssueOmitted = []string{
	"comments",
	"history",
	"relations",
	"attachments",
	"documents",
	"children",
}

// parseIssueIncludeSet expands `context` into the connections it stands for, so
// selection, hydration, rendering, and meta.omitted all see the same real keys.
func parseIssueIncludeSet(spec string, full bool) (map[string]bool, error) {
	allowed := append(slices.Clone(allIssueOmitted), "context")
	inc, err := parseIncludeSet(spec, full, allowed)
	if err != nil {
		return nil, err
	}
	if inc["context"] {
		delete(inc, "context")
		for _, k := range []string{"comments", "history", "relations", "attachments", "children"} {
			inc[k] = true
		}
	}
	return inc, nil
}

type IssueCmd struct {
	List     IssueListCmd     `cmd:"" outputs:"text,json,jsonl,quiet" help:"List, filter, or batch-read issues by --id/--url."`
	Get      IssueGetCmd      `cmd:"" outputs:"text,json,quiet" help:"Get a single issue by ID, identifier, or URL."`
	Search   IssueSearchCmd   `cmd:"" outputs:"text,json,jsonl,quiet" help:"Full-text search issues (cross-team by default)."`
	Create   IssueCreateCmd   `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Create a new issue non-interactively (or with --edit)."`
	Update   IssueUpdateCmd   `cmd:"" outputs:"text,json,jsonl,quiet" writes:"true" help:"Update one issue (protected) or multiple issues (idempotent NDJSON batch)."`
	Delete   IssueDeleteCmd   `cmd:"" outputs:"text,json,quiet" writes:"true" interactive:"true" help:"Trash or permanently delete an issue."`
	Attach   IssueAttachCmd   `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Attach a local file (uploaded) or an http(s) URL to an issue."`
	Comment  IssueCommentCmd  `cmd:"" help:"Manage issue comments."`
	Relation IssueRelationCmd `cmd:"" help:"Manage issue relations."`
}

func parseIssueRef(ref string) (id string, workspace string) {
	ref = strings.TrimSpace(ref)
	if m := issueURLRe.FindStringSubmatch(ref); m != nil {
		return strings.ToUpper(m[2]), strings.ToLower(m[1])
	}
	return ref, ""
}

func checkWorkspaceURLMatch(rawRef, urlWorkspace, activeOrgURLKey string) error {
	if urlWorkspace == "" || activeOrgURLKey == "" {
		return nil
	}
	if !strings.EqualFold(urlWorkspace, activeOrgURLKey) {
		return clierr.Conflict(
			fmt.Sprintf("URL %q belongs to workspace %q, not active workspace %q.", rawRef, urlWorkspace, activeOrgURLKey),
			"Switch `--workspace` to match the URL or pass an identifier from the active workspace.",
		)
	}
	return nil
}

func fetchActiveOrgURLKey(ctx context.Context, client *graphql.Client) (string, error) {
	raw, err := queryExec(ctx, client, `query ActiveOrgURLKey { organization { urlKey } }`, nil)
	if err != nil {
		return "", err
	}
	var d struct {
		Organization struct {
			URLKey string `json:"urlKey"`
		} `json:"organization"`
	}
	if err := raw.DecodeData(&d); err != nil {
		return "", clierr.Wrap(clierr.GraphQLError, "Invalid organization response.", "", err)
	}
	return d.Organization.URLKey, nil
}

// ---------------------------------------------------------------------------
// Reference resolvers (all scoped to the active target team where applicable)

type idNode struct {
	ID string `json:"id"`
}

// stopAtMatch ends fetchAllPages after the page holding the first match, so
// first-match resolvers read no further pages than they need.
func stopAtMatch[T any](page Connection[T], match func(T) bool) Connection[T] {
	if slices.ContainsFunc(page.Nodes, match) {
		page.PageInfo.HasNextPage = false
	}
	return page
}

func resolveTeamID(ctx context.Context, client *graphql.Client, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", clierr.NotFound(`Team "" not found.`, "")
	}
	raw, err := queryExec(ctx, client, `query LookupTeam($id: String!) { team(id: $id) { id key } }`, map[string]any{"id": ref})
	if err == nil {
		var data struct {
			Team *struct {
				ID string `json:"id"`
			} `json:"team"`
		}
		if raw.DecodeData(&data) == nil && data.Team != nil && data.Team.ID != "" {
			return data.Team.ID, nil
		}
		if uuidRe.MatchString(ref) {
			return "", clierr.NotFound(fmt.Sprintf("Team %q not found.", ref), "")
		}
	} else {
		code := clierr.As(err).Code
		if uuidRe.MatchString(ref) || (code != clierr.NotFoundError && code != clierr.GraphQLError) {
			return "", err
		}
	}
	type teamNode struct {
		ID   string `json:"id"`
		Key  string `json:"key"`
		Name string `json:"name"`
	}
	teams, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[teamNode], error) {
		raw, err := queryExec(ctx, client, `query TeamsPage($after: String) {
  teams(first: 100, after: $after) {
    nodes { id key name }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"after": after})
		if err != nil {
			return Connection[teamNode]{}, err
		}
		var data struct {
			Teams Connection[teamNode] `json:"teams"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[teamNode]{}, clierr.Wrap(clierr.GraphQLError, "Invalid teams response.", "", err)
		}
		return data.Teams, nil
	})
	if err != nil {
		return "", err
	}
	var keyMatches, nameMatches []teamNode
	for _, t := range teams {
		if strings.EqualFold(t.Key, ref) {
			keyMatches = append(keyMatches, t)
		} else if strings.EqualFold(t.Name, ref) {
			nameMatches = append(nameMatches, t)
		}
	}
	matches := keyMatches
	if len(matches) == 0 {
		matches = nameMatches
	}
	if len(matches) == 0 {
		return "", clierr.NotFound(fmt.Sprintf("Team %q not found.", ref), "")
	}
	if len(matches) > 1 {
		labels := make([]string, 0, len(matches))
		candidates := make([]map[string]string, 0, len(matches))
		for _, t := range matches {
			labels = append(labels, fmt.Sprintf("%s (%s, %s)", t.Name, t.Key, t.ID))
			candidates = append(candidates, map[string]string{"id": t.ID, "key": t.Key, "name": t.Name})
		}
		return "", clierr.New(
			clierr.AmbiguousError,
			fmt.Sprintf("Multiple teams matched %q: %s.", ref, strings.Join(labels, ", ")),
			"Pass the team's key or UUID instead.",
		).WithDetails(map[string]any{"candidates": candidates})
	}
	return matches[0].ID, nil
}

func resolveStateID(ctx context.Context, client *graphql.Client, teamID, ref string) (string, error) {
	type stateNode struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	match := func(s stateNode) bool { return strings.EqualFold(s.ID, ref) || strings.EqualFold(s.Name, ref) }
	states, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[stateNode], error) {
		raw, err := queryExec(ctx, client, `query TeamStates($id: String!, $after: String) {
  team(id: $id) {
    states(first: 100, after: $after) {
      nodes { id name }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": teamID, "after": after})
		if err != nil {
			return Connection[stateNode]{}, err
		}
		var data struct {
			Team *struct {
				States Connection[stateNode] `json:"states"`
			} `json:"team"`
		}
		if err := raw.DecodeData(&data); err != nil || data.Team == nil {
			return Connection[stateNode]{}, clierr.NotFound(fmt.Sprintf("Workflow state %q not found.", ref), "")
		}
		return stopAtMatch(data.Team.States, match), nil
	})
	if err != nil {
		return "", err
	}
	if i := slices.IndexFunc(states, match); i >= 0 {
		return states[i].ID, nil
	}
	return "", clierr.NotFound(fmt.Sprintf("Workflow state %q not found in target team.", ref), "")
}

type resolvedUser struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	DisplayName  string `json:"displayName"`
	Email        string `json:"email"`
	App          bool   `json:"app"`
	IsAssignable *bool  `json:"isAssignable"`
}

func resolveUser(ctx context.Context, client *graphql.Client, ref string) (*resolvedUser, error) {
	if strings.EqualFold(ref, "self") || strings.EqualFold(ref, "me") {
		if err := client.Principal.RequirePersonalContext(); err != nil {
			return nil, err
		}
		raw, err := queryExec(ctx, client, `query { viewer { id name displayName email app isAssignable } }`, nil)
		if err != nil {
			return nil, err
		}
		var data struct {
			Viewer resolvedUser `json:"viewer"`
		}
		if err := raw.DecodeData(&data); err != nil || data.Viewer.ID == "" {
			return nil, clierr.NotFound("Could not resolve viewer.", "")
		}
		return &data.Viewer, nil
	}
	if uuidRe.MatchString(ref) {
		raw, err := queryExec(ctx, client, `query LookupUser($id: String!) { user(id: $id) { id name displayName email app isAssignable } }`, map[string]any{"id": ref})
		if err != nil {
			return nil, err
		}
		var data struct {
			User *resolvedUser `json:"user"`
		}
		if err := raw.DecodeData(&data); err != nil || data.User == nil {
			return nil, clierr.NotFound(fmt.Sprintf("User %q not found.", ref), "")
		}
		return data.User, nil
	}
	users, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[resolvedUser], error) {
		raw, err := queryExec(ctx, client, `query UsersPage($after: String) {
  users(first: 100, after: $after) {
    nodes { id name displayName email app isAssignable }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"after": after})
		if err != nil {
			return Connection[resolvedUser]{}, err
		}
		var data struct {
			Users Connection[resolvedUser] `json:"users"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[resolvedUser]{}, clierr.Wrap(clierr.GraphQLError, "Invalid users response.", "", err)
		}
		return data.Users, nil
	})
	if err != nil {
		return nil, err
	}
	var emailMatches, displayMatches, nameMatches []resolvedUser
	for _, u := range users {
		if strings.EqualFold(u.Email, ref) {
			emailMatches = append(emailMatches, u)
		} else if strings.EqualFold(u.DisplayName, ref) {
			displayMatches = append(displayMatches, u)
		} else if strings.EqualFold(u.Name, ref) {
			nameMatches = append(nameMatches, u)
		}
	}
	matches := emailMatches
	if len(matches) == 0 {
		matches = displayMatches
	}
	if len(matches) == 0 {
		matches = nameMatches
	}
	if len(matches) == 0 {
		return nil, clierr.NotFound(fmt.Sprintf("User %q not found.", ref), "")
	}
	if len(matches) > 1 {
		return nil, clierr.New(clierr.AmbiguousError, fmt.Sprintf("Multiple users matched %q.", ref), "Pass the user's exact email or UUID.")
	}
	u := matches[0]
	return &u, nil
}

func resolveUserID(ctx context.Context, client *graphql.Client, ref string) (string, error) {
	u, err := resolveUser(ctx, client, ref)
	if err != nil {
		return "", err
	}
	return u.ID, nil
}

func resolveAssigneeID(ctx context.Context, client *graphql.Client, ref string) (string, error) {
	u, err := resolveUser(ctx, client, ref)
	if err != nil {
		return "", err
	}
	if u.IsAssignable != nil && !*u.IsAssignable {
		label := u.Name
		if label == "" {
			label = u.DisplayName
		}
		if label == "" {
			label = ref
		}
		return "", clierr.Validation(
			fmt.Sprintf("User %q is not assignable.", label),
			"Choose an assignable user (`isAssignable: true`).",
		)
	}
	return u.ID, nil
}

// resolveDelegateID resolves a Linear Agent user (`app: true`) by UUID, email,
// displayName, or name. Name matching restricts candidates to `app: true` first
// so agent names never collide with human workspace members; passing a non-app
// user UUID or human-only name fails with ValidationError. When requireAssignable
// is true (create/update writes), mention-only apps with `isAssignable: false`
// are also rejected before any mutation.
func resolveDelegateID(ctx context.Context, client *graphql.Client, ref string, requireAssignable bool) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", clierr.Validation("`--delegate` cannot be empty.", "Provide an agent UUID, displayName, name, or email.")
	}
	userLabel := func(u *resolvedUser) string {
		if u.Name != "" {
			return u.Name
		}
		if u.DisplayName != "" {
			return u.DisplayName
		}
		return ref
	}
	notAgentErr := func(u *resolvedUser) error {
		return clierr.Validation(
			fmt.Sprintf("User %q is not a delegatable agent (`app: true`).", userLabel(u)),
			"Choose an agent user (`app: true`) from `linear user list --json`.",
		)
	}
	checkDelegatable := func(u *resolvedUser) error {
		if !u.App {
			return notAgentErr(u)
		}
		if requireAssignable && u.IsAssignable != nil && !*u.IsAssignable {
			return clierr.Validation(
				fmt.Sprintf("Agent user %q is not assignable as a delegate (`isAssignable: false`).", userLabel(u)),
				"Choose an assignable agent (`app: true` and `isAssignable: true`) from `linear user list --json`.",
			)
		}
		return nil
	}
	if strings.EqualFold(ref, "self") || strings.EqualFold(ref, "me") {
		u, err := resolveUser(ctx, client, ref)
		if err != nil {
			return "", err
		}
		if err := checkDelegatable(u); err != nil {
			return "", err
		}
		return u.ID, nil
	}
	if uuidRe.MatchString(ref) {
		u, err := resolveUser(ctx, client, ref)
		if err != nil {
			return "", err
		}
		if err := checkDelegatable(u); err != nil {
			return "", err
		}
		return u.ID, nil
	}
	users, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[resolvedUser], error) {
		raw, err := queryExec(ctx, client, `query UsersPage($after: String) {
  users(first: 100, after: $after) {
    nodes { id name displayName email app isAssignable }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"after": after})
		if err != nil {
			return Connection[resolvedUser]{}, err
		}
		var data struct {
			Users Connection[resolvedUser] `json:"users"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[resolvedUser]{}, clierr.Wrap(clierr.GraphQLError, "Invalid users response.", "", err)
		}
		return data.Users, nil
	})
	if err != nil {
		return "", err
	}
	matchUsers := func(pool []resolvedUser) []resolvedUser {
		var emailMatches, displayMatches, nameMatches []resolvedUser
		for _, u := range pool {
			if strings.EqualFold(u.Email, ref) {
				emailMatches = append(emailMatches, u)
			} else if strings.EqualFold(u.DisplayName, ref) {
				displayMatches = append(displayMatches, u)
			} else if strings.EqualFold(u.Name, ref) {
				nameMatches = append(nameMatches, u)
			}
		}
		if len(emailMatches) > 0 {
			return emailMatches
		}
		if len(displayMatches) > 0 {
			return displayMatches
		}
		return nameMatches
	}
	var appUsers, humanUsers []resolvedUser
	for _, u := range users {
		if u.App {
			appUsers = append(appUsers, u)
		} else {
			humanUsers = append(humanUsers, u)
		}
	}
	matches := matchUsers(appUsers)
	if len(matches) == 1 {
		if err := checkDelegatable(&matches[0]); err != nil {
			return "", err
		}
		return matches[0].ID, nil
	}
	if len(matches) > 1 {
		return "", clierr.New(clierr.AmbiguousError, fmt.Sprintf("Multiple agent users matched %q.", ref), "Pass the agent's UUID.")
	}
	if hm := matchUsers(humanUsers); len(hm) > 0 {
		return "", notAgentErr(&hm[0])
	}
	return "", clierr.NotFound(fmt.Sprintf("Agent user %q not found.", ref), "")
}

func resolveProjectID(ctx context.Context, client *graphql.Client, ref string) (string, error) {
	norm, urlWS := parseProjectRef(ref)
	if urlWS != "" {
		activeWS, err := fetchActiveOrgURLKey(ctx, client)
		if err != nil {
			return "", err
		}
		if err := checkWorkspaceURLMatch(ref, urlWS, activeWS); err != nil {
			return "", err
		}
	}
	ref = norm
	if uuidRe.MatchString(ref) {
		raw, err := queryExec(ctx, client, `query LookupProject($id: String!) { project(id: $id) { id } }`, map[string]any{"id": ref})
		if err != nil {
			return "", err
		}
		var data struct {
			Project *struct {
				ID string `json:"id"`
			} `json:"project"`
		}
		if err := raw.DecodeData(&data); err != nil || data.Project == nil {
			return "", clierr.NotFound(fmt.Sprintf("Project %q not found.", ref), "")
		}
		return data.Project.ID, nil
	}
	type projectNode struct {
		ID     string `json:"id"`
		SlugID string `json:"slugId"`
		Name   string `json:"name"`
	}
	projects, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[projectNode], error) {
		raw, err := queryExec(ctx, client, `query ProjectsPage($after: String) {
  projects(first: 100, after: $after) {
    nodes { id slugId name }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"after": after})
		if err != nil {
			return Connection[projectNode]{}, err
		}
		var data struct {
			Projects Connection[projectNode] `json:"projects"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[projectNode]{}, clierr.Wrap(clierr.GraphQLError, "Invalid projects response.", "", err)
		}
		return data.Projects, nil
	})
	if err != nil {
		return "", err
	}
	var matches []string
	for _, p := range projects {
		if strings.EqualFold(p.SlugID, ref) || strings.EqualFold(p.Name, ref) {
			matches = append(matches, p.ID)
		}
	}
	if len(matches) == 0 {
		return "", clierr.NotFound(fmt.Sprintf("Project %q not found.", ref), "")
	}
	if len(matches) > 1 {
		return "", clierr.New(clierr.AmbiguousError, fmt.Sprintf("Multiple projects matched %q.", ref), "Pass the project's UUID or slugId.")
	}
	return matches[0], nil
}

func projectBelongsToTeam(ctx context.Context, client *graphql.Client, projectID, teamID string) (bool, error) {
	if projectID == "" || teamID == "" {
		return true, nil
	}
	match := func(t idNode) bool { return strings.EqualFold(t.ID, teamID) }
	teams, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[idNode], error) {
		raw, err := queryExec(ctx, client, `query ProjectTeamsCheck($id: String!, $after: String) {
  project(id: $id) {
    id
    teams(first: 100, after: $after) {
      nodes { id }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": projectID, "after": after})
		if err != nil {
			return Connection[idNode]{}, err
		}
		var data struct {
			Project *struct {
				Teams Connection[idNode] `json:"teams"`
			} `json:"project"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[idNode]{}, clierr.Wrap(clierr.GraphQLError, "Invalid project teams response.", "", err)
		}
		if data.Project == nil {
			return Connection[idNode]{}, clierr.NotFound(fmt.Sprintf("Project %q not found.", projectID), "")
		}
		return stopAtMatch(data.Project.Teams, match), nil
	})
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(teams, match), nil
}

func verifyProjectTeamMembership(ctx context.Context, client *graphql.Client, projectID, teamID string) error {
	belongs, err := projectBelongsToTeam(ctx, client, projectID, teamID)
	if err != nil {
		return err
	}
	if belongs {
		return nil
	}
	return clierr.Validation(
		fmt.Sprintf("Project %q does not belong to target team %q.", projectID, teamID),
		"Choose a project associated with the issue's team, or pass `--clear-project` when moving teams.",
	)
}

func resolveMilestoneID(ctx context.Context, client *graphql.Client, projectID, ref string) (string, error) {
	type milestoneNode struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	match := func(m milestoneNode) bool { return strings.EqualFold(m.ID, ref) || strings.EqualFold(m.Name, ref) }
	milestones, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[milestoneNode], error) {
		raw, err := queryExec(ctx, client, `query ProjectMilestones($id: String!, $after: String) {
  project(id: $id) {
    projectMilestones(first: 100, after: $after) {
      nodes { id name }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": projectID, "after": after})
		if err != nil {
			return Connection[milestoneNode]{}, err
		}
		var data struct {
			Project *struct {
				ProjectMilestones Connection[milestoneNode] `json:"projectMilestones"`
			} `json:"project"`
		}
		if err := raw.DecodeData(&data); err != nil || data.Project == nil {
			return Connection[milestoneNode]{}, clierr.NotFound(fmt.Sprintf("Milestone %q not found.", ref), "")
		}
		return stopAtMatch(data.Project.ProjectMilestones, match), nil
	})
	if err != nil {
		return "", err
	}
	if i := slices.IndexFunc(milestones, match); i >= 0 {
		return milestones[i].ID, nil
	}
	return "", clierr.NotFound(fmt.Sprintf("Milestone %q not found in project.", ref), "")
}

func resolveCycleID(ctx context.Context, client *graphql.Client, teamID, ref string) (string, error) {
	type cycleNode struct {
		ID       string  `json:"id"`
		Number   int     `json:"number"`
		Name     *string `json:"name"`
		IsActive bool    `json:"isActive"`
	}
	match := func(cy cycleNode) bool {
		return (strings.EqualFold(ref, "active") && cy.IsActive) ||
			strings.EqualFold(cy.ID, ref) || strconv.Itoa(cy.Number) == ref || (cy.Name != nil && strings.EqualFold(*cy.Name, ref))
	}
	cycles, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[cycleNode], error) {
		raw, err := queryExec(ctx, client, `query TeamCycles($id: String!, $after: String) {
  team(id: $id) {
    cycles(first: 100, after: $after) {
      nodes { id number name isActive }
      pageInfo { hasNextPage endCursor }
    }
  }
}`, map[string]any{"id": teamID, "after": after})
		if err != nil {
			return Connection[cycleNode]{}, err
		}
		var data struct {
			Team *struct {
				Cycles Connection[cycleNode] `json:"cycles"`
			} `json:"team"`
		}
		if err := raw.DecodeData(&data); err != nil || data.Team == nil {
			return Connection[cycleNode]{}, clierr.NotFound(fmt.Sprintf("Cycle %q not found.", ref), "")
		}
		return stopAtMatch(data.Team.Cycles, match), nil
	})
	if err != nil {
		return "", err
	}
	if i := slices.IndexFunc(cycles, match); i >= 0 {
		return cycles[i].ID, nil
	}
	return "", clierr.NotFound(fmt.Sprintf("Cycle %q not found in target team.", ref), "")
}

func resolveLabelIDs(ctx context.Context, client *graphql.Client, teamID string, refs []string) ([]string, error) {
	type labelNode struct {
		ID         string  `json:"id"`
		Name       string  `json:"name"`
		IsGroup    bool    `json:"isGroup"`
		ArchivedAt *string `json:"archivedAt"`
		Team       *struct {
			ID string `json:"id"`
		} `json:"team"`
	}
	out := make([]string, 0, len(refs))
	var names []string
	for _, ref := range types.UniqueSorted(refs) {
		if strings.TrimSpace(ref) == "" {
			return nil, clierr.Validation("Label reference cannot be empty.", "")
		}
		if !uuidRe.MatchString(ref) {
			names = append(names, ref)
			continue
		}
		raw, err := queryExec(ctx, client, `query LabelByID($id: String!) {
  issueLabel(id: $id) { id isGroup archivedAt team { id } }
}`, map[string]any{"id": ref})
		if err != nil {
			return nil, err
		}
		var data struct {
			IssueLabel *labelNode `json:"issueLabel"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return nil, clierr.Wrap(clierr.GraphQLError, "Invalid issueLabel response.", "", err)
		}
		label := data.IssueLabel
		if label == nil || label.ID == "" || label.ArchivedAt != nil || (label.Team != nil && !strings.EqualFold(label.Team.ID, teamID)) {
			return nil, clierr.NotFound(fmt.Sprintf("Label %q not found for target team.", ref), "")
		}
		if label.IsGroup {
			return nil, clierr.Validation(fmt.Sprintf("Label %q is a label group and cannot be assigned to an issue.", ref), "Select a child label instead.")
		}
		out = append(out, label.ID)
	}
	if len(names) == 0 {
		return types.UniqueSorted(out), nil
	}

	all, _, err := fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, _ int) (Connection[labelNode], error) {
		raw, err := queryExec(ctx, client, `query LabelsPage($after: String) {
  issueLabels(first: 100, after: $after) {
    nodes { id name isGroup archivedAt team { id } }
    pageInfo { hasNextPage endCursor }
  }
}`, map[string]any{"after": after})
		if err != nil {
			return Connection[labelNode]{}, err
		}
		var data struct {
			IssueLabels Connection[labelNode] `json:"issueLabels"`
		}
		if err := raw.DecodeData(&data); err != nil {
			return Connection[labelNode]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issueLabels response.", "", err)
		}
		return data.IssueLabels, nil
	})
	if err != nil {
		return nil, err
	}

	for _, ref := range names {
		var matches []labelNode
		for _, l := range all {
			if l.ArchivedAt != nil {
				continue
			}
			if l.Team != nil && !strings.EqualFold(l.Team.ID, teamID) {
				continue
			}
			if strings.EqualFold(l.Name, ref) {
				matches = append(matches, l)
			}
		}
		if len(matches) == 0 {
			return nil, clierr.NotFound(fmt.Sprintf("Label %q not found for target team.", ref), "")
		}
		if len(matches) > 1 {
			return nil, clierr.New(clierr.AmbiguousError, fmt.Sprintf("Multiple labels matched %q.", ref), "Pass the label UUID.")
		}
		if matches[0].IsGroup {
			return nil, clierr.Validation(fmt.Sprintf("Label %q is a label group and cannot be assigned to an issue.", ref), "Select a child label instead.")
		}
		out = append(out, matches[0].ID)
	}
	return types.UniqueSorted(out), nil
}

type teamEstimation struct {
	ID        string `json:"id"`
	Key       string `json:"key"`
	Type      string `json:"issueEstimationType"`
	AllowZero bool   `json:"issueEstimationAllowZero"`
	Extended  bool   `json:"issueEstimationExtended"`
}

func parseEstimate(raw string) (int, error) {
	est, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, clierr.Validation(fmt.Sprintf("Invalid `--estimate` value %q: expected integer.", raw), "")
	}
	if est < 0 {
		return 0, clierr.Validation(fmt.Sprintf("Invalid `--estimate` value %d: must be non-negative.", est), "")
	}
	return est, nil
}

func allowedEstimates(est teamEstimation) ([]int, bool) {
	var base []int
	switch est.Type {
	case "notUsed":
		return nil, true
	case "exponential":
		base = []int{1, 2, 4, 8, 16}
		if est.Extended {
			base = append(base, 32, 64)
		}
	case "fibonacci", "tShirt":
		base = []int{1, 2, 3, 5, 8}
		if est.Extended {
			base = append(base, 13, 21)
		}
	case "linear":
		base = []int{1, 2, 3, 4, 5}
		if est.Extended {
			base = append(base, 6, 7)
		}
	default:
		return nil, false
	}
	if est.AllowZero {
		base = append([]int{0}, base...)
	}
	return base, true
}

func formatIntList(vals []int) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ", ")
}

func validateTeamEstimate(ctx context.Context, client *graphql.Client, teamID string, value int) error {
	raw, err := queryExec(ctx, client, `query TeamEstimation($id: String!) {
  team(id: $id) {
    id
    key
    issueEstimationType
    issueEstimationAllowZero
    issueEstimationExtended
  }
}`, map[string]any{"id": teamID})
	if err != nil {
		return err
	}
	var data struct {
		Team *teamEstimation `json:"team"`
	}
	if err := raw.DecodeData(&data); err != nil || data.Team == nil {
		return clierr.NotFound(fmt.Sprintf("Team %q not found.", teamID), "")
	}
	est := *data.Team
	teamLabel := est.Key
	if teamLabel == "" {
		teamLabel = teamID
	}
	allowed, known := allowedEstimates(est)
	if !known {
		return nil
	}
	if est.Type == "notUsed" {
		return clierr.Validation(
			fmt.Sprintf("Team %q has issue estimation disabled.", teamLabel),
			"Omit `--estimate` or enable issue estimation in the team's settings.",
		)
	}
	if !slices.Contains(allowed, value) {
		list := formatIntList(allowed)
		return clierr.Validation(
			fmt.Sprintf("Estimate %d is not in team %q's %s estimation scale (allowed: %s).", value, teamLabel, est.Type, list),
			fmt.Sprintf("Use one of: %s.", list),
		)
	}
	return nil
}
