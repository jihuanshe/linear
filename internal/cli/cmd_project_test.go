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
