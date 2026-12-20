package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type gqlRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

// serveLinear starts an httptest Linear endpoint and points the CLI at it with
// an API key. handle writes the response body for each GraphQL request.
func serveLinear(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, req gqlRequest)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req gqlRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		handle(w, r, req)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("LINEAR_API_KEY", "test-key")
	t.Setenv("LINEAR_GRAPHQL_ENDPOINT", srv.URL+"/graphql")
	return srv
}

// runCLI runs the CLI in-process and returns exit code, stdout, and stderr.
func runCLI(stdin string, args ...string) (int, string, string) {
	var out, errBuf bytes.Buffer
	rc := Run(args, BuildInfo{Version: "0.0.1-g0000000"}, strings.NewReader(stdin), &out, &errBuf, false)
	return rc, out.String(), errBuf.String()
}

func useTempConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	return dir
}

// useEditor configures an external editor that overwrites the edited file with text.
func useEditor(t *testing.T, text string) {
	t.Helper()
	dir := t.TempDir()
	gitCfg := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(gitCfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", gitCfg)
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", `sh -c 'printf "%s" "$1" > "$2"' _ '`+text+`'`)
}

// writeTemp writes content into a fresh temp file and returns its path.
func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
