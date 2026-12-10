package cli

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	storedBulletRe = regexp.MustCompile(`(?m)^(\s*)- `)
	storedLinkRe   = regexp.MustCompile(`\]\(([^)<>\s]+)\)`)
)

// linearStoredMarkdown models how Linear stores Document, Project, Initiative
// and Comment Markdown (observed downstream): trailing whitespace is trimmed,
// "- " bullets become "* ", and non-ASCII link URLs are percent-encoded.
func linearStoredMarkdown(s string) string {
	s = storedBulletRe.ReplaceAllString(strings.TrimRight(s, " \t\n"), "${1}* ")
	return storedLinkRe.ReplaceAllStringFunc(s, func(m string) string {
		var b strings.Builder
		for _, r := range m[2 : len(m)-1] {
			if r < 0x80 {
				b.WriteRune(r)
			} else {
				b.WriteString(url.PathEscape(string(r)))
			}
		}
		return "](<" + b.String() + ">)"
	})
}

// dropLastLine models Linear storing really different content.
func dropLastLine(s string) string {
	s = strings.TrimRight(s, "\n")
	return s[:strings.LastIndex(s, "\n")]
}

// serveMarkdownObject serves one Document, Project, Initiative and Comment
// sharing a single Markdown text: every mutation stores its content or body
// through store, and every read returns the stored text. It returns the
// written inputs.
func serveMarkdownObject(t *testing.T, initial string, store func(string) string) *[]string {
	t.Helper()
	var mu sync.Mutex
	stored := initial
	var written []string
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(req.Query, "mutation ") {
			input, _ := req.Variables["input"].(map[string]any)
			text, ok := input["content"].(string)
			if !ok {
				text, _ = input["body"].(string)
			}
			written = append(written, text)
			stored = store(text)
			for _, root := range []string{"documentUpdate", "projectUpdate", "initiativeUpdate", "commentUpdate"} {
				if strings.Contains(req.Query, root) {
					entity := strings.TrimSuffix(root, "Update")
					_, _ = w.Write([]byte(`{"data":{"` + root + `":{"success":true,"` + entity + `":{"id":"obj-1","name":"Server name","title":"Server title"}}}}`))
					return
				}
			}
			t.Errorf("unexpected mutation: %s", req.Query)
			return
		}
		if strings.Contains(req.Query, "DocumentCommentAnchors") {
			_, _ = w.Write([]byte(`{"data":{"document":{"comments":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
			return
		}
		text, _ := json.Marshal(stored)
		_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},` +
			`"document":{"id":"obj-1","slugId":"d1","title":"Doc","content":` + string(text) + `},` +
			`"project":{"id":"obj-1","slugId":"p1","name":"Proj","content":` + string(text) + `},` +
			`"initiative":{"id":"obj-1","slugId":"i1","name":"Init","status":"Active","content":` + string(text) + `},` +
			`"comment":{"id":"obj-1","body":` + string(text) + `,"resolvedAt":null,"resolvingComment":null,"parent":null,"issue":{"id":"iss-1"}}}}`))
	})
	return &written
}

const releaseChecklist = "# 发布清单\n\n- 第一步\n- 第二步：见 [反馈](https://example.com/反馈)\n"

// TestMarkdownReadBackAcceptsLinearNormalization covers every Markdown long
// text read back after a write: Linear's equivalent rewrites (bullet markers,
// percent-encoded link URLs) verify as normalized, while the mutation still
// sends the text exactly as given.
func TestMarkdownReadBackAcceptsLinearNormalization(t *testing.T) {
	bodyFile := writeTemp(t, "last.md", releaseChecklist)
	baseFile := writeTemp(t, "base.json", `{"meta":{"organization":{"id":"org1"}},"data":{"id":"obj-1","title":"Doc","content":"旧正文"}}`)
	cases := []struct {
		name, initial, field, want string
		args                       []string
	}{
		{"document update content-file base-file", "旧正文", "content", releaseChecklist,
			[]string{"document", "update", "obj-1", "--content-file", bodyFile, "--base-file", baseFile}},
		{"document update replace", "- 第一步\n- 第二步", "content", "- 第一步\n- 第二步：见 [反馈](https://example.com/反馈)",
			[]string{"document", "update", "obj-1", "--replace-old", "第二步", "--replace-new", "第二步：见 [反馈](https://example.com/反馈)", "--unprotected"}},
		{"project update content", "旧正文", "content", releaseChecklist,
			[]string{"project", "update", "obj-1", "--content-file", bodyFile, "--unprotected"}},
		{"initiative update content", "旧正文", "content", releaseChecklist,
			[]string{"initiative", "update", "obj-1", "--content", releaseChecklist, "--unprotected"}},
		{"comment update body", "旧评论", "body", releaseChecklist,
			[]string{"issue", "comment", "update", "obj-1", "--body-file", bodyFile, "--unprotected"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			written := serveMarkdownObject(t, tc.initial, linearStoredMarkdown)
			rc, stdout, stderr := runCLI("", append(tc.args, "--json")...)
			if rc != 0 {
				t.Fatalf("rc=%d, want 0\nstdout=%s\nstderr=%s", rc, stdout, stderr)
			}
			var got struct {
				Effect       string         `json:"effect"`
				Data         map[string]any `json:"data"`
				Verification struct {
					Status           string   `json:"status"`
					NormalizedFields []string `json:"normalizedFields"`
				} `json:"verification"`
			}
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
			}
			if got.Effect != "applied" || got.Verification.Status != "verified" || !slices.Equal(got.Verification.NormalizedFields, []string{tc.field}) {
				t.Fatalf("want applied, verified, normalizedFields=[%s]; got %s", tc.field, stdout)
			}
			if got.Data["id"] != "obj-1" {
				t.Fatalf("data must be the server receipt, got %s", stdout)
			}
			if !slices.Equal(*written, []string{tc.want}) {
				t.Fatalf("mutation must send the text as given once, got %q", *written)
			}
		})
	}
}

// TestMarkdownReadBackRejectsRealChanges keeps exit 8 when Linear stored
// content that is not Markdown-equivalent to what was written.
func TestMarkdownReadBackRejectsRealChanges(t *testing.T) {
	bodyFile := writeTemp(t, "last.md", releaseChecklist)
	for _, tc := range []struct {
		name, detail string
		args         []string
	}{
		{"document update", `"fields":["content"]`, []string{"document", "update", "obj-1", "--content-file", bodyFile, "--unprotected"}},
		{"comment update", `"fields":["body"]`, []string{"issue", "comment", "update", "obj-1", "--body-file", bodyFile, "--unprotected"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveMarkdownObject(t, "旧正文", func(s string) string { return linearStoredMarkdown(dropLastLine(s)) })
			rc, stdout, stderr := runCLI("", append(tc.args, "--json")...)
			if rc != 8 || !strings.Contains(stdout, `"code":"VerificationError"`) || !strings.Contains(stdout, `"effect":"applied"`) || !strings.Contains(stdout, tc.detail) {
				t.Fatalf("want exit 8 VerificationError with effect applied, got rc=%d\nstdout=%s\nstderr=%s", rc, stdout, stderr)
			}
		})
	}
}

// TestMarkdownReadBackAcceptsObservedLinearRewrites verifies end-to-end that
// document and issue updates accept Linear's real-world rewrites observed on
// Kadoraba: bare project/document/initiative/issue URLs turned into titled
// links, backslash hard line breaks turned into plain newlines, HTML entities
// decoded to tags, GFM table delimiters normalized, and task list [x] -> [X].
func TestMarkdownReadBackAcceptsObservedLinearRewrites(t *testing.T) {
	writtenBody := strings.Join([]string{
		"Proj: https://linear.app/kadoraba/project/e2e-r4-field-probe-c547d7f539c6 here.",
		"",
		"Doc: https://linear.app/kadoraba/document/e2e-fix-md-doc-a3919540434a here.",
		"",
		"Init: https://linear.app/kadoraba/initiative/e2e-fix-md-init-dc24864cc47c here.",
		"",
		"Issue: https://linear.app/kadoraba/issue/ENG-500/e2e-fix-md-issue here.",
		"",
		"Backslash line 1\\",
		"Backslash line 2",
		"",
		"Entity tag: &lt;tag&gt; and &lt;div class=\"x\"&gt;hi&lt;/div&gt; end",
		"",
		"&lt;tag&gt;",
		"",
		"| Col A | Col B |",
		"| --- | ---: |",
		"| 1 | 2 |",
		"",
		"- [x] lower x",
		"- [ ] unchecked",
		"",
		"*斜体里的 `inline_code` 文字* 和 ***粗斜体里的 `bi_code` 文字***",
		"",
		"Email <user@example.com> now. [Titled](https://example.com/titled \"My Title\") and [Ref Link][r1]",
		"",
		"[r1]: https://example.com/ref-target",
	}, "\n")
	actualBody := strings.Join([]string{
		"Proj: [E2E R4 Field Probe](https://linear.app/kadoraba/project/e2e-r4-field-probe-c547d7f539c6) here.",
		"",
		"Doc: [e2e-fix-md-doc](https://linear.app/kadoraba/document/e2e-fix-md-doc-a3919540434a) here.",
		"",
		"Init: [e2e-fix-md-init](https://linear.app/kadoraba/initiative/e2e-fix-md-init-dc24864cc47c) here.",
		"",
		"Issue: [ENG-500](https://linear.app/kadoraba/issue/ENG-500/e2e-fix-md-issue) here.",
		"",
		"Backslash line 1",
		"Backslash line 2",
		"",
		"Entity tag: <tag> and <div class=\"x\">hi</div> end",
		"",
		"<tag>",
		"",
		"| Col A | Col B |",
		"| -- | -- |",
		"| 1 | 2 |",
		"",
		"- [X] lower x",
		"- [ ] unchecked",
		"",
		"*斜体里的* `inline_code` *文字* 和 ***粗斜体里的*** `bi_code` ***文字***",
		"",
		"Email [user@example.com](<mailto:user@example.com>) now. [Titled](<https://example.com/titled>) and [Ref Link](<https://example.com/ref-target>)",
	}, "\n")
	bodyFile := writeTemp(t, "probe.md", writtenBody)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"document update", []string{"document", "update", "obj-1", "--content-file", bodyFile, "--unprotected", "--json"}},
		{"project update", []string{"project", "update", "obj-1", "--content-file", bodyFile, "--unprotected", "--json"}},
		{"initiative update", []string{"initiative", "update", "obj-1", "--content-file", bodyFile, "--unprotected", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveMarkdownObject(t, "旧正文", func(string) string { return actualBody })
			rc, stdout, stderr := runCLI("", tc.args...)
			if rc != 0 {
				t.Fatalf("rc=%d, want 0\nstdout=%s\nstderr=%s", rc, stdout, stderr)
			}
			if !strings.Contains(stdout, `"normalizedFields":["content"]`) {
				t.Fatalf("expected normalizedFields=[content], got %s", stdout)
			}
		})
	}

	t.Run("issue update", func(t *testing.T) {
		var mutated atomic.Bool
		actualJSON, _ := json.Marshal(actualBody)
		serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
			if strings.Contains(req.Query, "mutation ") {
				mutated.Store(true)
				_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"T","priority":0,"updatedAt":"2026-01-01T00:00:01Z"}}}}`))
				return
			}
			desc := `"old"`
			if mutated.Load() {
				desc = string(actualJSON)
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"T","description":` + desc + `,"priority":0,"updatedAt":"2026-01-01T00:00:00Z","team":{"id":"0c000000-0000-4000-8000-000000000001","key":"ENG","name":"Eng"},"labels":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
		})
		rc, stdout, stderr := runCLI("", "issue", "update", "ENG-1", "--body-file", bodyFile, "--unprotected", "--json")
		if rc != 0 {
			t.Fatalf("rc=%d, want 0\nstdout=%s\nstderr=%s", rc, stdout, stderr)
		}
		if !strings.Contains(stdout, `"normalizedFields":["description"]`) {
			t.Fatalf("expected normalizedFields=[description], got %s", stdout)
		}
	})
}

// TestReadBackBudgetExhaustionPreservesDifferentStatus verifies that when an
// earlier read-back observed a real field difference and a later retry fails or
// exhausts the read-back budget, VerificationError still reports status
// "different" with the differing fields rather than degrading to "unavailable"
// with null fields. "unavailable" is reported only when no read-back succeeded.
func TestReadBackBudgetExhaustionPreservesDifferentStatus(t *testing.T) {
	origBudget := readBackBudget
	origWaits := readBackWaits
	t.Cleanup(func() {
		readBackBudget = origBudget
		readBackWaits = origWaits
	})
	readBackBudget = 120 * time.Millisecond
	readBackWaits = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}

	t.Run("document update budget expires mid-retry after observing difference", func(t *testing.T) {
		var mutated atomic.Bool
		var postReads atomic.Int32
		serveLinear(t, func(w http.ResponseWriter, r *http.Request, req gqlRequest) {
			if strings.Contains(req.Query, "mutation ") {
				mutated.Store(true)
				_, _ = w.Write([]byte(`{"data":{"documentUpdate":{"success":true,"document":{"id":"obj-1","title":"Doc"}}}}`))
				return
			}
			if strings.Contains(req.Query, "DocumentCommentAnchors") {
				_, _ = w.Write([]byte(`{"data":{"document":{"comments":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
				return
			}
			if mutated.Load() {
				if postReads.Add(1) >= 2 {
					<-r.Context().Done()
					return
				}
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"document":{"id":"obj-1","slugId":"d1","title":"Doc","content":"旧正文"}}}`))
		})
		rc, stdout, stderr := runCLI("", "document", "update", "obj-1", "--content", "新正文", "--unprotected", "--json")
		if rc != 8 {
			t.Fatalf("rc=%d, want 8\nstdout=%s\nstderr=%s", rc, stdout, stderr)
		}
		var env struct {
			Effect string `json:"effect"`
			Error  struct {
				Code    string `json:"code"`
				Details struct {
					Verification string   `json:"verification"`
					Fields       []string `json:"fields"`
				} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(stdout), &env); err != nil {
			t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
		}
		if env.Effect != "applied" || env.Error.Code != "VerificationError" ||
			env.Error.Details.Verification != "different" || !slices.Equal(env.Error.Details.Fields, []string{"content"}) {
			t.Fatalf("want applied VerificationError verification=different fields=[content], got %s", stdout)
		}
	})

	t.Run("issue update retry fails after observing difference", func(t *testing.T) {
		var mutated atomic.Bool
		var postReads atomic.Int32
		serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
			if strings.Contains(req.Query, "mutation ") {
				mutated.Store(true)
				_, _ = w.Write([]byte(`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + testIssueUUID + `","identifier":"ENG-1","title":"T","priority":0,"updatedAt":"2026-01-01T00:00:01Z"}}}}`))
				return
			}
			if mutated.Load() && postReads.Add(1) >= 2 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"errors":[{"message":"boom"}]}`))
				return
			}
			_, _ = w.Write([]byte(issueSnapJSON(testIssueUUID, "ENG-1", "旧描述", 0)))
		})
		rc, stdout, stderr := runCLI("", "issue", "update", "ENG-1", "--body", "新描述", "--unprotected", "--json")
		if rc != 8 {
			t.Fatalf("rc=%d, want 8\nstdout=%s\nstderr=%s", rc, stdout, stderr)
		}
		var env struct {
			Effect string `json:"effect"`
			Error  struct {
				Code    string `json:"code"`
				Details struct {
					Verification string   `json:"verification"`
					Fields       []string `json:"fields"`
				} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(stdout), &env); err != nil {
			t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
		}
		if env.Effect != "applied" || env.Error.Code != "VerificationError" ||
			env.Error.Details.Verification != "different" || !slices.Equal(env.Error.Details.Fields, []string{"description"}) {
			t.Fatalf("want applied VerificationError verification=different fields=[description], got %s", stdout)
		}
	})

	t.Run("document update reports unavailable when no read-back succeeded", func(t *testing.T) {
		var mutated atomic.Bool
		serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
			if strings.Contains(req.Query, "mutation ") {
				mutated.Store(true)
				_, _ = w.Write([]byte(`{"data":{"documentUpdate":{"success":true,"document":{"id":"obj-1","title":"Doc"}}}}`))
				return
			}
			if strings.Contains(req.Query, "DocumentCommentAnchors") {
				_, _ = w.Write([]byte(`{"data":{"document":{"comments":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`))
				return
			}
			if mutated.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"errors":[{"message":"unavailable"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"kadoraba"},"document":{"id":"obj-1","slugId":"d1","title":"Doc","content":"旧正文"}}}`))
		})
		rc, stdout, stderr := runCLI("", "document", "update", "obj-1", "--content", "新正文", "--unprotected", "--json")
		if rc != 8 {
			t.Fatalf("rc=%d, want 8\nstdout=%s\nstderr=%s", rc, stdout, stderr)
		}
		var env struct {
			Effect string `json:"effect"`
			Error  struct {
				Code    string `json:"code"`
				Details struct {
					Verification string   `json:"verification"`
					Fields       []string `json:"fields"`
				} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(stdout), &env); err != nil {
			t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
		}
		if env.Effect != "applied" || env.Error.Code != "VerificationError" ||
			env.Error.Details.Verification != "unavailable" || env.Error.Details.Fields != nil {
			t.Fatalf("want applied VerificationError verification=unavailable fields=null, got %s", stdout)
		}
	})
}
