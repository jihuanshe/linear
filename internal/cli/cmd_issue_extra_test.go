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

	"github.com/jihuanshe/linear/internal/clierr"
)

func TestIssueAttachKeepsAssetURLOnReceiptFailure(t *testing.T) {
	var srvURL string
	var confirmed atomic.Bool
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
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"attachmentCreate": map[string]any{"success": confirmed.Load(), "attachment": nil}}})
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

	for _, tc := range []struct {
		confirmed bool
		exit      int
		effect    clierr.Effect
	}{{false, 7, "unknown"}, {true, 8, "applied"}} {
		confirmed.Store(tc.confirmed)
		rc, out, stderr := runCLI("", "issue", "attach", "ENG-1", fp, "--json")
		var env clierr.Envelope
		if err := json.Unmarshal([]byte(out), &env); err != nil || rc != tc.exit || env.Effect != tc.effect ||
			env.Error.Details["assetUrl"] != "https://uploads.linear.app/org/a/f.txt" || tc.confirmed && env.Error.Details["verification"] != "different" {
			t.Fatalf("confirmed=%t rc=%d stdout=%s stderr=%s", tc.confirmed, rc, out, stderr)
		}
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
		{"issue", "attach", "ENG-1", "https://[::1", "--json"},
		{"issue", "attach", "ENG-1", "https://example.com/a b", "--json"},
		{"issue", "attach", "ENG-1", " https://example.com/a", "--json"},
		{"issue", "attach", "ENG-1", "https://example.com/a\tb", "--json"},
		{"issue", "attach", "ENG-1", "https://example.com", "--title", "", "--json"},
		{"issue", "attach", "ENG-1", "https://example.com", "--public=false", "--json"},
		{"issue", "attach", "ENG-1", "ftp://example.com/report.txt", "--json"},
		{"issue", "attach", "ENG-1", "javascript:alert(1)", "--json"},
		{"issue", "attach", "ENG-1", "file:///etc/passwd", "--json"},
		{"issue", "attach", "ENG-1", "data:text/plain,hello", "--json"},
	} {
		out.Reset()
		errBuf.Reset()
		rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
		if rc != 2 || hits.Load() != 0 {
			t.Fatalf("%v: expected offline exit 2 with 0 hits, got rc=%d hits=%d out=%s", args, rc, hits.Load(), out.String())
		}
		if strings.HasPrefix(args[3], "ftp:") || strings.HasPrefix(args[3], "javascript:") || strings.HasPrefix(args[3], "file:") || strings.HasPrefix(args[3], "data:") {
			if !strings.Contains(out.String(), "Unsupported URL scheme") {
				t.Fatalf("%v: expected Unsupported URL scheme message, got %s", args, out.String())
			}
		}
	}

	out.Reset()
	errBuf.Reset()
	rc := Run([]string{"issue", "attach", "ENG-1", "https://example.com", "--json"}, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(""), &out, &errBuf, false)
	if rc != 8 || !strings.Contains(out.String(), `"effect":"applied"`) {
		t.Fatalf("expected exit 8 (applied, receipt lacks id) for empty attachment id, got rc=%d stdout=%s", rc, out.String())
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
	// Changing conclusion on already-resolved thread is rejected with ConflictError exit 6 and 0 extra mutations.
	if rc, body := run("issue", "comment", "resolve", rootID, "--resolving-comment", reply2, "--json"); rc != 6 || muts.Load() != 1 ||
		!strings.Contains(body, `"code":"ConflictError"`) ||
		!strings.Contains(body, "different resolving comment") ||
		!strings.Contains(body, "issue comment resolve") ||
		!strings.Contains(body, "--reopen") {
		t.Fatalf("different conclusion on resolved thread: rc=%d muts=%d body=%s", rc, muts.Load(), body)
	}
	// Thread resolved without a resolving comment: idempotent receipt keeps resolvingComment: null,
	// and passing --resolving-comment returns ConflictError exit 6 with accurate message.
	resolvedBy = ""
	if rc, body := run("issue", "comment", "resolve", rootID, "--json"); rc != 0 || muts.Load() != 1 {
		t.Fatalf("repeat resolve without resolvingComment: rc=%d muts=%d body=%s", rc, muts.Load(), body)
	} else {
		var env struct {
			Effect string         `json:"effect"`
			Data   map[string]any `json:"data"`
		}
		if err := json.Unmarshal([]byte(body), &env); err != nil {
			t.Fatalf("unmarshal effect-none receipt: %v body=%s", err, body)
		}
		if env.Effect != "none" {
			t.Fatalf("effect = %q, want none", env.Effect)
		}
		if val, ok := env.Data["resolvingComment"]; !ok || val != nil {
			t.Fatalf("data.resolvingComment present=%v val=%#v, want explicit null", ok, val)
		}
	}
	if rc, body := run("issue", "comment", "resolve", rootID, "--resolving-comment", reply1, "--json"); rc != 6 || muts.Load() != 1 ||
		!strings.Contains(body, `"code":"ConflictError"`) ||
		!strings.Contains(body, "without a resolving comment") ||
		!strings.Contains(body, "--reopen") {
		t.Fatalf("adding resolving comment to thread resolved without one: rc=%d muts=%d body=%s", rc, muts.Load(), body)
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

// TestUploadSlotAloneIsNotAppliedWhenPutNeverDispatched asserts a presigned
// slot only prepares the upload: when the PUT cannot even be built, `upload`
// and `issue attach <file>` report effect none, not applied.
func TestUploadSlotAloneIsNotAppliedWhenPutNeverDispatched(t *testing.T) {
	var puts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, r *http.Request, req gqlRequest) {
		switch {
		case r.Method == http.MethodPut:
			puts.Add(1)
		case strings.Contains(req.Query, "fileUpload"):
			_, _ = w.Write([]byte(`{"data":{"fileUpload":{"success":true,"uploadFile":{"assetUrl":"https://uploads.linear.app/org/a/f.txt","uploadUrl":"http://127.0.0.1/%zz","contentType":"text/plain","filename":"f.txt","size":3,"headers":[]}}}}`))
		default:
			_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", 0)))
		}
	})
	fp := writeTemp(t, "f.txt", "abc")
	for _, args := range [][]string{
		{"upload", fp, "--json"},
		{"issue", "attach", "ENG-1", fp, "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 5 || !strings.Contains(out, `"effect":"none"`) || !strings.Contains(out, `"NetworkError"`) {
			t.Errorf("%v: rc=%d stdout=%s, want NetworkError/none exit 5", args, rc, out)
		}
	}
	if n := puts.Load(); n != 0 {
		t.Fatalf("PUT requests = %d, want 0", n)
	}
}

// TestUploadSlotFailureIsNotAFileEffect asserts a failed presigned-slot step
// never reports a file write: whether Linear confirmed the slot but its fields
// failed, or the slot outcome is unknown, `upload` and `issue attach <file>`
// send no PUT or attachment, report effect none, and keep the slot state in
// error.details.
func TestUploadSlotFailureIsNotAFileEffect(t *testing.T) {
	for _, sc := range []struct {
		name, slotResp, slot string
	}{
		{"slot created, fields failed", `{"data":{"fileUpload":{"success":true,"uploadFile":null}},"errors":[{"message":"uploadFile failed","path":["fileUpload","uploadFile"]}]}`, "created"},
		{"slot outcome unknown", `{"data":null,"errors":[{"message":"assetUrl failed","path":["fileUpload","uploadFile","assetUrl"]}]}`, "unknown"},
	} {
		var puts, attaches atomic.Int32
		serveLinear(t, func(w http.ResponseWriter, r *http.Request, req gqlRequest) {
			switch {
			case r.Method == http.MethodPut:
				puts.Add(1)
			case strings.Contains(req.Query, "fileUpload"):
				_, _ = w.Write([]byte(sc.slotResp))
			case strings.Contains(req.Query, "attachmentCreate"):
				attaches.Add(1)
				w.WriteHeader(500)
			default:
				_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", 0)))
			}
		})
		fp := writeTemp(t, "f.txt", "abc")
		for _, args := range [][]string{
			{"upload", fp, "--json"},
			{"issue", "attach", "ENG-1", fp, "--json"},
		} {
			rc, out, _ := runCLI("", args...)
			if rc != 1 || !strings.Contains(out, `"effect":"none"`) || !strings.Contains(out, `"GraphQLError"`) || !strings.Contains(out, `"slot":"`+sc.slot+`"`) {
				t.Errorf("%s %v: rc=%d stdout=%s, want GraphQLError/none exit 1 with slot %q", sc.name, args[0], rc, out, sc.slot)
			}
		}
		if puts.Load() != 0 || attaches.Load() != 0 {
			t.Errorf("%s: PUT=%d attachmentCreate=%d, want 0", sc.name, puts.Load(), attaches.Load())
		}
	}
}

func TestIssueDeleteTrashedIsIdempotent(t *testing.T) {
	var muts atomic.Int32
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		if strings.Contains(req.Query, "issueDelete") {
			muts.Add(1)
			_, _ = w.Write([]byte(`{"data":{"issueDelete":{"success":true,"entity":{"id":"` + testIssueUUID + `"}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"T","priority":0,"trashed":true,"archivedAt":"2026-01-01T00:00:00Z","url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"team-1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
	})

	rc, out, _ := runCLI("", "issue", "delete", "ENG-1", "--yes", "--json")
	if rc != 0 || muts.Load() != 0 {
		t.Fatalf("soft delete trashed issue: rc=%d muts=%d out=%s", rc, muts.Load(), out)
	}
	var env struct {
		OK     bool           `json:"ok"`
		Effect string         `json:"effect"`
		Data   map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || !env.OK || env.Effect != "none" || env.Data["identifier"] != "ENG-1" || env.Data["permanent"] != false {
		t.Fatalf("unexpected idempotent delete receipt: %s", out)
	}

	rc, out, _ = runCLI("", "issue", "delete", "ENG-1", "--yes")
	if rc != 0 || muts.Load() != 0 || !strings.Contains(out, "already trashed") {
		t.Fatalf("text soft delete trashed issue: rc=%d muts=%d out=%q", rc, muts.Load(), out)
	}

	// Permanent delete of an already-trashed issue still dispatches the mutation.
	rc, out, _ = runCLI("", "issue", "delete", "ENG-1", "--permanent", "--yes", "--json")
	if rc != 0 || muts.Load() != 1 || !strings.Contains(out, `"effect":"applied"`) {
		t.Fatalf("permanent delete trashed issue: rc=%d muts=%d out=%s", rc, muts.Load(), out)
	}
}

func TestIssueCommentAddOnTrashedOrArchivedReturnsConflict(t *testing.T) {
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
				if strings.Contains(req.Query, "commentCreate") {
					muts.Add(1)
					w.WriteHeader(500)
					return
				}
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"T","priority":0,"trashed":` + sc.trashed + `,"archivedAt":` + sc.archivedAt + `,"url":"https://linear.app/kadoraba/issue/ENG-1","team":{"id":"team-1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
			})
			rc, out, _ := runCLI("", "issue", "comment", "add", "ENG-1", "--body", "hello", "--json")
			if rc != 6 || muts.Load() != 0 || !strings.Contains(out, `"code":"ConflictError"`) {
				t.Fatalf("expected ConflictError exit 6 and 0 muts, got rc=%d muts=%d out=%s", rc, muts.Load(), out)
			}
		})
	}
}

func TestIssueAttachDuplicateURLIdempotentAndUpsert(t *testing.T) {
	const attURL = "https://example.com/spec"
	var linkCalls, createCalls atomic.Int32
	var lastCreateInput map[string]any
	var stored map[string]any

	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "IssueAttachmentsByURL"):
			nodes := []any{}
			if stored != nil {
				nodes = append(nodes, stored)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"issue": map[string]any{
						"attachments": map[string]any{
							"nodes":    nodes,
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
						},
					},
				},
			})
		case strings.Contains(req.Query, "attachmentLinkURL"):
			linkCalls.Add(1)
			if stored != nil {
				// Mirror live Linear behavior: duplicate attachmentLinkURL fails.
				_, _ = w.Write([]byte(`{"errors":[{"message":"Unable to create issue attachment"}]}`))
				return
			}
			title, _ := req.Variables["title"].(string)
			if title == "" {
				title = "Example Page Title"
			}
			stored = map[string]any{
				"id":         "att-1",
				"title":      title,
				"subtitle":   "Fetched subtitle",
				"url":        attURL,
				"sourceType": "api",
				"metadata":   map[string]any{},
				"createdAt":  "2026-01-01T00:00:00Z",
				"updatedAt":  "2026-01-01T00:00:00Z",
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"attachmentLinkURL": map[string]any{"success": true, "attachment": stored}},
			})
		case strings.Contains(req.Query, "attachmentCreate"):
			createCalls.Add(1)
			inp, _ := req.Variables["input"].(map[string]any)
			lastCreateInput = inp
			if stored == nil {
				stored = map[string]any{
					"id":         "att-1",
					"title":      inp["title"],
					"subtitle":   inp["subtitle"],
					"url":        inp["url"],
					"sourceType": "api",
					"metadata":   map[string]any{},
					"createdAt":  "2026-01-01T00:00:00Z",
					"updatedAt":  "2026-01-01T00:00:00Z",
				}
			} else {
				if v, ok := inp["title"]; ok {
					stored["title"] = v
				}
				if v, ok := inp["subtitle"]; ok {
					stored["subtitle"] = v
				}
				if v, ok := inp["metadata"]; ok {
					stored["metadata"] = v
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"attachmentCreate": map[string]any{"success": true, "attachment": stored}},
			})
		default:
			_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "body", 0)))
		}
	})

	// 1. Initial attach without flags uses attachmentLinkURL so Linear can fetch page title.
	rc, out, errOut := runCLI("", "issue", "attach", "ENG-1", attURL, "--json")
	if rc != 0 || linkCalls.Load() != 1 || createCalls.Load() != 0 || !strings.Contains(out, `"effect":"applied"`) {
		t.Fatalf("initial attach: rc=%d link=%d create=%d out=%s err=%s", rc, linkCalls.Load(), createCalls.Load(), out, errOut)
	}

	// 2. Duplicate attach with no flags is idempotent (effect: none, 0 mutations).
	rc, out, errOut = runCLI("", "issue", "attach", "ENG-1", attURL, "--json")
	if rc != 0 || linkCalls.Load() != 1 || createCalls.Load() != 0 || !strings.Contains(out, `"effect":"none"`) || !strings.Contains(out, `"id":"att-1"`) {
		t.Fatalf("duplicate no-op: rc=%d link=%d create=%d out=%s err=%s", rc, linkCalls.Load(), createCalls.Load(), out, errOut)
	}

	// 3. Duplicate attach with identical empty --metadata '{}' is also idempotent (effect: none).
	rc, out, errOut = runCLI("", "issue", "attach", "ENG-1", attURL, "--metadata", "{}", "--json")
	if rc != 0 || linkCalls.Load() != 1 || createCalls.Load() != 0 || !strings.Contains(out, `"effect":"none"`) {
		t.Fatalf("duplicate empty metadata no-op: rc=%d link=%d create=%d out=%s err=%s", rc, linkCalls.Load(), createCalls.Load(), out, errOut)
	}

	// 4. Duplicate attach with new --title updates via attachmentCreate (not attachmentLinkURL) and omits subtitle/metadata.
	rc, out, errOut = runCLI("", "issue", "attach", "ENG-1", attURL, "--title", "Custom Title", "--json")
	if rc != 0 || linkCalls.Load() != 1 || createCalls.Load() != 1 || !strings.Contains(out, `"effect":"applied"`) {
		t.Fatalf("duplicate update title: rc=%d link=%d create=%d out=%s err=%s", rc, linkCalls.Load(), createCalls.Load(), out, errOut)
	}
	if lastCreateInput["title"] != "Custom Title" {
		t.Fatalf("expected title Custom Title, got %#v", lastCreateInput)
	}
	if _, hasSub := lastCreateInput["subtitle"]; hasSub {
		t.Fatalf("omitted --subtitle must not be sent on title-only update: %#v", lastCreateInput)
	}
	if _, hasMeta := lastCreateInput["metadata"]; hasMeta {
		t.Fatalf("omitted --metadata must not be sent on title-only update: %#v", lastCreateInput)
	}

	// 5. Repeating same --title is idempotent (effect: none).
	rc, out, errOut = runCLI("", "issue", "attach", "ENG-1", attURL, "--title", "Custom Title", "--json")
	if rc != 0 || createCalls.Load() != 1 || !strings.Contains(out, `"effect":"none"`) {
		t.Fatalf("repeat same title: rc=%d create=%d out=%s err=%s", rc, createCalls.Load(), out, errOut)
	}

	// 6. Updating only --metadata preserves existing title.
	rc, out, errOut = runCLI("", "issue", "attach", "ENG-1", attURL, "--metadata", `{"env":"prod"}`, "--json")
	if rc != 0 || createCalls.Load() != 2 || !strings.Contains(out, `"effect":"applied"`) {
		t.Fatalf("update metadata: rc=%d create=%d out=%s err=%s", rc, createCalls.Load(), out, errOut)
	}
	if lastCreateInput["title"] != "Custom Title" {
		t.Fatalf("expected preserved title Custom Title, got %#v", lastCreateInput)
	}

	// 7. Repeating same --metadata is idempotent (effect: none).
	rc, out, errOut = runCLI("", "issue", "attach", "ENG-1", attURL, "--metadata", `{"env":"prod"}`, "--json")
	if rc != 0 || createCalls.Load() != 2 || !strings.Contains(out, `"effect":"none"`) {
		t.Fatalf("repeat same metadata: rc=%d create=%d out=%s err=%s", rc, createCalls.Load(), out, errOut)
	}

	// 8. Updating only --subtitle preserves existing title and metadata.
	rc, out, errOut = runCLI("", "issue", "attach", "ENG-1", attURL, "--subtitle", "Updated Sub", "--json")
	if rc != 0 || createCalls.Load() != 3 || !strings.Contains(out, `"effect":"applied"`) {
		t.Fatalf("update subtitle: rc=%d create=%d out=%s err=%s", rc, createCalls.Load(), out, errOut)
	}
	if lastCreateInput["title"] != "Custom Title" || lastCreateInput["subtitle"] != "Updated Sub" {
		t.Fatalf("unexpected subtitle update input: %#v", lastCreateInput)
	}
}

func TestArchivedTrashedIssueGuardsForRelationAndComments(t *testing.T) {
	const (
		iss1 = "20000000-0000-4000-8000-000000000001"
		iss2 = "20000000-0000-4000-8000-000000000002"
		cid  = "c0000000-0000-4000-8000-000000000001"
	)

	// 1. issue relation add: trashed source or trashed target both return ConflictError exit 6 with 0 mutations.
	for _, sc := range []struct {
		name       string
		srcTrashed bool
		dstTrashed bool
	}{
		{"trashed-source", true, false},
		{"trashed-target", false, true},
	} {
		t.Run("relation-"+sc.name, func(t *testing.T) {
			var muts atomic.Int32
			serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
				if strings.Contains(req.Query, "mutation ") {
					muts.Add(1)
					w.WriteHeader(500)
					return
				}
				id, _ := req.Variables["id"].(string)
				uid, ident, trashed := iss1, "ENG-1", sc.srcTrashed
				if id == "ENG-2" || id == iss2 {
					uid, ident, trashed = iss2, "ENG-2", sc.dstTrashed
				}
				trStr, archStr := "false", "null"
				if trashed {
					trStr, archStr = "true", `"2026-01-01T00:00:00Z"`
				}
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"` + uid + `","identifier":"` + ident + `","title":"T","priority":0,"trashed":` + trStr + `,"archivedAt":` + archStr + `,"url":"https://linear.app/kadoraba/issue/` + ident + `","team":{"id":"t1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
			})
			rc, out, _ := runCLI("", "issue", "relation", "add", "ENG-1", "blocks", "ENG-2", "--json")
			if rc != 6 || muts.Load() != 0 || !strings.Contains(out, `"code":"ConflictError"`) {
				t.Fatalf("expected ConflictError exit 6 and 0 muts, got rc=%d muts=%d out=%s", rc, muts.Load(), out)
			}
		})
	}

	// 2. issue comment update / resolve / resolve --reopen on archived comment or comment under trashed/archived issue.
	for _, sc := range []struct {
		name         string
		commentArch  string
		issueArch    string
		issueTrashed string
		resolvedAt   string
		cmdArgs      []string
	}{
		{"update-archived-comment", `"2026-01-01T00:00:00Z"`, "null", "false", "null", []string{"issue", "comment", "update", cid, "--body", "new", "--unprotected", "--json"}},
		{"update-trashed-issue", "null", `"2026-01-01T00:00:00Z"`, "true", "null", []string{"issue", "comment", "update", cid, "--body", "new", "--unprotected", "--json"}},
		{"resolve-archived-comment", `"2026-01-01T00:00:00Z"`, "null", "false", "null", []string{"issue", "comment", "resolve", cid, "--json"}},
		{"resolve-trashed-issue", "null", `"2026-01-01T00:00:00Z"`, "true", "null", []string{"issue", "comment", "resolve", cid, "--json"}},
		{"reopen-trashed-issue", "null", `"2026-01-01T00:00:00Z"`, "true", `"2026-01-01T00:00:00Z"`, []string{"issue", "comment", "resolve", cid, "--reopen", "--json"}},
	} {
		t.Run("comment-"+sc.name, func(t *testing.T) {
			var muts atomic.Int32
			serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
				if strings.Contains(req.Query, "mutation ") {
					muts.Add(1)
					w.WriteHeader(500)
					return
				}
				_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"comment":{"id":"` + cid + `","body":"old","archivedAt":` + sc.commentArch + `,"resolvedAt":` + sc.resolvedAt + `,"parent":null,"resolvingComment":null,"issue":{"id":"` + iss1 + `","identifier":"ENG-1","archivedAt":` + sc.issueArch + `,"trashed":` + sc.issueTrashed + `}}}}`))
			})
			rc, out, _ := runCLI("", sc.cmdArgs...)
			if rc != 6 || muts.Load() != 0 || !strings.Contains(out, `"code":"ConflictError"`) {
				t.Fatalf("expected ConflictError exit 6 and 0 muts, got rc=%d muts=%d out=%s", rc, muts.Load(), out)
			}
		})
	}
}

func TestIssueRelationAddReceiptShapeConsistent(t *testing.T) {
	const (
		iss1  = "20000000-0000-4000-8000-000000000001"
		iss2  = "20000000-0000-4000-8000-000000000002"
		relID = "30000000-0000-4000-8000-000000000001"
	)
	created := false
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "OutRelations"):
			nodes := `[]`
			if created {
				nodes = `[{"id":"` + relID + `","type":"blocks","issue":{"id":"` + iss1 + `","identifier":"ENG-1","title":"One"},"relatedIssue":{"id":"` + iss2 + `","identifier":"ENG-2","title":"Two"}}]`
			}
			_, _ = w.Write([]byte(`{"data":{"issue":{"relations":{"nodes":` + nodes + `,"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(req.Query, "InRelations"):
			_, _ = w.Write([]byte(`{"data":{"issue":{"relations":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		case strings.Contains(req.Query, "issueRelationCreate"):
			created = true
			_, _ = w.Write([]byte(`{"data":{"issueRelationCreate":{"success":true,"issueRelation":{"id":"` + relID + `","type":"blocks","issue":{"id":"` + iss1 + `","identifier":"ENG-1","title":"One"},"relatedIssue":{"id":"` + iss2 + `","identifier":"ENG-2","title":"Two"}}}}}`))
		default:
			id, _ := req.Variables["id"].(string)
			uid, ident, title := iss1, "ENG-1", "One"
			if id == "ENG-2" || id == iss2 {
				uid, ident, title = iss2, "ENG-2", "Two"
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"issue":{"id":"` + uid + `","identifier":"` + ident + `","title":"` + title + `","priority":0,"url":"https://linear.app/kadoraba/issue/` + ident + `","team":{"id":"t1","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		}
	})

	rc1, out1, err1 := runCLI("", "issue", "relation", "add", "ENG-1", "blocks", "ENG-2", "--json")
	if rc1 != 0 {
		t.Fatalf("first relation add: rc=%d err=%s", rc1, err1)
	}
	rc2, out2, err2 := runCLI("", "issue", "relation", "add", "ENG-1", "blocks", "ENG-2", "--json")
	if rc2 != 0 {
		t.Fatalf("second relation add: rc=%d err=%s", rc2, err2)
	}
	var r1, r2 struct {
		Effect string         `json:"effect"`
		Data   map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(out1), &r1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out2), &r2); err != nil {
		t.Fatal(err)
	}
	if r1.Effect != "applied" || r2.Effect != "none" {
		t.Fatalf("effects = (%q, %q), want (applied, none)", r1.Effect, r2.Effect)
	}
	if len(r1.Data) != len(r2.Data) {
		t.Fatalf("data keys mismatch: applied=%#v none=%#v", r1.Data, r2.Data)
	}
	for k := range r1.Data {
		if _, ok := r2.Data[k]; !ok {
			t.Fatalf("key %q missing from effect=none data: %#v", k, r2.Data)
		}
	}
	if _, hasDir := r2.Data["direction"]; hasDir {
		t.Fatalf("effect=none data must not include direction: %#v", r2.Data)
	}

	// A returned blocks edge between the correct issues is not a duplicate edge.
	created = false
	rc, out, stderr := runCLI("", "issue", "relation", "add", "ENG-1", "duplicate", "ENG-2", "--json")
	var env clierr.Envelope
	if err := json.Unmarshal([]byte(out), &env); err != nil || rc != 8 || env.Effect != "applied" || env.Error.Code != "VerificationError" || env.Error.Details["verification"] != "different" {
		t.Fatalf("wrong relation type: rc=%d stdout=%s stderr=%s", rc, out, stderr)
	}
}
