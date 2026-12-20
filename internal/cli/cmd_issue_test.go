package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
	useTempConfig(t)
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

// lockedWriter lets a fake server read what the CLI has written so far.
type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// TestIssueBatchUpdateWritesEachReceiptBeforeNextMutation asserts a reader of
// --jsonl sees the first receipt before the second ID is dispatched, so an
// interrupted batch never hides a completed write.
func TestIssueBatchUpdateWritesEachReceiptBeforeNextMutation(t *testing.T) {
	var mu sync.Mutex
	var out bytes.Buffer
	mutations, linesAtSecond := 0, -1
	priority := map[string]int{}
	identifier := map[string]string{"20000000-0000-4000-8000-000000000001": "ENG-1", "20000000-0000-4000-8000-000000000002": "ENG-2"}
	uuidOf := map[string]string{"ENG-1": "20000000-0000-4000-8000-000000000001", "ENG-2": "20000000-0000-4000-8000-000000000002"}
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		id := req.Variables["id"].(string)
		k, ok := identifier[id]
		if !ok {
			k = id
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(req.Query, "mutation ") {
			mutations++
			if mutations == 2 {
				linesAtSecond = strings.Count(out.String(), "\n")
			}
			priority[k] = int(req.Variables["input"].(map[string]any)["priority"].(float64))
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + uuidOf[k] + `","identifier":"` + k + `","title":"T","priority":` + strconv.Itoa(priority[k]) + `,"updatedAt":"2026-01-01T00:00:01Z"}}}}`))
			return
		}
		_, _ = w.Write([]byte(issueSnapJSON(uuidOf[k], k, "d", priority[k])))
	})

	var errBuf bytes.Buffer
	rc := Run([]string{"issue", "update", "ENG-1", "ENG-2", "--priority", "1", "--jsonl"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), lockedWriter{&mu, &out}, &errBuf, false)
	if rc != 0 || mutations != 2 {
		t.Fatalf("rc=%d mutations=%d stdout=%s stderr=%s", rc, mutations, out.String(), errBuf.String())
	}
	if linesAtSecond != 1 {
		t.Fatalf("receipts written before the second mutation = %d, want 1; stdout=%s", linesAtSecond, out.String())
	}
}

func TestIssueBatchStopsWhenReceiptCannotBeDelivered(t *testing.T) {
	const applied = `{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","priority":1}}}}`
	for _, tc := range []struct {
		name, first, reply string
		buffered           bool
		wantExit           int
		wantWrites         int32
	}{
		{"failed row", "ENG-404", applied, false, 3, 0},
		{"flush after write", "ENG-1", applied, true, 8, 1},
		{"unconfirmed write", "ENG-1", `{"data":{"issueUpdate":{"success":false}}}`, false, 7, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes, next atomic.Int32
			serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
				switch {
				case req.Variables["id"] == "ENG-404":
					_, _ = io.WriteString(w, `{"data":{"issue":null}}`)
				case req.Variables["id"] == "ENG-2":
					next.Add(1)
					_, _ = io.WriteString(w, issueSnapJSON("20000000-0000-4000-8000-000000000002", "ENG-2", "d", 0))
				case strings.Contains(req.Query, "mutation "):
					writes.Add(1)
					_, _ = io.WriteString(w, tc.reply)
				default:
					_, _ = io.WriteString(w, issueSnapJSON(testIssueUUID, "ENG-1", "d", int(writes.Load())))
				}
			})
			r, w := io.Pipe()
			_ = r.Close()
			defer w.Close()
			var out io.Writer = w
			if tc.buffered {
				out = bufio.NewWriter(w)
			}
			var stderr bytes.Buffer
			rc := Run([]string{"issue", "update", tc.first, "ENG-2", "--priority", "1", "--jsonl"}, BuildInfo{}, strings.NewReader(""), out, &stderr, false)
			if rc != tc.wantExit || writes.Load() != tc.wantWrites || next.Load() != 0 || !strings.Contains(stderr.String(), tc.first) {
				t.Fatalf("exit=%d writes=%d next=%d stderr=%q", rc, writes.Load(), next.Load(), stderr.String())
			}
		})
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
		{[]string{"--expect", "milestone=stale", "--expect", "projectMilestone="}, 2},
		{[]string{"--expect-field", "state=" + stateID}, 2},
		{[]string{"--expect", "state=" + stateID, "--expect", "assignee=", "--expect", "projectMilestone="}, 0},
	} {
		muts.Store(0)
		args := append([]string{"issue", "update", "ENG-1", "--title", "New", "--json"}, tc.args...)
		if rc, out, _ := runCLI("", args...); rc != tc.rc || (tc.rc != 0 && muts.Load() != 0) {
			t.Errorf("%v: rc=%d, want %d; mutations=%d stdout=%s", tc.args, rc, tc.rc, muts.Load(), out)
		}
	}
}

func TestCrossWorkspaceIssueURLRejected(t *testing.T) {
	var mutCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "mutation ") {
			mutCount.Add(1)
			_, _ = w.Write([]byte(`{"data":{"issueDelete":{"success":true}}}`))
			return
		}
		if strings.Contains(body.Query, "ActiveOrgURLKey") {
			_, _ = w.Write([]byte(`{"data":{"organization":{"urlKey":"kadoraba"}}}`))
			return
		}
		if strings.Contains(body.Query, "BatchIssues") {
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"20000000-0000-4000-8000-000000000001","identifier":"ENG-1","title":"Local","labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Kadoraba","urlKey":"kadoraba"},"issue":{"id":"20000000-0000-4000-8000-000000000001","identifier":"ENG-1","title":"Local","priority":0,"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	// Foreign workspace URL MUST refuse delete with exit 6 and 0 mutations.
	var out, errBuf bytes.Buffer
	rc := Run([]string{"issue", "delete", "https://linear.app/other-org/issue/ENG-1", "--yes", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 6 || mutCount.Load() != 0 {
		t.Fatalf("foreign delete: rc=%d mut=%d stdout=%s", rc, mutCount.Load(), out.String())
	}

	// Same workspace URL proceeds normally.
	out.Reset()
	errBuf.Reset()
	rc = Run([]string{"issue", "delete", "https://linear.app/kadoraba/issue/ENG-1", "--yes", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 || mutCount.Load() != 1 {
		t.Fatalf("same-org delete: rc=%d mut=%d stderr=%s", rc, mutCount.Load(), errBuf.String())
	}

	// `issue list --url` rejects foreign workspace Linear issue URLs with ConflictError (exit 6).
	out.Reset()
	errBuf.Reset()
	rc = Run([]string{
		"issue", "list",
		"--url", "https://linear.app/other-org/issue/ENG-1",
		"--url", "https://linear.app/kadoraba/issue/ENG-1",
		"--json",
	}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 6 || !strings.Contains(out.String(), `"code":"ConflictError"`) {
		t.Fatalf("foreign issue list --url: expected exit 6 ConflictError, got rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}

	// Same-workspace `--url` resolves normally.
	out.Reset()
	errBuf.Reset()
	rc = Run([]string{
		"issue", "list",
		"--url", "https://linear.app/kadoraba/issue/ENG-1",
		"--json",
	}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("same-workspace issue list --url rc=%d stderr=%s", rc, errBuf.String())
	}
	var env struct {
		Nodes       []map[string]any `json:"nodes"`
		Resolutions []map[string]any `json:"resolutions"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Nodes) != 1 || len(env.Resolutions) != 1 || env.Resolutions[0]["status"] != "found" {
		t.Fatalf("unexpected url resolutions: nodes=%d res=%#v", len(env.Nodes), env.Resolutions)
	}
}

func TestMilestoneProjectDriftRejectedOnFinalNarrowRead(t *testing.T) {
	var reads, muts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "mutation "):
			muts.Add(1)
			w.WriteHeader(500)
		case strings.Contains(body.Query, "projectMilestones"):
			_, _ = w.Write([]byte(`{"data":{"project":{"projectMilestones":{"nodes":[{"id":"m1","name":"Launch"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		default:
			n := reads.Add(1)
			pid := "proj-a"
			if n >= 2 {
				pid = "proj-b"
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":{"id":"20000000-0000-4000-8000-000000000001","identifier":"ENG-1","title":"T","priority":0,"team":{"id":"t1","key":"ENG","name":"Eng"},"project":{"id":"` + pid + `","name":"P","slugId":"p"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"issue", "update", "ENG-1", "--milestone", "Launch", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 6 || muts.Load() != 0 {
		t.Fatalf("expected conflict exit 6 (0 muts), got rc=%d muts=%d stdout=%s", rc, muts.Load(), out.String())
	}
}

func TestSearchFilterBatchRejectComplexityFirstAndCursors(t *testing.T) {
	var seenSearchVars map[string]any
	var batchFirsts []float64
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "LookupTeam"):
			_, _ = w.Write([]byte(`{"data":{"team":{"id":"team-eng-uuid","key":"ENG"}}}`))
		case strings.Contains(body.Query, "SearchIssues"):
			seenSearchVars = body.Variables
			_, _ = w.Write([]byte(`{"data":{"searchIssues":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(body.Query, "BatchIssues"):
			f, _ := body.Variables["first"].(float64)
			batchFirsts = append(batchFirsts, f)
			if mode == "complexity" && f > 1 {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"errors":[{"message":"Query complexity exceeds limit"}]}`))
				return
			}
			if mode == "dupcursor" {
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":true,"endCursor":"stuck"}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(body.Query, "GetIssue"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":{"id":"i1","identifier":"ENG-1","title":"T","priority":0,"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}},"comments":{"nodes":[],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}}`))
		case strings.Contains(body.Query, "comments(first: 100, after: $after"):
			_, _ = w.Write([]byte(`{"data":{"issue":{"comments":{"nodes":[],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	// 1. `issue search --team` uses `filter`, not `teamId`.
	rc := Run([]string{"issue", "search", "timeout", "--team", "ENG", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("search rc=%d stderr=%s", rc, errBuf.String())
	}
	if _, hasLegacy := seenSearchVars["teamId"]; hasLegacy {
		t.Fatalf("search must not send ranking boost teamId: %#v", seenSearchVars)
	}
	if seenSearchVars["filter"] == nil {
		t.Fatalf("search --team must send filter: %#v", seenSearchVars)
	}

	// 2. `issue list --id` rejects combining with `--team` / `--filter`.
	out.Reset()
	errBuf.Reset()
	if rc = Run([]string{"issue", "list", "--id", "ENG-1", "--team", "ENG", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 {
		t.Fatalf("expected exit 2 for --id + --team, got %d", rc)
	}

	// 3. Complexity split shrinks `first` from 2 down to 1.
	mode = "complexity"
	batchFirsts = nil
	out.Reset()
	errBuf.Reset()
	rc = Run([]string{"issue", "list", "--id", "ENG-1", "--id", "ENG-2", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 || !slices.Equal(batchFirsts, []float64{2, 1, 1}) {
		t.Fatalf("complexity batch firsts=%v (rc=%d), want [2 1 1]", batchFirsts, rc)
	}

	// 4. Repeated cursor in batch fails with error instead of looping forever.
	mode = "dupcursor"
	out.Reset()
	errBuf.Reset()
	if rc = Run([]string{"issue", "list", "--id", "ENG-1", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc == 0 {
		t.Fatalf("expected non-zero exit on repeated batch cursor")
	}

	// 5. Repeated cursor in `issue get --include comments` fails instead of silently succeeding.
	out.Reset()
	errBuf.Reset()
	rc = Run([]string{"issue", "get", "ENG-1", "--include", "comments", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc == 0 || !strings.Contains(out.String()+errBuf.String(), `issue.comments pagination repeated cursor \"c1\"`) {
		t.Fatalf("expected repeated issue.comments cursor error, rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}
}

func TestProjectTeamMembershipPreflightRejectsForeignTeam(t *testing.T) {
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
			_, _ = w.Write([]byte(`{"data":{"issueCreate":{"success":true}}}`))
		case strings.Contains(body.Query, "ProjectTeamsCheck"):
			_, _ = w.Write([]byte(`{"data":{"project":{"id":"1e000000-0000-4000-8000-000000000001","teams":{"nodes":[{"id":"team-other"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(body.Query, "teams("):
			_, _ = w.Write([]byte(`{"data":{"teams":{"nodes":[{"id":"team-eng","key":"ENG","name":"Eng"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(body.Query, "LookupTeam") || strings.Contains(body.Query, "team(id:"):
			_, _ = w.Write([]byte(`{"data":{"team":{"id":"team-eng","key":"ENG","name":"Eng"}}}`))
		case strings.Contains(body.Query, "LookupProject"):
			_, _ = w.Write([]byte(`{"data":{"project":{"id":"1e000000-0000-4000-8000-000000000001"}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"iss-1","identifier":"ENG-1","title":"T","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"team-eng","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"issue", "create", "--team", "ENG", "--title", "Hello", "--project", "1e000000-0000-4000-8000-000000000001", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 2 || muts.Load() != 0 {
		t.Fatalf("create: expected exit 2 and 0 muts, got rc=%d muts=%d stdout=%s", rc, muts.Load(), out.String())
	}

	out.Reset()
	errBuf.Reset()
	rc = Run([]string{"issue", "update", "ENG-1", "--project", "1e000000-0000-4000-8000-000000000001", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 2 || muts.Load() != 0 {
		t.Fatalf("update: expected exit 2 and 0 muts, got rc=%d muts=%d stdout=%s", rc, muts.Load(), out.String())
	}
}

func TestClearProjectMilestoneConflictAndAutoClear(t *testing.T) {
	var sentInput map[string]any
	var cleared atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "issueUpdate") {
			sentInput, _ = body.Variables["input"].(map[string]any)
			cleared.Store(true)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"iss-1","identifier":"ENG-1","title":"T","priority":0,"updatedAt":"2026-01-01T00:00:00Z"}}}}`))
			return
		}
		if cleared.Load() {
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"iss-1","identifier":"ENG-1","title":"T","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","project":null,"projectMilestone":null,"team":{"id":"team-1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"iss-1","identifier":"ENG-1","title":"T","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","project":{"id":"p1","name":"Alpha","slugId":"alpha"},"projectMilestone":{"id":"m1","name":"M1"},"team":{"id":"team-1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"issue", "update", "ENG-1", "--clear-project", "--milestone", "M1", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 2 {
		t.Fatalf("expected offline exit 2 for --clear-project --milestone, got rc=%d", rc)
	}

	out.Reset()
	errBuf.Reset()
	rc = Run([]string{"issue", "update", "ENG-1", "--clear-project", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
	if _, hasProj := sentInput["projectId"]; !hasProj || sentInput["projectId"] != nil {
		t.Fatalf("expected projectId: null, got %#v", sentInput)
	}
	if _, hasMs := sentInput["projectMilestoneId"]; !hasMs || sentInput["projectMilestoneId"] != nil {
		t.Fatalf("expected projectMilestoneId: null, got %#v", sentInput)
	}
}

func TestLabelsGroupArchivedAmbiguousAndOverlapRejected(t *testing.T) {
	const bugID = "2a000000-0000-4000-8000-000000000001"
	const grpID = "2a000000-0000-4000-8000-000000000002"
	var muts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "mutation "):
			muts.Add(1)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true}}}`))
		case strings.Contains(body.Query, "LabelByID"):
			id, _ := body.Variables["id"].(string)
			if id == grpID {
				_, _ = w.Write([]byte(`{"data":{"issueLabel":{"id":"` + grpID + `","isGroup":true,"archivedAt":null,"team":null}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"issueLabel":{"id":"` + bugID + `","isGroup":false,"archivedAt":null,"team":{"id":"team-1"}}}}`))
		case strings.Contains(body.Query, "LabelsPage"):
			_, _ = w.Write([]byte(`{"data":{"issueLabels":{"nodes":[
				{"id":"` + bugID + `","name":"Bug","isGroup":false,"archivedAt":null,"team":{"id":"team-1"}},
				{"id":"` + grpID + `","name":"ParentGroup","isGroup":true,"archivedAt":null,"team":null},
				{"id":"2a000000-0000-4000-8000-000000000003","name":"Dup","isGroup":false,"archivedAt":null,"team":{"id":"team-1"}},
				{"id":"2a000000-0000-4000-8000-000000000004","name":"Dup","isGroup":false,"archivedAt":null,"team":null},
				{"id":"2a000000-0000-4000-8000-000000000005","name":"Old","isGroup":false,"archivedAt":"2026-01-01T00:00:00Z","team":null}
			],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"iss-1","identifier":"ENG-1","title":"T","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"team-1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	cases := []struct {
		name string
		args []string
		want int
	}{
		{"group-by-id", []string{"issue", "update", "ENG-1", "--add-label", grpID, "--json"}, 2},
		{"group-by-name", []string{"issue", "update", "ENG-1", "--add-label", "ParentGroup", "--json"}, 2},
		{"ambiguous-team-and-org", []string{"issue", "update", "ENG-1", "--add-label", "Dup", "--json"}, 3},
		{"archived-by-name", []string{"issue", "update", "ENG-1", "--add-label", "Old", "--json"}, 3},
		{"add-remove-resolved-overlap", []string{"issue", "update", "ENG-1", "--add-label", "Bug", "--remove-label", bugID, "--json"}, 2},
	}
	for _, tc := range cases {
		var out, errBuf bytes.Buffer
		rc := Run(tc.args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != tc.want {
			t.Fatalf("%s: got rc=%d want %d stdout=%s", tc.name, rc, tc.want, out.String())
		}
	}
	if muts.Load() != 0 {
		t.Fatalf("expected 0 mutations, got %d", muts.Load())
	}
}

func TestInvalidUTF8BodyFileAndEmptyFlagsRejectedOffline(t *testing.T) {
	badFile := filepath.Join(t.TempDir(), "bad.md")
	if err := os.WriteFile(badFile, []byte{0xff, 0xfe, 0x20}, 0o600); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	for _, args := range [][]string{
		{"issue", "create", "--team", "", "--title", "x", "--json"},
		{"issue", "create", "--team", "ENG", "--assignee", "", "--title", "x", "--json"},
		{"issue", "update", "ENG-1", "--title", "", "--json"},
		{"issue", "update", "ENG-1", "--body-file", badFile, "--unprotected", "--json"},
		{"issue", "create", "--team", "ENG", "--title", "x", "--body-file", badFile, "--json"},
		{"issue", "list", "--id", "ENG-0", "--json"},
	} {
		var out, errBuf bytes.Buffer
		rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != 2 {
			t.Fatalf("args=%v: expected rc=2, got %d stdout=%s stderr=%s", args, rc, out.String(), errBuf.String())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 network hits, got %d", hits.Load())
	}
	// Also verify ENG-0 fails with exit 2 even when no credentials are configured.
	t.Setenv("LINEAR_API_KEY", "")
	_ = os.Unsetenv("LINEAR_API_KEY")
	useTempConfig(t)
	var out, errBuf bytes.Buffer
	if rc := Run([]string{"issue", "list", "--id", "ENG-0", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 {
		t.Fatalf("unauthenticated ENG-0: expected rc=2, got %d stdout=%s", rc, out.String())
	}
}

func TestIssueGetTextRendersLifecycleMilestoneCycleAndIncludedSections(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{
			"id":"iss-1","identifier":"ENG-1","title":"Demo","priority":2,"priorityLabel":"High",
			"url":"https://linear.app/kadoraba/issue/ENG-1","archivedAt":"2026-01-02T00:00:00Z","trashed":false,
			"state":{"id":"s1","name":"Todo","type":"unstarted"},
			"project":{"id":"p1","name":"Alpha","slugId":"alpha"},
			"projectMilestone":{"id":"m1","name":"GA"},
			"cycle":{"id":"c1","number":7,"name":"Sprint 7"},
			"team":{"id":"t1","key":"ENG","name":"Eng"},
			"labels":{"nodes":[{"id":"l1","name":"L1"}],"pageInfo":{"hasNextPage":false,"endCursor":null}},
			"comments":{"nodes":[{"id":"cm1","body":"First line\nSecond","createdAt":"2026-01-01T00:00:00Z","user":{"id":"u1","name":"Alice"}}],"pageInfo":{"hasNextPage":false,"endCursor":null}}
		}}}`))
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"issue", "get", "ENG-1", "--include", "comments"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d stderr=%s", rc, errBuf.String())
	}
	txt := out.String()
	for _, want := range []string{"archived", "GA", "Sprint 7", "Comments (1)", "Alice", "First line"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("expected %q in text output:\n%s", want, txt)
		}
	}
}

func TestIssueListExternalAttachmentURLAndPreAuthURLNumberValidation(t *testing.T) {
	// 1. Pre-auth validation for --url and --url-file - with ENG-0 returns exit 2 without credentials.
	t.Setenv("LINEAR_API_KEY", "")
	_ = os.Unsetenv("LINEAR_API_KEY")
	useTempConfig(t)
	var out, errBuf bytes.Buffer
	if rc := Run([]string{"issue", "list", "--url", "https://linear.app/kadoraba/issue/ENG-0", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 {
		t.Fatalf("unauthenticated --url ENG-0: expected rc=2, got %d stdout=%s", rc, out.String())
	}
	out.Reset()
	if rc := Run([]string{"issue", "list", "--url-file", "-", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader("https://linear.app/kadoraba/issue/ENG-0\n"), &out, &errBuf, false); rc != 2 {
		t.Fatalf("unauthenticated --url-file ENG-0: expected rc=2, got %d stdout=%s", rc, out.String())
	}
	out.Reset()
	if rc := Run([]string{"issue", "list", "--url", "https://:8443/reports", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 {
		t.Fatalf("unauthenticated --url without hostname: expected rc=2, got %d stdout=%s", rc, out.String())
	}

	// 2. Exact external attachment URL matching vs extra char vs foreign Linear workspace URL.
	const exactURL = "https://example.com/cases/CASE-42?teams=eng,ops"
	var extQueries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "organization { urlKey }") {
			_, _ = w.Write([]byte(`{"data":{"organization":{"urlKey":"kadoraba"}}}`))
			return
		}
		if strings.Contains(body.Query, "BatchIssuesByAttachmentURL") {
			extQueries.Add(1)
			rawFilter, _ := json.Marshal(body.Variables["filter"])
			if strings.Contains(string(rawFilter), `"eq":"`+exactURL+`"`) {
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"iss-123","identifier":"ENG-123","title":"Case","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-123","labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
			return
		}
		t.Fatalf("unexpected query: %s", body.Query)
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	out.Reset()
	errBuf.Reset()
	rc := Run([]string{
		"issue", "list",
		"--url", exactURL,
		"--url", exactURL + "x",
		"--json",
	}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
	if extQueries.Load() != 2 {
		t.Fatalf("expected 2 external URL queries, got %d", extQueries.Load())
	}
	var resp struct {
		Nodes []struct {
			Identifier string `json:"identifier"`
		} `json:"nodes"`
		Resolutions []struct {
			Input      string `json:"input"`
			Status     string `json:"status"`
			Identifier string `json:"identifier"`
		} `json:"resolutions"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Nodes) != 1 || resp.Nodes[0].Identifier != "ENG-123" {
		t.Fatalf("unexpected nodes: %+v", resp.Nodes)
	}
	if len(resp.Resolutions) != 2 || resp.Resolutions[0].Status != "found" || resp.Resolutions[1].Status != "not_found" {
		t.Fatalf("unexpected resolutions: %+v", resp.Resolutions)
	}

	// Foreign Linear workspace URL via --url and --url-file must fail with ConflictError (exit 6) and 0 attachment queries.
	extQueries.Store(0)
	out.Reset()
	errBuf.Reset()
	rc = Run([]string{
		"issue", "list",
		"--url", exactURL,
		"--url", "https://linear.app/other-org/issue/ENG-1",
		"--json",
	}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 6 || extQueries.Load() != 0 || !strings.Contains(out.String(), `"code":"ConflictError"`) {
		t.Fatalf("foreign --url: expected rc=6 ConflictError and 0 extQueries, got rc=%d extQueries=%d stdout=%s", rc, extQueries.Load(), out.String())
	}

	out.Reset()
	errBuf.Reset()
	rc = Run([]string{
		"issue", "list",
		"--url-file", "-",
		"--json",
	}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader("https://linear.app/other-org/issue/ENG-1\n"), &out, &errBuf, false)
	if rc != 6 || extQueries.Load() != 0 || !strings.Contains(out.String(), `"code":"ConflictError"`) {
		t.Fatalf("foreign --url-file: expected rc=6 ConflictError and 0 extQueries, got rc=%d extQueries=%d stdout=%s", rc, extQueries.Load(), out.String())
	}
}

func TestIssueListComplexityShrinksRepeatedlyToOneAndReusesPageSize(t *testing.T) {
	var firsts []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		first := int(body.Variables["first"].(float64))
		firsts = append(firsts, first)
		if first > 1 {
			_, _ = w.Write([]byte(`{"errors":[{"message":"Query complexity exceeds limit","extensions":{"code":"QUERY_COMPLEXITY_LIMIT"}}]}`))
			return
		}
		after, _ := body.Variables["after"].(string)
		switch after {
		case "":
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"i1","identifier":"ENG-1","title":"One","labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}},"relations":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}},"inverseRelations":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}`))
		case "c1":
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"i2","identifier":"ENG-2","title":"Two","labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}},"relations":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}},"inverseRelations":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}],"pageInfo":{"hasNextPage":true,"endCursor":"c2"}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"i3","identifier":"ENG-3","title":"Three","labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}},"relations":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}},"inverseRelations":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}],"pageInfo":{"hasNextPage":false,"endCursor":"c3"}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"issue", "list", "--include", "relations", "--limit", "5", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
	want := []int{5, 2, 1, 1, 1}
	if len(firsts) != len(want) {
		t.Fatalf("first sequence = %v, want %v", firsts, want)
	}
	for i := range want {
		if firsts[i] != want[i] {
			t.Fatalf("first sequence = %v, want %v", firsts, want)
		}
	}
}

func TestProjectTeamConcurrentDriftBothDirectionsRejected(t *testing.T) {
	const team1 = "11111111-1111-4111-8111-111111111111"
	const team2 = "22222222-2222-4222-8222-222222222222"
	const proj1 = "33333333-3333-4333-8333-333333333333"
	const proj2 = "44444444-4444-4444-8444-444444444444"

	runCase := func(mode string, args []string) {
		t.Helper()
		var snapReads, muts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(body.Query, "mutation "):
				muts.Add(1)
				_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true}}}`))
			case strings.Contains(body.Query, "ProjectTeamsCheck"):
				_, _ = w.Write([]byte(`{"data":{"project":{"id":"` + proj1 + `","teams":{"nodes":[{"id":"` + team1 + `"},{"id":"` + team2 + `"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
			case strings.Contains(body.Query, "LookupProject"):
				_, _ = w.Write([]byte(`{"data":{"project":{"id":"` + proj1 + `"}}}`))
			case strings.Contains(body.Query, "LookupTeam") || strings.Contains(body.Query, "team(id:"):
				_, _ = w.Write([]byte(`{"data":{"team":{"id":"` + team2 + `","key":"OPS","name":"Ops"}}}`))
			default:
				n := snapReads.Add(1)
				curTeam := team1
				curProj := proj1
				if n >= 2 {
					if mode == "project-drifted" {
						curProj = proj2
					} else {
						curTeam = team2
					}
				}
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"iss-1","identifier":"ENG-1","title":"T","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"` + curTeam + `","key":"ENG","name":"Eng"},"project":{"id":"` + curProj + `","name":"P","slugId":"p"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
			}
		}))
		defer srv.Close()
		t.Setenv("LINEAR_API_KEY", "test-key")
		t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")
		var out, errBuf bytes.Buffer
		rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != 6 || muts.Load() != 0 {
			t.Fatalf("%s: expected exit 6 and 0 muts, got rc=%d muts=%d stdout=%s", mode, rc, muts.Load(), out.String())
		}
	}

	runCase("project-drifted", []string{"issue", "update", "ENG-1", "--team", team2, "--json"})
	runCase("team-drifted", []string{"issue", "update", "ENG-1", "--project", proj1, "--json"})
}

// TestIssueExpectFieldComparesPresenceAndJSONType asserts --expect-field keeps
// the difference between a missing key and an explicit null, and compares
// scalars by JSON value: number 2 matches 2.0 but not the string "2".
func TestIssueExpectFieldComparesPresenceAndJSONType(t *testing.T) {
	var muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "mutation ") {
			muts.Add(1)
			w.WriteHeader(500)
			return
		}
		// The read has priority 2 and no `assignee` key.
		_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", 2)))
	})
	base := func(field string) string {
		return writeTemp(t, "base.json", `{"data":{"id":"`+testIssueUUID+`",`+field+`},"meta":{"organization":{"id":"org1"}}}`)
	}
	for _, tc := range []struct {
		name, field, expect string
		rc                  int
	}{
		{"explicit null vs missing key", `"assignee":null`, "assignee", 6},
		{"number 2.0 equals 2", `"priority":2.0`, "priority", 0},
		{"string 2 differs from number 2", `"priority":"2"`, "priority", 6},
	} {
		rc, out, _ := runCLI("", "issue", "update", "ENG-1", "--priority", "2", "--expect-field", tc.expect, "--base-file", base(tc.field), "--json")
		if rc != tc.rc {
			t.Errorf("%s: rc=%d stdout=%s, want %d", tc.name, rc, out, tc.rc)
		}
		if tc.rc == 6 && !strings.Contains(out, `"fields":["`+tc.expect+`"]`) {
			t.Errorf("%s: conflict must name %q, got %s", tc.name, tc.expect, out)
		}
	}
	if n := muts.Load(); n != 0 {
		t.Fatalf("mutations = %d, want 0", n)
	}
}

// TestIssueExpectReportsUnknownFieldFirstAndAllConflicts asserts --expect
// results do not depend on map order: an unsupported field always exits 2,
// and several stale fields are all reported in sorted order.
func TestIssueExpectReportsUnknownFieldFirstAndAllConflicts(t *testing.T) {
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "mutation ") {
			w.WriteHeader(500)
			return
		}
		_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", 2)))
	})
	for i := 0; i < 30; i++ {
		rc, out, _ := runCLI("", "issue", "update", "ENG-1", "--title", "X", "--expect", "title=Old", "--expect", "typo=x", "--json")
		if rc != 2 {
			t.Fatalf("run %d: rc=%d stdout=%s, want 2 for the unsupported field", i, rc, out)
		}
	}
	rc, out, _ := runCLI("", "issue", "update", "ENG-1", "--title", "X", "--expect", "title=Old", "--expect", "priority=1", "--json")
	if rc != 6 || !strings.Contains(out, `"fields":["priority","title"]`) {
		t.Fatalf("rc=%d stdout=%s, want 6 naming priority and title", rc, out)
	}
}

// TestIssueUpdateQuietPrintsNothingWithoutChanges asserts `-q` stdout lists
// only issues that were actually written: an unchanged single or batch update
// prints nothing and sends no mutation.
func TestIssueUpdateQuietPrintsNothingWithoutChanges(t *testing.T) {
	var muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "mutation ") {
			muts.Add(1)
			w.WriteHeader(500)
			return
		}
		id, ident := testIssueUUID, "ENG-1"
		if req.Variables["id"] == "ENG-2" {
			id, ident = "20000000-0000-4000-8000-000000000002", "ENG-2"
		}
		_, _ = w.Write([]byte(issueSnapJSON(id, ident, "d", 2)))
	})
	for _, args := range [][]string{
		{"issue", "update", "ENG-1", "--priority", "2", "-q"},
		{"issue", "update", "ENG-1", "ENG-2", "--priority", "2", "-q"},
	} {
		rc, out, errOut := runCLI("", args...)
		if rc != 0 || out != "" {
			t.Errorf("%v: rc=%d stdout=%q stderr=%q, want 0 and empty stdout", args, rc, out, errOut)
		}
	}
	if n := muts.Load(); n != 0 {
		t.Fatalf("mutations = %d, want 0", n)
	}
}

func TestIssueEstimateValidation(t *testing.T) {
	const teamExp = "0c000000-0000-4000-8000-000000000001"
	const teamOff = "0c000000-0000-4000-8000-000000000002"
	const teamFib = "0c000000-0000-4000-8000-000000000003"
	const teamLin = "0c000000-0000-4000-8000-000000000004"
	const teamShirt = "0c000000-0000-4000-8000-000000000005"

	teams := map[string]struct {
		id, key, typ        string
		allowZero, extended bool
	}{
		"ENG":     {teamExp, "ENG", "exponential", false, false},
		teamExp:   {teamExp, "ENG", "exponential", false, false},
		"OFF":     {teamOff, "OFF", "notUsed", false, false},
		teamOff:   {teamOff, "OFF", "notUsed", false, false},
		"FIB":     {teamFib, "FIB", "fibonacci", true, true},
		teamFib:   {teamFib, "FIB", "fibonacci", true, true},
		"LIN":     {teamLin, "LIN", "linear", false, false},
		teamLin:   {teamLin, "LIN", "linear", false, false},
		"TSHIRT":  {teamShirt, "TSHIRT", "tShirt", false, true},
		teamShirt: {teamShirt, "TSHIRT", "tShirt", false, true},
	}

	var hits, muts atomic.Int32
	var curEstimate *int
	var issueTeamID = teamExp
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		hits.Add(1)
		switch {
		case strings.Contains(req.Query, "TeamEstimation"):
			id, _ := req.Variables["id"].(string)
			tm, ok := teams[id]
			if !ok {
				_, _ = w.Write([]byte(`{"data":{"team":null}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"team": map[string]any{
						"id":                       tm.id,
						"key":                      tm.key,
						"issueEstimationType":      tm.typ,
						"issueEstimationAllowZero": tm.allowZero,
						"issueEstimationExtended":  tm.extended,
					},
				},
			})
		case strings.Contains(req.Query, "LookupTeam"):
			id, _ := req.Variables["id"].(string)
			tm, ok := teams[id]
			if !ok {
				_, _ = w.Write([]byte(`{"data":{"team":null}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"team": map[string]any{"id": tm.id, "key": tm.key}},
			})
		case strings.Contains(req.Query, "issueCreate"):
			muts.Add(1)
			_, _ = w.Write([]byte(`{"data":{"issueCreate":{"success":true,"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"T","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","updatedAt":"2026-01-01T00:00:00Z","createdAt":"2026-01-01T00:00:00Z"}}}}`))
		case strings.Contains(req.Query, "issueUpdate"):
			muts.Add(1)
			inp, _ := req.Variables["input"].(map[string]any)
			if v, ok := inp["estimate"].(float64); ok {
				n := int(v)
				curEstimate = &n
			}
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"T","priority":0,"updatedAt":"2026-01-01T00:00:00Z"}}}}`))
		default:
			tm := teams[issueTeamID]
			estJSON := "null"
			if curEstimate != nil {
				estJSON = strconv.Itoa(*curEstimate)
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"T","priority":0,"estimate":` + estJSON + `,"url":"https://linear.app/kadoraba/issue/ENG-1","updatedAt":"2026-01-01T00:00:00Z","team":{"id":"` + tm.id + `","key":"` + tm.key + `","name":"Team"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	})

	// Negative estimates rejected offline with 0 HTTP requests.
	for _, args := range [][]string{
		{"issue", "create", "--team", "ENG", "--title", "T", "--estimate", "-1", "--json"},
		{"issue", "update", "ENG-1", "--estimate", "-2", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || hits.Load() != 0 || !strings.Contains(out, "non-negative") {
			t.Fatalf("%v: rc=%d hits=%d out=%s, want offline exit 2", args, rc, hits.Load(), out)
		}
	}

	// Out-of-scale and disabled-team estimates rejected before mutation.
	for _, sc := range []struct {
		args []string
		want string
	}{
		{[]string{"issue", "create", "--team", "ENG", "--title", "T", "--estimate", "3", "--json"}, "1, 2, 4, 8, 16"},
		{[]string{"issue", "create", "--team", "ENG", "--title", "T", "--estimate", "0", "--json"}, "1, 2, 4, 8, 16"},
		{[]string{"issue", "create", "--team", "OFF", "--title", "T", "--estimate", "1", "--json"}, "estimation disabled"},
		{[]string{"issue", "create", "--team", "FIB", "--title", "T", "--estimate", "4", "--json"}, "0, 1, 2, 3, 5, 8, 13, 21"},
		{[]string{"issue", "create", "--team", "LIN", "--title", "T", "--estimate", "6", "--json"}, "1, 2, 3, 4, 5"},
		{[]string{"issue", "create", "--team", "TSHIRT", "--title", "T", "--estimate", "4", "--json"}, "1, 2, 3, 5, 8, 13, 21"},
		{[]string{"issue", "update", "ENG-1", "--estimate", "3", "--json"}, "1, 2, 4, 8, 16"},
		// Moving to OFF (notUsed) validates against the target --team, not ENG.
		{[]string{"issue", "update", "ENG-1", "--team", "OFF", "--estimate", "4", "--json"}, "estimation disabled"},
	} {
		rc, out, _ := runCLI("", sc.args...)
		if rc != 2 || muts.Load() != 0 || !strings.Contains(out, sc.want) {
			t.Fatalf("%v: rc=%d muts=%d out=%s, want exit 2 containing %q", sc.args, rc, muts.Load(), out, sc.want)
		}
	}

	// Valid estimates succeed.
	for _, args := range [][]string{
		{"issue", "create", "--team", "ENG", "--title", "T", "--estimate", "4", "--json"},
		{"issue", "create", "--team", "FIB", "--title", "T", "--estimate", "0", "--json"},
		{"issue", "create", "--team", "FIB", "--title", "T", "--estimate", "21", "--json"},
		{"issue", "create", "--team", "LIN", "--title", "T", "--estimate", "3", "--json"},
		{"issue", "create", "--team", "TSHIRT", "--title", "T", "--estimate", "13", "--json"},
		{"issue", "update", "ENG-1", "--estimate", "4", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 0 {
			t.Fatalf("%v: expected exit 0, got rc=%d out=%s", args, rc, out)
		}
	}
	if muts.Load() != 6 {
		t.Fatalf("mutations = %d, want 6", muts.Load())
	}
}

func TestIssueAssigneeRejectsNonAssignable(t *testing.T) {
	const linearUID = "0b000000-0000-4000-8000-000000000002"
	var muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "LookupTeam"):
			_, _ = w.Write([]byte(`{"data":{"team":{"id":"team-1","key":"ENG"}}}`))
		case strings.Contains(req.Query, "LookupUser"):
			_, _ = w.Write([]byte(`{"data":{"user":{"id":"` + linearUID + `","name":"Linear","displayName":"linear","isAssignable":false}}}`))
		case strings.Contains(req.Query, "UsersPage"):
			_, _ = w.Write([]byte(`{"data":{"users":{"nodes":[{"id":"` + linearUID + `","name":"Linear","displayName":"linear","email":"linear@example.com","isAssignable":false}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "viewer"):
			_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"` + linearUID + `","name":"Linear","displayName":"linear","isAssignable":false}}}`))
		case strings.Contains(req.Query, "ListIssues"):
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":false,"hasPreviousPage":false,"startCursor":null,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "mutation "):
			muts.Add(1)
			w.WriteHeader(500)
		default:
			_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", 0)))
		}
	})

	for _, args := range [][]string{
		{"issue", "create", "--team", "ENG", "--title", "T", "--assignee", "Linear", "--json"},
		{"issue", "create", "--team", "ENG", "--title", "T", "--assignee", "self", "--json"},
		{"issue", "update", "ENG-1", "--assignee", linearUID, "--json"},
		{"issue", "update", "ENG-1", "--assignee", "linear", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || muts.Load() != 0 || !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, "Linear") || !strings.Contains(out, "not assignable") {
			t.Fatalf("%v: rc=%d muts=%d out=%s, want ValidationError exit 2 naming Linear as not assignable", args, rc, muts.Load(), out)
		}
	}

	// Filtering issue list by a non-assignable user still works.
	rc, out, _ := runCLI("", "issue", "list", "--assignee", "Linear", "--json")
	if rc != 0 {
		t.Fatalf("issue list --assignee Linear: rc=%d out=%s, want 0", rc, out)
	}
}

func TestIssueUpdateSelfParentRejected(t *testing.T) {
	var muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "mutation ") {
			muts.Add(1)
			w.WriteHeader(500)
			return
		}
		_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", 0)))
	})

	for _, parent := range []string{"ENG-1", testIssueUUID} {
		rc, out, _ := runCLI("", "issue", "update", "ENG-1", "--parent", parent, "--json")
		if rc != 2 || muts.Load() != 0 || !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, "own parent") {
			t.Fatalf("--parent %s: rc=%d muts=%d out=%s, want ValidationError exit 2", parent, rc, muts.Load(), out)
		}
	}
}

func TestIssueListValidationAndFilterResolution(t *testing.T) {
	const teamID = "0c000000-0000-4000-8000-000000000001"
	const projID = "0e000000-0000-4000-8000-000000000001"
	const stateID = "0d000000-0000-4000-8000-000000000003"
	const labelID = "10000000-0000-4000-8000-000000000001"

	var hits, listQueries atomic.Int32
	var lastFilter map[string]any
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		hits.Add(1)
		switch {
		case strings.Contains(req.Query, "LookupTeam"):
			if req.Variables["id"] == "ENG" || req.Variables["id"] == teamID {
				_, _ = w.Write([]byte(`{"data":{"team":{"id":"` + teamID + `","key":"ENG"}}}`))
			} else {
				_, _ = w.Write([]byte(`{"data":{"team":null}}`))
			}
		case strings.Contains(req.Query, "TeamsPage"):
			_, _ = w.Write([]byte(`{"data":{"teams":{"nodes":[{"id":"` + teamID + `","key":"ENG","name":"Engineering"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "ProjectsPage"):
			_, _ = w.Write([]byte(`{"data":{"projects":{"nodes":[{"id":"` + projID + `","slugId":"alpha","name":"Alpha"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "TeamStates"):
			_, _ = w.Write([]byte(`{"data":{"team":{"states":{"nodes":[{"id":"` + stateID + `","name":"In Progress"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(req.Query, "AllWorkflowStates"):
			_, _ = w.Write([]byte(`{"data":{"workflowStates":{"nodes":[{"id":"` + stateID + `","name":"In Progress"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "LabelsFilterPage"):
			_, _ = w.Write([]byte(`{"data":{"issueLabels":{"nodes":[{"id":"` + labelID + `","name":"bug","archivedAt":null,"team":{"id":"` + teamID + `"}}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "ListIssues"):
			listQueries.Add(1)
			lastFilter, _ = req.Variables["filter"].(map[string]any)
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":false,"hasPreviousPage":false,"startCursor":null,"endCursor":null}}}}`))
		default:
			w.WriteHeader(500)
		}
	})

	// Offline validation: bogus --state-type, invalid --updated-since, empty --state/--label.
	for _, args := range [][]string{
		{"issue", "list", "--state-type", "bogus", "--json"},
		{"issue", "list", "--updated-since", "not-a-date", "--json"},
		{"issue", "list", "--updated-since", "", "--json"},
		{"issue", "list", "--state", "", "--json"},
		{"issue", "list", "--label", "", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || hits.Load() != 0 {
			t.Fatalf("%v: rc=%d hits=%d out=%s, want offline exit 2", args, rc, hits.Load(), out)
		}
	}

	// Non-matching --team, --project, --state, --label return NotFoundError exit 3 without listing issues.
	for _, args := range [][]string{
		{"issue", "list", "--team", "NOPE", "--json"},
		{"issue", "list", "--project", "NOPE", "--json"},
		{"issue", "list", "--team", "ENG", "--state", "NOPE", "--json"},
		{"issue", "list", "--all-teams", "--state", "NOPE", "--json"},
		{"issue", "list", "--team", "ENG", "--label", "NOPE", "--json"},
		{"issue", "list", "--all-teams", "--label", "NOPE", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 3 || listQueries.Load() != 0 || !strings.Contains(out, `"code":"NotFoundError"`) {
			t.Fatalf("%v: rc=%d listQueries=%d out=%s, want NotFoundError exit 3", args, rc, listQueries.Load(), out)
		}
	}

	// Valid resolved filters + --state-type duplicate + --updated-since YYYY-MM-DD and RFC3339 succeed.
	for _, args := range [][]string{
		{"issue", "list", "--team", "ENG", "--project", "Alpha", "--state", "In Progress", "--state-type", "duplicate", "--label", "bug", "--updated-since", "2026-01-01", "--json"},
		{"issue", "list", "--all-teams", "--state", "In Progress", "--label", "bug", "--updated-since", "2026-01-01T00:00:00Z", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 0 {
			t.Fatalf("%v: expected exit 0, got rc=%d out=%s", args, rc, out)
		}
	}
	if listQueries.Load() != 2 || lastFilter == nil {
		t.Fatalf("expected 2 list queries with resolved filter, got count=%d filter=%#v", listQueries.Load(), lastFilter)
	}
}

func TestIssueListBatchMissingStderrInTextAndJSONL(t *testing.T) {
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "LookupSingleIssue") {
			_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"Found issue","priority":2,"priorityLabel":"High","url":"https://linear.app/kadoraba/issue/ENG-1","state":{"id":"s1","name":"Todo","type":"unstarted"},"assignee":null,"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
	})

	// Text mode: stdout has found issue only; stderr has one line per missing ID; exit 0.
	rc, out, errOut := runCLI("", "issue", "list", "--id", "ENG-1", "--id", "MISSING-1")
	if rc != 0 {
		t.Fatalf("text batch: rc=%d out=%q err=%q", rc, out, errOut)
	}
	if !strings.Contains(out, "ENG-1") || strings.Contains(out, "MISSING-1") {
		t.Fatalf("text batch stdout polluted or missing ENG-1: %q", out)
	}
	if errOut != "not found: MISSING-1\n" {
		t.Fatalf("text batch stderr = %q, want %q", errOut, "not found: MISSING-1\n")
	}

	// JSONL mode: stdout is pure NDJSON; stderr has one line per missing ID; exit 0.
	rc, out, errOut = runCLI("", "issue", "list", "--id", "ENG-1", "--id", "MISSING-1", "--id", "MISSING-2", "--jsonl")
	if rc != 0 {
		t.Fatalf("jsonl batch: rc=%d out=%q err=%q", rc, out, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 {
		t.Fatalf("jsonl stdout lines = %d (%q), want 1 pure NDJSON line", len(lines), out)
	}
	var item map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &item); err != nil || item["identifier"] != "ENG-1" {
		t.Fatalf("jsonl line invalid: %q err=%v", lines[0], err)
	}
	if errOut != "not found: MISSING-1\nnot found: MISSING-2\n" {
		t.Fatalf("jsonl batch stderr = %q, want two not-found lines", errOut)
	}

	// Quiet mode keeps stderr silent.
	rc, out, errOut = runCLI("", "issue", "list", "--id", "ENG-1", "--id", "MISSING-1", "--quiet")
	if rc != 0 || out != "ENG-1\n" || errOut != "" {
		t.Fatalf("quiet batch: rc=%d out=%q err=%q", rc, out, errOut)
	}

	// JSON mode reports reconciliation on stdout and keeps stderr silent.
	rc, out, errOut = runCLI("", "issue", "list", "--id", "ENG-1", "--id", "MISSING-1", "--json")
	if rc != 0 || errOut != "" || !strings.Contains(out, `"notFound":1`) {
		t.Fatalf("json batch: rc=%d out=%q err=%q", rc, out, errOut)
	}
}

func TestIssueCreateCrossTeamParentSkipsIncompatibleProject(t *testing.T) {
	const (
		teamEngID  = "0c000000-0000-4000-8000-000000000001"
		teamOpsID  = "0c000000-0000-4000-8000-000000000002"
		projEngID  = "1e000000-0000-4000-8000-000000000001"
		parentUUID = "20000000-0000-4000-8000-000000000001"
	)
	var lastCreateInput map[string]any
	var createCalls atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "LookupTeam"):
			id, _ := req.Variables["id"].(string)
			switch id {
			case "ENG":
				_, _ = w.Write([]byte(`{"data":{"team":{"id":"` + teamEngID + `","key":"ENG"}}}`))
			case "OPS":
				_, _ = w.Write([]byte(`{"data":{"team":{"id":"` + teamOpsID + `","key":"OPS"}}}`))
			default:
				_, _ = w.Write([]byte(`{"data":{"team":null}}`))
			}
		case strings.Contains(req.Query, "GetIssue"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"` + parentUUID + `","identifier":"ENG-1","title":"Parent","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"` + teamEngID + `","key":"ENG","name":"Eng"},"project":{"id":"` + projEngID + `","name":"Eng Only","slugId":"eng-only"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(req.Query, "LookupProject"):
			_, _ = w.Write([]byte(`{"data":{"project":{"id":"` + projEngID + `"}}}`))
		case strings.Contains(req.Query, "ProjectTeamsCheck"):
			_, _ = w.Write([]byte(`{"data":{"project":{"id":"` + projEngID + `","teams":{"nodes":[{"id":"` + teamEngID + `"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(req.Query, "CreateIssue"):
			createCalls.Add(1)
			lastCreateInput, _ = req.Variables["input"].(map[string]any)
			_, _ = w.Write([]byte(`{"data":{"issueCreate":{"success":true,"issue":{"id":"20000000-0000-4000-8000-000000000099","identifier":"OPS-1","title":"Child","priority":0,"url":"https://linear.app/kadoraba/issue/OPS-1"}}}}`))
		default:
			t.Fatalf("unexpected query: %s", req.Query)
		}
	})

	// Cross-team child skips parent's incompatible project and succeeds.
	rc, out, errOut := runCLI("", "issue", "create", "--team", "OPS", "--parent", "ENG-1", "--title", "Cross-team child", "--json")
	if rc != 0 || createCalls.Load() != 1 {
		t.Fatalf("cross-team create: rc=%d calls=%d out=%s err=%s", rc, createCalls.Load(), out, errOut)
	}
	if lastCreateInput["parentId"] != parentUUID {
		t.Fatalf("expected parentId=%s, got %#v", parentUUID, lastCreateInput)
	}
	if _, hasProj := lastCreateInput["projectId"]; hasProj {
		t.Fatalf("cross-team child must not inherit incompatible projectId: %#v", lastCreateInput)
	}

	// Same-team child inherits parent's compatible project.
	lastCreateInput = nil
	rc, out, errOut = runCLI("", "issue", "create", "--team", "ENG", "--parent", "ENG-1", "--title", "Same-team child", "--json")
	if rc != 0 || createCalls.Load() != 2 {
		t.Fatalf("same-team create: rc=%d calls=%d out=%s err=%s", rc, createCalls.Load(), out, errOut)
	}
	if lastCreateInput["projectId"] != projEngID {
		t.Fatalf("same-team child should inherit projectId=%s, got %#v", projEngID, lastCreateInput)
	}

	// Explicit incompatible --project fails with ValidationError and create-appropriate suggestion (no --clear-project).
	rc, out, _ = runCLI("", "issue", "create", "--team", "OPS", "--project", projEngID, "--title", "Bad project", "--json")
	if rc != 2 || createCalls.Load() != 2 || !strings.Contains(out, `"code":"ValidationError"`) {
		t.Fatalf("explicit incompatible project: expected exit 2 ValidationError with no mutation, got rc=%d calls=%d out=%s", rc, createCalls.Load(), out)
	}
	if strings.Contains(out, "--clear-project") {
		t.Fatalf("issue create suggestion must not mention --clear-project: %s", out)
	}
}

func TestIssueCreateTrashedOrArchivedParentReturnsConflict(t *testing.T) {
	for _, sc := range []struct {
		name       string
		trashed    string
		archivedAt string
	}{
		{"trashed", "true", `"2026-01-01T00:00:00Z"`},
		{"archived", "false", `"2026-01-01T00:00:00Z"`},
	} {
		t.Run(sc.name, func(t *testing.T) {
			var muts atomic.Int32
			serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
				switch {
				case strings.Contains(req.Query, "LookupTeam"):
					_, _ = w.Write([]byte(`{"data":{"team":{"id":"team-1","key":"ENG"}}}`))
				case strings.Contains(req.Query, "CreateIssue"):
					muts.Add(1)
					w.WriteHeader(500)
				default:
					_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"Parent","priority":0,"trashed":` + sc.trashed + `,"archivedAt":` + sc.archivedAt + `,"url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"team-1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
				}
			})
			rc, out, _ := runCLI("", "issue", "create", "--team", "ENG", "--parent", "ENG-1", "--title", "Child", "--json")
			if rc != 6 || muts.Load() != 0 || !strings.Contains(out, `"code":"ConflictError"`) {
				t.Fatalf("expected ConflictError exit 6 and 0 muts, got rc=%d muts=%d out=%s", rc, muts.Load(), out)
			}
		})
	}
}

func TestIssueGetTextDisplaysEstimate(t *testing.T) {
	for _, sc := range []struct {
		name         string
		estimateJSON string
		wantPresent  bool
		wantVal      string
	}{
		{"set", "5", true, "5"},
		{"zero", "0", true, "0"},
		{"null", "null", false, ""},
	} {
		t.Run(sc.name, func(t *testing.T) {
			serveLinear(t, func(w http.ResponseWriter, _ *http.Request, _ gqlRequest) {
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"Est issue","priority":2,"priorityLabel":"High","estimate":` + sc.estimateJSON + `,"url":"https://linear.app/kadoraba/issue/ENG-1","state":{"id":"s1","name":"Todo","type":"unstarted"},"team":{"id":"t1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
			})
			rc, out, errOut := runCLI("", "issue", "get", "ENG-1")
			if rc != 0 {
				t.Fatalf("rc=%d err=%s", rc, errOut)
			}
			hasEstimate := strings.Contains(out, "Estimate")
			if hasEstimate != sc.wantPresent {
				t.Fatalf("estimate presence=%v want %v; out:\n%s", hasEstimate, sc.wantPresent, out)
			}
			if sc.wantPresent && !strings.Contains(out, "Estimate") {
				t.Fatalf("missing Estimate label in:\n%s", out)
			}
			if sc.wantPresent {
				found := false
				for _, line := range strings.Split(out, "\n") {
					if strings.Contains(line, "Estimate") && strings.Contains(line, sc.wantVal) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("expected Estimate line containing %q, got:\n%s", sc.wantVal, out)
				}
			}
		})
	}
}

func TestIssueDelegateReadFilterCreateUpdateAndValidation(t *testing.T) {
	const (
		humanUUID       = "11111111-1111-4111-8111-111111111111"
		agentUUID       = "22222222-2222-4222-8222-222222222222"
		otherUUID       = "33333333-3333-4333-8333-333333333333"
		mentionOnlyUUID = "44444444-4444-4444-8444-444444444444"
		issue2ID        = "00000000-0000-4000-8000-000000000099"
	)

	var (
		mu              sync.Mutex
		delegates       = map[string]*string{testIssueUUID: nil, issue2ID: nil}
		createdDelegate any
		lastListFilter  map[string]any
		mutationCount   atomic.Int32
	)
	agentVal := agentUUID

	issueJSON := func(id, ident string, del *string) string {
		delJSON := "null"
		if del != nil && *del == agentUUID {
			delJSON = `{"id":"` + agentUUID + `","name":"Amp","displayName":"amp","email":"amp@example.com","app":true}`
		}
		return `{"id":"` + id + `","identifier":"` + ident + `","title":"Delegate test","priority":2,"priorityLabel":"High","url":"https://linear.app/kadoraba/issue/` + ident + `","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z","team":{"id":"t1","key":"ENG","name":"Eng"},"state":{"id":"s1","name":"Todo","type":"unstarted"},"assignee":{"id":"` + humanUUID + `","name":"Alex","displayName":"alex","email":"alex@example.com"},"delegate":` + delJSON + `,"creator":{"id":"` + humanUUID + `","name":"Alex","displayName":"alex"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}`
	}

	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(req.Query, "LookupTeam"):
			_, _ = w.Write([]byte(`{"data":{"team":{"id":"t1","key":"ENG"}}}`))
		case strings.Contains(req.Query, "LookupUser"):
			id, _ := req.Variables["id"].(string)
			switch id {
			case humanUUID:
				_, _ = w.Write([]byte(`{"data":{"user":{"id":"` + humanUUID + `","name":"Amp","displayName":"amp","email":"human@example.com","app":false,"isAssignable":true}}}`))
			case agentUUID:
				_, _ = w.Write([]byte(`{"data":{"user":{"id":"` + agentUUID + `","name":"Amp","displayName":"amp","email":"amp@example.com","app":true,"isAssignable":true}}}`))
			case mentionOnlyUUID:
				_, _ = w.Write([]byte(`{"data":{"user":{"id":"` + mentionOnlyUUID + `","name":"MentionBot","displayName":"mentionbot","email":"mention@example.com","app":true,"isAssignable":false}}}`))
			default:
				_, _ = w.Write([]byte(`{"data":{"user":null}}`))
			}
		case strings.Contains(req.Query, "UsersPage"):
			// Human "Amp" appears BEFORE agent "Amp"; delegate resolver must pick app:true.
			_, _ = w.Write([]byte(`{"data":{"users":{"nodes":[` +
				`{"id":"` + humanUUID + `","name":"Amp","displayName":"amp","email":"human@example.com","app":false,"isAssignable":true},` +
				`{"id":"` + otherUUID + `","name":"OnlyHuman","displayName":"onlyhuman","email":"only@example.com","app":false,"isAssignable":true},` +
				`{"id":"` + mentionOnlyUUID + `","name":"MentionBot","displayName":"mentionbot","email":"mention@example.com","app":true,"isAssignable":false},` +
				`{"id":"` + agentUUID + `","name":"Amp","displayName":"amp","email":"amp@example.com","app":true,"isAssignable":true}` +
				`],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "CreateIssue"):
			mutationCount.Add(1)
			inp, _ := req.Variables["input"].(map[string]any)
			createdDelegate = inp["delegateId"]
			_, _ = w.Write([]byte(`{"data":{"issueCreate":{"success":true,"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"Created","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}}}}`))
		case strings.Contains(req.Query, "UpdateIssue"):
			mutationCount.Add(1)
			id, _ := req.Variables["id"].(string)
			inp, _ := req.Variables["input"].(map[string]any)
			if raw, ok := inp["delegateId"]; ok {
				if raw == nil {
					delegates[id] = nil
				} else if s, ok := raw.(string); ok {
					cp := s
					delegates[id] = &cp
				}
			}
			ident := "ENG-1"
			if id == issue2ID {
				ident = "ENG-2"
			}
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + id + `","identifier":"` + ident + `","title":"Delegate test","priority":2,"updatedAt":"2026-01-03T00:00:00Z"}}}}`))
		case strings.Contains(req.Query, "ListIssues"):
			lastListFilter, _ = req.Variables["filter"].(map[string]any)
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issues":{"nodes":[` + issueJSON(testIssueUUID, "ENG-1", delegates[testIssueUUID]) + `}],"pageInfo":{"hasNextPage":false,"hasPreviousPage":false,"startCursor":null,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "SearchIssues"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"searchIssues":{"nodes":[` + issueJSON(testIssueUUID, "ENG-1", delegates[testIssueUUID]) + `}],"pageInfo":{"hasNextPage":false,"hasPreviousPage":false,"startCursor":null,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "GetIssue"):
			ref, _ := req.Variables["id"].(string)
			id, ident := testIssueUUID, "ENG-1"
			if ref == "ENG-2" || ref == issue2ID {
				id, ident = issue2ID, "ENG-2"
			}
			extra := ""
			if strings.Contains(req.Query, "fromDelegate") {
				extra = `,"history":{"nodes":[` +
					`{"id":"h1","createdAt":"2026-01-01T01:00:00Z","actor":{"id":"` + humanUUID + `","name":"Alex","displayName":"alex","email":"alex@example.com"},"fromDelegate":null,"toDelegate":{"id":"` + agentUUID + `","name":"Amp","displayName":"Amp"}},` +
					`{"id":"h2","createdAt":"2026-01-01T02:00:00Z","actor":{"id":"` + humanUUID + `","name":"Alex","displayName":"alex","email":"alex@example.com"},"fromDelegate":{"id":"` + agentUUID + `","name":"Amp","displayName":"Amp"},"toDelegate":null}` +
					`],"pageInfo":{"hasNextPage":false,"endCursor":null}}`
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":` + issueJSON(id, ident, delegates[id]) + extra + `}}}`))
		default:
			t.Fatalf("unexpected query: %s", req.Query)
		}
	})

	// 1. Mutex and empty-flag validation fail with exit 2 before any mutation.
	if rc, _, _ := runCLI("", "issue", "update", "ENG-1", "--delegate", "Amp", "--clear-delegate", "--json"); rc != 2 {
		t.Fatalf("expected mutex exit 2, got %d", rc)
	}
	if rc, _, _ := runCLI("", "issue", "create", "--team", "ENG", "--title", "T", "--delegate", "  ", "--json"); rc != 2 {
		t.Fatalf("expected empty delegate exit 2, got %d", rc)
	}
	if rc, _, _ := runCLI("", "issue", "list", "--id", "ENG-1", "--delegate", "Amp", "--json"); rc != 2 {
		t.Fatalf("expected batch+delegate exit 2, got %d", rc)
	}

	// 2. Human UUID, human-only name, and mention-only app (isAssignable: false) are rejected on writes with exit 2 and 0 mutations.
	if rc, out, _ := runCLI("", "issue", "create", "--team", "ENG", "--title", "T", "--delegate", humanUUID, "--json"); rc != 2 || !strings.Contains(out, `"code":"ValidationError"`) {
		t.Fatalf("expected human UUID rejected with exit 2, got rc=%d out=%s", rc, out)
	}
	if rc, out, _ := runCLI("", "issue", "create", "--team", "ENG", "--title", "T", "--delegate", "OnlyHuman", "--json"); rc != 2 || !strings.Contains(out, `"code":"ValidationError"`) {
		t.Fatalf("expected human-only name rejected with exit 2, got rc=%d out=%s", rc, out)
	}
	if rc, out, _ := runCLI("", "issue", "create", "--team", "ENG", "--title", "T", "--delegate", "MentionBot", "--json"); rc != 2 || !strings.Contains(out, `"code":"ValidationError"`) {
		t.Fatalf("expected mention-only app rejected on create with exit 2, got rc=%d out=%s", rc, out)
	}
	if rc, out, _ := runCLI("", "issue", "update", "ENG-1", "--delegate", mentionOnlyUUID, "--json"); rc != 2 || !strings.Contains(out, `"code":"ValidationError"`) {
		t.Fatalf("expected mention-only app UUID rejected on update with exit 2, got rc=%d out=%s", rc, out)
	}
	if mutationCount.Load() != 0 {
		t.Fatalf("expected 0 mutations after validation errors, got %d", mutationCount.Load())
	}
	// Read filter `issue list --delegate` still allows app:true even when isAssignable:false.
	if rc, _, errOut := runCLI("", "issue", "list", "--delegate", "MentionBot", "--json"); rc != 0 {
		t.Fatalf("expected issue list --delegate MentionBot to succeed, got rc=%d err=%s", rc, errOut)
	}
	if df, _ := lastListFilter["delegate"].(map[string]any); df == nil {
		t.Fatalf("expected delegate filter for MentionBot, got %#v", lastListFilter)
	} else if idf, _ := df["id"].(map[string]any); idf["eq"] != mentionOnlyUUID {
		t.Fatalf("expected filter.delegate.id.eq=%s, got %#v", mentionOnlyUUID, lastListFilter)
	}

	// 3. Name collision between human "Amp" and app "Amp" resolves to app UUID.
	rc, out, errOut := runCLI("", "issue", "create", "--team", "ENG", "--title", "T", "--delegate", "Amp", "--json")
	if rc != 0 || createdDelegate != agentUUID {
		t.Fatalf("issue create --delegate Amp failed: rc=%d delegateId=%v out=%s err=%s", rc, createdDelegate, out, errOut)
	}

	// 4. issue update --delegate Amp with --expect delegate= succeeds and updates state.
	rc, out, errOut = runCLI("", "issue", "update", "ENG-1", "--delegate", "Amp", "--expect", "delegate=", "--json")
	if rc != 0 || !strings.Contains(out, `"field":"delegate"`) || !strings.Contains(out, `"verdict":"write"`) {
		t.Fatalf("issue update --delegate failed: rc=%d out=%s err=%s", rc, out, errOut)
	}

	// 5. issue get text displays Delegate row; history displays delegate transitions.
	rc, out, errOut = runCLI("", "issue", "get", "ENG-1", "--include", "history")
	if rc != 0 {
		t.Fatalf("issue get --include history failed: rc=%d err=%s", rc, errOut)
	}
	for _, want := range []string{"Delegate:", "Amp", "delegate -> Amp", "delegate removed: Amp"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in issue get text output:\n%s", want, out)
		}
	}

	// 6. issue list --delegate Amp filters by app UUID and issue search includes delegate in JSON.
	rc, out, errOut = runCLI("", "issue", "list", "--delegate", "Amp", "--json")
	if rc != 0 || !strings.Contains(out, `"app":true`) {
		t.Fatalf("issue list --delegate failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
	delFilter, _ := lastListFilter["delegate"].(map[string]any)
	delIDFilter, _ := delFilter["id"].(map[string]any)
	if delIDFilter["eq"] != agentUUID {
		t.Fatalf("expected filter.delegate.id.eq=%s, got %#v", agentUUID, lastListFilter)
	}
	rc, out, errOut = runCLI("", "issue", "search", "Delegate", "--json")
	if rc != 0 || !strings.Contains(out, `"delegate":{"app":true`) && !strings.Contains(out, `"delegate":{"id":"`+agentUUID) {
		t.Fatalf("issue search missing delegate: rc=%d out=%s err=%s", rc, out, errOut)
	}

	// 7. --expect delegate= conflicts (exit 6) when already delegated; --expect-field delegate detects drift.
	rc, out, _ = runCLI("", "issue", "update", "ENG-1", "--clear-delegate", "--expect", "delegate=", "--json")
	if rc != 6 || !strings.Contains(out, `"code":"ConflictError"`) {
		t.Fatalf("expected ConflictError exit 6 for stale --expect delegate=, got rc=%d out=%s", rc, out)
	}
	basePath := filepath.Join(t.TempDir(), "base.json")
	rc, baseJSON, errOut := runCLI("", "issue", "get", "ENG-1", "--json")
	if rc != 0 {
		t.Fatalf("base get failed: rc=%d err=%s", rc, errOut)
	}
	if err := os.WriteFile(basePath, []byte(baseJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	delegates[testIssueUUID] = nil
	mu.Unlock()
	rc, out, _ = runCLI("", "issue", "update", "ENG-1", "--title", "New", "--base-file", basePath, "--expect-field", "delegate", "--json")
	if rc != 6 || !strings.Contains(out, `"code":"ConflictError"`) {
		t.Fatalf("expected ConflictError exit 6 for drifted --expect-field delegate, got rc=%d out=%s", rc, out)
	}

	// 8. Clear delegate when already nil is a no-op (effect: none); set then clear applies cleanly.
	beforeMuts := mutationCount.Load()
	rc, out, errOut = runCLI("", "issue", "update", "ENG-1", "--clear-delegate", "--json")
	if rc != 0 || !strings.Contains(out, `"effect":"none"`) || mutationCount.Load() != beforeMuts {
		t.Fatalf("expected no-op clear-delegate, got rc=%d muts=%d->%d out=%s err=%s", rc, beforeMuts, mutationCount.Load(), out, errOut)
	}
	mu.Lock()
	delegates[testIssueUUID] = &agentVal
	mu.Unlock()
	rc, out, errOut = runCLI("", "issue", "update", "ENG-1", "--clear-delegate", "--expect", "delegate="+agentUUID, "--json")
	if rc != 0 || !strings.Contains(out, `"effect":"applied"`) {
		t.Fatalf("expected clear-delegate applied, got rc=%d out=%s err=%s", rc, out, errOut)
	}

	// 9. Multi-ID batch update accepts --delegate with --jsonl.
	rc, out, errOut = runCLI("", "issue", "update", "ENG-1", "ENG-2", "--delegate", "Amp", "--jsonl")
	if rc != 0 {
		t.Fatalf("multi-ID --delegate failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"status":"completed"`) || !strings.Contains(lines[1], `"status":"completed"`) {
		t.Fatalf("unexpected multi-ID output:\n%s", out)
	}
}

func TestDetailTextViewEnhancements(t *testing.T) {
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "GetIssue("):
			extra := ""
			if strings.Contains(req.Query, "comments(") {
				extra += `,"comments":{"nodes":[` +
					`{"id":"c-reply","body":"Reply line 1\nReply line 2","quotedText":null,"createdAt":"2026-01-01T02:00:00Z","updatedAt":"2026-01-01T02:00:00Z","editedAt":null,"resolvedAt":null,"url":"","parent":{"id":"c-root-1"},"user":null,"externalUser":{"id":"e1","name":"Jane","displayName":"Jane (Slack)","email":"jane@example.com"},"botActor":null,"resolvingUser":null,"resolvingComment":null},` +
					`{"id":"c-root-2","body":"Later root\nwith \u001b[31mred\u001b[0m text","quotedText":"Quoted line 1\nQuoted \u001b[32mline 2","createdAt":"2026-01-01T03:00:00Z","updatedAt":"2026-01-01T03:00:00Z","editedAt":null,"resolvedAt":"2026-01-01T04:00:00Z","url":"","parent":null,"user":null,"externalUser":null,"botActor":{"id":"b1","name":"Amp","type":"oauthClient","subType":"amp","userDisplayName":null},"resolvingUser":null,"resolvingComment":null},` +
					`{"id":"c-root-1","body":"Earlier root line 1\nEarlier root line 2","quotedText":"Anchor snippet","createdAt":"2026-01-01T01:00:00Z","updatedAt":"2026-01-01T01:00:00Z","editedAt":null,"resolvedAt":null,"url":"","parent":null,"user":{"id":"u1","name":"Alice","displayName":"alice","email":"alice@example.com"},"externalUser":null,"botActor":null,"resolvingUser":null,"resolvingComment":null}` +
					`],"pageInfo":{"hasNextPage":false,"endCursor":null}}`
			}
			if strings.Contains(req.Query, "inverseRelations(") {
				extra += `,"relations":{"nodes":[` +
					`{"id":"r1","type":"blocks","relatedIssue":{"id":"i20","identifier":"ENG-20","title":"Open downstream","state":{"id":"s1","name":"Todo","type":"unstarted"}}},` +
					`{"id":"r2","type":"blocks","relatedIssue":{"id":"i21","identifier":"ENG-21","title":"Done downstream","state":{"id":"s2","name":"Done","type":"completed"}}},` +
					`{"id":"r3","type":"related","relatedIssue":{"id":"i22","identifier":"ENG-22","title":"Just related","state":{"id":"s1","name":"Todo","type":"unstarted"}}}` +
					`],"pageInfo":{"hasNextPage":false,"endCursor":null}},` +
					`"inverseRelations":{"nodes":[` +
					`{"id":"ir1","type":"blocks","issue":{"id":"i10","identifier":"ENG-10","title":"Active blocker","state":{"id":"s3","name":"In \u001b[31mProgress","type":"started"}}},` +
					`{"id":"ir2","type":"blocks","issue":{"id":"i11","identifier":"ENG-11","title":"Canceled blocker","state":{"id":"s4","name":"Canceled","type":"canceled"}}},` +
					`{"id":"ir3","type":"blocks","issue":{"id":"i12","identifier":"ENG-12","title":"Duplicate blocker","state":{"id":"s5","name":"Duplicate","type":"duplicate"}}}` +
					`],"pageInfo":{"hasNextPage":false,"endCursor":null}}`
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"Detail view","description":"Body text","priority":2,"priorityLabel":"High","url":"https://linear.app/kadoraba/issue/ENG-1/detail-view","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-05T00:00:00Z","team":{"id":"t1","key":"ENG","name":"Eng"},"state":{"id":"s1","name":"Todo","type":"unstarted"},"assignee":{"id":"u1","name":"Alice","displayName":"alice","email":"alice@example.com"},"creator":{"id":"u2","name":"Bob","displayName":"bob"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}` + extra + `}}}`))
		case strings.Contains(req.Query, "GetDocument("):
			extra := ""
			if strings.Contains(req.Query, "comments(") {
				extra = `,"comments":{"nodes":[` +
					`{"id":"dc-reply","body":"Doc reply body","quotedText":null,"archivedAt":null,"resolvedAt":null,"createdAt":"2026-01-02T01:00:00Z","updatedAt":"2026-01-02T01:00:00Z","user":null,"externalUser":null,"botActor":{"id":"b1","name":"Amp","type":"oauthClient","subType":"amp","userDisplayName":null},"parent":{"id":"dc-root"}},` +
					`{"id":"dc-root","body":"Doc root line 1\nDoc root line 2","quotedText":"Anchored doc text","archivedAt":null,"resolvedAt":"2026-01-02T02:00:00Z","createdAt":"2026-01-02T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z","user":{"id":"u1","name":"Jane Doe","displayName":"jane-docs"},"externalUser":null,"botActor":null,"parent":null}` +
					`],"pageInfo":{"hasNextPage":false,"endCursor":null}}`
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"document":{"id":"d1","slugId":"doc1","title":"Spec Doc","content":"Doc body","url":"https://linear.app/kadoraba/document/spec-doc-doc1","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z"` + extra + `}}}`))
		case strings.Contains(req.Query, "GetProject("):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"project":{"id":"p1","slugId":"proj1","name":"Alpha","description":"Short","content":"Long","url":"https://linear.app/kadoraba/project/alpha-proj1","status":{"id":"ps1","name":"Planned","type":"planned"},"lead":{"id":"u1","name":"Alice","displayName":"alice"}}}}`))
		case strings.Contains(req.Query, "GetInitiative("):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"initiative":{"id":"in1","slugId":"init1","name":"Q1","description":"Short","content":"Long","status":"Active","url":"https://linear.app/kadoraba/initiative/q1-init1","owner":{"id":"u1","name":"Alice","displayName":"alice"}}}}`))
		default:
			t.Fatalf("unexpected query: %s", req.Query)
		}
	})

	runWithMode := func(tty bool, noColor string, args ...string) (int, string, string) {
		t.Helper()
		t.Setenv("TERM", "xterm-256color")
		t.Setenv("NO_COLOR", noColor)
		var out, errBuf bytes.Buffer
		rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, tty)
		return rc, out.String(), errBuf.String()
	}

	// 1. Default `issue get` (pipe): shows Creator/Created/Updated, omits Blocked by/Blocks and footer.
	rc, out, errOut := runWithMode(false, "", "issue", "get", "ENG-1")
	if rc != 0 {
		t.Fatalf("default issue get failed: rc=%d err=%s", rc, errOut)
	}
	for _, want := range []string{"Creator:", "Bob", "Created:", "2026-01-01T00:00:00Z", "Updated:", "2026-01-05T00:00:00Z"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in default issue get:\n%s", want, out)
		}
	}
	for _, forbid := range []string{"Blocked by:", "Blocks:", "View this issue on Linear:", "\x1b"} {
		if strings.Contains(out, forbid) {
			t.Fatalf("did not expect %q in piped default issue get:\n%s", forbid, out)
		}
	}

	// 2. `issue get --include comments,relations` in pipe / NO_COLOR TTY / styled TTY.
	// 2a. Non-TTY pipe: threaded order, indented reply, quotedText, multiline body, [resolved], open blockers only, no footer, no added escapes.
	rc, pipeOut, errOut := runWithMode(false, "", "issue", "get", "ENG-1", "--include", "comments,relations")
	if rc != 0 {
		t.Fatalf("pipe issue get failed: rc=%d err=%s", rc, errOut)
	}
	for _, want := range []string{
		"Blocked by:", "ENG-10",
		"Blocks:", "ENG-20 (Todo)",
		"Comments (3)",
		"Alice · 2026-01-01T01:00:00Z  (c-root-1)",
		"  > Anchor snippet",
		"  Earlier root line 1",
		"  Earlier root line 2",
		"  Jane (Slack) · 2026-01-01T02:00:00Z  (c-reply)",
		"    Reply line 1",
		"    Reply line 2",
		"Amp · 2026-01-01T03:00:00Z  [resolved]  (c-root-2)",
		"  > Quoted line 1",
	} {
		if !strings.Contains(pipeOut, want) {
			t.Fatalf("pipe issue get missing %q:\n%s", want, pipeOut)
		}
	}
	if strings.Index(pipeOut, "c-root-1") > strings.Index(pipeOut, "c-reply") ||
		strings.Index(pipeOut, "c-reply") > strings.Index(pipeOut, "c-root-2") {
		t.Fatalf("expected chronological thread order (c-root-1 -> c-reply -> c-root-2):\n%s", pipeOut)
	}
	if strings.Index(pipeOut, "> Anchor snippet") > strings.Index(pipeOut, "Earlier root line 1") {
		t.Fatalf("expected quotedText above comment body:\n%s", pipeOut)
	}
	for _, closed := range []string{"ENG-11 (Canceled)", "ENG-12 (Duplicate)", "ENG-21 (Done)", "ENG-22 (Todo)"} {
		if strings.Contains(pipeOut, closed) {
			t.Fatalf("closed/non-blocking relation %q should not appear in blocking summary:\n%s", closed, pipeOut)
		}
	}
	if strings.Contains(pipeOut, "View this issue on Linear:") {
		t.Fatalf("pipe output must not include TTY footer:\n%s", pipeOut)
	}

	// 2b. NO_COLOR=1 TTY: includes plain footer, strips injected ESC sequences, emits zero ANSI/OSC-8.
	rc, noColorOut, errOut := runWithMode(true, "1", "issue", "get", "ENG-1", "--include", "comments,relations")
	if rc != 0 {
		t.Fatalf("NO_COLOR TTY issue get failed: rc=%d err=%s", rc, errOut)
	}
	if !strings.Contains(noColorOut, "View this issue on Linear: https://linear.app/kadoraba/issue/ENG-1/detail-view") {
		t.Fatalf("expected plain footer under NO_COLOR=1 TTY:\n%s", noColorOut)
	}
	if strings.ContainsAny(noColorOut, "\x1b\u009b") {
		t.Fatalf("expected zero escape sequences under NO_COLOR=1 TTY:\n%q", noColorOut)
	}
	if !strings.Contains(noColorOut, "\uFFFD[31m") {
		t.Fatalf("expected injected ESC control char replaced with U+FFFD under NO_COLOR=1 TTY:\n%q", noColorOut)
	}

	// 2c. Styled TTY: includes OSC-8 footer and strips injected ESC from remote content.
	rc, ttyOut, errOut := runWithMode(true, "", "issue", "get", "ENG-1", "--include", "comments,relations")
	if rc != 0 {
		t.Fatalf("styled TTY issue get failed: rc=%d err=%s", rc, errOut)
	}
	if !strings.Contains(ttyOut, "View this issue on Linear:") || !strings.Contains(ttyOut, "\x1b]8;;https://linear.app/kadoraba/issue/ENG-1/detail-view") {
		t.Fatalf("expected OSC-8 footer under styled TTY:\n%q", ttyOut)
	}
	if strings.Contains(ttyOut, "with \x1b[31mred") || strings.Contains(ttyOut, "Quoted \x1b[32mline 2") || strings.Contains(ttyOut, "In \x1b[31mProgress") {
		t.Fatalf("injected ESC sequences leaked into styled TTY output:\n%q", ttyOut)
	}

	// 3. `document get --include comments` threaded comments + quotedText + [resolved] + footer across modes.
	rc, docPipe, errOut := runWithMode(false, "", "document", "get", "d1", "--include", "comments")
	if rc != 0 {
		t.Fatalf("document get pipe failed: rc=%d err=%s", rc, errOut)
	}
	for _, want := range []string{
		"Comments (2)",
		"jane-docs · 2026-01-02T00:00:00Z  [resolved]  (dc-root)",
		"  > Anchored doc text",
		"  Doc root line 1",
		"  Doc root line 2",
		"  Amp · 2026-01-02T01:00:00Z  (dc-reply)",
		"    Doc reply body",
	} {
		if !strings.Contains(docPipe, want) {
			t.Fatalf("document get missing %q:\n%s", want, docPipe)
		}
	}
	if strings.Contains(docPipe, "View this document on Linear:") {
		t.Fatalf("piped document get must not include footer:\n%s", docPipe)
	}

	// 4. Footer matrix for project, document, initiative across styled TTY, NO_COLOR TTY, pipe.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"project", "get", "p1"}, "View this project on Linear: https://linear.app/kadoraba/project/alpha-proj1"},
		{[]string{"document", "get", "d1"}, "View this document on Linear: https://linear.app/kadoraba/document/spec-doc-doc1"},
		{[]string{"initiative", "get", "in1"}, "View this initiative on Linear: https://linear.app/kadoraba/initiative/q1-init1"},
	} {
		rc, pOut, errOut := runWithMode(false, "", tc.args...)
		if rc != 0 || strings.Contains(pOut, "View this ") || strings.Contains(pOut, "\x1b") {
			t.Fatalf("pipe %v unexpected: rc=%d err=%s out=%q", tc.args, rc, errOut, pOut)
		}
		rc, ncOut, errOut := runWithMode(true, "1", tc.args...)
		if rc != 0 || !strings.Contains(ncOut, tc.want) || strings.Contains(ncOut, "\x1b") {
			t.Fatalf("NO_COLOR TTY %v unexpected: rc=%d err=%s out=%q", tc.args, rc, errOut, ncOut)
		}
		rc, sOut, errOut := runWithMode(true, "", tc.args...)
		if rc != 0 || !strings.Contains(sOut, "View this ") || !strings.Contains(sOut, "\x1b]8;;") {
			t.Fatalf("styled TTY %v unexpected: rc=%d err=%s out=%q", tc.args, rc, errOut, sOut)
		}
	}

	// 5. Machine outputs (--json and --quiet) contain zero footer/escapes and preserve identical JSON values / quiet bytes.
	for _, args := range [][]string{
		{"issue", "get", "ENG-1", "--json"},
		{"issue", "get", "ENG-1", "--quiet"},
		{"document", "get", "d1", "--include", "comments", "--json"},
		{"project", "get", "p1", "--json"},
		{"initiative", "get", "in1", "--json"},
	} {
		rc1, outPipe, err1 := runWithMode(false, "", args...)
		rc2, outTTY, err2 := runWithMode(true, "", args...)
		if rc1 != 0 || rc2 != 0 {
			t.Fatalf("%v failed: rc=(%d,%d) err=(%q,%q)", args, rc1, rc2, err1, err2)
		}
		if strings.Contains(outTTY, "View this ") || strings.Contains(outTTY, "\x1b") {
			t.Fatalf("%v leaked footer/escape on TTY: %q", args, outTTY)
		}
		if slices.Contains(args, "--quiet") {
			if outPipe != outTTY {
				t.Fatalf("%v quiet output differed: pipe=%q tty=%q", args, outPipe, outTTY)
			}
			continue
		}
		var vPipe, vTTY any
		if err := json.Unmarshal([]byte(outPipe), &vPipe); err != nil {
			t.Fatalf("%v pipe invalid JSON: %v\n%s", args, err, outPipe)
		}
		if err := json.Unmarshal([]byte(outTTY), &vTTY); err != nil {
			t.Fatalf("%v tty invalid JSON: %v\n%s", args, err, outTTY)
		}
		bPipe, _ := json.Marshal(vPipe)
		bTTY, _ := json.Marshal(vTTY)
		if string(bPipe) != string(bTTY) {
			t.Fatalf("%v JSON semantic mismatch:\npipe=%s\ntty=%s", args, bPipe, bTTY)
		}
	}
}
