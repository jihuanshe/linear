//go:build windows

package keyring

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

// TestWindowsWincredInterop verifies live Windows Credential Manager round-trip
// via pure-Go danieljoos/wincred (target name `linear-cli:<account>`, NUL-free
// UTF-16LE blobs, whitespace and non-ASCII preservation) when
// LINEAR_KEYRING_INTEGRATION=1 is set.
func TestWindowsWincredInterop(t *testing.T) {
	if os.Getenv("LINEAR_KEYRING_INTEGRATION") != "1" {
		t.Skip("set LINEAR_KEYRING_INTEGRATION=1 to run live Windows Credential Manager test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	b := NewWindowsBackend()
	if !b.Available(ctx) {
		t.Fatal("wincred backend is not available")
	}
	account := fmt.Sprintf("ci-probe-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_ = b.Delete(context.Background(), account)
	})

	// Missing entry must report found=false with nil error.
	if _, ok, err := b.Get(ctx, account); err != nil || ok {
		t.Fatalf("initial Get = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// Preserve leading/trailing spaces, newline, quotes, and non-ASCII UTF-8 via UTF-16LE.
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

	// Overwriting an existing credential updates its stored value.
	updated := "Bearer tok_updated_日本語_0123456789"
	if err := b.Set(ctx, account, updated); err != nil {
		t.Fatalf("Set overwrite failed: %v", err)
	}
	got2, ok2, err := b.Get(ctx, account)
	if err != nil || !ok2 || got2 != updated {
		t.Fatalf("Get after overwrite = (%q, ok=%v, err=%v), want (%q, true, nil)", got2, ok2, err, updated)
	}

	// Delete removes the secret; subsequent Get is absent and repeat Delete is idempotent.
	if err := b.Delete(ctx, account); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, ok, err := b.Get(ctx, account); err != nil || ok {
		t.Fatalf("Get after Delete = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if err := b.Delete(ctx, account); err != nil {
		t.Fatalf("idempotent Delete failed: %v", err)
	}
}
