package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/ui"
)

// The *Row types are the typed views of list nodes: only the fields the text
// and quiet output read, so each stored record stays small. The full node is
// kept in passNode.Raw for machine output.
type teamRow struct {
	Key               string `json:"key"`
	Name              string `json:"name"`
	TriageEnabled     bool   `json:"triageEnabled"`
	DefaultIssueState struct {
		Name string `json:"name"`
	} `json:"defaultIssueState"`
}

type workflowStateRow struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type userRow struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	DisplayName   string `json:"displayName"`
	Email         string `json:"email"`
	IsAssignable  bool   `json:"isAssignable"`
	DisableReason string `json:"disableReason"`
	LastSeen      string `json:"lastSeen"`
	Teams         struct {
		Nodes []struct {
			Key  string `json:"key"`
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"teams"`
}

type labelRow struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
	Team        struct {
		Key string `json:"key"`
	} `json:"team"`
}

type TeamCmd struct {
	List   TeamListCmd   `cmd:"" outputs:"text,json,jsonl,quiet" help:"List teams."`
	States TeamStatesCmd `cmd:"" outputs:"text,json,jsonl,quiet" help:"List workflow states for a team."`
}

type TeamListCmd struct {
	IncludeArchived bool `name:"include-archived" help:"Include archived teams."`
	Limit           int  `name:"limit" default:"50" help:"Maximum teams to return."`
	All             bool `name:"all" help:"Fetch all pages."`
}

const teamListQuery = `query ListTeams($first: Int, $after: String, $includeArchived: Boolean) {
  organization { id name urlKey }
  teams(first: $first, after: $after, includeArchived: $includeArchived) {
    nodes {
      id key name description triageEnabled archivedAt createdAt updatedAt
      defaultIssueState { id name type }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`

func (c *TeamListCmd) Run(rt *Runtime) error {
	limit, fetchAll, err := parseLimitArgs(c.Limit, rt.flagSet("limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[passNode[teamRow]], error) {
		raw, err := queryExec(ctx, client, teamListQuery, map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived})
		if err != nil {
			return Connection[passNode[teamRow]]{}, err
		}
		var d struct {
			Organization orgMeta                       `json:"organization"`
			Teams        Connection[passNode[teamRow]] `json:"teams"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[teamRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid teams response.", "", err)
		}
		org = d.Organization
		return d.Teams, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, &listMeta{Organization: org}, func(n passNode[teamRow]) string {
		return n.View.Key
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			triage := "no"
			if n.View.TriageEnabled {
				triage = "yes"
			}
			rows = append(rows, s.SanitizeRow(n.View.Key, n.View.Name, triage, n.View.DefaultIssueState.Name))
		}
		s.RenderTable(w, []string{"KEY", "NAME", "TRIAGE", "DEFAULT STATE"}, rows, []int{10, 32, 8, 18})
	})
}

// teamMeta is `meta.team` in `team states` output.
type teamMeta struct {
	ID                string `json:"id"`
	Key               string `json:"key"`
	Name              string `json:"name"`
	TriageEnabled     bool   `json:"triageEnabled"`
	DefaultIssueState any    `json:"defaultIssueState"`
}

type TeamStatesCmd struct {
	Team  string `arg:"" help:"Team key, name, or UUID."`
	Limit int    `name:"limit" default:"50" help:"Maximum workflow states to return."`
	All   bool   `name:"all" help:"Fetch all pages."`
}

const teamStatesQuery = `query TeamStates($id: String!, $first: Int, $after: String) {
  organization { id name urlKey }
  team(id: $id) {
    id key name triageEnabled
    defaultIssueState { id name type }
    states(first: $first, after: $after) {
      nodes { id name type position color description archivedAt }
      pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
    }
  }
}`

func (c *TeamStatesCmd) Run(rt *Runtime) error {
	limit, fetchAll, err := parseLimitArgs(c.Limit, rt.flagSet("limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	tid, err := resolveTeamID(rt.InflightCtx, client, c.Team)
	if err != nil {
		return err
	}
	var org orgMeta
	var team *teamMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[passNode[workflowStateRow]], error) {
		raw, err := queryExec(ctx, client, teamStatesQuery, map[string]any{"id": tid, "first": first, "after": after})
		if err != nil {
			return Connection[passNode[workflowStateRow]]{}, err
		}
		var d struct {
			Organization orgMeta `json:"organization"`
			Team         *struct {
				teamMeta
				States Connection[passNode[workflowStateRow]] `json:"states"`
			} `json:"team"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Team == nil {
			return Connection[passNode[workflowStateRow]]{}, clierr.NotFound(fmt.Sprintf("Team %q not found.", c.Team), "")
		}
		org = d.Organization
		team = &d.Team.teamMeta
		return d.Team.States, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, &listMeta{Organization: org, Team: team}, func(n passNode[workflowStateRow]) string {
		return n.View.ID
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			rows = append(rows, []string{s.StatusBadge(n.View.Type, n.View.Name), n.View.Type, fmt.Sprint(n.Raw["position"]), n.View.ID})
		}
		s.RenderTable(w, []string{"NAME", "TYPE", "POSITION", "ID"}, rows, []int{24, 14, 10, 38})
	})
}

type UserCmd struct {
	List UserListCmd `cmd:"" outputs:"text,json,jsonl,quiet" help:"List workspace users."`
}

var userIncludeAllowed = []string{"teams"}

type UserListCmd struct {
	IncludeDisabled bool   `name:"include-disabled" help:"Include disabled/deactivated users."`
	Include         string `name:"include" help:"Comma-separated connections: teams."`
	Limit           int    `name:"limit" default:"50" help:"Maximum users to return."`
	All             bool   `name:"all" help:"Fetch all pages."`
}

func (c *UserListCmd) Run(rt *Runtime) error {
	inc, err := parseIncludeSet(c.Include, false, userIncludeAllowed)
	if err != nil {
		return err
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, rt.flagSet("limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	withTeams := inc["teams"]
	extra := ""
	if withTeams {
		extra = "\n      teams(first: 50) { nodes { id key name } pageInfo { hasNextPage endCursor } }"
	}
	q := fmt.Sprintf(`query ListUsers($first: Int, $after: String, $includeDisabled: Boolean) {
  organization { id name urlKey }
  users(first: $first, after: $after, includeDisabled: $includeDisabled) {
    nodes {
      id name displayName email active admin guest app isMe isAssignable disableReason lastSeen url createdAt updatedAt%s
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`, extra)
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[passNode[userRow]], error) {
		raw, err := queryExec(ctx, client, q, map[string]any{"first": first, "after": after, "includeDisabled": c.IncludeDisabled})
		if err != nil {
			return Connection[passNode[userRow]]{}, err
		}
		var d struct {
			Organization orgMeta                       `json:"organization"`
			Users        Connection[passNode[userRow]] `json:"users"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[userRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid users response.", "", err)
		}
		org = d.Organization
		return d.Users, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, &listMeta{Organization: org}, func(n passNode[userRow]) string {
		return n.View.ID
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			active := "active"
			if b, ok := n.Raw["active"].(bool); ok && !b {
				active = "disabled"
				if r := n.View.DisableReason; r != "" {
					active += " (" + r + ")"
				}
			}
			assignable := "no"
			if n.View.IsAssignable {
				assignable = "yes"
			}
			if withTeams {
				teamNames := make([]string, 0, len(n.View.Teams.Nodes))
				for _, t := range n.View.Teams.Nodes {
					if t.Key != "" {
						teamNames = append(teamNames, t.Key)
					} else if t.Name != "" {
						teamNames = append(teamNames, t.Name)
					}
				}
				rows = append(rows, s.SanitizeRow(n.View.DisplayName, n.View.Name, n.View.Email, active, assignable, strings.Join(teamNames, ", "), n.View.LastSeen))
			} else {
				rows = append(rows, s.SanitizeRow(n.View.DisplayName, n.View.Name, n.View.Email, active, assignable, n.View.LastSeen))
			}
		}
		if withTeams {
			s.RenderTable(w, []string{"DISPLAY", "NAME", "EMAIL", "STATUS", "ASSIGNABLE", "TEAMS", "LAST SEEN"}, rows, []int{18, 22, 28, 20, 10, 24, 24})
		} else {
			s.RenderTable(w, []string{"DISPLAY", "NAME", "EMAIL", "STATUS", "ASSIGNABLE", "LAST SEEN"}, rows, []int{18, 22, 28, 20, 10, 24})
		}
	})
}

type LabelCmd struct {
	List LabelListCmd `cmd:"" outputs:"text,json,jsonl,quiet" help:"List issue labels."`
}

type LabelListCmd struct {
	Team            string `name:"team" help:"Filter by team key, name, or UUID (returns team-specific issue labels only, excluding workspace labels)."`
	IncludeArchived bool   `name:"include-archived" help:"Include archived labels."`
	Limit           int    `name:"limit" default:"50" help:"Maximum labels to return."`
	All             bool   `name:"all" help:"Fetch all pages."`
}

const labelListQuery = `query ListLabels($first: Int, $after: String, $includeArchived: Boolean, $filter: IssueLabelFilter) {
  organization { id name urlKey }
  issueLabels(first: $first, after: $after, includeArchived: $includeArchived, filter: $filter) {
    nodes {
      id name color description isGroup archivedAt createdAt updatedAt
      parent { id name }
      team { id key name }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`

func (c *LabelListCmd) Run(rt *Runtime) error {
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
		filter["team"] = map[string]any{"id": map[string]any{"eq": tid}}
	}
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[passNode[labelRow]], error) {
		vars := map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived}
		if len(filter) > 0 {
			vars["filter"] = filter
		}
		raw, err := queryExec(ctx, client, labelListQuery, vars)
		if err != nil {
			return Connection[passNode[labelRow]]{}, err
		}
		var d struct {
			Organization orgMeta                        `json:"organization"`
			IssueLabels  Connection[passNode[labelRow]] `json:"issueLabels"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[labelRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issueLabels response.", "", err)
		}
		org = d.Organization
		return d.IssueLabels, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, &listMeta{Organization: org}, func(n passNode[labelRow]) string {
		return n.View.ID
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			scope := n.View.Team.Key
			if scope == "" {
				scope = "workspace"
			}
			rows = append(rows, s.SanitizeRow(n.View.Name, scope, n.View.Color, n.View.Description))
		}
		s.RenderTable(w, []string{"NAME", "SCOPE", "COLOR", "DESCRIPTION"}, rows, []int{26, 12, 10, 40})
	})
}
