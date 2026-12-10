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
	rc := Run([]string{"document", "update", docID, "--content", "same", "--project", projID, "--unprotected", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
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

func TestDocumentWorkspaceURLCheck(t *testing.T) {
	const docID = "50000000-0000-4000-8000-000000000001"
	const docSlug = "doc111111111"
	const initID = "40000000-0000-4000-8000-000000000001"
	const initSlug = "init11111111"

	var docQueries, muts atomic.Int32
	var gotDocLookupID string
	title := "Initial"
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "ActiveOrgURLKey"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"urlKey":"kadoraba"}}}`))
		case strings.Contains(req.Query, "documentUpdate"):
			muts.Add(1)
			inp := req.Variables["input"].(map[string]any)
			if v, ok := inp["title"].(string); ok {
				title = v
			}
			_, _ = w.Write([]byte(`{"data":{"documentUpdate":{"success":true,"document":{"id":"` + docID + `","slugId":"` + docSlug + `","title":"` + title + `"}}}}`))
		case strings.Contains(req.Query, "documentCreate"):
			muts.Add(1)
			w.WriteHeader(500)
		case strings.Contains(req.Query, "GetDocument"), strings.Contains(req.Query, "DocumentSnap"), strings.Contains(req.Query, "DocumentWeb"):
			docQueries.Add(1)
			gotDocLookupID, _ = req.Variables["id"].(string)
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Kadoraba","urlKey":"kadoraba"},"document":{"id":"` + docID + `","slugId":"` + docSlug + `","title":"` + title + `","content":"body","url":"https://linear.app/kadoraba/document/initial-` + docSlug + `"}}}`))
		case strings.Contains(req.Query, "InitiativeSnap"):
			docQueries.Add(1)
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Kadoraba","urlKey":"kadoraba"},"initiative":{"id":"` + initID + `","slugId":"` + initSlug + `","name":"Init"}}}`))
		default:
			t.Fatalf("unexpected query: %s", req.Query)
		}
	})

	crossDocURL := "https://linear.app/otherws/document/initial-" + docSlug
	for _, args := range [][]string{
		{"document", "get", crossDocURL, "--json"},
		{"document", "get", crossDocURL, "--web", "--json"},
		{"document", "update", crossDocURL, "--title", "Hijack", "--unprotected", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 6 || docQueries.Load() != 0 || muts.Load() != 0 {
			t.Fatalf("%v: expected exit 6 with 0 doc queries and 0 mutations, got rc=%d queries=%d muts=%d out=%s", args, rc, docQueries.Load(), muts.Load(), out)
		}
		if !strings.Contains(out, `"code":"ConflictError"`) {
			t.Fatalf("%v: expected ConflictError, got %s", args, out)
		}
	}

	// Cross-workspace initiative URL passed to document list/create is also rejected.
	crossInitURL := "https://linear.app/otherws/initiative/plan-" + initSlug
	for _, args := range [][]string{
		{"document", "list", "--initiative", crossInitURL, "--json"},
		{"document", "create", "--title", "Hijack", "--initiative", crossInitURL, "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 6 || docQueries.Load() != 0 || muts.Load() != 0 {
			t.Fatalf("%v: expected exit 6 with 0 entity queries and 0 mutations, got rc=%d queries=%d muts=%d out=%s", args, rc, docQueries.Load(), muts.Load(), out)
		}
	}

	// Same-workspace URL extracts slugId (and preserves full UUID when URL has UUID).
	sameDocURL := "https://linear.app/kadoraba/document/initial-" + docSlug
	rc, out, errOut := runCLI("", "document", "get", sameDocURL, "--json")
	if rc != 0 || gotDocLookupID != docSlug {
		t.Fatalf("same-workspace document get failed: rc=%d id=%q out=%s err=%s", rc, gotDocLookupID, out, errOut)
	}
	rc, out, errOut = runCLI("", "document", "get", "https://linear.app/kadoraba/document/"+docID, "--json")
	if rc != 0 || gotDocLookupID != docID {
		t.Fatalf("same-workspace document UUID URL failed: rc=%d id=%q out=%s err=%s", rc, gotDocLookupID, out, errOut)
	}
	rc, out, errOut = runCLI("", "document", "update", sameDocURL, "--title", "Updated", "--json")
	if rc != 0 || muts.Load() != 1 {
		t.Fatalf("same-workspace document update failed: rc=%d muts=%d out=%s err=%s", rc, muts.Load(), out, errOut)
	}
}

func TestDocumentCreateRequiresParentAndClearProjectRemoved(t *testing.T) {
	var reqs atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, _ gqlRequest) {
		reqs.Add(1)
		w.WriteHeader(500)
	})

	for _, args := range [][]string{
		{"document", "create", "--title", "Orphan", "--json"},
		{"document", "create", "--title", "Blank parent", "--project", "   ", "--json"},
		{"document", "create", "--title", "Two parents", "--project", "p1", "--issue", "ENG-1", "--json"},
		{"document", "update", "doc-1", "--clear-project", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || reqs.Load() != 0 {
			t.Fatalf("%v: expected offline exit 2 with 0 requests, got rc=%d reqs=%d out=%s", args, rc, reqs.Load(), out)
		}
		if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
			t.Fatalf("%v: unexpected error envelope: %s", args, out)
		}
	}
}

func TestDocumentUpdateEmptyTitleAndEmptyContentValidation(t *testing.T) {
	const docID = "50000000-0000-4000-8000-000000000001"
	var reqs, muts atomic.Int32
	curContent := "whole body"
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		reqs.Add(1)
		switch {
		case strings.Contains(req.Query, "documentUpdate"):
			muts.Add(1)
			inp := req.Variables["input"].(map[string]any)
			if v, ok := inp["content"].(string); ok {
				if strings.TrimSpace(v) == "" {
					curContent = ""
				} else {
					curContent = v
				}
			}
			_, _ = w.Write([]byte(`{"data":{"documentUpdate":{"success":true,"document":{"id":"` + docID + `","slugId":"d1","title":"Doc"}}}}`))
		case strings.Contains(req.Query, "DocumentCommentAnchors"):
			_, _ = w.Write([]byte(`{"data":{"document":{"comments":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		default:
			cb, _ := json.Marshal(curContent)
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"document":{"id":"` + docID + `","slugId":"d1","title":"Doc","content":` + string(cb) + `}}}`))
		}
	})

	emptyFile := writeTemp(t, "empty.md", "")
	for _, args := range [][]string{
		{"document", "update", docID, "--title", "", "--json"},
		{"document", "update", docID, "--title", "   \t ", "--json"},
		{"document", "update", docID, "--content", "", "--unprotected", "--json"},
		{"document", "update", docID, "--content-file", emptyFile, "--unprotected", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || reqs.Load() != 0 {
			t.Fatalf("%v: expected offline exit 2 with 0 requests, got rc=%d reqs=%d out=%s", args, rc, reqs.Load(), out)
		}
		if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
			t.Fatalf("%v: unexpected error envelope: %s", args, out)
		}
	}

	// --replace-old removing the entire content is rejected before any mutation.
	rc, out, _ := runCLI("", "document", "update", docID, "--replace-old", "whole body", "--replace-new", "", "--unprotected", "--json")
	if rc != 2 || muts.Load() != 0 {
		t.Fatalf("replace to empty: expected exit 2 with 0 mutations, got rc=%d muts=%d out=%s", rc, muts.Load(), out)
	}
	if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
		t.Fatalf("replace to empty: unexpected error envelope: %s", out)
	}

	// Whitespace-only content is accepted by Linear (normalizes to "") and succeeds.
	rc, out, errOut := runCLI("", "document", "update", docID, "--content", "   ", "--unprotected", "--json")
	if rc != 0 || muts.Load() != 1 {
		t.Fatalf("whitespace content: expected exit 0 with 1 mutation, got rc=%d muts=%d out=%s err=%s", rc, muts.Load(), out, errOut)
	}
}
