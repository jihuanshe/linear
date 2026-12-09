//go:build windows

package keyring

import (
	"context"
	"errors"
	"fmt"
	"syscall"

	"github.com/danieljoos/wincred"
)

const winErrorNotFound syscall.Errno = 1168 // ERROR_NOT_FOUND

// WindowsBackend stores credentials in Windows Credential Manager via pure-Go
// danieljoos/wincred using v1-compatible target name `linear-cli:<account>` and
// NUL-free UTF-16LE credential blobs.
type WindowsBackend struct {
	Service string
}

func NewWindowsBackend() *WindowsBackend {
	return &WindowsBackend{Service: Service}
}

func (b *WindowsBackend) service() string {
	if b.Service != "" {
		return b.Service
	}
	return Service
}

func (b *WindowsBackend) Available(context.Context) bool {
	return true
}

func (b *WindowsBackend) Get(_ context.Context, account string) (string, bool, error) {
	if err := validateAccount(account); err != nil {
		return "", false, err
	}
	cred, err := wincred.GetGenericCredential(WindowsTargetName(b.service(), account))
	if err != nil {
		if errors.Is(err, winErrorNotFound) || errors.Is(err, wincred.ErrElementNotFound) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("wincred get failed: %w", err)
	}
	if len(cred.CredentialBlob) == 0 {
		return "", false, nil
	}
	secret, err := DecodeUTF16LE(cred.CredentialBlob)
	if err != nil {
		return "", false, err
	}
	if secret == "" {
		return "", false, nil
	}
	return secret, true, nil
}

func (b *WindowsBackend) Set(_ context.Context, account, secret string) error {
	if err := validateAccount(account); err != nil {
		return err
	}
	if secret == "" {
		return fmt.Errorf("%w: secret must not be empty", ErrInvalidInput)
	}
	cred := wincred.NewGenericCredential(WindowsTargetName(b.service(), account))
	cred.UserName = account
	cred.Persist = wincred.PersistLocalMachine
	cred.CredentialBlob = EncodeUTF16LE(secret)
	if err := cred.Write(); err != nil {
		return fmt.Errorf("wincred write failed: %w", err)
	}
	return nil
}

func (b *WindowsBackend) Delete(_ context.Context, account string) error {
	if err := validateAccount(account); err != nil {
		return err
	}
	cred, err := wincred.GetGenericCredential(WindowsTargetName(b.service(), account))
	if err != nil {
		if errors.Is(err, winErrorNotFound) || errors.Is(err, wincred.ErrElementNotFound) {
			return nil
		}
		return fmt.Errorf("wincred lookup for delete failed: %w", err)
	}
	if err := cred.Delete(); err != nil {
		if errors.Is(err, winErrorNotFound) || errors.Is(err, wincred.ErrElementNotFound) {
			return nil
		}
		return fmt.Errorf("wincred delete failed: %w", err)
	}
	return nil
}

// Default returns the native OS keyring backend for Windows.
func Default() (Backend, error) {
	return NewWindowsBackend(), nil
}
