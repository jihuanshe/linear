// Package keyring provides cross-platform OS keyring access compatible with
// jihuanshe/linear v1 credentials (service "linear-cli").
package keyring

import (
	"context"
	"errors"
	"fmt"
)

// Service is the shared service name stored in all OS keyrings.
const Service = "linear-cli"

// ErrUnsupported is returned on platforms without a native keyring backend.
var ErrUnsupported = errors.New("system keyring is not supported on this platform")

// ErrInvalidInput is returned when an account name or secret cannot be safely
// encoded for the target backend.
var ErrInvalidInput = errors.New("invalid keyring input")

// Backend abstracts OS credential storage.
//
// Get returns ("", false, nil) only when the entry is definitely absent.
// Operational failures (locked keyring, missing helper, corrupt blob, denied
// access) MUST return a non-nil error and MUST NOT be treated as absent.
type Backend interface {
	Get(ctx context.Context, account string) (secret string, found bool, err error)
	Set(ctx context.Context, account, secret string) error
	Delete(ctx context.Context, account string) error
	Available(ctx context.Context) bool
}

// CommandResult captures stdout, stderr and exit status of an external helper.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CommandRunner executes an external keyring helper with optional stdin.
type CommandRunner func(ctx context.Context, name string, args []string, stdin string) (CommandResult, error)

func validateAccount(account string) error {
	if account == "" {
		return fmt.Errorf("%w: account must not be empty", ErrInvalidInput)
	}
	for i := 0; i < len(account); i++ {
		if account[i] == 0 || account[i] == '\n' || account[i] == '\r' {
			return fmt.Errorf("%w: account contains control character", ErrInvalidInput)
		}
	}
	return nil
}
