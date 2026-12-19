package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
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
// schema (1 leaf)

type SchemaCmd struct {
	Ref    *string `arg:"" optional:"" help:"Type name (e.g. Issue) or Type.field (e.g. Query.issues). Omit to print the whole SDL."`
	Search string  `name:"search" help:"Case-insensitive substring to match type or field names."`
	Limit  int     `name:"limit" default:"50" help:"Maximum --search matches to return."`
}

func (c *SchemaCmd) Run(rt *Runtime) error {
	hasRef, hasSearch := c.Ref != nil, rt.flagSet("search")
	switch {
	case hasRef && *c.Ref == "":
		return clierr.Validation("Type or field reference must not be empty.", "Example: `linear schema Issue` or `linear schema Query.issues`.")
	case hasSearch && c.Search == "":
		return clierr.Validation("`--search` must not be empty.", "")
	case hasRef && hasSearch:
		return clierr.Validation("Pass either a type/field reference or `--search`, not both.", "")
	case rt.flagSet("limit") && !hasSearch:
		return clierr.Validation("`--limit` requires `--search`.", "")
	}
	switch {
	case hasSearch:
		return c.search(rt)
	case hasRef:
		info := schemautil.TypeInfo
		if strings.Contains(*c.Ref, ".") {
			info = schemautil.FieldInfo
		}
		doc, text, err := info(*c.Ref)
		if err != nil {
			return err
		}
		if rt.Root.JSON {
			return output.EmitJSON(rt.Stdout, doc, rt.outputOptions(false))
		}
		return output.EmitBytes(rt.Stdout, []byte(text), rt.outputOptions(false))
	}
	return c.dump(rt)
}

func (c *SchemaCmd) dump(rt *Runtime) error {
	// The whole SDL is raw text only; type/field lookups and --search also offer --json.
	if rt.Root.JSON {
		return clierr.Validation(
			"Dumping the full raw SDL does not support `--json`.",
			"Omit `--json` for raw SDL, or pass a type/field reference (e.g. `linear schema Issue --json`) or `--search <pattern> --json`.",
		)
	}
	if err := requireSupportedOutput(rt, false, false, false); err != nil {
		return err
	}
	return output.EmitBytes(rt.Stdout, []byte(schemautil.RawSDL()), rt.outputOptions(false))
}

func (c *SchemaCmd) search(rt *Runtime) error {
	if c.Limit <= 0 {
		return clierr.Validation("`--limit` must be a positive integer.", "")
	}
	matches, err := schemautil.Search(c.Search, c.Limit)
	if err != nil {
		return err
	}
	if rt.Root.JSON {
		return output.EmitJSON(rt.Stdout, map[string]any{
			"pattern": c.Search,
			"matches": matches,
		}, rt.outputOptions(false))
	}
	s := ui.NewStyle(rt.StdoutTTY)
	rows := make([][]string, 0, len(matches))
	// schemautil.Search builds each match with string values.
	for _, m := range matches {
		name, _ := m["name"].(string)
		if m["match"] == "type" {
			kind, _ := m["kind"].(string)
			rows = append(rows, []string{"type", name, kind})
		} else {
			parent, _ := m["parentType"].(string)
			typ, _ := m["type"].(string)
			rows = append(rows, []string{"field", parent + "." + name, typ})
		}
	}
	s.RenderTable(rt.Stdout, []string{"MATCH", "NAME", "TYPE / KIND"}, rows, []int{8, 44, 32})
	return nil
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
	slices.SortFunc(out, func(a, b bundledGuide) int { return strings.Compare(a.Name, b.Name) })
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
			for line := range strings.SplitSeq(fm, "\n") {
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
	for line := range strings.SplitSeq(body, "\n") {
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
	hasSection := rt.flagSet("section")
	if c.List && c.Name != "" {
		return clierr.Validation(
			"Cannot combine `--list` with a guide name.",
			"Run `linear guide --list` to list all guides, or `linear guide <name>` to read one.",
		)
	}
	if c.TOC && hasSection {
		return clierr.Validation(
			"Flags `--toc` and `--section` are mutually exclusive.",
			"Use `--toc` to list headings or `--section <heading>` to read one section.",
		)
	}
	if hasSection && strings.TrimSpace(c.Section) == "" {
		return clierr.Validation("`--section` must not be empty.", "Pass a heading name from `linear guide <name> --toc`.")
	}
	guides, err := loadBundledGuides()
	if err != nil {
		return err
	}
	if c.List || c.Name == "" {
		if c.TOC || hasSection {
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
			return output.EmitJSON(rt.Stdout, map[string]any{"guides": items}, rt.outputOptions(false))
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
// usage + live Kong tree capability discovery

type cmdCapability struct {
	Writes      bool
	Interactive bool
	OutputModes []string
}

// leafCapability reads a leaf command's capability metadata from the struct tag
// on its Kong command field (`outputs`, `writes`, `interactive`).
func leafCapability(n *kong.Node) cmdCapability {
	return cmdCapability{
		Writes:      n.Tag.Get("writes") == "true",
		Interactive: n.Tag.Get("interactive") == "true",
		OutputModes: strings.Split(n.Tag.Get("outputs"), ","),
	}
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
		return leafCapability(n)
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
	if rt.KongApp == nil {
		return clierr.New(clierr.InternalError, "Command tree metadata unavailable.", "")
	}
	if c.Summary {
		if len(c.Path) > 0 {
			return clierr.Validation(
				"Cannot combine `--summary` with a command path.",
				"Run `linear usage --summary` for the full command directory, or `linear usage <path>` to inspect one command.",
			)
		}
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
			path, _ := lf["path"].(string)
			desc, _ := lf["description"].(string)
			rows = append(rows, []string{path, wFlag, strings.Join(modes, ","), desc})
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
	var slot struct {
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
	}
	// A slot only prepares the upload; the file is written by the PUT below.
	// Until the PUT is dispatched the file effect stays none, and the slot's
	// own outcome (applied or unknown) is reported as details.slot.
	prevEffect := rt.effect
	err := mutate(rt, client, fileUploadMutation, vars, "fileUpload", "Upload slot creation", &slot)
	rt.effect = prevEffect
	if err != nil {
		ce := clierr.As(err)
		slotState := map[clierr.Effect]string{clierr.EffectApplied: "created", clierr.EffectUnknown: "unknown"}[ce.Effect]
		if slotState == "" {
			return nil, ce
		}
		if ce.Code == clierr.VerificationError {
			ce.Code = clierr.GraphQLError
		}
		return nil, ce.WithEffect(clierr.EffectNone).WithDetails(map[string]any{"slot": slotState})
	}
	uf := slot.UploadFile
	if uf == nil || uf.UploadURL == "" || uf.AssetURL == "" {
		return nil, clierr.New(clierr.GraphQLError, "Upload response missing uploadUrl or assetUrl.", "").
			WithDetails(map[string]any{"slot": "created"})
	}
	// PUT directly to the presigned URL with ONLY signed headers + Content-Type.
	// NEVER attach Linear's Authorization header, and block all redirects.
	ctx, cancel := context.WithTimeout(rt.InflightCtx, rt.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uf.UploadURL, bytes.NewReader(fileBytes))
	if err != nil {
		return nil, clierr.Wrap(clierr.NetworkError, "Failed to build upload PUT request.", "", err).
			WithDetails(map[string]any{"slot": "created", "assetUrl": uf.AssetURL})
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
		return emitReceipt(rt, writeReceipt{Effect: clierr.EffectApplied, Data: res})
	}
	_, err = fmt.Fprintln(rt.Stdout, res.AssetURL)
	return err
}

// ---------------------------------------------------------------------------
// download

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
			if rt.DispatchCtx != nil && rt.DispatchCtx.Err() != nil {
				return clierr.Signal(graphql.SignalCodeFromContext(rt.DispatchCtx), clierr.EffectNone)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return clierr.New(clierr.TimeoutError, "Download authentication exceeded its deadline.", "")
			}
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
		if rt.DispatchCtx != nil && rt.DispatchCtx.Err() != nil {
			return clierr.Signal(graphql.SignalCodeFromContext(rt.DispatchCtx), clierr.EffectNone)
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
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
		if err != nil && rt.DispatchCtx != nil && rt.DispatchCtx.Err() != nil {
			return clierr.Signal(graphql.SignalCodeFromContext(rt.DispatchCtx), clierr.EffectNone)
		}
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
		if rt.DispatchCtx != nil && rt.DispatchCtx.Err() != nil {
			return clierr.Signal(graphql.SignalCodeFromContext(rt.DispatchCtx), clierr.EffectNone)
		}
		if errors.Is(copyErr, context.DeadlineExceeded) {
			return clierr.New(clierr.TimeoutError, "Download timed out.", "")
		}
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
