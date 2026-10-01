package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
 
	"github.com/jackc/pgx/v5/pgxpool"
)
 
// ---- Types matching the /v1/me/player/recently-played response ----
 
type RecentlyPlayedResponse struct {
	Items []PlayItem `json:"items"`
}
 
type PlayItem struct {
	Track    Track           `json:"track"`
	PlayedAt time.Time       `json:"played_at"`
	Context  *PlayContext    `json:"context"` // null for autoplay/radio
	Raw      json.RawMessage `json:"-"`       // set manually if you keep raw items
}
 
type PlayContext struct {
	Type string `json:"type"` // playlist | album | artist
	URI  string `json:"uri"`
}
 
type Track struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	DurationMs int      `json:"duration_ms"`
	Explicit   bool     `json:"explicit"`
	Popularity int16    `json:"popularity"`
	Album      Album    `json:"album"`
	Artists    []Artist `json:"artists"`
	ExternalIDs struct {
		ISRC string `json:"isrc"`
	} `json:"external_ids"`
}
 
type Album struct {
	ID                   string  `json:"id"`
	Name                 string  `json:"name"`
	AlbumType            string  `json:"album_type"`
	ReleaseDate          string  `json:"release_date"`
	ReleaseDatePrecision string  `json:"release_date_precision"`
	TotalTracks          int     `json:"total_tracks"`
	Images               []Image `json:"images"`
}
 
type Artist struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
 
type Image struct {
	URL string `json:"url"`
}
 
// ---- DB helpers ----
 
// ResolveUserID looks up the internal UUID for a Spotify user ID.
func ResolveUserID(ctx context.Context, pool *pgxpool.Pool, spotifyID string) (string, error) {
	var id string
	err := pool.QueryRow(ctx,
		`SELECT id FROM users WHERE spotify_id = $1`, spotifyID).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("resolve user %s: %w", spotifyID, err)
	}
	return id, nil
}
 
// SavePlays upserts one batch in a single transaction, in FK-safe order:
// artists -> albums -> tracks -> track_artists -> plays. Replayed items
// no-op via ON CONFLICT DO NOTHING. Returns the number of NEW plays stored.
func SavePlays(ctx context.Context, pool *pgxpool.Pool, userID string, items []PlayItem) (int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) // no-op after successful Commit
 
	inserted := 0
	for _, it := range items {
		t := it.Track
		if t.ID == "" { // local files have no Spotify ID; skip them
			continue
		}
 
		for _, a := range t.Artists {
			if _, err := tx.Exec(ctx,
				`INSERT INTO artists (id, name) VALUES ($1, $2)
				 ON CONFLICT (id) DO NOTHING`, a.ID, a.Name); err != nil {
				return inserted, fmt.Errorf("artist %s: %w", a.ID, err)
			}
		}
 
		var img *string
		if len(t.Album.Images) > 0 {
			img = &t.Album.Images[0].URL
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO albums (id, name, album_type, release_date,
			                     release_date_precision, total_tracks, image_url)
			 VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (id) DO NOTHING`,
			t.Album.ID, t.Album.Name, t.Album.AlbumType, t.Album.ReleaseDate,
			t.Album.ReleaseDatePrecision, t.Album.TotalTracks, img); err != nil {
			return inserted, fmt.Errorf("album %s: %w", t.Album.ID, err)
		}
 
		var isrc *string
		if t.ExternalIDs.ISRC != "" {
			isrc = &t.ExternalIDs.ISRC
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO tracks (id, name, album_id, duration_ms, explicit, popularity, isrc)
			 VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (id) DO NOTHING`,
			t.ID, t.Name, t.Album.ID, t.DurationMs, t.Explicit, t.Popularity, isrc); err != nil {
			return inserted, fmt.Errorf("track %s: %w", t.ID, err)
		}
 
		for pos, a := range t.Artists {
			if _, err := tx.Exec(ctx,
				`INSERT INTO track_artists (track_id, artist_id, position)
				 VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, t.ID, a.ID, pos); err != nil {
				return inserted, fmt.Errorf("track_artist %s/%s: %w", t.ID, a.ID, err)
			}
		}
 
		var ctxType, ctxURI *string
		if it.Context != nil {
			ctxType, ctxURI = &it.Context.Type, &it.Context.URI
		}
		var raw []byte
		if len(it.Raw) > 0 {
			raw = it.Raw
		}
		tag, err := tx.Exec(ctx,
			`INSERT INTO plays (user_id, played_at, track_id, context_type, context_uri, raw)
			 VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`,
			userID, it.PlayedAt.UTC(), t.ID, ctxType, ctxURI, raw)
		if err != nil {
			return inserted, fmt.Errorf("play %s: %w", it.PlayedAt, err)
		}
		inserted += int(tag.RowsAffected())
	}
 
	// Advance the poller cursor to the newest play in the batch.
	var newest time.Time
	for _, it := range items {
		if it.PlayedAt.After(newest) {
			newest = it.PlayedAt
		}
	}
	if !newest.IsZero() {
		if _, err := tx.Exec(ctx,
			`UPDATE users SET last_polled_at = now(), last_played_at = GREATEST(last_played_at, $2),
			                  poll_failures = 0
			 WHERE id = $1`, userID, newest.UTC()); err != nil {
			return inserted, fmt.Errorf("cursor update: %w", err)
		}
	}
 
	return inserted, tx.Commit(ctx)
}
