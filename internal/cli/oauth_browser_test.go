package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jihuanshe/linear/internal/clierr"
)

func TestBrowserCodeLoopback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out, diag bytes.Buffer
	rt := &Runtime{DispatchCtx: ctx, Stdout: &out, Stderr: &diag, jsonMode: true,
		BaseEnv: func(string) (string, bool) { return "", false }}
	var q url.Values
	code, verifier, err := authorizeBrowser(rt, "test-client", false, func(link string) error {
		u, err := url.Parse(link)
		if err != nil || u.Scheme != "https" || u.Host != "linear.app" || u.Path != "/oauth/authorize" || !strings.Contains(diag.String(), link) {
			t.Fatal("missing or incorrect authorization link")
		}
		q = u.Query()
		if q.Get("client_id") != "test-client" || q.Get("redirect_uri") != "http://127.0.0.1:43129/oauth/callback" ||
			q.Get("response_type") != "code" || q.Get("scope") != "read,write" || q.Get("actor") != "user" || q.Get("state") == "" {
			t.Fatal("incorrect authorization parameters")
		}
		client := &http.Client{Timeout: 2 * time.Second}
		for _, tc := range []struct {
			host, state string
			status      int
		}{
			{"example.org", q.Get("state"), 404},
			{"", "wrong", 400},
			{"", q.Get("state"), 200},
		} {
			req, err := http.NewRequestWithContext(ctx, "GET", oauthRedirect+"?code=private-code&state="+tc.state, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.host != "" {
				req.Host = tc.host
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != tc.status || bytes.Contains(body, []byte("private-code")) {
				t.Fatalf("unsafe response or wrong status %d, want %d", resp.StatusCode, tc.status)
			}
		}
		return nil
	})
	if err != nil || code != "private-code" {
		t.Fatalf("authorization failed: %v", err)
	}
	digest := sha256.Sum256([]byte(verifier))
	if len(verifier) < 43 || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(digest[:]) {
		t.Fatal("invalid PKCE exchange")
	}
	if out.Len() != 0 || strings.Contains(diag.String(), code) || strings.Contains(diag.String(), verifier) {
		t.Fatal("unexpected stdout or leaked credential")
	}
}

type oauthPaste func([]byte) (int, error)

func (read oauthPaste) Read(p []byte) (int, error) { return read(p) }

func TestBrowserCodePaste(t *testing.T) {
	for _, ssh := range []string{"", "SSH_CLIENT", "SSH_TTY", "SSH_CONNECTION"} {
		var out, diag bytes.Buffer
		rt := &Runtime{DispatchCtx: t.Context(), Stdout: &out, Stderr: &diag, jsonMode: true,
			BaseEnv: func(k string) (string, bool) {
				if k == ssh {
					return "set", true
				}
				return "", false
			}}
		rt.Stdin = oauthPaste(func(p []byte) (int, error) {
			for _, field := range strings.Fields(diag.String()) {
				if strings.HasPrefix(field, "https://linear.app/") {
					u, err := url.Parse(field)
					if err != nil {
						return 0, err
					}
					return copy(p, oauthRedirect+"?state="+u.Query().Get("state")+"&code=private%2Bcode\n"), io.EOF
				}
			}
			return 0, io.EOF
		})
		code, verifier, err := authorizeBrowser(rt, "test", ssh == "", func(string) error {
			t.Fatal("unexpected browser launch")
			return nil
		})
		if err != nil || code != "private+code" || verifier == "" || out.Len() != 0 || strings.Contains(diag.String(), "private") {
			t.Fatalf("paste failed for %q: %v", ssh, err)
		}
	}
}

func TestBrowserCodeInvalidCallback(t *testing.T) {
	for _, raw := range []string{
		"http://localhost:43129/oauth/callback?state=s&code=private",
		"http://user@127.0.0.1:43129/oauth/callback?state=s&code=private",
		oauthRedirect + "/?state=s&code=private", oauthRedirect + "?state=s&code=private#fragment",
		oauthRedirect + "?code=private", oauthRedirect + "?state=bad&code=private",
		oauthRedirect + "?state=s&state=s&code=private", oauthRedirect + "?state=s&code=private&%63ode=other",
		oauthRedirect + "?state=s&code=private&x=a&x=b", oauthRedirect + "?state=s&code=private&x=%ZZ",
		oauthRedirect + "?state=s", oauthRedirect + "?state=s&code=", oauthRedirect + "?state=s&code=%20",
		oauthRedirect + "?state=s&code=private%0A", oauthRedirect + "?state=s&error=access_denied&error_description=private",
	} {
		code, err := parseOAuthCallback(raw, "s")
		if code != "" || err == nil || strings.Contains(clierr.As(err).FormatStderr(true), "private") {
			t.Error("invalid callback accepted or exposed in diagnostics")
		}
	}
}

func TestBrowserCodeInterrupted(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		if timeout {
			cancel()
			ctx, cancel = context.WithTimeout(t.Context(), 20*time.Millisecond)
		}
		input, writer := io.Pipe()
		rt := &Runtime{DispatchCtx: ctx, Stderr: io.Discard, BaseEnv: func(string) (string, bool) { return "", false }}
		rt.Stdin = oauthPaste(func(p []byte) (int, error) {
			if !timeout {
				cancel()
			}
			return input.Read(p)
		})
		code, verifier, err := browserCode(rt, "test", true)
		writer.Close()
		cancel()
		if code != "" || verifier != "" || err == nil || strings.Contains(err.Error(), "timed out") != timeout {
			t.Fatalf("incorrect interruption result: %v", err)
		}
	}
}
