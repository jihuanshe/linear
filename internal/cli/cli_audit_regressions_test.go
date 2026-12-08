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

func TestIssueLinkRejectsEmptyHostURLAndMissingReceiptID(t *testing.T) {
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
	rc := Run([]string{"issue", "link", "ENG-1", "https://", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 2 || hits.Load() != 0 {
		t.Fatalf("expected offline exit 2 with 0 hits, got rc=%d hits=%d", rc, hits.Load())
	}

	out.Reset()
	errBuf.Reset()
	rc = Run([]string{"issue", "link", "ENG-1", "https://example.com", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 7 {
		t.Fatalf("expected exit 7 for empty attachment id, got rc=%d stdout=%s", rc, out.String())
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
	if rc := Run([]string{"issue", "comment", "unresolve", strings.ToUpper(cid), "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 0 || mutCount.Load() != 0 || !strings.Contains(out.String(), `"effect":"none"`) {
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
