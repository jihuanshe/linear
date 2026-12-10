package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// TestFavoriteBatchTextUnknownExplainsStop asserts text-mode batch favorites
// say on stderr which target became unknown and that the rest were skipped,
// matching multi-ID `issue update`.
func TestFavoriteBatchTextUnknownExplainsStop(t *testing.T) {
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "favoriteCreate"):
			w.WriteHeader(500)
		case strings.Contains(req.Query, "favorites("):
			_, _ = w.Write([]byte(`{"data":{"favorites":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		default:
			_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", 0)))
		}
	})
	rc, out, errOut := runCLI("", "favorite", "add", "ENG-1", "ENG-2", "--type", "issue")
	if rc != 7 {
		t.Fatalf("rc=%d stdout=%s stderr=%s, want 7", rc, out, errOut)
	}
	if !strings.Contains(errOut, "ENG-1: unknown") || !strings.Contains(errOut, "stopping remaining 1 item(s)") {
		t.Fatalf("stderr must explain the unknown stop, got %q", errOut)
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
