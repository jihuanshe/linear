package cli

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"golang.org/x/term"
)

const oauthRedirect = "http://127.0.0.1:43129/oauth/callback"

func browserCode(rt *Runtime, clientID string, manual bool) (code, verifier string, err error) {
	return authorizeBrowser(rt, clientID, manual, openBrowser)
}

func authorizeBrowser(rt *Runtime, clientID string, manual bool, open func(string) error) (code, verifier string, err error) {
	ctx, cancel := context.WithTimeout(rt.DispatchCtx, 5*time.Minute)
	defer cancel()
	for _, key := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"} {
		if v, _ := rt.BaseEnv(key); v != "" {
			manual = true
		}
	}
	state := rand.Text()
	var secret [32]byte
	rand.Read(secret[:])
	verifier = base64.RawURLEncoding.EncodeToString(secret[:])
	digest := sha256.Sum256([]byte(verifier))
	link := "https://linear.app/oauth/authorize?" + url.Values{
		"client_id": {clientID}, "redirect_uri": {oauthRedirect}, "response_type": {"code"},
		"scope": {"read,write"}, "actor": {"user"}, "state": {state},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])},
	}.Encode()

	if ctx.Err() == nil {
		if manual {
			fmt.Fprintln(rt.Stderr, "Open this URL to authorize Linear:", link)
			code, err = pasteOAuthCallback(ctx, rt, state)
		} else {
			code, err = listenOAuthCallback(ctx, rt.Stderr, link, state, open)
		}
	}
	if ctx.Err() != nil {
		if ctx.Err() == context.Canceled && rt.DispatchCtx != nil {
			return "", "", clierr.Signal(graphql.SignalCodeFromContext(rt.DispatchCtx), clierr.EffectNone)
		}
		if ctx.Err() == context.DeadlineExceeded {
			return "", "", clierr.Auth("Linear authorization timed out.", "Retry login.")
		}
		return "", "", clierr.Auth("Linear authorization cancelled.", "")
	}
	if err != nil {
		return "", "", err
	}
	return code, verifier, nil
}

// Never return URL parsing errors. Their messages can contain the authorization code.
func parseOAuthCallback(raw, state string) (string, error) {
	invalid := clierr.Validation("Invalid Linear callback URL.", "Use the complete redirect URL from this login attempt.")
	base, query, ok := strings.Cut(raw, "?")
	if !ok || base != oauthRedirect || strings.ContainsAny(query, "#\r\n\t ") {
		return "", invalid
	}
	params, err := url.ParseQuery(query)
	if err != nil || params.Get("state") != state {
		return "", invalid
	}
	for _, values := range params {
		if len(values) != 1 {
			return "", invalid
		}
	}
	if params.Has("error") {
		return "", clierr.Auth("Linear authorization was declined or failed.", "Retry login.")
	}
	code := params.Get("code")
	if code == "" || strings.IndexFunc(code, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
		return "", invalid
	}
	return code, nil
}

func pasteOAuthCallback(ctx context.Context, rt *Runtime, state string) (string, error) {
	fmt.Fprint(rt.Stderr, "After authorization, paste the full redirect URL even if the page fails to load: ")
	defer fmt.Fprintln(rt.Stderr)
	fd := -1
	if f, ok := rt.Stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fd = int(f.Fd())
		original, err := term.GetState(fd)
		if err != nil {
			return "", clierr.Validation("Could not read terminal settings.", "")
		}
		// ReadPassword can still be blocked when the login is interrupted.
		defer term.Restore(fd, original)
	}
	line := make(chan string, 1)
	go func() {
		defer close(line)
		if fd >= 0 {
			if raw, err := term.ReadPassword(fd); err == nil {
				line <- string(raw)
			}
		} else {
			scanner := bufio.NewScanner(rt.Stdin)
			if scanner.Scan() {
				line <- scanner.Text()
			}
		}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case raw, ok := <-line:
		if !ok {
			return "", clierr.Validation("Could not read the Linear redirect URL.", "")
		}
		return parseOAuthCallback(strings.TrimSpace(raw), state)
	}
}

func listenOAuthCallback(ctx context.Context, stderr io.Writer, link, state string, open func(string) error) (string, error) {
	redirect, _ := url.Parse(oauthRedirect)
	listener, err := net.Listen("tcp4", redirect.Host)
	if err != nil {
		return "", clierr.Network("Cannot listen for the Linear callback on "+redirect.Host+".", "Retry with `--no-browser`.", err)
	}
	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method != http.MethodGet || r.Host != redirect.Host || r.URL.IsAbs() || r.URL.EscapedPath() != redirect.Path {
			http.NotFound(w, r)
			return
		}
		code, err := parseOAuthCallback(oauthRedirect+"?"+r.URL.RawQuery, state)
		if err != nil {
			http.Error(w, "Invalid or declined authorization.", http.StatusBadRequest)
			// Unrelated requests must not terminate a pending login.
			if clierr.As(err).Code != clierr.AuthError {
				return
			}
		} else {
			fmt.Fprintln(w, "Authorization received. Return to the terminal.")
		}
		select {
		case done <- result{code, err}:
		default:
		}
	})
	defer server.Close()
	go func() {
		if err := server.Serve(listener); err != http.ErrServerClosed {
			done <- result{err: clierr.Network("Linear callback listener failed.", "Retry with `--no-browser`.", err)}
		}
	}()
	fmt.Fprintln(stderr, "Open this URL to authorize Linear:", link)
	if open(link) != nil {
		fmt.Fprintln(stderr, "Could not open the browser automatically. Open the link above.")
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-done:
		shutdown, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		server.Shutdown(shutdown)
		return res.code, res.err
	}
}
