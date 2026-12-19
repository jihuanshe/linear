package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/jihuanshe/linear/internal/ui"
)

// Only human issue/document details reach this point. Send APC transfers
// directly to the terminal before starting less on the placeholder text.
func imageView(rt *Runtime, style *ui.Style) (io.Writer, func()) {
	if !style.Enabled || !rt.cfg.InlineImages || rt.Root.Output != "" || rt.Root.Spill != "" {
		return rt.Stdout, func() {}
	}
	ctx, cancel := context.WithTimeout(rt.DispatchCtx, min(rt.Timeout, 15*time.Second))
	cachePrivate := rt.principal != nil && rt.principal.OAuth == nil && rt.principal.UserOAuth == nil
	enabled := style.EnableImages(ctx, rt.Stdout, rt.principal.AuthorizationHeader, cachePrivate)
	stdout, ok := rt.Stdout.(*os.File)
	if !ok || rt.Root.NoPager || os.Getenv("PAGER") == "cat" || !enabled {
		return rt.Stdout, cancel
	}
	var page bytes.Buffer
	return &page, func() {
		cancel()
		if style.HasImages() {
			cmd := exec.Command("less", "-FRX")
			cmd.Stdin, cmd.Stdout, cmd.Stderr = &page, stdout, rt.Stderr
			// The pager only needs xterm controls. Host-specific terminfo may
			// be absent on SSH hosts. Mark kitty's private-use cell printable.
			cmd.Env = []string{"TERM=xterm-256color", "LESSSECURE=1", "LESSCHARSET=utf-8", "LESSUTFCHARDEF=10EEEE:p"}
			if cmd.Start() == nil {
				_ = cmd.Wait()
				return
			}
		}
		_, _ = page.WriteTo(stdout)
	}
}
