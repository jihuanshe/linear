// Package cli implements the Kong command tree and shared invocation
// lifecycle for jihuanshe/linear v2 (contract: 2).
package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/alecthomas/kong"
	"github.com/jihuanshe/linear/internal/auth"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/config"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/keyring"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/ui"
)

const Distribution = "jihuanshe/linear"
const ContractVersion = 2

// BuildInfo holds release metadata injected via -ldflags.
type BuildInfo struct {
	Version string
	Commit  string
	BuiltAt string
}

// Root defines global options and all canonical v2 CLI commands.
type Root struct {
	Workspace string `name:"workspace" help:"Use saved credentials for this workspace slug."`
	JSON      bool   `name:"json" short:"j" help:"Emit machine-readable JSON."`
	JSONL     bool   `name:"jsonl" help:"Emit streaming newline-delimited JSON (where supported)."`
	Quiet     bool   `name:"quiet" short:"q" help:"Emit minimal output."`
	Fields    string `name:"fields" help:"Comma-separated dot paths to project from JSON/JSONL output (relative to data or each node in enveloped responses with envelope keys kept; top-level for flat commands)."`
	Output    string `name:"output" short:"o" help:"Write output directly to this file (stdout stays empty)."`
	Spill     string `name:"spill" help:"Write output into a 0700/0600 file in this directory and print {path,bytes,sha256}."`
	Timeout   string `name:"timeout" help:"Logical request timeout duration (e.g. 30s, 2m). Default 60s."`
	ShowVer   bool   `name:"version" help:"Print linear version and exit."`

	Issue      IssueCmd      `cmd:"" help:"Read, search, create, update, and manage Linear issues."`
	Favorite   FavoriteCmd   `cmd:"" help:"List, add, and remove issue and project favorites."`
	Project    ProjectCmd    `cmd:"" help:"List, inspect, and update projects."`
	Initiative InitiativeCmd `cmd:"" help:"List, inspect, and update initiatives."`
	Document   DocumentCmd   `cmd:"" help:"List, inspect, create, and update documents."`
	Team       TeamCmd       `cmd:"" help:"List teams and workflow states."`
	User       UserCmd       `cmd:"" help:"List workspace users."`
	Label      LabelCmd      `cmd:"" help:"List issue labels."`
	Auth       AuthCmd       `cmd:"" help:"Manage credentials and inspect active identity."`
	Schema     SchemaCmd     `cmd:"" outputs:"raw,text,json" help:"Inspect the embedded Linear GraphQL schema."`
	API        APICmd        `cmd:"" outputs:"json" writes:"true" help:"Execute a raw GraphQL query or mutation."`
	Guide      GuideCmd      `cmd:"" outputs:"text,json" help:"Read embedded Linear CLI workflow guides."`
	Usage      UsageCmd      `cmd:"" outputs:"text,json" help:"Inspect live command capability metadata."`
	Upload     UploadCmd     `cmd:"" outputs:"text,json,quiet" writes:"true" help:"Upload a local file via presigned URL."`
	Download   DownloadCmd   `cmd:"" outputs:"text,json,quiet" help:"Download a Linear-hosted asset."`
	Version    VersionCmd    `cmd:"" outputs:"text,json" help:"Show CLI version and contract metadata."`
	RateLimit  RateLimitCmd  `cmd:"rate-limit" outputs:"text,json" help:"Inspect current API rate-limit status (omits identifier)."`
}

// Runtime holds per-invocation I/O, lifecycle contexts, and resolved clients.
type Runtime struct {
	Build       BuildInfo
	Args        []string
	Cwd         string
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
	StdoutTTY   bool
	StdinGuard  *output.StdinGuard
	BaseEnv     config.EnvLookup
	Backend     keyring.Backend
	Root        *Root
	KongApp     *kong.Node
	flags       map[string]bool // long names of flags given on the command line
	Timeout     time.Duration
	Fields      []string
	DispatchCtx context.Context
	InflightCtx context.Context

	cfg         *config.Config
	dotEnv      map[string]string
	principal   *auth.Principal
	client      *graphql.Client
	effect      clierr.Effect
	jsonMode    bool
	debug       bool
	rawStdout   io.Writer
	captureOut  *bytes.Buffer
	diskHandled bool
}

func (rt *Runtime) realStdout() io.Writer {
	if rt.rawStdout != nil {
		return rt.rawStdout
	}
	return rt.Stdout
}

func (rt *Runtime) sanitizeLine(s string) string {
	return ui.NewStyle(rt.StdoutTTY).SanitizeLine(s)
}

func (rt *Runtime) enableOutputCapture() {
	if rt.Root.Output == "" && rt.Root.Spill == "" {
		return
	}
	rt.captureOut = &bytes.Buffer{}
	rt.Stdout = rt.captureOut
}

func (rt *Runtime) flushCapturedOutput() error {
	if rt.captureOut == nil {
		return nil
	}
	if rt.diskHandled {
		if rt.captureOut.Len() > 0 {
			_, err := rt.rawStdout.Write(rt.captureOut.Bytes())
			return err
		}
		return nil
	}
	return output.EmitBytes(rt.rawStdout, rt.captureOut.Bytes(), output.Options{
		Pretty:     rt.StdoutTTY,
		OutputPath: rt.Root.Output,
		SpillDir:   rt.Root.Spill,
		SpillExt:   ".txt",
	})
}

func (rt *Runtime) recordEffect(eff clierr.Effect) {
	rt.effect = clierr.MergeEffect(rt.effect, eff)
}

func (rt *Runtime) outputOptions(disallowDisk bool) output.Options {
	if !disallowDisk && (rt.Root.Output != "" || rt.Root.Spill != "") {
		rt.diskHandled = true
	}
	return output.Options{
		Pretty:       rt.StdoutTTY,
		Fields:       rt.Fields,
		OutputPath:   rt.Root.Output,
		SpillDir:     rt.Root.Spill,
		DisallowDisk: disallowDisk,
	}
}

func (rt *Runtime) mergedEnv(key string) (string, bool) {
	if v, ok := rt.BaseEnv(key); ok {
		return v, true
	}
	if rt.dotEnv != nil {
		if v, ok := rt.dotEnv[key]; ok {
			return v, true
		}
	}
	return "", false
}

func (rt *Runtime) loadConfig() (*config.Config, error) {
	if rt.cfg != nil {
		return rt.cfg, nil
	}
	cfg, dotEnv, err := config.Load(rt.Cwd, rt.BaseEnv)
	if err != nil {
		return nil, err
	}
	rt.cfg = cfg
	rt.dotEnv = dotEnv
	rt.debug = cfg.Debug
	return cfg, nil
}

func (rt *Runtime) resolvePrincipal(forDisplay bool) (*auth.Principal, error) {
	if !forDisplay && rt.principal != nil {
		return rt.principal, nil
	}
	cfg, err := rt.loadConfig()
	if err != nil {
		return nil, err
	}
	p, err := auth.Resolve(rt.InflightCtx, auth.Options{
		Env:             rt.mergedEnv,
		CredentialsPath: rt.credentialsPath(),
		CLIWorkspace:    rt.Root.Workspace,
		HasCLIWorkspace: rt.flagSet("workspace"),
		ConfigWorkspace: cfg.Workspace,
		Endpoint:        cfg.Endpoint,
		Backend:         rt.Backend,
		DispatchCtx:     rt.DispatchCtx,
		ForDisplay:      forDisplay,
	})
	if err != nil {
		return nil, err
	}
	if p.Source == auth.SourceSharedReadOnly && cfg.Endpoint != config.DefaultGraphQLEndpoint {
		if _, explicit := rt.BaseEnv("LINEAR_GRAPHQL_ENDPOINT"); !explicit {
			return nil, clierr.Auth("Cannot send shared credentials to an endpoint from .env.", "Remove LINEAR_GRAPHQL_ENDPOINT from .env.")
		}
	}
	if !forDisplay {
		rt.principal = p
	}
	return p, nil
}

func (rt *Runtime) graphqlClient() (*graphql.Client, error) {
	if rt.client != nil {
		return rt.client, nil
	}
	cfg, err := rt.loadConfig()
	if err != nil {
		return nil, err
	}
	p, err := rt.resolvePrincipal(false)
	if err != nil {
		return nil, err
	}
	ua := fmt.Sprintf("jihuanshe-linear/%s", rt.Build.Version)
	rt.client = graphql.NewClient(cfg.Endpoint, p, rt.Timeout, ua, rt.DispatchCtx, rt.InflightCtx)
	return rt.client, nil
}

func (rt *Runtime) credentialsPath() string {
	return keyring.CredentialsPath(runtime.GOOS, func(k string) string {
		v, _ := rt.BaseEnv(k)
		return v
	})
}

func (rt *Runtime) validateGlobalFlags() error {
	modeCount := 0
	if rt.Root.JSON {
		modeCount++
	}
	if rt.Root.JSONL {
		modeCount++
	}
	if rt.Root.Quiet {
		modeCount++
	}
	if modeCount > 1 {
		return clierr.Validation(
			"Flags `--json`, `--jsonl`, and `--quiet` are mutually exclusive.",
			"Specify at most one output mode flag.",
		)
	}
	if rt.flagSet("output") && strings.TrimSpace(rt.Root.Output) == "" {
		return clierr.Validation("`--output` must not be empty.", "Provide a destination file path.")
	}
	if rt.flagSet("spill") && strings.TrimSpace(rt.Root.Spill) == "" {
		return clierr.Validation("`--spill` must not be empty.", "Provide a destination directory path.")
	}
	if rt.Root.Output != "" && rt.Root.Spill != "" {
		return clierr.Validation("Cannot combine `--output` and `--spill`.", "Choose one output target.")
	}
	if rt.flagSet("fields") {
		if !rt.jsonMode {
			return clierr.Validation(
				"`--fields` can only be used with JSON output (`--json` or `--jsonl`).",
				"Add `--json` (or `--jsonl` for lists) or remove `--fields`.",
			)
		}
		fields, err := output.ParseFields(rt.Root.Fields)
		if err != nil {
			return err
		}
		rt.Fields = fields
	}
	if rt.Root.Timeout != "" {
		d, err := time.ParseDuration(rt.Root.Timeout)
		if err != nil || d <= 0 {
			return clierr.Validation(
				fmt.Sprintf("Invalid `--timeout` duration %q.", rt.Root.Timeout),
				"Use a positive Go duration such as `30s` or `2m`.",
			)
		}
		rt.Timeout = d
	}
	return nil
}

// Run executes the CLI and returns the POSIX exit code. It installs dual-context
// SIGINT/SIGTERM handling so new dispatches stop while in-flight receipts finish
// and temporary OAuth tokens are revoked before exiting.
func Run(args []string, build BuildInfo, stdin io.Reader, stdout, stderr io.Writer, stdoutTTY bool) int {
	if build.Version == "" {
		build.Version = "0.0.0-dev"
	}
	// Fast offline path for root `--version` matching `install.sh` (`linear <tag>`).
	if len(args) == 1 && args[0] == "--version" {
		_, _ = fmt.Fprintf(stdout, "linear %s\n", build.Version)
		return 0
	}

	var sigCode atomic.Int32
	dispatchBase, cancelDispatch := context.WithCancel(context.Background())
	defer cancelDispatch()
	dispatchCtx := graphql.WithSignalCode(dispatchBase, func() int {
		return int(sigCode.Load())
	})
	inflightCtx, cancelInflight := context.WithCancel(context.Background())
	defer cancelInflight()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	signalDone := make(chan struct{})
	defer func() {
		signal.Stop(sigCh)
		close(signalDone)
	}()
	go func() {
		for {
			select {
			case <-signalDone:
				return
			case sig := <-sigCh:
				code := int32(130)
				if sig == syscall.SIGTERM {
					code = 143
				}
				sigCode.CompareAndSwap(0, code)
				cancelDispatch()
			}
		}
	}()

	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}

	wantJSON := wantsJSONFromArgs(args)
	debugEnv, _ := os.LookupEnv("LINEAR_DEBUG")
	debug := debugEnv == "1" || strings.EqualFold(debugEnv, "true")

	root := &Root{}
	var helpBuf bytes.Buffer
	var kongExited bool
	var kongExitCode int

	parser, pErr := kong.New(
		root,
		kong.Name("linear"),
		kong.Description("Linear CLI v2 for humans, AI agents, and unattended automation."),
		kong.Writers(&helpBuf, &helpBuf),
		kong.Exit(func(code int) {
			kongExited = true
			kongExitCode = code
			panic(kongExitSentinel{})
		}),
		kong.ConfigureHelp(kong.HelpOptions{Compact: true}),
	)
	if pErr != nil {
		_, _ = fmt.Fprintf(stderr, "Error [InternalError]: %v\n", pErr)
		return 1
	}

	newRuntime := func(kc *kong.Context, jsonMode bool) *Runtime {
		return &Runtime{
			Build:       build,
			Args:        args,
			Cwd:         cwd,
			Stdin:       stdin,
			Stdout:      stdout,
			Stderr:      stderr,
			StdoutTTY:   stdoutTTY,
			StdinGuard:  output.NewStdinGuard(stdin),
			BaseEnv:     os.LookupEnv,
			Root:        root,
			KongApp:     parser.Model.Node,
			flags:       givenFlags(kc),
			Timeout:     graphql.DefaultTimeout,
			DispatchCtx: dispatchCtx,
			InflightCtx: inflightCtx,
			effect:      clierr.EffectNone,
			jsonMode:    jsonMode,
			debug:       debug,
			rawStdout:   stdout,
		}
	}

	normalizedArgs := normalizeLiteralFlagValues(args, modelFlags(parser.Model.Node))
	var kctx *kong.Context
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(kongExitSentinel); !ok {
					panic(r)
				}
			}
		}()
		kctx, pErr = parser.Parse(normalizedArgs)
	}()

	if kongExited {
		if kongExitCode == 0 {
			_, _ = stdout.Write(helpBuf.Bytes())
		} else {
			_, _ = stderr.Write(helpBuf.Bytes())
		}
		return kongExitCode
	}

	runVersionFlag := func(kc *kong.Context) int {
		rt := newRuntime(kc, root.JSON || root.JSONL)
		if gErr := rt.validateGlobalFlags(); gErr != nil {
			return emitError(stdout, stderr, clierr.As(gErr), rt.jsonMode, stdoutTTY, debug)
		}
		if sErr := requireSupportedOutput(rt, true, false, false); sErr != nil {
			return emitError(stdout, stderr, clierr.As(sErr), rt.jsonMode, stdoutTTY, debug)
		}
		rt.enableOutputCapture()
		err := (&VersionCmd{}).Run(rt)
		if err == nil {
			err = rt.flushCapturedOutput()
		}
		if err != nil {
			return emitError(stdout, stderr, clierr.As(err), rt.jsonMode, stdoutTTY, debug)
		}
		return 0
	}

	if pErr != nil {
		var pe *kong.ParseError
		if errors.As(pErr, &pe) {
			if root.ShowVer && (strings.HasPrefix(pErr.Error(), "expected one of ") || strings.HasPrefix(pErr.Error(), "expected \"")) {
				return runVersionFlag(pe.Context)
			}
			if strings.HasPrefix(pErr.Error(), "expected one of ") {
				groupPath := selectedGroupPath(pe.Context)
				rt := newRuntime(pe.Context, root.JSON || root.JSONL)
				if gErr := rt.validateGlobalFlags(); gErr != nil {
					return emitError(stdout, stderr, clierr.As(gErr), rt.jsonMode, stdoutTTY, debug)
				}
				if sErr := requireSupportedOutput(rt, true, false, false); sErr != nil {
					return emitError(stdout, stderr, clierr.As(sErr), rt.jsonMode, stdoutTTY, debug)
				}
				rt.enableOutputCapture()
				err := emitUsageForPath(rt, groupPath)
				if err == nil {
					err = rt.flushCapturedOutput()
				}
				if err != nil {
					return emitError(stdout, stderr, clierr.As(err), rt.jsonMode, stdoutTTY, debug)
				}
				return 0
			}
		}
		ce := clierr.Validation(pErr.Error(), "Run `linear --help` or `<command> --help` to see valid usage.")
		return emitError(stdout, stderr, ce, wantJSON, stdoutTTY, debug)
	}

	if root.ShowVer {
		return runVersionFlag(kctx)
	}

	rawAPI := isRawAPICommand(kctx.Command())
	rt := newRuntime(kctx, root.JSON || root.JSONL || rawAPI)
	capability := leafCapability(kctx.Selected())
	if capability.Writes && (!rawAPI || root.API.Unprotected) {
		// Let a broken pipe return a write error so the exit code still reflects
		// the mutation, even if the pipe closes while printing an error receipt.
		pipe := make(chan os.Signal, 1)
		signal.Notify(pipe, syscall.SIGPIPE)
		defer signal.Stop(pipe)
	}

	if gErr := rt.validateGlobalFlags(); gErr != nil {
		return emitError(stdout, stderr, clierr.As(gErr), rt.jsonMode, stdoutTTY, rt.debug)
	}
	// Reject output modes the selected command does not offer before any side effect.
	modes := capability.OutputModes
	if err := requireSupportedOutput(rt, slices.Contains(modes, "json"), slices.Contains(modes, "jsonl"), slices.Contains(modes, "quiet")); err != nil {
		return emitError(stdout, stderr, clierr.As(err), rt.jsonMode, stdoutTTY, rt.debug)
	}
	if len(rt.Fields) > 0 && isEnvelopedCommand(kctx.Selected()) {
		if err := output.ValidateEnvelopedFields(rt.Fields); err != nil {
			return emitError(stdout, stderr, clierr.As(err), rt.jsonMode, stdoutTTY, rt.debug)
		}
	}

	if nodePath(kctx.Selected()) != "linear download" {
		rt.enableOutputCapture()
	}
	runErr := kctx.Run(rt)
	if runErr == nil {
		runErr = rt.flushCapturedOutput()
	}

	// Always revoke temporary OAuth tokens on exit (success, failure, or signal).
	var revokeErr error
	if rt.principal != nil {
		revokeErr = rt.principal.Close()
		if revokeErr != nil {
			_, _ = fmt.Fprintln(stderr, "OAuth token revocation failed; the temporary token may still be active. Rotate the application's client secret in Linear to invalidate its tokens.")
		}
	}

	if runErr != nil {
		if rawExit, ok := errors.AsType[*rawExitError](runErr); ok {
			// Raw GraphQL envelope or batch receipts were already written to stdout.
			code := rawExit.code
			if revokeErr != nil && code == 0 {
				code = 4
			}
			return clierr.EffectExitCode(rt.effect, code)
		}
		ce := clierr.As(runErr)
		ce.Effect = clierr.MergeEffect(ce.Effect, rt.effect)
		return emitError(stdout, stderr, ce, rt.jsonMode, stdoutTTY, rt.debug)
	}
	if revokeErr != nil {
		return clierr.EffectExitCode(rt.effect, 4)
	}
	if code := int(sigCode.Load()); code != 0 {
		return clierr.EffectExitCode(rt.effect, code)
	}
	return 0
}

type kongExitSentinel struct{}

type rawExitError struct {
	code int
}

func (e *rawExitError) Error() string {
	return fmt.Sprintf("exit %d", e.code)
}

func emitError(stdout, stderr io.Writer, ce *clierr.Error, jsonMode, pretty, debug bool) int {
	// Failure receipts never spill to disk; write exactly one JSON envelope to stdout.
	if jsonMode {
		if data, err := output.MarshalJSON(ce.Envelope(), pretty); err == nil {
			_, _ = stdout.Write(data)
		}
	}
	_, _ = io.WriteString(stderr, ce.FormatStderr(debug))
	return ce.ExitCode()
}

func wantsJSONFromArgs(args []string) bool {
	if slices.Contains(args, "--json") || slices.Contains(args, "-j") || slices.Contains(args, "--jsonl") {
		return true
	}
	// `linear api ...` always emits JSON on stdout (including validation errors).
	for _, a := range args {
		if a == "--help" || a == "-h" {
			return false
		}
		if !strings.HasPrefix(a, "-") {
			return a == "api"
		}
	}
	return false
}

func selectedGroupPath(kctx *kong.Context) []string {
	if kctx == nil {
		return nil
	}
	var out []string
	for _, p := range kctx.Path {
		if p.Command != nil {
			out = append(out, p.Command.Name)
		}
	}
	return out
}

func isRawAPICommand(cmd string) bool {
	return cmd == "api" || strings.HasPrefix(cmd, "api ")
}

// normalizeLiteralFlagValues folds `<flag> <val>` into `<flag>=<val>` for prose
// and literal text flags when `<val>` starts with `-` (e.g. Markdown bullet
// lists `- item` or thematic breaks `---`) so Kong does not misread prose as a
// short flag. Known CLI flags (e.g. `--json`, `-j`, `--help`) are never swallowed.
func normalizeLiteralFlagValues(args []string, knownFlags map[string]bool) []string {
	literalFlags := map[string]bool{
		"--body":        true,
		"--title":       true,
		"--description": true,
		"--content":     true,
		"--replace-old": true,
		"--replace-new": true,
		"--quoted-text": true,
		"--estimate":    true,
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		if literalFlags[a] && i+1 < len(args) {
			next := args[i+1]
			if strings.HasPrefix(next, "-") && next != "-" {
				flagPart, _, _ := strings.Cut(next, "=")
				if !knownFlags[flagPart] {
					out = append(out, a+"="+next)
					i++
					continue
				}
			}
		}
		out = append(out, a)
	}
	return out
}

// modelFlags returns every `--long` and `-s` flag spelling declared anywhere in
// the Kong command tree.
func modelFlags(n *kong.Node) map[string]bool {
	flags := map[string]bool{}
	var walk func(*kong.Node)
	walk = func(n *kong.Node) {
		for _, f := range n.Flags {
			flags["--"+f.Name] = true
			if f.Short != 0 {
				flags["-"+string(f.Short)] = true
			}
		}
		for _, ch := range n.Children {
			walk(ch)
		}
	}
	walk(n)
	return flags
}

// givenFlags returns the long names of the flags Kong parsed from the command
// line. Defaults and environment values are not included, so a flag set to its
// zero value (`--limit 0`, `--title=`, `-p0`) still counts as given.
func givenFlags(kctx *kong.Context) map[string]bool {
	flags := map[string]bool{}
	if kctx == nil {
		return flags
	}
	for _, p := range kctx.Path {
		if p.Flag != nil {
			flags[p.Flag.Name] = true
		}
	}
	return flags
}

// flagSet reports whether the flag with this long name was given.
func (rt *Runtime) flagSet(name string) bool { return rt.flags[name] }

func isEnvelopedCommand(n *kong.Node) bool {
	switch nodePath(n) {
	case "linear version",
		"linear rate-limit",
		"linear auth login",
		"linear auth logout",
		"linear auth default",
		"linear auth whoami",
		"linear auth list",
		"linear auth key",
		"linear schema",
		"linear guide",
		"linear usage",
		"linear download",
		"linear api":
		return false
	default:
		return true
	}
}

func requireSupportedOutput(rt *Runtime, allowJSON, allowJSONL, allowQuiet bool) error {
	if rt.Root.JSON && !allowJSON {
		return clierr.Validation(
			"This command does not support `--json`.",
			"Omit `--json` to read this command's native output.",
		)
	}
	if rt.Root.JSONL && !allowJSONL {
		suggestion := "Use `--json` or omit `--jsonl`."
		if !allowJSON {
			suggestion = "Omit `--jsonl` to read this command's native output."
		}
		return clierr.Validation(
			"This command does not support `--jsonl`.",
			suggestion,
		)
	}
	if rt.Root.Quiet && !allowQuiet {
		return clierr.Validation(
			"This command does not support `--quiet`.",
			"Omit `--quiet`.",
		)
	}
	return nil
}
