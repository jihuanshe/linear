package keyring

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
)

const macOSNotFoundExit = 44 // errSecItemNotFound

// MacOSBackend talks to macOS Keychain via /usr/bin/security.
// Set uses `security -q -i` over stdin with hex-encoded `-X` so secrets never
// appear in process argv or verbose stderr output.
type MacOSBackend struct {
	Service      string
	SecurityPath string
	Keychain     string // Optional explicit keychain path (for isolated tests).
	Runner       CommandRunner
}

func NewMacOSBackend() *MacOSBackend {
	return &MacOSBackend{
		Service:      Service,
		SecurityPath: "/usr/bin/security",
		Runner:       execRunner,
	}
}

func (b *MacOSBackend) service() string {
	if b.Service != "" {
		return b.Service
	}
	return Service
}

func (b *MacOSBackend) bin() string {
	if b.SecurityPath != "" {
		return b.SecurityPath
	}
	return "/usr/bin/security"
}

func (b *MacOSBackend) run(ctx context.Context, args []string, stdin string) (CommandResult, error) {
	r := b.Runner
	if r == nil {
		r = execRunner
	}
	return r(ctx, b.bin(), args, stdin)
}

func (b *MacOSBackend) Available(context.Context) bool {
	return true
}

func (b *MacOSBackend) Get(ctx context.Context, account string) (string, bool, error) {
	if err := validateAccount(account); err != nil {
		return "", false, err
	}
	args := []string{"find-generic-password", "-a", account, "-s", b.service(), "-w"}
	if b.Keychain != "" {
		args = append(args, b.Keychain)
	}
	res, err := b.run(ctx, args, "")
	if err != nil {
		return "", false, fmt.Errorf("could not run %s: %w", b.bin(), err)
	}
	if res.ExitCode != 0 {
		if res.ExitCode == macOSNotFoundExit {
			return "", false, nil
		}
		return "", false, fmt.Errorf("security find-generic-password failed (exit %d): %s",
			res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	secret := strings.TrimRight(res.Stdout, "\r\n")
	if secret == "" {
		return "", false, nil
	}
	return secret, true, nil
}

func quoteSecurityArg(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' || s[i] == '"' {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	b.WriteByte('"')
	return b.String()
}

func (b *MacOSBackend) Set(ctx context.Context, account, secret string) error {
	if err := validateAccount(account); err != nil {
		return err
	}
	if secret == "" {
		return fmt.Errorf("%w: secret must not be empty", ErrInvalidInput)
	}
	if strings.ContainsAny(b.Keychain, "\x00\r\n") {
		return fmt.Errorf("%w: keychain path contains control character", ErrInvalidInput)
	}
	hexSecret := hex.EncodeToString([]byte(secret))
	line := fmt.Sprintf("add-generic-password -a %s -s %s -X %s -U",
		quoteSecurityArg(account),
		quoteSecurityArg(b.service()),
		hexSecret,
	)
	if b.Keychain != "" {
		line += " " + quoteSecurityArg(b.Keychain)
	}
	line += "\n"
	// Never pass -v here: security -v echoes stdin commands including -X <hex>.
	res, err := b.run(ctx, []string{"-q", "-i"}, line)
	if err != nil {
		return fmt.Errorf("could not run %s: %w", b.bin(), err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("security add-generic-password failed (exit %d): %s",
			res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (b *MacOSBackend) Delete(ctx context.Context, account string) error {
	if err := validateAccount(account); err != nil {
		return err
	}
	args := []string{"delete-generic-password", "-a", account, "-s", b.service()}
	if b.Keychain != "" {
		args = append(args, b.Keychain)
	}
	res, err := b.run(ctx, args, "")
	if err != nil {
		return fmt.Errorf("could not run %s: %w", b.bin(), err)
	}
	if res.ExitCode != 0 && res.ExitCode != macOSNotFoundExit {
		return fmt.Errorf("security delete-generic-password failed (exit %d): %s",
			res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}
