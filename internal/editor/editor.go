// Package editor resolves the user's external editor in the documented order
// (`git config --global core.editor` -> `$EDITOR` -> `$VISUAL`), splits the
// command string into argv respecting POSIX quotes (supporting `code --wait`),
// and launches it without a shell.
package editor

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jihuanshe/linear/internal/clierr"
)

// SplitCommand parses an editor command line into argv tokens supporting
// single quotes, double quotes (`\"` / `\\`), and unquoted backslash escapes.
func SplitCommand(cmd string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case c == '\'':
			end := strings.IndexByte(cmd[i+1:], '\'')
			if end < 0 {
				return nil, clierr.Validation(fmt.Sprintf("Invalid editor command (unterminated single quote): %q", cmd), "Fix core.editor, $EDITOR, or $VISUAL.")
			}
			cur.WriteString(cmd[i+1 : i+1+end])
			i += end + 1
			inWord = true
		case c == '"':
			i++
			closed := false
			for ; i < len(cmd); i++ {
				if cmd[i] == '"' {
					closed = true
					break
				}
				if cmd[i] == '\\' && i+1 < len(cmd) && (cmd[i+1] == '"' || cmd[i+1] == '\\') {
					i++
				}
				cur.WriteByte(cmd[i])
			}
			if !closed {
				return nil, clierr.Validation(fmt.Sprintf("Invalid editor command (unterminated double quote): %q", cmd), "Fix core.editor, $EDITOR, or $VISUAL.")
			}
			inWord = true
		case c == '\\':
			if i+1 >= len(cmd) {
				return nil, clierr.Validation(fmt.Sprintf("Invalid editor command (trailing backslash): %q", cmd), "Fix core.editor, $EDITOR, or $VISUAL.")
			}
			i++
			cur.WriteByte(cmd[i])
			inWord = true
		case unicode.IsSpace(rune(c)):
			if inWord {
				args = append(args, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		args = append(args, cur.String())
	}
	if len(args) == 0 {
		return nil, clierr.Validation("Editor command is empty.", "Configure `git config --global core.editor`, `$EDITOR`, or `$VISUAL`.")
	}
	return args, nil
}

// Resolve selects the editor command in order:
//  1. `git config --global core.editor`
//  2. `$EDITOR`
//  3. `$VISUAL`
func Resolve(getenv func(string) string) ([]string, error) {
	if out, err := exec.Command("git", "config", "--global", "core.editor").Output(); err == nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			return SplitCommand(s)
		}
	}
	if s := strings.TrimSpace(getenv("EDITOR")); s != "" {
		return SplitCommand(s)
	}
	if s := strings.TrimSpace(getenv("VISUAL")); s != "" {
		return SplitCommand(s)
	}
	return nil, clierr.Validation(
		"No editor configured.",
		"Set `git config --global core.editor`, `$EDITOR`, or `$VISUAL`, or pass `--body`/`--body-file`.",
	)
}

// Edit opens initial in the resolved editor using a temporary `.md` file and
// returns the edited UTF-8 contents.
func Edit(initial string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) (string, error) {
	argv, err := Resolve(getenv)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "linear-edit-*.md")
	if err != nil {
		return "", clierr.Wrap(clierr.InternalError, "Failed to create temporary editor file.", "", err)
	}
	path := f.Name()
	defer func() { _ = os.Remove(path) }()
	if _, err := f.WriteString(initial); err != nil {
		_ = f.Close()
		return "", clierr.Wrap(clierr.InternalError, "Failed to write temporary editor file.", "", err)
	}
	if err := f.Close(); err != nil {
		return "", clierr.Wrap(clierr.InternalError, "Failed to close temporary editor file.", "", err)
	}

	cmdArgs := append(argv[1:], path)
	cmd := exec.Command(argv[0], cmdArgs...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return "", clierr.Wrap(
			clierr.ValidationError,
			fmt.Sprintf("Editor %q failed: %v", argv[0], err),
			"Fix your editor configuration or pass `--body`/`--body-file`.",
			err,
		)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", clierr.Wrap(clierr.InternalError, "Failed to read edited file.", "", err)
	}
	if !utf8.Valid(raw) {
		return "", clierr.Validation("Edited file is not valid UTF-8.", "Save the file using UTF-8 encoding.")
	}
	return string(raw), nil
}
