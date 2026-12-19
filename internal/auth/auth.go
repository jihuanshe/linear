// Package auth resolves Linear CLI credentials according to the v2 6-step
// precedence chain (SPEC.md section 7.1) and manages per-invocation OAuth 2.0
// client_credentials tokens with shared renewal and bounded exit revocation.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/config"
	"github.com/jihuanshe/linear/internal/keyring"
)

const (
	defaultOAuthBaseURL = "https://api.linear.app"
	oauthRequestTimeout = 10 * time.Second
)

var bearerTokenRe = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// Source describes where the active invocation credential came from.
type Source string

const (
	SourceEnv               Source = "env"
	SourceCredentials       Source = "credentials"
	SourceClientCredentials Source = "client_credentials"
	SourceSharedReadOnly    Source = "shared_readonly"
)

// Principal is the credential resolved once for a single CLI invocation.
type Principal struct {
	Source        Source
	Workspace     string // Set for saved credentials.
	UserOAuth     *UserSession
	Authorization string // Static Authorization header (empty until fetched for OAuth).
	OAuth         *OAuthSession
}

// Options configure credential resolution for one invocation.
type Options struct {
	Env             config.EnvLookup
	CLIWorkspace    string
	HasCLIWorkspace bool
	ConfigWorkspace string
	Endpoint        string
	Backend         keyring.Backend
	DispatchCtx     context.Context
	ForDisplay      bool // True for `auth key`.
}

// OAuthBaseURL returns the OAuth server origin. For safety, client_secret is
// only ever sent to https://api.linear.app unless LINEAR_GRAPHQL_ENDPOINT
// targets a loopback address (for local conformance/protocol servers).
func OAuthBaseURL(graphqlEndpoint string) string {
	u, err := url.Parse(graphqlEndpoint)
	if err != nil || u.Host == "" {
		return defaultOAuthBaseURL
	}
	host := u.Hostname()
	if host == "localhost" {
		return u.Scheme + "://" + u.Host
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return u.Scheme + "://" + u.Host
	}
	return defaultOAuthBaseURL
}

// Resolve selects the single credential for an invocation:
//  1. LINEAR_API_KEY (mutually exclusive with --workspace -> exit 2)
//  2. --workspace saved credential
//  3. config/env workspace saved credential
//  4. default workspace in credentials.toml
//  5. LINEAR_CLIENT_ID + LINEAR_CLIENT_SECRET (OAuth client_credentials)
//  6. LINEAR_READONLY_API_KEY (shared fallback)
//
// A corrupt credentials file, missing explicit workspace, or locked/failing
// OS keyring MUST fail with AuthError (exit 4) and never fall back.
func Resolve(ctx context.Context, opts Options) (*Principal, error) {
	envKey, hasEnvKey := opts.Env("LINEAR_API_KEY")
	if hasEnvKey && opts.HasCLIWorkspace {
		return nil, clierr.Validation(
			"Cannot use --workspace when LINEAR_API_KEY is set.",
			"Unset LINEAR_API_KEY (and remove it from any .env) to use --workspace, or omit --workspace to use LINEAR_API_KEY.",
		)
	}
	if hasEnvKey {
		if strings.TrimSpace(envKey) == "" {
			return nil, clierr.Auth("LINEAR_API_KEY is empty.", "Set LINEAR_API_KEY to a valid API key or unset it.")
		}
		return &Principal{
			Source:        SourceEnv,
			Authorization: envKey,
		}, nil
	}
	if opts.HasCLIWorkspace && opts.CLIWorkspace == "" {
		return nil, clierr.Validation("--workspace must not be empty.", "Pass a configured workspace slug from `linear auth list`.")
	}

	credPath := keyring.CredentialsPath(runtime.GOOS, func(k string) string {
		v, _ := opts.Env(k)
		return v
	})
	cf, err := keyring.LoadCredentialsFile(credPath)
	if err != nil {
		return nil, clierr.Auth(
			err.Error(),
			"Repair credentials.toml before running commands; the CLI does not fall back to another identity.",
		)
	}

	backend := opts.Backend
	if backend == nil && !cf.Inline {
		b, bErr := keyring.Default()
		if bErr == nil {
			backend = b
		}
	}

	if opts.HasCLIWorkspace {
		return resolveStored(ctx, cf, backend, opts.CLIWorkspace, true, opts)
	}
	if opts.ConfigWorkspace != "" {
		return resolveStored(ctx, cf, backend, opts.ConfigWorkspace, true, opts)
	}
	if cf.Default != "" {
		return resolveStored(ctx, cf, backend, cf.Default, false, opts)
	}
	if len(cf.Workspaces) > 0 {
		return nil, clierr.Auth(
			"No default workspace is selected for saved credentials.",
			"Run `linear auth default <workspace>` or pass `--workspace`; inspect saved workspaces with `linear auth list`.",
		)
	}

	clientID, hasID := opts.Env("LINEAR_CLIENT_ID")
	clientSecret, hasSecret := opts.Env("LINEAR_CLIENT_SECRET")
	if hasID || hasSecret {
		if strings.TrimSpace(clientID) == "" || strings.TrimSpace(clientSecret) == "" {
			return nil, clierr.Auth(
				"Set both LINEAR_CLIENT_ID and LINEAR_CLIENT_SECRET to non-empty values.",
				"Check your environment or secret manager configuration.",
			)
		}
		if opts.ForDisplay {
			return nil, clierr.Auth(
				"`auth key` does not expose temporary OAuth client credentials tokens.",
				"Run the target command directly; the CLI manages temporary tokens automatically.",
			)
		}
		scope := "read"
		if s, ok := opts.Env("LINEAR_CLIENT_SCOPE"); ok {
			if strings.TrimSpace(s) == "" {
				return nil, clierr.Auth("LINEAR_CLIENT_SCOPE must not be empty.", "Set a comma-separated scope such as `read` or `read,write`.")
			}
			scope = strings.TrimSpace(s)
		}
		session := NewOAuthSession(OAuthConfig{
			BaseURL:      OAuthBaseURL(opts.Endpoint),
			ClientID:     strings.TrimSpace(clientID),
			ClientSecret: strings.TrimSpace(clientSecret),
			Scope:        scope,
			DispatchCtx:  opts.DispatchCtx,
		})
		return &Principal{
			Source: SourceClientCredentials,
			OAuth:  session,
		}, nil
	}

	if key, ok := opts.Env("LINEAR_READONLY_API_KEY"); ok {
		if strings.TrimSpace(key) == "" {
			return nil, clierr.Auth("LINEAR_READONLY_API_KEY is empty.", "Set a read-only key or unset it.")
		}
		if opts.ForDisplay {
			return nil, clierr.Auth("`auth key` cannot export shared credentials.", "Run the target command directly.")
		}
		return &Principal{Source: SourceSharedReadOnly, Authorization: key}, nil
	}

	return nil, clierr.Auth(
		"Not authenticated.",
		"Set LINEAR_API_KEY, run `linear auth login`, or configure LINEAR_CLIENT_ID and LINEAR_CLIENT_SECRET.",
	)
}

func resolveStored(ctx context.Context, cf *keyring.CredentialsFile, backend keyring.Backend, ws string, explicit bool, opts Options) (*Principal, error) {
	secret, selected, err := cf.ResolveSecret(ctx, backend, ws)
	if err != nil {
		if errors.Is(err, keyring.ErrCredentialMissing) && explicit {
			return nil, clierr.Auth(
				fmt.Sprintf("Workspace %q not found in credentials.", ws),
				"Run `linear auth list` to see configured workspaces, or `linear auth login` to add it.",
			)
		}
		return nil, clierr.Auth(
			err.Error(),
			"Unlock or repair the OS keyring; the CLI does not silently fall back to another identity.",
		)
	}
	g, err := parseGrant(secret)
	if err != nil {
		return nil, err
	}
	if g != nil {
		if opts.ForDisplay {
			return nil, clierr.Auth("`auth key` cannot export browser OAuth credentials.", "Run the target command directly.")
		}
		if opts.Endpoint != config.DefaultGraphQLEndpoint {
			return nil, clierr.Auth("Browser OAuth requires the official Linear endpoint.", "Unset LINEAR_GRAPHQL_ENDPOINT.")
		}
		s := &UserSession{workspace: selected, path: cf.Path, backend: backend, dispatchCtx: opts.DispatchCtx}
		s.grant.Store(g)
		return &Principal{Source: SourceOAuth, Workspace: selected, UserOAuth: s}, nil
	}
	return &Principal{
		Source:        SourceCredentials,
		Workspace:     selected,
		Authorization: secret,
	}, nil
}

// RequirePersonalContext prevents treating a shared key's owner as the caller.
func (p *Principal) RequirePersonalContext() error {
	if p.Source == SourceSharedReadOnly {
		return clierr.Auth("Shared read-only access cannot identify you.", "Run `linear auth login` with your own credentials.")
	}
	return nil
}

// AuthorizationHeader returns the current Authorization header, performing the
// initial OAuth token exchange on first call for client_credentials sessions.
func (p *Principal) AuthorizationHeader(ctx context.Context) (string, error) {
	if p.UserOAuth != nil {
		return p.UserOAuth.Token(ctx, "")
	}
	if p.OAuth != nil {
		return p.OAuth.Token(ctx)
	}
	return p.Authorization, nil
}

// Close revokes any active/retired OAuth tokens. Returns an error only if the
// active token revocation fails (retired token revocation errors are ignored).
func (p *Principal) Close() error {
	if p.OAuth == nil {
		return nil
	}
	return p.OAuth.Close()
}

// OAuthConfig configures a ClientCredentials OAuth session.
type OAuthConfig struct {
	BaseURL      string
	ClientID     string
	ClientSecret string
	Scope        string
	DispatchCtx  context.Context
}

type exchangeCall struct {
	done chan struct{}
	auth string
	err  error
}

// OAuthSession owns one in-memory client_credentials token per invocation.
// Concurrent requests share a single token exchange/renewal while each waiter
// enforces its own caller deadline.
type OAuthSession struct {
	cfg    OAuthConfig
	client *http.Client

	mu       sync.Mutex
	token    string
	readOnly bool
	retired  []string
	pending  *exchangeCall
	closing  bool

	closeOnce sync.Once
	closeErr  error
}

func NewOAuthSession(cfg OAuthConfig) *OAuthSession {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultOAuthBaseURL
	}
	c := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are disallowed for OAuth requests")
		},
	}
	return &OAuthSession{
		cfg:    cfg,
		client: c,
	}
}

func (s *OAuthSession) ReadOnly() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readOnly
}

func (s *OAuthSession) WriteFailureHint() string {
	role := "app"
	if s.ReadOnly() {
		role = "read-only app"
	}
	return fmt.Sprintf(
		"Current identity: %s from LINEAR_CLIENT_ID. To write as this app, add the scope Linear requires (such as `write`) to LINEAR_CLIENT_SCOPE; to write as a person, set LINEAR_API_KEY or run `linear auth login`.",
		role,
	)
}

func (s *OAuthSession) dispatchAborted() bool {
	return s.cfg.DispatchCtx != nil && s.cfg.DispatchCtx.Err() != nil
}

// Token returns the active `Bearer <token>`, initiating a shared exchange once.
func (s *OAuthSession) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return "", clierr.Auth("OAuth session is closing.", "")
	}
	if s.token != "" {
		tok := "Bearer " + s.token
		s.mu.Unlock()
		return tok, nil
	}
	if s.pending == nil {
		if s.dispatchAborted() {
			s.mu.Unlock()
			return "", s.cfg.DispatchCtx.Err()
		}
		s.pending = s.startExchangeLocked()
	}
	call := s.pending
	s.mu.Unlock()
	return waitCall(ctx, call)
}

// Renew replaces a rejected `Bearer <token>`. Concurrent callers passing the
// same rejected header share one in-flight exchange; each caller bounds its own
// wait with ctx (sharing the caller's logical request deadline `end`).
// Returns (auth, true, nil) when a renewal ran/shared, or ("", false, nil) if
// the session is closing or cancelled.
func (s *OAuthSession) Renew(ctx context.Context, rejected string) (string, bool, error) {
	call := s.StartRenew(rejected)
	if call == nil {
		return "", false, nil
	}
	auth, err := waitCall(ctx, call)
	return auth, true, err
}

// StartRenew triggers (or joins) a shared renewal without waiting, used when a
// mutation observes a rejected token so subsequent requests get a fresh token
// while the mutation itself is never replayed.
func (s *OAuthSession) StartRenew(rejected string) *exchangeCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.dispatchAborted() {
		return nil
	}
	if s.token == "" {
		if s.pending != nil {
			return s.pending
		}
		s.pending = s.startExchangeLocked()
		return s.pending
	}
	if "Bearer "+s.token != rejected {
		// Another goroutine already renewed the token.
		ready := &exchangeCall{done: make(chan struct{}), auth: "Bearer " + s.token}
		close(ready.done)
		return ready
	}
	s.retired = append(s.retired, s.token)
	s.token = ""
	s.pending = s.startExchangeLocked()
	return s.pending
}

func waitCall(ctx context.Context, call *exchangeCall) (string, error) {
	select {
	case <-call.done:
		return call.auth, call.err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", clierr.Wrap(clierr.TimeoutError, "Timed out waiting for OAuth token exchange.", "", ctx.Err())
		}
		return "", ctx.Err()
	}
}

func (s *OAuthSession) startExchangeLocked() *exchangeCall {
	call := &exchangeCall{done: make(chan struct{})}
	go func() {
		defer close(call.done)
		form := url.Values{
			"grant_type":    {"client_credentials"},
			"client_id":     {s.cfg.ClientID},
			"client_secret": {s.cfg.ClientSecret},
			"scope":         {s.cfg.Scope},
		}
		data, err := s.oauthPost("token", form)
		if err != nil {
			s.mu.Lock()
			if s.pending == call {
				s.pending = nil
			}
			s.mu.Unlock()
			call.err = err
			return
		}
		rawTok, _ := data["access_token"].(string)
		tokType, _ := data["token_type"].(string)
		s.mu.Lock()
		if rawTok == "" || !bearerTokenRe.MatchString(rawTok) || tokType != "Bearer" {
			// Never authenticate with an invalid response; still revoke it on Close.
			if rawTok != "" {
				s.retired = append(s.retired, rawTok)
			}
			if s.pending == call {
				s.pending = nil
			}
			s.mu.Unlock()
			call.err = clierr.Auth(
				"OAuth token response is invalid.",
				"Check that the Linear application supports client credentials.",
			)
			return
		}
		s.token = rawTok
		grantedScope := s.cfg.Scope
		if sc, ok := data["scope"].(string); ok && sc != "" {
			grantedScope = sc
		}
		s.readOnly = strings.TrimSpace(grantedScope) == "read"
		if s.pending == call {
			s.pending = nil
		}
		s.mu.Unlock()
		call.auth = "Bearer " + rawTok
	}()
	return call
}

func (s *OAuthSession) oauthPost(path string, form url.Values) (map[string]any, error) {
	reqCtx, cancel := context.WithTimeout(context.Background(), oauthRequestTimeout)
	defer cancel()
	endpoint := strings.TrimRight(s.cfg.BaseURL, "/") + "/oauth/" + path
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, oauthFailure(path)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, oauthFailure(path)
	}
	defer resp.Body.Close()
	// Discard raw text/errors on failure so secrets cannot leak into diagnostics.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, oauthFailure(path)
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil || data == nil {
		return nil, oauthFailure(path)
	}
	if path == "revoke" && (resp.StatusCode == 400 || resp.StatusCode == 401) {
		if msg, _ := data["error"].(string); msg == "Token has already been revoked." {
			return map[string]any{"success": true}, nil
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, oauthFailure(path)
	}
	return data, nil
}

func oauthFailure(path string) *clierr.Error {
	if path == "token" {
		return clierr.Auth(
			"OAuth token exchange failed.",
			"Check LINEAR_CLIENT_ID, LINEAR_CLIENT_SECRET and the application's Client credentials setting.",
		)
	}
	return clierr.Auth(
		"OAuth token revocation failed; the temporary token may still be active.",
		"Rotate the application's client secret in Linear to invalidate its tokens.",
	)
}

// Close waits for any in-flight exchange, revokes retired tokens (best effort),
// and revokes the active token (failure returned to caller, never echoing secrets).
func (s *OAuthSession) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
		pending := s.pending
		s.mu.Unlock()

		if pending != nil {
			<-pending.done
		}

		s.mu.Lock()
		retired := append([]string(nil), s.retired...)
		active := s.token
		s.retired = nil
		s.token = ""
		s.pending = nil
		s.mu.Unlock()

		for _, tok := range retired {
			_, _ = s.oauthPost("revoke", url.Values{
				"token":           {tok},
				"token_type_hint": {"access_token"},
			})
		}
		if active != "" {
			data, err := s.oauthPost("revoke", url.Values{
				"token":           {active},
				"token_type_hint": {"access_token"},
			})
			if err != nil {
				s.closeErr = err
				return
			}
			if ok, _ := data["success"].(bool); !ok {
				s.closeErr = oauthFailure("revoke")
			}
		}
	})
	return s.closeErr
}
