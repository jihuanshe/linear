package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// serveContentDomains answers Project/Initiative/Document snapshots whose
// `content` is "hello world" and counts mutations (answered with HTTP 500).
func serveContentDomains(t *testing.T) *atomic.Int32 {
	t.Helper()
	var muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "mutation ") {
			muts.Add(1)
			w.WriteHeader(500)
			return
		}
		switch {
		case strings.Contains(req.Query, "ProjectSnap"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"project":{"id":"id1","slugId":"p1","name":"P","description":"","content":"hello world"}}}`))
		case strings.Contains(req.Query, "InitiativeSnap"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"initiative":{"id":"id1","slugId":"i1","name":"I","status":"Active","description":"","content":"hello world"}}}`))
		case strings.Contains(req.Query, "DocumentCommentAnchors"):
			_, _ = w.Write([]byte(`{"data":{"document":{"comments":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"document":{"id":"id1","slugId":"d1","title":"D","content":"hello world"}}}`))
		}
	})
	return &muts
}

func TestEditHonorsExplicitIfMatchAndBaseFile(t *testing.T) {
	muts := serveContentDomains(t)
	useEditor(t, "edited content")
	staleBase := writeTemp(t, "base.json", `{"data":{"id":"id1","content":"older content"},"meta":{"organization":{"id":"org1"}}}`)

	for _, domain := range []string{"project", "initiative", "document"} {
		for _, guard := range [][]string{{"--if-match", "content=v2:stale"}, {"--base-file", staleBase}} {
			args := append([]string{domain, "update", "id1", "--edit"}, guard...)
			rc, out, errOut := runCLI("", args...)
			if rc != 6 {
				t.Errorf("%s --edit %s with stale basis: rc=%d, want 6; stdout=%s stderr=%s", domain, guard[0], rc, out, errOut)
			}
		}
	}
	if muts.Load() != 0 {
		t.Fatalf("expected 0 mutations, got %d", muts.Load())
	}
}

// TestSubConnectionNullContinuationFails pins "no silent truncation": when a
// continuation page's root object comes back null, the read must fail instead
// of returning the first page with hasNextPage still true.
func TestSubConnectionNullContinuationFails(t *testing.T) {
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "query Cont") {
			_, _ = w.Write([]byte(`{"data":{"initiative":null}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"initiative":{"id":"init-1","slugId":"i1","name":"Init","status":"Active","projects":{"nodes":[{"id":"p1","slugId":"ps1","name":"P1","url":"u1","status":{"id":"s1","name":"Active","type":"started"}}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}}`))
	})
	rc, out, _ := runCLI("", "initiative", "get", "init-1", "--include", "projects", "--json")
	if rc != 1 || !strings.Contains(out, `"GraphQLError"`) {
		t.Fatalf("null continuation root: rc=%d stdout=%s, want GraphQLError exit 1", rc, out)
	}
}

func TestReplaceOldHonorsExplicitIfMatchAcrossDomains(t *testing.T) {
	var muts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "mutation ") {
			muts.Add(1)
			w.WriteHeader(500)
			return
		}
		switch {
		case strings.Contains(body.Query, "ProjectSnap"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"project":{"id":"p1","slugId":"p1","name":"P","description":"","content":"hello world appended"}}}`))
		case strings.Contains(body.Query, "InitiativeSnap"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"initiative":{"id":"i1","slugId":"i1","name":"I","status":"Active","description":"","content":"hello world appended"}}}`))
		case strings.Contains(body.Query, "DocumentCommentAnchors"):
			_, _ = w.Write([]byte(`{"data":{"document":{"comments":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"document":{"id":"d1","slugId":"d1","title":"D","content":"hello world appended"}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	for _, domain := range []string{"project", "initiative", "document"} {
		var out, errBuf bytes.Buffer
		rc := Run([]string{domain, "update", "id1", "--replace-old", "hello", "--replace-new", "HI", "--if-match", "content=v2:stale", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != 6 {
			t.Errorf("%s --replace-old with stale --if-match: rc=%d, want 6; stdout=%s", domain, rc, out.String())
		}
	}
	if muts.Load() != 0 {
		t.Fatalf("expected 0 mutations, got %d", muts.Load())
	}
}
