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
			_, _ = w.Write([]byte(`{"data":{"projectAddLabel":{"success":true,"project":{"id":"` + projID + `","slugId":"p1","name":"P"}}}}`))
		case strings.Contains(body.Query, "projectRemoveLabel"):
			usedRemove.Add(1)
			lid := body.Variables["labelId"].(string)
			labels = slices.DeleteFunc(labels, func(x string) bool { return x == lid })
			_, _ = w.Write([]byte(`{"data":{"projectRemoveLabel":{"success":true,"project":{"id":"` + projID + `","slugId":"p1","name":"P"}}}}`))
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
}
