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

	"github.com/jihuanshe/linear/internal/markdown"
)

func TestIssueAttachUnconfirmedReturnsUnknownWithAssetURL(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusOK)
			return
		}
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "fileUpload"):
			_, _ = w.Write([]byte(`{"data":{"fileUpload":{"success":true,"uploadFile":{"assetUrl":"https://uploads.linear.app/org/a/f.txt","uploadUrl":"` + srvURL + `/put","contentType":"text/plain","filename":"f.txt","size":3,"headers":[]}}}}`))
		case strings.Contains(body.Query, "attachmentCreate"):
			_, _ = w.Write([]byte(`{"data":{"attachmentCreate":{"success":false,"attachment":null}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"iss-1","identifier":"ENG-1","title":"T","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"team-1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	fp := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(fp, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"issue", "attach", "ENG-1", fp, "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 7 {
		t.Fatalf("expected exit 7 (unknown), got rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
	var env struct {
		Effect string `json:"effect"`
		Error  struct {
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil || env.Effect != "unknown" || env.Error.Details["assetUrl"] != "https://uploads.linear.app/org/a/f.txt" {
		t.Fatalf("expected effect=unknown with assetUrl, got %s", out.String())
	}
}

func TestIssueAttachURLRejectsInvalidInputAndMissingReceiptID(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "attachmentLinkURL") {
			_, _ = w.Write([]byte(`{"data":{"attachmentLinkURL":{"success":true,"attachment":{"id":"","url":"https://example.com"}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"iss-1","identifier":"ENG-1","title":"T","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"team-1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	for _, args := range [][]string{
		{"issue", "attach", "ENG-1", "https://", "--json"},
		{"issue", "attach", "ENG-1", "https://example.com", "--public=false", "--json"},
	} {
		out.Reset()
		errBuf.Reset()
		rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != 2 || hits.Load() != 0 {
			t.Fatalf("%v: expected offline exit 2 with 0 hits, got rc=%d hits=%d", args, rc, hits.Load())
		}
	}

	out.Reset()
	errBuf.Reset()
	rc := Run([]string{"issue", "attach", "ENG-1", "https://example.com", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 8 || !strings.Contains(out.String(), `"effect":"applied"`) {
		t.Fatalf("expected exit 8 (applied, receipt lacks id) for empty attachment id, got rc=%d stdout=%s", rc, out.String())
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
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LINEAR_KEYRING_BACKEND", "disabled")
	var out, errBuf bytes.Buffer
	if rc := Run([]string{"issue", "list", "--id", "ENG-0", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 {
		t.Fatalf("unauthenticated ENG-0: expected rc=2, got %d stdout=%s", rc, out.String())
	}
}

func TestCommentUpdateValidationBackoffAndUnresolveIdempotence(t *testing.T) {
	const cid = "3a000000-0000-4000-8000-000000000001"
	var readCount, mutCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "commentUpdate"):
			mutCount.Add(1)
			_, _ = w.Write([]byte(`{"data":{"commentUpdate":{"success":true,"comment":{"id":"` + cid + `","updatedAt":"2026-01-01T00:00:00Z","editedAt":"2026-01-01T00:00:00Z"}}}}`))
		case strings.Contains(body.Query, "commentUnresolve"):
			mutCount.Add(1)
			_, _ = w.Write([]byte(`{"data":{"commentUnresolve":{"success":true,"comment":{"id":"` + cid + `","resolvedAt":null}}}}`))
		default:
			n := readCount.Add(1)
			text := "old"
			if n >= 3 {
				text = "new"
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"comment":{"id":"` + cid + `","body":"` + text + `","resolvedAt":null,"resolvingComment":null,"parent":null,"issue":{"id":"iss-1"}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	// Unknown --if-match field rejected offline.
	if rc := Run([]string{"issue", "comment", "update", cid, "--body", "new", "--if-match", "bogus=tok", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 {
		t.Fatalf("expected rc=2 for unknown --if-match, got %d", rc)
	}
	// Whitespace-only body rejected with 0 mutations.
	out.Reset()
	if rc := Run([]string{"issue", "comment", "update", cid, "--body", "   \n ", "--unprotected", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 || mutCount.Load() != 0 {
		t.Fatalf("expected rc=2 and 0 muts for blank body, got rc=%d muts=%d", rc, mutCount.Load())
	}
	// Already-open comment unresolve is idempotent no-op (0 mutations).
	out.Reset()
	if rc := Run([]string{"issue", "comment", "resolve", strings.ToUpper(cid), "--reopen", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 0 || mutCount.Load() != 0 || !strings.Contains(out.String(), `"effect":"none"`) {
		t.Fatalf("expected idempotent unresolve effect=none, got rc=%d muts=%d out=%s", rc, mutCount.Load(), out.String())
	}
	// Stale first read-back retries via readBackWaits and succeeds.
	readCount.Store(0)
	out.Reset()
	if rc := Run([]string{"issue", "comment", "update", cid, "--body", "new", "--unprotected", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 0 || mutCount.Load() != 1 {
		t.Fatalf("expected retry verification success, got rc=%d muts=%d out=%s", rc, mutCount.Load(), out.String())
	}
}

func TestFavoriteAddDeferredFolderCreationConflictAndAuthPropagation(t *testing.T) {
	var folderCreated atomic.Int32
	var returnAuthErr atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "CreateFavFolder"):
			folderCreated.Add(1)
			_, _ = w.Write([]byte(`{"data":{"favoriteCreate":{"success":true,"favorite":{"id":"f-new","folderName":"New"}}}}`))
		case strings.Contains(body.Query, "favorites("):
			_, _ = w.Write([]byte(`{"data":{"favorites":{"nodes":[
				{"id":"fav-1","type":"issue","title":"ENG-1","issue":{"id":"iss-1","identifier":"ENG-1"},"parent":{"id":"f-1","folderName":"Existing"}}
			],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		default:
			if returnAuthErr.Load() {
				_, _ = w.Write([]byte(`{"errors":[{"message":"Authentication required","extensions":{"code":"AUTHENTICATION_ERROR"}}]}`))
				return
			}
			if strings.Contains(body.Query, "ENG-999") {
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":null}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"iss-1","identifier":"ENG-1","title":"T","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"t1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	// Already favorited in "Existing" folder -> passing --folder New returns exit 6 without creating folder.
	rc := Run([]string{"favorite", "add", "ENG-1", "--folder", "New", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 6 || folderCreated.Load() != 0 {
		t.Fatalf("expected conflict rc=6 and 0 folders created, got rc=%d folders=%d out=%s", rc, folderCreated.Load(), out.String())
	}

	// Non-NotFound error in bare target lookup propagates exit 4 instead of NotFound exit 3.
	returnAuthErr.Store(true)
	out.Reset()
	rc = Run([]string{"favorite", "add", "4a000000-0000-4000-8000-000000000001", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 4 || folderCreated.Load() != 0 {
		t.Fatalf("expected auth error rc=4, got rc=%d out=%s", rc, out.String())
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

func TestMarkdownDoubleBacktickAutolinkAndBoldEdgeCases(t *testing.T) {
	// Double-backtick code span containing a bare single backtick and a domain must stay exact (not autolinked).
	in1 := "Run ``curl -I ` example.com`` now."
	if got := markdown.Compare(in1, "Run ``curl -I ` [example.com](http://example.com)`` now."); got == markdown.Exact || got == markdown.Normalized {
		t.Fatalf("mutated text inside double-backtick code span must be Different, got %v", got)
	}
	// Double-backtick code span spanning lines with ** inside must not be treated as bold outside code.
	in2 := "Use ``foo\n**bar**`` here."
	if got := markdown.Compare(in2, in2); got != markdown.Exact {
		t.Fatalf("identical multiline double-backtick span should be Exact, got %v", got)
	}
}

func TestIssueListExternalAttachmentURLAndPreAuthURLNumberValidation(t *testing.T) {
	// 1. Pre-auth validation for --url and --url-file - with ENG-0 returns exit 2 without credentials.
	t.Setenv("LINEAR_API_KEY", "")
	_ = os.Unsetenv("LINEAR_API_KEY")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LINEAR_KEYRING_BACKEND", "disabled")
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
		"--url", "https://linear.app/other-org/issue/ENG-1",
		"--json",
	}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
	if extQueries.Load() != 2 {
		t.Fatalf("expected 2 external URL queries (foreign Linear URL must not trigger attachment lookup), got %d", extQueries.Load())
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
	if len(resp.Resolutions) != 3 || resp.Resolutions[0].Status != "found" || resp.Resolutions[1].Status != "not_found" || resp.Resolutions[2].Status != "not_found" {
		t.Fatalf("unexpected resolutions: %+v", resp.Resolutions)
	}
}

func TestConfigIssueCreateAssignSelfAutoAccepted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")
	t.Setenv("LINEAR_ISSUE_CREATE_ASSIGN_SELF", "auto")

	var out, errBuf bytes.Buffer
	if rc := Run([]string{"issue", "list", "--limit", "1", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 0 {
		t.Fatalf("expected rc=0 with issue_create_assign_self=auto, got %d stdout=%s", rc, out.String())
	}
	t.Setenv("LINEAR_ISSUE_CREATE_ASSIGN_SELF", "invalid-val")
	out.Reset()
	if rc := Run([]string{"issue", "list", "--limit", "1", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 {
		t.Fatalf("expected rc=2 with invalid issue_create_assign_self, got %d stdout=%s", rc, out.String())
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

func TestFavoriteAddNDJSONReceiptIncludesNewlyCreatedFolderEffect(t *testing.T) {
	run := func(existingFolder bool, wantEffect string, wantExit int) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(body.Query, "favorites("):
				if existingFolder {
					_, _ = w.Write([]byte(`{"data":{"favorites":{"nodes":[{"id":"f-1","type":"folder","folderName":"Review"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
				} else {
					_, _ = w.Write([]byte(`{"data":{"favorites":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
				}
			case strings.Contains(body.Query, "CreateFavFolder"):
				_, _ = w.Write([]byte(`{"data":{"favoriteCreate":{"success":true,"favorite":{"id":"f-new","folderName":"Review"}}}}`))
			case strings.Contains(body.Query, "AddFavorite"):
				_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"Forbidden","extensions":{"code":"FORBIDDEN"}}]}`))
			default:
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"iss-1","identifier":"ENG-1","title":"T","priority":0,"url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"t1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
			}
		}))
		defer srv.Close()
		t.Setenv("LINEAR_API_KEY", "test-key")
		t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")
		var out, errBuf bytes.Buffer
		rc := Run([]string{"favorite", "add", "ENG-1", "--folder", "Review", "--jsonl"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != wantExit {
			t.Fatalf("existingFolder=%v: got rc=%d want %d stdout=%s stderr=%s", existingFolder, rc, wantExit, out.String(), errBuf.String())
		}
		var row struct {
			Status string `json:"status"`
			Effect string `json:"effect"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &row); err != nil {
			t.Fatalf("unmarshal NDJSON line %q: %v", out.String(), err)
		}
		if row.Status != "failed" || row.Effect != wantEffect {
			t.Fatalf("existingFolder=%v: got status=%q effect=%q, want failed/%s", existingFolder, row.Status, row.Effect, wantEffect)
		}
	}
	run(false, "applied", 8)
	run(true, "none", 4)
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
