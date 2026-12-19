package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jihuanshe/linear/internal/auth"
	"github.com/jihuanshe/linear/internal/config"
	"github.com/jihuanshe/linear/internal/keyring"
)

type oauthTransport func(*http.Request) (*http.Response, error)

func (f oauthTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUserOAuthLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Chdir(home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("APPDATA", home)
	t.Setenv("LINEAR_OAUTH_CLIENT_ID", "testclient")
	for _, key := range []string{"LINEAR_API_KEY", "LINEAR_WORKSPACE", "LINEAR_GRAPHQL_ENDPOINT"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	var refreshes, requests, revokes atomic.Int32
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = oauthTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "api.linear.app" || r.Method != "POST" {
			t.Errorf("unexpected request destination")
			return nil, fmt.Errorf("unexpected destination")
		}
		status, body := 200, `{"data":{"organization":{"urlKey":"demo","name":"Demo","id":"o"},"viewer":{"name":"Joe","id":"u","app":false}}}`
		switch r.URL.Path {
		case "/oauth/token":
			if r.FormValue("client_id") != "testclient" || r.Form.Has("client_secret") {
				t.Error("invalid client")
			}
			if r.FormValue("grant_type") == "authorization_code" {
				if r.FormValue("code") != "hidden-code" || len(r.FormValue("code_verifier")) < 43 || r.FormValue("redirect_uri") != oauthRedirect {
					t.Error("invalid code exchange")
				}
				body = `{"token_type":"Bearer","access_token":"access-0","refresh_token":"refresh-0","expires_in":1}`
			} else {
				n := refreshes.Add(1)
				if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != fmt.Sprintf("refresh-%d", n-1) {
					t.Error("reused refresh token")
				}
				body = fmt.Sprintf(`{"token_type":"Bearer","access_token":"access-%d","refresh_token":"refresh-%d","expires_in":3600}`, n, n)
			}
		case "/graphql":
			n := requests.Add(1)
			if r.Header.Get("Authorization") != fmt.Sprintf("Bearer access-%d", refreshes.Load()) {
				t.Error("wrong bearer")
			}
			if n == 2 || n == 4 {
				status, body = 401, "unauthorized"
			}
		case "/oauth/revoke":
			n := revokes.Add(1)
			kind := "access"
			if n%2 == 0 {
				kind = "refresh"
			}
			if r.FormValue("token") != kind+"-2" || r.FormValue("token_type_hint") != kind+"_token" {
				t.Error("not revoking latest token")
			}
			switch n {
			case 2:
				status, body = 500, "refresh-2"
			case 3:
				status, body = 400, `{"error":"Token has already been revoked."}`
			default:
				body = `{"success":true}`
			}
		default:
			t.Error("unexpected request")
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	run := func(want int, args ...string) string {
		t.Helper()
		var out, diag bytes.Buffer
		in := oauthPaste(func(p []byte) (int, error) {
			for _, s := range strings.Fields(diag.String()) {
				if strings.HasPrefix(s, "https://linear.app/") {
					u, _ := url.Parse(s)
					return copy(p, oauthRedirect+"?code=hidden-code&state="+u.Query().Get("state")+"\n"), io.EOF
				}
			}
			return 0, io.EOF
		})
		rc := Run(args, BuildInfo{Version: "test"}, in, &out, &diag, false)
		for _, secret := range []string{"access-", "refresh-", "hidden-code"} {
			if strings.Contains(out.String()+diag.String(), secret) {
				t.Fatal("leaked OAuth secret")
			}
		}
		if rc != want {
			t.Fatalf("%v: got %d, want %d: %s %s", args, rc, want, out.String(), diag.String())
		}
		return out.String()
	}
	run(2, "auth", "login", "--oauth", "--key-stdin")
	run(2, "auth", "login", "--no-browser")
	run(0, "auth", "login", "--oauth", "--no-browser", "--plaintext", "--json")
	file := filepath.Join(home, "linear", "credentials.toml")
	if info, err := os.Stat(file); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("unsafe credential storage: %v %v", info, err)
	}
	run(4, "auth", "key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", "https://example.org/graphql")
	run(4, "auth", "whoami")
	os.Unsetenv("LINEAR_GRAPHQL_ENDPOINT")
	var wg sync.WaitGroup
	for range 4 {
		p, err := auth.Resolve(t.Context(), auth.Options{Env: os.LookupEnv, Endpoint: config.DefaultGraphQLEndpoint})
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			if value, err := p.AuthorizationHeader(t.Context()); err != nil || value != "Bearer access-1" {
				t.Errorf("refresh failed: %v", err)
			}
		})
	}
	wg.Wait()
	if refreshes.Load() != 1 {
		t.Fatal("concurrent refresh reused token")
	}
	var who struct{ Source, Actor string }
	if json.Unmarshal([]byte(run(0, "auth", "whoami", "--json")), &who) != nil || who.Source != "oauth" || who.Actor != "user" {
		t.Fatal("wrong identity")
	}
	run(4, "api", `mutation { issueDelete(id:"x"){success} }`, "--unprotected")
	if requests.Load() != 4 || refreshes.Load() != 2 {
		t.Fatal("unexpected mutation replay or refresh count")
	}
	run(4, "auth", "logout", "demo")
	run(0, "auth", "logout", "demo")
	if revokes.Load() != 4 || strings.Contains(run(0, "auth", "list", "--json"), "demo") {
		t.Fatal("incomplete logout")
	}
}

func TestUserOAuthRevokeRejectsOrdinaryUnauthorized(t *testing.T) {
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	var revokes atomic.Int32
	http.DefaultTransport = oauthTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/oauth/revoke" {
			return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
		}
		n := revokes.Add(1)
		if n == 1 {
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"unauthorized"}`))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"success":true}`))}, nil
	})

	grant := auth.UserGrant{
		ClientID: "client",
		LoginID:  "login",
		Access:   "access-token",
		Refresh:  "refresh-token",
		Expires:  1 << 62,
	}
	if err := auth.RevokeUser(t.Context(), grant.Secret()); err == nil {
		t.Fatal("ordinary 401 must not count as an already-revoked token")
	}
	if revokes.Load() != 2 {
		t.Fatalf("revoke requests = %d, want access and refresh", revokes.Load())
	}
}

func TestUserOAuthLoginDoesNotReplaceSavedGrant(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", "")
	_ = os.Unsetenv("LINEAR_API_KEY")

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) != 1 || r.Header.Get("Authorization") != "lin_api_new" {
			t.Errorf("unexpected login probe: request=%d auth=%q", requests.Load(), r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"organization":{"urlKey":"demo","name":"Demo","id":"org"}}}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	grant := auth.UserGrant{
		ClientID: "client",
		LoginID:  "login",
		Access:   "access-token",
		Refresh:  "refresh-token",
		Expires:  1 << 62,
	}
	path := filepath.Join(dir, "linear", "credentials.toml")
	cf := &keyring.CredentialsFile{
		Path:       path,
		Default:    "demo",
		Workspaces: []string{"demo"},
		Inline:     true,
		InlineKeys: map[string]string{"demo": grant.Secret()},
	}
	if err := cf.Save(); err != nil {
		t.Fatal(err)
	}

	var out, diag bytes.Buffer
	rc := Run([]string{"auth", "login", "--key-stdin"}, BuildInfo{Version: "test"}, strings.NewReader("lin_api_new\n"), &out, &diag, false)
	if rc != 6 || !strings.Contains(diag.String(), "already has browser OAuth credentials") {
		t.Fatalf("rc=%d stdout=%q stderr=%q", rc, out.String(), diag.String())
	}
	reloaded, err := keyring.LoadCredentialsFile(path)
	if err != nil || reloaded.InlineKeys["demo"] != grant.Secret() {
		t.Fatalf("saved OAuth grant changed: err=%v credentials=%+v", err, reloaded)
	}
}

func TestUserOAuthLoginRepairsInvalidSavedGrant(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("LINEAR_API_KEY", "")
	_ = os.Unsetenv("LINEAR_API_KEY")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "lin_api_new" {
			t.Errorf("unexpected login probe auth=%q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"organization":{"urlKey":"demo","name":"Demo","id":"org"}}}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")

	path := filepath.Join(dir, "linear", "credentials.toml")
	cf := &keyring.CredentialsFile{
		Path:       path,
		Default:    "demo",
		Workspaces: []string{"demo"},
		Inline:     true,
		InlineKeys: map[string]string{"demo": "linear-oauth:corrupt"},
	}
	if err := cf.Save(); err != nil {
		t.Fatal(err)
	}

	var out, diag bytes.Buffer
	rc := Run([]string{"auth", "login", "--key-stdin", "--plaintext"}, BuildInfo{Version: "test"}, strings.NewReader("lin_api_new\n"), &out, &diag, false)
	if rc != 0 {
		t.Fatalf("rc=%d stdout=%q stderr=%q", rc, out.String(), diag.String())
	}
	reloaded, err := keyring.LoadCredentialsFile(path)
	if err != nil || reloaded.InlineKeys["demo"] != "lin_api_new" {
		t.Fatalf("invalid OAuth grant was not replaced: err=%v credentials=%+v", err, reloaded)
	}
}

func TestUserOAuthLogoutRemovesInvalidSavedGrant(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	_ = os.Unsetenv("LINEAR_API_KEY")

	path := filepath.Join(dir, "linear", "credentials.toml")
	cf := &keyring.CredentialsFile{
		Path:       path,
		Default:    "demo",
		Workspaces: []string{"demo"},
		Inline:     true,
		InlineKeys: map[string]string{"demo": "linear-oauth:corrupt"},
	}
	if err := cf.Save(); err != nil {
		t.Fatal(err)
	}

	var out, diag bytes.Buffer
	rc := Run([]string{"auth", "logout", "demo", "--json"}, BuildInfo{Version: "test"}, strings.NewReader(""), &out, &diag, false)
	if rc != 0 {
		t.Fatalf("rc=%d stdout=%q stderr=%q", rc, out.String(), diag.String())
	}
	reloaded, err := keyring.LoadCredentialsFile(path)
	if err != nil || len(reloaded.Workspaces) != 0 {
		t.Fatalf("invalid OAuth grant was not removed: err=%v credentials=%+v", err, reloaded)
	}
}
