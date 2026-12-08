package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/alecthomas/kong"
	guideassets "github.com/jihuanshe/linear/docs/guides"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/schemautil"
	"github.com/jihuanshe/linear/internal/ui"
)

// ---------------------------------------------------------------------------
// schema (4 leaves: dump, type, search, field)

type SchemaCmd struct {
	Dump   SchemaDumpCmd   `cmd:"" help:"Print the embedded GraphQL schema SDL (or fetch --live)."`
	Type   SchemaTypeCmd   `cmd:"" help:"Inspect a GraphQL type definition offline."`
	Search SchemaSearchCmd `cmd:"" help:"Search GraphQL type and field names offline."`
	Field  SchemaFieldCmd  `cmd:"" help:"Inspect a single Type.field signature offline."`
}

type SchemaDumpCmd struct {
	Live            bool `name:"live" help:"Fetch schema via GraphQL introspection instead of the embedded snapshot."`
	Unauthenticated bool `name:"unauthenticated" help:"Send --live introspection without an Authorization header."`
}

func (c *SchemaDumpCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, false, false, false); err != nil {
		return err
	}
	if c.Unauthenticated && !c.Live {
		return clierr.Validation("`--unauthenticated` requires `--live`.", "")
	}
	if !c.Live {
		return output.EmitBytes(rt.Stdout, []byte(schemautil.RawSDL()), rt.outputOptions(false))
	}
	var rawData json.RawMessage
	if c.Unauthenticated {
		cfg, err := rt.loadConfig()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(rt.DispatchCtx, rt.Timeout)
		defer cancel()
		body, _ := json.Marshal(map[string]any{"query": schemautil.IntrospectionQuery})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Endpoint, bytes.NewReader(body))
		if err != nil {
			return clierr.Wrap(clierr.NetworkError, "Failed to build introspection request.", "", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", fmt.Sprintf("jihuanshe-linear/%s", rt.Build.Version))
		hc := &http.Client{
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, err := hc.Do(req)
		if err != nil {
			return clierr.Wrap(clierr.NetworkError, fmt.Sprintf("Introspection request failed: %v", err), "", err)
		}
		defer resp.Body.Close()
		respBytes, err := io.ReadAll(resp.Body)
		if err != nil {
			return clierr.Wrap(clierr.NetworkError, fmt.Sprintf("Failed to read introspection response: %v", err), "", err)
		}
		if resp.StatusCode >= 400 {
			code := clierr.NetworkError
			if resp.StatusCode == 401 || resp.StatusCode == 403 {
				code = clierr.AuthError
			} else if resp.StatusCode == 429 {
				code = clierr.RateLimited
			}
			return clierr.New(code, fmt.Sprintf("Introspection failed with HTTP %d.", resp.StatusCode), "")
		}
		var env struct {
			Data   json.RawMessage `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(respBytes, &env); err != nil {
			return clierr.Wrap(clierr.GraphQLError, "Invalid introspection JSON.", "", err)
		}
		if len(env.Errors) > 0 {
			return clierr.New(clierr.GraphQLError, env.Errors[0].Message, "")
		}
		rawData = env.Data
	} else {
		client, err := rt.graphqlClient()
		if err != nil {
			return err
		}
		raw, err := queryExec(rt.InflightCtx, client, schemautil.IntrospectionQuery, nil)
		if err != nil {
			return err
		}
		var wrap struct {
			Schema json.RawMessage `json:"__schema"`
		}
		if err := raw.DecodeData(&wrap); err != nil || len(wrap.Schema) == 0 {
			return clierr.New(clierr.GraphQLError, "Introspection response missing `__schema`.", "")
		}
		sdl, err := schemautil.RenderIntrospectionSDL(wrap.Schema)
		if err != nil {
			return clierr.Wrap(clierr.GraphQLError, fmt.Sprintf("Failed to render introspection SDL: %v", err), "", err)
		}
		return output.EmitBytes(rt.Stdout, []byte(sdl), rt.outputOptions(false))
	}
	var wrap struct {
		Schema json.RawMessage `json:"__schema"`
	}
	if err := json.Unmarshal(rawData, &wrap); err != nil || len(wrap.Schema) == 0 {
		return clierr.New(clierr.GraphQLError, "Introspection response missing `__schema`.", "")
	}
	sdl, err := schemautil.RenderIntrospectionSDL(wrap.Schema)
	if err != nil {
		return clierr.Wrap(clierr.GraphQLError, fmt.Sprintf("Failed to render introspection SDL: %v", err), "", err)
	}
	return output.EmitBytes(rt.Stdout, []byte(sdl), rt.outputOptions(false))
}

type SchemaTypeCmd struct {
	Name string `arg:"" help:"GraphQL type name (e.g. Issue, IssueFilter)."`
}

func (c *SchemaTypeCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, false); err != nil {
		return err
	}
	doc, text, err := schemautil.TypeInfo(c.Name)
	if err != nil {
		return err
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, doc, rt.outputOptions(false))
	}
	return output.EmitBytes(rt.Stdout, []byte(text), rt.outputOptions(false))
}

type SchemaSearchCmd struct {
	Pattern string `arg:"" help:"Case-insensitive substring to match type or field names."`
	Limit   int    `name:"limit" default:"50" help:"Maximum matches to return."`
}

func (c *SchemaSearchCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, false); err != nil {
		return err
	}
	if hasFlag(rt.Args, "--limit") && c.Limit <= 0 {
		return clierr.Validation("`--limit` must be a positive integer.", "")
	}
	matches, err := schemautil.Search(c.Pattern, c.Limit)
	if err != nil {
		return err
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"pattern": c.Pattern,
			"matches": matches,
		}, rt.outputOptions(false))
	}
	s := ui.NewStyle(rt.StdoutTTY)
	rows := make([][]string, 0, len(matches))
	for _, m := range matches {
		if m["match"] == "type" {
			rows = append(rows, []string{"type", strField(m, "name"), strField(m, "kind")})
		} else {
			rows = append(rows, []string{"field", strField(m, "parentType") + "." + strField(m, "name"), strField(m, "type")})
		}
	}
	s.RenderTable(rt.Stdout, []string{"MATCH", "NAME", "TYPE / KIND"}, rows, []int{8, 44, 32})
	return nil
}

type SchemaFieldCmd struct {
	Ref string `arg:"" help:"Type.field reference (e.g. Query.issues)."`
}

func (c *SchemaFieldCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, false); err != nil {
		return err
	}
	doc, text, err := schemautil.FieldInfo(c.Ref)
	if err != nil {
		return err
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, doc, rt.outputOptions(false))
	}
	return output.EmitBytes(rt.Stdout, []byte(text), rt.outputOptions(false))
}

// ---------------------------------------------------------------------------
// guide (1 leaf)

type GuideCmd struct {
	Name    string `arg:"" optional:"" help:"Guide name to read."`
	List    bool   `name:"list" help:"List bundled guides and exit 0."`
	TOC     bool   `name:"toc" help:"Show section headings for a guide."`
	Section string `name:"section" help:"Show only the named Markdown heading section."`
}

type bundledGuide struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Commands    []string `json:"commands"`
	Body        string   `json:"-"`
	TOC         []string `json:"-"`
}

func loadBundledGuides() ([]bundledGuide, error) {
	entries, err := guideassets.Files.ReadDir(".")
	if err != nil {
		return nil, clierr.Wrap(clierr.InternalError, "Failed to read embedded guides.", "", err)
	}
	var out []bundledGuide
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		raw, err := guideassets.Files.ReadFile(e.Name())
		if err != nil {
			return nil, clierr.Wrap(clierr.InternalError, "Failed to read embedded guide.", "", err)
		}
		g := parseGuideMarkdown(strings.TrimSuffix(e.Name(), ".md"), string(raw))
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func parseGuideMarkdown(fallbackName, raw string) bundledGuide {
	g := bundledGuide{Name: fallbackName, Commands: []string{}}
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	body := text
	if strings.HasPrefix(text, "---\n") {
		if end := strings.Index(text[4:], "\n---\n"); end >= 0 {
			fm := text[4 : 4+end]
			body = strings.TrimLeft(text[4+end+5:], "\n")
			inCommands := false
			for _, line := range strings.Split(fm, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "name:") {
					inCommands = false
					g.Name = strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "name:")), `"'`)
				} else if strings.HasPrefix(trimmed, "description:") {
					inCommands = false
					g.Description = strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "description:")), `"'`)
				} else if trimmed == "commands:" {
					inCommands = true
				} else if inCommands && strings.HasPrefix(trimmed, "- ") {
					cmd := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "- ")), `"'`)
					if cmd != "" {
						g.Commands = append(g.Commands, cmd)
					}
				} else if trimmed != "" {
					inCommands = false
				}
			}
		}
	}
	g.Body = body
	g.TOC = extractMarkdownHeadings(body)
	return g
}

func extractMarkdownHeadings(body string) []string {
	var headings []string
	inFence := false
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(line, "#") {
			trimmed := strings.TrimLeft(line, "#")
			if strings.HasPrefix(trimmed, " ") {
				headings = append(headings, strings.TrimSpace(trimmed))
			}
		}
	}
	if headings == nil {
		headings = []string{}
	}
	return headings
}

func extractMarkdownSection(body, target string) (string, bool) {
	needle := strings.ToLower(strings.TrimSpace(target))
	lines := strings.Split(body, "\n")
	start := -1
	startLevel := 0
	inFence := false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if inFence || !strings.HasPrefix(line, "#") {
			continue
		}
		lvl := len(line) - len(strings.TrimLeft(line, "#"))
		rest := line[lvl:]
		if !strings.HasPrefix(rest, " ") {
			continue
		}
		title := strings.TrimSpace(rest)
		if start < 0 {
			if strings.EqualFold(title, target) || strings.Contains(strings.ToLower(title), needle) {
				start = i
				startLevel = lvl
			}
		} else if lvl <= startLevel {
			return strings.TrimRight(strings.Join(lines[start:i], "\n"), "\n") + "\n", true
		}
	}
	if start >= 0 {
		return strings.TrimRight(strings.Join(lines[start:], "\n"), "\n") + "\n", true
	}
	return "", false
}

func (c *GuideCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, false); err != nil {
		return err
	}
	guides, err := loadBundledGuides()
	if err != nil {
		return err
	}
	if c.List || c.Name == "" {
		if c.TOC || c.Section != "" {
			return clierr.Validation("`--toc` and `--section` require a guide name.", "Run `linear guide --list` to see available guides.")
		}
		if rt.Root.JSON {
			items := make([]map[string]any, 0, len(guides))
			for _, g := range guides {
				items = append(items, map[string]any{
					"name":        g.Name,
					"description": g.Description,
					"commands":    g.Commands,
				})
			}
			return output.EmitJSON(rt.Stdout, items, rt.outputOptions(false))
		}
		s := ui.NewStyle(rt.StdoutTTY)
		rows := make([][]string, 0, len(guides))
		for _, g := range guides {
			rows = append(rows, []string{g.Name, g.Description})
		}
		s.RenderTable(rt.Stdout, []string{"NAME", "DESCRIPTION"}, rows, []int{20, 60})
		return nil
	}
	var found *bundledGuide
	for i := range guides {
		if guides[i].Name == c.Name {
			found = &guides[i]
			break
		}
	}
	if found == nil {
		return clierr.NotFound(fmt.Sprintf("Guide %q not found.", c.Name), "Run `linear guide --list` to see available guides.")
	}
	if c.TOC {
		if rt.Root.JSON {
			return output.EmitJSON(rt.Stdout, map[string]any{
				"name": found.Name,
				"toc":  found.TOC,
			}, rt.outputOptions(false))
		}
		for _, h := range found.TOC {
			_, _ = fmt.Fprintln(rt.Stdout, h)
		}
		return nil
	}
	body := found.Body
	if c.Section != "" {
		sec, ok := extractMarkdownSection(found.Body, c.Section)
		if !ok {
			return clierr.NotFound(fmt.Sprintf("Section %q not found in guide %q.", c.Section, found.Name), fmt.Sprintf("Run `linear guide %s --toc` to list sections.", found.Name))
		}
		body = sec
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"name":        found.Name,
			"description": found.Description,
			"commands":    found.Commands,
			"toc":         found.TOC,
			"body":        body,
		}, rt.outputOptions(false))
	}
	return output.EmitBytes(rt.Stdout, []byte(body), rt.outputOptions(false))
}

// ---------------------------------------------------------------------------
// usage (1 leaf) + live Kong tree capability discovery (53 leaves total)

type cmdCapability struct {
	Writes      bool
	Interactive bool
	OutputModes []string
}

// canonicalCapabilities defines machine-readable capability metadata for all
// 53 canonical leaves in SPEC.md section 2. cli_test.go asserts 1:1 parity
// between this map and the live Kong command tree.
var canonicalCapabilities = map[string]cmdCapability{
	// issue (9)
	"linear issue list":    {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear issue get":     {false, false, []string{"text", "json", "quiet"}},
	"linear issue search":  {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear issue create":  {true, false, []string{"text", "json", "quiet"}},
	"linear issue update":  {true, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear issue delete":  {true, true, []string{"text", "json", "quiet"}},
	"linear issue history": {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear issue attach":  {true, false, []string{"text", "json", "quiet"}},
	"linear issue link":    {true, false, []string{"text", "json", "quiet"}},
	// issue comment (7)
	"linear issue comment list":      {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear issue comment get":       {false, false, []string{"text", "json", "quiet"}},
	"linear issue comment add":       {true, false, []string{"text", "json", "quiet"}},
	"linear issue comment update":    {true, false, []string{"text", "json", "quiet"}},
	"linear issue comment delete":    {true, true, []string{"text", "json", "quiet"}},
	"linear issue comment resolve":   {true, false, []string{"text", "json", "quiet"}},
	"linear issue comment unresolve": {true, false, []string{"text", "json", "quiet"}},
	// issue relation (3)
	"linear issue relation list":   {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear issue relation add":    {true, false, []string{"text", "json", "quiet"}},
	"linear issue relation delete": {true, false, []string{"text", "json", "quiet"}},
	// favorite (3)
	"linear favorite list":   {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear favorite add":    {true, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear favorite remove": {true, false, []string{"text", "json", "jsonl", "quiet"}},
	// project (3)
	"linear project list":   {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear project get":    {false, false, []string{"text", "json", "quiet"}},
	"linear project update": {true, false, []string{"text", "json", "quiet"}},
	// initiative (3)
	"linear initiative list":   {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear initiative get":    {false, false, []string{"text", "json", "quiet"}},
	"linear initiative update": {true, false, []string{"text", "json", "quiet"}},
	// document (4)
	"linear document list":   {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear document get":    {false, false, []string{"text", "json", "quiet"}},
	"linear document create": {true, false, []string{"text", "json", "quiet"}},
	"linear document update": {true, false, []string{"text", "json", "quiet"}},
	// team, user, label (4)
	"linear team list":   {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear team states": {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear user list":   {false, false, []string{"text", "json", "jsonl", "quiet"}},
	"linear label list":  {false, false, []string{"text", "json", "jsonl", "quiet"}},
	// auth (6)
	"linear auth login":   {false, true, []string{"text", "json", "quiet"}},
	"linear auth logout":  {false, false, []string{"text", "json", "quiet"}},
	"linear auth list":    {false, false, []string{"text", "json", "quiet"}},
	"linear auth default": {false, false, []string{"text", "json", "quiet"}},
	"linear auth whoami":  {false, false, []string{"text", "json"}},
	"linear auth key":     {false, false, []string{"raw", "quiet"}},
	// schema (4)
	"linear schema dump":   {false, false, []string{"raw"}},
	"linear schema type":   {false, false, []string{"text", "json"}},
	"linear schema search": {false, false, []string{"text", "json"}},
	"linear schema field":  {false, false, []string{"text", "json"}},
	// top-level tools (7)
	"linear api":        {false, false, []string{"json"}},
	"linear guide":      {false, false, []string{"text", "json"}},
	"linear usage":      {false, false, []string{"text", "json"}},
	"linear upload":     {true, false, []string{"text", "json", "quiet"}},
	"linear download":   {false, false, []string{"text", "json", "quiet"}},
	"linear version":    {false, false, []string{"text", "json"}},
	"linear rate-limit": {false, false, []string{"text", "json"}},
}

func nodePath(n *kong.Node) string {
	var parts []string
	for cur := n; cur != nil; cur = cur.Parent {
		parts = append(parts, cur.Name)
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, " ")
}

func visibleSubcommands(n *kong.Node) []*kong.Node {
	var out []*kong.Node
	for _, ch := range n.Children {
		if ch.Type == kong.CommandNode && !ch.Hidden {
			out = append(out, ch)
		}
	}
	return out
}

func aggregateCapability(n *kong.Node) cmdCapability {
	subs := visibleSubcommands(n)
	if len(subs) == 0 {
		if capMeta, ok := canonicalCapabilities[nodePath(n)]; ok {
			return capMeta
		}
		return cmdCapability{OutputModes: []string{"text", "json"}}
	}
	var writes, interactive bool
	for _, ch := range subs {
		c := aggregateCapability(ch)
		writes = writes || c.Writes
		interactive = interactive || c.Interactive
	}
	return cmdCapability{
		Writes:      writes,
		Interactive: interactive,
		OutputModes: []string{"text", "json"},
	}
}

func describeNode(n *kong.Node) map[string]any {
	subs := visibleSubcommands(n)
	c := aggregateCapability(n)
	m := map[string]any{
		"path":           nodePath(n),
		"description":    n.Help,
		"hasSubcommands": len(subs) > 0,
		"writes":         c.Writes,
		"interactive":    c.Interactive,
		"outputModes":    c.OutputModes,
	}
	if len(subs) == 0 && len(n.Positional) > 0 {
		args := make([]map[string]any, 0, len(n.Positional))
		for _, p := range n.Positional {
			args = append(args, map[string]any{
				"name":     p.Name,
				"required": p.Required,
				"help":     p.Help,
			})
		}
		m["args"] = args
	}
	return m
}

func buildUsageDoc(app *kong.Node, pathParts []string, includeSelfUsage bool) (map[string]any, *kong.Node, error) {
	cur := app
	for _, part := range pathParts {
		if part == "linear" && cur == app {
			continue
		}
		var next *kong.Node
		for _, ch := range visibleSubcommands(cur) {
			if ch.Name == part {
				next = ch
				break
			}
			for _, a := range ch.Aliases {
				if a == part {
					next = ch
					break
				}
			}
			if next != nil {
				break
			}
		}
		if next == nil {
			return nil, nil, clierr.NotFound(
				fmt.Sprintf("Unknown command path %q.", strings.Join(pathParts, " ")),
				"Run `linear usage` to inspect available commands.",
			)
		}
		cur = next
	}
	subs := visibleSubcommands(cur)
	subDocs := make([]map[string]any, 0, len(subs))
	for _, ch := range subs {
		if cur == app && ch.Name == "usage" && !includeSelfUsage {
			continue
		}
		subDocs = append(subDocs, describeNode(ch))
	}
	doc := map[string]any{
		"contract":    ContractVersion,
		"command":     describeNode(cur),
		"subcommands": subDocs,
	}
	return doc, cur, nil
}

func collectAllLeaves(n *kong.Node, includeUsage bool) []map[string]any {
	subs := visibleSubcommands(n)
	if len(subs) == 0 {
		if !includeUsage && nodePath(n) == "linear usage" {
			return nil
		}
		return []map[string]any{describeNode(n)}
	}
	var out []map[string]any
	for _, ch := range subs {
		out = append(out, collectAllLeaves(ch, includeUsage)...)
	}
	return out
}

type UsageCmd struct {
	Path    []string `arg:"" optional:"" help:"Optional command path (e.g. issue, issue comment)."`
	Summary bool     `name:"summary" help:"Return compact full leaf directory with receipt examples."`
}

func (c *UsageCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, false); err != nil {
		return err
	}
	if rt.KongApp == nil {
		return clierr.New(clierr.InternalError, "Command tree metadata unavailable.", "")
	}
	if c.Summary {
		leaves := collectAllLeaves(rt.KongApp, false)
		summary := map[string]any{
			"distribution": Distribution,
			"contract":     ContractVersion,
			"leafCount":    len(leaves),
			"commands":     leaves,
			"examples": map[string]any{
				"writeSuccess": map[string]any{
					"ok":           true,
					"effect":       "applied",
					"data":         map[string]any{"id": "00000000-0000-4000-8000-000000000101", "identifier": "ENG-42"},
					"changes":      []map[string]any{{"field": "title", "verdict": "write"}},
					"verification": map[string]any{"status": "verified"},
				},
				"verificationFailure": map[string]any{
					"ok":     false,
					"effect": "applied",
					"error": map[string]any{
						"code":       "VerificationError",
						"message":    "Write was confirmed, but read-back differed on: description.",
						"suggestion": "Inspect the object with `--json` to reconcile.",
					},
				},
			},
		}
		if rt.Root.JSON {
			return output.EmitJSON(rt.Stdout, summary, rt.outputOptions(false))
		}
		s := ui.NewStyle(rt.StdoutTTY)
		rows := make([][]string, 0, len(leaves))
		for _, lf := range leaves {
			wFlag := "read"
			if b, _ := lf["writes"].(bool); b {
				wFlag = "write"
			}
			modes, _ := lf["outputModes"].([]string)
			rows = append(rows, []string{strField(lf, "path"), wFlag, strings.Join(modes, ","), strField(lf, "description")})
		}
		s.RenderTable(rt.Stdout, []string{"COMMAND", "MODE", "OUTPUTS", "DESCRIPTION"}, rows, []int{34, 6, 22, 46})
		return nil
	}
	return emitUsageForPath(rt, c.Path)
}

func emitUsageForPath(rt *Runtime, pathParts []string) error {
	doc, cur, err := buildUsageDoc(rt.KongApp, pathParts, false)
	if err != nil {
		return err
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, doc, rt.outputOptions(false))
	}
	s := ui.NewStyle(rt.StdoutTTY)
	subs := visibleSubcommands(cur)
	if len(subs) == 0 {
		c := aggregateCapability(cur)
		fields := [][2]string{
			{"Writes", fmt.Sprint(c.Writes)},
			{"Interactive", fmt.Sprint(c.Interactive)},
			{"Outputs", strings.Join(c.OutputModes, ", ")},
		}
		s.RenderCard(rt.Stdout, nodePath(cur), "", fields, cur.Help)
		return nil
	}
	_, _ = fmt.Fprintf(rt.Stdout, "%s - %s\n\n", s.Bold(nodePath(cur)), cur.Help)
	rows := make([][]string, 0, len(subs))
	for _, ch := range subs {
		if cur == rt.KongApp && ch.Name == "usage" {
			continue
		}
		c := aggregateCapability(ch)
		kind := "read"
		if c.Writes {
			kind = "write"
		}
		rows = append(rows, []string{ch.Name, kind, strings.Join(c.OutputModes, ","), ch.Help})
	}
	s.RenderTable(rt.Stdout, []string{"SUBCOMMAND", "MODE", "OUTPUTS", "DESCRIPTION"}, rows, []int{18, 6, 22, 50})
	return nil
}

// ---------------------------------------------------------------------------
// upload (1 leaf) + shared performFileUpload

type uploadResult struct {
	AssetURL    string `json:"assetUrl"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	Size        int    `json:"size"`
	Public      bool   `json:"public"`
}

const fileUploadMutation = `mutation RequestFileUpload($contentType: String!, $filename: String!, $size: Int!, $makePublic: Boolean) {
  fileUpload(contentType: $contentType, filename: $filename, size: $size, makePublic: $makePublic) {
    success
    uploadFile {
      assetUrl
      uploadUrl
      contentType
      filename
      size
      headers { key value }
    }
  }
}`

func performFileUpload(
	rt *Runtime,
	client *graphql.Client,
	filename, contentType string,
	fileBytes []byte,
	makePublic bool,
) (*uploadResult, error) {
	vars := map[string]any{
		"contentType": contentType,
		"filename":    filename,
		"size":        len(fileBytes),
	}
	if makePublic {
		vars["makePublic"] = true
	}
	raw, err := client.Do(rt.InflightCtx, graphql.Request{
		Query:     fileUploadMutation,
		Variables: vars,
	})
	if err != nil {
		ce := clierr.As(err)
		rt.recordEffect(ce.Effect)
		return nil, ce
	}
	if len(raw.Errors) > 0 && !raw.DataNonNil {
		return nil, mutationErrorWithoutData(rt, raw)
	}
	var mData struct {
		FileUpload *struct {
			Success    bool `json:"success"`
			UploadFile *struct {
				AssetURL    string `json:"assetUrl"`
				UploadURL   string `json:"uploadUrl"`
				ContentType string `json:"contentType"`
				Filename    string `json:"filename"`
				Size        int    `json:"size"`
				Headers     []struct {
					Key   string `json:"key"`
					Value string `json:"value"`
				} `json:"headers"`
			} `json:"uploadFile"`
		} `json:"fileUpload"`
	}
	if err := raw.DecodeData(&mData); err != nil || mData.FileUpload == nil || !mData.FileUpload.Success || mData.FileUpload.UploadFile == nil {
		rt.recordEffect(clierr.EffectUnknown)
		return nil, clierr.New(clierr.GraphQLError, "Upload slot creation was not confirmed.", "").WithEffect(clierr.EffectUnknown)
	}
	uf := mData.FileUpload.UploadFile
	if uf.UploadURL == "" || uf.AssetURL == "" {
		rt.recordEffect(clierr.EffectUnknown)
		return nil, clierr.New(clierr.GraphQLError, "Upload response missing uploadUrl or assetUrl.", "").WithEffect(clierr.EffectUnknown)
	}
	// PUT directly to the presigned URL with ONLY signed headers + Content-Type.
	// NEVER attach Linear's Authorization header, and block all redirects.
	ctx, cancel := context.WithTimeout(rt.InflightCtx, rt.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uf.UploadURL, bytes.NewReader(fileBytes))
	if err != nil {
		return nil, clierr.Wrap(clierr.NetworkError, "Failed to build upload PUT request.", "", err)
	}
	req.ContentLength = int64(len(fileBytes))
	req.Header.Set("Content-Type", contentType)
	for _, h := range uf.Headers {
		if strings.EqualFold(h.Key, "authorization") {
			continue
		}
		req.Header.Set(h.Key, h.Value)
	}
	hc := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		rt.recordEffect(clierr.EffectUnknown)
		details := map[string]any{"assetUrl": uf.AssetURL}
		if ctx.Err() != nil {
			return nil, clierr.New(clierr.TimeoutError, "File upload timed out.", "Verify whether the asset completed before retrying.").WithEffect(clierr.EffectUnknown).WithDetails(details)
		}
		return nil, clierr.Wrap(clierr.NetworkError, fmt.Sprintf("File upload PUT failed: %v", err), "", err).WithEffect(clierr.EffectUnknown).WithDetails(details)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		rt.recordEffect(clierr.EffectUnknown)
		return nil, clierr.New(clierr.NetworkError, fmt.Sprintf("File upload refused HTTP %d redirect.", resp.StatusCode), "").WithEffect(clierr.EffectUnknown).WithDetails(map[string]any{"assetUrl": uf.AssetURL})
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rt.recordEffect(clierr.EffectUnknown)
		return nil, clierr.New(clierr.NetworkError, fmt.Sprintf("File upload PUT failed with HTTP %d.", resp.StatusCode), "").WithEffect(clierr.EffectUnknown)
	}
	rt.recordEffect(clierr.EffectApplied)
	return &uploadResult{
		AssetURL:    uf.AssetURL,
		Filename:    filename,
		ContentType: contentType,
		Size:        len(fileBytes),
		Public:      makePublic,
	}, nil
}

type UploadCmd struct {
	File        string `arg:"" help:"Local file path to upload."`
	Public      bool   `name:"public" help:"Make the uploaded asset publicly readable."`
	ContentType string `name:"content-type" help:"Override MIME content type."`
	Filename    string `name:"filename" help:"Override uploaded filename."`
}

func (c *UploadCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	// Reject `--output` / `--spill` before creating a presigned upload slot.
	if rt.Root.Output != "" || rt.Root.Spill != "" {
		return clierr.Validation(
			"`--output` and `--spill` are disabled for `linear upload`.",
			"Read the returned asset URL directly from stdout.",
		)
	}
	fileBytes, err := os.ReadFile(c.File)
	if err != nil {
		return clierr.Validation(fmt.Sprintf("Failed to read file %q: %v", c.File, err), "")
	}
	filename := c.Filename
	if filename == "" {
		filename = filepath.Base(c.File)
	}
	ct := c.ContentType
	if ct == "" {
		ct = mime.TypeByExtension(filepath.Ext(filename))
		if ct == "" {
			ct = "application/octet-stream"
		}
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	res, err := performFileUpload(rt, client, filename, ct, fileBytes, c.Public)
	if err != nil {
		return err
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, res, rt.outputOptions(true))
	}
	_, err = fmt.Fprintln(rt.Stdout, res.AssetURL)
	return err
}

// ---------------------------------------------------------------------------
// download (1 leaf)

type DownloadCmd struct {
	URL string `arg:"" help:"Asset URL to download (use -o/--output <path> to save to disk)."`
}

func isTrustedLinearAssetURL(u *url.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "uploads.linear.app" || host == "public.linear.app" || host == "files.linear.app" || strings.HasSuffix(host, ".linear.app")
}

func (c *DownloadCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, false, true); err != nil {
		return err
	}
	if rt.Root.Spill != "" {
		return clierr.Validation("Use `-o`/`--output <path>` instead of `--spill` for `linear download`.", "")
	}
	parsed, err := url.Parse(strings.TrimSpace(c.URL))
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return clierr.Validation(fmt.Sprintf("Invalid download URL %q.", c.URL), "Provide an http(s) URL.")
	}
	if (rt.Root.JSON || rt.Root.Quiet) && rt.Root.Output == "" {
		return clierr.Validation("`linear download --json` / `--quiet` requires `-o`/`--output <path>`.", "")
	}
	var authHeader string
	if isTrustedLinearAssetURL(parsed) {
		p, err := rt.resolvePrincipal(false)
		if err != nil {
			return err
		}
		authHeader, err = p.AuthorizationHeader(rt.InflightCtx)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(rt.DispatchCtx, rt.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return clierr.Wrap(clierr.NetworkError, "Failed to construct download request.", "", err)
	}
	req.Header.Set("User-Agent", fmt.Sprintf("jihuanshe-linear/%s", rt.Build.Version))
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	hc := &http.Client{
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			// Never leak Linear Authorization headers to cross-host / non-Linear targets.
			if !isTrustedLinearAssetURL(next.URL) || !strings.EqualFold(next.URL.Host, parsed.Host) {
				next.Header.Del("Authorization")
			}
			return nil
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return clierr.New(clierr.TimeoutError, "Download timed out.", "")
		}
		return clierr.Wrap(clierr.NetworkError, fmt.Sprintf("Download failed: %v", err), "", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return clierr.New(clierr.AuthError, fmt.Sprintf("Download unauthorized (HTTP %d).", resp.StatusCode), "")
	}
	if resp.StatusCode == 404 {
		return clierr.NotFound(fmt.Sprintf("Asset not found at %s (HTTP 404).", c.URL), "")
	}
	if resp.StatusCode == 429 {
		return clierr.New(clierr.RateLimited, "Download rate-limited (HTTP 429).", "")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return clierr.New(clierr.NetworkError, fmt.Sprintf("Download failed with HTTP %d.", resp.StatusCode), "")
	}
	if rt.Root.Output == "" {
		_, err = io.Copy(rt.Stdout, resp.Body)
		return err
	}
	if dir := filepath.Dir(rt.Root.Output); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return clierr.Wrap(clierr.InternalError, fmt.Sprintf("Failed to create output directory %q.", dir), "", err)
		}
	}
	f, err := os.OpenFile(rt.Root.Output, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return clierr.Wrap(clierr.InternalError, fmt.Sprintf("Failed to open output file %q.", rt.Root.Output), "", err)
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		return clierr.Wrap(clierr.NetworkError, fmt.Sprintf("Failed writing download: %v", copyErr), "", copyErr)
	}
	if closeErr != nil {
		return clierr.Wrap(clierr.InternalError, fmt.Sprintf("Failed closing output file: %v", closeErr), "", closeErr)
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"url":         c.URL,
			"path":        rt.Root.Output,
			"bytes":       n,
			"contentType": resp.Header.Get("Content-Type"),
			"sha256":      hex.EncodeToString(h.Sum(nil)),
		}, output.Options{Pretty: rt.StdoutTTY, Fields: rt.Fields})
	}
	if rt.Root.Quiet {
		_, err = fmt.Fprintln(rt.Stdout, rt.Root.Output)
		return err
	}
	_, err = fmt.Fprintf(rt.Stdout, "Downloaded %d bytes to %s\n", n, rt.Root.Output)
	return err
}
