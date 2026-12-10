package cli

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestResolveTeamByNameAndAmbiguousCandidates(t *testing.T) {
	const (
		engID   = "0c000000-0000-4000-8000-000000000001"
		plat1ID = "0c000000-0000-4000-8000-000000000002"
		plat2ID = "0c000000-0000-4000-8000-000000000003"
		projID  = "30000000-0000-4000-8000-000000000001"
	)
	projTeams := []string{plat1ID}
	var gotLabelFilterTeam, gotProjectFilterTeam string

	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "LookupTeam"):
			id, _ := req.Variables["id"].(string)
			switch id {
			case "ENG", engID:
				_, _ = w.Write([]byte(`{"data":{"team":{"id":"` + engID + `","key":"ENG"}}}`))
			case "PLAT1", plat1ID:
				_, _ = w.Write([]byte(`{"data":{"team":{"id":"` + plat1ID + `","key":"PLAT1"}}}`))
			case "PLAT2", plat2ID:
				_, _ = w.Write([]byte(`{"data":{"team":{"id":"` + plat2ID + `","key":"PLAT2"}}}`))
			default:
				_, _ = w.Write([]byte(`{"errors":[{"message":"Entity not found: Team"}]}`))
			}
		case strings.Contains(req.Query, "TeamsPage"):
			_, _ = w.Write([]byte(`{"data":{"teams":{"nodes":[` +
				`{"id":"` + engID + `","key":"ENG","name":"Engineering"},` +
				`{"id":"` + plat1ID + `","key":"PLAT1","name":"Platform"},` +
				`{"id":"` + plat2ID + `","key":"PLAT2","name":"Platform"}` +
				`],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "TeamStates"):
			id, _ := req.Variables["id"].(string)
			if id != engID {
				t.Fatalf("expected resolved team UUID %s, got %s", engID, id)
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"team":{"id":"` + engID + `","key":"ENG","name":"Engineering","triageEnabled":false,"defaultIssueState":{"id":"st1","name":"Backlog","type":"backlog"},"states":{"nodes":[{"id":"st1","name":"Backlog","type":"backlog","position":0,"color":"#ccc","description":null,"archivedAt":null}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(req.Query, "ListLabels"):
			if f, ok := req.Variables["filter"].(map[string]any); ok {
				if tm, ok := f["team"].(map[string]any); ok {
					if idm, ok := tm["id"].(map[string]any); ok {
						gotLabelFilterTeam, _ = idm["eq"].(string)
					}
				}
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issueLabels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "ListProjects"):
			if f, ok := req.Variables["filter"].(map[string]any); ok {
				if at, ok := f["accessibleTeams"].(map[string]any); ok {
					if some, ok := at["some"].(map[string]any); ok {
						if idm, ok := some["id"].(map[string]any); ok {
							gotProjectFilterTeam, _ = idm["eq"].(string)
						}
					}
				}
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"projects":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "ProjectSnap"):
			nodes := make([]map[string]string, 0, len(projTeams))
			for _, id := range projTeams {
				nodes = append(nodes, map[string]string{"id": id})
			}
			nb, _ := json.Marshal(nodes)
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"project":{"id":"` + projID + `","slugId":"p1","name":"Proj","description":"","content":"","teams":{"nodes":` + string(nb) + `,"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(req.Query, "projectUpdate"):
			inp := req.Variables["input"].(map[string]any)
			rawIDs := inp["teamIds"].([]any)
			projTeams = make([]string, 0, len(rawIDs))
			for _, v := range rawIDs {
				projTeams = append(projTeams, v.(string))
			}
			_, _ = w.Write([]byte(`{"data":{"projectUpdate":{"success":true,"project":{"id":"` + projID + `","slugId":"p1","name":"Proj"}}}}`))
		default:
			t.Fatalf("unexpected query: %s", req.Query)
		}
	})

	// Exact name and case-insensitive name resolve cleanly on all team-accepting commands.
	for _, args := range [][]string{
		{"team", "states", "Engineering", "--json"},
		{"team", "states", "engineering", "--json"},
		{"team", "states", "eng", "--json"},
	} {
		rc, out, errOut := runCLI("", args...)
		if rc != 0 || !strings.Contains(out, `"key":"ENG"`) {
			t.Fatalf("%v failed: rc=%d out=%s err=%s", args, rc, out, errOut)
		}
	}

	rc, out, errOut := runCLI("", "label", "list", "--team", "Engineering", "--json")
	if rc != 0 || gotLabelFilterTeam != engID {
		t.Fatalf("label list --team Engineering failed: rc=%d team=%q out=%s err=%s", rc, gotLabelFilterTeam, out, errOut)
	}

	rc, out, errOut = runCLI("", "project", "list", "--team", "Engineering", "--json")
	if rc != 0 || gotProjectFilterTeam != engID {
		t.Fatalf("project list --team Engineering failed: rc=%d team=%q out=%s err=%s", rc, gotProjectFilterTeam, out, errOut)
	}

	rc, out, errOut = runCLI("", "project", "update", projID, "--add-team", "Engineering", "--json")
	if rc != 0 || !slices.Contains(projTeams, engID) {
		t.Fatalf("project update --add-team Engineering failed: rc=%d teams=%v out=%s err=%s", rc, projTeams, out, errOut)
	}

	// Ambiguous team name fails with AmbiguousError (exit 3) listing candidates.
	rc, out, _ = runCLI("", "team", "states", "Platform", "--json")
	if rc != 3 {
		t.Fatalf("expected exit 3 for ambiguous team name, got rc=%d out=%s", rc, out)
	}
	if !strings.Contains(out, `"code":"AmbiguousError"`) || !strings.Contains(out, "PLAT1") || !strings.Contains(out, "PLAT2") || !strings.Contains(out, plat1ID) || !strings.Contains(out, plat2ID) {
		t.Fatalf("expected AmbiguousError listing both candidates, got %s", out)
	}

	// Unknown team name fails with NotFoundError (exit 3).
	rc, out, _ = runCLI("", "team", "states", "Nonexistent", "--json")
	if rc != 3 || !strings.Contains(out, `"code":"NotFoundError"`) {
		t.Fatalf("expected NotFoundError exit 3, got rc=%d out=%s", rc, out)
	}
}

func TestUserListAppFieldAssignableColumnAndWithTeamsText(t *testing.T) {
	var lastQuery string
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		lastQuery = req.Query
		withTeams := strings.Contains(req.Query, "teams(first: 50)")
		teamsAlex := ""
		teamsBot := ""
		if withTeams {
			teamsAlex = `,"teams":{"nodes":[{"id":"t1","key":"ENG","name":"Engineering"},{"id":"t2","key":"OPS","name":"Operations"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}`
			teamsBot = `,"teams":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}`
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"users":{"nodes":[` +
			`{"id":"u1","name":"Alex","displayName":"alex","email":"alex@example.com","active":true,"admin":true,"guest":false,"app":false,"isMe":true,"isAssignable":true,"disableReason":null,"lastSeen":"2026-01-01T00:00:00Z","url":"https://linear.app/k/profiles/alex","createdAt":"2025-01-01T00:00:00Z","updatedAt":"2025-01-01T00:00:00Z"` + teamsAlex + `},` +
			`{"id":"u2","name":"Linear Bot","displayName":"linear","email":"bot@example.com","active":true,"admin":false,"guest":false,"app":true,"isMe":false,"isAssignable":false,"disableReason":null,"lastSeen":null,"url":"https://linear.app/k/profiles/linear","createdAt":"2025-01-01T00:00:00Z","updatedAt":"2025-01-01T00:00:00Z"` + teamsBot + `}` +
			`],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
	})

	// JSON output selects and includes `app` alongside `isAssignable`.
	rc, out, errOut := runCLI("", "user", "list", "--json")
	if rc != 0 {
		t.Fatalf("user list --json failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
	if !strings.Contains(lastQuery, " app ") {
		t.Fatalf("expected ListUsers query to select app, got:\n%s", lastQuery)
	}
	var jsonOut struct {
		Nodes []struct {
			ID           string `json:"id"`
			App          *bool  `json:"app"`
			IsAssignable *bool  `json:"isAssignable"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(out), &jsonOut); err != nil || len(jsonOut.Nodes) != 2 {
		t.Fatalf("decode user list json: err=%v out=%s", err, out)
	}
	if jsonOut.Nodes[0].App == nil || *jsonOut.Nodes[0].App != false || jsonOut.Nodes[0].IsAssignable == nil || *jsonOut.Nodes[0].IsAssignable != true {
		t.Fatalf("unexpected first user flags: %+v", jsonOut.Nodes[0])
	}
	if jsonOut.Nodes[1].App == nil || *jsonOut.Nodes[1].App != true || jsonOut.Nodes[1].IsAssignable == nil || *jsonOut.Nodes[1].IsAssignable != false {
		t.Fatalf("unexpected second user flags: %+v", jsonOut.Nodes[1])
	}

	// Text mode without --include teams shows ASSIGNABLE column and yes/no values.
	rc, out, errOut = runCLI("", "user", "list")
	if rc != 0 {
		t.Fatalf("user list text failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
	if !strings.Contains(out, "ASSIGNABLE") || strings.Contains(out, "TEAMS") {
		t.Fatalf("unexpected headers without --include teams:\n%s", out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 3 || !strings.Contains(lines[1], "yes") || !strings.Contains(lines[2], "no") {
		t.Fatalf("expected assignable yes/no rows:\n%s", out)
	}

	// Text mode with --include teams shows ASSIGNABLE and TEAMS columns with team keys.
	rc, out, errOut = runCLI("", "user", "list", "--include", "teams")
	if rc != 0 {
		t.Fatalf("user list --include teams text failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
	if !strings.Contains(out, "ASSIGNABLE") || !strings.Contains(out, "TEAMS") || !strings.Contains(out, "ENG, OPS") {
		t.Fatalf("expected ASSIGNABLE and TEAMS column with 'ENG, OPS':\n%s", out)
	}
}
