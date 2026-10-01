// Package store holds every SQL statement the poller runs.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lyto/spotify-poller/internal/spotify"
)

const maxErrorLen = 500

type Store struct {
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// User is a user the poller should poll.
type User struct {
	ID           string // internal UUID
	SpotifyID    string
	RefreshToken string
	LastPlayedAt *time.Time // newest play already stored; nil before the first poll
}

// NewUser is what login knows about a freshly authorized user.
type NewUser struct {
	SpotifyID    string
	DisplayName  string
	Country      string
	RefreshToken string
	Scopes       []string
}

// ListPollableUsers returns enabled users with a refresh token, least recently polled first.
func (s *Store) ListPollableUsers(ctx context.Context) ([]User, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, spotify_id, refresh_token, last_played_at
		   FROM users
		  WHERE poll_enabled AND refresh_token IS NOT NULL AND refresh_token <> ''
		  ORDER BY last_polled_at NULLS FIRST, spotify_id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (User, error) {
		var u User
		err := r.Scan(&u.ID, &u.SpotifyID, &u.RefreshToken, &u.LastPlayedAt)
		return u, err
	})
}

// SavePlays stores one batch in a single transaction, in FK-safe order:
// artists -> albums -> tracks -> track_artists -> plays. Replayed items are
// no-ops. Album and track fields that are missing (NULL, or empty string / 0 as the
// old poller wrote them) are filled in; existing values are never
// overwritten. Always marks the user as polled. Returns the number of new plays.
func (s *Store) SavePlays(ctx context.Context, userID string, items []spotify.PlayItem) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) // no-op after Commit

	inserted := 0
	var newest *time.Time
	for _, it := range items {
		t := it.Track
		if t.ID == "" {
			continue
		}

		for _, a := range t.Artists {
			if a.ID == "" {
				continue
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO artists (id, name) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`,
				a.ID, a.Name); err != nil {
				return 0, fmt.Errorf("artist %s: %w", a.ID, err)
			}
		}

		var albumImage string
		if len(t.Album.Images) > 0 {
			albumImage = t.Album.Images[0].URL
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO albums (id, name, album_type, release_date, release_date_precision, total_tracks, image_url)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)
			 ON CONFLICT (id) DO UPDATE SET
			   album_type             = COALESCE(NULLIF(albums.album_type, ''),             EXCLUDED.album_type),
			   release_date           = COALESCE(NULLIF(albums.release_date, ''),           EXCLUDED.release_date),
			   release_date_precision = COALESCE(NULLIF(albums.release_date_precision, ''), EXCLUDED.release_date_precision),
			   total_tracks           = COALESCE(NULLIF(albums.total_tracks, 0),            EXCLUDED.total_tracks),
			   image_url              = COALESCE(NULLIF(albums.image_url, ''),              EXCLUDED.image_url)`,
			t.Album.ID, t.Album.Name, nullStr(t.Album.AlbumType), nullStr(t.Album.ReleaseDate),
			nullStr(t.Album.ReleaseDatePrecision), nullInt(t.Album.TotalTracks), nullStr(albumImage)); err != nil {
			return 0, fmt.Errorf("album %s: %w", t.Album.ID, err)
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO tracks (id, name, album_id, duration_ms, explicit, isrc)
			 VALUES ($1, $2, $3, $4, $5, $6)
			 ON CONFLICT (id) DO UPDATE SET
			   album_id = COALESCE(tracks.album_id, EXCLUDED.album_id),
			   explicit = COALESCE(tracks.explicit, EXCLUDED.explicit),
			   isrc     = COALESCE(NULLIF(tracks.isrc, ''), EXCLUDED.isrc)`,
			t.ID, t.Name, nullStr(t.Album.ID), t.DurationMs, t.Explicit, nullStr(t.ExternalIDs.ISRC)); err != nil {
			return 0, fmt.Errorf("track %s: %w", t.ID, err)
		}

		for pos, a := range t.Artists {
			if a.ID == "" {
				continue
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO track_artists (track_id, artist_id, position) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
				t.ID, a.ID, pos); err != nil {
				return 0, fmt.Errorf("track_artist %s/%s: %w", t.ID, a.ID, err)
			}
		}

		var ctxType, ctxURI *string
		if it.Context != nil {
			ctxType, ctxURI = nullStr(it.Context.Type), nullStr(it.Context.URI)
		}
		var raw []byte
		if len(it.Raw) > 0 {
			raw = it.Raw
		}
		playedAt := it.PlayedAt.UTC()
		tag, err := tx.Exec(ctx,
			`INSERT INTO plays (user_id, played_at, track_id, context_type, context_uri, raw)
			 VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
			userID, playedAt, t.ID, ctxType, ctxURI, raw)
		if err != nil {
			return 0, fmt.Errorf("play %s: %w", playedAt.Format(time.RFC3339), err)
		}
		inserted += int(tag.RowsAffected())
		if newest == nil || playedAt.After(*newest) {
			newest = &playedAt
		}
	}

	// GREATEST ignores NULLs: a NULL newest leaves last_played_at alone, and a
	// NULL last_played_at takes newest.
	if _, err := tx.Exec(ctx,
		`UPDATE users
		    SET last_polled_at = now(),
		        last_played_at = GREATEST(last_played_at, $2::timestamptz),
		        poll_failures  = 0,
		        last_error     = NULL
		  WHERE id = $1`, userID, newest); err != nil {
		return 0, fmt.Errorf("update poll state: %w", err)
	}
	return inserted, tx.Commit(ctx)
}

// RecordFailure counts a failed poll and keeps its message (truncated).
func (s *Store) RecordFailure(ctx context.Context, userID string, cause error) error {
	msg := cause.Error()
	if r := []rune(msg); len(r) > maxErrorLen {
		msg = string(r[:maxErrorLen])
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE users SET poll_failures = poll_failures + 1, last_error = $2 WHERE id = $1`, userID, msg)
	return err
}

func (s *Store) SaveRefreshToken(ctx context.Context, userID, token string) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET refresh_token = $2 WHERE id = $1`, userID, token)
	return err
}

// UpsertUser creates the user or, if they exist, refreshes their token and
// profile and re-enables polling. Reports whether a new row was created.
func (s *Store) UpsertUser(ctx context.Context, u NewUser) (bool, error) {
	var created bool
	err := s.pool.QueryRow(ctx,
		`INSERT INTO users (spotify_id, display_name, country, refresh_token, scopes, poll_enabled, poll_failures, last_error)
		 VALUES ($1, $2, $3, $4, $5, TRUE, 0, NULL)
		 ON CONFLICT (spotify_id) DO UPDATE SET
		   display_name  = EXCLUDED.display_name,
		   country       = EXCLUDED.country,
		   refresh_token = EXCLUDED.refresh_token,
		   scopes        = EXCLUDED.scopes,
		   poll_enabled  = TRUE,
		   poll_failures = 0,
		   last_error    = NULL
		 RETURNING (xmax = 0)`,
		u.SpotifyID, nullStr(u.DisplayName), nullStr(u.Country), u.RefreshToken, u.Scopes).Scan(&created)
	return created, err
}

// ArtistsMissingImages returns artists never checked for an image
// (image_url NULL). An empty string means checked and Spotify has none.
func (s *Store) ArtistsMissingImages(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM artists WHERE image_url IS NULL ORDER BY fetched_at, id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// SetArtistImage stores an artist's image URL (empty string = Spotify has none).
func (s *Store) SetArtistImage(ctx context.Context, artistID, url string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE artists SET image_url = $2, fetched_at = now() WHERE id = $1`, artistID, url)
	return err
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullInt(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}
