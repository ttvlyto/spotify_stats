// Package login links a Spotify account: it runs the browser authorization
// flow on a loopback listener and stores the user's refresh token.
package login

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/lyto/spotify-poller/internal/spotify"
	"github.com/lyto/spotify-poller/internal/store"
)

const defaultTimeout = 5 * time.Minute

type Store interface {
	UpsertUser(ctx context.Context, u store.NewUser) (bool, error)
}

type Options struct {
	Config  spotify.Config
	Store   Store
	Out     io.Writer
	Timeout time.Duration // how long to wait for the browser; 0 = 5 minutes
}

// AuthURL builds the authorize URL. show_dialog forces Spotify's consent
// screen, so onboarding a friend on a machine where someone else is logged
// in can't silently re-link that other account.
func AuthURL(oc *oauth2.Config, state string) string {
	return oc.AuthCodeURL(state, oauth2.SetAuthURLParam("show_dialog", "true"))
}

// Run prints the authorize URL, waits for Spotify's redirect, and creates or
// updates the user's row.
func Run(ctx context.Context, opts Options) error {
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	oc := opts.Config.OAuth()
	redirect, err := url.Parse(oc.RedirectURL)
	if err != nil {
		return fmt.Errorf("parse redirect URI: %w", err)
	}
	state, err := newState()
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", redirect.Host)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", redirect.Host, err)
	}
	codes := make(chan string, 1)
	errs := make(chan error, 1)
	mux := http.NewServeMux()
	mux.Handle(redirect.Path, callback(state, codes, errs))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	fmt.Fprintf(opts.Out, "Open this URL in a browser on this machine (or tunnel first: ssh -L %s:%s <server>):\n\n  %s\n\n",
		redirect.Port(), redirect.Host, AuthURL(oc, state))

	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var code string
	select {
	case code = <-codes:
	case err := <-errs:
		return err
	case <-wait.Done():
		return fmt.Errorf("no authorization received within %s", timeout)
	}

	tok, err := oc.Exchange(ctx, code)
	if err != nil {
		return fmt.Errorf("exchange code: %w", err)
	}
	if tok.RefreshToken == "" {
		return errors.New("spotify returned no refresh token")
	}
	me, err := spotify.NewFromToken(ctx, opts.Config, tok).Me(ctx)
	if err != nil {
		return err
	}
	scope, _ := tok.Extra("scope").(string)
	created, err := opts.Store.UpsertUser(ctx, store.NewUser{
		SpotifyID:    me.ID,
		DisplayName:  me.DisplayName,
		Country:      me.Country,
		RefreshToken: tok.RefreshToken,
		Scopes:       strings.Fields(scope),
	})
	if err != nil {
		return fmt.Errorf("save user: %w", err)
	}
	status := "existing user, token refreshed"
	if created {
		status = "new user, polling enabled"
	}
	fmt.Fprintf(opts.Out, "linked %q (%s) — %s\n", me.DisplayName, me.ID, status)
	return nil
}

// callback accepts Spotify's redirect. A wrong state is rejected but keeps
// the flow waiting, so a stray request can't abort or hijack the login.
func callback(state string, codes chan<- string, errs chan<- error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("state") != state {
			http.Error(w, "state mismatch", http.StatusBadRequest)
			return
		}
		if e := r.FormValue("error"); e != "" {
			http.Error(w, "authorization denied: "+e, http.StatusForbidden)
			trySend(errs, fmt.Errorf("authorization denied: %s", e))
			return
		}
		code := r.FormValue("code")
		if code == "" {
			http.Error(w, "missing code", http.StatusBadRequest)
			return
		}
		fmt.Fprintln(w, "Authorized. You can close this tab.")
		trySend(codes, code)
	}
}

func trySend[T any](ch chan<- T, v T) {
	select {
	case ch <- v:
	default:
	}
}

func newState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate state: %w", err)
	}
	return hex.EncodeToString(b), nil
}
