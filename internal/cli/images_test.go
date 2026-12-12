package cli

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type imageTransport func(*http.Request) (*http.Response, error)

func (f imageTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInlineImages(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "LOCALAPPDATA", "APPDATA"} {
		t.Setenv(key, t.TempDir())
	}
	for _, key := range []string{"NO_COLOR", "LINEAR_INLINE_IMAGES", "TMUX", "STY"} {
		t.Setenv(key, "")
		_ = os.Unsetenv(key)
	}
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("TERM", "xterm-256color")
	const shot = "![shot](https://uploads.linear.app/shot?private=123)"
	const reply = "![reply](https://public.linear.app/reply)"
	body := shot + "\n`![literal](https://uploads.linear.app/code)`\n![bad](http://uploads.linear.app/plain) ![](https://user@uploads.linear.app/private) ![](https://uploads.linear.app:8080/port) ![](https://uploads.linear.app.evil.example/spoof)"
	const broken = "![](https://uploads.linear.app/bad) ![](https://public.linear.app/corrupt) ![](https://public.linear.app/missing)"
	srv := serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		entity := map[string]any{"id": testIssueUUID, "title": "Preview", "identifier": "ENG-1", "description": body, "content": body}
		if req.Variables["id"] == "ENG-2" {
			entity["description"] = broken
		}
		if strings.Contains(req.Query, "comments(") {
			entity["comments"] = map[string]any{"nodes": []any{map[string]string{"id": "c1", "body": reply + "\n" + shot, "quotedText": "![q](https://uploads.linear.app/quote)"}}, "pageInfo": map[string]bool{"hasNextPage": false}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"organization": map[string]string{"id": "org1"}, "issue": entity, "document": entity}})
	})
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	var paths []string
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	http.DefaultTransport = imageTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == srv.URL+"/graphql" {
			return transport.RoundTrip(r)
		}
		paths = append(paths, r.URL.Path)
		w := httptest.NewRecorder()
		if r.Header.Get("Referer") != "" || r.URL.Scheme != "https" {
			t.Errorf("unsafe image request to %s", r.URL)
		}
		if r.URL.Host == "uploads.linear.app" {
			if r.Header.Get("Authorization") != "test-key" {
				t.Error("missing upload authorization")
			}
		} else if r.URL.Host != "public.linear.app" || r.Header.Get("Authorization") != "" {
			t.Errorf("unsafe image host or authorization: %s", r.URL.Host)
		}
		switch r.URL.Path {
		case "/shot":
			http.Redirect(w, r, "https://public.linear.app/content", 302)
		case "/content", "/reply":
			_, _ = w.Write(pngBytes.Bytes())
		case "/bad":
			http.Redirect(w, r, "https://untrusted.example/secret", 307)
		case "/corrupt":
			_, _ = w.Write(pngBytes.Bytes()[:40])
		case "/missing":
			w.WriteHeader(404)
		default:
			t.Errorf("unexpected image request %s", r.URL)
		}
		res := w.Result()
		res.Request = r
		return res, nil
	})
	run := func(tty bool, args ...string) string {
		t.Helper()
		paths = nil
		var out, diag bytes.Buffer
		if rc := Run(args, BuildInfo{}, strings.NewReader(""), &out, &diag, tty); rc != 0 || diag.Len() != 0 {
			t.Fatalf("%v: rc=%d %s %s", args, rc, diag.String(), out.String())
		}
		return out.String()
	}
	for _, tc := range []struct{ key, value, flag string }{
		{"TERM_PROGRAM", "other", ""}, {"TERM", "tmux-256color", ""}, {"TERM", "screen", ""}, {"TMUX", "1", ""}, {"STY", "1", ""}, {"NO_COLOR", "1", ""}, {"LINEAR_INLINE_IMAGES", "false", ""},
		{"", "", "--json"}, {"", "", "--quiet"}, {"", "", "pipe"}, {"", "", "--output"}, {"", "", "--spill"},
	} {
		t.Run(tc.key+tc.value+tc.flag, func(t *testing.T) {
			if tc.key != "" {
				t.Setenv(tc.key, tc.value)
			}
			args := []string{"issue", "get", "ENG-1", "--include", "comments"}
			if tc.flag != "" && tc.flag != "pipe" {
				args = append(args, tc.flag)
			}
			if tc.flag == "--output" {
				args = append(args, filepath.Join(t.TempDir(), "out"))
			}
			if tc.flag == "--spill" {
				args = append(args, t.TempDir())
			}
			out := run(tc.flag != "pipe", args...)
			if len(paths) != 0 || strings.Contains(out, "\x1b_G") || strings.Contains(out, "\U0010eeee") || (tc.flag == "" && !strings.Contains(out, shot)) {
				t.Fatalf("paths=%v out=%q", paths, out)
			}
		})
	}
	t.Run("config", func(t *testing.T) {
		t.Chdir(t.TempDir())
		if err := os.WriteFile(".linear.toml", []byte("inline_images = false"), 0600); err != nil {
			t.Fatal(err)
		}
		if out := run(true, "document", "get", "doc1"); len(paths) != 0 || !strings.Contains(out, shot) {
			t.Fatalf("paths=%v out=%q", paths, out)
		}
		t.Setenv("LINEAR_INLINE_IMAGES", "maybe")
		if rc, _, diag := runCLI("", "issue", "get", "ENG-1"); rc != 2 || !strings.Contains(diag, "LINEAR_INLINE_IMAGES") {
			t.Fatalf("rc=%d diag=%s", rc, diag)
		}
	})
	for i, domain := range []string{"issue", "document"} {
		t.Setenv("TERM_PROGRAM", []string{"kitty", "ghostty"}[i])
		out := run(true, domain, "get", []string{"ENG-1", "doc1"}[i], "--include", "comments")
		if strings.Count(out, "\x1b_Ga=t,") != 2 || strings.Count(out, "\x1b_Ga=p,U=1,") != 2 || strings.Count(out, "\U0010eeee") != 3 || !strings.Contains(out, "  "+reply+"\n  \x1b[38;") {
			t.Fatalf("%s: %q", domain, out)
		}
		if i == 0 || runtime.GOOS == "windows" {
			if strings.Join(paths, ",") != "/shot,/content,/reply" {
				t.Fatalf("unexpected requests %v", paths)
			}
		} else if len(paths) != 0 {
			t.Fatalf("cache missed: %v", paths)
		}
	}
	if out := run(true, "issue", "get", "ENG-2"); !strings.Contains(out, broken) || strings.Contains(out, "\x1b_G") || strings.Join(paths, ",") != "/bad,/corrupt,/missing" {
		t.Fatalf("paths=%v out=%q", paths, out)
	}
	if runtime.GOOS != "windows" {
		base, _ := os.UserCacheDir()
		dir := filepath.Join(base, "jihuanshe-linear-images")
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 2 {
			t.Fatalf("cache entries=%v err=%v", entries, err)
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil || info.Mode().Perm() != 0600 || strings.Contains(e.Name(), "private") {
				t.Fatalf("unsafe cache entry %v", e)
			}
		}
		if err := os.Chmod(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if out := run(true, "issue", "get", "ENG-1"); len(paths) != 2 || !strings.Contains(out, "\U0010eeee") {
			t.Fatalf("unsafe cache reused: paths=%v out=%q", paths, out)
		}
	}
}
