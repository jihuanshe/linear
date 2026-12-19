package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestBatchWriteRejectsJSONAndDiskAndFieldsBeforeSideEffects(t *testing.T) {
	var hits atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, _ gqlRequest) {
		hits.Add(1)
		w.WriteHeader(500)
	})
	t.Setenv("LINEAR_API_KEY", "")
	_ = os.Unsetenv("LINEAR_API_KEY")

	tmpDir := t.TempDir()
	outFile := filepath.Join(tmpDir, "out.jsonl")
	spillDir := filepath.Join(tmpDir, "spill")

	for _, tc := range []struct {
		name           string
		args           []string
		wantJSON       bool
		wantSuggestion string
	}{
		{
			name:           "issue update multi-ID --json",
			args:           []string{"issue", "update", "ENG-1", "ENG-2", "--priority", "1", "--json"},
			wantJSON:       true,
			wantSuggestion: "--jsonl",
		},
		{
			name:           "favorite add multi-ID --json",
			args:           []string{"favorite", "add", "ENG-1", "ENG-2", "--json"},
			wantJSON:       true,
			wantSuggestion: "--jsonl",
		},
		{
			name:           "favorite remove multi-ID --json",
			args:           []string{"favorite", "remove", "ENG-1", "ENG-2", "--json"},
			wantJSON:       true,
			wantSuggestion: "--jsonl",
		},
		{
			name:     "issue update multi-ID -o",
			args:     []string{"issue", "update", "ENG-1", "ENG-2", "--priority", "1", "--jsonl", "-o", outFile},
			wantJSON: true,
		},
		{
			name:     "issue update multi-ID --spill",
			args:     []string{"issue", "update", "ENG-1", "ENG-2", "--priority", "1", "--jsonl", "--spill", spillDir},
			wantJSON: true,
		},
		{
			name:     "issue update multi-ID --fields",
			args:     []string{"issue", "update", "ENG-1", "ENG-2", "--priority", "1", "--jsonl", "--fields", "identifier"},
			wantJSON: true,
		},
		{
			name:     "issue update multi-ID text -o",
			args:     []string{"issue", "update", "ENG-1", "ENG-2", "--priority", "1", "-o", outFile},
			wantJSON: false,
		},
		{
			name:     "favorite add multi-ID -o",
			args:     []string{"favorite", "add", "ENG-1", "ENG-2", "--jsonl", "-o", outFile},
			wantJSON: true,
		},
		{
			name:     "favorite add multi-ID --spill",
			args:     []string{"favorite", "add", "ENG-1", "ENG-2", "--jsonl", "--spill", spillDir},
			wantJSON: true,
		},
		{
			name:     "favorite add multi-ID --fields",
			args:     []string{"favorite", "add", "ENG-1", "ENG-2", "--jsonl", "--fields", "id"},
			wantJSON: true,
		},
		{
			name:     "favorite remove multi-ID -o",
			args:     []string{"favorite", "remove", "ENG-1", "ENG-2", "--jsonl", "-o", outFile},
			wantJSON: true,
		},
		{
			name:     "favorite remove multi-ID --spill",
			args:     []string{"favorite", "remove", "ENG-1", "ENG-2", "--jsonl", "--spill", spillDir},
			wantJSON: true,
		},
		{
			name:     "favorite remove multi-ID --fields",
			args:     []string{"favorite", "remove", "ENG-1", "ENG-2", "--jsonl", "--fields", "id"},
			wantJSON: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, out, errOut := runCLI("", tc.args...)
			if rc != 2 {
				t.Fatalf("rc=%d want 2; stdout=%s stderr=%s", rc, out, errOut)
			}
			if tc.wantJSON {
				var env struct {
					OK     bool   `json:"ok"`
					Effect string `json:"effect"`
					Error  struct {
						Code       string `json:"code"`
						Suggestion string `json:"suggestion"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(out), &env); err != nil {
					t.Fatalf("stdout is not single JSON error envelope: %v; stdout=%q", err, out)
				}
				if env.OK || env.Effect != "none" || env.Error.Code != "ValidationError" {
					t.Fatalf("unexpected envelope: %+v", env)
				}
				if tc.wantSuggestion != "" && !strings.Contains(env.Error.Suggestion, tc.wantSuggestion) {
					t.Fatalf("suggestion=%q want substring %q", env.Error.Suggestion, tc.wantSuggestion)
				}
			}
			if !strings.Contains(errOut, "ValidationError") {
				t.Fatalf("stderr missing ValidationError: %q", errOut)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests, got %d", hits.Load())
	}
	if _, err := os.Stat(outFile); !os.IsNotExist(err) {
		t.Fatalf("expected %s not to exist", outFile)
	}
	if _, err := os.Stat(spillDir); !os.IsNotExist(err) {
		t.Fatalf("expected %s not to exist", spillDir)
	}
}

func TestBatchWriteExitCodeDistinguishesAppliedFromNoOp(t *testing.T) {
	var muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "mutation UpdateIssue"):
			muts.Add(1)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"T","priority":1,"updatedAt":"2026-01-01T00:00:01Z"}}}}`))
		case strings.Contains(req.Query, "favorites("):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"favorites":{"nodes":[{"id":"fav-1","type":"issue","createdAt":"2026-01-01T00:00:00Z","issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"T"}}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		default:
			if req.Variables["id"] == "ENG-999" {
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":null}}`))
				return
			}
			prio := 2
			if muts.Load() > 0 {
				prio = 1
			}
			_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", prio)))
		}
	})

	// 1. ENG-1 unchanged (effect=none) + ENG-999 NotFound -> exit 3 (not 8).
	rc, out, errOut := runCLI("", "issue", "update", "ENG-1", "ENG-999", "--priority", "2", "--jsonl")
	if rc != 3 || muts.Load() != 0 {
		t.Fatalf("noop+notfound --jsonl: rc=%d muts=%d stdout=%s stderr=%s, want 3 and 0", rc, muts.Load(), out, errOut)
	}
	// Same in text mode -> exit 3, and stderr only prints the failure once.
	rc, out, errOut = runCLI("", "issue", "update", "ENG-1", "ENG-999", "--priority", "2")
	if rc != 3 || muts.Load() != 0 {
		t.Fatalf("noop+notfound text: rc=%d muts=%d stdout=%s stderr=%s, want 3 and 0", rc, muts.Load(), out, errOut)
	}
	if strings.Count(errOut, "\n") != 1 || !strings.Contains(errOut, "ENG-999: failed") || strings.Contains(errOut, "Error [") {
		t.Fatalf("stderr should print failure summary once, got %q", errOut)
	}

	// 2. Favorite add: ENG-1 already favorited (effect=none) + ENG-999 NotFound -> exit 3.
	rc, out, errOut = runCLI("", "favorite", "add", "ENG-1", "ENG-999", "--type", "issue", "--jsonl")
	if rc != 3 {
		t.Fatalf("favorite noop+notfound: rc=%d stdout=%s stderr=%s, want 3", rc, out, errOut)
	}

	// 3. ENG-1 actually applied (priority 2 -> 1) + ENG-999 NotFound -> exit 8.
	rc, out, errOut = runCLI("", "issue", "update", "ENG-1", "ENG-999", "--priority", "1", "--jsonl")
	if rc != 8 || muts.Load() != 1 {
		t.Fatalf("applied+notfound: rc=%d muts=%d stdout=%s stderr=%s, want 8 and 1", rc, muts.Load(), out, errOut)
	}
}

func TestBatchWriteQuietIdentifiersAndSingleStderrFailure(t *testing.T) {
	prio := map[string]int{"ENG-1": 0, "ENG-2": 0}
	uuidOf := map[string]string{
		"ENG-1": "20000000-0000-4000-8000-000000000001",
		"ENG-2": "20000000-0000-4000-8000-000000000002",
	}
	keyOf := func(id string) string {
		for k, u := range uuidOf {
			if id == k || id == u {
				return k
			}
		}
		return id
	}
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "mutation UpdateIssue"):
			k := keyOf(req.Variables["id"].(string))
			p := int(req.Variables["input"].(map[string]any)["priority"].(float64))
			prio[k] = p
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + uuidOf[k] + `","identifier":"` + k + `","title":"T","priority":` + string(rune('0'+p)) + `,"updatedAt":"2026-01-01T00:00:01Z"}}}}`))
		case strings.Contains(req.Query, "favorites("):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"favorites":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "AddFavorite"):
			iid := req.Variables["input"].(map[string]any)["issueId"].(string)
			k := keyOf(iid)
			_, _ = w.Write([]byte(`{"data":{"favoriteCreate":{"success":true,"favorite":{"id":"fav-` + k + `","type":"issue","createdAt":"2026-01-01T00:00:00Z","issue":{"id":"` + iid + `","identifier":"` + k + `"}}}}}`))
		default:
			id := req.Variables["id"].(string)
			k := keyOf(id)
			if _, ok := uuidOf[k]; !ok {
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":null}}`))
				return
			}
			_, _ = w.Write([]byte(issueSnapJSON(uuidOf[k], k, "d", prio[k])))
		}
	})

	// Multi-ID issue update --quiet prints one identifier per applied issue.
	rc, out, errOut := runCLI("", "issue", "update", "ENG-1", "ENG-2", "--priority", "1", "--quiet")
	if rc != 0 || out != "ENG-1\nENG-2\n" || errOut != "" {
		t.Fatalf("multi issue update --quiet: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}

	// Mixed applied + NotFound in --quiet: prints applied identifier, single stderr failure, exit 8.
	rc, out, errOut = runCLI("", "issue", "update", "ENG-1", "ENG-999", "--priority", "2", "--quiet")
	if rc != 8 || out != "ENG-1\n" {
		t.Fatalf("mixed applied+notfound --quiet: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	if strings.Count(errOut, "\n") != 1 || !strings.Contains(errOut, "ENG-999: failed") || strings.Contains(errOut, "Error [") {
		t.Fatalf("duplicate stderr on mixed failure: %q", errOut)
	}

	// Mixed no-op + NotFound in --quiet: empty stdout, single stderr failure, exit 3.
	rc, out, errOut = runCLI("", "issue", "update", "ENG-1", "ENG-999", "--priority", "2", "--quiet")
	if rc != 3 || out != "" {
		t.Fatalf("mixed noop+notfound --quiet: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	if strings.Count(errOut, "\n") != 1 || !strings.Contains(errOut, "ENG-999: failed") || strings.Contains(errOut, "Error [") {
		t.Fatalf("duplicate stderr on noop+notfound: %q", errOut)
	}

	// Multi-ID favorite add --quiet prints identifiers and single stderr on failure.
	rc, out, errOut = runCLI("", "favorite", "add", "ENG-1", "ENG-999", "--type", "issue", "--quiet")
	if rc != 8 || out != "ENG-1\n" {
		t.Fatalf("favorite add multi --quiet: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	if strings.Count(errOut, "\n") != 1 || !strings.Contains(errOut, "ENG-999: failed") || strings.Contains(errOut, "Error [") {
		t.Fatalf("duplicate stderr on favorite batch: %q", errOut)
	}
}

func TestAPIGraphQLErrorNeverWritesOutputOrSpill(t *testing.T) {
	var pageCalls atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "Pages") {
			if pageCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"1"}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"page 2 boom"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"Forbidden field","extensions":{"code":"FORBIDDEN"}}]}`))
	})

	tmpDir := t.TempDir()
	outFile := filepath.Join(tmpDir, "err.json")
	spillDir := filepath.Join(tmpDir, "spill")

	// Single query with -o: nothing written to disk, raw response on stdout, diagnostic on stderr, exit 4.
	rc, out, errOut := runCLI("", "api", "query { viewer { id } }", "-o", outFile)
	if rc != 4 {
		t.Fatalf("api -o error: rc=%d stdout=%s stderr=%s, want 4", rc, out, errOut)
	}
	if _, err := os.Stat(outFile); !os.IsNotExist(err) {
		t.Fatalf("failure receipt must not create %s", outFile)
	}
	if !strings.Contains(out, `"Forbidden field"`) || strings.Contains(out, `"sha256"`) {
		t.Fatalf("expected raw GraphQL error on stdout, got %q", out)
	}
	if !strings.Contains(errOut, "AuthError") || !strings.Contains(errOut, "Forbidden field") {
		t.Fatalf("expected human diagnostic on stderr, got %q", errOut)
	}

	// Single query with --spill: no spill dir/file created, raw response on stdout, diagnostic on stderr, exit 4.
	rc, out, errOut = runCLI("", "api", "query { viewer { id } }", "--spill", spillDir)
	if rc != 4 {
		t.Fatalf("api --spill error: rc=%d stdout=%s stderr=%s, want 4", rc, out, errOut)
	}
	if _, err := os.Stat(spillDir); !os.IsNotExist(err) {
		t.Fatalf("failure receipt must not create spill dir %s", spillDir)
	}
	if !strings.Contains(out, `"Forbidden field"`) || strings.Contains(out, `"sha256"`) {
		t.Fatalf("expected raw GraphQL error on stdout, got %q", out)
	}
	if !strings.Contains(errOut, "AuthError") {
		t.Fatalf("expected human diagnostic on stderr, got %q", errOut)
	}

	// Paginated page-2 error with -o: nothing written to disk, raw error envelope on stdout, diagnostic on stderr, exit 1.
	rc, out, errOut = runCLI("", "api", "query Pages($after: String) { issues(first: 1, after: $after) { nodes { id } pageInfo { hasNextPage endCursor } } }", "--paginate", "-o", outFile)
	if rc != 1 {
		t.Fatalf("api --paginate -o error: rc=%d stdout=%s stderr=%s, want 1", rc, out, errOut)
	}
	if _, err := os.Stat(outFile); !os.IsNotExist(err) {
		t.Fatalf("paginated failure receipt must not create %s", outFile)
	}
	if !strings.Contains(out, `"page 2 boom"`) || !strings.Contains(errOut, "page 2 boom") {
		t.Fatalf("unexpected stdout=%q stderr=%q", out, errOut)
	}
}

func TestAPIPaginateFailureModes(t *testing.T) {
	var hits atomic.Int32
	var mode string
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, _ gqlRequest) {
		n := hits.Add(1)
		switch mode {
		case "null-cursor":
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"1"}],"pageInfo":{"hasNextPage":true,"endCursor":null}}}}`))
		case "repeat-cursor":
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"1"}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}`))
		case "nested-ok":
			if n == 1 {
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"1","labels":{"nodes":[{"id":"l1"}]}}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"2","labels":{"nodes":[{"id":"l2"}]}}],"pageInfo":{"hasNextPage":false,"endCursor":"c2"}}}}`))
		}
	})

	// 1. Multiple connections rejected locally before any request (exit 2).
	for _, doc := range []string{
		`query Two($after: String) { a: issues(first: 1, after: $after) { nodes { id } pageInfo { hasNextPage endCursor } } b: teams(first: 1, after: $after) { nodes { id } pageInfo { hasNextPage endCursor } } }`,
		`query TwoOneVar($after: String) { a: issues(first: 1, after: $after) { nodes { id } pageInfo { hasNextPage endCursor } } b: teams(first: 5) { nodes { id } pageInfo { hasNextPage endCursor } } }`,
		`query TwoFrag($after: String) { a: issues(first: 1, after: $after) { ...C } b: teams(first: 5) { ...C } } fragment C on IssueConnection { nodes { id } pageInfo { hasNextPage endCursor } }`,
	} {
		hits.Store(0)
		rc, out, errOut := runCLI("", "api", doc, "--paginate")
		if rc != 2 || hits.Load() != 0 {
			t.Fatalf("two connections: rc=%d hits=%d stdout=%s stderr=%s, want 2 and 0", rc, hits.Load(), out, errOut)
		}
		if !strings.Contains(out, `"ValidationError"`) || !strings.Contains(errOut, "ValidationError") {
			t.Fatalf("expected ValidationError envelope and stderr, stdout=%q stderr=%q", out, errOut)
		}
	}

	// 2. Single connection with nested sub-connection inside nodes is still allowed.
	mode = "nested-ok"
	hits.Store(0)
	rc, out, errOut := runCLI("", "api", `query One($after: String) { issues(first: 1, after: $after) { nodes { id labels(first: 5) { nodes { id } } } pageInfo { hasNextPage endCursor } } }`, "--paginate")
	if rc != 0 || hits.Load() != 2 || !strings.Contains(out, `"l2"`) {
		t.Fatalf("nested sub-connection should paginate cleanly: rc=%d hits=%d stdout=%s stderr=%s", rc, hits.Load(), out, errOut)
	}

	// 3. null endCursor with hasNextPage:true -> single CLI failure envelope, no partial data, stderr diagnostic, exit 1, never writes -o.
	outFile := filepath.Join(t.TempDir(), "never.json")
	for _, m := range []string{"null-cursor", "repeat-cursor"} {
		mode = m
		hits.Store(0)
		rc, out, errOut := runCLI("", "api", `query P($after: String) { issues(first: 1, after: $after) { nodes { id } pageInfo { hasNextPage endCursor } } }`, "--paginate", "-o", outFile)
		if rc != 1 {
			t.Fatalf("%s: rc=%d want 1; stdout=%q stderr=%q", m, rc, out, errOut)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("%s: stdout is not a single JSON object: %v; out=%q", m, err, out)
		}
		if env["ok"] != false || env["effect"] != "none" || env["data"] != nil {
			t.Fatalf("%s: expected CLI failure envelope without data, got %#v", m, env)
		}
		errObj, _ := env["error"].(map[string]any)
		if errObj["code"] != "GraphQLError" {
			t.Fatalf("%s: expected GraphQLError, got %#v", m, errObj)
		}
		if !strings.Contains(errOut, "GraphQLError") {
			t.Fatalf("%s: expected stderr diagnostic, got %q", m, errOut)
		}
		if _, err := os.Stat(outFile); !os.IsNotExist(err) {
			t.Fatalf("%s: must not write %s on failure", m, outFile)
		}
	}
}

func TestMutationHTTP429NonGraphQLBodyIsRateLimitedEffectNone(t *testing.T) {
	var mutHits atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "mutation") {
			mutHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("Too Many Requests"))
			return
		}
		_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", 0)))
	})

	// Raw API mutation receiving HTTP 429 plain text.
	rc, out, errOut := runCLI("", "api", `mutation M { issueDelete(id: "x") { success } }`, "--unprotected")
	if rc != 5 || mutHits.Load() != 1 {
		t.Fatalf("api mutation 429: rc=%d hits=%d stdout=%s stderr=%s, want 5 and 1", rc, mutHits.Load(), out, errOut)
	}
	if !strings.Contains(out, `"code":"RateLimited"`) || !strings.Contains(out, `"effect":"none"`) {
		t.Fatalf("unexpected envelope: %s", out)
	}

	// Dedicated write command receiving HTTP 429 plain text on its mutation.
	mutHits.Store(0)
	rc, out, errOut = runCLI("", "issue", "delete", "ENG-1", "--yes", "--json")
	if rc != 5 || mutHits.Load() != 1 {
		t.Fatalf("issue delete 429: rc=%d hits=%d stdout=%s stderr=%s, want 5 and 1", rc, mutHits.Load(), out, errOut)
	}
	if !strings.Contains(out, `"code":"RateLimited"`) || !strings.Contains(out, `"effect":"none"`) {
		t.Fatalf("unexpected envelope: %s", out)
	}
}

func TestVersionFlagHonoursJSONAndPosition(t *testing.T) {
	rcBase, baseOut, baseErr := runCLI("", "version", "--json")
	if rcBase != 0 || baseErr != "" {
		t.Fatalf("version --json: rc=%d stderr=%q", rcBase, baseErr)
	}
	for _, args := range [][]string{
		{"--version", "--json"},
		{"--json", "--version"},
		{"issue", "--version", "--json"},
		{"issue", "list", "--version", "--json"},
		{"issue", "get", "--version", "--json"},
	} {
		rc, out, errOut := runCLI("", args...)
		if rc != 0 || errOut != "" || out != baseOut {
			t.Errorf("%v: rc=%d stdout=%q stderr=%q, want rc=0 stdout=%q", args, rc, out, errOut, baseOut)
		}
	}
	rc, out, errOut := runCLI("", "issue", "list", "--version")
	if rc != 0 || errOut != "" || out != "linear 0.0.1-g0000000\n" {
		t.Fatalf("issue list --version: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "--version", "--json", "--fields", "version,contract")
	if rc != 0 || errOut != "" || strings.TrimSpace(out) != `{"contract":2,"version":"0.0.1-g0000000"}` {
		t.Fatalf("--version --json --fields: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	if rc, _, _ := runCLI("", "--version", "--fields", "version"); rc != 2 {
		t.Fatalf("--version --fields without --json: rc=%d want 2", rc)
	}
}

func TestSilentlyIgnoredArgumentsRejectedExit2(t *testing.T) {
	var hits atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, _ gqlRequest) {
		hits.Add(1)
		w.WriteHeader(500)
	})

	for _, args := range [][]string{
		{"usage", "--summary", "issue"},
		{"usage", "--summary", "issue", "--json"},
		{"guide", "--list", "core"},
		{"guide", "--list", "core", "--json"},
		{"guide", "core", "--toc", "--section", "授权与身份"},
		{"guide", "core", "--toc", "--section", "授权与身份", "--json"},
		{"guide", "core", "--section", ""},
		{"version", "--fields", "version"},
		{"issue", "get", "ENG-1", "--fields", "id"},
		{"issue", "get", "ENG-1", "--quiet", "--fields", "id"},
		{"issue", "list", "--fields", "id"},
		{"schema", "Issue", "--fields", "name"},
		{"schema", "--fields", "name"},
		{"auth", "key", "--fields", "key"},
		{"guide", "core", "--fields", "name"},
		{"usage", "--fields", "contract"},
		{"--fields", "contract"},
		{"version", "--json", "--fields", ""},
		{"issue", "get", "ENG-1", "--json", "--fields", ""},
		{"issue", "list", "--json", "--fields="},
	} {
		rc, _, errOut := runCLI("", args...)
		if rc != 2 {
			t.Errorf("%v: rc=%d want 2; stderr=%q", args, rc, errOut)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for offline rejections, got %d", hits.Load())
	}
}

func TestFieldsUnifiedProjectionAndPrefixRejection(t *testing.T) {
	var hits atomic.Int32
	var muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		hits.Add(1)
		switch {
		case strings.Contains(req.Query, "mutation UpdateIssue"):
			muts.Add(1)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"New","priority":2,"updatedAt":"2026-01-01T00:00:01Z"}}}}`))
		case strings.Contains(req.Query, "ListTeams"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"teams":{"nodes":[{"id":"t1","key":"ENG","name":"Engineering","triageEnabled":false}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "Whoami"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"viewer":{"id":"u1","name":"Alex","displayName":"alex","email":"a@b.c","admin":true,"app":false,"active":true}}}`))
		case strings.Contains(req.Query, "RateLimitStatus"):
			_, _ = w.Write([]byte(`{"data":{"rateLimitStatus":{"kind":"api","limits":[]}}}`))
		default:
			title := "Old"
			if muts.Load() > 0 {
				title = "New"
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"` + title + `","description":"body","priority":2,"updatedAt":"2026-01-01T00:00:00Z","team":{"id":"t1","key":"ENG","name":"Engineering"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	})

	// 1. Enveloped prefix rejections happen offline before any request or mutation.
	for _, tc := range []struct {
		args     []string
		wantHint string
	}{
		{[]string{"issue", "get", "ENG-1", "--json", "--fields", "data.identifier"}, "identifier"},
		{[]string{"issue", "get", "ENG-1", "--json", "--fields", "meta.hashes"}, "meta"},
		{[]string{"issue", "update", "ENG-1", "--title", "New", "--json", "--fields", "data.identifier"}, "identifier"},
		{[]string{"issue", "list", "--json", "--fields", "nodes.identifier"}, "identifier"},
		{[]string{"issue", "list", "--jsonl", "--fields", "nodes.identifier"}, "identifier"},
		{[]string{"team", "list", "--json", "--fields", "data.key"}, "key"},
		{[]string{"api", "query { viewer { id } }", "--fields", "data.viewer.id"}, "GraphQL query"},
	} {
		hits.Store(0)
		rc, out, errOut := runCLI("", tc.args...)
		if rc != 2 || hits.Load() != 0 {
			t.Fatalf("%v: rc=%d hits=%d stdout=%s stderr=%s, want 2 and 0", tc.args, rc, hits.Load(), out, errOut)
		}
		if !strings.Contains(out, tc.wantHint) {
			t.Errorf("%v: expected suggestion containing %q, got %s", tc.args, tc.wantHint, out)
		}
	}

	// 2. Write receipt projects `data` while preserving `ok`, `effect`, `changes`, `verification`.
	rc, out, errOut := runCLI("", "issue", "update", "ENG-1", "--title", "New", "--json", "--fields", "identifier,title")
	if rc != 0 {
		t.Fatalf("issue update --fields: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	var rcpt map[string]any
	if err := json.Unmarshal([]byte(out), &rcpt); err != nil {
		t.Fatal(err)
	}
	if rcpt["ok"] != true || rcpt["effect"] != "applied" || rcpt["verification"] == nil || rcpt["changes"] == nil {
		t.Fatalf("envelope keys must be preserved, got %#v", rcpt)
	}
	dataObj, _ := rcpt["data"].(map[string]any)
	if len(dataObj) != 2 || dataObj["identifier"] != "ENG-1" || dataObj["title"] != "New" {
		t.Fatalf("expected projected data {identifier,title}, got %#v", dataObj)
	}

	// 3. List command projects each node while keeping pageInfo and meta.
	rc, out, errOut = runCLI("", "team", "list", "--json", "--fields", "key")
	if rc != 0 {
		t.Fatalf("team list --fields: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	var listObj map[string]any
	if err := json.Unmarshal([]byte(out), &listObj); err != nil {
		t.Fatal(err)
	}
	if listObj["pageInfo"] == nil || listObj["meta"] == nil {
		t.Fatalf("list envelope keys must be preserved, got %#v", listObj)
	}
	nodes, _ := listObj["nodes"].([]any)
	if len(nodes) != 1 {
		t.Fatalf("expected 1 node, got %#v", nodes)
	}
	n0, _ := nodes[0].(map[string]any)
	if len(n0) != 1 || n0["key"] != "ENG" {
		t.Fatalf("expected projected node {key:ENG}, got %#v", n0)
	}

	// 4. Flat commands project relative to top-level object.
	rc, out, errOut = runCLI("", "auth", "whoami", "--json", "--fields", "actor,organization.urlKey")
	if rc != 0 || strings.TrimSpace(out) != `{"actor":"user","organization":{"urlKey":"kadoraba"}}` {
		t.Fatalf("auth whoami --fields: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "rate-limit", "--json", "--fields", "kind")
	if rc != 0 || strings.TrimSpace(out) != `{"kind":"api"}` {
		t.Fatalf("rate-limit --fields: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "guide", "--list", "--json", "--fields", "guides.name")
	if rc != 0 || !strings.Contains(out, `{"name":"core"}`) || strings.Contains(out, `"description"`) {
		t.Fatalf("guide --list --fields: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}

	// 5. Enveloped commands reject all envelope keys in --fields before side effects.
	for _, bad := range []string{"ok", "effect", "pageInfo", "changes", "verification", "resolutions", "reconciliation"} {
		rc, out, errOut = runCLI("", "team", "list", "--json", "--fields", bad)
		if rc != 2 || !strings.Contains(out, `"code":"ValidationError"`) {
			t.Fatalf("team list --fields %s: expected exit 2 ValidationError, got rc=%d stdout=%q stderr=%q", bad, rc, out, errOut)
		}
	}
}

func TestSuggestionTextsForAuthKeyAndSchemaNotFound(t *testing.T) {
	// auth key --jsonl must NOT suggest --json (auth key supports no JSON).
	rc, out, errOut := runCLI("", "auth", "key", "--jsonl")
	if rc != 2 {
		t.Fatalf("auth key --jsonl: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	if strings.Contains(out, "--json`") || strings.Contains(errOut, "Use `--json`") {
		t.Fatalf("auth key --jsonl must not suggest --json: stdout=%q stderr=%q", out, errOut)
	}

	// schema Issue.nonExistentField must give a schema-specific suggestion, not active workspace.
	for _, ref := range []string{"Issue.nonExistentField", "NoSuchType.field"} {
		rc, out, errOut := runCLI("", "schema", ref, "--json")
		if rc != 3 {
			t.Fatalf("schema %s: rc=%d stdout=%s stderr=%s", ref, rc, out, errOut)
		}
		if strings.Contains(out, "active workspace") || strings.Contains(errOut, "active workspace") {
			t.Fatalf("schema %s must not mention active workspace: stdout=%q stderr=%q", ref, out, errOut)
		}
		if !strings.Contains(out, "linear schema --search") {
			t.Fatalf("schema %s should suggest linear schema --search: stdout=%q", ref, out)
		}
	}
}

func TestFavoriteListMetaOrganizationAndLimitAll(t *testing.T) {
	var firsts []int
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if f, ok := req.Variables["first"].(float64); ok {
			firsts = append(firsts, int(f))
		}
		after, _ := req.Variables["after"].(string)
		if after == "" {
			if f, _ := req.Variables["first"].(float64); f == 2 {
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Kadoraba","urlKey":"kadoraba"},"favorites":{"nodes":[{"id":"f1","type":"issue","createdAt":"2026-01-01T00:00:00Z","issue":{"id":"i1","identifier":"ENG-1","title":"One"}},{"id":"f2","type":"issue","createdAt":"2026-01-02T00:00:00Z","issue":{"id":"i2","identifier":"ENG-2","title":"Two"}}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Kadoraba","urlKey":"kadoraba"},"favorites":{"nodes":[{"id":"f1","type":"issue","createdAt":"2026-01-01T00:00:00Z","issue":{"id":"i1","identifier":"ENG-1","title":"One"}},{"id":"f2","type":"issue","createdAt":"2026-01-02T00:00:00Z","issue":{"id":"i2","identifier":"ENG-2","title":"Two"}}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Kadoraba","urlKey":"kadoraba"},"favorites":{"nodes":[{"id":"f3","type":"project","createdAt":"2026-01-03T00:00:00Z","project":{"id":"p1","slugId":"proj1","name":"Roadmap"}}],"pageInfo":{"hasNextPage":false,"endCursor":"c2"}}}}`))
	})

	// --limit 2 returns 2 items, hasNextPage:true, and meta.organization.
	rc, out, errOut := runCLI("", "favorite", "list", "--limit", "2", "--json")
	if rc != 0 {
		t.Fatalf("favorite list --limit 2: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	var res struct {
		Nodes    []map[string]any `json:"nodes"`
		PageInfo PageInfo         `json:"pageInfo"`
		Meta     *listMeta        `json:"meta"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Nodes) != 2 || !res.PageInfo.HasNextPage || res.Meta == nil || res.Meta.Organization.URLKey != "kadoraba" {
		t.Fatalf("unexpected --limit 2 response: %#v", res)
	}

	// --all fetches both pages and returns all 3 items with meta.organization.
	rc, out, errOut = runCLI("", "favorite", "list", "--all", "--json")
	if rc != 0 {
		t.Fatalf("favorite list --all: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	res = struct {
		Nodes    []map[string]any `json:"nodes"`
		PageInfo PageInfo         `json:"pageInfo"`
		Meta     *listMeta        `json:"meta"`
	}{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Nodes) != 3 || res.PageInfo.HasNextPage || res.Meta == nil || res.Meta.Organization.URLKey != "kadoraba" {
		t.Fatalf("unexpected --all response: %#v", res)
	}

	// --type project --limit 1 fetches page 2 to find the project favorite and returns meta.organization.
	rc, out, errOut = runCLI("", "favorite", "list", "--type", "project", "--limit", "1", "--json")
	if rc != 0 {
		t.Fatalf("favorite list --type project --limit 1: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	res = struct {
		Nodes    []map[string]any `json:"nodes"`
		PageInfo PageInfo         `json:"pageInfo"`
		Meta     *listMeta        `json:"meta"`
	}{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Nodes) != 1 || res.Nodes[0]["id"] != "f3" || res.Meta == nil || res.Meta.Organization.URLKey != "kadoraba" {
		t.Fatalf("unexpected --type project --limit 1 response: %#v", res)
	}

	// Invalid --limit / --all combinations rejected offline.
	firsts = nil
	for _, args := range [][]string{
		{"favorite", "list", "--limit", "0", "--json"},
		{"favorite", "list", "--limit", "10", "--all", "--json"},
	} {
		if rc, _, _ := runCLI("", args...); rc != 2 {
			t.Fatalf("%v: rc=%d want 2", args, rc)
		}
	}
	if len(firsts) != 0 {
		t.Fatalf("expected 0 requests on invalid limit flags, got %v", firsts)
	}
}

func TestSharedReadOnlyFallback(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("LINEAR_READONLY_API_KEY", "shared-token")
	var hits atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, r *http.Request, _ gqlRequest) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "shared-token" {
			t.Error("wrong credential")
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"urlKey":"ws"},"viewer":{"name":"Owner","app":false}}}`))
	})
	for _, key := range []string{"LINEAR_API_KEY", "LINEAR_CLIENT_ID", "LINEAR_CLIENT_SECRET"} {
		t.Setenv(key, "")
		_ = os.Unsetenv(key)
	}
	rc, out, stderr := runCLI("", "auth", "whoami", "--json")
	if rc != 0 || !strings.Contains(out, `"source":"shared_readonly"`) || !strings.Contains(out, `"actor":"user"`) {
		t.Fatalf("whoami: rc=%d stdout=%s stderr=%s", rc, out, stderr)
	}
	for _, args := range [][]string{
		{"auth", "key"},
		{"auth", "whoami", "--workspace", "missing"},
		{"issue", "list", "--all-teams", "--assignee", "me"},
		{"project", "list", "--lead", "self"},
		{"favorite", "list"},
		{"api", "mutation { issueArchive(id: \"id\") { success } }", "--unprotected"},
	} {
		rc, out, stderr := runCLI("", args...)
		if rc != 4 || strings.Contains(out+stderr, "shared-token") || hits.Load() != 1 {
			t.Fatalf("%v: rc=%d stdout=%s stderr=%s requests=%d", args, rc, out, stderr, hits.Load())
		}
	}
	t.Chdir(t.TempDir())
	if err := os.WriteFile(".env", []byte("LINEAR_GRAPHQL_ENDPOINT="+os.Getenv("LINEAR_GRAPHQL_ENDPOINT")), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Unsetenv("LINEAR_GRAPHQL_ENDPOINT")
	if rc, _, _ := runCLI("", "auth", "whoami"); rc != 4 || hits.Load() != 1 {
		t.Fatalf("project redirected shared credentials: rc=%d requests=%d", rc, hits.Load())
	}
}

func TestAuthCommandsRejectWorkspaceFlag(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("LINEAR_READONLY_API_KEY", "shared-token")
	t.Setenv("LINEAR_TEST_OS", "linux")

	credDir := filepath.Join(xdg, "linear")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credPath := filepath.Join(credDir, "credentials.toml")
	initialCreds := "default = \"ws1\"\nws1 = \"key-ws1\"\nws2 = \"key-ws2\"\n"
	if err := os.WriteFile(credPath, []byte(initialCreds), 0o600); err != nil {
		t.Fatal(err)
	}

	var hits atomic.Int32
	var lastAuth string
	serveLinear(t, func(w http.ResponseWriter, r *http.Request, _ gqlRequest) {
		hits.Add(1)
		lastAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org2","name":"WS Two","urlKey":"ws2"},"viewer":{"id":"u2","name":"Bob","displayName":"bob","email":"b@example.test","admin":false,"app":false,"active":true}}}`))
	})
	// Unset LINEAR_API_KEY so saved credentials.toml is active.
	t.Setenv("LINEAR_API_KEY", "")
	_ = os.Unsetenv("LINEAR_API_KEY")

	for _, tc := range []struct {
		name     string
		stdin    string
		args     []string
		wantHint string
	}{
		{
			name:     "auth logout --workspace",
			args:     []string{"auth", "logout", "--workspace", "ws2"},
			wantHint: "linear auth logout <slug>",
		},
		{
			name:     "auth logout --workspace --json",
			args:     []string{"auth", "logout", "--workspace", "ws2", "--json"},
			wantHint: "linear auth logout <slug>",
		},
		{
			name:  "auth login --workspace",
			stdin: "lin_api_new\n",
			args:  []string{"auth", "login", "--key-stdin", "--plaintext", "--workspace", "other"},
		},
		{
			name:  "auth login --workspace --json",
			stdin: "lin_api_new\n",
			args:  []string{"auth", "login", "--key-stdin", "--plaintext", "--workspace", "other", "--json"},
		},
		{
			name:     "auth default --workspace",
			args:     []string{"auth", "default", "ws1", "--workspace", "ws2"},
			wantHint: "linear auth default <slug>",
		},
		{
			name: "auth list --workspace",
			args: []string{"auth", "list", "--workspace", "ws2"},
		},
		{
			name: "auth list --workspace --json",
			args: []string{"auth", "list", "--workspace", "ws2", "--json"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, out, errOut := runCLI(tc.stdin, tc.args...)
			if rc != 2 {
				t.Fatalf("rc=%d want 2; stdout=%q stderr=%q", rc, out, errOut)
			}
			if !strings.Contains(errOut, "ValidationError") {
				t.Fatalf("stderr missing ValidationError: %q", errOut)
			}
			if tc.wantHint != "" && !strings.Contains(errOut, tc.wantHint) {
				t.Fatalf("stderr missing hint %q: %q", tc.wantHint, errOut)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for rejected --workspace flags, got %d", hits.Load())
	}
	afterCreds, err := os.ReadFile(credPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterCreds) != initialCreds {
		t.Fatalf("credentials.toml was mutated:\ngot:\n%s\nwant:\n%s", afterCreds, initialCreds)
	}

	// Control: auth whoami and auth key still honor --workspace.
	rc, out, errOut := runCLI("", "auth", "key", "--workspace", "ws2")
	if rc != 0 || strings.TrimSpace(out) != "key-ws2" || errOut != "" {
		t.Fatalf("auth key --workspace ws2: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "auth", "whoami", "--workspace", "ws2", "--json")
	if rc != 0 || errOut != "" || lastAuth != "key-ws2" || !strings.Contains(out, `"workspace":"ws2"`) {
		t.Fatalf("auth whoami --workspace ws2: rc=%d auth=%q stdout=%q stderr=%q", rc, lastAuth, out, errOut)
	}
}

func TestPaginationOrderAndPageInfoPreservation(t *testing.T) {
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "ForwardAPI"):
			after, _ := req.Variables["after"].(string)
			switch after {
			case "":
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"A"},{"id":"B"}],"pageInfo":{"startCursor":"cA","endCursor":"cB","hasPreviousPage":false,"hasNextPage":true}}}}`))
			case "cB":
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"C"},{"id":"D"}],"pageInfo":{"startCursor":"cC","endCursor":"cD","hasPreviousPage":true,"hasNextPage":true}}}}`))
			case "cD":
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"E"}],"pageInfo":{"startCursor":"cE","endCursor":"cE","hasPreviousPage":true,"hasNextPage":false}}}}`))
			default:
				w.WriteHeader(500)
			}
		case strings.Contains(req.Query, "ReverseAPI"):
			before, _ := req.Variables["before"].(string)
			switch before {
			case "":
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"D"},{"id":"E"}],"pageInfo":{"startCursor":"cD","endCursor":"cE","hasPreviousPage":true,"hasNextPage":false}}}}`))
			case "cF":
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"D"},{"id":"E"}],"pageInfo":{"startCursor":"cD","endCursor":"cE","hasPreviousPage":true,"hasNextPage":true}}}}`))
			case "cD":
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"B"},{"id":"C"}],"pageInfo":{"startCursor":"cB","endCursor":"cC","hasPreviousPage":true,"hasNextPage":true}}}}`))
			case "cB":
				_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"id":"A"}],"pageInfo":{"startCursor":"cA","endCursor":"cA","hasPreviousPage":false,"hasNextPage":true}}}}`))
			default:
				w.WriteHeader(500)
			}
		case strings.Contains(req.Query, "ListTeams"):
			after, _ := req.Variables["after"].(string)
			if after == "" {
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"teams":{"nodes":[{"id":"t1","key":"A","name":"Alpha"}],"pageInfo":{"startCursor":"t1","endCursor":"t1","hasPreviousPage":false,"hasNextPage":true}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"teams":{"nodes":[{"id":"t2","key":"B","name":"Beta"}],"pageInfo":{"startCursor":"t2","endCursor":"t2","hasPreviousPage":true,"hasNextPage":false}}}}`))
		case strings.Contains(req.Query, "FavoritesPage"):
			after, _ := req.Variables["after"].(string)
			if after == "" {
				// Page 1 has only issue favorites (filtered out by --type project).
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"favorites":{"nodes":[{"id":"f1","type":"issue","createdAt":"2026-01-01T00:00:00Z","issue":{"id":"i1","identifier":"ENG-1","title":"One"}}],"pageInfo":{"startCursor":"f1","endCursor":"f1","hasPreviousPage":false,"hasNextPage":true}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"favorites":{"nodes":[{"id":"f2","type":"project","createdAt":"2026-01-02T00:00:00Z","project":{"id":"p1","slugId":"proj","name":"Proj"}}],"pageInfo":{"startCursor":"f2","endCursor":"f2","hasPreviousPage":true,"hasNextPage":false}}}}`))
		}
	})

	extractIDs := func(nodes []map[string]any) []string {
		ids := make([]string, 0, len(nodes))
		for _, n := range nodes {
			ids = append(ids, n["id"].(string))
		}
		return ids
	}

	// 1. Forward api --paginate preserves first page's startCursor/hasPreviousPage and latest endCursor/hasNextPage.
	rc, out, errOut := runCLI("", "api", `query ForwardAPI($after: String) { issues(first: 2, after: $after) { nodes { id } pageInfo { startCursor endCursor hasPreviousPage hasNextPage } } }`, "--paginate")
	if rc != 0 {
		t.Fatalf("forward api --paginate: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	var apiResp struct {
		Data struct {
			Issues struct {
				Nodes    []map[string]any `json:"nodes"`
				PageInfo map[string]any   `json:"pageInfo"`
			} `json:"issues"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &apiResp); err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{"A", "B", "C", "D", "E"}
	if !slices.Equal(extractIDs(apiResp.Data.Issues.Nodes), wantOrder) {
		t.Fatalf("forward nodes = %v, want %v", extractIDs(apiResp.Data.Issues.Nodes), wantOrder)
	}
	pi := apiResp.Data.Issues.PageInfo
	if pi["startCursor"] != "cA" || pi["endCursor"] != "cE" || pi["hasPreviousPage"] != false || pi["hasNextPage"] != false {
		t.Fatalf("forward pageInfo = %#v, want startCursor=cA endCursor=cE hasPreviousPage=false hasNextPage=false", pi)
	}

	// 2. Reverse api --paginate prepends earlier pages to preserve canonical order and keeps first page's endCursor/hasNextPage.
	rc, out, errOut = runCLI("", "api", `query ReverseAPI($before: String) { issues(last: 2, before: $before) { nodes { id } pageInfo { startCursor endCursor hasPreviousPage hasNextPage } } }`, "--paginate")
	if rc != 0 {
		t.Fatalf("reverse api --paginate: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	apiResp = struct {
		Data struct {
			Issues struct {
				Nodes    []map[string]any `json:"nodes"`
				PageInfo map[string]any   `json:"pageInfo"`
			} `json:"issues"`
		} `json:"data"`
	}{}
	if err := json.Unmarshal([]byte(out), &apiResp); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(extractIDs(apiResp.Data.Issues.Nodes), wantOrder) {
		t.Fatalf("reverse nodes = %v, want %v", extractIDs(apiResp.Data.Issues.Nodes), wantOrder)
	}
	pi = apiResp.Data.Issues.PageInfo
	if pi["startCursor"] != "cA" || pi["endCursor"] != "cE" || pi["hasPreviousPage"] != false || pi["hasNextPage"] != false {
		t.Fatalf("reverse pageInfo = %#v, want startCursor=cA endCursor=cE hasPreviousPage=false hasNextPage=false", pi)
	}

	// 3. Reverse api --paginate with initial $before preserves page 0's hasNextPage:true and endCursor.
	rc, out, errOut = runCLI("", "api", `query ReverseAPI($before: String) { issues(last: 2, before: $before) { nodes { id } pageInfo { startCursor endCursor hasPreviousPage hasNextPage } } }`, "--paginate", "--vars", `{"before":"cF"}`)
	if rc != 0 {
		t.Fatalf("reverse api --paginate resumed: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &apiResp); err != nil {
		t.Fatal(err)
	}
	pi = apiResp.Data.Issues.PageInfo
	if pi["startCursor"] != "cA" || pi["endCursor"] != "cE" || pi["hasPreviousPage"] != false || pi["hasNextPage"] != true {
		t.Fatalf("resumed reverse pageInfo = %#v, want startCursor=cA endCursor=cE hasPreviousPage=false hasNextPage=true", pi)
	}

	// 4. Built-in fetchAllPages preserves first page's startCursor and hasPreviousPage.
	rc, out, errOut = runCLI("", "team", "list", "--all", "--json")
	if rc != 0 {
		t.Fatalf("team list --all: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	var listRes struct {
		Nodes    []map[string]any `json:"nodes"`
		PageInfo PageInfo         `json:"pageInfo"`
	}
	if err := json.Unmarshal([]byte(out), &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.Nodes) != 2 || listRes.PageInfo.StartCursor == nil || *listRes.PageInfo.StartCursor != "t1" ||
		listRes.PageInfo.EndCursor == nil || *listRes.PageInfo.EndCursor != "t2" ||
		listRes.PageInfo.HasPreviousPage || listRes.PageInfo.HasNextPage {
		t.Fatalf("team list --all pageInfo = %+v (start=%v end=%v)", listRes.PageInfo, listRes.PageInfo.StartCursor, listRes.PageInfo.EndCursor)
	}

	// 5. Built-in fetchAllPages skips filtered-empty first page and takes startCursor/hasPreviousPage from first non-empty page.
	rc, out, errOut = runCLI("", "favorite", "list", "--type", "project", "--all", "--json")
	if rc != 0 {
		t.Fatalf("favorite list --type project --all: rc=%d stdout=%s stderr=%s", rc, out, errOut)
	}
	listRes = struct {
		Nodes    []map[string]any `json:"nodes"`
		PageInfo PageInfo         `json:"pageInfo"`
	}{}
	if err := json.Unmarshal([]byte(out), &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.Nodes) != 1 || listRes.PageInfo.StartCursor == nil || *listRes.PageInfo.StartCursor != "f2" ||
		!listRes.PageInfo.HasPreviousPage || listRes.PageInfo.EndCursor == nil || *listRes.PageInfo.EndCursor != "f2" {
		t.Fatalf("filtered favorite list pageInfo = %+v", listRes.PageInfo)
	}
}

func TestTextAndQuietOutputAndSpillUniversal(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("LINEAR_TEST_OS", "linux")
	credDir := filepath.Join(xdg, "linear")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "credentials.toml"), []byte("default = \"kadoraba\"\nkadoraba = \"key-1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "Whoami"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Kadoraba","urlKey":"kadoraba"},"viewer":{"id":"u1","name":"Alex","displayName":"alex","email":"a@b.c","admin":true,"app":false,"active":true}}}`))
		case strings.Contains(req.Query, "RateLimitStatus"):
			_, _ = w.Write([]byte(`{"data":{"rateLimitStatus":{"kind":"api","limits":[{"type":"requests","allowedAmount":1500,"remainingAmount":1499,"requestedAmount":1,"period":3600000,"reset":0}]}}}`))
		case strings.Contains(req.Query, "ListTeams"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Kadoraba","urlKey":"kadoraba"},"teams":{"nodes":[{"id":"t1","key":"ENG","name":"Engineering","triageEnabled":false}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		default:
			w.WriteHeader(500)
		}
	})

	cases := []struct {
		name    string
		args    []string
		wantSub string
		wantExt string
	}{
		{name: "version text", args: []string{"version"}, wantSub: "linear 0.0.1-g0000000", wantExt: ".txt"},
		{name: "--version flag", args: []string{"--version"}, wantSub: "linear 0.0.1-g0000000", wantExt: ".txt"},
		{name: "version json", args: []string{"version", "--json"}, wantSub: `"contract":2`, wantExt: ".json"},
		{name: "root nav text", args: []string{}, wantSub: "linear", wantExt: ".txt"},
		{name: "domain nav text", args: []string{"issue"}, wantSub: "linear issue", wantExt: ".txt"},
		{name: "domain nav json", args: []string{"issue", "--json"}, wantSub: `"linear issue"`, wantExt: ".json"},
		{name: "usage text", args: []string{"usage"}, wantSub: "SUBCOMMAND", wantExt: ".txt"},
		{name: "usage summary text", args: []string{"usage", "--summary"}, wantSub: "COMMAND", wantExt: ".txt"},
		{name: "guide list text", args: []string{"guide", "--list"}, wantSub: "core", wantExt: ".txt"},
		{name: "guide toc text", args: []string{"guide", "core", "--toc"}, wantSub: "授权与身份", wantExt: ".txt"},
		{name: "guide body", args: []string{"guide", "core"}, wantSub: "#", wantExt: ".txt"},
		{name: "schema search text", args: []string{"schema", "--search", "RateLimitStatus", "--limit", "1"}, wantSub: "rateLimitStatus", wantExt: ".txt"},
		{name: "schema dump sdl", args: []string{"schema"}, wantSub: "type Query", wantExt: ".txt"},
		{name: "auth whoami text", args: []string{"auth", "whoami"}, wantSub: "Kadoraba (kadoraba)", wantExt: ".txt"},
		{name: "auth list text", args: []string{"auth", "list"}, wantSub: "* kadoraba", wantExt: ".txt"},
		{name: "auth list quiet", args: []string{"auth", "list", "--quiet"}, wantSub: "kadoraba", wantExt: ".txt"},
		{name: "rate-limit text", args: []string{"rate-limit"}, wantSub: "kind: api", wantExt: ".txt"},
		{name: "team list text", args: []string{"team", "list"}, wantSub: "ENG", wantExt: ".txt"},
		{name: "team list quiet", args: []string{"team", "list", "--quiet"}, wantSub: "ENG", wantExt: ".txt"},
		{name: "team list jsonl", args: []string{"team", "list", "--jsonl"}, wantSub: `"key":"ENG"`, wantExt: ".jsonl"},
	}

	tmp := t.TempDir()
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outFile := filepath.Join(tmp, "out", tc.name+".out")
			rc, out, errOut := runCLI("", append(slices.Clone(tc.args), "-o", outFile)...)
			if rc != 0 || out != "" || errOut != "" {
				t.Fatalf("-o: rc=%d stdout=%q stderr=%q", rc, out, errOut)
			}
			gotBytes, err := os.ReadFile(outFile)
			if err != nil {
				t.Fatalf("-o missing file: %v", err)
			}
			if !strings.Contains(string(gotBytes), tc.wantSub) {
				t.Fatalf("-o file content = %q, want substring %q", string(gotBytes), tc.wantSub)
			}

			spillDir := filepath.Join(tmp, "spill", string(rune('a'+i)))
			rc, out, errOut = runCLI("", append(slices.Clone(tc.args), "--spill", spillDir)...)
			if rc != 0 || errOut != "" {
				t.Fatalf("--spill: rc=%d stdout=%q stderr=%q", rc, out, errOut)
			}
			var sum struct {
				Path   string `json:"path"`
				Bytes  int    `json:"bytes"`
				SHA256 string `json:"sha256"`
			}
			if err := json.Unmarshal([]byte(out), &sum); err != nil {
				t.Fatalf("--spill stdout not JSON summary: %v; stdout=%q", err, out)
			}
			if filepath.Ext(sum.Path) != tc.wantExt {
				t.Fatalf("--spill ext = %q, want %q (path=%s)", filepath.Ext(sum.Path), tc.wantExt, sum.Path)
			}
			spilled, err := os.ReadFile(sum.Path)
			if err != nil {
				t.Fatalf("--spill file missing: %v", err)
			}
			if len(spilled) != sum.Bytes || !strings.Contains(string(spilled), tc.wantSub) {
				t.Fatalf("--spill file len=%d summary.bytes=%d content=%q", len(spilled), sum.Bytes, string(spilled))
			}
			if strings.Contains(string(spilled), `"sha256"`) && tc.wantExt == ".txt" {
				t.Fatalf("--spill wrote spill metadata into spill file: %q", string(spilled))
			}
		})
	}

	// Invalid output path (parent is an existing regular file) fails cleanly instead of writing to stdout.
	blockingFile := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, out, errOut := runCLI("", "version", "-o", filepath.Join(blockingFile, "out.txt"))
	if rc == 0 || out != "" || errOut == "" {
		t.Fatalf("invalid -o path should fail cleanly: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}

	// Empty -o / --spill rejected with exit 2.
	for _, args := range [][]string{{"version", "-o", ""}, {"version", "--spill", ""}} {
		if rc, _, _ := runCLI("", args...); rc != 2 {
			t.Fatalf("%v: rc=%d want 2", args, rc)
		}
	}

	// Error paths never create -o or --spill files.
	errOutFile := filepath.Join(tmp, "never-created.txt")
	errSpillDir := filepath.Join(tmp, "never-spill")
	if rc, _, _ := runCLI("", "guide", "no-such-guide", "-o", errOutFile); rc != 3 {
		t.Fatalf("guide missing -o: rc=%d want 3", rc)
	}
	if _, err := os.Stat(errOutFile); !os.IsNotExist(err) {
		t.Fatalf("error must not create %s", errOutFile)
	}
	if rc, _, _ := runCLI("", "guide", "no-such-guide", "--spill", errSpillDir); rc != 3 {
		t.Fatalf("guide missing --spill: rc=%d want 3", rc)
	}
	if _, err := os.Stat(errSpillDir); !os.IsNotExist(err) {
		t.Fatalf("error must not create %s", errSpillDir)
	}

	// Control: `linear download <url> -o <file>` writes asset bytes to <file> and receipt to stdout.
	assetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("BINARY-ASSET-BYTES"))
	}))
	t.Cleanup(assetSrv.Close)
	dlPath := filepath.Join(tmp, "asset.bin")
	rc, out, errOut = runCLI("", "download", assetSrv.URL+"/asset.bin", "-o", dlPath)
	if rc != 0 || errOut != "" || !strings.Contains(out, "Downloaded 18 bytes") {
		t.Fatalf("download -o: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	dlBytes, err := os.ReadFile(dlPath)
	if err != nil || string(dlBytes) != "BINARY-ASSET-BYTES" {
		t.Fatalf("download -o file corrupted: err=%v content=%q", err, string(dlBytes))
	}
}

func TestBatchWriteUnauthenticatedPreDispatchConsistency(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("LINEAR_TEST_OS", "linux")
	t.Setenv("LINEAR_READONLY_API_KEY", "")
	_ = os.Unsetenv("LINEAR_READONLY_API_KEY")
	t.Setenv("LINEAR_API_KEY", "")
	_ = os.Unsetenv("LINEAR_API_KEY")
	t.Setenv("LINEAR_CLIENT_ID", "")
	_ = os.Unsetenv("LINEAR_CLIENT_ID")
	t.Setenv("LINEAR_CLIENT_SECRET", "")
	_ = os.Unsetenv("LINEAR_CLIENT_SECRET")

	for _, args := range [][]string{
		{"issue", "update", "ENG-1", "ENG-2", "--priority", "1", "--jsonl"},
		{"favorite", "add", "ENG-1", "ENG-2", "--jsonl"},
		{"favorite", "remove", "ENG-1", "ENG-2", "--jsonl"},
	} {
		rc, out, errOut := runCLI("", args...)
		if rc != 4 {
			t.Fatalf("%v: rc=%d want 4; stdout=%q stderr=%q", args, rc, out, errOut)
		}
		var env struct {
			OK     bool   `json:"ok"`
			Effect string `json:"effect"`
			Error  struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("%v: expected single top-level JSON error envelope, got %q (%v)", args, out, err)
		}
		if env.OK || env.Effect != "none" || env.Error.Code != "AuthError" {
			t.Fatalf("%v: unexpected envelope %+v", args, env)
		}
		if !strings.Contains(errOut, "AuthError") {
			t.Fatalf("%v: expected stderr AuthError diagnostic, got %q", args, errOut)
		}
	}

	// Offline flag validation still runs BEFORE auth on multi-ID issue update.
	rc, out, errOut := runCLI("", "issue", "update", "ENG-1", "ENG-2", "--priority", "bogus", "--jsonl")
	if rc != 2 || !strings.Contains(out, `"ValidationError"`) || !strings.Contains(errOut, "ValidationError") {
		t.Fatalf("multi-ID invalid flag before auth: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
}

func TestDebugEnvPrintsGraphQLDiagnostics(t *testing.T) {
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, _ gqlRequest) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"Upstream boom","path":["teams"],"extensions":{"code":"INTERNAL_SERVER_ERROR","traceId":"trace-xyz-999"}}]}`))
	})

	for _, args := range [][]string{
		{"team", "list", "--json"},
		{"api", `query { teams { nodes { id } } }`},
	} {
		t.Setenv("LINEAR_DEBUG", "")
		rcNoDbg, outNoDbg, errNoDbg := runCLI("", args...)
		if rcNoDbg != 1 {
			t.Fatalf("%v (no debug): rc=%d want 1; stdout=%q stderr=%q", args, rcNoDbg, outNoDbg, errNoDbg)
		}
		if strings.Contains(errNoDbg, "Debug:") || strings.Contains(errNoDbg, "trace-xyz-999") {
			t.Fatalf("%v (no debug): stderr leaked debug info: %q", args, errNoDbg)
		}

		t.Setenv("LINEAR_DEBUG", "1")
		rcDbg, outDbg, errDbg := runCLI("", args...)
		if rcDbg != rcNoDbg {
			t.Fatalf("%v (debug): rc=%d want %d", args, rcDbg, rcNoDbg)
		}
		if outDbg != outNoDbg {
			t.Fatalf("%v: LINEAR_DEBUG=1 must not change stdout JSON:\nno-debug: %q\ndebug:    %q", args, outNoDbg, outDbg)
		}
		if errDbg == errNoDbg {
			t.Fatalf("%v: LINEAR_DEBUG=1 stderr was identical to non-debug stderr: %q", args, errDbg)
		}
		if !strings.Contains(errDbg, "Debug:") || !strings.Contains(errDbg, "http_status=200") ||
			!strings.Contains(errDbg, "trace-xyz-999") || !strings.Contains(errDbg, `"teams"`) {
			t.Fatalf("%v (debug): stderr missing diagnostic details: %q", args, errDbg)
		}
	}
}

func TestSchemaDumpJSONValidationMessage(t *testing.T) {
	rc, out, errOut := runCLI("", "schema", "--json")
	if rc != 2 {
		t.Fatalf("schema --json: rc=%d want 2; stdout=%q stderr=%q", rc, out, errOut)
	}
	if strings.Contains(out, "This command does not support `--json`.") {
		t.Fatalf("schema --json should not say generic command unsupported message: %q", out)
	}
	if !strings.Contains(out, "SDL") || !strings.Contains(out, "--search") {
		t.Fatalf("schema --json should explain raw SDL and suggest type/field or --search: stdout=%q stderr=%q", out, errOut)
	}
}

func TestFinalPolishContractConsistency(t *testing.T) {
	binDir := t.TempDir()
	for _, opener := range []string{"open", "xdg-open"} {
		p := filepath.Join(binDir, opener)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	const (
		issUUID = "20000000-0000-4000-8000-000000000001"
		prjUUID = "30000000-0000-4000-8000-000000000001"
		iniUUID = "40000000-0000-4000-8000-000000000001"
		docUUID = "50000000-0000-4000-8000-000000000001"
		cmtUUID = "60000000-0000-4000-8000-000000000001"
		orgJSON = `"organization":{"id":"org1","name":"Kadoraba","urlKey":"kadoraba"}`
	)
	var gotSearchComments bool
	var clearedAssignee atomic.Bool
	var commentUpdated atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "IssueURL"):
			_, _ = w.Write([]byte(`{"data":{` + orgJSON + `,"issue":{"id":"` + issUUID + `","identifier":"ENG-1","url":"https://linear.app/kadoraba/issue/ENG-1"}}}`))
		case strings.Contains(body.Query, "ProjectWeb"):
			_, _ = w.Write([]byte(`{"data":{` + orgJSON + `,"project":{"id":"` + prjUUID + `","slugId":"p1","name":"Alpha","url":"https://linear.app/kadoraba/project/p1"}}}`))
		case strings.Contains(body.Query, "InitiativeWeb"):
			_, _ = w.Write([]byte(`{"data":{` + orgJSON + `,"initiative":{"id":"` + iniUUID + `","slugId":"i1","name":"Init","url":"https://linear.app/kadoraba/initiative/i1"}}}`))
		case strings.Contains(body.Query, "DocumentWeb"):
			_, _ = w.Write([]byte(`{"data":{` + orgJSON + `,"document":{"id":"` + docUUID + `","slugId":"d1","title":"Spec","url":"https://linear.app/kadoraba/document/d1"}}}`))
		case strings.Contains(body.Query, "SearchIssues"):
			if v, ok := body.Variables["includeComments"].(bool); ok && v {
				gotSearchComments = true
			}
			_, _ = w.Write([]byte(`{"data":{` + orgJSON + `,"searchIssues":{"nodes":[{"id":"` + issUUID + `","identifier":"ENG-1","title":"T","priority":2,"priorityLabel":"High","url":"https://linear.app/kadoraba/issue/ENG-1"}],"pageInfo":{"hasNextPage":false,"hasPreviousPage":false,"startCursor":null,"endCursor":null}}}}`))
		case strings.Contains(body.Query, "BatchIssues") || strings.Contains(body.Query, "ListIssues"):
			_, _ = w.Write([]byte(`{"data":{` + orgJSON + `,"issues":{"nodes":[{"id":"` + issUUID + `","identifier":"ENG-1","title":"T","priority":2,"priorityLabel":"High","url":"https://linear.app/kadoraba/issue/ENG-1"}],"pageInfo":{"hasNextPage":false,"hasPreviousPage":false,"startCursor":null,"endCursor":null}}}}`))
		case strings.Contains(body.Query, "issueUpdate"):
			clearedAssignee.Store(true)
			_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + issUUID + `","identifier":"ENG-1","title":"T","priority":2,"updatedAt":"2026-01-01T00:00:01Z"}}}}`))
		case strings.Contains(body.Query, "GetIssue"):
			assignee := `{"id":"user-1","name":"Alex","displayName":"alex"}`
			if clearedAssignee.Load() {
				assignee = `null`
			}
			_, _ = w.Write([]byte(`{"data":{` + orgJSON + `,"issue":{"id":"` + issUUID + `","identifier":"ENG-1","title":"T","description":"d","priority":2,"updatedAt":"2026-01-01T00:00:00Z","assignee":` + assignee + `,"team":{"id":"team-1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(body.Query, "ProjectSnap"):
			_, _ = w.Write([]byte(`{"data":{` + orgJSON + `,"project":{"id":"` + prjUUID + `","slugId":"p1","name":"Alpha","description":"d","content":"c"}}}`))
		case strings.Contains(body.Query, "GetComment"):
			b := "old"
			if commentUpdated.Load() {
				b = "new"
			}
			_, _ = w.Write([]byte(`{"data":{` + orgJSON + `,"comment":{"id":"` + cmtUUID + `","body":"` + b + `","url":"https://linear.app/kadoraba/issue/ENG-1#comment-1"}}}`))
		case strings.Contains(body.Query, "commentUpdate"):
			commentUpdated.Store(true)
			_, _ = w.Write([]byte(`{"data":{"commentUpdate":{"success":true,"comment":{"id":"` + cmtUUID + `","updatedAt":"2026-01-01T00:00:01Z"}}}}`))
		default:
			t.Errorf("unexpected query: %s", body.Query)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	// 1. All four get --web commands emit entity envelope under --json and stay silent under --quiet.
	for _, cmd := range [][]string{
		{"issue", "get", "ENG-1"},
		{"project", "get", "p1"},
		{"initiative", "get", "i1"},
		{"document", "get", "d1"},
	} {
		rc, out, errOut := runCLI("", append(append([]string(nil), cmd...), "--web", "--json", "--fields", "url")...)
		if rc != 0 || !strings.Contains(out, `"data":{"url":"https://linear.app/kadoraba/`) || !strings.Contains(out, `"organization":{"id":"org1"`) {
			t.Fatalf("%v --web --json --fields url: rc=%d out=%q err=%q", cmd, rc, out, errOut)
		}
		rc, out, errOut = runCLI("", append(append([]string(nil), cmd...), "--web", "--quiet")...)
		if rc != 0 || out != "" {
			t.Fatalf("%v --web --quiet: rc=%d out=%q err=%q", cmd, rc, out, errOut)
		}
	}

	// 2. Duplicate identical --id does not mislabel aliasOf; cursors are null; meta.organization is present.
	rc, out, errOut := runCLI("", "issue", "list", "--id", "ENG-1", "--id", "ENG-1", "--json")
	if rc != 0 {
		t.Fatalf("duplicate --id: rc=%d out=%q err=%q", rc, out, errOut)
	}
	if strings.Contains(out, `"aliasOf"`) || !strings.Contains(out, `"duplicates":1`) || !strings.Contains(out, `"startCursor":null,"endCursor":null`) || !strings.Contains(out, `"urlKey":"kadoraba"`) {
		t.Fatalf("unexpected duplicate --id output: %s", out)
	}

	// 3. issue list -p and issue search --include-comments include meta.organization and explicit PageInfo fields.
	rc, out, errOut = runCLI("", "issue", "list", "-p", "high", "--json")
	if rc != 0 || !strings.Contains(out, `"hasPreviousPage":false`) || !strings.Contains(out, `"urlKey":"kadoraba"`) {
		t.Fatalf("issue list -p high: rc=%d out=%q err=%q", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "issue", "search", "foo", "--include-comments", "--json")
	if rc != 0 || !gotSearchComments || !strings.Contains(out, `"urlKey":"kadoraba"`) {
		t.Fatalf("issue search --include-comments: rc=%d gotSearchComments=%v out=%q err=%q", rc, gotSearchComments, out, errOut)
	}

	// 4. issue update --clear-assignee works and --unassign is rejected.
	rc, out, errOut = runCLI("", "issue", "update", "ENG-1", "--clear-assignee", "--json")
	if rc != 0 || !strings.Contains(out, `"effect":"applied"`) {
		t.Fatalf("issue update --clear-assignee: rc=%d out=%q err=%q", rc, out, errOut)
	}
	rc, _, _ = runCLI("", "issue", "update", "ENG-1", "--unassign", "--json")
	if rc != 2 {
		t.Fatalf("expected --unassign to fail with exit 2, got %d", rc)
	}

	// 5. --quiet consistency: project update no-op is silent; comment update applied prints comment ID.
	rc, out, errOut = runCLI("", "project", "update", "p1", "--name", "Alpha", "--quiet")
	if rc != 0 || out != "" {
		t.Fatalf("project update no-op --quiet should be silent: rc=%d out=%q err=%q", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "issue", "comment", "update", cmtUUID, "--body", "new", "--unprotected", "--quiet")
	if rc != 0 || strings.TrimSpace(out) != cmtUUID {
		t.Fatalf("comment update applied --quiet should print ID: rc=%d out=%q err=%q", rc, out, errOut)
	}

	// 6. usage api --json reports writes: true for linear api.
	rc, out, errOut = runCLI("", "usage", "api", "--json")
	if rc != 0 || !strings.Contains(out, `"writes":true`) {
		t.Fatalf("usage api --json: expected writes:true, got rc=%d out=%q err=%q", rc, out, errOut)
	}
}
