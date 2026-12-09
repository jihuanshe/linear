package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/ui"
)

type TeamCmd struct {
	List   TeamListCmd   `cmd:"" help:"List teams."`
	States TeamStatesCmd `cmd:"" help:"List workflow states for a team."`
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
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, teamListQuery, map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta                    `json:"organization"`
			Teams        Connection[map[string]any] `json:"teams"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid teams response.", "", err)
		}
		org = d.Organization
		return d.Teams, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org}, func(n map[string]any) string {
		return strField(n, "key")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			triage := "no"
			if b, _ := n["triageEnabled"].(bool); b {
				triage = "yes"
			}
			rows = append(rows, []string{strField(n, "key"), strField(n, "name"), triage, nestedStr(n, "defaultIssueState", "name")})
		}
		s.RenderTable(w, []string{"KEY", "NAME", "TRIAGE", "DEFAULT STATE"}, rows, []int{10, 32, 8, 18})
	})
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
	tid, err := resolveTeamID(rt.InflightCtx, client, c.Team)
	if err != nil {
		return err
	}
	var org orgMeta
	var teamMeta map[string]any
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, teamStatesQuery, map[string]any{"id": tid, "first": first, "after": after})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta `json:"organization"`
			Team         *struct {
				ID                string                     `json:"id"`
				Key               string                     `json:"key"`
				Name              string                     `json:"name"`
				TriageEnabled     bool                       `json:"triageEnabled"`
				DefaultIssueState any                        `json:"defaultIssueState"`
				States            Connection[map[string]any] `json:"states"`
			} `json:"team"`
		}
		if err := raw.DecodeData(&d); err != nil || d.Team == nil {
			return Connection[map[string]any]{}, clierr.NotFound(fmt.Sprintf("Team %q not found.", c.Team), "")
		}
		org = d.Organization
		teamMeta = map[string]any{
			"id":                d.Team.ID,
			"key":               d.Team.Key,
			"name":              d.Team.Name,
			"triageEnabled":     d.Team.TriageEnabled,
			"defaultIssueState": d.Team.DefaultIssueState,
		}
		return d.Team.States, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org, "team": teamMeta}, func(n map[string]any) string {
		return strField(n, "id")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			rows = append(rows, []string{s.StatusBadge(strField(n, "type"), strField(n, "name")), strField(n, "type"), fmt.Sprint(n["position"]), strField(n, "id")})
		}
		s.RenderTable(w, []string{"NAME", "TYPE", "POSITION", "ID"}, rows, []int{24, 14, 10, 38})
	})
}

type UserCmd struct {
	List UserListCmd `cmd:"" help:"List workspace users."`
}

type UserListCmd struct {
	IncludeDisabled bool `name:"include-disabled" help:"Include disabled/deactivated users."`
	WithTeams       bool `name:"with-teams" help:"Include each user's team memberships."`
	Limit           int  `name:"limit" default:"50" help:"Maximum users to return."`
	All             bool `name:"all" help:"Fetch all pages."`
}

func (c *UserListCmd) Run(rt *Runtime) error {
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
	extra := ""
	if c.WithTeams {
		extra = "\n      teams(first: 50) { nodes { id key name } pageInfo { hasNextPage endCursor } }"
	}
	q := fmt.Sprintf(`query ListUsers($first: Int, $after: String, $includeDisabled: Boolean) {
  organization { id name urlKey }
  users(first: $first, after: $after, includeDisabled: $includeDisabled) {
    nodes {
      id name displayName email active admin guest isMe disableReason lastSeen url createdAt updatedAt%s
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`, extra)
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, q, map[string]any{"first": first, "after": after, "includeDisabled": c.IncludeDisabled})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta                    `json:"organization"`
			Users        Connection[map[string]any] `json:"users"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid users response.", "", err)
		}
		org = d.Organization
		return d.Users, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org}, func(n map[string]any) string {
		return strField(n, "id")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			active := "active"
			if b, ok := n["active"].(bool); ok && !b {
				active = "disabled"
				if r := strField(n, "disableReason"); r != "" {
					active += " (" + r + ")"
				}
			}
			rows = append(rows, []string{strField(n, "displayName"), strField(n, "name"), strField(n, "email"), active, strField(n, "lastSeen")})
		}
		s.RenderTable(w, []string{"DISPLAY", "NAME", "EMAIL", "STATUS", "LAST SEEN"}, rows, []int{18, 22, 28, 20, 24})
	})
}

type LabelCmd struct {
	List LabelListCmd `cmd:"" help:"List issue labels."`
}

type LabelListCmd struct {
	Team            string `name:"team" help:"Filter by team key, name, or UUID."`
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
		filter["team"] = map[string]any{"id": map[string]any{"eq": tid}}
	}
	var org orgMeta
	nodes, pi, err := fetchAllPages(rt.InflightCtx, limit, fetchAll, 50, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		vars := map[string]any{"first": first, "after": after, "includeArchived": c.IncludeArchived}
		if len(filter) > 0 {
			vars["filter"] = filter
		}
		raw, err := queryExec(ctx, client, labelListQuery, vars)
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Organization orgMeta                    `json:"organization"`
			IssueLabels  Connection[map[string]any] `json:"issueLabels"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid issueLabels response.", "", err)
		}
		org = d.Organization
		return d.IssueLabels, nil
	})
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, map[string]any{"organization": org}, func(n map[string]any) string {
		return strField(n, "id")
	}, func(s ui.Style, w io.Writer) {
		rows := make([][]string, 0, len(nodes))
		for _, n := range nodes {
			scope := nestedStr(n, "team", "key")
			if scope == "" {
				scope = "workspace"
			}
			rows = append(rows, []string{strField(n, "name"), scope, strField(n, "color"), strField(n, "description")})
		}
		s.RenderTable(w, []string{"NAME", "SCOPE", "COLOR", "DESCRIPTION"}, rows, []int{26, 12, 10, 40})
	})
}
