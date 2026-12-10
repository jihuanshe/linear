// Package ui provides ANSI-, OSC-8-, emoji-, and CJK-width-aware terminal
// formatting powered by github.com/charmbracelet/x/ansi. When NO_COLOR is set
// or stdout is not a TTY, output stays plain text with zero escape sequences.
package ui

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// Style holds color/link activation for a single human stdout stream.
type Style struct {
	Enabled bool
}

func NewStyle(tty bool) Style {
	if !tty {
		return Style{Enabled: false}
	}
	if _, ok := os.LookupEnv("NO_COLOR"); ok && os.Getenv("NO_COLOR") != "" {
		return Style{Enabled: false}
	}
	if os.Getenv("TERM") == "dumb" {
		return Style{Enabled: false}
	}
	return Style{Enabled: true}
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
	if !s.Enabled || url == "" {
		return label
	}
	return ansi.SetHyperlink(asciiURL(url)) + label + ansi.ResetHyperlink()
}

// asciiURL percent-encodes every non-ASCII byte. Linear issue URLs carry
// UTF-8 title slugs, and a byte such as 0x9C (inside 看) reads as the C1
// string terminator, which would end the OSC-8 sequence early and count the
// rest of the URL as visible text.
func asciiURL(url string) string {
	var b strings.Builder
	for i := 0; i < len(url); i++ {
		if c := url[i]; c >= 0x80 {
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

// Wrap wraps text to at most w terminal columns (ANSI/CJK safe).
func Wrap(s string, w int) string {
	if w <= 0 {
		return s
	}
	return ansi.Wrap(s, w, "")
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
			cell := sanitizeCell(row[i])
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
				cell = sanitizeCell(row[i])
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

func sanitizeCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return s
}

// RenderCard renders a compact entity header + aligned metadata block + body
// (used by `issue get`, `project get`, `initiative get`, `document get`).
func (s Style) RenderCard(w io.Writer, title string, url string, fields [][2]string, body string) {
	header := s.Bold(title)
	if url != "" {
		header = s.Link(url, header)
	}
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
		_, _ = fmt.Fprintf(w, "\n%s\n", strings.TrimRight(body, "\n"))
	}
}
