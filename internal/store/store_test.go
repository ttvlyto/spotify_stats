package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lyto/spotify-poller/internal/spotify"
)

var t0 = time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

// newTestStore applies every migration to a fresh schema in TEST_DATABASE_URL
// and drops the schema afterwards. Skips when TEST_DATABASE_URL is unset.
func newTestStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("test_%d", time.Now().UnixNano())

	admin, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(context.Background())
	})

	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close) // runs before the schema drop above

	for _, f := range []string{"001_init.up.sql", "002_poller_rewrite.up.sql"} {
		sql, err := os.ReadFile(filepath.Join("..", "..", "migrations", f))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
	return New(pool), pool
}

func addUser(t *testing.T, pool *pgxpool.Pool, spotifyID string) string {
	t.Helper()
	var id string
	err := pool.QueryRow(context.Background(),
		`INSERT INTO users (spotify_id, refresh_token) VALUES ($1, 'rt-' || $1) RETURNING id`, spotifyID).Scan(&id)
	if err != nil {
		t.Fatalf("add user: %v", err)
	}
	return id
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func count(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

func item(playedAt time.Time, trackID, albumID, artistID string) spotify.PlayItem {
	return spotify.PlayItem{
		PlayedAt: playedAt,
		Context:  &spotify.PlayContext{Type: "playlist", URI: "spotify:playlist:p1"},
		Raw:      json.RawMessage(fmt.Sprintf(`{"played_at":%q,"track":{"id":%q}}`, playedAt.Format(time.RFC3339Nano), trackID)),
		Track: spotify.Track{
			ID: trackID, Name: "Track " + trackID, DurationMs: 180000, Explicit: true,
			ExternalIDs: spotify.ExternalIDs{ISRC: "ISRC" + trackID},
			Album: spotify.Album{
				ID: albumID, Name: "Album " + albumID, AlbumType: "album",
				ReleaseDate: "2001-07-30", ReleaseDatePrecision: "day", TotalTracks: 11,
				Images: []spotify.Image{{URL: "https://img/" + albumID}},
			},
			Artists: []spotify.Artist{{ID: artistID, Name: "Artist " + artistID}},
		},
	}
}

func TestSavePlaysInsertsAndDedupes(t *testing.T) {
	st, pool := newTestStore(t)
	ctx := context.Background()
	uid := addUser(t, pool, "u1")
	items := []spotify.PlayItem{item(t0, "t1", "al1", "ar1"), item(t0.Add(-3*time.Minute), "t2", "al1", "ar2")}

	n, err := st.SavePlays(ctx, uid, items)
	if err != nil || n != 2 {
		t.Fatalf("first save = %d, %v; want 2, nil", n, err)
	}
	n, err = st.SavePlays(ctx, uid, items)
	if err != nil || n != 0 {
		t.Fatalf("second save = %d, %v; want 0, nil", n, err)
	}
	if got := count(t, pool, `SELECT count(*) FROM plays`); got != 2 {
		t.Fatalf("plays = %d, want 2", got)
	}

	var raw, albumType, albumImage, isrc string
	var position int
	if err := pool.QueryRow(ctx, `SELECT raw->>'played_at' FROM plays WHERE track_id = 't1'`).Scan(&raw); err != nil || raw != t0.Format(time.RFC3339Nano) {
		t.Fatalf("raw played_at = %q, %v", raw, err)
	}
	if err := pool.QueryRow(ctx, `SELECT album_type, image_url FROM albums WHERE id = 'al1'`).Scan(&albumType, &albumImage); err != nil ||
		albumType != "album" || albumImage != "https://img/al1" {
		t.Fatalf("album = %q %q, %v", albumType, albumImage, err)
	}
	if err := pool.QueryRow(ctx, `SELECT isrc FROM tracks WHERE id = 't1'`).Scan(&isrc); err != nil || isrc != "ISRCt1" {
		t.Fatalf("isrc = %q, %v", isrc, err)
	}
	if err := pool.QueryRow(ctx, `SELECT position FROM track_artists WHERE track_id = 't1' AND artist_id = 'ar1'`).Scan(&position); err != nil || position != 0 {
		t.Fatalf("position = %d, %v", position, err)
	}
}

func TestSavePlaysSameTrackTwiceAndAcrossUsers(t *testing.T) {
	st, pool := newTestStore(t)
	ctx := context.Background()
	u1, u2 := addUser(t, pool, "u1"), addUser(t, pool, "u2")
	first, again := item(t0, "t1", "al1", "ar1"), item(t0.Add(-5*time.Minute), "t1", "al1", "ar1")

	if n, err := st.SavePlays(ctx, u1, []spotify.PlayItem{first, again}); err != nil || n != 2 {
		t.Fatalf("u1 save = %d, %v; want 2, nil", n, err)
	}
	if n, err := st.SavePlays(ctx, u2, []spotify.PlayItem{first}); err != nil || n != 1 {
		t.Fatalf("u2 save = %d, %v; want 1, nil", n, err)
	}
	if got := count(t, pool, `SELECT count(*) FROM tracks`); got != 1 {
		t.Fatalf("tracks = %d, want 1", got)
	}
	if got := count(t, pool, `SELECT count(*) FROM plays`); got != 3 {
		t.Fatalf("plays = %d, want 3", got)
	}
}

func TestSavePlaysNullContextAndMissingFields(t *testing.T) {
	st, pool := newTestStore(t)
	ctx := context.Background()
	uid := addUser(t, pool, "u1")
	it := item(t0, "t1", "al1", "ar1")
	it.Context = nil
	it.Track.Album.Images = nil
	it.Track.ExternalIDs.ISRC = ""

	if _, err := st.SavePlays(ctx, uid, []spotify.PlayItem{it}); err != nil {
		t.Fatalf("save: %v", err)
	}
	var ctxType, ctxURI, image, isrc *string
	if err := pool.QueryRow(ctx, `SELECT context_type, context_uri FROM plays`).Scan(&ctxType, &ctxURI); err != nil || ctxType != nil || ctxURI != nil {
		t.Fatalf("context = %v %v, %v; want NULL NULL", ctxType, ctxURI, err)
	}
	if err := pool.QueryRow(ctx, `SELECT image_url FROM albums WHERE id = 'al1'`).Scan(&image); err != nil || image != nil {
		t.Fatalf("album image = %v, %v; want NULL", image, err)
	}
	if err := pool.QueryRow(ctx, `SELECT isrc FROM tracks WHERE id = 't1'`).Scan(&isrc); err != nil || isrc != nil {
		t.Fatalf("isrc = %v, %v; want NULL", isrc, err)
	}
}

func TestSavePlaysFillsMissingWithoutOverwriting(t *testing.T) {
	st, pool := newTestStore(t)
	ctx := context.Background()
	uid := addUser(t, pool, "u1")
	// Rows as the old poller left them: '' for unmapped text, 0 for total_tracks,
	// NULL isrc. image_url and name are real values that must survive.
	exec(t, pool, `INSERT INTO albums (id, name, album_type, release_date, release_date_precision, total_tracks, image_url)
	               VALUES ('al1', 'Old', '', '', '', 0, 'https://img/old')`)
	exec(t, pool, `INSERT INTO tracks (id, name, album_id, duration_ms, explicit) VALUES ('t1', 'Old', 'al1', 1000, false)`)

	if _, err := st.SavePlays(ctx, uid, []spotify.PlayItem{item(t0, "t1", "al1", "ar1")}); err != nil {
		t.Fatalf("save: %v", err)
	}

	var name, albumType, release, precision, image string
	var total int
	err := pool.QueryRow(ctx, `SELECT name, album_type, release_date, release_date_precision, total_tracks, image_url FROM albums WHERE id = 'al1'`).
		Scan(&name, &albumType, &release, &precision, &total, &image)
	if err != nil {
		t.Fatal(err)
	}
	if name != "Old" || albumType != "album" || release != "2001-07-30" || precision != "day" || total != 11 || image != "https://img/old" {
		t.Fatalf("album = %q %q %q %q %d %q", name, albumType, release, precision, total, image)
	}

	var trackName, isrc string
	var explicit bool
	if err := pool.QueryRow(ctx, `SELECT name, isrc, explicit FROM tracks WHERE id = 't1'`).Scan(&trackName, &isrc, &explicit); err != nil {
		t.Fatal(err)
	}
	if trackName != "Old" || isrc != "ISRCt1" || explicit {
		t.Fatalf("track = %q %q %v; want Old ISRCt1 false", trackName, isrc, explicit)
	}
}

func TestSavePlaysEmptyBatchUpdatesPollState(t *testing.T) {
	st, pool := newTestStore(t)
	ctx := context.Background()
	uid := addUser(t, pool, "u1")
	exec(t, pool, `UPDATE users SET poll_failures = 3, last_error = 'boom' WHERE id = $1`, uid)

	if n, err := st.SavePlays(ctx, uid, nil); err != nil || n != 0 {
		t.Fatalf("save = %d, %v; want 0, nil", n, err)
	}
	var polled, lastPlayed *time.Time
	var failures int
	var lastErr *string
	err := pool.QueryRow(ctx, `SELECT last_polled_at, last_played_at, poll_failures, last_error FROM users WHERE id = $1`, uid).
		Scan(&polled, &lastPlayed, &failures, &lastErr)
	if err != nil {
		t.Fatal(err)
	}
	if polled == nil || lastPlayed != nil || failures != 0 || lastErr != nil {
		t.Fatalf("polled=%v lastPlayed=%v failures=%d lastErr=%v", polled, lastPlayed, failures, lastErr)
	}
}

func TestSavePlaysNeverMovesCursorBackwards(t *testing.T) {
	st, pool := newTestStore(t)
	ctx := context.Background()
	uid := addUser(t, pool, "u1")
	exec(t, pool, `UPDATE users SET last_played_at = $2 WHERE id = $1`, uid, t0.Add(time.Hour))

	lastPlayed := func() time.Time {
		var ts time.Time
		if err := pool.QueryRow(ctx, `SELECT last_played_at FROM users WHERE id = $1`, uid).Scan(&ts); err != nil {
			t.Fatal(err)
		}
		return ts
	}
	if _, err := st.SavePlays(ctx, uid, []spotify.PlayItem{item(t0, "t1", "al1", "ar1")}); err != nil {
		t.Fatal(err)
	}
	if got := lastPlayed(); !got.Equal(t0.Add(time.Hour)) {
		t.Fatalf("last_played_at = %v, want unchanged %v", got, t0.Add(time.Hour))
	}
	if _, err := st.SavePlays(ctx, uid, []spotify.PlayItem{item(t0.Add(2*time.Hour), "t2", "al1", "ar1")}); err != nil {
		t.Fatal(err)
	}
	if got := lastPlayed(); !got.Equal(t0.Add(2 * time.Hour)) {
		t.Fatalf("last_played_at = %v, want %v", got, t0.Add(2*time.Hour))
	}
}

func TestSavePlaysRollsBackOnError(t *testing.T) {
	st, pool := newTestStore(t)
	// No such user: the plays insert violates its FK after artists/albums/tracks were written.
	_, err := st.SavePlays(context.Background(), "00000000-0000-0000-0000-000000000000",
		[]spotify.PlayItem{item(t0, "t1", "al1", "ar1")})
	if err == nil {
		t.Fatal("want error for unknown user")
	}
	if got := count(t, pool, `SELECT count(*) FROM artists`) + count(t, pool, `SELECT count(*) FROM tracks`); got != 0 {
		t.Fatalf("%d artist/track rows survived the rollback", got)
	}
}

func TestListPollableUsers(t *testing.T) {
	st, pool := newTestStore(t)
	a := addUser(t, pool, "a")
	b := addUser(t, pool, "b")
	c := addUser(t, pool, "c")
	exec(t, pool, `UPDATE users SET poll_enabled = false WHERE id = $1`, b)
	exec(t, pool, `UPDATE users SET refresh_token = NULL WHERE id = $1`, c)
	exec(t, pool, `UPDATE users SET last_played_at = $2 WHERE id = $1`, a, t0)

	users, err := st.ListPollableUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 {
		t.Fatalf("got %d users, want 1: %+v", len(users), users)
	}
	u := users[0]
	if u.ID != a || u.SpotifyID != "a" || u.RefreshToken != "rt-a" || u.LastPlayedAt == nil || !u.LastPlayedAt.Equal(t0) {
		t.Fatalf("user = %+v", u)
	}
}

func TestRecordFailure(t *testing.T) {
	st, pool := newTestStore(t)
	ctx := context.Background()
	uid := addUser(t, pool, "u1")
	if err := st.RecordFailure(ctx, uid, errors.New("first")); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordFailure(ctx, uid, errors.New(strings.Repeat("x", 600))); err != nil {
		t.Fatal(err)
	}
	var failures int
	var lastErr string
	if err := pool.QueryRow(ctx, `SELECT poll_failures, last_error FROM users WHERE id = $1`, uid).Scan(&failures, &lastErr); err != nil {
		t.Fatal(err)
	}
	if failures != 2 || len(lastErr) != 500 {
		t.Fatalf("failures=%d len(last_error)=%d; want 2, 500", failures, len(lastErr))
	}
}

func TestSaveRefreshToken(t *testing.T) {
	st, pool := newTestStore(t)
	ctx := context.Background()
	uid := addUser(t, pool, "u1")
	if err := st.SaveRefreshToken(ctx, uid, "rt-new"); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := pool.QueryRow(ctx, `SELECT refresh_token FROM users WHERE id = $1`, uid).Scan(&got); err != nil || got != "rt-new" {
		t.Fatalf("refresh_token = %q, %v", got, err)
	}
}

func TestUpsertUser(t *testing.T) {
	st, pool := newTestStore(t)
	ctx := context.Background()

	created, err := st.UpsertUser(ctx, NewUser{SpotifyID: "f1", Country: "US", RefreshToken: "rt1", Scopes: spotify.Scopes})
	if err != nil || !created {
		t.Fatalf("first upsert = %v, %v; want true, nil", created, err)
	}
	var display *string
	var enabled bool
	if err := pool.QueryRow(ctx, `SELECT display_name, poll_enabled FROM users WHERE spotify_id = 'f1'`).Scan(&display, &enabled); err != nil ||
		display != nil || !enabled {
		t.Fatalf("display_name=%v enabled=%v err=%v; want NULL, true", display, enabled, err)
	}

	exec(t, pool, `UPDATE users SET poll_enabled = false, poll_failures = 5, last_error = 'dead' WHERE spotify_id = 'f1'`)
	created, err = st.UpsertUser(ctx, NewUser{SpotifyID: "f1", DisplayName: "Friend", Country: "US", RefreshToken: "rt2", Scopes: spotify.Scopes})
	if err != nil || created {
		t.Fatalf("second upsert = %v, %v; want false, nil", created, err)
	}
	var token, name string
	var failures int
	var lastErr *string
	err = pool.QueryRow(ctx, `SELECT refresh_token, display_name, poll_enabled, poll_failures, last_error FROM users WHERE spotify_id = 'f1'`).
		Scan(&token, &name, &enabled, &failures, &lastErr)
	if err != nil {
		t.Fatal(err)
	}
	if token != "rt2" || name != "Friend" || !enabled || failures != 0 || lastErr != nil {
		t.Fatalf("row = %q %q %v %d %v", token, name, enabled, failures, lastErr)
	}
	if got := count(t, pool, `SELECT count(*) FROM users`); got != 1 {
		t.Fatalf("users = %d, want 1", got)
	}
}

func TestArtistImages(t *testing.T) {
	st, pool := newTestStore(t)
	ctx := context.Background()
	exec(t, pool, `INSERT INTO artists (id, name, image_url) VALUES ('a', 'A', NULL), ('b', 'B', ''), ('c', 'C', 'https://img/c')`)

	ids, err := st.ArtistsMissingImages(ctx, 10)
	if err != nil || len(ids) != 1 || ids[0] != "a" {
		t.Fatalf("missing = %v, %v; want [a]", ids, err)
	}
	if err := st.SetArtistImage(ctx, "a", "https://img/a"); err != nil {
		t.Fatal(err)
	}
	ids, err = st.ArtistsMissingImages(ctx, 10)
	if err != nil || len(ids) != 0 {
		t.Fatalf("missing after set = %v, %v; want []", ids, err)
	}
}
