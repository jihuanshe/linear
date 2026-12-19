package auth

import (
	"context"
	"errors"
	"net/http"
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
}

func (b *cancellingUserOAuthBackend) Get(context.Context, string) (string, bool, error) {
	b.gets.Add(1)
	b.cancel()
	return b.secret, true, nil
}

func (b *cancellingUserOAuthBackend) Set(context.Context, string, string) error {
	b.sets.Add(1)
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
