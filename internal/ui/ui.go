// Package ui provides ANSI-, OSC-8-, emoji-, and CJK-width-aware terminal
// formatting powered by github.com/charmbracelet/x/ansi. When NO_COLOR is set
// or stdout is not a TTY, output stays plain text with zero escape sequences.
package ui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// Style holds color/link activation for a single human stdout stream.
type Style struct {
	TTY     bool
	Enabled bool
	images  *InlineImages
}

func NewStyle(tty bool) Style {
	if !tty {
		return Style{TTY: false, Enabled: false}
	}
	if _, ok := os.LookupEnv("NO_COLOR"); ok && os.Getenv("NO_COLOR") != "" {
		return Style{TTY: true, Enabled: false}
	}
	if os.Getenv("TERM") == "dumb" {
		return Style{TTY: true, Enabled: false}
	}
	return Style{TTY: true, Enabled: true}
}

// SanitizeSingleLine replaces line breaks and tabs with spaces and replaces
// every other C0/C1 control character (including ESC and CSI) with U+FFFD so
// remote Linear text cannot inject terminal escape sequences.
func SanitizeSingleLine(s string) string {
	if !hasControl(s) {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", " ")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case unicode.IsControl(r):
			b.WriteRune('\uFFFD')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SanitizeMultiline normalizes CRLF/CR to LF, keeps LF and TAB, and replaces
// every other C0/C1 control character with U+FFFD.
func SanitizeMultiline(s string) string {
	if !hasControlExceptLFAndTab(s) {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == '\r':
			b.WriteByte('\n')
		case unicode.IsControl(r):
			b.WriteRune('\uFFFD')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasControlExceptLFAndTab(s string) bool {
	for _, r := range s {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// SanitizeLine strips control characters when writing to a terminal and leaves
// piped output untouched.
func (s Style) SanitizeLine(t string) string {
	if !s.TTY {
		return t
	}
	return SanitizeSingleLine(t)
}

// SanitizeRow returns a table row with every cell sanitized for terminal
// output. Use for rows whose cells contain no pre-applied Style escapes.
func (s Style) SanitizeRow(cells ...string) []string {
	if !s.TTY {
		return cells
	}
	out := make([]string, len(cells))
	for i, c := range cells {
		out[i] = SanitizeSingleLine(c)
	}
	return out
}

// SanitizeBody strips control characters from multiline text on a terminal and
// leaves piped output untouched.
func (s Style) SanitizeBody(t string) string {
	if !s.TTY {
		return t
	}
	return SanitizeMultiline(t)
}

func (s Style) Bold(t string) string {
	if !s.Enabled {
		return t
	}
	return "\x1b[1m" + t + "\x1b[0m"
}

func (s Style) Dim(t string) string {
	if !s.Enabled {
		return t
	}
	return "\x1b[2m" + t + "\x1b[0m"
}

func (s Style) Color(code, t string) string {
	if !s.Enabled || code == "" {
		return t
	}
	return "\x1b[" + code + "m" + t + "\x1b[0m"
}

// StatusBadge styles workflow, project, or initiative state names cleanly.
func (s Style) StatusBadge(stateType, label string) string {
	if label == "" {
		return "-"
	}
	label = s.SanitizeLine(label)
	switch strings.ToLower(stateType) {
	case "started", "active":
		return s.Color("33", label) // yellow
	case "completed", "done":
		return s.Color("32", label) // green
	case "canceled", "cancelled", "duplicate":
		return s.Dim(label)
	case "triage", "paused":
		return s.Color("35", label) // magenta
	case "backlog", "planned", "unstarted":
		return s.Color("36", label) // cyan
	default:
		return label
	}
}

// Link wraps label in an OSC-8 hyperlink when terminal styling is enabled.
func (s Style) Link(url, label string) string {
	label = s.SanitizeLine(label)
	if !s.Enabled || url == "" {
		return label
	}
	return ansi.SetHyperlink(asciiURL(url)) + label + ansi.ResetHyperlink()
}

// asciiURL percent-encodes every control byte and non-ASCII byte. Linear issue
// URLs carry UTF-8 title slugs, and a byte such as 0x9C (inside 看) reads as
// the C1 string terminator, which would end the OSC-8 sequence early and count
// the rest of the URL as visible text.
func asciiURL(url string) string {
	var b strings.Builder
	for i := 0; i < len(url); i++ {
		if c := url[i]; c < 0x20 || c >= 0x7f {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Width returns the terminal display width ignoring ANSI/OSC-8 escapes and
// correctly accounting for wide CJK characters, combining marks, and emoji.
func Width(s string) int {
	return ansi.StringWidth(s)
}

// PadRight pads s with ASCII spaces to display width w (ANSI/CJK safe).
func PadRight(s string, w int) string {
	cw := ansi.StringWidth(s)
	if cw >= w {
		return s
	}
	return s + strings.Repeat(" ", w-cw)
}

// Truncate clips s to at most w terminal columns with an ellipsis.
func Truncate(s string, w int) string {
	if w <= 0 || ansi.StringWidth(s) <= w {
		return s
	}
	return ansi.Truncate(s, w, "…")
}

// RenderTable writes an aligned plain/styled table with CJK-safe column widths.
func (s Style) RenderTable(w io.Writer, headers []string, rows [][]string, maxWidths []int) {
	if len(headers) == 0 {
		return
	}
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = Width(h)
	}
	for _, row := range rows {
		for i := 0; i < len(headers) && i < len(row); i++ {
			cell := s.sanitizeTableCell(row[i])
			if i < len(maxWidths) && maxWidths[i] > 0 {
				cell = Truncate(cell, maxWidths[i])
			}
			if cw := Width(cell); cw > widths[i] {
				widths[i] = cw
			}
		}
	}
	var hb strings.Builder
	for i, h := range headers {
		if i > 0 {
			hb.WriteString("  ")
		}
		if i == len(headers)-1 {
			hb.WriteString(s.Bold(h))
		} else {
			hb.WriteString(s.Bold(PadRight(h, widths[i])))
		}
	}
	_, _ = fmt.Fprintln(w, hb.String())

	for _, row := range rows {
		var rb strings.Builder
		for i := range headers {
			if i > 0 {
				rb.WriteString("  ")
			}
			cell := ""
			if i < len(row) {
				cell = s.sanitizeTableCell(row[i])
			}
			if i < len(maxWidths) && maxWidths[i] > 0 {
				cell = Truncate(cell, maxWidths[i])
			}
			if i == len(headers)-1 {
				rb.WriteString(cell)
			} else {
				rb.WriteString(PadRight(cell, widths[i]))
			}
		}
		_, _ = fmt.Fprintln(w, rb.String())
	}
}

func (s Style) sanitizeTableCell(cell string) string {
	if s.TTY && !s.Enabled {
		// No ANSI/OSC-8 styling is emitted when s.Enabled is false, so strip
		// every control character unconditionally on TTYs (e.g. NO_COLOR=1).
		return SanitizeSingleLine(cell)
	}
	cell = strings.ReplaceAll(cell, "\r\n", " ")
	cell = strings.ReplaceAll(cell, "\n", " ")
	cell = strings.ReplaceAll(cell, "\t", " ")
	if !s.TTY {
		return cell
	}
	// Defense in depth when styled: strip C1 controls (including 0x9B CSI)
	// and non-ESC/BEL C0 controls while preserving Style's own ESC/BEL codes.
	var b strings.Builder
	changed := false
	for _, r := range cell {
		if unicode.IsControl(r) && r != '\x1b' && r != '\x07' {
			if !changed {
				b.Grow(len(cell))
				changed = true
			}
			b.WriteRune('\uFFFD')
		} else if changed {
			b.WriteRune(r)
		}
	}
	if !changed {
		return cell
	}
	// Re-run cleanly from start to keep prefix before first control char.
	b.Reset()
	for _, r := range cell {
		if unicode.IsControl(r) && r != '\x1b' && r != '\x07' {
			b.WriteRune('\uFFFD')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// RenderCard renders a compact entity header + aligned metadata block + body
// (used by `issue get`, `project get`, `initiative get`, `document get`).
func (s Style) RenderCard(w io.Writer, title string, url string, fields [][2]string, body string) {
	header := s.SanitizeLine(title)
	if url != "" {
		header = s.Link(url, header)
	}
	header = s.Bold(header)
	_, _ = fmt.Fprintln(w, header)
	labelW := 0
	for _, kv := range fields {
		if kv[1] == "" {
			continue
		}
		if cw := Width(kv[0]); cw > labelW {
			labelW = cw
		}
	}
	for _, kv := range fields {
		if kv[1] == "" {
			continue
		}
		_, _ = fmt.Fprintf(w, "  %s  %s\n", s.Dim(PadRight(kv[0]+":", labelW+1)), kv[1])
	}
	if strings.TrimSpace(body) != "" {
		_, _ = fmt.Fprintf(w, "\n%s\n", strings.TrimRight(s.MarkdownBody(body, 0), "\n"))
	}
}

// RenderFooter writes a TTY-only "View this <kind> on Linear: <url>" footer.
// Piped / non-TTY output is left untouched so scripts see no extra trailing line.
func (s Style) RenderFooter(w io.Writer, kind, url string) {
	if !s.TTY || url == "" {
		return
	}
	label := fmt.Sprintf("View this %s on Linear: ", kind)
	_, _ = fmt.Fprintf(w, "\n%s%s\n", s.Dim(label), s.Link(url, url))
}
