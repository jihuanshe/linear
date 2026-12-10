package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/jihuanshe/linear/internal/schemautil"
	"github.com/vektah/gqlparser/v2"
)

func TestBundledGuidesMatchLiveCommandTree(t *testing.T) {
	root := &Root{}
	p, err := kong.New(root, kong.Name("linear"))
	if err != nil {
		t.Fatalf("kong.New: %v", err)
	}
	guides, err := loadBundledGuides()
	if err != nil {
		t.Fatalf("loadBundledGuides: %v", err)
	}
	if len(guides) != 5 {
		t.Fatalf("expected 5 bundled guides, got %d", len(guides))
	}
	byName := map[string]bool{}
	for _, g := range guides {
		byName[g.Name] = true
		if len(g.Commands) == 0 {
			t.Errorf("guide %q has empty commands list", g.Name)
		}
		for _, cmd := range g.Commands {
			if _, _, err := buildUsageDoc(p.Model.Node, strings.Fields(cmd), true); err != nil {
				t.Errorf("guide %q references unknown command %q: %v", g.Name, cmd, err)
			}
		}
	}
	guideRefRe := regexp.MustCompile("`linear guide ([a-z0-9-]+)`")
	for _, g := range guides {
		for _, m := range guideRefRe.FindAllStringSubmatch(g.Body, -1) {
			if !byName[m[1]] {
				t.Errorf("guide %q references missing guide %q", g.Name, m[1])
			}
		}
	}
}

func TestBareRootAndDomainTextNavigation(t *testing.T) {
	for _, args := range [][]string{{}, {"issue"}, {"issue", "comment"}, {"project"}, {"schema"}} {
		var out, errBuf bytes.Buffer
		rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != 0 {
			t.Errorf("Run(%v) = %d, want 0; stderr=%s", args, rc, errBuf.String())
		}
		if strings.TrimSpace(out.String()) == "" {
			t.Errorf("Run(%v) produced empty stdout", args)
		}
		if errBuf.Len() != 0 {
			t.Errorf("Run(%v) unexpected stderr: %s", args, errBuf.String())
		}
	}
	var out, errBuf bytes.Buffer
	rc := Run([]string{"issue", "typo"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 2 || errBuf.Len() == 0 {
		t.Fatalf("expected exit 2 with stderr for typo, got rc=%d stderr=%q", rc, errBuf.String())
	}
}

func TestSpillPreservesExistingDirPermissions(t *testing.T) {
	base := t.TempDir()
	shared := filepath.Join(base, "shared")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(shared, 0o755)

	var out, errBuf bytes.Buffer
	rc := Run([]string{"version", "--json", "--spill", shared}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("spill existing dir rc=%d stderr=%s", rc, errBuf.String())
	}
	info, err := os.Stat(shared)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("existing spill dir mode changed to %o, want 0755", info.Mode().Perm())
	}
	var sum struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	finfo, err := os.Stat(sum.Path)
	if err != nil {
		t.Fatal(err)
	}
	if finfo.Mode().Perm() != 0o600 {
		t.Fatalf("spill file mode = %o, want 0600", finfo.Mode().Perm())
	}

	// Brand-new spill directory is created as 0700.
	fresh := filepath.Join(base, "fresh")
	out.Reset()
	errBuf.Reset()
	rc = Run([]string{"version", "--json", "--spill", fresh}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("spill fresh dir rc=%d stderr=%s", rc, errBuf.String())
	}
	freshInfo, err := os.Stat(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if freshInfo.Mode().Perm() != 0o700 {
		t.Fatalf("fresh spill dir mode = %o, want 0700", freshInfo.Mode().Perm())
	}
}

func TestTrailingJSONGarbageRejected(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	for _, args := range [][]string{
		{"api", "{ viewer { id } }", "--vars", "{} broken"},
		{"api", "{ viewer { id } }", "--vars", "{} {}"},
		{"issue", "list", "--filter", "{} broken", "--json"},
	} {
		var out, errBuf bytes.Buffer
		rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != 2 {
			t.Errorf("Run(%v) rc=%d, want 2; stdout=%s", args, rc, out.String())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests, got %d", hits.Load())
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

	// `issue list --url` distinguishes foreign vs active workspace URLs.
	out.Reset()
	errBuf.Reset()
	rc = Run([]string{
		"issue", "list",
		"--url", "https://linear.app/other-org/issue/ENG-1",
		"--url", "https://linear.app/kadoraba/issue/ENG-1",
		"--json",
	}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("issue list --url rc=%d stderr=%s", rc, errBuf.String())
	}
	var env struct {
		Nodes       []map[string]any `json:"nodes"`
		Resolutions []map[string]any `json:"resolutions"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Nodes) != 1 || env.Resolutions[0]["status"] != "not_found" || env.Resolutions[1]["status"] != "found" {
		t.Fatalf("unexpected url resolutions: nodes=%d res=%#v", len(env.Nodes), env.Resolutions)
	}
}

func TestRawAPIMutationEffectPreservedOnOutputFailure(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true}}}`))
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	dirTarget := t.TempDir()
	var out, errBuf bytes.Buffer
	rc := Run([]string{"api", `mutation { issueUpdate(id: "x", input: {}) { success } }`, "--unprotected", "--output", dirTarget}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 8 || hits.Load() != 1 {
		t.Fatalf("expected exit 8 (1 request), got rc=%d hits=%d stdout=%s", rc, hits.Load(), out.String())
	}
	var env map[string]any
	if err := json.Unmarshal(out.Bytes(), &env); err != nil || env["effect"] != "applied" {
		t.Fatalf("expected effect=applied JSON envelope, got %s", out.String())
	}
}

func TestOAuthMutationPlainText401ReturnsAuthError(t *testing.T) {
	var mutCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok1","token_type":"Bearer","expires_in":3600}`))
		case "/oauth/revoke":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			mutCount.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("Unauthorized"))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "")
	_ = os.Unsetenv("LINEAR_API_KEY")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LINEAR_KEYRING_BACKEND", "disabled")
	t.Setenv("LINEAR_CLIENT_ID", "cid")
	t.Setenv("LINEAR_CLIENT_SECRET", "csec")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"api", `mutation { issueDelete(id: "x") { success } }`, "--unprotected"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 4 || mutCount.Load() != 1 {
		t.Fatalf("expected rc=4 mut=1, got rc=%d mut=%d stdout=%s stderr=%s", rc, mutCount.Load(), out.String(), errBuf.String())
	}
	var env struct {
		OK    bool `json:"ok"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil || env.OK || env.Error.Code != "AuthError" {
		t.Fatalf("expected JSON AuthError envelope, got %s", out.String())
	}
}

func TestMutationSubfieldErrorWithNullDataReturnsUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "commentCreate") {
			_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"Cannot return null for non-nullable field Comment.url","path":["commentCreate","comment","url"]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":{"id":"20000000-0000-4000-8000-000000000001","identifier":"ENG-1","title":"T","priority":0,"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"issue", "comment", "add", "ENG-1", "--body", "hi", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 7 {
		t.Fatalf("expected exit 7 (effect=unknown), got rc=%d stdout=%s", rc, out.String())
	}
	var env map[string]any
	if err := json.Unmarshal(out.Bytes(), &env); err != nil || env["effect"] != "unknown" {
		t.Fatalf("expected effect=unknown, got %s", out.String())
	}
}

func TestProjectIncrementalLabelsUseNativeMutations(t *testing.T) {
	const projID = "30000000-0000-4000-8000-000000000001"
	const lblOld = "32000000-0000-4000-8000-000000000001"
	const lblNew = "32000000-0000-4000-8000-000000000002"
	const lblQA = "32000000-0000-4000-8000-000000000003"

	labels := []string{lblOld}
	var usedProjectUpdate, usedAdd, usedRemove atomic.Int32
	var snapReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "projectAddLabel"):
			usedAdd.Add(1)
			// Simulate concurrent collaborator adding `qa` right before our incremental mutation.
			if !slices.Contains(labels, lblQA) {
				labels = append(labels, lblQA)
			}
			lid := body.Variables["labelId"].(string)
			if !slices.Contains(labels, lid) {
				labels = append(labels, lid)
			}
			_, _ = w.Write([]byte(`{"data":{"projectAddLabel":{"success":true,"project":{"id":"` + projID + `","slugId":"p1","name":"P"}}}}`))
		case strings.Contains(body.Query, "projectRemoveLabel"):
			usedRemove.Add(1)
			lid := body.Variables["labelId"].(string)
			labels = slices.DeleteFunc(labels, func(x string) bool { return x == lid })
			_, _ = w.Write([]byte(`{"data":{"projectRemoveLabel":{"success":true,"project":{"id":"` + projID + `","slugId":"p1","name":"P"}}}}`))
		case strings.Contains(body.Query, "projectUpdate"):
			usedProjectUpdate.Add(1)
			w.WriteHeader(500)
		default:
			snapReads.Add(1)
			nodes := make([]map[string]string, 0, len(labels))
			for _, id := range labels {
				nodes = append(nodes, map[string]string{"id": id})
			}
			nb, _ := json.Marshal(nodes)
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"project":{"id":"` + projID + `","slugId":"p1","name":"P","description":"","content":"","labels":{"nodes":` + string(nb) + `,"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"project", "update", projID, "--add-label", lblNew, "--remove-label", lblOld, "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("project incremental labels rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
	if usedProjectUpdate.Load() != 0 || usedAdd.Load() != 1 || usedRemove.Load() != 1 {
		t.Fatalf("mutations: update=%d add=%d remove=%d", usedProjectUpdate.Load(), usedAdd.Load(), usedRemove.Load())
	}
	if !slices.Contains(labels, lblQA) || !slices.Contains(labels, lblNew) || slices.Contains(labels, lblOld) {
		t.Fatalf("concurrent label qa lost or delta wrong: %v", labels)
	}
}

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

func TestCommentResolveValidatesThreadAndIdempotence(t *testing.T) {
	const rootID = "c0000000-0000-4000-8000-000000000001"
	const reply1 = "c0000000-0000-4000-8000-000000000002"
	const reply2 = "c0000000-0000-4000-8000-000000000003"
	const otherID = "c0000000-0000-4000-8000-000000000009"
	resolved := false
	resolvedBy := ""
	var muts, reqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "commentResolve") {
			muts.Add(1)
			resolved = true
			if v, ok := body.Variables["resolvingCommentId"].(string); ok {
				resolvedBy = v
			}
			_, _ = w.Write([]byte(`{"data":{"commentResolve":{"success":true,"comment":{"id":"` + rootID + `","resolvedAt":"2026-01-01T00:00:00Z","resolvingComment":{"id":"` + resolvedBy + `"}}}}}`))
			return
		}
		id, _ := body.Variables["id"].(string)
		switch id {
		case rootID:
			ra := "null"
			rcObj := "null"
			if resolved {
				ra = `"2026-01-01T00:00:00Z"`
				if resolvedBy != "" {
					rcObj = `{"id":"` + resolvedBy + `"}`
				}
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"comment":{"id":"` + rootID + `","body":"root","resolvedAt":` + ra + `,"issue":{"id":"i1","identifier":"ENG-1"},"parent":null,"resolvingComment":` + rcObj + `}}}`))
		case reply1, reply2:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"comment":{"id":"` + id + `","body":"reply","resolvedAt":null,"issue":{"id":"i1","identifier":"ENG-1"},"parent":{"id":"` + rootID + `"},"resolvingComment":null}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"comment":{"id":"` + otherID + `","body":"other","resolvedAt":null,"issue":{"id":"i2","identifier":"ENG-2"},"parent":null,"resolvingComment":null}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	run := func(args ...string) (int, string) {
		var out, errBuf bytes.Buffer
		return Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false), out.String()
	}
	if rc, _ := run("issue", "comment", "resolve", rootID, "--resolving-comment", "", "--json"); rc != 2 || reqs.Load() != 0 {
		t.Fatalf("empty resolving comment should exit 2 with 0 reqs, got rc=%d reqs=%d", rc, reqs.Load())
	}
	if rc, _ := run("issue", "comment", "resolve", rootID, "--resolving-comment", rootID, "--json"); rc != 2 || muts.Load() != 0 {
		t.Fatalf("self resolving comment should exit 2, got rc=%d muts=%d", rc, muts.Load())
	}
	if rc, _ := run("issue", "comment", "resolve", rootID, "--resolving-comment", otherID, "--json"); rc != 2 || muts.Load() != 0 {
		t.Fatalf("other issue comment should exit 2, got rc=%d muts=%d", rc, muts.Load())
	}
	if rc, _ := run("issue", "comment", "resolve", rootID, "--resolving-comment", reply1, "--json"); rc != 0 || muts.Load() != 1 {
		t.Fatalf("valid resolve failed: rc=%d muts=%d", rc, muts.Load())
	}
	// Repeating with same conclusion is idempotent (effect=none, 0 extra mutations).
	if rc, body := run("issue", "comment", "resolve", rootID, "--resolving-comment", reply1, "--json"); rc != 0 || muts.Load() != 1 || !strings.Contains(body, `"effect":"none"`) {
		t.Fatalf("repeat same resolve: rc=%d muts=%d body=%s", rc, muts.Load(), body)
	}
	// Changing conclusion on already-resolved thread is rejected with 0 extra mutations.
	if rc, _ := run("issue", "comment", "resolve", rootID, "--resolving-comment", reply2, "--json"); rc != 2 || muts.Load() != 1 {
		t.Fatalf("different conclusion on resolved thread: rc=%d muts=%d", rc, muts.Load())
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

func TestDomainGetIncludeRendersTextSectionsAndNewMutationsValidate(t *testing.T) {
	schema, err := schemautil.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range issueConnections {
		if _, errs := gqlparser.LoadQuery(schema, c.continuationQuery()); len(errs) > 0 {
			t.Errorf("issue.%s continuation query failed schema validation: %v", c.field, errs)
		}
	}
	for name, q := range map[string]string{
		"projectAddLabel":    projectAddLabelMutation,
		"projectRemoveLabel": projectRemoveLabelMutation,
	} {
		if _, errs := gqlparser.LoadQuery(schema, q); len(errs) > 0 {
			t.Errorf("%s failed schema validation: %v", name, errs)
		}
	}
	if !strings.Contains(buildIssueSelection(map[string]bool{"history": true}), "includeArchived: true") {
		t.Fatal("history query must pass includeArchived: true")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "GetProject"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"o1","name":"K","urlKey":"k"},"project":{"id":"p1","slugId":"ps1","name":"Proj","description":"d","content":"c","url":"u","status":{"id":"s1","name":"Active","type":"started"},"teams":{"nodes":[{"id":"t1","key":"ENG","name":"TeamOne"}],"pageInfo":{"hasNextPage":true,"endCursor":"tc1"}},"projectUpdates":{"nodes":[{"id":"u1","body":"ProjUpd","health":"onTrack","createdAt":"2026-01-01","user":{"displayName":"alice"}}],"pageInfo":{"hasNextPage":false,"endCursor":null}},"issues":{"nodes":[{"id":"i1","identifier":"ENG-7","title":"ProjIssue","state":{"name":"Todo","type":"unstarted"}}],"pageInfo":{"hasNextPage":false,"endCursor":null}},"labels":{"nodes":[{"id":"l1","name":"ProjLabel","color":"#fff"}],"pageInfo":{"hasNextPage":false,"endCursor":null}},"projectMilestones":{"nodes":[{"id":"m1","name":"ProjMile","status":"next","targetDate":"2026-02-01"}],"pageInfo":{"hasNextPage":false,"endCursor":null}},"documents":{"nodes":[{"id":"d1","slugId":"ds1","title":"ProjDoc","updatedAt":"2026-01-01"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(body.Query, "Cont") && strings.Contains(body.Query, "teams("):
			_, _ = w.Write([]byte(`{"data":{"project":{"teams":{"nodes":[{"id":"t2","key":"OPS","name":"TeamTwo"}],"pageInfo":{"hasNextPage":false,"endCursor":"tc2"}}}}}`))
		case strings.Contains(body.Query, "GetInitiative"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"o1","name":"K","urlKey":"k"},"initiative":{"id":"in1","slugId":"is1","name":"Init","status":"Active","description":"d","content":"c","url":"u","projects":{"nodes":[{"id":"p1","slugId":"ps1","name":"InitProj","status":{"name":"Active","type":"started"}}],"pageInfo":{"hasNextPage":false,"endCursor":null}},"initiativeUpdates":{"nodes":[{"id":"iu1","body":"InitUpd","health":"onTrack","createdAt":"2026-01-01","user":{"displayName":"bob"}}],"pageInfo":{"hasNextPage":false,"endCursor":null}},"documents":{"nodes":[{"id":"d2","slugId":"ds2","title":"InitDoc","updatedAt":"2026-01-01"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(body.Query, "GetDocument"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"o1","name":"K","urlKey":"k"},"document":{"id":"d1","slugId":"ds1","title":"Doc","content":"c","url":"u","updatedAt":"2026-01-01","comments":{"nodes":[{"id":"c1","body":"DocComment","createdAt":"2026-01-01","resolvedAt":null,"user":{"displayName":"eve"}}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	checkContains := func(args []string, wants ...string) {
		t.Helper()
		var out, errBuf bytes.Buffer
		rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != 0 {
			t.Fatalf("%v rc=%d stderr=%s", args, rc, errBuf.String())
		}
		for _, w := range wants {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%v output missing %q:\n%s", args, w, out.String())
			}
		}
	}
	checkContains([]string{"project", "get", "p1", "--full"}, "TeamOne", "TeamTwo", "ProjUpd", "ENG-7", "ProjLabel", "ProjMile", "ProjDoc")
	checkContains([]string{"initiative", "get", "in1", "--full"}, "InitProj", "InitUpd", "InitDoc")
	checkContains([]string{"document", "get", "d1", "--full"}, "DocComment")
}

func TestEntityMetaKeepsEmptyOrganizationName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"","urlKey":"k"},"issue":{"id":"20000000-0000-4000-8000-000000000001","identifier":"ENG-1","title":"T","priority":0,"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	if rc := Run([]string{"issue", "get", "ENG-1", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 0 {
		t.Fatalf("rc=%d stderr=%s", rc, errBuf.String())
	}
	var env struct {
		Meta struct {
			Organization map[string]any `json:"organization"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if name, ok := env.Meta.Organization["name"]; !ok || name != "" {
		t.Fatalf(`meta.organization must keep "name":"", got %s`, out.String())
	}
}
