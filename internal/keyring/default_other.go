//go:build !darwin && !linux && !windows

package keyring

// Default reports that the current OS has no built-in keyring backend.
func Default() (Backend, error) {
	return nil, ErrUnsupported
}
