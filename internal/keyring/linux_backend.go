package keyring

import (
	"context"
	"fmt"
	"strings"
)

// LinuxBackend talks to libsecret via `secret-tool`, matching v1
// src/keyring/linux.ts attribute names (service="linear-cli", account=<ws>).
type LinuxBackend struct {
	Service string
	Bin     string
	Runner  CommandRunner
}

func NewLinuxBackend() *LinuxBackend {
	return &LinuxBackend{
		Service: Service,
		Bin:     "secret-tool",
		Runner:  execRunner,
	}
}

func (b *LinuxBackend) service() string {
	if b.Service != "" {
		return b.Service
	}
	return Service
}

func (b *LinuxBackend) bin() string {
	if b.Bin != "" {
		return b.Bin
	}
	return "secret-tool"
}

func (b *LinuxBackend) run(ctx context.Context, args []string, stdin string) (CommandResult, error) {
	r := b.Runner
	if r == nil {
		r = execRunner
	}
	return r(ctx, b.bin(), args, stdin)
}

func (b *LinuxBackend) Available(ctx context.Context) bool {
	// With no arguments secret-tool exits 2 after printing usage; a completed
	// process proves the executable is reachable.
	_, err := b.run(ctx, nil, "")
	return err == nil
}

func (b *LinuxBackend) Get(ctx context.Context, account string) (string, bool, error) {
	if err := validateAccount(account); err != nil {
		return "", false, err
	}
	res, err := b.run(ctx, []string{"lookup", "service", b.service(), "account", account}, "")
	if err != nil {
		return "", false, fmt.Errorf("could not run %s: %w", b.bin(), err)
	}
	stderr := strings.TrimSpace(res.Stderr)
	if res.ExitCode != 0 {
		// secret-tool returns exit 1 both when no items match and on operational
		// failures (e.g. locked keyring, missing D-Bus session). Operational
		// failures write to stderr; a genuine miss leaves stderr empty.
		if res.ExitCode == 1 && stderr == "" {
			return "", false, nil
		}
		return "", false, fmt.Errorf("secret-tool lookup failed (exit %d): %s", res.ExitCode, stderr)
	}
	// secret-tool outputs the stored secret verbatim when stdout is piped.
	if res.Stdout == "" {
		return "", false, nil
	}
	return res.Stdout, true, nil
}

func (b *LinuxBackend) Set(ctx context.Context, account, secret string) error {
	if err := validateAccount(account); err != nil {
		return err
	}
	if secret == "" {
		return fmt.Errorf("%w: secret must not be empty", ErrInvalidInput)
	}
	svc := b.service()
	res, err := b.run(
		ctx,
		[]string{"store", "--label", fmt.Sprintf("%s: %s", svc, account), "service", svc, "account", account},
		secret,
	)
	if err != nil {
		return fmt.Errorf("could not run %s: %w", b.bin(), err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("secret-tool store failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (b *LinuxBackend) Delete(ctx context.Context, account string) error {
	if err := validateAccount(account); err != nil {
		return err
	}
	res, err := b.run(ctx, []string{"clear", "service", b.service(), "account", account}, "")
	if err != nil {
		return fmt.Errorf("could not run %s: %w", b.bin(), err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("secret-tool clear failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}
