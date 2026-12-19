package auth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/keyring"
)

const SourceOAuth Source = "oauth"
const grantPrefix = "linear-oauth:"

// A login ID survives refresh but changes on reauthorization. An in-flight
// operation must never switch users when another process signs in.
type UserGrant struct {
	ClientID string `json:"client_id"`
	LoginID  string `json:"login_id"`
	Access   string `json:"access_token"`
	Refresh  string `json:"refresh_token"`
	Expires  int64  `json:"expires_at"`
}

func (g UserGrant) Secret() string {
	b, _ := json.Marshal(g)
	return grantPrefix + string(b)
}

func parseGrant(secret string) (*UserGrant, error) {
	raw, ok := strings.CutPrefix(secret, grantPrefix)
	if !ok {
		return nil, nil
	}
	var g UserGrant
	if json.Unmarshal([]byte(raw), &g) != nil || g.LoginID == "" || g.ClientID == "" || !bearerTokenRe.MatchString(g.Access) || g.Refresh == "" || g.Expires <= 0 {
		return nil, clierr.Auth("Invalid saved OAuth credential.", "Run `linear auth login --oauth` again.")
	}
	return &g, nil
}

func ExchangeCode(ctx context.Context, clientID, redirect, code, verifier string) (*UserGrant, error) {
	g := &UserGrant{ClientID: clientID, LoginID: rand.Text()}
	return g.exchange(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "code_verifier": {verifier}})
}

func (g UserGrant) exchange(ctx context.Context, form url.Values) (*UserGrant, error) {
	form.Set("client_id", g.ClientID)
	var result struct {
		Access   string `json:"access_token"`
		Refresh  string `json:"refresh_token"`
		Lifetime int64  `json:"expires_in"`
		Type     string `json:"token_type"`
	}
	status, ok := userPost(ctx, "token", form, &result)
	if !ok || status < http.StatusOK || status >= http.StatusMultipleChoices || !strings.EqualFold(result.Type, "Bearer") || !bearerTokenRe.MatchString(result.Access) || result.Refresh == "" || result.Lifetime <= 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, clierr.Auth("Linear OAuth token exchange failed.", "Check the application and callback URL. If authorization expired, run `linear auth login --oauth` again.")
	}
	g.Access, g.Refresh, g.Expires = result.Access, result.Refresh, time.Now().Unix()+result.Lifetime
	return &g, nil
}

// Never send a user grant to a configurable GraphQL or OAuth origin. Do not
// include transport errors or response bodies in diagnostics.
func userPost(ctx context.Context, path string, form url.Values, result any) (int, bool) {
	ctx, cancel := context.WithTimeout(ctx, oauthRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, defaultOAuthBaseURL+"/oauth/"+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, false
	}
	if len(body) == 0 {
		return resp.StatusCode, path == "revoke" && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
	}
	if json.Unmarshal(body, result) != nil {
		return resp.StatusCode, false
	}
	return resp.StatusCode, true
}

// IsUserOAuthCredential identifies a saved browser grant without parsing or
// exposing its token fields.
func IsUserOAuthCredential(secret string) bool {
	return strings.HasPrefix(secret, grantPrefix)
}

// IsValidUserOAuthCredential reports whether secret contains a complete saved
// browser grant without exposing any token fields to callers.
func IsValidUserOAuthCredential(secret string) bool {
	g, err := parseGrant(secret)
	return err == nil && g != nil
}

type revokeResponse struct {
	Success          *bool  `json:"success"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func revocationAlreadyGone(result revokeResponse) bool {
	code := strings.ToLower(strings.TrimSpace(result.Error))
	if code == "invalid_grant" || code == "invalid_token" || code == "token_expired" || code == "token_revoked" {
		return true
	}
	for _, message := range []string{result.Error, result.ErrorDescription} {
		switch strings.ToLower(strings.Join(strings.Fields(message), " ")) {
		case "already revoked", "the token has already been revoked.", "token has already been revoked.",
			"the token has expired.", "token has expired.",
			"the token is expired or revoked.", "the refresh token is expired or revoked.", "the access token is expired or revoked.":
			return true
		}
	}
	return false
}

func RevokeUser(ctx context.Context, secret string) error {
	g, err := parseGrant(secret)
	if err != nil || g == nil {
		return err
	}
	revoke := func(token, hint string) bool {
		var result revokeResponse
		status, ok := userPost(ctx, "revoke", url.Values{"token": {token}, "token_type_hint": {hint}}, &result)
		if !ok {
			return false
		}
		if status >= http.StatusOK && status < http.StatusMultipleChoices {
			return result.Success == nil || *result.Success
		}
		return (status == http.StatusBadRequest || status == http.StatusUnauthorized) && revocationAlreadyGone(result)
	}
	// Revoking only the refresh token may leave an unexpired access token usable.
	access := revoke(g.Access, "access_token")
	if !revoke(g.Refresh, "refresh_token") || !access && time.Now().Unix() < g.Expires {
		return clierr.Auth("Could not revoke Linear OAuth authorization.", "Check the connection and retry logout, or revoke access in Linear settings.")
	}
	return nil
}

type UserSession struct {
	grant           atomic.Pointer[UserGrant]
	path, workspace string
	backend         keyring.Backend
	dispatchCtx     context.Context
}

func withDispatchCancellation(ctx, dispatch context.Context) (context.Context, context.CancelFunc) {
	if dispatch == nil {
		return ctx, func() {}
	}
	merged, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-dispatch.Done():
			cancel()
		case <-merged.Done():
		}
	}()
	return merged, cancel
}

func (s *UserSession) cancellationError(ctx context.Context) error {
	if s.dispatchCtx != nil {
		if err := s.dispatchCtx.Err(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *UserSession) Token(ctx context.Context, rejected string) (string, error) {
	if err := s.cancellationError(ctx); err != nil {
		return "", err
	}
	current := s.grant.Load()
	valid := func(g *UserGrant) bool {
		return g != nil && time.Now().Unix()+60 < g.Expires && "Bearer "+g.Access != rejected
	}
	if valid(current) {
		return "Bearer " + current.Access, nil
	}
	if current == nil {
		return "", clierr.Auth("Saved OAuth credential unavailable.", "Run `linear auth login --oauth` again.")
	}
	requestCtx, cancel := withDispatchCancellation(ctx, s.dispatchCtx)
	defer cancel()
	lock, err := keyring.LockCredentials(requestCtx, s.path)
	if err != nil {
		if err := s.cancellationError(requestCtx); err != nil {
			return "", err
		}
		return "", clierr.Auth("Could not lock credentials for refresh.", "Retry after other logins finish.")
	}
	defer lock.Unlock()
	cf, err := keyring.LoadCredentialsFile(s.path)
	if err != nil {
		return "", clierr.Auth("Cannot read credentials during refresh.", "")
	}
	secret, _, err := cf.ResolveSecret(requestCtx, s.backend, s.workspace)
	if err != nil {
		if err := s.cancellationError(requestCtx); err != nil {
			return "", err
		}
		return "", clierr.Auth("Saved OAuth credential unavailable.", "Check `linear auth list` and the system keyring.")
	}
	g, err := parseGrant(secret)
	if err != nil || g == nil || g.LoginID != current.LoginID {
		return "", clierr.Auth("Login changed during this command.", "Check `linear auth whoami` before continuing.")
	}
	if err := s.cancellationError(requestCtx); err != nil {
		return "", err
	}
	if !valid(g) {
		g, err = g.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {g.Refresh}})
		if err != nil {
			return "", err
		}
		saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), oauthRequestTimeout)
		if cf.Inline {
			cf.InlineKeys[s.workspace] = g.Secret()
			err = cf.Save()
		} else {
			err = s.backend.Set(saveCtx, s.workspace, g.Secret())
		}
		cancelSave()
		if err != nil {
			return "", clierr.Auth("Failed to save refreshed OAuth credentials.", "Check credential storage before retrying.")
		}
	}
	s.grant.Store(g)
	return "Bearer " + g.Access, nil
}
