package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jihuanshe/linear/internal/clierr"
)

// TestMutationSuccessWithErrorsIsAppliedEverywhere pins SPEC §5: a mutation
// whose receipt says `success: true` was applied, so GraphQL errors next to it
// end in VerificationError (exit 8, effect applied), never in unknown (7).
func TestMutationSuccessWithErrorsIsAppliedEverywhere(t *testing.T) {
	const partialErr = `"errors":[{"message":"Receipt field failed","path":["x"]}]`
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "commentDelete"):
			_, _ = w.Write([]byte(`{"data":{"commentDelete":{"success":true,"entityId":"c1"}},` + partialErr + `}`))
		case strings.Contains(req.Query, "commentUpdate"):
			_, _ = w.Write([]byte(`{"data":{"commentUpdate":{"success":true,"comment":{"id":"c1","body":"new"}}},` + partialErr + `}`))
		case strings.Contains(req.Query, "commentResolve"):
			_, _ = w.Write([]byte(`{"data":{"commentResolve":{"success":true,"comment":{"id":"c1","resolvedAt":"2026-01-01T00:00:00Z"}}},` + partialErr + `}`))
		case strings.Contains(req.Query, "favoriteCreate"):
			_, _ = w.Write([]byte(`{"data":{"favoriteCreate":{"success":true,"favorite":{"id":"f1","type":"issue"}}},` + partialErr + `}`))
		case strings.Contains(req.Query, "attachmentLinkURL"):
			_, _ = w.Write([]byte(`{"data":{"attachmentLinkURL":{"success":true,"attachment":{"id":"a1"}}},` + partialErr + `}`))
		case strings.Contains(req.Query, "favorites("):
			_, _ = w.Write([]byte(`{"data":{"favorites":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
		case strings.Contains(req.Query, "comment(id"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"comment":{"id":"c1","body":"old","parent":null,"resolvedAt":null,"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1"}}}}`))
		default:
			_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "d", 0)))
		}
	})

	for _, args := range [][]string{
		{"issue", "comment", "delete", "c1", "--yes"},
		{"issue", "comment", "update", "c1", "--body", "new", "--unprotected"},
		{"issue", "comment", "resolve", "c1"},
		{"favorite", "add", "ENG-1", "--type", "issue"},
		{"issue", "attach", "ENG-1", "https://example.com/x"},
	} {
		rc, out, errOut := runCLI("", append(args, "--json")...)
		var env clierr.Envelope
		if err := json.Unmarshal([]byte(out), &env); err != nil || rc != 8 || env.Effect != "applied" || env.Error.Code != "VerificationError" ||
			env.Error.Details["verification"] != "unavailable" || strings.Contains(out, "http_status=") {
			t.Errorf("%v: expected applied/unavailable without debug details, rc=%d stdout=%s stderr=%s", args, rc, out, errOut)
		}
	}
}

func TestMutationInvalidReceiptKeepsDecoderErrorOutOfJSON(t *testing.T) {
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, _ gqlRequest) {
		_, _ = w.Write([]byte(`{"data":{"commentDelete":{"success":true,"entityId":42}}}`))
	})
	t.Setenv("LINEAR_DEBUG", "1")
	rc, out, stderr := runCLI("", "issue", "comment", "delete", "c1", "--yes", "--json")
	var env clierr.Envelope
	if err := json.Unmarshal([]byte(out), &env); err != nil || rc != 8 || env.Effect != "applied" || env.Error.Code != "VerificationError" ||
		env.Error.Details["verification"] != "unavailable" || strings.Contains(out, "cannot unmarshal") || !strings.Contains(stderr, "cannot unmarshal") {
		t.Fatalf("expected decoder failure in debug stderr only, rc=%d stdout=%s stderr=%s", rc, out, stderr)
	}
}

func TestClosedStdoutKeepsAppliedEffect(t *testing.T) {
	// Only a real stdout pipe exercises Go's default SIGPIPE exit.
	if os.Getenv("LINEAR_TEST_CLOSED_STDOUT") == "1" {
		serveLinear(t, func(w http.ResponseWriter, _ *http.Request, _ gqlRequest) {
			_, _ = w.Write([]byte(`{"data":{"commentDelete":{"success":true,"entityId":"c1"}}}`))
		})
		os.Exit(Run([]string{"issue", "comment", "delete", "c1", "--yes"}, BuildInfo{}, os.Stdin, os.Stdout, os.Stderr, false))
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), "LINEAR_TEST_CLOSED_STDOUT=1")
	cmd.Stdout, cmd.Stderr = w, &stderr
	if err := cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 8 || !strings.Contains(stderr.String(), "effect=applied") {
		t.Fatalf("expected exit 8 after confirmed deletion: err=%v stderr=%q", err, stderr.String())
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
