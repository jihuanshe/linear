//go:build darwin

package keyring

// Default returns the native OS keyring backend for macOS.
func Default() (Backend, error) {
	return NewMacOSBackend(), nil
}
