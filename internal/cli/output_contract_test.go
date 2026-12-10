package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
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

	// 4. Flat commands project relative to top-level object (and array elements for guide --list).
	rc, out, errOut = runCLI("", "auth", "whoami", "--json", "--fields", "actor,organization.urlKey")
	if rc != 0 || strings.TrimSpace(out) != `{"actor":"user","organization":{"urlKey":"kadoraba"}}` {
		t.Fatalf("auth whoami --fields: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "rate-limit", "--json", "--fields", "kind")
	if rc != 0 || strings.TrimSpace(out) != `{"kind":"api"}` {
		t.Fatalf("rate-limit --fields: rc=%d stdout=%q stderr=%q", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "guide", "--list", "--json", "--fields", "name")
	if rc != 0 || !strings.Contains(out, `{"name":"core"}`) || strings.Contains(out, `"description"`) {
		t.Fatalf("guide --list --fields: rc=%d stdout=%q stderr=%q", rc, out, errOut)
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
