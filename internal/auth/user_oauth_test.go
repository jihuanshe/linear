package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jihuanshe/linear/internal/keyring"
)

type userOAuthRoundTripper func(*http.Request) (*http.Response, error)

func (f userOAuthRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type cancellingUserOAuthBackend struct {
	secret string
	cancel context.CancelFunc
	gets   atomic.Int32
	sets   atomic.Int32
	stored atomic.Value
}

func (b *cancellingUserOAuthBackend) Get(context.Context, string) (string, bool, error) {
	b.gets.Add(1)
	if b.cancel != nil {
		b.cancel()
	}
	return b.secret, true, nil
}

func (b *cancellingUserOAuthBackend) Set(_ context.Context, _ string, secret string) error {
	b.sets.Add(1)
	b.stored.Store(secret)
	return nil
}

func (*cancellingUserOAuthBackend) Delete(context.Context, string) error { return nil }

func (*cancellingUserOAuthBackend) Available(context.Context) bool { return true }

func TestUserSessionSkipsRefreshAfterDispatchCancellation(t *testing.T) {
	var exchanges atomic.Int32
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = userOAuthRoundTripper(func(*http.Request) (*http.Response, error) {
		exchanges.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       http.NoBody,
		}, nil
	})

	for _, tc := range []struct {
		name     string
		expires  time.Time
		rejected string
	}{
		{name: "expired token", expires: time.Now().Add(-time.Hour)},
		{name: "401 rejected token", expires: time.Now().Add(time.Hour), rejected: "Bearer access-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dispatchCtx, cancelDispatch := context.WithCancel(t.Context())
			grant := UserGrant{
				ClientID: "client",
				LoginID:  "login",
				Access:   "access-token",
				Refresh:  "refresh-token",
				Expires:  tc.expires.Unix(),
			}
			backend := &cancellingUserOAuthBackend{secret: grant.Secret(), cancel: cancelDispatch}
			path := t.TempDir() + "/credentials.toml"
			cf := &keyring.CredentialsFile{
				Path:       path,
				Default:    "demo",
				Workspaces: []string{"demo"},
			}
			if err := cf.Save(); err != nil {
				t.Fatal(err)
			}

			session := &UserSession{
				path:        path,
				workspace:   "demo",
				backend:     backend,
				dispatchCtx: dispatchCtx,
			}
			session.grant.Store(&grant)

			if _, err := session.Token(t.Context(), tc.rejected); !errors.Is(err, context.Canceled) {
				t.Fatalf("Token error = %v, want context.Canceled", err)
			}
			if got := backend.gets.Load(); got != 1 {
				t.Fatalf("keyring reads = %d, want 1", got)
			}
			if got := exchanges.Load(); got != 0 {
				t.Fatalf("OAuth exchanges = %d, want 0", got)
			}
			if got := backend.sets.Load(); got != 0 {
				t.Fatalf("keyring writes = %d, want 0", got)
			}
		})
	}
}

func TestUserSessionStopsWaitingForCredentialsLockAfterDispatchCancellation(t *testing.T) {
	path := t.TempDir() + "/credentials.toml"
	grant := UserGrant{
		ClientID: "client",
		LoginID:  "login",
		Access:   "access-token",
		Refresh:  "refresh-token",
		Expires:  time.Now().Add(-time.Hour).Unix(),
	}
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
	held, err := keyring.LockCredentials(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Unlock()

	dispatchCtx, cancelDispatch := context.WithCancel(t.Context())
	session := &UserSession{
		path:        path,
		workspace:   "demo",
		dispatchCtx: dispatchCtx,
	}
	session.grant.Store(&grant)
	done := make(chan error, 1)
	go func() {
		_, tokenErr := session.Token(t.Context(), "")
		done <- tokenErr
	}()
	cancelDispatch()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Token error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Token remained blocked after dispatch cancellation")
	}
}

func TestUserOAuthRevokeAcceptsExpiredOrRevokedToken(t *testing.T) {
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	var revokes atomic.Int32
	http.DefaultTransport = userOAuthRoundTripper(func(*http.Request) (*http.Response, error) {
		revokes.Add(1)
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant","error_description":"The refresh token is expired or revoked."}`)),
		}, nil
	})

	grant := UserGrant{
		ClientID: "client",
		LoginID:  "login",
		Access:   "access-token",
		Refresh:  "refresh-token",
		Expires:  time.Now().Add(time.Hour).Unix(),
	}
	if err := RevokeUser(t.Context(), grant.Secret()); err != nil {
		t.Fatalf("expired/revoked token should be locally removable: %v", err)
	}
	if got := revokes.Load(); got != 2 {
		t.Fatalf("revoke requests = %d, want access and refresh", got)
	}
}

func TestUserOAuthRevokeRejectsGenericFailure(t *testing.T) {
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	var revokes atomic.Int32
	http.DefaultTransport = userOAuthRoundTripper(func(*http.Request) (*http.Response, error) {
		if revokes.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_request","error_description":"The token could not be revoked."}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"success":true}`)),
		}, nil
	})

	grant := UserGrant{
		ClientID: "client",
		LoginID:  "login",
		Access:   "access-token",
		Refresh:  "refresh-token",
		Expires:  time.Now().Add(time.Hour).Unix(),
	}
	if err := RevokeUser(t.Context(), grant.Secret()); err == nil {
		t.Fatal("generic revocation failure must keep the credential")
	}
	if got := revokes.Load(); got != 2 {
		t.Fatalf("revoke requests = %d, want 2", got)
	}
}

func TestUserSessionPersistsRefreshAfterDispatchCancellation(t *testing.T) {
	path := t.TempDir() + "/credentials.toml"
	grant := UserGrant{
		ClientID: "client",
		LoginID:  "login",
		Access:   "access-token",
		Refresh:  "refresh-token",
		Expires:  time.Now().Add(-time.Hour).Unix(),
	}
	cf := &keyring.CredentialsFile{
		Path:       path,
		Default:    "demo",
		Workspaces: []string{"demo"},
	}
	if err := cf.Save(); err != nil {
		t.Fatal(err)
	}

	dispatchCtx, cancelDispatch := context.WithCancel(t.Context())
	backend := &cancellingUserOAuthBackend{secret: grant.Secret()}
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = userOAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/oauth/token" {
			t.Fatalf("unexpected OAuth request %s", r.URL.Path)
		}
		cancelDispatch()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"token_type":"Bearer","access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`)),
		}, nil
	})

	session := &UserSession{
		path:        path,
		workspace:   "demo",
		backend:     backend,
		dispatchCtx: dispatchCtx,
	}
	session.grant.Store(&grant)
	got, err := session.Token(t.Context(), "")
	if err != nil {
		t.Fatalf("Token = %v, want refreshed token", err)
	}
	if got != "Bearer new-access" {
		t.Fatalf("Token = %q, want new access token", got)
	}
	if got := backend.sets.Load(); got != 1 {
		t.Fatalf("keyring writes = %d, want 1", got)
	}
	saved, ok := backend.stored.Load().(string)
	if !ok {
		t.Fatal("refreshed credential was not saved")
	}
	parsed, err := parseGrant(saved)
	if err != nil || parsed.Refresh != "new-refresh" {
		t.Fatalf("saved refresh token = %q, err = %v", parsed.Refresh, err)
	}
}
