// Package config loads project/user linear.toml configuration, optional .env
// defaults, and runtime environment variables. Offline discovery commands
// (version, --help, --version) must not call Load.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/jihuanshe/linear/internal/clierr"
)

const DefaultGraphQLEndpoint = "https://api.linear.app/graphql"

// Config holds merged non-secret configuration values.
type Config struct {
	Workspace             string
	TeamKey               string
	IssueSort             string
	IssueCreateAssignSelf string
	Endpoint              string
	Now                   *time.Time
	Debug                 bool
}

// EnvLookup resolves an environment variable with explicit presence tracking.
type EnvLookup func(string) (string, bool)

// Load reads .env (without overriding already-set env vars), validates user and
// project TOML configs, rejects legacy project `linear.toml` and `api_key` keys,
// and validates `LINEAR_NOW`.
func Load(cwd string, env EnvLookup) (*Config, map[string]string, error) {
	dotEnv, err := readDotEnv(filepath.Join(cwd, ".env"))
	if err != nil {
		return nil, nil, err
	}
	lookup := func(key string) (string, bool) {
		if v, ok := env(key); ok {
			return v, true
		}
		if v, ok := dotEnv[key]; ok {
			return v, true
		}
		return "", false
	}

	userMap, err := readConfigFile(userConfigPath(runtime.GOOS, lookup))
	if err != nil {
		return nil, nil, err
	}
	projPath, err := findProjectConfig(cwd)
	if err != nil {
		return nil, nil, err
	}
	projMap, err := readConfigFile(projPath)
	if err != nil {
		return nil, nil, err
	}

	pick := func(envKey, tomlKey string) (string, error) {
		if v, ok := lookup(envKey); ok {
			return v, nil
		}
		if raw, ok := projMap[tomlKey]; ok {
			s, isStr := raw.(string)
			if !isStr || strings.TrimSpace(s) == "" {
				return "", clierr.Validation(fmt.Sprintf("Invalid %q value in %s.", tomlKey, projPath), "Set it to a non-empty string.")
			}
			return s, nil
		}
		if raw, ok := userMap[tomlKey]; ok {
			s, isStr := raw.(string)
			if !isStr || strings.TrimSpace(s) == "" {
				return "", clierr.Validation(fmt.Sprintf("Invalid %q value in user linear.toml.", tomlKey), "Set it to a non-empty string.")
			}
			return s, nil
		}
		return "", nil
	}

	ws, err := pick("LINEAR_WORKSPACE", "workspace")
	if err != nil {
		return nil, nil, err
	}
	teamKey, err := pick("LINEAR_TEAM_KEY", "team_key")
	if err != nil {
		return nil, nil, err
	}
	issueSort, err := pick("LINEAR_ISSUE_SORT", "issue_sort")
	if err != nil {
		return nil, nil, err
	}
	if issueSort != "" && issueSort != "manual" && issueSort != "priority" && issueSort != "created" && issueSort != "updated" && issueSort != "state" {
		return nil, nil, clierr.Validation(
			fmt.Sprintf("Invalid issue_sort value %q.", issueSort),
			"Use one of: manual, priority, created, updated, state.",
		)
	}
	assignSelf, err := pick("LINEAR_ISSUE_CREATE_ASSIGN_SELF", "issue_create_assign_self")
	if err != nil {
		return nil, nil, err
	}
	assignSelf = strings.ToLower(strings.TrimSpace(assignSelf))
	if assignSelf != "" && assignSelf != "always" && assignSelf != "never" && assignSelf != "auto" {
		return nil, nil, clierr.Validation(
			fmt.Sprintf("Invalid issue_create_assign_self value %q.", assignSelf),
			"Use `always`, `never`, or `auto`.",
		)
	}

	endpoint := DefaultGraphQLEndpoint
	if ep, ok := lookup("LINEAR_GRAPHQL_ENDPOINT"); ok {
		if strings.TrimSpace(ep) == "" {
			return nil, nil, clierr.Validation("LINEAR_GRAPHQL_ENDPOINT must not be empty.", "")
		}
		endpoint = strings.TrimSpace(ep)
	}

	var now *time.Time
	if rawNow, ok := lookup("LINEAR_NOW"); ok {
		parsed, pErr := parseISO8601WithZone(rawNow)
		if pErr != nil {
			return nil, nil, clierr.Validation(
				fmt.Sprintf("Invalid LINEAR_NOW timestamp %q.", rawNow),
				"Use an ISO 8601 / RFC 3339 timestamp with timezone, e.g. 2026-01-01T00:00:00Z.",
			)
		}
		now = &parsed
	}

	debugVal, _ := lookup("LINEAR_DEBUG")
	return &Config{
		Workspace:             ws,
		TeamKey:               teamKey,
		IssueSort:             issueSort,
		IssueCreateAssignSelf: assignSelf,
		Endpoint:              endpoint,
		Now:                   now,
		Debug:                 debugVal == "1" || strings.EqualFold(debugVal, "true"),
	}, dotEnv, nil
}

func parseISO8601WithZone(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, errors.New("empty timestamp")
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

func userConfigPath(goos string, lookup EnvLookup) string {
	if goos == "windows" {
		if appData, ok := lookup("APPDATA"); ok && appData != "" {
			return filepath.Join(appData, "linear", "linear.toml")
		}
		return ""
	}
	if xdg, ok := lookup("XDG_CONFIG_HOME"); ok && xdg != "" {
		return filepath.Join(xdg, "linear", "linear.toml")
	}
	if home, ok := lookup("HOME"); ok && home != "" {
		return filepath.Join(home, ".config", "linear", "linear.toml")
	}
	return ""
}

func findProjectConfig(cwd string) (string, error) {
	dir := cwd
	for {
		legacy := filepath.Join(dir, "linear.toml")
		if _, err := os.Stat(legacy); err == nil {
			return "", clierr.Validation(
				fmt.Sprintf("Unsupported project config filename %s.", legacy),
				"Move non-secret settings to `.linear.toml` or `.config/linear.toml` and remove `linear.toml`.",
			)
		}
		for _, rel := range []string{".linear.toml", filepath.Join(".config", "linear.toml")} {
			cand := filepath.Join(dir, rel)
			if _, err := os.Stat(cand); err == nil {
				return cand, nil
			}
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return "", nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		dir = parent
	}
}

func readConfigFile(path string) (map[string]any, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, clierr.Wrap(clierr.ValidationError, fmt.Sprintf("Failed to read config file %s.", path), "", err)
	}
	var m map[string]any
	if err := toml.Unmarshal(raw, &m); err != nil {
		return nil, clierr.Wrap(clierr.ValidationError, fmt.Sprintf("Failed to parse config file %s.", path), "Fix the TOML syntax error.", err)
	}
	if _, hasKey := m["api_key"]; hasKey {
		return nil, clierr.Validation(
			fmt.Sprintf("Config file %s must not store `api_key`.", path),
			"Run `linear auth login` to save credentials and remove `api_key` from the TOML file.",
		)
	}
	return m, nil
}

func readDotEnv(path string) (map[string]string, error) {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return out, nil
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		out[key] = val
	}
	return out, nil
}
