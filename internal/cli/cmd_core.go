package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/jihuanshe/linear/internal/auth"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/keyring"
	"github.com/jihuanshe/linear/internal/output"
)

// ---------------------------------------------------------------------------
// version (offline, flat JSON object)

type VersionCmd struct{}

func (c *VersionCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, false); err != nil {
		return err
	}
	if rt.Root.JSON {
		payload := map[string]any{
			"distribution": Distribution,
			"version":      rt.Build.Version,
			"contract":     ContractVersion,
			"goVersion":    runtime.Version(),
		}
		if rt.Build.Commit != "" {
			payload["commit"] = rt.Build.Commit
		}
		if rt.Build.BuiltAt != "" {
			payload["builtAt"] = rt.Build.BuiltAt
		}
		return output.EmitJSON(rt.Stdout, payload, rt.outputOptions(false))
	}
	_, err := fmt.Fprintf(rt.Stdout, "linear %s\n", rt.Build.Version)
	return err
}

// ---------------------------------------------------------------------------
// rate-limit (omits identifier so API keys are never echoed)

type RateLimitCmd struct{}

const rateLimitQuery = `query RateLimitStatus {
  rateLimitStatus {
    kind
    limits {
      type
      allowedAmount
      remainingAmount
      requestedAmount
      period
      reset
    }
  }
}`

func (c *RateLimitCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, false); err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{Query: rateLimitQuery})
	if err != nil {
		return err
	}
	if len(raw.Errors) > 0 {
		return clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
	}
	var data struct {
		RateLimitStatus struct {
			Kind   string `json:"kind"`
			Limits []struct {
				Type            string  `json:"type"`
				AllowedAmount   float64 `json:"allowedAmount"`
				RemainingAmount float64 `json:"remainingAmount"`
				RequestedAmount float64 `json:"requestedAmount"`
				Period          float64 `json:"period"`
				Reset           float64 `json:"reset"`
			} `json:"limits"`
		} `json:"rateLimitStatus"`
	}
	if err := raw.DecodeData(&data); err != nil {
		return clierr.Wrap(clierr.GraphQLError, "Invalid rateLimitStatus response.", "", err)
	}
	// Never include `identifier` even if an upstream proxy injects it.
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"kind":   data.RateLimitStatus.Kind,
			"limits": data.RateLimitStatus.Limits,
		}, rt.outputOptions(false))
	}
	_, _ = fmt.Fprintf(rt.Stdout, "kind: %s\n", data.RateLimitStatus.Kind)
	for _, l := range data.RateLimitStatus.Limits {
		_, _ = fmt.Fprintf(rt.Stdout, "  %s: %.0f / %.0f remaining (period %.0fms)\n",
			l.Type, l.RemainingAmount, l.AllowedAmount, l.Period)
	}
	return nil
}

// ---------------------------------------------------------------------------
// auth

type AuthCmd struct {
	Login   AuthLoginCmd   `cmd:"" help:"Save a Linear API key or OAuth token for a workspace."`
	Logout  AuthLogoutCmd  `cmd:"" help:"Remove saved local credentials for a workspace."`
	List    AuthListCmd    `cmd:"" aliases:"ls" help:"List locally configured workspaces without reading secrets."`
	Default AuthDefaultCmd `cmd:"" help:"Set the default saved workspace."`
	Whoami  AuthWhoamiCmd  `cmd:"" aliases:"status" help:"Inspect the active authenticated identity and workspace."`
	Key     AuthKeyCmd     `cmd:"" help:"Print the active saved or environment credential verbatim."`
}

const whoamiQuery = `query Whoami {
  organization {
    id
    name
    urlKey
  }
  viewer {
    id
    name
    displayName
    email
    admin
    app
    active
  }
}`

type AuthWhoamiCmd struct{}

func (c *AuthWhoamiCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, false); err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{Query: whoamiQuery})
	if err != nil {
		return err
	}
	if len(raw.Errors) > 0 {
		return clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
	}
	var data struct {
		Organization map[string]any `json:"organization"`
		Viewer       map[string]any `json:"viewer"`
	}
	if err := raw.DecodeData(&data); err != nil {
		return clierr.Wrap(clierr.GraphQLError, "Invalid whoami response.", "", err)
	}
	actor := "user"
	if rt.principal.Source == auth.SourceClientCredentials {
		actor = "app"
	} else if isApp, _ := data.Viewer["app"].(bool); isApp {
		actor = "app"
	}
	var ws any
	if rt.principal.Workspace != "" {
		ws = rt.principal.Workspace
	}
	// Backfill organization from nested viewer.organization if a minimal mock only supplies viewer.
	if data.Organization == nil {
		if nested, ok := data.Viewer["organization"].(map[string]any); ok {
			data.Organization = nested
		}
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"source":       rt.principal.Source,
			"workspace":    ws,
			"actor":        actor,
			"organization": data.Organization,
			"viewer":       data.Viewer,
		}, rt.outputOptions(false))
	}
	orgKey, _ := data.Organization["urlKey"].(string)
	orgName, _ := data.Organization["name"].(string)
	vName, _ := data.Viewer["name"].(string)
	_, _ = fmt.Fprintf(rt.Stdout, "%s (%s) — %s [%s/%s]\n", orgName, orgKey, vName, actor, rt.principal.Source)
	return nil
}

type AuthKeyCmd struct{}

func (c *AuthKeyCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, false, false, true); err != nil {
		return err
	}
	if rt.Root.Output != "" || rt.Root.Spill != "" {
		return clierr.Validation(
			"`auth key` cannot write credentials via `--output` or `--spill`.",
			"Read stdout directly instead of saving credentials to disk.",
		)
	}
	p, err := rt.resolvePrincipal(true)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(rt.Stdout, p.Authorization)
	return err
}

type AuthListCmd struct{}

func (c *AuthListCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	cf, err := keyring.LoadCredentialsFile(rt.credentialsPath())
	if err != nil {
		return clierr.Auth(err.Error(), "Repair credentials.toml before inspecting saved credentials.")
	}
	for _, w := range cf.Warnings {
		_, _ = fmt.Fprintf(rt.Stderr, "Warning: %s\n", w)
	}
	ws := append([]string(nil), cf.Workspaces...)
	sort.Strings(ws)
	if ws == nil {
		ws = []string{}
	}
	storage := "keyring"
	if cf.Inline {
		storage = "plaintext"
	} else if len(ws) == 0 {
		storage = "none"
	}
	var def any
	if cf.Default != "" {
		def = cf.Default
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"default":    def,
			"storage":    storage,
			"workspaces": ws,
		}, rt.outputOptions(false))
	}
	for _, name := range ws {
		if rt.Root.Quiet {
			_, _ = fmt.Fprintln(rt.Stdout, name)
		} else if name == cf.Default {
			_, _ = fmt.Fprintf(rt.Stdout, "* %s (%s)\n", name, storage)
		} else {
			_, _ = fmt.Fprintf(rt.Stdout, "  %s (%s)\n", name, storage)
		}
	}
	return nil
}

type AuthDefaultCmd struct {
	Workspace string `arg:"" help:"Saved workspace slug to set as default."`
}

func (c *AuthDefaultCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	cf, err := keyring.LoadCredentialsFile(rt.credentialsPath())
	if err != nil {
		return clierr.Auth(err.Error(), "Repair credentials.toml before changing default workspace.")
	}
	if !slices.Contains(cf.Workspaces, c.Workspace) {
		return clierr.NotFound(
			fmt.Sprintf("Workspace %q is not in saved credentials.", c.Workspace),
			"Run `linear auth list` to see configured workspaces.",
		)
	}
	cf.Default = c.Workspace
	if err := cf.Save(); err != nil {
		return clierr.Wrap(clierr.InternalError, "Failed to save credentials file.", "", err)
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"ok":     true,
			"effect": clierr.EffectNone,
			"data":   map[string]any{"default": cf.Default},
		}, rt.outputOptions(false))
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Default workspace set to %s\n", cf.Default)
	}
	return nil
}

type AuthLogoutCmd struct {
	Workspace string `arg:"" optional:"" help:"Saved workspace slug to remove (defaults to active default)."`
}

func (c *AuthLogoutCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	cf, err := keyring.LoadCredentialsFile(rt.credentialsPath())
	if err != nil {
		return clierr.Auth(err.Error(), "Repair credentials.toml before logging out.")
	}
	target := c.Workspace
	if target == "" {
		target = cf.Default
	}
	if target == "" {
		return clierr.Validation("Specify a workspace slug to log out.", "Run `linear auth list` to see configured workspaces.")
	}
	if !slices.Contains(cf.Workspaces, target) {
		return clierr.NotFound(
			fmt.Sprintf("Workspace %q is not in saved credentials.", target),
			"Run `linear auth list` to see configured workspaces.",
		)
	}
	if !cf.Inline {
		b := rt.Backend
		if b == nil {
			var bErr error
			b, bErr = keyring.Default()
			if bErr != nil {
				return clierr.Auth(bErr.Error(), "")
			}
		}
		if err := b.Delete(rt.InflightCtx, target); err != nil {
			return clierr.Auth(fmt.Sprintf("Failed to remove keyring credential for %q: %v", target, err), "")
		}
	}
	delete(cf.InlineKeys, target)
	filtered := make([]string, 0, len(cf.Workspaces)-1)
	for _, ws := range cf.Workspaces {
		if ws != target {
			filtered = append(filtered, ws)
		}
	}
	cf.Workspaces = filtered
	if cf.Default == target {
		if len(cf.Workspaces) > 0 {
			sort.Strings(cf.Workspaces)
			cf.Default = cf.Workspaces[0]
		} else {
			cf.Default = ""
		}
	}
	if len(cf.Workspaces) == 0 {
		cf.Inline = false
	}
	if err := cf.Save(); err != nil {
		return clierr.Wrap(clierr.InternalError, "Failed to update credentials file.", "", err)
	}
	var newDef any
	if cf.Default != "" {
		newDef = cf.Default
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"ok":     true,
			"effect": clierr.EffectNone,
			"data":   map[string]any{"removed": target, "default": newDef},
		}, rt.outputOptions(false))
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Removed credentials for %s\n", target)
	}
	return nil
}

type AuthLoginCmd struct {
	KeyStdin  bool `name:"key-stdin" help:"Read API key or Bearer token from stdin non-interactively."`
	Plaintext bool `name:"plaintext" help:"Store credentials in credentials.toml instead of the OS keyring."`
}

func (c *AuthLoginCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	if !c.KeyStdin {
		return clierr.Validation(
			"Non-interactive `auth login` requires `--key-stdin`.",
			"Pipe your key via `printf '%s' \"$KEY\" | linear auth login --key-stdin`.",
		)
	}
	rawKey, err := rt.StdinGuard.Read("--key-stdin")
	if err != nil {
		return err
	}
	secret := strings.TrimSpace(string(rawKey))
	if secret == "" {
		return clierr.Validation("API key read from stdin is empty.", "")
	}
	cfg, err := rt.loadConfig()
	if err != nil {
		return err
	}
	cf, err := keyring.LoadCredentialsFile(rt.credentialsPath())
	if err != nil {
		return clierr.Auth(err.Error(), "Repair credentials.toml before logging in.")
	}
	useInline := c.Plaintext
	if !c.Plaintext && len(cf.Workspaces) > 0 {
		useInline = cf.Inline
	}
	if len(cf.Workspaces) > 0 && useInline != cf.Inline {
		return clierr.Validation(
			"Cannot mix plaintext and keyring credentials in the same credentials.toml.",
			"Log out existing workspaces first to switch storage mode, or match the existing mode.",
		)
	}

	probePrincipal := &auth.Principal{Source: auth.SourceEnv, Authorization: secret}
	probeClient := graphql.NewClient(cfg.Endpoint, probePrincipal, rt.Timeout, "jihuanshe-linear/"+rt.Build.Version, rt.DispatchCtx, rt.InflightCtx)
	raw, err := probeClient.Do(rt.InflightCtx, graphql.Request{Query: whoamiQuery})
	if err != nil {
		return err
	}
	if len(raw.Errors) > 0 {
		return clierr.New(graphql.ClassifyErrors(raw), raw.Errors[0].Message, "")
	}
	var data struct {
		Organization struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			URLKey string `json:"urlKey"`
		} `json:"organization"`
	}
	if err := raw.DecodeData(&data); err != nil || data.Organization.URLKey == "" {
		return clierr.Auth("Could not verify workspace identity for provided key.", "")
	}
	ws := data.Organization.URLKey
	if !useInline {
		b := rt.Backend
		if b == nil {
			var bErr error
			b, bErr = keyring.Default()
			if bErr != nil {
				return clierr.Auth(bErr.Error(), "Pass `--plaintext` if this environment has no system keyring.")
			}
		}
		if err := b.Set(rt.InflightCtx, ws, secret); err != nil {
			return clierr.Auth(fmt.Sprintf("Failed to store credential in OS keyring for %q: %v", ws, err), "Unlock the system keyring or pass `--plaintext`.")
		}
	} else {
		cf.InlineKeys[ws] = secret
	}
	cf.Inline = useInline
	if !slices.Contains(cf.Workspaces, ws) {
		cf.Workspaces = append(cf.Workspaces, ws)
	}
	if cf.Default == "" {
		cf.Default = ws
	}
	if err := cf.Save(); err != nil {
		return clierr.Wrap(clierr.InternalError, "Failed to save credentials file.", "", err)
	}
	storage := "keyring"
	if useInline {
		storage = "plaintext"
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"ok":     true,
			"effect": clierr.EffectNone,
			"data": map[string]any{
				"workspace":    ws,
				"default":      cf.Default,
				"storage":      storage,
				"organization": data.Organization,
			},
		}, rt.outputOptions(false))
	}
	if !rt.Root.Quiet {
		_, _ = fmt.Fprintf(rt.Stdout, "Logged in to %s (%s, %s)\n", data.Organization.Name, ws, storage)
	}
	return nil
}

// ---------------------------------------------------------------------------
// api (raw GraphQL passthrough)

type APICmd struct {
	Document      string `arg:"" optional:"" help:"GraphQL query/mutation document, or '-' to read from stdin."`
	Vars          string `name:"vars" help:"Variables as inline JSON object, @file, or '-' (stdin)."`
	OperationName string `name:"operation-name" help:"Operation name when document defines multiple operations."`
	Paginate      bool   `name:"paginate" help:"Auto-paginate a single connection using optional $after or $before."`
	Unprotected   bool   `name:"unprotected" help:"Required for mutations; forbidden for queries."`
}

func (c *APICmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, false); err != nil {
		return err
	}
	hasDoc := hasPositionalArgAfter(rt.Args, "api")
	if !hasDoc {
		return clierr.Validation("Missing GraphQL document argument.", "Pass a GraphQL query string or `-` to read from stdin.")
	}
	hasVars := hasFlag(rt.Args, "--vars")

	// Claim stdin consumers before reading anything or calling auth/network.
	if c.Document == "-" {
		if err := rt.StdinGuard.Claim("document (`-`)"); err != nil {
			return err
		}
	}
	if hasVars && c.Vars == "-" {
		if err := rt.StdinGuard.Claim("`--vars -`"); err != nil {
			return err
		}
	}

	docText := c.Document
	if c.Document == "-" {
		b, err := rt.StdinGuard.Read("document (`-`)")
		if err != nil {
			return err
		}
		docText = string(b)
	}

	op, err := graphql.ClassifyDocument(docText, c.OperationName)
	if err != nil {
		return err
	}

	if op.Kind == graphql.OpMutation && !c.Unprotected {
		return clierr.Validation(
			"Raw GraphQL mutations require `--unprotected`.",
			"Prefer dedicated write commands when available, or pass `--unprotected` explicitly.",
		)
	}
	if op.Kind == graphql.OpQuery && c.Unprotected {
		return clierr.Validation(
			"`--unprotected` cannot be used with a GraphQL query.",
			"Remove `--unprotected` when executing a read-only query.",
		)
	}

	var vars map[string]any
	if hasVars {
		v, vErr := readJSONObjectSpec("--vars", c.Vars, rt.StdinGuard)
		if vErr != nil {
			return vErr
		}
		vars = v
	}

	var pageMode graphql.PaginationMode
	if c.Paginate {
		pm, pmErr := graphql.ValidatePagination(op)
		if pmErr != nil {
			return pmErr
		}
		pageMode = pm
	}

	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}

	req := graphql.Request{
		Query:         docText,
		Variables:     vars,
		OperationName: c.OperationName,
		Op:            op,
	}

	if c.Paginate {
		merged, errRaw, pErr := client.ExecutePaginated(rt.InflightCtx, req, pageMode)
		if pErr != nil {
			if errRaw != nil {
				_ = emitRawGraphQL(rt, errRaw)
				return &rawExitError{code: clierr.As(pErr).ExitCode()}
			}
			return pErr
		}
		if errRaw != nil {
			_ = emitRawGraphQL(rt, errRaw)
			return &rawExitError{code: clierr.CodeExitStatus(graphql.ClassifyErrors(errRaw))}
		}
		return output.EmitJSON(rt.Stdout, merged, rt.outputOptions(false))
	}

	raw, err := client.Do(rt.InflightCtx, req)
	if err != nil {
		return err
	}
	if op.Kind == graphql.OpMutation {
		recordRawMutationEffect(rt, raw)
	}
	if err := emitRawGraphQL(rt, raw); err != nil {
		return err
	}
	if len(raw.Errors) > 0 {
		if op.Kind == graphql.OpMutation && rt.principal != nil && rt.principal.OAuth != nil {
			_, _ = fmt.Fprintln(rt.Stderr, rt.principal.OAuth.WriteFailureHint())
		}
		return &rawExitError{code: clierr.CodeExitStatus(graphql.ClassifyErrors(raw))}
	}
	if op.Kind == graphql.OpQuery {
		for _, path := range graphql.TruncatedConnections(raw.RawBody) {
			_, _ = fmt.Fprintf(rt.Stderr, "Note: `%s` has more pages; pass `--paginate` to fetch all pages.\n", path)
		}
	}
	return nil
}

func emitRawGraphQL(rt *Runtime, raw *graphql.RawResponse) error {
	dec := json.NewDecoder(bytes.NewReader(raw.RawBody))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return output.EmitBytes(rt.Stdout, append(raw.RawBody, '\n'), rt.outputOptions(false))
	}
	return output.EmitJSON(rt.Stdout, decoded, rt.outputOptions(false))
}

func readJSONObjectSpec(flagName, spec string, stdinGuard *output.StdinGuard) (map[string]any, error) {
	if spec == "" {
		return nil, clierr.Validation(fmt.Sprintf("%s must not be empty.", flagName), "Pass a JSON object, `@file`, or `-`.")
	}
	var raw []byte
	switch {
	case spec == "-":
		b, err := stdinGuard.Read(fmt.Sprintf("`%s -`", flagName))
		if err != nil {
			return nil, err
		}
		raw = b
	case strings.HasPrefix(spec, "@"):
		path := spec[1:]
		if path == "" {
			return nil, clierr.Validation(fmt.Sprintf("%s file path after `@` must not be empty.", flagName), "")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, clierr.Validation(fmt.Sprintf("Failed to read %s file %q: %v", flagName, path, err), "")
		}
		raw = b
	default:
		raw = []byte(spec)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, clierr.Validation(
			fmt.Sprintf("%s must be a JSON object.", flagName),
			"Provide a `{...}` JSON object (arrays, null, and scalars are rejected).",
		)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, clierr.Validation(fmt.Sprintf("Invalid JSON object in %s.", flagName), "")
	}
	// Reject trailing tokens or syntax garbage after the first JSON object.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, clierr.Validation(fmt.Sprintf("Trailing tokens after JSON object in %s.", flagName), "")
	}
	return obj, nil
}

func hasPositionalArgAfter(args []string, cmd string) bool {
	seenCmd := false
	valueFlags := map[string]bool{
		"--workspace": true, "--fields": true, "--output": true, "-o": true,
		"--spill": true, "--timeout": true, "--vars": true, "--operation-name": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return seenCmd && i+1 < len(args)
		}
		if valueFlags[a] {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			continue
		}
		if !seenCmd {
			if a == cmd {
				seenCmd = true
			}
			continue
		}
		return true
	}
	return false
}
