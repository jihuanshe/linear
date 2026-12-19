package graphql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jihuanshe/linear/internal/auth"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/config"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/keyring"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOAuthBaseURLSafetyBoundary(t *testing.T) {
	if got := auth.OAuthBaseURL("http://127.0.0.1:4321/graphql"); got != "http://127.0.0.1:4321" {
		t.Fatalf("loopback IP = %q", got)
	}
	if got := auth.OAuthBaseURL("http://localhost:8080/graphql"); got != "http://localhost:8080" {
		t.Fatalf("localhost = %q", got)
	}
	if got := auth.OAuthBaseURL("https://proxy.example.com/graphql"); got != "https://api.linear.app" {
		t.Fatalf("non-loopback proxy must not receive client_secret: got %q", got)
	}
}

func TestOAuthSharedRenewalAcrossConcurrentQueries(t *testing.T) {
	var tokenIssued atomic.Int32
	var revoked sync.Map

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			n := tokenIssued.Add(1)
			if n == 2 {
				time.Sleep(40 * time.Millisecond)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": fmt.Sprintf("tok_%d", n),
				"token_type":   "Bearer",
				"scope":        "read",
			})
		case "/oauth/revoke":
			_ = r.ParseForm()
			tok := r.Form.Get("token")
			revoked.Store(tok, true)
			if tok == "tok_1" {
				// Retired token revocation failure must not fail Close().
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid token"}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/graphql":
			if r.Header.Get("Authorization") == "Bearer tok_1" {
				w.WriteHeader(401)
				_, _ = w.Write([]byte(`{"errors":[{"message":"expired","extensions":{"code":"AUTHENTICATION_ERROR"}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"u1"}}}`))
		}
	}))
	defer srv.Close()

	session := auth.NewOAuthSession(auth.OAuthConfig{
		BaseURL:      srv.URL,
		ClientID:     "cid",
		ClientSecret: "csec",
		Scope:        "read",
	})
	principal := &auth.Principal{Source: auth.SourceClientCredentials, OAuth: session}
	client := graphql.NewClient(srv.URL+"/graphql", principal, 5*time.Second, "test", t.Context(), t.Context())

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range 4 {
		wg.Go(func() {
			resp, err := client.Do(t.Context(), graphql.Request{Query: "query { viewer { id } }"})
			if err != nil {
				errs[i] = err
				return
			}
			if !resp.DataNonNil {
				errs[i] = fmt.Errorf("missing data: %s", resp.RawBody)
			}
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d failed: %v", i, err)
		}
	}
	if got := tokenIssued.Load(); got != 2 {
		t.Fatalf("expected exactly 2 token exchanges (1 initial + 1 shared renewal), got %d", got)
	}
	if err := principal.Close(); err != nil {
		t.Fatalf("Close failed despite active token revoking cleanly: %v", err)
	}
	for _, tok := range []string{"tok_1", "tok_2"} {
		if _, ok := revoked.Load(tok); !ok {
			t.Fatalf("expected %s to be revoked on Close", tok)
		}
	}
}

func TestOAuthViewerProbeDistinguishesMissingUserFromStaleToken(t *testing.T) {
	for _, tc := range []struct {
		name           string
		viewerRejected bool
		wantTokens     int32
		wantData       bool
	}{
		{name: "real missing target user does not renew", viewerRejected: false, wantTokens: 1, wantData: false},
		{name: "stale app token confirmed by viewer renews", viewerRejected: true, wantTokens: 2, wantData: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var issued atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/oauth/token":
					n := issued.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"access_token": fmt.Sprintf("tok_%d", n),
						"token_type":   "Bearer",
					})
				case "/oauth/revoke":
					_, _ = w.Write([]byte(`{"success":true}`))
				case "/graphql":
					var body struct {
						Query string `json:"query"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					if r.Header.Get("Authorization") == "Bearer tok_1" {
						if strings.Contains(body.Query, "viewer") {
							if tc.viewerRejected {
								w.WriteHeader(400)
								_, _ = w.Write([]byte(`{"errors":[{"message":"Entity not found: User","extensions":{"code":"INPUT_ERROR"}}]}`))
							} else {
								_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"ok"}}}`))
							}
							return
						}
						w.WriteHeader(400)
						_, _ = w.Write([]byte(`{"errors":[{"message":"Entity not found: User","extensions":{"code":"INPUT_ERROR"}}]}`))
						return
					}
					_, _ = w.Write([]byte(`{"data":{"user":{"id":"u1"}}}`))
				}
			}))
			defer srv.Close()

			session := auth.NewOAuthSession(auth.OAuthConfig{
				BaseURL: srv.URL, ClientID: "c", ClientSecret: "s", Scope: "read",
			})
			client := graphql.NewClient(srv.URL+"/graphql", &auth.Principal{Source: auth.SourceClientCredentials, OAuth: session}, 5*time.Second, "test", t.Context(), t.Context())
			defer func() { _ = session.Close() }()

			resp, err := client.Do(t.Context(), graphql.Request{Query: `query { user(id: "missing") { id } }`})
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got := issued.Load(); got != tc.wantTokens {
				t.Fatalf("tokens issued = %d, want %d", got, tc.wantTokens)
			}
			if resp.DataNonNil != tc.wantData {
				t.Fatalf("DataNonNil = %v, want %v", resp.DataNonNil, tc.wantData)
			}
		})
	}
}

func TestUserOAuthDoesNotRefreshAfterDispatchCancellation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	clearEnv := func(key string) {
		old, had := os.LookupEnv(key)
		_ = os.Unsetenv(key)
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(key, old)
			} else {
				_ = os.Unsetenv(key)
			}
		})
	}
	for _, key := range []string{"LINEAR_API_KEY", "LINEAR_WORKSPACE", "LINEAR_CLIENT_ID", "LINEAR_CLIENT_SECRET", "LINEAR_CLIENT_SCOPE"} {
		clearEnv(key)
	}
	grant := auth.UserGrant{
		ClientID: "client",
		LoginID:  "login",
		Access:   "access-token",
		Refresh:  "refresh-token",
		Expires:  time.Now().Add(time.Hour).Unix(),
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

	dispatchBase, cancelDispatch := context.WithCancel(t.Context())
	dispatchCtx := graphql.WithSignalCode(dispatchBase, func() int { return 143 })
	var refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
		cancelDispatch()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errors":[{"message":"expired","extensions":{"code":"AUTHENTICATION_ERROR"}}]}`))
	}))
	t.Cleanup(srv.Close)
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.linear.app" && r.URL.Path == "/oauth/token" {
			refreshes.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"token_type":"Bearer","access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`)),
			}, nil
		}
		return oldTransport.RoundTrip(r)
	})

	principal, err := auth.Resolve(t.Context(), auth.Options{
		Env:         os.LookupEnv,
		Endpoint:    config.DefaultGraphQLEndpoint,
		DispatchCtx: dispatchCtx,
	})
	if err != nil {
		t.Fatal(err)
	}
	client := graphql.NewClient(srv.URL+"/graphql", principal, 5*time.Second, "test", dispatchCtx, t.Context())
	_, err = client.Do(t.Context(), graphql.Request{Query: `query { viewer { id } }`})
	ce := clierr.As(err)
	if ce == nil || ce.ExitCode() != 143 {
		t.Fatalf("expected dispatch signal, got %v", err)
	}
	if refreshes.Load() != 0 {
		t.Fatalf("refresh ran after dispatch cancellation: %d", refreshes.Load())
	}
}

func TestNoRedirectReplayAndDualContextShutdown(t *testing.T) {
	// 1. 307/308 redirect must NOT replay POST/mutation.
	for _, code := range []int{307, 308} {
		var hits atomic.Int32
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Location", srv.URL+"/graphql")
			w.WriteHeader(code)
		}))
		client := graphql.NewClient(srv.URL+"/graphql", &auth.Principal{Source: auth.SourceEnv, Authorization: "k"}, 5*time.Second, "test", t.Context(), t.Context())
		_, err := client.Do(t.Context(), graphql.Request{Query: `mutation { issueDelete(id: "x") { success } }`})
		srv.Close()
		if err == nil {
			t.Fatalf("HTTP %d should fail", code)
		}
		if hits.Load() != 1 {
			t.Fatalf("HTTP %d replayed mutation: hits=%d", code, hits.Load())
		}
	}

	// 2. Cancelling dispatchCtx after request starts lets in-flight receipt finish,
	// while rejecting the next request immediately with signal code 143.
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"issueDelete":{"success":true}}}`))
	}))
	defer srv.Close()

	dispatchBase, cancelDispatch := context.WithCancel(t.Context())
	dispatchCtx := graphql.WithSignalCode(dispatchBase, func() int { return 143 })
	client := graphql.NewClient(srv.URL+"/graphql", &auth.Principal{Source: auth.SourceEnv, Authorization: "k"}, 5*time.Second, "test", dispatchCtx, t.Context())

	done := make(chan error, 1)
	go func() {
		resp, err := client.Do(t.Context(), graphql.Request{Query: `mutation { issueDelete(id: "x") { success } }`})
		if err != nil {
			done <- err
			return
		}
		if !resp.DataNonNil {
			done <- fmt.Errorf("missing receipt")
			return
		}
		done <- nil
	}()
	<-entered
	cancelDispatch()
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("in-flight receipt was aborted by dispatch cancellation: %v", err)
	}
	_, err := client.Do(t.Context(), graphql.Request{Query: `query { viewer { id } }`})
	ce := clierr.As(err)
	if ce == nil || ce.ExitCode() != 143 {
		t.Fatalf("expected SIGTERM exit 143 for new dispatch, got %v", err)
	}
}

// A query waits the full Retry-After before its retry.
func TestQueryWaitsRetryAfter(t *testing.T) {
	var hits atomic.Int32
	var first time.Time
	var gap time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if hits.Add(1) == 1 {
			first = time.Now()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"errors":[{"message":"Slow down","extensions":{"code":"RATELIMITED"}}]}`))
			return
		}
		gap = time.Since(first)
		_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"probe"}}}`))
	}))
	defer srv.Close()
	client := graphql.NewClient(srv.URL+"/graphql", &auth.Principal{Source: auth.SourceEnv, Authorization: "k"}, 10*time.Second, "test", t.Context(), t.Context())
	if _, err := client.Do(t.Context(), graphql.Request{Query: `query { viewer { id } }`}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 || gap < 950*time.Millisecond {
		t.Fatalf("hits=%d gap=%v, want one retry after >= 1s", hits.Load(), gap)
	}
}

// A token response that fails validation must never authenticate a later
// request in the same invocation, but the issued token is still revoked.
func TestOAuthInvalidTokenResponseIsNeverUsed(t *testing.T) {
	var graphqlCalls atomic.Int32
	var revoked sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "issued_tok",
				"token_type":   "invalid",
				"scope":        "read",
			})
		case "/oauth/revoke":
			_ = r.ParseForm()
			revoked.Store(r.Form.Get("token"), true)
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/graphql":
			graphqlCalls.Add(1)
			_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"u1"}}}`))
		}
	}))
	defer srv.Close()

	session := auth.NewOAuthSession(auth.OAuthConfig{
		BaseURL: srv.URL, ClientID: "cid", ClientSecret: "csec", Scope: "read",
	})
	principal := &auth.Principal{Source: auth.SourceClientCredentials, OAuth: session}
	client := graphql.NewClient(srv.URL+"/graphql", principal, 5*time.Second, "test", t.Context(), t.Context())

	for i := range 2 {
		_, err := client.Do(t.Context(), graphql.Request{Query: "query { viewer { id } }"})
		if ce := clierr.As(err); ce == nil || ce.Code != clierr.AuthError {
			t.Fatalf("request %d: want AuthError, got %v", i+1, err)
		}
	}
	if n := graphqlCalls.Load(); n != 0 {
		t.Fatalf("invalid token was sent to GraphQL %d times", n)
	}
	if err := principal.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, ok := revoked.Load("issued_tok"); !ok {
		t.Fatal("issued token was not revoked on Close")
	}
}
