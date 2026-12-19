package keyring

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/gofrs/flock"
)

// ErrCredentialsCorrupt reports an unreadable, unparseable, or invalid
// credentials.toml file. Callers must fail instead of falling back to another
// identity source.
var ErrCredentialsCorrupt = errors.New("invalid credentials file")

// ErrCredentialMissing reports that the requested workspace is absent or its
// keyring entry could not be found.
var ErrCredentialMissing = errors.New("credential not found")

// CredentialsFile represents the local inventory parsed from credentials.toml.
// Secrets are never fetched from the OS keyring during LoadCredentialsFile.
type CredentialsFile struct {
	Path       string
	Default    string
	Workspaces []string
	Inline     bool
	InlineKeys map[string]string
	Warnings   []string
}

// CredentialsPath resolves the v1-compatible credentials.toml path from getenv.
func CredentialsPath(goos string, getenv func(string) string) string {
	if goos == "windows" {
		if appData := getenv("APPDATA"); appData != "" {
			return filepath.Join(appData, "linear", "credentials.toml")
		}
		return ""
	}
	if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "linear", "credentials.toml")
	}
	if home := getenv("HOME"); home != "" {
		return filepath.Join(home, ".config", "linear", "credentials.toml")
	}
	return ""
}

// LoadCredentialsFile parses a v1-compatible credentials.toml (either keyring
// format with `workspaces = [...]` or inline plaintext format with
// `<workspace> = "<secret>"`). A missing file returns an empty inventory.
func LoadCredentialsFile(path string) (*CredentialsFile, error) {
	cf := &CredentialsFile{
		Path:       path,
		InlineKeys: map[string]string{},
	}
	if path == "" {
		return cf, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cf, nil
		}
		return nil, fmt.Errorf("%w: failed to read %s: %v", ErrCredentialsCorrupt, path, err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%w: failed to parse %s: %v", ErrCredentialsCorrupt, path, err)
	}
	var defaultWS string
	hasDefault := false
	if v, ok := parsed["default"]; ok {
		s, isStr := v.(string)
		if !isStr {
			return nil, fmt.Errorf("%w: %s: \"default\" must be a string", ErrCredentialsCorrupt, path)
		}
		defaultWS = s
		hasDefault = true
	}

	wsVal, keyringFormat := parsed["workspaces"]
	if keyringFormat {
		arr, ok := wsVal.([]any)
		if !ok {
			return nil, fmt.Errorf("%w: %s: \"workspaces\" must be a string array", ErrCredentialsCorrupt, path)
		}
		seen := make(map[string]struct{}, len(arr))
		for _, item := range arr {
			s, isStr := item.(string)
			if !isStr || s == "" {
				return nil, fmt.Errorf("%w: %s: \"workspaces\" entries must be non-empty strings", ErrCredentialsCorrupt, path)
			}
			if _, dup := seen[s]; !dup {
				seen[s] = struct{}{}
				cf.Workspaces = append(cf.Workspaces, s)
			}
		}
		for key := range parsed {
			if key != "default" && key != "workspaces" {
				return nil, fmt.Errorf("%w: %s: unexpected key %q in keyring credentials file", ErrCredentialsCorrupt, path, key)
			}
		}
		if hasDefault {
			if slices.Contains(cf.Workspaces, defaultWS) {
				cf.Default = defaultWS
			} else {
				cf.Warnings = append(cf.Warnings,
					fmt.Sprintf("default workspace %q is not in the workspaces list; run `linear auth default <workspace>`", defaultWS))
			}
		}
		return cf, nil
	}

	// Check for inline plaintext keys.
	var keys []string
	for key, val := range parsed {
		if key == "default" {
			continue
		}
		s, isStr := val.(string)
		if !isStr || s == "" {
			return nil, fmt.Errorf("%w: %s: inline credential %q must be a non-empty string", ErrCredentialsCorrupt, path, key)
		}
		keys = append(keys, key)
		cf.InlineKeys[key] = s
	}
	if len(keys) > 0 {
		slices.Sort(keys)
		cf.Inline = true
		cf.Workspaces = keys
		if hasDefault {
			cf.Default = defaultWS
		}
		return cf, nil
	}
	// Empty file or only `default = "..."` with no workspaces.
	if hasDefault {
		cf.Warnings = append(cf.Warnings,
			fmt.Sprintf("default workspace %q is not in the workspaces list; run `linear auth default <workspace>`", defaultWS))
	}
	return cf, nil
}

// LockCredentials serializes changes to the inventory and associated keyring
// entries. Lock a separate inode because Save replaces the inventory atomically.
func LockCredentials(ctx context.Context, path string) (*flock.Flock, error) {
	if path == "" {
		return nil, errors.New("could not determine credentials path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock := flock.New(path+".lock", flock.SetPermissions(0o600))
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if ok, err := lock.TryLockContext(ctx, 50*time.Millisecond); !ok || err != nil {
		return nil, fmt.Errorf("cannot lock credentials: %w", err)
	}
	return lock, nil
}

// Save writes the credentials file in v1-compatible TOML format with mode 0600
// on Unix systems.
func (cf *CredentialsFile) Save() error {
	if cf.Path == "" {
		return errors.New("could not determine credentials path")
	}
	if err := os.MkdirAll(filepath.Dir(cf.Path), 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	sorted := append([]string(nil), cf.Workspaces...)
	slices.Sort(sorted)

	if cf.Inline {
		if cf.Default != "" {
			if err := writeTOMLLine(&buf, "default", cf.Default); err != nil {
				return err
			}
		}
		for _, ws := range sorted {
			secret, ok := cf.InlineKeys[ws]
			if !ok || secret == "" {
				return fmt.Errorf("missing inline secret for workspace %q", ws)
			}
			if err := writeTOMLLine(&buf, ws, secret); err != nil {
				return err
			}
		}
	} else {
		if cf.Default != "" {
			if err := writeTOMLLine(&buf, "default", cf.Default); err != nil {
				return err
			}
		}
		if sorted == nil {
			sorted = []string{}
		}
		if err := toml.NewEncoder(&buf).Encode(map[string]any{"workspaces": sorted}); err != nil {
			return err
		}
	}

	f, err := os.CreateTemp(filepath.Dir(cf.Path), ".credentials-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(buf.Bytes())
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), cf.Path)
}

func writeTOMLLine(buf *bytes.Buffer, key, value string) error {
	return toml.NewEncoder(buf).Encode(map[string]string{key: value})
}

// ResolveSecret resolves the API key for a selected workspace (or Default when
// workspace is empty). A locked/failing keyring or missing keyring entry for a
// listed workspace returns an error; callers must never silently fall back to
// another identity.
func (cf *CredentialsFile) ResolveSecret(ctx context.Context, backend Backend, workspace string) (string, string, error) {
	selected := workspace
	if selected == "" {
		selected = cf.Default
	}
	if selected == "" {
		return "", "", nil
	}
	if !slices.Contains(cf.Workspaces, selected) {
		return "", selected, fmt.Errorf("%w: workspace %q is not configured", ErrCredentialMissing, selected)
	}
	if cf.Inline {
		secret := cf.InlineKeys[selected]
		if secret == "" {
			return "", selected, fmt.Errorf("%w: empty inline credential for workspace %q", ErrCredentialMissing, selected)
		}
		return secret, selected, nil
	}
	if backend == nil {
		return "", selected, ErrUnsupported
	}
	secret, found, err := backend.Get(ctx, selected)
	if err != nil {
		return "", selected, fmt.Errorf("could not read keyring credential for workspace %q: %w", selected, err)
	}
	if !found || secret == "" {
		return "", selected, fmt.Errorf("%w: no keyring credential for workspace %q", ErrCredentialMissing, selected)
	}
	return secret, selected, nil
}
