// Package poller runs one polling pass over every enabled user.
package poller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/lyto/spotify-poller/internal/spotify"
	"github.com/lyto/spotify-poller/internal/store"
)

// recentlyPlayedLimit is the most Spotify returns; a full page may mean older plays were missed.
const recentlyPlayedLimit = 50

// bookkeepingTimeout bounds the token and failure writes after each user.
const bookkeepingTimeout = 10 * time.Second

// Spotify is the part of *spotify.Client the poller uses.
type Spotify interface {
	RecentlyPlayed(ctx context.Context) ([]spotify.PlayItem, error)
	Artist(ctx context.Context, id string) (spotify.Artist, error)
	RefreshToken() string
}

// Store is the part of *store.Store the poller uses.
type Store interface {
	ListPollableUsers(ctx context.Context) ([]store.User, error)
	SavePlays(ctx context.Context, userID string, items []spotify.PlayItem) (int, error)
	RecordFailure(ctx context.Context, userID string, cause error) error
	SaveRefreshToken(ctx context.Context, userID, token string) error
	ArtistsMissingImages(ctx context.Context, limit int) ([]string, error)
	SetArtistImage(ctx context.Context, artistID, url string) error
}

type Poller struct {
	Store       Store
	NewClient   func(refreshToken string) Spotify
	Log         *slog.Logger
	EnrichLimit int
}

type Result struct {
	Users  int
	Failed int
}

// ExitCode maps a run's result to the process exit code: 2 if any user failed.
func ExitCode(r Result) int {
	if r.Failed > 0 {
		return 2
	}
	return 0
}

// Run polls every pollable user once. One user's failure is recorded and
// never stops the others. The error is non-nil only if users can't be listed.
func (p *Poller) Run(ctx context.Context) (Result, error) {
	users, err := p.Store.ListPollableUsers(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("list users: %w", err)
	}
	res := Result{Users: len(users)}
	var enricher Spotify
	for _, u := range users {
		c := p.NewClient(u.RefreshToken)
		err := p.pollUser(ctx, u, c)
		// Bookkeeping must land even if the run deadline is what failed the
		// poll, so it gets its own short deadline instead of the run's.
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
		// Even after a failed fetch: Spotify may already have rotated the token.
		p.persistToken(bctx, u, c)
		if err != nil {
			res.Failed++
			p.Log.Error("poll failed", "user", u.SpotifyID, "err", err)
			if rerr := p.Store.RecordFailure(bctx, u.ID, err); rerr != nil {
				p.Log.Error("record failure", "user", u.SpotifyID, "err", rerr)
			}
			cancel()
			continue
		}
		cancel()
		if enricher == nil {
			enricher = c
		}
	}
	if enricher != nil {
		p.enrich(ctx, enricher)
	}
	return res, nil
}

func (p *Poller) pollUser(ctx context.Context, u store.User, c Spotify) error {
	items, err := c.RecentlyPlayed(ctx)
	if err != nil {
		return err
	}
	if oldest, ok := gap(items, u.LastPlayedAt); ok {
		p.Log.Warn("possible gap", "user", u.SpotifyID, "oldest_fetched", oldest, "last_played_at", *u.LastPlayedAt)
	}
	n, err := p.Store.SavePlays(ctx, u.ID, items)
	if err != nil {
		return fmt.Errorf("save plays: %w", err)
	}
	p.Log.Info("polled", "user", u.SpotifyID, "fetched", len(items), "new", n)
	return nil
}

// gap reports whether a full page came back and even its oldest play is newer
// than the newest stored play, meaning plays in between may have fallen out of
// Spotify's 50-item window.
func gap(items []spotify.PlayItem, last *time.Time) (time.Time, bool) {
	if last == nil || len(items) < recentlyPlayedLimit {
		return time.Time{}, false
	}
	oldest := items[0].PlayedAt
	for _, it := range items[1:] {
		if it.PlayedAt.Before(oldest) {
			oldest = it.PlayedAt
		}
	}
	return oldest, oldest.After(*last)
}

func (p *Poller) persistToken(ctx context.Context, u store.User, c Spotify) {
	rt := c.RefreshToken()
	if rt == "" || rt == u.RefreshToken {
		return
	}
	if err := p.Store.SaveRefreshToken(ctx, u.ID, rt); err != nil {
		p.Log.Error("save rotated refresh token", "user", u.SpotifyID, "err", err)
	}
}

// enrich fills in artist images. Failures are logged and never fail the run.
func (p *Poller) enrich(ctx context.Context, c Spotify) {
	ids, err := p.Store.ArtistsMissingImages(ctx, p.EnrichLimit)
	if err != nil {
		p.Log.Warn("enrich: list artists", "err", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	enriched := 0
	for _, id := range ids {
		a, err := c.Artist(ctx, id)
		var apiErr *spotify.APIError
		switch {
		case errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound:
			a = spotify.Artist{} // gone from Spotify: mark checked so it isn't retried forever
		case err != nil:
			p.Log.Warn("enrich artist", "artist", id, "err", err)
			continue
		}
		url := ""
		if len(a.Images) > 0 {
			url = a.Images[0].URL
		}
		if err := p.Store.SetArtistImage(ctx, id, url); err != nil {
			p.Log.Warn("enrich artist", "artist", id, "err", err)
			continue
		}
		enriched++
	}
	p.Log.Info("enriched", "artists", enriched)
}
