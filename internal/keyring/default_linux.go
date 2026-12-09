//go:build linux

package keyring

// Default returns the native OS keyring backend for Linux.
func Default() (Backend, error) {
	return NewLinuxBackend(), nil
}
