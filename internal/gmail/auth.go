package gmail

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	api "google.golang.org/api/gmail/v1"
)

// scope is the least that allows moving mail to Trash. It would also allow
// sending, which guard refuses.
const scope = api.GmailModifyScope

const (
	credentialsFile = "credentials.json"
	tokenFile       = "token.json"
)

// savedToken remembers what access a token gives, so that asking for more later
// leads to a new sign-in.
type savedToken struct {
	Scope string        `json:"scope"`
	Token *oauth2.Token `json:"token"`
}

// Dir is where the credentials and the token are kept.
func Dir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "mailsql"), nil
}

// Open connects to Gmail. If there is no valid sign-in it starts one in the
// browser and writes what to do to out. Without a cacheDir it keeps no cache.
func Open(ctx context.Context, dir, cacheDir string, out io.Writer) (*Client, error) {
	conf, err := loadConfig(dir)
	if err != nil {
		return nil, err
	}
	tok, err := session(ctx, conf, filepath.Join(dir, tokenFile), out, openBrowser)
	if err != nil {
		return nil, err
	}
	// Refreshing uses POST, so the token source must not go through the
	// guarded client. It does not: only the requests it signs do.
	c, err := newClient(ctx, conf.Client(ctx, tok))
	if err != nil || cacheDir == "" {
		return c, err
	}
	p, err := c.profile(ctx)
	if err != nil {
		return nil, err
	}
	c.cache, err = openCache(cacheDir, p.EmailAddress)
	return c, err
}

func loadConfig(dir string) (*oauth2.Config, error) {
	path := filepath.Join(dir, credentialsFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no Google credentials at %s; see \"Set up Gmail\" in README.md, or use --demo", path)
	}
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	var kind struct{ Installed *struct{} }
	if err := json.Unmarshal(data, &kind); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if kind.Installed == nil {
		return nil, fmt.Errorf("%s is not for a desktop app; create an OAuth client of type \"Desktop app\"", path)
	}
	return google.ConfigFromJSON(data, scope)
}

// session returns a working token: the saved one, or one from a new sign-in.
func session(ctx context.Context, conf *oauth2.Config, path string, out io.Writer, browse func(string) error) (*oauth2.Token, error) {
	if data, err := os.ReadFile(path); err == nil {
		var saved savedToken
		if json.Unmarshal(data, &saved) == nil && saved.Token != nil && saved.Scope == scope {
			tok, err := conf.TokenSource(ctx, saved.Token).Token()
			var refused *oauth2.RetrieveError
			switch {
			case err == nil:
				return tok, save(path, tok)
			case !errors.As(err, &refused) || refused.ErrorCode != "invalid_grant":
				return nil, fmt.Errorf("signing in to Gmail: %w", err)
			}
			fmt.Fprintln(out, "The Gmail sign-in has expired or was withdrawn.")
		} else if saved.Token != nil {
			fmt.Fprintln(out, "mailsql needs a new sign-in, because it can now move mail to Trash.")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	tok, err := signIn(ctx, conf, out, browse)
	if err != nil {
		return nil, fmt.Errorf("signing in to Gmail: %w", err)
	}
	return tok, save(path, tok)
}

// save replaces the token file in one step, readable only by the user.
func save(path string, tok *oauth2.Token) error {
	data, err := json.Marshal(savedToken{scope, tok})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "token*.json") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// signIn lets the user grant access in the browser, which then hands a code to
// a server on this computer.
func signIn(ctx context.Context, conf *oauth2.Config, out io.Writer, browse func(string) error) (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, 5*time.Minute, errors.New("nobody signed in within 5 minutes"))
	defer cancel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	c := *conf
	c.RedirectURL = "http://" + ln.Addr().String()
	state, verifier := rand.Text(), oauth2.GenerateVerifier()

	type answer struct {
		code string
		err  error
	}
	answers := make(chan answer, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/" || q.Get("state") != state {
			http.Error(w, "This is not the sign-in mailsql is waiting for.", http.StatusBadRequest)
			return
		}
		a := answer{code: q.Get("code")}
		if a.code == "" {
			a.err = fmt.Errorf("Google answered %q", q.Get("error"))
		}
		select {
		case answers <- a:
		default:
		}
		io.WriteString(w, "You can close this tab and go back to mailsql.\n")
	})}
	go srv.Serve(ln)
	defer func() { // let the browser get its last page
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()

	url := c.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce, oauth2.S256ChallengeOption(verifier))
	fmt.Fprintf(out, "Sign in to Gmail in your browser. Google will list more than mailsql does, such as\n"+
		"sending mail: mailsql only reads mail and moves it to Trash.\nIf no browser opens, go to:\n\n%s\n\n", url)
	browse(url) // if this fails, the address above still works

	var a answer
	select {
	case a = <-answers:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	if a.err != nil {
		return nil, a.err
	}
	tok, err := c.Exchange(ctx, a.code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, err
	}
	granted, _ := tok.Extra("scope").(string)
	if !slices.Contains(strings.Fields(granted), scope) {
		return nil, errors.New("access to Gmail was not granted; tick its box on the Google page")
	}
	if tok.RefreshToken == "" {
		return nil, errors.New("Google sent no refresh token")
	}
	return tok, nil
}

func openBrowser(url string) error {
	name, args := "xdg-open", []string{url}
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", url}
	}
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}
