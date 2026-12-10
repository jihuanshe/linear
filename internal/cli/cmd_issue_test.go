package cli

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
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

// TestIssueBatchUpdateSharesOneOAuthToken asserts a multi-ID update exchanges
// one client_credentials token for the whole batch and revokes it once.
func TestIssueBatchUpdateSharesOneOAuthToken(t *testing.T) {
	var issued, revoked atomic.Int32
	var mu sync.Mutex
	priority := map[string]int{"ENG-1": 0, "ENG-2": 0}
	uuidOf := map[string]string{"ENG-1": "20000000-0000-4000-8000-000000000001", "ENG-2": "20000000-0000-4000-8000-000000000002"}
	keyOf := func(id string) string {
		for k, u := range uuidOf {
			if id == u || id == k {
				return k
			}
		}
		return id
	}
	serveLinear(t, func(w http.ResponseWriter, r *http.Request, req gqlRequest) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/oauth/token":
			issued.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"tok` + strconv.Itoa(int(issued.Load())) + `","token_type":"Bearer","expires_in":3600}`))
		case r.URL.Path == "/oauth/revoke":
			revoked.Add(1)
			_, _ = w.Write([]byte(`{"success":true}`))
		case strings.Contains(req.Query, "mutation UpdateIssue"):
			k := keyOf(req.Variables["id"].(string))
			priority[k] = int(req.Variables["input"].(map[string]any)["priority"].(float64))
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + uuidOf[k] + `","identifier":"` + k + `","title":"T","priority":` + strconv.Itoa(priority[k]) + `,"updatedAt":"2026-01-01T00:00:01Z"}}}}`))
		default:
			k := keyOf(req.Variables["id"].(string))
			_, _ = w.Write([]byte(issueSnapJSON(uuidOf[k], k, "d", priority[k])))
		}
	})
	t.Setenv("LINEAR_API_KEY", "")
	_ = os.Unsetenv("LINEAR_API_KEY")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LINEAR_KEYRING_BACKEND", "disabled")
	t.Setenv("LINEAR_CLIENT_ID", "cid")
	t.Setenv("LINEAR_CLIENT_SECRET", "csec")
	t.Setenv("LINEAR_CLIENT_SCOPE", "read,write")

	rc, out, errOut := runCLI("", "issue", "update", "ENG-1", "ENG-2", "--priority", "1", "--jsonl")
	if rc != 0 {
		t.Fatalf("batch update rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	if got := strings.Count(out, `"status":"completed"`); got != 2 {
		t.Fatalf("expected 2 completed receipts, got %d: %s", got, out)
	}
	if issued.Load() != 1 || revoked.Load() != 1 {
		t.Fatalf("expected 1 token exchange and 1 revocation for the batch, got issued=%d revoked=%d", issued.Load(), revoked.Load())
	}
}

// TestExpectComparesIDsAndEmptyForNull pins the unified --expect contract:
// references compare by ID, a missing reference is "", and --expect-field
// only takes a field name checked against --base-file.
func TestExpectComparesIDsAndEmptyForNull(t *testing.T) {
	const stateID = "0d000000-0000-4000-8000-000000000001"
	var muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "mutation ") {
			muts.Add(1)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"New","priority":0,"updatedAt":"x"}}}}`))
			return
		}
		title := "T"
		if muts.Load() > 0 {
			title = "New"
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"` + title + `","priority":0,"updatedAt":"x","assignee":null,"state":{"id":"` + stateID + `","name":"Backlog","type":"backlog"},"team":{"id":"0c000000-0000-4000-8000-000000000001","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	})

	for _, tc := range []struct {
		args []string
		rc   int
	}{
		{[]string{"--expect", "state=Backlog"}, 6},
		{[]string{"--expect", "team=ENG"}, 6},
		{[]string{"--expect", "assignee=null"}, 6},
		{[]string{"--expect-field", "state=" + stateID}, 2},
		{[]string{"--expect", "state=" + stateID, "--expect", "assignee="}, 0},
	} {
		muts.Store(0)
		args := append([]string{"issue", "update", "ENG-1", "--title", "New", "--json"}, tc.args...)
		if rc, out, _ := runCLI("", args...); rc != tc.rc {
			t.Errorf("%v: rc=%d, want %d; stdout=%s", tc.args, rc, tc.rc, out)
		}
	}
}
