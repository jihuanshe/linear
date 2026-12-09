//go:build linux

package keyring

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

// TestLinuxSecretToolInterop verifies live libsecret round-trip using
// secret-tool and verbatim whitespace/UTF-8 preservation in CI when
// LINEAR_KEYRING_INTEGRATION=1 is set with an unlocked Secret Service daemon.
func TestLinuxSecretToolInterop(t *testing.T) {
	if os.Getenv("LINEAR_KEYRING_INTEGRATION") != "1" {
		t.Skip("set LINEAR_KEYRING_INTEGRATION=1 to run live Secret Service test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	b := NewLinuxBackend()
	if !b.Available(ctx) {
		t.Fatal("secret-tool is not available")
	}
	account := fmt.Sprintf("ci-probe-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_ = b.Delete(context.Background(), account)
	})

	// Missing entry must report found=false with nil error.
	if _, ok, err := b.Get(ctx, account); err != nil || ok {
		t.Fatalf("initial Get = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// Preserve leading/trailing spaces, newline, quotes, and non-ASCII UTF-8.
	want := "  lin_api_test_\"quote\"_'sq'_中文\n"
	if err := b.Set(ctx, account, want); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	got, ok, err := b.Get(ctx, account)
	if err != nil || !ok {
		t.Fatalf("Get after Set = (ok=%v, err=%v), want (true, nil)", ok, err)
	}
	if got != want {
		t.Fatalf("Get mismatch: got %q, want %q", got, want)
	}

	// Delete removes the secret; subsequent Get is absent.
	if err := b.Delete(ctx, account); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, ok, err := b.Get(ctx, account); err != nil || ok {
		t.Fatalf("Get after Delete = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
}
