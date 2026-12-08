package keyring_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jihuanshe/linear/internal/keyring"
)

func TestUTF16LEWindowsBlobInterop(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantHex  string // NUL-free little-endian UTF-16 matching v1 src/keyring/windows.ts
	}{
		{
			name:    "ascii api key",
			input:   "lin_api_123",
			wantHex: "6c0069006e005f006100700069005f00310032003300",
		},
		{
			name:    "bearer token with space",
			input:   "Bearer Ab+1/=",
			wantHex: "4200650061007200650072002000410062002b0031002f003d00",
		},
		{
			name:    "cjk and surrogate pair emoji",
			input:   "中🔑",
			wantHex: "2d4e3dd811dd",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := keyring.EncodeUTF16LE(tc.input)
			if hex.EncodeToString(got) != tc.wantHex {
				t.Fatalf("encode(%q) = %x, want %s", tc.input, got, tc.wantHex)
			}
			roundtrip, err := keyring.DecodeUTF16LE(got)
			if err != nil {
				t.Fatalf("decode error: %v", err)
			}
			if roundtrip != tc.input {
				t.Fatalf("roundtrip = %q, want %q", roundtrip, tc.input)
			}
		})
	}
	if _, err := keyring.DecodeUTF16LE([]byte{0x61, 0x00, 0x62}); err == nil {
		t.Fatal("expected odd-length UTF-16LE blob to fail")
	}
	if got := keyring.WindowsTargetName(keyring.Service, "acme"); got != "linear-cli:acme" {
		t.Fatalf("target name = %q, want linear-cli:acme", got)
	}
}

func TestMacOSBackendCommandContract(t *testing.T) {
	var gotName string
	var gotArgs []string
	var gotStdin string
	var reply keyring.CommandResult

	b := &keyring.MacOSBackend{
		Runner: func(_ context.Context, name string, args []string, stdin string) (keyring.CommandResult, error) {
			gotName = name
			gotArgs = append([]string(nil), args...)
			gotStdin = stdin
			return reply, nil
		},
	}
	ctx := context.Background()

	// Set sends secret via -X <hex> on stdin, never in argv, and never uses -v.
	secret := `Bearer tok_"1"\2`
	if err := b.Set(ctx, "acme", secret); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	if gotName != "/usr/bin/security" {
		t.Fatalf("binary = %q", gotName)
	}
	if !slices.Equal(gotArgs, []string{"-q", "-i"}) {
		t.Fatalf("args = %v, want [-q -i]", gotArgs)
	}
	for _, a := range gotArgs {
		if strings.Contains(a, secret) || a == "-v" {
			t.Fatalf("unsafe arg %q", a)
		}
	}
	wantHex := hex.EncodeToString([]byte(secret))
	wantLine := `add-generic-password -a "acme" -s "linear-cli" -X ` + wantHex + " -U\n"
	if gotStdin != wantLine {
		t.Fatalf("stdin = %q, want %q", gotStdin, wantLine)
	}

	// Get exit 44 = absent (not error).
	reply = keyring.CommandResult{ExitCode: 44, Stderr: "not found"}
	if _, found, err := b.Get(ctx, "acme"); err != nil || found {
		t.Fatalf("exit 44: found=%v err=%v", found, err)
	}

	// Get exit 36 (errSecInteractionNotAllowed / locked) MUST error, never fall back.
	reply = keyring.CommandResult{ExitCode: 36, Stderr: "User interaction is not allowed."}
	if _, found, err := b.Get(ctx, "acme"); err == nil || found {
		t.Fatalf("exit 36 must fail: found=%v err=%v", found, err)
	}

	// Control characters rejected before spawning helper.
	if err := b.Set(ctx, "bad\nws", "secret"); !errors.Is(err, keyring.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for newline account, got %v", err)
	}
}

func TestLinuxBackendCommandContract(t *testing.T) {
	var gotArgs []string
	var gotStdin string
	var reply keyring.CommandResult
	b := &keyring.LinuxBackend{
		Runner: func(_ context.Context, _ string, args []string, stdin string) (keyring.CommandResult, error) {
			gotArgs = append([]string(nil), args...)
			gotStdin = stdin
			return reply, nil
		},
	}
	ctx := context.Background()

	// Set matches v1 secret-tool attribute schema and writes verbatim stdin.
	if err := b.Set(ctx, "acme", "lin_api_secret"); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	wantSet := []string{"store", "--label", "linear-cli: acme", "service", "linear-cli", "account", "acme"}
	if !slices.Equal(gotArgs, wantSet) || gotStdin != "lin_api_secret" {
		t.Fatalf("Set args=%v stdin=%q", gotArgs, gotStdin)
	}

	// Get preserves stdout verbatim (no trim).
	reply = keyring.CommandResult{Stdout: "lin_api_secret"}
	got, found, err := b.Get(ctx, "acme")
	if err != nil || !found || got != "lin_api_secret" {
		t.Fatalf("Get: got=%q found=%v err=%v", got, found, err)
	}

	// Exit 1 with empty stderr = genuine miss.
	reply = keyring.CommandResult{ExitCode: 1, Stderr: ""}
	if _, found, err := b.Get(ctx, "acme"); err != nil || found {
		t.Fatalf("miss: found=%v err=%v", found, err)
	}

	// Exit 1 with non-empty stderr = locked/broken D-Bus (MUST fail).
	reply = keyring.CommandResult{ExitCode: 1, Stderr: "Cannot autolaunch D-Bus without X11 $DISPLAY"}
	if _, found, err := b.Get(ctx, "acme"); err == nil || found {
		t.Fatalf("operational exit 1 must fail: found=%v err=%v", found, err)
	}

	// Delete calls clear with identical attributes.
	reply = keyring.CommandResult{}
	if err := b.Delete(ctx, "acme"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if !slices.Equal(gotArgs, []string{"clear", "service", "linear-cli", "account", "acme"}) {
		t.Fatalf("Delete args=%v", gotArgs)
	}
}

func TestCredentialsFileFormatsAndGuards(t *testing.T) {
	dir := t.TempDir()

	// Path resolution matches v1 rules.
	gotUnix := keyring.CredentialsPath("linux", func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return "/xdg"
		}
		return "/home/u"
	})
	if gotUnix != filepath.Join("/xdg", "linear", "credentials.toml") {
		t.Fatalf("xdg path = %q", gotUnix)
	}
	gotWin := keyring.CredentialsPath("windows", func(k string) string {
		if k == "APPDATA" {
			return `C:\Users\u\AppData\Roaming`
		}
		return ""
	})
	if !strings.HasSuffix(gotWin, filepath.Join("linear", "credentials.toml")) {
		t.Fatalf("win path = %q", gotWin)
	}

	// 1. Keyring format roundtrip + dedup + invalid default warning.
	krPath := filepath.Join(dir, "keyring.toml")
	if err := os.WriteFile(krPath, []byte("default = \"missing\"\nworkspaces = [\"beta\", \"alpha\", \"beta\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cf, err := keyring.LoadCredentialsFile(krPath)
	if err != nil {
		t.Fatalf("load keyring: %v", err)
	}
	if cf.Inline || cf.Default != "" || !slices.Equal(cf.Workspaces, []string{"beta", "alpha"}) || len(cf.Warnings) != 1 {
		t.Fatalf("unexpected keyring parsed: %+v", cf)
	}
	cf.Default = "alpha"
	if err := cf.Save(); err != nil {
		t.Fatalf("save keyring: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(krPath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("mode = %o, want 0600", perm)
		}
	}
	reloaded, err := keyring.LoadCredentialsFile(krPath)
	if err != nil || reloaded.Default != "alpha" || !slices.Equal(reloaded.Workspaces, []string{"alpha", "beta"}) {
		t.Fatalf("reloaded = %+v err=%v", reloaded, err)
	}

	// Locked keyring MUST fail ResolveSecret instead of returning empty/no-error.
	lockedBackend := &keyring.LinuxBackend{
		Runner: func(context.Context, string, []string, string) (keyring.CommandResult, error) {
			return keyring.CommandResult{ExitCode: 1, Stderr: "collection is locked"}, nil
		},
	}
	if _, _, err := reloaded.ResolveSecret(context.Background(), lockedBackend, ""); err == nil {
		t.Fatal("expected locked keyring to return error")
	}

	// 2. Inline plaintext format roundtrip.
	inPath := filepath.Join(dir, "inline.toml")
	if err := os.WriteFile(inPath, []byte("default = \"acme\"\nacme = \"lin_api_abc\"\nother = \"Bearer xyz\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	icf, err := keyring.LoadCredentialsFile(inPath)
	if err != nil || !icf.Inline || icf.Default != "acme" {
		t.Fatalf("inline load = %+v err=%v", icf, err)
	}
	sec, ws, err := icf.ResolveSecret(context.Background(), nil, "")
	if err != nil || ws != "acme" || sec != "lin_api_abc" {
		t.Fatalf("inline resolve = (%q, %q, %v)", sec, ws, err)
	}
	if err := icf.Save(); err != nil {
		t.Fatal(err)
	}
	rawSaved, _ := os.ReadFile(inPath)
	if !bytes.Contains(rawSaved, []byte(`acme = "lin_api_abc"`)) {
		t.Fatalf("saved inline missing key: %s", rawSaved)
	}

	// 3. Corrupt / mixed formats must fail loudly.
	for name, content := range map[string]string{
		"bad-toml":        "workspaces = [",
		"mixed-format":    "workspaces = [\"a\"]\na = \"lin_api_1\"\n",
		"empty-workspace": "workspaces = [\"\"]\n",
		"empty-inline":    "acme = \"\"\n",
		"nonstring-def":   "default = 123\nworkspaces = [\"a\"]\n",
	} {
		p := filepath.Join(dir, name+".toml")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := keyring.LoadCredentialsFile(p); !errors.Is(err, keyring.ErrCredentialsCorrupt) {
			t.Fatalf("%s: expected ErrCredentialsCorrupt, got %v", name, err)
		}
	}
}
