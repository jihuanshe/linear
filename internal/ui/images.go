package ui

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"golang.org/x/term"
)

// Kitty Unicode placements follow schpet/linear-cli's platform/kitty.rs
// (Peter Schilling and contributors, ISC, see LICENSE). The first 80 marks
// from kitty's rowcolumn-diacritics.txt identify zero-based rows and columns.
var marks = []rune("\u0305\u030d\u030e\u0310\u0312\u033d\u033e\u033f\u0346\u034a" +
	"\u034b\u034c\u0350\u0351\u0352\u0357\u035b\u0363\u0364\u0365" +
	"\u0366\u0367\u0368\u0369\u036a\u036b\u036c\u036d\u036e\u036f" +
	"\u0483\u0484\u0485\u0486\u0487\u0592\u0593\u0594\u0595\u0597" +
	"\u0598\u0599\u059c\u059d\u059e\u059f\u05a0\u05a1\u05a8\u05a9" +
	"\u05ab\u05ac\u05af\u05c4\u0610\u0611\u0612\u0613\u0614\u0615" +
	"\u0616\u0617\u0657\u0658\u0659\u065a\u065b\u065d\u065e\u06d6" +
	"\u06d7\u06d8\u06d9\u06da\u06db\u06dc\u06df\u06e0\u06e1\u06e2")

// InlineImages shares a byte budget and terminal placements across a detail
// view. Only placeholder text goes through the pager.
type InlineImages struct {
	ctx           context.Context
	authorize     func(context.Context) (string, error)
	out           io.Writer
	width, height int
	remaining     int
	grids         map[string]string
	cells         int
	cachePrivate  bool
}

func supportsImages() bool {
	name := os.Getenv("TERM")
	_, plain := os.LookupEnv("NO_COLOR")
	if plain || name == "dumb" || os.Getenv("TMUX") != "" || os.Getenv("STY") != "" || strings.HasPrefix(name, "screen") || strings.HasPrefix(name, "tmux") {
		return false
	}
	switch os.Getenv("TERM_PROGRAM") {
	case "rex", "kitty", "ghostty":
		return true
	case "":
		return name == "xterm-kitty" || name == "xterm-ghostty" || os.Getenv("KITTY_WINDOW_ID") != ""
	}
	return false
}

func (s *Style) EnableImages(ctx context.Context, out io.Writer, authorize func(context.Context) (string, error), cachePrivate bool) bool {
	if !s.TTY || !s.Enabled || !supportsImages() {
		return false
	}
	w, h := 80, 24
	if f, ok := out.(*os.File); ok {
		if !term.IsTerminal(int(f.Fd())) {
			return false
		}
		if x, y, err := term.GetSize(int(f.Fd())); err == nil && x > 0 && y > 0 {
			w, h = x, y
		}
	}
	s.images = &InlineImages{ctx: ctx, out: out, authorize: authorize, width: w, height: h, remaining: maxTotalBytes, grids: make(map[string]string), cachePrivate: cachePrivate}
	return true
}

func (s Style) HasImages() bool {
	return s.images != nil && s.images.cells > 0
}

// MarkdownBody preserves the original links and inserts previews below their
// lines. Parse sanitized text so a remote escape cannot become terminal input.
func (s Style) MarkdownBody(body string, indent int) string {
	body = s.SanitizeBody(body)
	im := s.images
	if im == nil || !strings.Contains(body, "![") || im.width <= indent+1 {
		return body
	}
	doc := goldmark.DefaultParser().Parse(text.NewReader([]byte(body)))
	var out strings.Builder
	at := 0
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		pic, ok := n.(*ast.Image)
		if !entering || !ok {
			return ast.WalkContinue, nil
		}
		// Bound placeholder expansion even for repeated references to one PNG.
		if im.cells >= 1<<20 || im.ctx.Err() != nil {
			return ast.WalkStop, nil
		}
		raw := string(pic.Destination)
		grid, seen := im.grids[raw]
		// A nested reply can have less space than the original placement.
		firstRow, _, _ := strings.Cut(strings.TrimPrefix(grid, "\n"), "\n")
		available := im.width - indent - 1
		if !seen || strings.Count(firstRow, "\U0010eeee") > available {
			grid = im.draw(raw, available)
			im.grids[raw] = grid
		}
		if grid != "" {
			if start := pic.Pos(); start >= at {
				end, _, _ := strings.Cut(body[start:], "\n")
				next := start + len(end)
				out.WriteString(body[at:next])
				at = next
			}
			out.WriteString(grid)
			im.cells += strings.Count(grid, "\U0010eeee")
		}
		return ast.WalkSkipChildren, nil
	})
	out.WriteString(body[at:])
	return out.String()
}

func (im *InlineImages) draw(raw string, available int) string {
	data, size := im.load(raw)
	if data == nil {
		return ""
	}
	// Approximate an 8x16 cell. Fit within one screen, preserving aspect.
	w, h := size.Width, size.Height
	cols := min(available, len(marks), (w+7)/8)
	rows := (cols*h + 2*w - 1) / (2 * w)
	if limit := min(len(marks), max(1, im.height-2)); rows > limit {
		rows = limit
		cols = min(cols, (2*w*rows+h-1)/h)
	}
	digest := sha256.Sum256(append(data, byte(cols), byte(rows)))
	id := max(1, binary.BigEndian.Uint32(digest[:4])>>8)
	// Each APC carries at most 4096 base64 characters.
	params := fmt.Sprintf("a=t,f=100,t=d,i=%d,", id)
	for len(data) > 0 {
		n := min(3072, len(data))
		more := 0
		if n < len(data) {
			more = 1
		}
		if _, err := fmt.Fprintf(im.out, "\x1b_G%sq=2,m=%d;%s\x1b\\", params, more, base64.StdEncoding.EncodeToString(data[:n])); err != nil {
			return ""
		}
		params = ""
		data = data[n:]
	}
	if _, err := fmt.Fprintf(im.out, "\x1b_Ga=p,U=1,i=%d,c=%d,r=%d,q=2\x1b\\", id, cols, rows); err != nil {
		return ""
	}
	var grid strings.Builder
	for y := range rows {
		fmt.Fprintf(&grid, "\n\x1b[38;2;%d;%d;%dm", id>>16, (id>>8)&255, id&255)
		for x := range cols {
			grid.WriteRune('\U0010eeee')
			grid.WriteRune(marks[y])
			grid.WriteRune(marks[x])
		}
		grid.WriteString("\x1b[39m")
	}
	return grid.String()
}
