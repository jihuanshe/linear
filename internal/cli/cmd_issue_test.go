package cli

import (
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const testIssueUUID = "20000000-0000-4000-8000-000000000001"

func issueSnapJSON(id, identifier, description string, priority int) string {
	return `{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":{"id":"` + id + `","identifier":"` + identifier + `","title":"T","description":"` + description + `","priority":` + strconv.Itoa(priority) + `,"updatedAt":"2026-01-01T00:00:00Z","team":{"id":"0c000000-0000-4000-8000-000000000001","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`
}

func TestIssueReplaceOldChecksDescriptionAgainstBaseFile(t *testing.T) {
	var muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "mutation ") {
			muts.Add(1)
			w.WriteHeader(500)
			return
		}
		_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "hello world", 0)))
	})
	base := writeTemp(t, "base.json", `{"data":{"id":"`+testIssueUUID+`","description":"stale basis hello"},"meta":{"organization":{"id":"org1"}}}`)

	rc, out, _ := runCLI("", "issue", "update", "ENG-1", "--replace-old", "hello", "--replace-new", "HI", "--base-file", base, "--json")
	if rc != 6 || muts.Load() != 0 {
		t.Fatalf("stale base description with --replace-old: rc=%d muts=%d stdout=%s, want 6 and 0 mutations", rc, muts.Load(), out)
	}
	if !strings.Contains(out, `"ConflictError"`) || !strings.Contains(out, `"description"`) {
		t.Fatalf("expected ConflictError on description, got %s", out)
	}
}
