package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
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
		var env struct {
			Effect string `json:"effect"`
			Error  struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal([]byte(out), &env)
		if rc != 8 || env.Effect != "applied" || env.Error.Code != "VerificationError" {
			t.Errorf("%v: rc=%d effect=%q code=%q, want 8 applied VerificationError; stdout=%s stderr=%s", args, rc, env.Effect, env.Error.Code, out, errOut)
		}
	}
}
