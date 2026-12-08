package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
)

// TestEmbeddedGraphQLQueriesValidateAgainstSchema enforces Defense #2: every
// Go GraphQL document must validate cleanly against graphql/schema.graphql.
func TestEmbeddedGraphQLQueriesValidateAgainstSchema(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "graphql", "schema.graphql")
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	schema, gErr := gqlparser.LoadSchema(&ast.Source{Name: "schema.graphql", Input: string(raw)})
	if gErr != nil {
		t.Fatalf("load schema: %v", gErr)
	}
	docs := map[string]string{
		"rateLimitQuery":      rateLimitQuery,
		"whoamiQuery":         whoamiQuery,
		"issueGetQuery":       issueGetQuery,
		"issueUpdateMutation": issueUpdateMutation,
		"lookupTeam":          `query LookupTeam($id: String!) { team(id: $id) { id key } }`,
		"teamStates":          `query TeamStates($id: String!, $after: String) { team(id: $id) { states(first: 100, after: $after) { nodes { id name } pageInfo { hasNextPage endCursor } } } }`,
		"lookupUser":          `query LookupUser($id: String!) { user(id: $id) { id } }`,
		"usersPage":           `query UsersPage($after: String) { users(first: 100, after: $after) { nodes { id name displayName email } pageInfo { hasNextPage endCursor } } }`,
		"lookupProject":       `query LookupProject($id: String!) { project(id: $id) { id } }`,
		"projectsPage":        `query ProjectsPage($after: String) { projects(first: 100, after: $after) { nodes { id slugId name } pageInfo { hasNextPage endCursor } } }`,
		"projectMilestones":   `query ProjectMilestones($id: String!, $after: String) { project(id: $id) { projectMilestones(first: 100, after: $after) { nodes { id name } pageInfo { hasNextPage endCursor } } } }`,
		"teamCycles":          `query TeamCycles($id: String!, $after: String) { team(id: $id) { cycles(first: 100, after: $after) { nodes { id number name isActive } pageInfo { hasNextPage endCursor } } } }`,
		"labelsPage":          `query LabelsPage($after: String) { issueLabels(first: 100, after: $after) { nodes { id name team { id } } pageInfo { hasNextPage endCursor } } }`,
	}
	for name, doc := range docs {
		if _, errs := gqlparser.LoadQuery(schema, doc); len(errs) > 0 {
			t.Errorf("document %s failed schema validation: %v", name, errs)
		}
	}
}

func TestIssueUpdateVariablesAndFinalNarrowRead(t *testing.T) {
	const issueUUID = "20000000-0000-4000-8000-000000000001"
	const teamUUID = "0c000000-0000-4000-8000-000000000001"
	const stateBacklog = "0d000000-0000-4000-8000-000000000001"
	const stateDone = "0d000000-0000-4000-8000-000000000005"

	// 1. Assert exact wire variables: resolved UUID, explicit null, empty string, no omitted keys.
	var capturedVars map[string]any
	var updated atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "mutation UpdateIssue") {
			capturedVars = body.Variables
			updated.Store(true)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + issueUUID + `","identifier":"ENG-1","title":"T","priority":0,"updatedAt":"2026-01-01T00:00:01Z"}}}}`))
			return
		}
		desc := `"old"`
		est := `5`
		if updated.Load() {
			desc = `""`
			est = `null`
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":{"id":"` + issueUUID + `","identifier":"ENG-1","title":"T","description":` + desc + `,"priority":0,"estimate":` + est + `,"updatedAt":"2026-01-01T00:00:00Z","team":{"id":"` + teamUUID + `","key":"ENG","name":"Eng"},"state":{"id":"` + stateBacklog + `","name":"Backlog","type":"backlog"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	}))
	defer srv.Close()

	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")
	var out, errBuf bytes.Buffer
	code := Run([]string{"issue", "update", "ENG-1", "--body", "", "--clear-estimate", "--unprotected", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if code != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if capturedVars["id"] != issueUUID {
		t.Fatalf("mutation id = %v, want resolved UUID %s", capturedVars["id"], issueUUID)
	}
	inp := capturedVars["input"].(map[string]any)
	if len(inp) != 2 {
		t.Fatalf("expected exactly 2 input keys, got %#v", inp)
	}
	if v, ok := inp["description"]; !ok || v != "" {
		t.Fatalf("description = %#v, want empty string", v)
	}
	if v, ok := inp["estimate"]; !ok || v != nil {
		t.Fatalf("estimate = %#v (present=%v), want explicit null", v, ok)
	}

	// 2. Concurrent edit during state lookup must be caught by final narrow read (exit 6, 0 mutations).
	var readCount, mutCount atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "mutation ") {
			mutCount.Add(1)
			w.WriteHeader(500)
			return
		}
		if strings.Contains(body.Query, "TeamStates") {
			_, _ = w.Write([]byte(`{"data":{"team":{"states":{"nodes":[{"id":"` + stateDone + `","name":"Done"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
			return
		}
		n := readCount.Add(1)
		title := "Initial"
		if n >= 2 {
			title = "EditedConcurrently"
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":{"id":"` + issueUUID + `","identifier":"ENG-1","title":"` + title + `","description":"x","priority":0,"updatedAt":"2026-01-01T00:00:00Z","team":{"id":"` + teamUUID + `","key":"ENG","name":"Eng"},"state":{"id":"` + stateBacklog + `","name":"Backlog","type":"backlog"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	}))
	defer srv2.Close()

	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv2.URL+"/graphql")
	out.Reset()
	errBuf.Reset()
	code = Run([]string{"issue", "update", "ENG-1", "--state", "Done", "--expect", "title=Initial", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if code != 6 {
		t.Fatalf("expected conflict exit 6, got %d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if mutCount.Load() != 0 {
		t.Fatalf("expected 0 mutations on drift, got %d", mutCount.Load())
	}
	if readCount.Load() != 2 {
		t.Fatalf("expected initial read + final narrow read = 2, got %d", readCount.Load())
	}
}
