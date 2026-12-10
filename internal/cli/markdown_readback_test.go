package cli

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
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
		{"document update body-file base-file", "旧正文", "content", releaseChecklist,
			[]string{"document", "update", "obj-1", "--body-file", bodyFile, "--base-file", baseFile}},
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
		{"document update", `"fields":["content"]`, []string{"document", "update", "obj-1", "--body-file", bodyFile, "--unprotected"}},
		{"comment update", "", []string{"issue", "comment", "update", "obj-1", "--body-file", bodyFile, "--unprotected"}},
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
