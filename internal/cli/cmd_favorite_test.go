package cli

import (
	"net/http"
	"strings"
	"testing"
)

// TestFavoriteBatchTextUnknownExplainsStop asserts text-mode batch favorites
// say on stderr which target became unknown and that the rest were skipped,
// matching multi-ID `issue update`.
func TestFavoriteBatchTextUnknownExplainsStop(t *testing.T) {
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "favoriteCreate"):
			w.WriteHeader(500)
		case strings.Contains(req.Query, "favorites("):
			_, _ = w.Write([]byte(`{"data":{"favorites":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		default:
			_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", 0)))
		}
	})
	rc, out, errOut := runCLI("", "favorite", "add", "ENG-1", "ENG-2", "--type", "issue")
	if rc != 7 {
		t.Fatalf("rc=%d stdout=%s stderr=%s, want 7", rc, out, errOut)
	}
	if !strings.Contains(errOut, "ENG-1: unknown") || !strings.Contains(errOut, "stopping remaining 1 item(s)") {
		t.Fatalf("stderr must explain the unknown stop, got %q", errOut)
	}
}
