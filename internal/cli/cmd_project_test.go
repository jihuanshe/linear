package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestProjectIncrementalLabelsUseNativeMutations(t *testing.T) {
	const projID = "30000000-0000-4000-8000-000000000001"
	const lblOld = "32000000-0000-4000-8000-000000000001"
	const lblNew = "32000000-0000-4000-8000-000000000002"
	const lblQA = "32000000-0000-4000-8000-000000000003"

	labels := []string{lblOld}
	var usedProjectUpdate, usedAdd, usedRemove atomic.Int32
	var snapReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "projectAddLabel"):
			usedAdd.Add(1)
			// Simulate concurrent collaborator adding `qa` right before our incremental mutation.
			if !slices.Contains(labels, lblQA) {
				labels = append(labels, lblQA)
			}
			lid := body.Variables["labelId"].(string)
			if !slices.Contains(labels, lid) {
				labels = append(labels, lid)
			}
			// Observed on real Linear API: projectAddLabel returns {success: true, project: null}.
			_, _ = w.Write([]byte(`{"data":{"projectAddLabel":{"success":true,"project":null}}}`))
		case strings.Contains(body.Query, "projectRemoveLabel"):
			usedRemove.Add(1)
			lid := body.Variables["labelId"].(string)
			labels = slices.DeleteFunc(labels, func(x string) bool { return x == lid })
			// Observed on real Linear API: projectRemoveLabel returns {success: true, project: null}.
			_, _ = w.Write([]byte(`{"data":{"projectRemoveLabel":{"success":true,"project":null}}}`))
		case strings.Contains(body.Query, "projectUpdate"):
			usedProjectUpdate.Add(1)
			w.WriteHeader(500)
		default:
			snapReads.Add(1)
			nodes := make([]map[string]string, 0, len(labels))
			for _, id := range labels {
				nodes = append(nodes, map[string]string{"id": id})
			}
			nb, _ := json.Marshal(nodes)
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"project":{"id":"` + projID + `","slugId":"p1","name":"P","description":"","content":"","labels":{"nodes":` + string(nb) + `,"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"project", "update", projID, "--add-label", lblNew, "--remove-label", lblOld, "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("project incremental labels rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
	if usedProjectUpdate.Load() != 0 || usedAdd.Load() != 1 || usedRemove.Load() != 1 {
		t.Fatalf("mutations: update=%d add=%d remove=%d", usedProjectUpdate.Load(), usedAdd.Load(), usedRemove.Load())
	}
	if !slices.Contains(labels, lblQA) || !slices.Contains(labels, lblNew) || slices.Contains(labels, lblOld) {
		t.Fatalf("concurrent label qa lost or delta wrong: %v", labels)
	}
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			ID     string `json:"id"`
			SlugID string `json:"slugId"`
			Name   string `json:"name"`
		} `json:"data"`
		Verification struct {
			Status string `json:"status"`
		} `json:"verification"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode receipt: %v\n%s", err, out.String())
	}
	if !env.OK || env.Data.ID != projID || env.Data.Name != "P" || env.Verification.Status != "verified" {
		t.Fatalf("unexpected receipt: %+v", env)
	}
}

func TestProjectIncrementalLabelReadBackFailureExits8(t *testing.T) {
	const projID = "30000000-0000-4000-8000-000000000001"
	const lblNew = "32000000-0000-4000-8000-000000000002"

	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "projectAddLabel"):
			// Returns success: true, project: null, but does not actually persist the label.
			_, _ = w.Write([]byte(`{"data":{"projectAddLabel":{"success":true,"project":null}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"project":{"id":"` + projID + `","slugId":"p1","name":"P","description":"","content":"","labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	})

	rc, out, _ := runCLI("", "project", "update", projID, "--add-label", lblNew, "--json")
	if rc != 8 {
		t.Fatalf("expected VerificationError exit 8 when label missing on read-back, got rc=%d out=%s", rc, out)
	}
	if !strings.Contains(out, `"code":"VerificationError"`) || !strings.Contains(out, `"effect":"applied"`) {
		t.Fatalf("unexpected error envelope: %s", out)
	}
}

func TestProjectUpdateDateValidation(t *testing.T) {
	const projID = "30000000-0000-4000-8000-000000000001"
	var reqs atomic.Int32
	var gotStart, gotTarget string
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		reqs.Add(1)
		switch {
		case strings.Contains(req.Query, "projectUpdate"):
			inp := req.Variables["input"].(map[string]any)
			gotStart, _ = inp["startDate"].(string)
			gotTarget, _ = inp["targetDate"].(string)
			_, _ = w.Write([]byte(`{"data":{"projectUpdate":{"success":true,"project":{"id":"` + projID + `","slugId":"p1","name":"P","startDate":"` + gotStart + `","targetDate":"` + gotTarget + `"}}}}`))
		default:
			sd, td := "null", "null"
			if gotStart != "" {
				sd = `"` + gotStart + `"`
			}
			if gotTarget != "" {
				td = `"` + gotTarget + `"`
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"project":{"id":"` + projID + `","slugId":"p1","name":"P","description":"","content":"","startDate":` + sd + `,"targetDate":` + td + `}}}`))
		}
	})

	for _, tc := range []struct {
		flag string
		val  string
	}{
		{"--start-date", "2026-02-30"},
		{"--start-date", "not-a-date"},
		{"--start-date", "2026-2-5"},
		{"--target-date", "2026-02-30"},
		{"--target-date", "2026-02-29"},
		{"--target-date", "not-a-date"},
	} {
		rc, out, _ := runCLI("", "project", "update", projID, tc.flag, tc.val, "--json")
		if rc != 2 || reqs.Load() != 0 {
			t.Fatalf("%s %q: expected offline exit 2 with 0 requests, got rc=%d reqs=%d out=%s", tc.flag, tc.val, rc, reqs.Load(), out)
		}
		if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
			t.Fatalf("%s %q: unexpected error envelope: %s", tc.flag, tc.val, out)
		}
	}

	rc, out, errOut := runCLI("", "project", "update", projID, "--start-date", "2024-02-29", "--target-date", "2026-03-15", "--json")
	if rc != 0 {
		t.Fatalf("valid dates failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
	if gotStart != "2024-02-29" || gotTarget != "2026-03-15" {
		t.Fatalf("unexpected written dates: start=%q target=%q", gotStart, gotTarget)
	}
}

func TestProjectUpdateEmptyNameAndEmptyContentValidation(t *testing.T) {
	const projID = "30000000-0000-4000-8000-000000000001"
	var reqs, muts atomic.Int32
	curDesc := "short summary"
	curContent := "whole content"
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		reqs.Add(1)
		switch {
		case strings.Contains(req.Query, "projectUpdate"):
			muts.Add(1)
			inp := req.Variables["input"].(map[string]any)
			if v, ok := inp["description"].(string); ok {
				curDesc = v
			}
			if v, ok := inp["content"].(string); ok {
				curContent = v
			}
			db, _ := json.Marshal(curDesc)
			_, _ = w.Write([]byte(`{"data":{"projectUpdate":{"success":true,"project":{"id":"` + projID + `","slugId":"p1","name":"P","description":` + string(db) + `}}}}`))
		default:
			db, _ := json.Marshal(curDesc)
			cb, _ := json.Marshal(curContent)
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"project":{"id":"` + projID + `","slugId":"p1","name":"P","description":` + string(db) + `,"content":` + string(cb) + `}}}`))
		}
	})

	emptyFile := writeTemp(t, "empty.md", "")
	for _, args := range [][]string{
		{"project", "update", projID, "--name", "", "--json"},
		{"project", "update", projID, "--name", "   ", "--json"},
		{"project", "update", projID, "--content", "", "--unprotected", "--json"},
		{"project", "update", projID, "--content-file", emptyFile, "--unprotected", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || reqs.Load() != 0 {
			t.Fatalf("%v: expected offline exit 2 with 0 requests, got rc=%d reqs=%d out=%s", args, rc, reqs.Load(), out)
		}
		if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
			t.Fatalf("%v: unexpected error envelope: %s", args, out)
		}
	}

	// --replace-old removing all content fails before any mutation.
	rc, out, _ := runCLI("", "project", "update", projID, "--replace-old", "whole content", "--replace-new", "", "--unprotected", "--json")
	if rc != 2 || muts.Load() != 0 {
		t.Fatalf("replace to empty: expected exit 2 with 0 mutations, got rc=%d muts=%d out=%s", rc, muts.Load(), out)
	}
	if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
		t.Fatalf("replace to empty: unexpected error envelope: %s", out)
	}

	// Clearing --description to "" works on Linear and must remain allowed.
	rc, out, errOut := runCLI("", "project", "update", projID, "--description", "", "--unprotected", "--json")
	if rc != 0 || muts.Load() != 1 || curDesc != "" {
		t.Fatalf("clear description: expected exit 0 with 1 mutation and empty desc, got rc=%d muts=%d desc=%q out=%s err=%s", rc, muts.Load(), curDesc, out, errOut)
	}
}

func TestProjectUpdateAddRemoveOverlapAndLabelHint(t *testing.T) {
	const projID = "30000000-0000-4000-8000-000000000001"
	const teamEngID = "0c000000-0000-4000-8000-000000000001"
	const lblPlatID = "32000000-0000-4000-8000-000000000001"
	var reqs, muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		reqs.Add(1)
		switch {
		case strings.Contains(req.Query, "mutation "):
			muts.Add(1)
			w.WriteHeader(500)
		case strings.Contains(req.Query, "LookupTeam"):
			id, _ := req.Variables["id"].(string)
			if id == teamEngID || strings.EqualFold(id, "ENG") {
				_, _ = w.Write([]byte(`{"data":{"team":{"id":"` + teamEngID + `","key":"ENG"}}}`))
			} else {
				_, _ = w.Write([]byte(`{"data":{"team":null}}`))
			}
		case strings.Contains(req.Query, "TeamsPage"):
			_, _ = w.Write([]byte(`{"data":{"teams":{"nodes":[{"id":"` + teamEngID + `","key":"ENG","name":"Engineering"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "ProjectLabels"):
			_, _ = w.Write([]byte(`{"data":{"projectLabels":{"nodes":[{"id":"` + lblPlatID + `","name":"Platform"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"project":{"id":"` + projID + `","slugId":"p1","name":"P","description":"","content":"","teams":{"nodes":[{"id":"` + teamEngID + `"}],"pageInfo":{"hasNextPage":false,"endCursor":null}},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	})

	// Offline raw case-insensitive trimmed overlap checks (0 requests).
	for _, args := range [][]string{
		{"project", "update", projID, "--add-label", "Platform", "--remove-label", "platform", "--json"},
		{"project", "update", projID, "--add-label", " Platform ", "--remove-label", "Platform", "--json"},
		{"project", "update", projID, "--add-team", "ENG", "--remove-team", " eng ", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || reqs.Load() != 0 {
			t.Fatalf("%v: expected offline exit 2 with 0 requests, got rc=%d reqs=%d out=%s", args, rc, reqs.Load(), out)
		}
		if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
			t.Fatalf("%v: unexpected error envelope: %s", args, out)
		}
	}

	// Post-resolution UUID overlap checks (0 mutations).
	for _, args := range [][]string{
		{"project", "update", projID, "--add-label", "Platform", "--remove-label", lblPlatID, "--json"},
		{"project", "update", projID, "--add-team", "ENG", "--remove-team", teamEngID, "--json"},
		{"project", "update", projID, "--add-team", "ENG", "--remove-team", "Engineering", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || muts.Load() != 0 {
			t.Fatalf("%v: expected exit 2 with 0 mutations, got rc=%d muts=%d out=%s", args, rc, muts.Load(), out)
		}
		if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
			t.Fatalf("%v: unexpected error envelope: %s", args, out)
		}
	}

	// Project label not-found error explains project labels are separate from issue labels.
	rc, out, _ := runCLI("", "project", "update", projID, "--add-label", "Missing", "--json")
	if rc != 3 || muts.Load() != 0 {
		t.Fatalf("missing label: expected exit 3 with 0 mutations, got rc=%d muts=%d out=%s", rc, muts.Load(), out)
	}
	if !strings.Contains(out, "issue labels") {
		t.Fatalf("missing label: expected hint mentioning issue labels, got %s", out)
	}
}

func TestProjectUpdateDateRangeAndLastTeamValidation(t *testing.T) {
	const projID = "30000000-0000-4000-8000-000000000001"
	const teamEngID = "0c000000-0000-4000-8000-000000000001"
	const teamOpsID = "0c000000-0000-4000-8000-000000000002"

	var reqs, muts atomic.Int32
	curStart := "2026-06-01"
	curTarget := "2026-07-01"
	curTeams := []string{teamEngID}

	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		reqs.Add(1)
		switch {
		case strings.Contains(req.Query, "projectUpdate"):
			muts.Add(1)
			inp := req.Variables["input"].(map[string]any)
			if v, ok := inp["startDate"]; ok {
				if v == nil {
					curStart = ""
				} else {
					curStart = v.(string)
				}
			}
			if v, ok := inp["targetDate"]; ok {
				if v == nil {
					curTarget = ""
				} else {
					curTarget = v.(string)
				}
			}
			if v, ok := inp["teamIds"]; ok {
				raw := v.([]any)
				curTeams = make([]string, 0, len(raw))
				for _, item := range raw {
					curTeams = append(curTeams, item.(string))
				}
			}
			_, _ = w.Write([]byte(`{"data":{"projectUpdate":{"success":true,"project":{"id":"` + projID + `","slugId":"p1","name":"P"}}}}`))
		case strings.Contains(req.Query, "LookupTeam"):
			id, _ := req.Variables["id"].(string)
			switch {
			case id == teamEngID || strings.EqualFold(id, "ENG"):
				_, _ = w.Write([]byte(`{"data":{"team":{"id":"` + teamEngID + `","key":"ENG"}}}`))
			case id == teamOpsID || strings.EqualFold(id, "OPS"):
				_, _ = w.Write([]byte(`{"data":{"team":{"id":"` + teamOpsID + `","key":"OPS"}}}`))
			default:
				_, _ = w.Write([]byte(`{"data":{"team":null}}`))
			}
		default:
			sd, td := "null", "null"
			if curStart != "" {
				sd = `"` + curStart + `"`
			}
			if curTarget != "" {
				td = `"` + curTarget + `"`
			}
			nodes := make([]map[string]string, 0, len(curTeams))
			for _, id := range curTeams {
				nodes = append(nodes, map[string]string{"id": id})
			}
			tb, _ := json.Marshal(nodes)
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"project":{"id":"` + projID + `","slugId":"p1","name":"P","description":"","content":"","startDate":` + sd + `,"targetDate":` + td + `,"teams":{"nodes":` + string(tb) + `,"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	})

	// Offline date range & empty --team checks (0 requests).
	for _, args := range [][]string{
		{"project", "update", projID, "--start-date", "2026-06-02", "--target-date", "2026-06-01", "--json"},
		{"project", "update", projID, "--team", "", "--unprotected", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || reqs.Load() != 0 {
			t.Fatalf("%v: expected offline exit 2 with 0 requests, got rc=%d reqs=%d out=%s", args, rc, reqs.Load(), out)
		}
		if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
			t.Fatalf("%v: unexpected error envelope: %s", args, out)
		}
	}

	// Against snapshot: --target-date before existing startDate (2026-06-01) fails with 0 mutations.
	rc, out, _ := runCLI("", "project", "update", projID, "--target-date", "2026-05-31", "--json")
	if rc != 2 || muts.Load() != 0 || !strings.Contains(out, `"code":"ValidationError"`) {
		t.Fatalf("target before snap start: rc=%d muts=%d out=%s", rc, muts.Load(), out)
	}
	// Against snapshot: --start-date after existing targetDate (2026-07-01) fails with 0 mutations.
	rc, out, _ = runCLI("", "project", "update", projID, "--start-date", "2026-07-02", "--json")
	if rc != 2 || muts.Load() != 0 || !strings.Contains(out, `"code":"ValidationError"`) {
		t.Fatalf("start after snap target: rc=%d muts=%d out=%s", rc, muts.Load(), out)
	}
	// Removing the last team fails (even with --unprotected) with 0 mutations.
	for _, args := range [][]string{
		{"project", "update", projID, "--remove-team", "ENG", "--json"},
		{"project", "update", projID, "--remove-team", "ENG", "--unprotected", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || muts.Load() != 0 || !strings.Contains(out, "A project must belong to at least one team.") {
			t.Fatalf("%v: expected exit 2 last-team error with 0 mutations, got rc=%d muts=%d out=%s", args, rc, muts.Load(), out)
		}
	}

	// Positive controls: equal dates, clearing conflicting date, and swapping teams succeed.
	rc, out, errOut := runCLI("", "project", "update", projID, "--start-date", "2026-06-15", "--target-date", "2026-06-15", "--json")
	if rc != 0 {
		t.Fatalf("equal dates failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "project", "update", projID, "--target-date", "2026-05-01", "--clear-start-date", "--json")
	if rc != 0 {
		t.Fatalf("target with clear-start-date failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "project", "update", projID, "--start-date", "2026-08-01", "--clear-target-date", "--json")
	if rc != 0 {
		t.Fatalf("start with clear-target-date failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "project", "update", projID, "--remove-team", "ENG", "--add-team", "OPS", "--json")
	if rc != 0 || !slices.Equal(curTeams, []string{teamOpsID}) {
		t.Fatalf("swap last team failed: rc=%d teams=%v out=%s err=%s", rc, curTeams, out, errOut)
	}
}
