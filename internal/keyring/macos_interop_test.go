//go:build darwin

package keyring_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jihuanshe/linear/internal/keyring"
)

// TestMacOSKeychainBidirectionalInterop proves live bidirectional compatibility
// between v1 (`security add-generic-password -w` / `find-generic-password -w`)
// and v2 (`security -q -i` with `-X <hex>`) using an isolated temporary
// keychain so the user's login keychain is never touched.
func TestMacOSKeychainBidirectionalInterop(t *testing.T) {
	kc := filepath.Join(t.TempDir(), "interop.keychain-db")
	runSec := func(args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command("/usr/bin/security", args...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return strings.TrimRight(string(out), "\r\n"), 0
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return strings.TrimRight(string(out), "\r\n"), ee.ExitCode()
		}
		t.Fatalf("exec security %v: %v", args, err)
		return "", -1
	}

	if out, rc := runSec("create-keychain", "-p", "probe-pass", kc); rc != 0 {
		t.Fatalf("create-keychain rc=%d: %s", rc, out)
	}
	if out, rc := runSec("unlock-keychain", "-p", "probe-pass", kc); rc != 0 {
		t.Fatalf("unlock-keychain rc=%d: %s", rc, out)
	}

	v2 := &keyring.MacOSBackend{
		Service:  keyring.Service,
		Keychain: kc,
	}
	ctx := context.Background()

	// 1. v1 write -> v2 read
	v1Secret := "lin_api_v1_origin_0123456789"
	if out, rc := runSec("add-generic-password", "-a", "ws-v1", "-s", keyring.Service, "-w", v1Secret, "-U", kc); rc != 0 {
		t.Fatalf("v1 set rc=%d: %s", rc, out)
	}
	got, found, err := v2.Get(ctx, "ws-v1")
	if err != nil || !found || got != v1Secret {
		t.Fatalf("v2 read v1 secret: got=%q found=%v err=%v", got, found, err)
	}

	// 2. v2 overwrite v1 entry -> v1 read
	v2Updated := `Bearer tok_"quoted"\slash space=1`
	if err := v2.Set(ctx, "ws-v1", v2Updated); err != nil {
		t.Fatalf("v2 overwrite v1: %v", err)
	}
	v1Got, rc := runSec("find-generic-password", "-a", "ws-v1", "-s", keyring.Service, "-w", kc)
	if rc != 0 || v1Got != v2Updated {
		t.Fatalf("v1 read v2-updated secret: rc=%d got=%q want=%q", rc, v1Got, v2Updated)
	}

	// 3. v2 write fresh entry (with workspace hyphen/dot) -> v1 read -> v2 read
	v2Secret := "lin_api_v2_fresh_XYZ987"
	if err := v2.Set(ctx, "my-ws.prod", v2Secret); err != nil {
		t.Fatalf("v2 set: %v", err)
	}
	v1Got2, rc := runSec("find-generic-password", "-a", "my-ws.prod", "-s", keyring.Service, "-w", kc)
	if rc != 0 || v1Got2 != v2Secret {
		t.Fatalf("v1 read v2 secret: rc=%d got=%q want=%q", rc, v1Got2, v2Secret)
	}
	got2, found2, err := v2.Get(ctx, "my-ws.prod")
	if err != nil || !found2 || got2 != v2Secret {
		t.Fatalf("v2 read v2 secret: got=%q found=%v err=%v", got2, found2, err)
	}

	// 4. v2 delete -> both v1 (exit 44) and v2 (found=false, err=nil) observe miss
	if err := v2.Delete(ctx, "ws-v1"); err != nil {
		t.Fatalf("v2 delete: %v", err)
	}
	if _, rc := runSec("find-generic-password", "-a", "ws-v1", "-s", keyring.Service, "-w", kc); rc != 44 {
		t.Fatalf("expected v1 exit 44 after v2 delete, got %d", rc)
	}
	if _, found, err := v2.Get(ctx, "ws-v1"); err != nil || found {
		t.Fatalf("expected v2 miss after delete, found=%v err=%v", found, err)
	}
	// Deleting an already-absent entry is idempotent.
	if err := v2.Delete(ctx, "ws-v1"); err != nil {
		t.Fatalf("idempotent delete failed: %v", err)
	}
}
