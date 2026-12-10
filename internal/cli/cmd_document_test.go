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
)

func TestDocumentAnchorGuardRunsAfterFinalNarrowRead(t *testing.T) {
	const docID = "50000000-0000-4000-8000-000000000001"
	const projID = "30000000-0000-4000-8000-000000000001"
	var reads, muts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "documentUpdate"):
			muts.Add(1)
			w.WriteHeader(500)
		case strings.Contains(body.Query, "DocumentCommentAnchors"):
			_, _ = w.Write([]byte(`{"data":{"document":{"comments":{"nodes":[{"id":"c1","quotedText":"concurrent text","archivedAt":null,"resolvedAt":null}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(body.Query, "LookupProject"):
			_, _ = w.Write([]byte(`{"data":{"project":{"id":"` + projID + `"}}}`))
		default:
			n := reads.Add(1)
			content := "same"
			if n >= 2 {
				content = "changed concurrently with anchor"
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"document":{"id":"` + docID + `","slugId":"d1","title":"Doc","content":"` + content + `"}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"document", "update", docID, "--body", "same", "--project", projID, "--unprotected", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 6 || muts.Load() != 0 {
		t.Fatalf("expected conflict exit 6 with 0 mutations, got rc=%d muts=%d stdout=%s", rc, muts.Load(), out.String())
	}
}

func TestDocumentUpdateBareExpectFieldProjectAndProjectListTeams(t *testing.T) {
	baseFile := filepath.Join(t.TempDir(), "doc-base.json")
	if err := os.WriteFile(baseFile, []byte(`{"meta":{"organization":{"id":"org1"}},"data":{"id":"doc-1","title":"Old","content":"body","project":{"id":"proj-old","name":"Old"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var muts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "mutation "):
			muts.Add(1)
			_, _ = w.Write([]byte(`{"data":{"documentUpdate":{"success":true}}}`))
		case strings.Contains(body.Query, "ListProjects"):
			if !strings.Contains(body.Query, "teams(first: 20)") {
				t.Fatalf("project list query missing teams selection: %s", body.Query)
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"projects":{"nodes":[{"id":"p1","slugId":"s1","name":"Alpha","url":"https://linear.app/kadoraba/project/s1","teams":{"nodes":[{"id":"t1","key":"ENG","name":"Eng"}],"pageInfo":{"hasNextPage":true,"endCursor":"t-c1"}}}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(body.Query, "query Cont"):
			_, _ = w.Write([]byte(`{"data":{"project":{"teams":{"nodes":[{"id":"t21","key":"OPS","name":"Ops"}],"pageInfo":{"hasNextPage":false,"endCursor":"t-c2"}}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"document":{"id":"doc-1","slugId":"d1","title":"Old","content":"body","project":{"id":"proj-new","name":"New"}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	// Bare --expect-field without --base-file fails offline with exit 2.
	if rc := Run([]string{"document", "update", "doc-1", "--title", "New", "--expect-field", "project", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 {
		t.Fatalf("expected rc=2 without --base-file, got %d out=%s", rc, out.String())
	}
	// Bare --expect-field with drifted project fails with exit 6 and 0 mutations.
	out.Reset()
	if rc := Run([]string{"document", "update", "doc-1", "--title", "New", "--base-file", baseFile, "--expect-field", "project", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 6 || muts.Load() != 0 {
		t.Fatalf("expected rc=6 and 0 muts on drifted project, got rc=%d muts=%d out=%s", rc, muts.Load(), out.String())
	}
	// project list reads every teams page instead of truncating at the first one.
	out.Reset()
	if rc := Run([]string{"project", "list", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 0 || !strings.Contains(out.String(), `"key":"ENG"`) || !strings.Contains(out.String(), `"key":"OPS"`) || !strings.Contains(out.String(), `"endCursor":"t-c2"`) {
		t.Fatalf("expected project list teams ENG and OPS with final pageInfo, got rc=%d out=%s", rc, out.String())
	}
}
