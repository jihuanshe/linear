// Package markdown implements directional read-back equivalence comparison for
// Markdown long text Linear stores (Issue descriptions, Document, Project and
// Initiative content, Comment bodies). Original-value write guards must stay byte-exact
// and must never call Compare.
package markdown

import (
	"fmt"
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Result describes how read-back Markdown compares to what was written.
type Result string

const (
	Exact      Result = "exact"
	Normalized Result = "normalized"
	Different  Result = "different"
)

var parser = goldmark.New(
	goldmark.WithExtensions(
		extension.Table,
		extension.Strikethrough,
		extension.TaskList,
	),
).Parser()

var (
	bareDomainRe = regexp.MustCompile(`(?i)^(?:[a-z0-9-]+\.)+[a-z]{2,}(?:[/?#]\S*)?$`)
	bareHTTPRe   = regexp.MustCompile(`(?i)^https?://\S+$`)
	// Linear rewrites a bare Issue URL to [ENG-123](url).
	linearIssueURLRe = regexp.MustCompile(`^https://linear\.app/[A-Za-z0-9_-]+/issue/([A-Z][A-Z0-9]*-[0-9]+)(?:/[A-Za-z0-9_-]*)?$`)
	// Linear rewrites bare project, document, and initiative URLs (including
	// sub-pages such as /overview or /updates) to [<object title>](url).
	linearResourceURLRe = regexp.MustCompile(`^https://linear\.app/[A-Za-z0-9_-]+/(?:project|document|initiative)/[A-Za-z0-9_-]+(?:/[A-Za-z0-9_.-]+)*(?:[?#]\S*)?$`)
	// Linear rewrites a profile URL, bare or as a link, to @handle. Compare
	// does not know the workspace, so any slug is accepted; the handle must
	// match. A trailing "." is sentence punctuation, not part of the handle.
	linearProfileURLRe = regexp.MustCompile(`^https://linear\.app/[A-Za-z0-9_-]+/profiles/([A-Za-z0-9_.-]*[A-Za-z0-9_-])`)
)

// unescapeCommonMark decodes CommonMark backslash-escaped ASCII punctuation
// and semicolon-terminated HTML character references in a single pass so that
// `\&amp;` becomes literal `&amp;` rather than `&`. Never call on code spans,
// code blocks, or raw HTML.
func unescapeCommonMark(s string) string {
	if !strings.ContainsAny(s, `\&`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) && util.IsPunct(s[i+1]) {
			b.WriteByte(s[i+1])
			i += 2
			continue
		}
		if s[i] == '&' {
			if semi := strings.IndexByte(s[i+1:], ';'); semi > 0 && semi <= 32 {
				cand := s[i : i+semi+2]
				if decoded := html.UnescapeString(cand); decoded != cand {
					b.WriteString(decoded)
					i += semi + 2
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

type mdNode struct {
	kind          string
	value         string
	url           string
	title         string
	lang          string
	level         int
	ordered       bool
	start         int
	checked       *bool
	cols          int
	emailAutolink bool
	usedDef       bool
	children      []*mdNode
}

func nodePropsMatch(written, actual *mdNode) bool {
	if written.kind != actual.kind ||
		written.value != actual.value ||
		written.lang != actual.lang ||
		written.level != actual.level ||
		written.ordered != actual.ordered ||
		written.start != actual.start ||
		written.cols != actual.cols {
		return false
	}
	if (written.checked == nil) != (actual.checked == nil) {
		return false
	}
	if written.checked != nil && *written.checked != *actual.checked {
		return false
	}
	if written.kind == "link" && written.emailAutolink && !actual.emailAutolink {
		if actual.url != "mailto:"+written.url {
			return false
		}
	} else {
		if written.emailAutolink != actual.emailAutolink || written.url != actual.url {
			return false
		}
	}
	if written.title != actual.title {
		if !(written.kind == "link" && written.title != "" && actual.title == "") {
			return false
		}
	}
	return true
}

// encodeNonAscii percent-encodes non-ASCII UTF-8 bytes using uppercase hex
// (matching JavaScript encodeURI for non-ASCII runs) while leaving all ASCII
// bytes, including existing percent-escapes, verbatim.
func encodeNonAscii(raw string) string {
	var b strings.Builder
	changed := false
	for i := 0; i < len(raw); {
		if raw[i] < utf8.RuneSelf {
			if changed {
				b.WriteByte(raw[i])
			}
			i++
			continue
		}
		if !changed {
			b.Grow(len(raw) + 16)
			b.WriteString(raw[:i])
			changed = true
		}
		r, size := utf8.DecodeRuneInString(raw[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, "%%%02X", raw[i])
			i++
			continue
		}
		for j := range size {
			fmt.Fprintf(&b, "%%%02X", raw[i+j])
		}
		i += size
	}
	if !changed {
		return raw
	}
	return b.String()
}

func normalizeInput(s string) string {
	s = strings.TrimPrefix(s, "\uFEFF")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

type astConverter struct {
	src         []byte
	usedRefs    map[string]bool
	seenUsedDef map[string]bool
}

func collectUsedRefs(doc ast.Node) map[string]bool {
	var used map[string]bool
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		var ref *ast.ReferenceLink
		switch node := n.(type) {
		case *ast.Link:
			ref = node.Reference
		case *ast.Image:
			ref = node.Reference
		}
		if ref != nil {
			if used == nil {
				used = map[string]bool{}
			}
			used[util.ToLinkReference(ref.Value)] = true
		}
		return ast.WalkContinue, nil
	})
	return used
}

func (c *astConverter) convertChildren(n ast.Node) []*mdNode {
	var out []*mdNode
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		out = append(out, c.convertNode(child)...)
	}
	return mergeAdjacentText(out)
}

func mergeAdjacentText(nodes []*mdNode) []*mdNode {
	if len(nodes) < 2 {
		return nodes
	}
	out := make([]*mdNode, 0, len(nodes))
	for _, node := range nodes {
		if node.kind == "text" && len(out) > 0 && out[len(out)-1].kind == "text" {
			out[len(out)-1].value += node.value
			continue
		}
		out = append(out, node)
	}
	return out
}

func readLines(n ast.Node, src []byte) string {
	var b strings.Builder
	lines := n.Lines()
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		b.Write(seg.Value(src))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func collectPlainText(n ast.Node, src []byte) string {
	var b strings.Builder
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		switch t := c.(type) {
		case *ast.Text:
			b.Write(t.Segment.Value(src))
			if t.SoftLineBreak() {
				b.WriteByte('\n')
			}
		case *ast.String:
			b.Write(t.Value)
		default:
			b.WriteString(collectPlainText(c, src))
		}
	}
	return b.String()
}

func (c *astConverter) convertNode(n ast.Node) []*mdNode {
	src := c.src
	switch node := n.(type) {
	case *ast.Document:
		return []*mdNode{{kind: "root", children: c.convertChildren(node)}}
	case *ast.Heading:
		return []*mdNode{{kind: "heading", level: node.Level, children: c.convertChildren(node)}}
	case *ast.Paragraph, *ast.TextBlock:
		children := c.convertChildren(node)
		return []*mdNode{{kind: "paragraph", children: children}}
	case *ast.Blockquote:
		return []*mdNode{{kind: "blockquote", children: c.convertChildren(node)}}
	case *ast.ThematicBreak:
		return []*mdNode{{kind: "thematicBreak"}}
	case *ast.CodeBlock:
		return []*mdNode{{kind: "code", value: readLines(node, src)}}
	case *ast.FencedCodeBlock:
		lang := ""
		if info := node.Language(src); info != nil {
			lang = string(info)
		}
		return []*mdNode{{kind: "code", lang: lang, value: readLines(node, src)}}
	case *ast.HTMLBlock:
		return []*mdNode{{kind: "htmlBlock", value: readLines(node, src)}}
	case *ast.List:
		// Tight and loose lists compare alike: Linear inserts a blank line
		// before a blockquote nested in an item, loosening the whole list.
		// Item structure still has to match.
		items := c.convertChildren(node)
		start := 0
		if node.IsOrdered() {
			start = node.Start
		}
		return []*mdNode{{
			kind:     "list",
			ordered:  node.IsOrdered(),
			start:    start,
			children: items,
		}}
	case *ast.ListItem:
		children := c.convertChildren(node)
		var checked *bool
		// goldmark attaches TaskCheckBox as the first inline child of the item's
		// first paragraph/textblock. Hoist it to listItem.checked to match mdast.
		if len(children) > 0 && children[0].kind == "paragraph" && len(children[0].children) > 0 &&
			children[0].children[0].kind == "taskCheckBox" {
			v := *children[0].children[0].checked
			checked = &v
			rest := children[0].children[1:]
			if len(rest) > 0 && rest[0].kind == "text" {
				rest[0].value = strings.TrimPrefix(rest[0].value, " ")
				if rest[0].value == "" {
					rest = rest[1:]
				}
			}
			children[0].children = rest
		}
		return []*mdNode{{kind: "listItem", checked: checked, children: children}}
	case *extast.TaskCheckBox:
		v := node.IsChecked
		return []*mdNode{{kind: "taskCheckBox", checked: &v}}
	case *extast.Table:
		rows := c.convertChildren(node)
		// Linear drops column alignment on save; preserve column count only.
		cols := len(node.Alignments)
		return []*mdNode{{kind: "table", cols: cols, children: rows}}
	case *extast.TableHeader:
		return []*mdNode{{kind: "tableRow", level: 1, children: c.convertChildren(node)}}
	case *extast.TableRow:
		return []*mdNode{{kind: "tableRow", level: 0, children: c.convertChildren(node)}}
	case *extast.TableCell:
		return []*mdNode{{kind: "tableCell", children: c.convertChildren(node)}}
	case *extast.Strikethrough:
		return []*mdNode{{kind: "delete", children: c.convertChildren(node)}}
	case *ast.Emphasis:
		kind := "emphasis"
		if node.Level == 2 {
			kind = "strong"
		}
		return []*mdNode{{kind: kind, children: c.convertChildren(node)}}
	case *ast.CodeSpan:
		return []*mdNode{{kind: "inlineCode", value: collectPlainText(node, src)}}
	case *ast.Link:
		return []*mdNode{{
			kind:     "link",
			url:      encodeNonAscii(unescapeCommonMark(string(node.Destination))),
			title:    unescapeCommonMark(string(node.Title)),
			children: c.convertChildren(node),
		}}
	case *ast.LinkReferenceDefinition:
		refKey := util.ToLinkReference(node.Label)
		used := false
		if c.usedRefs[refKey] && !c.seenUsedDef[refKey] {
			if c.seenUsedDef == nil {
				c.seenUsedDef = map[string]bool{}
			}
			c.seenUsedDef[refKey] = true
			used = true
		}
		return []*mdNode{{
			kind:    "definition",
			value:   refKey,
			url:     encodeNonAscii(unescapeCommonMark(string(node.Destination))),
			title:   unescapeCommonMark(string(node.Title)),
			usedDef: used,
		}}
	case *ast.AutoLink:
		rawURL := string(node.URL(src))
		label := string(node.Label(src))
		return []*mdNode{{
			kind:          "link",
			emailAutolink: node.AutoLinkType == ast.AutoLinkEmail,
			url:           encodeNonAscii(rawURL),
			children:      []*mdNode{{kind: "text", value: label}},
		}}
	case *ast.Image:
		return []*mdNode{{
			kind:  "image",
			url:   encodeNonAscii(unescapeCommonMark(string(node.Destination))),
			title: unescapeCommonMark(string(node.Title)),
			value: collectPlainText(node, src),
		}}
	case *ast.RawHTML:
		var b strings.Builder
		for i := 0; i < node.Segments.Len(); i++ {
			seg := node.Segments.At(i)
			b.Write(seg.Value(src))
		}
		return []*mdNode{{kind: "rawHTML", value: b.String()}}
	case *ast.Text:
		var out []*mdNode
		if v := string(node.Segment.Value(src)); v != "" {
			if !node.IsRaw() {
				v = unescapeCommonMark(v)
			}
			out = append(out, &mdNode{kind: "text", value: v})
		}
		if node.HardLineBreak() {
			if node.Segment.Stop < len(src) && src[node.Segment.Stop] == '\\' {
				out = append(out, &mdNode{kind: "backslashBreak"})
			} else {
				out = append(out, &mdNode{kind: "break"})
			}
		} else if node.SoftLineBreak() {
			out = append(out, &mdNode{kind: "text", value: "\n"})
		}
		return out
	case *ast.String:
		if len(node.Value) == 0 {
			return nil
		}
		v := string(node.Value)
		if !node.IsCode() && !node.IsRaw() {
			v = unescapeCommonMark(v)
		}
		return []*mdNode{{kind: "text", value: v}}
	default:
		return []*mdNode{{kind: node.Kind().String(), children: c.convertChildren(node)}}
	}
}

func normalizeTree(node *mdNode) {
	if len(node.children) > 1 {
		merged := make([]*mdNode, 0, len(node.children))
		for _, curr := range node.children {
			if len(merged) > 0 {
				prev := merged[len(merged)-1]
				if prev.kind == "list" && !prev.ordered && curr.kind == "list" && !curr.ordered {
					prev.children = append(prev.children, curr.children...)
					continue
				}
			}
			merged = append(merged, curr)
		}
		node.children = merged
	}
	for _, child := range node.children {
		normalizeTree(child)
	}
}

func liftCodeOutOfEmphasis(node *mdNode) {
	if len(node.children) == 0 {
		return
	}
	for _, child := range node.children {
		liftCodeOutOfEmphasis(child)
	}
	var out []*mdNode
	for _, child := range node.children {
		if (child.kind != "strong" && child.kind != "emphasis") || !hasInlineCode(child.children) {
			out = append(out, child)
			continue
		}
		var run []*mdNode
		flush := func() {
			if len(run) == 0 {
				return
			}
			before := trimLeadingSpace(run)
			after := trimTrailingSpace(run)
			filtered := run[:0]
			for _, part := range run {
				if part.kind == "text" && part.value == "" {
					continue
				}
				filtered = append(filtered, part)
			}
			if before != "" {
				out = append(out, &mdNode{kind: "text", value: before})
			}
			if len(filtered) > 0 {
				cp := *child
				cp.children = append([]*mdNode(nil), filtered...)
				out = append(out, &cp)
			}
			if after != "" {
				out = append(out, &mdNode{kind: "text", value: after})
			}
			run = nil
		}
		for _, part := range child.children {
			if part.kind == "inlineCode" {
				flush()
				out = append(out, part)
			} else {
				run = append(run, part)
			}
		}
		flush()
	}
	node.children = mergeAdjacentText(out)
}

func hasInlineCode(nodes []*mdNode) bool {
	for _, n := range nodes {
		if n.kind == "inlineCode" {
			return true
		}
	}
	return false
}

func trimLeadingSpace(run []*mdNode) string {
	if len(run) == 0 || run[0].kind != "text" {
		return ""
	}
	s := run[0].value
	trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
	space := s[:len(s)-len(trimmed)]
	if space != "" {
		cp := *run[0]
		cp.value = trimmed
		run[0] = &cp
	}
	return space
}

func trimTrailingSpace(run []*mdNode) string {
	last := len(run) - 1
	if last < 0 || run[last].kind != "text" {
		return ""
	}
	s := run[last].value
	trimmed := strings.TrimRightFunc(s, unicode.IsSpace)
	space := s[len(trimmed):]
	if space != "" {
		cp := *run[last]
		cp.value = trimmed
		run[last] = &cp
	}
	return space
}

func parseComparable(markdown string) *mdNode {
	src := []byte(normalizeInput(markdown))
	doc := parser.Parse(text.NewReader(src))
	conv := astConverter{
		src:      src,
		usedRefs: collectUsedRefs(doc),
	}
	root := conv.convertNode(doc)[0]
	normalizeTree(root)
	liftCodeOutOfEmphasis(root)
	return root
}

type token struct {
	isChar bool
	ch     rune
	node   *mdNode
}

func tokenize(children []*mdNode) []token {
	var out []token
	for _, child := range children {
		if child.kind == "text" {
			for _, r := range child.value {
				out = append(out, token{isChar: true, ch: r})
			}
		} else {
			out = append(out, token{node: child})
		}
	}
	return out
}

func hasLinkLabel(children []*mdNode) bool {
	for _, c := range children {
		switch c.kind {
		case "text", "inlineCode":
			if strings.TrimSpace(c.value) != "" {
				return true
			}
		default:
			if hasLinkLabel(c.children) {
				return true
			}
		}
	}
	return false
}

// autoLinkText returns the bare text a server-generated link replaced.
func autoLinkText(node *mdNode) (string, bool) {
	if node.kind != "link" || node.title != "" {
		return "", false
	}
	if linearResourceURLRe.MatchString(node.url) && hasLinkLabel(node.children) {
		return node.url, true
	}
	if len(node.children) != 1 || node.children[0].kind != "text" {
		return "", false
	}
	label := node.children[0].value
	if m := linearIssueURLRe.FindStringSubmatch(node.url); m != nil && m[1] == label {
		return node.url, true
	}
	if bareHTTPRe.MatchString(label) && encodeNonAscii(node.url) == encodeNonAscii(label) {
		return label, true
	}
	if !strings.HasPrefix(node.url, "http://") {
		return "", false
	}
	if !bareDomainRe.MatchString(label) {
		return "", false
	}
	if encodeNonAscii(node.url[len("http://"):]) != encodeNonAscii(label) {
		return "", false
	}
	return label, true
}

func isASCIIWord(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

func bareTextBoundary(w []token, start, length int) bool {
	if start > 0 && w[start-1].isChar {
		b := w[start-1].ch
		if isASCIIWord(b) || b == '.' || b == '@' || b == '/' || b == ':' || b == '-' {
			return false
		}
	}
	end := start + length
	if end >= len(w) || !w[end].isChar {
		return true
	}
	after := w[end].ch
	if isASCIIWord(after) || after == '/' || after == '@' || after == '-' {
		return false
	}
	if end+1 >= len(w) {
		return true
	}
	next := w[end+1]
	if !next.isChar {
		return after != '?' && after != '#' && after != ':'
	}
	if after == '?' || after == '#' {
		return unicode.IsSpace(next.ch)
	}
	if after == ':' {
		return next.ch < '0' || next.ch > '9'
	}
	return !(after == '.' && (isASCIIWord(next.ch) || next.ch == '%'))
}

// profileMention returns the handle of a Linear profile URL that starts at
// w[i], as a link without title (any label) or as bare text, and how many
// written tokens it spans.
func profileMention(w []token, i int) (string, int, bool) {
	if !w[i].isChar {
		node := w[i].node
		if node.kind != "link" || node.title != "" {
			return "", 0, false
		}
		m := linearProfileURLRe.FindStringSubmatch(node.url)
		if m == nil || len(m[0]) != len(node.url) {
			return "", 0, false
		}
		return m[1], 1, true
	}
	var b strings.Builder
	for k := i; k < len(w) && w[k].isChar; k++ {
		b.WriteRune(w[k].ch)
	}
	m := linearProfileURLRe.FindStringSubmatch(b.String())
	if m == nil || !bareTextBoundary(w, i, len(m[0])) {
		return "", 0, false
	}
	return m[1], len(m[0]), true
}

// mentionAt reports whether a holds exactly "@" + handle at j, not followed by
// more handle characters.
func mentionAt(a []token, j int, handle string) bool {
	end := j + 1 + len(handle)
	if end > len(a) {
		return false
	}
	for k, ch := range "@" + handle {
		if !a[j+k].isChar || a[j+k].ch != ch {
			return false
		}
	}
	if end >= len(a) || !a[end].isChar {
		return true
	}
	next := a[end].ch
	if next == '.' {
		return end+1 >= len(a) || !a[end+1].isChar || !(isASCIIWord(a[end+1].ch) || a[end+1].ch == '-')
	}
	return !isASCIIWord(next) && next != '-'
}

func matchWrittenText(w []token, start int, want string) (int, bool) {
	chars := []rune(want)
	if start+len(chars) > len(w) {
		return 0, false
	}
	for offset, ch := range chars {
		tok := w[start+offset]
		if tok.isChar {
			if tok.ch != ch {
				return 0, false
			}
		} else if ch == '\n' && tok.node.kind == "backslashBreak" {
			continue
		} else {
			return 0, false
		}
	}
	return len(chars), true
}

func paragraphMatchesHTMLBlock(p *mdNode, htmlText string) bool {
	w := tokenize(p.children)
	n, ok := matchWrittenText(w, 0, htmlText)
	return ok && n == len(w)
}

func sameNode(written, actual *mdNode) bool {
	if written.kind == "paragraph" && actual.kind == "htmlBlock" {
		return paragraphMatchesHTMLBlock(written, actual.value)
	}
	if !nodePropsMatch(written, actual) {
		return false
	}
	w := tokenize(written.children)
	a := tokenize(actual.children)
	i, j := 0, 0
	for i < len(w) && j < len(a) {
		left, right := w[i], a[j]
		if right.isChar && right.ch == '@' {
			if handle, n, ok := profileMention(w, i); ok && mentionAt(a, j, handle) {
				i += n
				j += 1 + len(handle)
				continue
			}
		}
		if right.isChar {
			if !left.isChar && left.node.kind == "backslashBreak" && right.ch == '\n' {
				i++
				j++
				continue
			}
			if !left.isChar || left.ch != right.ch {
				return false
			}
			i++
			j++
			continue
		}
		if !left.isChar && sameNode(left.node, right.node) {
			i++
			j++
			continue
		}
		if !left.isChar && left.node.kind == "definition" && left.node.usedDef {
			i++
			continue
		}
		if right.node.kind == "rawHTML" {
			if n, ok := matchWrittenText(w, i, right.node.value); ok {
				i += n
				j++
				continue
			}
			return false
		}
		label, ok := autoLinkText(right.node)
		if !ok {
			return false
		}
		n, ok := matchWrittenText(w, i, label)
		if !ok || !bareTextBoundary(w, i, n) {
			return false
		}
		i += n
		j++
	}
	for i < len(w) && !w[i].isChar && w[i].node.kind == "definition" && w[i].node.usedDef {
		i++
	}
	return i == len(w) && j == len(a)
}

// Compare checks how read-back actual Markdown matches the written Markdown.
// The comparison is directional: bare domains and Linear resource URLs
// auto-linked by Linear in actual may match bare text in written, email
// autolinks (<addr>) in written may match [addr](mailto:addr) in actual,
// reference link definitions consumed by links/images in written may be
// inlined in actual, link title attributes in written may be stripped in
// actual, profile URLs (bare or linked) in written may match an @handle
// mention in actual, backslash hard line breaks in written may match plain
// newlines in actual, and decoded HTML entities in written may match raw HTML
// in actual, while reverse rewrites and explicit links dropped in actual are
// reported as Different.
func Compare(written, actual string) Result {
	if written == actual {
		return Exact
	}
	if sameNode(parseComparable(written), parseComparable(actual)) {
		return Normalized
	}
	return Different
}
