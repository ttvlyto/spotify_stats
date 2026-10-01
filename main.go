// Command spotify-poller collects Spotify listening history into Postgres.
//
//	spotify-poller         poll every enabled user once, then exit (run by systemd)
//	spotify-poller login   link a Spotify account through the browser
//
// Environment: SPOTIFY_ID, SPOTIFY_SECRET, DATABASE_URL (required),
// SPOTIFY_REDIRECT_URI (optional).
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lyto/spotify-poller/internal/login"
	"github.com/lyto/spotify-poller/internal/poller"
	"github.com/lyto/spotify-poller/internal/spotify"
	"github.com/lyto/spotify-poller/internal/store"
)

const (
	defaultRedirectURI = "http://127.0.0.1:8080/callback"
	runTimeout         = 5 * time.Minute
	enrichLimit        = 20
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))

	isLogin := len(args) == 1 && args[0] == "login"
	if len(args) > 0 && !isLogin {
		fmt.Fprintln(os.Stderr, "usage: spotify-poller [login]")
		return 1
	}

	cfg, dbURL, err := loadConfig(os.Getenv)
	if err != nil {
		log.Error("config", "err", err)
		return 1
	}

	ctx := context.Background()
	pool, err := connect(ctx, dbURL)
	if err != nil {
		log.Error("database unreachable", "err", err)
		return 1
	}
	defer pool.Close()
	st := store.New(pool)

	if isLogin {
		if err := login.Run(ctx, login.Options{Config: cfg, Store: st, Out: os.Stdout}); err != nil {
			log.Error("login failed", "err", err)
			return 1
		}
		return 0
	}

	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	p := &poller.Poller{
		Store:       st,
		Log:         log,
		EnrichLimit: enrichLimit,
		NewClient: func(refreshToken string) poller.Spotify {
			return spotify.New(ctx, cfg, refreshToken)
		},
	}
	res, err := p.Run(ctx)
	if err != nil {
		log.Error("poll run failed", "err", err)
		return 1
	}
	return poller.ExitCode(res)
}

func loadConfig(getenv func(string) string) (spotify.Config, string, error) {
	var missing []string
	require := func(key string) string {
		v := getenv(key)
		if v == "" {
			missing = append(missing, key)
		}
		return v
	}
	cfg := spotify.Config{
		ClientID:     require("SPOTIFY_ID"),
		ClientSecret: require("SPOTIFY_SECRET"),
		RedirectURL:  getenv("SPOTIFY_REDIRECT_URI"),
	}
	dbURL := require("DATABASE_URL")
	if len(missing) > 0 {
		return spotify.Config{}, "", fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}
	if cfg.RedirectURL == "" {
		cfg.RedirectURL = defaultRedirectURI
	}
	return cfg, dbURL, nil
}

func connect(ctx context.Context, dbURL string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}
