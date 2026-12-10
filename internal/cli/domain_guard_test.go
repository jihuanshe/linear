package cli

import (
	"net/http"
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
