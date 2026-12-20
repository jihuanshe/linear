package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alecthomas/kong"
	"github.com/charmbracelet/x/ansi"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/editor"
	"github.com/jihuanshe/linear/internal/keyring"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/schemautil"
	"github.com/jihuanshe/linear/internal/ui"
	"github.com/vektah/gqlparser/v2"
)

func TestRunReleasesSignalWatcher(t *testing.T) {
	watchersBefore := countSignalWatchers()
	for range 50 {
		if rc := Run([]string{"version", "--json"}, BuildInfo{}, strings.NewReader(""), io.Discard, io.Discard, false); rc != 0 {
			t.Fatalf("version failed with exit code %d", rc)
		}
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && countSignalWatchers() > watchersBefore {
		time.Sleep(time.Millisecond)
	}
	if watchersAfter := countSignalWatchers(); watchersAfter != watchersBefore {
		t.Fatalf("signal watchers grew from %d to %d", watchersBefore, watchersAfter)
	}
}

func countSignalWatchers() int {
	var stacks bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&stacks, 2)
	return strings.Count(stacks.String(), "created by github.com/jihuanshe/linear/internal/cli.Run in goroutine")
}

// TestEmbeddedGraphQLQueriesValidateAgainstSchema enforces Defense #2: every
// static GraphQL query/mutation string literal inside internal/cli/*.go and
// every parameterized template instantiation validates cleanly against the
// embedded graphql/schema.graphql.
func TestEmbeddedGraphQLQueriesValidateAgainstSchema(t *testing.T) {
	schema, err := schemautil.Load()
	if err != nil {
		t.Fatalf("load embedded schema: %v", err)
	}

	docs := map[string]string{
		"rateLimitQuery":           rateLimitQuery,
		"whoamiQuery":              whoamiQuery,
		"issueGetQuery":            issueGetQuery(nil),
		"issueUpdateMutation":      issueUpdateMutation,
		"issueSearchQuery":         issueSearchQuery,
		"issueCreateMutation":      issueCreateMutation,
		"issueDeleteMutation":      issueDeleteMutation,
		"projectListQuery":         projectListQuery,
		"projectUpdateMutation":    projectUpdateMutation,
		"initiativeListQuery":      initiativeListQuery,
		"initiativeUpdateMutation": initiativeUpdateMutation,
		"documentListQuery":        documentListQuery,
		"documentCreateMutation":   documentCreateMutation,
		"documentUpdateMutation":   documentUpdateMutation,
		"teamListQuery":            teamListQuery,
		"teamStatesQuery":          teamStatesQuery,
		"labelListQuery":           labelListQuery,
		"fileUploadMutation":       fileUploadMutation,
		"issueGetFull": `query GetIssueFull($id: String!) {
  organization { id name urlKey }
  issue(id: $id) { ` + buildIssueSelection(map[string]bool{
			"comments": true, "history": true, "relations": true,
			"attachments": true, "documents": true, "children": true,
		}) + ` }
}`,
		"projectGetFull": `query GetProject($id: String!) {
  organization { id name urlKey }
  project(id: $id) {
    id slugId name description content url startDate targetDate color icon health createdAt updatedAt archivedAt trashed
    status { id name type color }
    lead { id name displayName email }
    teams(first: 50) { nodes { id key name } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }
    projectUpdates(first: 50) { nodes { id slugId body health url createdAt updatedAt user { id name displayName } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }
    issues(first: 50) { nodes { id identifier title priority url state { id name type } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }
    labels(first: 50) { nodes { id name color } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }
    projectMilestones(first: 50) { nodes { id name targetDate status description } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }
    documents(first: 50) { nodes { id slugId title url updatedAt } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }
  }
}`,
		"initiativeGetFull": `query GetInitiative($id: String!) {
  organization { id name urlKey }
  initiative(id: $id) {
    id slugId name description content url status targetDate color icon createdAt updatedAt archivedAt trashed
    owner { id name displayName email }
    projects(first: 50) { nodes { id slugId name url status { id name type } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }
    initiativeUpdates(first: 50) { nodes { id slugId body health url createdAt updatedAt user { id name displayName } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }
    documents(first: 50) { nodes { id slugId title url updatedAt } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }
  }
}`,
		"documentGetFull": `query GetDocument($id: String!) {
  organization { id name urlKey }
  document(id: $id) {
    id slugId title content icon color url createdAt updatedAt archivedAt trashed
    project { id slugId name }
    issue { id identifier title }
    initiative { id slugId name }
    creator { id name displayName }
    comments(first: 50) { nodes { id body quotedText archivedAt resolvedAt createdAt updatedAt user { id name displayName } parent { id } } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } }
  }
}`,
		"usersWithTeams": `query ListUsers($first: Int, $after: String, $includeDisabled: Boolean) {
  organization { id name urlKey }
  users(first: $first, after: $after, includeDisabled: $includeDisabled) {
    nodes {
      id name displayName email active admin guest app isMe isAssignable disableReason lastSeen url createdAt updatedAt
      teams(first: 50) { nodes { id key name } pageInfo { hasNextPage endCursor } }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`,
		"projectSnapFull": `query ProjectSnap($id: String!) {
  organization { id name urlKey }
  project(id: $id) {
    id slugId name description content startDate targetDate archivedAt trashed
    status { id name }
    lead { id name email }
    teams(first: 100) { nodes { id } pageInfo { hasNextPage endCursor } }
    labels(first: 100) { nodes { id } pageInfo { hasNextPage endCursor } }
  }
}`,
	}

	// Also auto-scan every non-template inline raw GraphQL literal in internal/cli/*.go.
	goFiles, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob *.go: %v", err)
	}
	fset := token.NewFileSet()
	for _, gf := range goFiles {
		if strings.HasSuffix(gf, "_test.go") {
			continue
		}
		fileAST, pErr := parser.ParseFile(fset, gf, nil, 0)
		if pErr != nil {
			t.Fatalf("parse %s: %v", gf, pErr)
		}
		ast.Inspect(fileAST, func(n ast.Node) bool {
			bl, ok := n.(*ast.BasicLit)
			if !ok || bl.Kind != token.STRING {
				return true
			}
			val, uErr := strconv.Unquote(bl.Value)
			if uErr != nil {
				return true
			}
			trim := strings.TrimSpace(val)
			if !(strings.HasPrefix(trim, "query ") || strings.HasPrefix(trim, "mutation ")) || !strings.Contains(trim, "{") {
				return true
			}
			if strings.Contains(trim, "%s") || strings.Contains(trim, "%d") {
				return true
			}
			pos := fset.Position(bl.Pos())
			key := gf + ":" + strconv.Itoa(pos.Line)
			docs[key] = trim
			return true
		})
	}

	for name, doc := range docs {
		if _, errs := gqlparser.LoadQuery(schema, doc); len(errs) > 0 {
			t.Errorf("document %s failed schema validation: %v", name, errs)
		}
	}
	if len(docs) < 35 {
		t.Fatalf("expected at least 35 validated GraphQL documents, got %d", len(docs))
	}
}

// TestCanonicalLeafCountAndMetadataParity asserts SPEC.md section 2:
// exact 45 total leaves (44 excluding `usage`), valid `outputs` tags on every
// leaf, and zero `<domain> usage` subcommands.
func TestCanonicalLeafCountAndMetadataParity(t *testing.T) {
	root := &Root{}
	p, err := kong.New(root, kong.Name("linear"))
	if err != nil {
		t.Fatalf("kong.New: %v", err)
	}
	allLeaves := collectAllLeaves(p.Model.Node, true)
	if len(allLeaves) != 45 {
		paths := make([]string, 0, len(allLeaves))
		for _, l := range allLeaves {
			p, _ := l["path"].(string)
			paths = append(paths, p)
		}
		t.Fatalf("expected 45 total leaves (incl. usage), got %d: %v", len(allLeaves), paths)
	}
	publicLeaves := collectAllLeaves(p.Model.Node, false)
	if len(publicLeaves) != 44 {
		t.Fatalf("expected 44 leaves excluding usage, got %d", len(publicLeaves))
	}
	for _, lf := range allLeaves {
		if cp, _ := lf["path"].(string); cp != "linear usage" && strings.HasSuffix(cp, " usage") {
			t.Errorf("unexpected domain-level usage subcommand: %s", cp)
		}
	}
	// Every leaf declares its output modes on its Kong command field.
	var checkLeaves func(n *kong.Node)
	checkLeaves = func(n *kong.Node) {
		if subs := visibleSubcommands(n); len(subs) > 0 || n.Type != kong.CommandNode {
			for _, ch := range n.Children {
				checkLeaves(ch)
			}
			return
		}
		modes := leafCapability(n).OutputModes
		for _, m := range modes {
			if !slices.Contains([]string{"text", "json", "jsonl", "raw", "quiet"}, m) {
				t.Errorf("%s: invalid output mode %q in `outputs` tag", nodePath(n), m)
			}
		}
	}
	checkLeaves(p.Model.Node)

	// Verify `linear usage --summary --json` reports 44 leaves and examples.
	var out, errBuf bytes.Buffer
	rc := Run([]string{"usage", "--summary", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("usage --summary exit=%d stderr=%s", rc, errBuf.String())
	}
	var sum struct {
		Contract  int `json:"contract"`
		LeafCount int `json:"leafCount"`
		Examples  struct {
			WriteSuccess        map[string]any `json:"writeSuccess"`
			VerificationFailure map[string]any `json:"verificationFailure"`
		} `json:"examples"`
	}
	if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if sum.Contract != 2 || sum.LeafCount != 44 {
		t.Fatalf("unexpected summary: contract=%d leafCount=%d", sum.Contract, sum.LeafCount)
	}
	if sum.Examples.WriteSuccess["effect"] != "applied" || sum.Examples.VerificationFailure["effect"] != "applied" {
		t.Fatalf("missing expected receipt examples: %+v", sum.Examples)
	}
}

// TestOfflineCommandsNeverLoadConfig places a broken `.linear.toml` in a temp
// directory and confirms offline metadata/schema/guide commands still exit 0.
func TestOfflineCommandsNeverLoadConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".linear.toml"), []byte("broken = [unterminated"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	cmds := [][]string{
		{"--version"},
		{"version", "--json"},
		{"guide", "--list"},
		{"guide", "--json"},
		{"guide", "core", "--toc", "--json"},
		{"usage", "--json"},
		{"usage", "--summary", "--json"},
		{"schema"},
		{"schema", "Issue", "--json"},
		{"schema", "--search", "Priority", "--json"},
		{"schema", "Query.issues", "--json"},
		{"-j"},
		{"issue", "-j"},
		{"favorite", "-j"},
	}
	for _, args := range cmds {
		var out, errBuf bytes.Buffer
		rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != 0 {
			t.Errorf("offline command %v failed with rc=%d stderr=%s", args, rc, errBuf.String())
		}
		if out.Len() == 0 {
			t.Errorf("offline command %v produced empty stdout", args)
		}
	}
	for _, args := range [][]string{
		{"schema", "Issue", "--search", "Priority"},
		{"schema", "--limit", "5"},
		{"schema", ""},
		{"schema", "--search", ""},
		{"schema", "--search="},
	} {
		var out, errBuf bytes.Buffer
		if rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 {
			t.Errorf("%v: want exit 2, got %d", args, rc)
		}
	}
}

func TestUIWidthAndNoColor(t *testing.T) {
	if got := ui.Width("中文A"); got != 5 {
		t.Fatalf("ui.Width(中文A) = %d, want 5", got)
	}
	if got := ui.Width("\x1b[32mDone\x1b[0m"); got != 4 {
		t.Fatalf("ui.Width(ansi Done) = %d, want 4", got)
	}
	padded := ui.PadRight("中文", 6)
	if ui.Width(padded) != 6 {
		t.Fatalf("ui.Width(padded) = %d, want 6 (%q)", ui.Width(padded), padded)
	}
	trunc := ui.Truncate("中文测试字符串", 5)
	if ui.Width(trunc) > 5 {
		t.Fatalf("ui.Width(trunc) = %d > 5 (%q)", ui.Width(trunc), trunc)
	}

	t.Setenv("NO_COLOR", "1")
	s := ui.NewStyle(true)
	var buf bytes.Buffer
	s.RenderTable(&buf, []string{"KEY", "STATE", "TITLE"}, [][]string{
		{"ENG-1", s.StatusBadge("completed", "Done"), s.Link("https://example.com", "测试标题")},
	}, []int{8, 12, 20})
	if strings.Contains(buf.String(), "\x1b") {
		t.Fatalf("expected zero ANSI/OSC escapes with NO_COLOR=1, got %q", buf.String())
	}

	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	sDumb := ui.NewStyle(true)
	if strings.Contains(sDumb.Bold("hi"), "\x1b") {
		t.Fatalf("expected zero ANSI escapes with TERM=dumb")
	}

	t.Setenv("TERM", "xterm-256color")
	sPlain := ui.NewStyle(false)
	if strings.Contains(sPlain.Link("https://example.com", "x"), "\x1b") {
		t.Fatalf("expected zero OSC-8 escapes when stdout is not a TTY")
	}

	// Issue URLs carry UTF-8 title slugs; byte 0x9C inside 看 must not end the
	// hyperlink early and count the rest of the URL as column width.
	sTTY := ui.NewStyle(true)
	buf.Reset()
	sTTY.RenderTable(&buf, []string{"ID", "TITLE"}, [][]string{
		{sTTY.Link("https://linear.app/acme/issue/ENG-1/fix", "ENG-1"), "a"},
		{sTTY.Link("https://linear.app/acme/issue/ENG-2/查看日志-and-more", "ENG-2"), "b"},
	}, nil)
	var cols []int
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n")[1:] {
		plain := ansi.Strip(line)
		cols = append(cols, ui.Width(plain[:strings.LastIndex(plain, " ")+1]))
	}
	if len(cols) != 2 || cols[0] != cols[1] || cols[0] != len("ENG-1")+2 {
		t.Fatalf("TITLE column misaligned: starts at %v\n%q", cols, buf.String())
	}
}

func TestEditorSplitCommandAndVisualFallback(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{`code --wait`, []string{"code", "--wait"}},
		{`"/path with spaces/my editor" --flag 'a b'`, []string{"/path with spaces/my editor", "--flag", "a b"}},
		{`vim -c "set tw=72"`, []string{"vim", "-c", "set tw=72"}},
	}
	for _, tc := range cases {
		got, err := editor.SplitCommand(tc.in)
		if err != nil {
			t.Fatalf("SplitCommand(%q) error: %v", tc.in, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("SplitCommand(%q) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{`"unterminated`, `'unterminated`, `trailing\`} {
		if _, err := editor.SplitCommand(bad); err == nil {
			t.Errorf("expected SplitCommand(%q) to fail", bad)
		}
	}
}

func TestDownloadAuthHeaderTrustBoundary(t *testing.T) {
	for _, u := range []string{"https://uploads.linear.app/a/b", "https://public.linear.app/x", "https://files.linear.app/z"} {
		parsed, _ := url.Parse(u)
		if !isTrustedLinearAssetURL(parsed) {
			t.Errorf("expected trusted URL: %s", u)
		}
	}
	for _, u := range []string{"http://uploads.linear.app/a", "https://evil-linear.app/a", "https://example.com/a", "http://127.0.0.1:8080/a"} {
		parsed, _ := url.Parse(u)
		if isTrustedLinearAssetURL(parsed) {
			t.Errorf("expected untrusted URL: %s", u)
		}
	}

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hello-asset"))
	}))
	defer srv.Close()

	dst := filepath.Join(t.TempDir(), "out.txt")
	t.Setenv("LINEAR_API_KEY", "secret-must-not-leak")
	var out, errBuf bytes.Buffer
	rc := Run([]string{"download", srv.URL + "/file.txt", "-o", dst, "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("download exit=%d stderr=%s", rc, errBuf.String())
	}
	if gotAuth != "" {
		t.Fatalf("leaked Authorization header %q to untrusted host", gotAuth)
	}
	raw, err := os.ReadFile(dst)
	if err != nil || string(raw) != "hello-asset" {
		t.Fatalf("downloaded file mismatch: %q err=%v", string(raw), err)
	}
}

func TestDownloadReturnsSignalWhenDispatchIsCanceled(t *testing.T) {
	dispatchCtx, cancelDispatch := context.WithCancel(t.Context())
	cancelDispatch()
	rt := &Runtime{
		Root:        &Root{},
		DispatchCtx: dispatchCtx,
		InflightCtx: t.Context(),
		Timeout:     time.Second,
		Stdout:      io.Discard,
		Stderr:      io.Discard,
	}
	err := (&DownloadCmd{URL: "http://127.0.0.1:1/asset"}).Run(rt)
	ce := clierr.As(err)
	if ce.ExitCode() != 130 {
		t.Fatalf("download exit code = %d, want 130: %v", ce.ExitCode(), err)
	}
}

func TestUploadNoAuthHeaderAndNoRedirect(t *testing.T) {
	var putAuth, putSigned string
	var putBody []byte
	var redirectMode atomic.Bool
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/put-slot" {
			putAuth = r.Header.Get("Authorization")
			putSigned = r.Header.Get("x-signed-hdr")
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(r.Body)
			putBody = buf.Bytes()
			if redirectMode.Load() {
				w.Header().Set("Location", srvURL+"/elsewhere")
				w.WriteHeader(http.StatusTemporaryRedirect)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"fileUpload":{"success":true,"uploadFile":{"assetUrl":"https://uploads.linear.app/org/u1/u1","uploadUrl":"` + srvURL + `/put-slot","contentType":"text/plain","filename":"a.txt","size":5,"headers":[{"key":"x-signed-hdr","value":"sig123"},{"key":"Authorization","value":"should-strip"}]}}}}`))
	}))
	defer srv.Close()
	srvURL = srv.URL

	src := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LINEAR_API_KEY", "lin_api_secret")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	var out, errBuf bytes.Buffer
	rc := Run([]string{"upload", src, "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("upload exit=%d stderr=%s", rc, errBuf.String())
	}
	if putAuth != "" {
		t.Fatalf("upload PUT leaked Authorization header: %q", putAuth)
	}
	if putSigned != "sig123" || string(putBody) != "hello" {
		t.Fatalf("unexpected PUT signed=%q body=%q", putSigned, string(putBody))
	}
	if strings.Contains(out.String(), "/put-slot") {
		t.Fatalf("upload output leaked presigned uploadUrl: %s", out.String())
	}
	if !strings.Contains(out.String(), `"ok":true`) || !strings.Contains(out.String(), `"effect":"applied"`) || !strings.Contains(out.String(), `"assetUrl"`) {
		t.Fatalf("upload --json must emit write receipt envelope, got: %s", out.String())
	}

	// Redirect on PUT must be refused with effect=unknown (exit 7).
	redirectMode.Store(true)
	out.Reset()
	errBuf.Reset()
	rc = Run([]string{"upload", src, "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 7 {
		t.Fatalf("expected exit 7 on PUT redirect, got %d stdout=%s", rc, out.String())
	}
}

func TestInitiativeContinuationNeverRefetchesContent(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		queries = append(queries, body.Query)
		w.Header().Set("Content-Type", "application/json")
		if len(queries) == 1 {
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"initiative":{"id":"init-1","slugId":"i1","name":"Init","description":"d","content":"HUGE","url":"https://linear.app/k/initiative/i1","status":"Active","projects":{"nodes":[{"id":"p1","slugId":"ps1","name":"P1","url":"u1","status":{"id":"s1","name":"Active","type":"started"}}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}},"documents":{"nodes":[{"id":"d1","slugId":"ds1","title":"D1","url":"ud1","updatedAt":"2026-01-01T00:00:00Z"}],"pageInfo":{"hasNextPage":false,"endCursor":"dc1"}}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"initiative":{"projects":{"nodes":[{"id":"p2","slugId":"ps2","name":"P2","url":"u2","status":{"id":"s1","name":"Active","type":"started"}}],"pageInfo":{"hasNextPage":false,"endCursor":"c2"}}}}}`))
	}))
	defer srv.Close()

	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")
	var out, errBuf bytes.Buffer
	rc := Run([]string{"initiative", "get", "init-1", "--include", "projects,documents", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 0 {
		t.Fatalf("initiative get exit=%d stderr=%s", rc, errBuf.String())
	}
	if len(queries) != 2 {
		t.Fatalf("expected 2 queries (initial + projects continuation), got %d", len(queries))
	}
	if strings.Contains(queries[1], "content") {
		t.Fatalf("continuation query must NOT re-fetch content: %s", queries[1])
	}
	if strings.Contains(queries[1], "documents") {
		t.Fatalf("continuation query must NOT re-query finished documents connection: %s", queries[1])
	}
	var env struct {
		Data struct {
			Projects struct {
				Nodes []map[string]any `json:"nodes"`
			} `json:"projects"`
		} `json:"data"`
	}
	_ = json.Unmarshal(out.Bytes(), &env)
	if len(env.Data.Projects.Nodes) != 2 {
		t.Fatalf("expected 2 merged projects, got %d", len(env.Data.Projects.Nodes))
	}
}

func TestIssueUpdateVariablesAndFinalNarrowRead(t *testing.T) {
	const issueUUID = "20000000-0000-4000-8000-000000000001"
	const teamUUID = "0c000000-0000-4000-8000-000000000001"
	const stateBacklog = "0d000000-0000-4000-8000-000000000001"
	const stateDone = "0d000000-0000-4000-8000-000000000005"

	// 1. Assert exact wire variables: resolved UUID, explicit null, empty string, no omitted keys.
	var capturedVars map[string]any
	var updated atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "mutation UpdateIssue") {
			capturedVars = body.Variables
			updated.Store(true)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + issueUUID + `","identifier":"ENG-1","title":"T","priority":0,"updatedAt":"2026-01-01T00:00:01Z"}}}}`))
			return
		}
		desc := `"old"`
		est := `5`
		if updated.Load() {
			desc = `""`
			est = `null`
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":{"id":"` + issueUUID + `","identifier":"ENG-1","title":"T","description":` + desc + `,"priority":0,"estimate":` + est + `,"updatedAt":"2026-01-01T00:00:00Z","team":{"id":"` + teamUUID + `","key":"ENG","name":"Eng"},"state":{"id":"` + stateBacklog + `","name":"Backlog","type":"backlog"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	}))
	defer srv.Close()

	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")
	var out, errBuf bytes.Buffer
	code := Run([]string{"issue", "update", "ENG-1", "--body", "", "--clear-estimate", "--unprotected", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if code != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if capturedVars["id"] != issueUUID {
		t.Fatalf("mutation id = %v, want resolved UUID %s", capturedVars["id"], issueUUID)
	}
	inp := capturedVars["input"].(map[string]any)
	if len(inp) != 2 {
		t.Fatalf("expected exactly 2 input keys, got %#v", inp)
	}
	if v, ok := inp["description"]; !ok || v != "" {
		t.Fatalf("description = %#v, want empty string", v)
	}
	if v, ok := inp["estimate"]; !ok || v != nil {
		t.Fatalf("estimate = %#v (present=%v), want explicit null", v, ok)
	}

	// 2. Concurrent edit during state lookup must be caught by final narrow read (exit 6, 0 mutations).
	var readCount, mutCount atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "mutation ") {
			mutCount.Add(1)
			w.WriteHeader(500)
			return
		}
		if strings.Contains(body.Query, "TeamStates") {
			_, _ = w.Write([]byte(`{"data":{"team":{"states":{"nodes":[{"id":"` + stateDone + `","name":"Done"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
			return
		}
		n := readCount.Add(1)
		title := "Initial"
		if n >= 2 {
			title = "EditedConcurrently"
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":{"id":"` + issueUUID + `","identifier":"ENG-1","title":"` + title + `","description":"x","priority":0,"updatedAt":"2026-01-01T00:00:00Z","team":{"id":"` + teamUUID + `","key":"ENG","name":"Eng"},"state":{"id":"` + stateBacklog + `","name":"Backlog","type":"backlog"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	}))
	defer srv2.Close()

	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv2.URL+"/graphql")
	out.Reset()
	errBuf.Reset()
	code = Run([]string{"issue", "update", "ENG-1", "--state", "Done", "--expect", "title=Initial", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if code != 6 {
		t.Fatalf("expected conflict exit 6, got %d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if mutCount.Load() != 0 {
		t.Fatalf("expected 0 mutations on drift, got %d", mutCount.Load())
	}
	if readCount.Load() != 2 {
		t.Fatalf("expected initial read + final narrow read = 2, got %d", readCount.Load())
	}
}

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
	useTempConfig(t)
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

func TestInvalidIssueCreateAssignSelfEnvRejectedBeforeRequests(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")
	t.Setenv("LINEAR_ISSUE_CREATE_ASSIGN_SELF", "invalid-val")

	var out, errBuf bytes.Buffer
	if rc := Run([]string{"issue", "list", "--limit", "1", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false); rc != 2 {
		t.Fatalf("expected rc=2 with invalid LINEAR_ISSUE_CREATE_ASSIGN_SELF, got %d stdout=%s", rc, out.String())
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("expected no requests before rejecting the environment value, got %d", n)
	}
}

func TestUISanitizeTerminalControlChars(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	// TTY styled card: remote title/body control sequences are replaced with U+FFFD,
	// while the CLI's own bold/OSC-8 styling remains intact.
	sTTY := ui.NewStyle(true)
	var buf bytes.Buffer
	sTTY.RenderCard(
		&buf,
		"ENG-1  bad\x1b]0;pwned\x07title\x9b2J",
		"https://linear.app/acme/issue/ENG-1/ok",
		[][2]string{{"State", sTTY.StatusBadge("started", "In\x1b[31mProgress")}},
		"line1\r\nline2\x1b[2J\x07\tindented\rbang",
	)
	out := buf.String()
	if strings.Contains(out, "\x1b]0;pwned") || strings.Contains(out, "\x1b[2J") || strings.Contains(out, "\x1b[31m") || strings.Contains(out, "\x9b2J") {
		t.Fatalf("injected terminal control sequence leaked to TTY output: %q", out)
	}
	if !strings.Contains(out, "\uFFFD") {
		t.Fatalf("expected U+FFFD replacement in sanitized TTY output: %q", out)
	}
	if !strings.Contains(out, "\x1b[1m") || !strings.Contains(out, "\x1b]8;;https://linear.app/acme/issue/ENG-1/ok") {
		t.Fatalf("expected CLI bold and OSC-8 link preserved: %q", out)
	}

	// NO_COLOR=1 on a TTY still sanitizes every cell unconditionally.
	t.Setenv("NO_COLOR", "1")
	sNoColor := ui.NewStyle(true)
	buf.Reset()
	sNoColor.RenderTable(&buf, []string{"TITLE"}, [][]string{{"hi\x1b[31mred\x1b[0m\x9bK"}}, nil)
	if strings.Contains(buf.String(), "\x1b") || strings.Contains(buf.String(), "\x9b") {
		t.Fatalf("NO_COLOR TTY output leaked control sequence: %q", buf.String())
	}

	// Piped output (!TTY) keeps multiline body bytes untouched.
	sPipe := ui.NewStyle(false)
	buf.Reset()
	rawBody := "plain\x1b[31mraw\x1b[0m"
	sPipe.RenderCard(&buf, "Title", "", nil, rawBody)
	if !strings.Contains(buf.String(), rawBody) {
		t.Fatalf("piped output should preserve raw body, got %q", buf.String())
	}
}

func TestCommentBotActorAndExternalUser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "GetComment("):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Acme","urlKey":"acme"},"comment":{"id":"c-bot","body":"Automated note","quotedText":null,"url":"https://linear.app/acme/issue/ENG-1#comment-c-bot","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z","editedAt":null,"resolvedAt":null,"archivedAt":null,"issue":{"id":"i1","identifier":"ENG-1","archivedAt":null,"trashed":false},"parent":null,"user":null,"externalUser":null,"botActor":{"id":"b1","name":"Amp","type":"oauthClient","subType":"amp","userDisplayName":"Alex"},"resolvingUser":null,"resolvingComment":null}}}`))
		case strings.Contains(req.Query, "GetDocument("):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Acme","urlKey":"acme"},"document":{"id":"d1","slugId":"d1","title":"Doc","content":"body","url":"https://linear.app/acme/document/d1","updatedAt":"2026-01-01T00:00:00Z","comments":{"nodes":[{"id":"c-mem","body":"Member comment","quotedText":null,"archivedAt":null,"resolvedAt":null,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z","user":{"id":"u1","name":"Jane Doe","displayName":"jane-docs"},"externalUser":null,"botActor":null,"parent":null},{"id":"c-ext","body":"Slack comment","quotedText":null,"archivedAt":null,"resolvedAt":null,"createdAt":"2026-01-02T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z","user":null,"externalUser":{"id":"e1","name":"Jane Doe","displayName":"Jane (Slack)","email":"jane@example.com"},"botActor":null,"parent":null}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Acme","urlKey":"acme"},"issue":{"id":"i1","identifier":"ENG-1","title":"T","priority":0,"priorityLabel":"None","url":"https://linear.app/acme/issue/ENG-1","team":{"id":"t1","key":"ENG","name":"Eng"},"state":{"id":"s1","name":"Todo","type":"unstarted"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}},"comments":{"nodes":[{"id":"c-bot","body":"From bot","quotedText":null,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z","editedAt":null,"resolvedAt":null,"url":"","parent":null,"user":null,"externalUser":null,"botActor":{"id":"b1","name":"Amp","type":"oauthClient","subType":"amp","userDisplayName":null},"resolvingUser":null,"resolvingComment":null},{"id":"c-ext","body":"From Slack","quotedText":null,"createdAt":"2026-01-02T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z","editedAt":null,"resolvedAt":null,"url":"","parent":null,"user":null,"externalUser":{"id":"e1","name":"Jane Doe","displayName":"Jane (Slack)","email":"jane@example.com"},"botActor":null,"resolvingUser":null,"resolvingComment":null}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	for _, tc := range []struct {
		args  []string
		wants []string
	}{
		{[]string{"issue", "get", "ENG-1", "--include", "comments"}, []string{"Amp", "Jane (Slack)"}},
		{[]string{"issue", "get", "ENG-1", "--include", "comments", "--json"}, []string{`"botActor"`, `"externalUser"`, `"oauthClient"`}},
		{[]string{"issue", "comment", "get", "c-bot"}, []string{"Author:", "Amp"}},
		{[]string{"document", "get", "d1", "--include", "comments"}, []string{"jane-docs", "Jane (Slack)"}},
	} {
		var out, errBuf bytes.Buffer
		rc := Run(tc.args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != 0 {
			t.Fatalf("%v rc=%d stderr=%s", tc.args, rc, errBuf.String())
		}
		for _, w := range tc.wants {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%v output missing %q:\n%s", tc.args, w, out.String())
			}
		}
	}
}

type unavailableKeyring struct{}

func (unavailableKeyring) Available(context.Context) bool { return false }
func (unavailableKeyring) Get(context.Context, string) (string, bool, error) {
	return "", false, keyring.ErrUnsupported
}
func (unavailableKeyring) Set(context.Context, string, string) error { return keyring.ErrUnsupported }
func (unavailableKeyring) Delete(context.Context, string) error      { return keyring.ErrUnsupported }

type loginKeyring struct {
	secret string
	onSet  func()
}

func (*loginKeyring) Available(context.Context) bool { return true }
func (k *loginKeyring) Get(context.Context, string) (string, bool, error) {
	return k.secret, k.secret != "", nil
}
func (k *loginKeyring) Set(_ context.Context, _ string, secret string) error {
	k.secret = secret
	if k.onSet != nil {
		k.onSet()
		k.onSet = nil
	}
	return nil
}
func (k *loginKeyring) Delete(context.Context, string) error {
	k.secret = ""
	return nil
}

func TestAuthLoginRestoresKeyringWhenInventorySaveFails(t *testing.T) {
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, _ gqlRequest) {
		_, _ = io.WriteString(w, `{"data":{"organization":{"urlKey":"demo"}}}`)
	})
	for _, tc := range []struct{ name, previous string }{{"new", ""}, {"existing without default", "old-key"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := useTempConfig(t)
			path := filepath.Join(dir, "linear", "credentials.toml")
			if tc.previous != "" {
				cf := keyring.CredentialsFile{Path: path, Workspaces: []string{"demo"}}
				if err := cf.Save(); err != nil {
					t.Fatal(err)
				}
			}
			// Block the atomic rename only after the keyring write succeeds.
			backend := &loginKeyring{secret: tc.previous, onSet: func() {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}}
			rt := &Runtime{
				Root: &Root{}, Cwd: dir, BaseEnv: os.LookupEnv, Backend: backend,
				DispatchCtx: t.Context(), InflightCtx: t.Context(),
				StdinGuard: output.NewStdinGuard(strings.NewReader("new-key\n")), Stdout: io.Discard, Stderr: io.Discard,
			}
			err := (&AuthLoginCmd{KeyStdin: true}).Run(rt)
			if err == nil || clierr.As(err).Code != clierr.InternalError || backend.secret != tc.previous {
				t.Fatalf("login err=%v, previous credential restored=%t", err, backend.secret == tc.previous)
			}
		})
	}
}

func TestAuthLoginUnavailableKeyringHint(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	var out, errBuf bytes.Buffer
	rt := &Runtime{
		Build:       BuildInfo{Version: "0.0.1-g0000000"},
		Cwd:         cfgDir,
		Stdin:       strings.NewReader("lin_api_test\n"),
		Stdout:      &out,
		Stderr:      &errBuf,
		StdinGuard:  output.NewStdinGuard(strings.NewReader("lin_api_test\n")),
		Backend:     unavailableKeyring{},
		Root:        &Root{JSON: true},
		DispatchCtx: t.Context(),
		InflightCtx: t.Context(),
		BaseEnv: func(k string) (string, bool) {
			switch k {
			case "XDG_CONFIG_HOME":
				return cfgDir, true
			case "LINEAR_GRAPHQL_ENDPOINT":
				return srv.URL + "/graphql", true
			case "LINEAR_API_KEY":
				return "lin_api_existing", true
			default:
				return "", false
			}
		},
	}
	err := (&AuthLoginCmd{KeyStdin: true}).Run(rt)
	ce, ok := errors.AsType[*clierr.Error](err)
	if !ok || ce.Code != clierr.AuthError {
		t.Fatalf("expected AuthError when keyring unavailable, got %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("expected 0 network requests when keyring is unavailable, got %d", requests.Load())
	}
	if !strings.Contains(ce.Suggestion, "--plaintext") || !strings.Contains(ce.Suggestion, "LINEAR_API_KEY is already set") {
		t.Fatalf("expected actionable keyring + env-key hint, got %q", ce.Suggestion)
	}

	// OAuth client credentials are lower priority than a saved default workspace,
	// so the hint must qualify when they take effect.
	rtOAuth := &Runtime{
		Build:       BuildInfo{Version: "0.0.1-g0000000"},
		Cwd:         cfgDir,
		Stdin:       strings.NewReader("lin_api_test\n"),
		Stdout:      &out,
		Stderr:      &errBuf,
		StdinGuard:  output.NewStdinGuard(strings.NewReader("lin_api_test\n")),
		Backend:     unavailableKeyring{},
		Root:        &Root{JSON: true},
		DispatchCtx: t.Context(),
		InflightCtx: t.Context(),
		BaseEnv: func(k string) (string, bool) {
			switch k {
			case "XDG_CONFIG_HOME":
				return cfgDir, true
			case "LINEAR_GRAPHQL_ENDPOINT":
				return srv.URL + "/graphql", true
			case "LINEAR_CLIENT_ID":
				return "cid", true
			case "LINEAR_CLIENT_SECRET":
				return "csec", true
			default:
				return "", false
			}
		},
	}
	err = (&AuthLoginCmd{KeyStdin: true}).Run(rtOAuth)
	ce, ok = errors.AsType[*clierr.Error](err)
	if !ok || ce.Code != clierr.AuthError {
		t.Fatalf("expected AuthError with OAuth env vars, got %v", err)
	}
	if !strings.Contains(ce.Suggestion, "when no saved workspace takes precedence") || strings.Contains(ce.Suggestion, "already use them") {
		t.Fatalf("expected qualified OAuth env hint, got %q", ce.Suggestion)
	}
}

func TestDirectTextOutputsSanitizeOnTTYOnly(t *testing.T) {
	var updated atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "Whoami"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"o1","name":"Acme\tOrg","urlKey":"acme"},"viewer":{"id":"u1","name":"Alex\t\u001b[31mDev","displayName":"alex","email":"a@example.com","active":true,"admin":false,"app":false}}}`))
		case strings.Contains(req.Query, "UpdateIssue"):
			updated.Store(true)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"00000000-0000-4000-8000-000000000001","identifier":"ENG-1","title":"Fixed\t\u001b]0;pwn\u0007title","priority":0,"url":"https://linear.app/acme/issue/ENG-1"}}}}`))
		default:
			title := "Old title"
			if updated.Load() {
				title = `Fixed\t\u001b]0;pwn\u0007title`
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"o1","name":"Acme","urlKey":"acme"},"issue":{"id":"00000000-0000-4000-8000-000000000001","identifier":"ENG-1","title":"` + title + `","priority":0,"url":"https://linear.app/acme/issue/ENG-1","archivedAt":null,"trashed":false,"team":{"id":"t1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	// auth whoami: TTY sanitizes tabs and ESC; piped preserves raw bytes.
	var outTTY, errTTY bytes.Buffer
	if rc := Run([]string{"auth", "whoami"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &outTTY, &errTTY, true); rc != 0 {
		t.Fatalf("whoami tty rc=%d stderr=%s", rc, errTTY.String())
	}
	if strings.Contains(outTTY.String(), "\t") || strings.Contains(outTTY.String(), "\x1b") {
		t.Fatalf("whoami tty leaked control chars: %q", outTTY.String())
	}
	var outPipe, errPipe bytes.Buffer
	if rc := Run([]string{"auth", "whoami"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &outPipe, &errPipe, false); rc != 0 {
		t.Fatalf("whoami pipe rc=%d stderr=%s", rc, errPipe.String())
	}
	if !strings.Contains(outPipe.String(), "Acme\tOrg") {
		t.Fatalf("whoami pipe should keep raw tab, got %q", outPipe.String())
	}

	// issue update single-ID text output: TTY sanitizes remote title.
	var updTTY, updErr bytes.Buffer
	if rc := Run([]string{"issue", "update", "ENG-1", "--title", "Fixed\t\x1b]0;pwn\x07title"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &updTTY, &updErr, true); rc != 0 {
		t.Fatalf("issue update tty rc=%d stderr=%s", rc, updErr.String())
	}
	if strings.Contains(updTTY.String(), "\t") || strings.Contains(updTTY.String(), "\x1b") || strings.Contains(updTTY.String(), "\x07") {
		t.Fatalf("issue update tty leaked control chars: %q", updTTY.String())
	}
}
