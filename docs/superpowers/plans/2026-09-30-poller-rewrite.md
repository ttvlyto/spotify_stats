# Spotify Poller Rewrite Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the single-user, debug-printing poller with a clean multi-user poller (raw-HTTP Spotify client, no dropped fields, raw JSON kept) plus a `login` command for onboarding.

**Architecture:** One Go binary. `internal/spotify` (API client, no DB), `internal/store` (all SQL), `internal/poller` (per-user workflow behind small interfaces), `internal/login` (loopback OAuth). `main.go` reads env, dispatches `poll` (default) or `login`, and maps outcomes to exit codes. systemd keeps scheduling it as a oneshot every 30 minutes.

**Tech Stack:** Go 1.26.5, `github.com/jackc/pgx/v5` v5.10.0, `golang.org/x/oauth2` (pinned version already in go.mod), `log/slog`, standard `testing` + `net/http/httptest`. Postgres 18.

**Spec:** `docs/superpowers/specs/2026-09-30-poller-rewrite-design.md`. Migration runbook: `docs/db-migration-002.md`.

## Global Constraints

- Module path: `github.com/lyto/spotify-poller`. Go version line in go.mod stays `go 1.26.5`.
- No new third-party dependencies. Tests use only the standard library (no testify). `github.com/zmb3/spotify/v2` is removed in Task 7.
- Keep `golang.org/x/oauth2` at its current pinned version (`v0.0.0-20210810183815-faf39c7919d5`) and pgx at `v5.10.0`.
- Required env: `SPOTIFY_ID`, `SPOTIFY_SECRET`, `DATABASE_URL`. Optional: `SPOTIFY_REDIRECT_URI` (default `http://127.0.0.1:8080/callback`). No hardcoded DB URL fallback.
- Login scopes, exactly: `user-read-recently-played`, `user-read-private`, `user-top-read`.
- Per-request HTTP timeout 15s. Whole poll run: 5-minute context deadline. Login waits up to 5 minutes for the callback.
- 429: sleep `Retry-After`, at most 3 retries; `Retry-After` > 60s → give up on that user for this run. 5xx/network: 2 retries with 1s then 3s backoff.
- Exit codes: `0` all users OK (including zero users); `1` config/DB startup failure or login failure; `2` at least one user failed.
- Artist image enrichment: at most 20 artists per run, once per run, using the client of the first user whose poll succeeded. A 404 or an artist with no images is stored as `image_url = ''`.
- `users.last_error` truncated to 500 characters.
- Access and refresh tokens are never logged or printed.
- Logging: `log/slog` text handler to stdout. One `msg=polled` INFO line per user, one `msg=enriched` line per run, WARN/ERROR as they occur.

## Review Focus

1. **The same track twice in one batch, or two users playing the same track in one run** → every play is stored; tracks, albums and artists are shared rows with no conflict errors. Test: `TestSavePlaysSameTrackTwiceAndAcrossUsers` (Task 4).
2. **Autoplay/radio plays with `context: null`** → `plays.context_type`/`context_uri` are NULL, not `''`, and decoding doesn't fail. Tests: `TestDecodeRecentlyPlayedNullContext` (Task 2), `TestSavePlaysNullContextAndMissingFields` (Task 4).
3. **An album with no images or a track with no ISRC** → stored as NULL (not `''`), so a later play can still fill them in. Test: `TestSavePlaysNullContextAndMissingFields` (Task 4).
4. **Spotify rotates the refresh token, and then the fetch fails** → the new token is still saved; otherwise the user could be locked out. Test: `TestRunSavesRotatedToken` (Task 5).
5. **A Spotify account with no display name** → login stores `display_name` as NULL and polling is unaffected. Test: `TestUpsertUser` (Task 4).

---

## File Structure

| File | Responsibility |
|---|---|
| `.gitignore` | Keep the binary, probe output and DB dumps out of git |
| `migrations/001_init.{up,down}.sql` | Moved from repo root, unchanged |
| `migrations/002_poller_rewrite.{up,down}.sql` | Drop unfillable columns, add `users.last_error` |
| `internal/spotify/types.go` | API structs + `DecodeRecentlyPlayed` |
| `internal/spotify/client.go` | `Config`, `Client`, token handling, retries, `RecentlyPlayed`/`Me`/`Artist` |
| `internal/spotify/testdata/recently_played.json` | Fixture in the exact shape the probe captured |
| `internal/store/store.go` | `Store` and all SQL |
| `internal/poller/poller.go` | `Poller.Run`, gap detection, token persistence, enrichment, `ExitCode` |
| `internal/login/login.go` | `Run`, `AuthURL`, callback handler |
| `main.go` | Config, DB connect, command dispatch, exit codes |
| Removed: `store.go`, `convert.go` (repo root) | Replaced by the internal packages |

---

### Task 1: Baseline snapshot and repo housekeeping

The working tree has uncommitted work in progress (`main.go`, `go.mod`, `go.sum`, `store.go`, `convert.go`, the `001` migrations). Commit it once as a baseline so the rewrite's diffs are reviewable, and add a `.gitignore` first so the 15 MB binary never gets committed.

**Files:**
- Create: `.gitignore`
- Move: `001_init.up.sql` → `migrations/001_init.up.sql`, `001_init.down.sql` → `migrations/001_init.down.sql`

**Interfaces:**
- Consumes: nothing.
- Produces: `migrations/001_init.up.sql` at that path (Task 4's tests read it).

- [ ] **Step 1: Write `.gitignore`**

```gitignore
# built binary
/spotify-poller
# probe output / DB dumps contain personal data and refresh tokens
probe-out/
*.dump
```

- [ ] **Step 2: Move the migrations**

```bash
mv 001_init.up.sql 001_init.down.sql migrations/
```

- [ ] **Step 3: Verify the baseline still builds and the binary is ignored**

Run: `go build ./... && git status --short`
Expected: build succeeds; `spotify-poller` does **not** appear in the status output; `.gitignore`, `migrations/`, `store.go`, `convert.go` and the modified `main.go`/`go.mod`/`go.sum` do.

- [ ] **Step 4: Commit**

```bash
git add .gitignore migrations/ main.go store.go convert.go go.mod go.sum
git commit -m "Snapshot existing poller WIP before rewrite; add .gitignore"
```

---

### Task 2: Spotify API types and recently-played decoding

**Files:**
- Create: `internal/spotify/types.go`
- Create: `internal/spotify/testdata/recently_played.json`
- Test: `internal/spotify/types_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces (package `spotify`, import path `github.com/lyto/spotify-poller/internal/spotify`):
  - `type PlayItem struct { Track Track; PlayedAt time.Time; Context *PlayContext; Raw json.RawMessage }`
  - `type PlayContext struct { Type, URI string }`
  - `type Track struct { ID, Name string; DurationMs int; Explicit, IsLocal bool; Album Album; Artists []Artist; ExternalIDs ExternalIDs }`
  - `type ExternalIDs struct { ISRC string }`
  - `type Album struct { ID, Name, AlbumType, ReleaseDate, ReleaseDatePrecision string; TotalTracks int; Images []Image }`
  - `type Artist struct { ID, Name string; Images []Image }`
  - `type Image struct { URL string }`
  - `type User struct { ID, DisplayName, Country string }`
  - `func DecodeRecentlyPlayed(body []byte) ([]PlayItem, error)`

- [ ] **Step 1: Create the fixture**

This matches the key set the 2026-09-30 probe captured from the live API. Item 2 is a local file and must be skipped.

`internal/spotify/testdata/recently_played.json`:

```json
{
  "items": [
    {
      "track": {
        "album": {
          "album_type": "album",
          "artists": [{"external_urls": {"spotify": "https://open.spotify.com/artist/0epOFNiUfyON9EYx7Tpr6V"}, "href": "https://api.spotify.com/v1/artists/0epOFNiUfyON9EYx7Tpr6V", "id": "0epOFNiUfyON9EYx7Tpr6V", "name": "The Strokes", "type": "artist", "uri": "spotify:artist:0epOFNiUfyON9EYx7Tpr6V"}],
          "external_urls": {"spotify": "https://open.spotify.com/album/2k8KgmDp9oHrmu0MIj4XDE"},
          "href": "https://api.spotify.com/v1/albums/2k8KgmDp9oHrmu0MIj4XDE",
          "id": "2k8KgmDp9oHrmu0MIj4XDE",
          "images": [
            {"height": 640, "url": "https://i.scdn.co/image/ab67616d0000b27313f2466b83507515291acce4", "width": 640},
            {"height": 300, "url": "https://i.scdn.co/image/ab67616d00001e0213f2466b83507515291acce4", "width": 300}
          ],
          "is_playable": true,
          "name": "Is This It",
          "release_date": "2001-07-30",
          "release_date_precision": "day",
          "total_tracks": 11,
          "type": "album",
          "uri": "spotify:album:2k8KgmDp9oHrmu0MIj4XDE"
        },
        "artists": [{"external_urls": {"spotify": "https://open.spotify.com/artist/0epOFNiUfyON9EYx7Tpr6V"}, "href": "https://api.spotify.com/v1/artists/0epOFNiUfyON9EYx7Tpr6V", "id": "0epOFNiUfyON9EYx7Tpr6V", "name": "The Strokes", "type": "artist", "uri": "spotify:artist:0epOFNiUfyON9EYx7Tpr6V"}],
        "disc_number": 1,
        "duration_ms": 153840,
        "explicit": false,
        "external_ids": {"isrc": "USRC10100001"},
        "external_urls": {"spotify": "https://open.spotify.com/track/6gU7ohksNd6LsEJMWfDRhp"},
        "href": "https://api.spotify.com/v1/tracks/6gU7ohksNd6LsEJMWfDRhp",
        "id": "6gU7ohksNd6LsEJMWfDRhp",
        "is_local": false,
        "is_playable": true,
        "name": "Is This It",
        "track_number": 1,
        "type": "track",
        "uri": "spotify:track:6gU7ohksNd6LsEJMWfDRhp"
      },
      "played_at": "2026-08-02T06:28:18.927Z",
      "context": {"type": "playlist", "href": "https://api.spotify.com/v1/playlists/37i9dQZF1DXcBWIGoYBM5M", "external_urls": {"spotify": "https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M"}, "uri": "spotify:playlist:37i9dQZF1DXcBWIGoYBM5M"}
    },
    {
      "track": {
        "album": {"album_type": null, "artists": [], "id": null, "images": [], "name": "", "release_date": null, "release_date_precision": null, "type": "album", "uri": null},
        "artists": [{"id": null, "name": "Someone", "type": "artist", "uri": null}],
        "duration_ms": 200000,
        "explicit": false,
        "external_ids": {},
        "id": null,
        "is_local": true,
        "name": "home recording",
        "type": "track",
        "uri": "spotify:local:Someone::home+recording:200"
      },
      "played_at": "2026-08-02T06:20:00.000Z",
      "context": null
    }
  ],
  "next": "https://api.spotify.com/v1/me/player/recently-played?before=1785651600000&limit=50",
  "cursors": {"after": "1785652098927", "before": "1785651600000"},
  "limit": 50,
  "href": "https://api.spotify.com/v1/me/player/recently-played?limit=50"
}
```

- [ ] **Step 2: Write the failing tests**

`internal/spotify/types_test.go`:

```go
package spotify

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"
)

func readFixture(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/recently_played.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return body
}

func TestDecodeRecentlyPlayed(t *testing.T) {
	body := readFixture(t)
	items, err := DecodeRecentlyPlayed(body)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("got %d items, want 1 (local file must be skipped)", len(items))
	}
	it := items[0]

	wantPlayed := time.Date(2026, 8, 2, 6, 28, 18, 927_000_000, time.UTC)
	if !it.PlayedAt.Equal(wantPlayed) {
		t.Errorf("PlayedAt = %v, want %v", it.PlayedAt, wantPlayed)
	}
	if it.Track.ID != "6gU7ohksNd6LsEJMWfDRhp" || it.Track.Name != "Is This It" || it.Track.DurationMs != 153840 {
		t.Errorf("track = %+v", it.Track)
	}
	if it.Track.ExternalIDs.ISRC != "USRC10100001" {
		t.Errorf("ISRC = %q", it.Track.ExternalIDs.ISRC)
	}
	al := it.Track.Album
	if al.ID != "2k8KgmDp9oHrmu0MIj4XDE" || al.AlbumType != "album" || al.ReleaseDate != "2001-07-30" ||
		al.ReleaseDatePrecision != "day" || al.TotalTracks != 11 {
		t.Errorf("album = %+v", al)
	}
	if len(al.Images) != 2 || al.Images[0].URL != "https://i.scdn.co/image/ab67616d0000b27313f2466b83507515291acce4" {
		t.Errorf("album images = %+v", al.Images)
	}
	if len(it.Track.Artists) != 1 || it.Track.Artists[0].ID != "0epOFNiUfyON9EYx7Tpr6V" || it.Track.Artists[0].Name != "The Strokes" {
		t.Errorf("artists = %+v", it.Track.Artists)
	}
	if it.Context == nil || it.Context.Type != "playlist" || it.Context.URI != "spotify:playlist:37i9dQZF1DXcBWIGoYBM5M" {
		t.Errorf("context = %+v", it.Context)
	}

	// Raw must be the item's exact original bytes, not a re-encoding.
	if !bytes.Contains(body, it.Raw) || !bytes.HasPrefix(it.Raw, []byte("{")) {
		t.Errorf("Raw is not the item's original bytes: %s", it.Raw)
	}
	var back map[string]any
	if err := json.Unmarshal(it.Raw, &back); err != nil || back["played_at"] != "2026-08-02T06:28:18.927Z" {
		t.Errorf("Raw does not round-trip: err=%v played_at=%v", err, back["played_at"])
	}
}

func TestDecodeRecentlyPlayedNullContext(t *testing.T) {
	body := []byte(`{"items":[{"track":{"id":"t1","name":"T","album":{"id":"al1","name":"A"},"artists":[{"id":"ar1","name":"R"}]},"played_at":"2026-08-02T06:28:18.927Z","context":null}]}`)
	items, err := DecodeRecentlyPlayed(body)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(items) != 1 || items[0].Context != nil {
		t.Fatalf("want 1 item with nil Context, got %+v", items)
	}
}

func TestDecodeRecentlyPlayedEmpty(t *testing.T) {
	items, err := DecodeRecentlyPlayed([]byte(`{"items":[]}`))
	if err != nil || len(items) != 0 {
		t.Fatalf("got %v, %v; want empty, nil", items, err)
	}
}

func TestDecodeRecentlyPlayedInvalid(t *testing.T) {
	if _, err := DecodeRecentlyPlayed([]byte(`not json`)); err == nil {
		t.Fatal("want error for invalid JSON")
	}
}
```

- [ ] **Step 3: Run the tests to verify they fail**

Run: `go test ./internal/spotify/`
Expected: FAIL — `undefined: DecodeRecentlyPlayed`.

- [ ] **Step 4: Implement**

`internal/spotify/types.go`:

```go
// Package spotify is a minimal Spotify Web API client covering what the
// poller needs. It decodes into its own structs and keeps each play's raw
// JSON, so fields we don't model are never lost.
package spotify

import (
	"encoding/json"
	"fmt"
	"time"
)

// PlayItem is one entry from /me/player/recently-played.
type PlayItem struct {
	Track    Track           `json:"track"`
	PlayedAt time.Time       `json:"played_at"`
	Context  *PlayContext    `json:"context"` // nil for autoplay / radio
	Raw      json.RawMessage `json:"-"`       // the item exactly as Spotify sent it
}

type PlayContext struct {
	Type string `json:"type"` // playlist | album | artist
	URI  string `json:"uri"`
}

type Track struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	DurationMs  int         `json:"duration_ms"`
	Explicit    bool        `json:"explicit"`
	IsLocal     bool        `json:"is_local"`
	Album       Album       `json:"album"`
	Artists     []Artist    `json:"artists"`
	ExternalIDs ExternalIDs `json:"external_ids"`
}

type ExternalIDs struct {
	ISRC string `json:"isrc"`
}

type Album struct {
	ID                   string  `json:"id"`
	Name                 string  `json:"name"`
	AlbumType            string  `json:"album_type"`
	ReleaseDate          string  `json:"release_date"` // "2001", "2001-07" or "2001-07-30"
	ReleaseDatePrecision string  `json:"release_date_precision"`
	TotalTracks          int     `json:"total_tracks"`
	Images               []Image `json:"images"`
}

type Artist struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Images []Image `json:"images"` // only populated by /artists/{id}
}

// Image lists from Spotify are ordered largest first.
type Image struct {
	URL string `json:"url"`
}

// User is the subset of /me the poller stores.
type User struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Country     string `json:"country"`
}

// DecodeRecentlyPlayed parses a recently-played response body. Local files
// (no Spotify ID) are dropped. Each item's Raw holds its original bytes.
func DecodeRecentlyPlayed(body []byte) ([]PlayItem, error) {
	var page struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("decode recently-played: %w", err)
	}
	items := make([]PlayItem, 0, len(page.Items))
	for i, raw := range page.Items {
		var it PlayItem
		if err := json.Unmarshal(raw, &it); err != nil {
			return nil, fmt.Errorf("decode recently-played item %d: %w", i, err)
		}
		if it.Track.ID == "" || it.Track.IsLocal {
			continue
		}
		it.Raw = raw
		items = append(items, it)
	}
	return items, nil
}
```

- [ ] **Step 5: Run the tests to verify they pass**

Run: `go test ./internal/spotify/ -v`
Expected: PASS for all four tests.

- [ ] **Step 6: Commit**

```bash
git add internal/spotify/
git commit -m "Add Spotify API types and recently-played decoding"
```

---

### Task 3: Spotify HTTP client (tokens, retries, timeouts)

**Files:**
- Create: `internal/spotify/client.go`
- Test: `internal/spotify/client_test.go`

**Interfaces:**
- Consumes: Task 2 types, `DecodeRecentlyPlayed`.
- Produces (package `spotify`):
  - `var Scopes []string` — the three login scopes
  - `var ErrInvalidGrant error` — returned (wrapped) when the refresh token is dead; test with `errors.Is`
  - `type APIError struct { Status int; Body string }` (pointer implements `error`); test with `errors.As`
  - `type Config struct { ClientID, ClientSecret, RedirectURL, AuthURL, TokenURL, APIBase string }` — empty `AuthURL`/`TokenURL`/`APIBase` mean the real Spotify endpoints
  - `func (Config) OAuth() *oauth2.Config`
  - `func New(ctx context.Context, cfg Config, refreshToken string) *Client`
  - `func NewFromToken(ctx context.Context, cfg Config, tok *oauth2.Token) *Client`
  - `func (*Client) RecentlyPlayed(ctx context.Context) ([]PlayItem, error)`
  - `func (*Client) Me(ctx context.Context) (User, error)`
  - `func (*Client) Artist(ctx context.Context, id string) (Artist, error)`
  - `func (*Client) RefreshToken() string` — the latest refresh token seen; no network call

- [ ] **Step 1: Write the failing tests**

`internal/spotify/client_test.go`:

```go
package spotify

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// tokenServer issues access token "at-1". If refresh is non-empty it also
// returns that as a rotated refresh token.
func tokenServer(t *testing.T, refresh string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "rt-old" {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		body := map[string]any{"access_token": "at-1", "token_type": "Bearer", "expires_in": 3600}
		if refresh != "" {
			body["refresh_token"] = refresh
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// newTestClient points a Client at a fake API and records sleeps instead of sleeping.
func newTestClient(t *testing.T, tokenURL string, api http.HandlerFunc) (*Client, *[]time.Duration) {
	t.Helper()
	apiSrv := httptest.NewServer(api)
	t.Cleanup(apiSrv.Close)
	c := New(context.Background(), Config{ClientID: "id", ClientSecret: "secret", TokenURL: tokenURL, APIBase: apiSrv.URL}, "rt-old")
	slept := &[]time.Duration{}
	c.sleep = func(_ context.Context, d time.Duration) error {
		*slept = append(*slept, d)
		return nil
	}
	return c, slept
}

func wantAPIError(t *testing.T, err error, status int) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != status {
		t.Fatalf("err = %v, want APIError with status %d", err, status)
	}
}

func TestRecentlyPlayed(t *testing.T) {
	fixture := readFixture(t)
	c, _ := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer at-1" {
			t.Errorf("Authorization = %q", got)
		}
		if r.URL.Path != "/me/player/recently-played" || r.URL.Query().Get("limit") != "50" {
			t.Errorf("unexpected request %s", r.URL)
		}
		_, _ = w.Write(fixture)
	})
	items, err := c.RecentlyPlayed(context.Background())
	if err != nil {
		t.Fatalf("RecentlyPlayed: %v", err)
	}
	if len(items) != 1 || items[0].Track.ID != "6gU7ohksNd6LsEJMWfDRhp" {
		t.Fatalf("items = %+v", items)
	}
}

func TestMeAndArtist(t *testing.T) {
	c, _ := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/me":
			_, _ = w.Write([]byte(`{"id":"u1","display_name":"Me","country":"US","product":"premium"}`))
		case "/artists/ar1":
			_, _ = w.Write([]byte(`{"id":"ar1","name":"A","images":[{"url":"https://img/big"},{"url":"https://img/small"}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	me, err := c.Me(context.Background())
	if err != nil || me != (User{ID: "u1", DisplayName: "Me", Country: "US"}) {
		t.Fatalf("Me = %+v, %v", me, err)
	}
	a, err := c.Artist(context.Background(), "ar1")
	if err != nil || a.ID != "ar1" || len(a.Images) != 2 || a.Images[0].URL != "https://img/big" {
		t.Fatalf("Artist = %+v, %v", a, err)
	}
}

func Test429RetriesAfterDelay(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"id":"u1"}`))
	})
	if _, err := c.Me(context.Background()); err != nil {
		t.Fatalf("Me: %v", err)
	}
	if n.Load() != 2 || !slices.Equal(*slept, []time.Duration{2 * time.Second}) {
		t.Fatalf("calls=%d slept=%v; want 2 calls, slept [2s]", n.Load(), *slept)
	}
}

func Test429LongRetryAfterGivesUp(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := c.Me(context.Background())
	wantAPIError(t, err, http.StatusTooManyRequests)
	if n.Load() != 1 || len(*slept) != 0 {
		t.Fatalf("calls=%d slept=%v; want 1 call, no sleep", n.Load(), *slept)
	}
}

func Test429GivesUpAfterThreeRetries(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := c.Me(context.Background())
	wantAPIError(t, err, http.StatusTooManyRequests)
	if n.Load() != 4 || !slices.Equal(*slept, []time.Duration{time.Second, time.Second, time.Second}) {
		t.Fatalf("calls=%d slept=%v; want 4 calls, slept [1s 1s 1s]", n.Load(), *slept)
	}
}

func Test5xxRetriedWithBackoff(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_, err := c.Me(context.Background())
	wantAPIError(t, err, http.StatusServiceUnavailable)
	if n.Load() != 3 || !slices.Equal(*slept, []time.Duration{time.Second, 3 * time.Second}) {
		t.Fatalf("calls=%d slept=%v; want 3 calls, slept [1s 3s]", n.Load(), *slept)
	}
}

func Test5xxThenSuccess(t *testing.T) {
	var n atomic.Int32
	c, _ := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"id":"u1"}`))
	})
	if _, err := c.Me(context.Background()); err != nil || n.Load() != 2 {
		t.Fatalf("err=%v calls=%d; want nil, 2", err, n.Load())
	}
}

func Test4xxNotRetried(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		http.Error(w, `{"error":{"status":403,"message":"Forbidden"}}`, http.StatusForbidden)
	})
	_, err := c.Artist(context.Background(), "ar1")
	wantAPIError(t, err, http.StatusForbidden)
	if n.Load() != 1 || len(*slept) != 0 {
		t.Fatalf("calls=%d slept=%v; want 1 call, no sleep", n.Load(), *slept)
	}
}

func TestInvalidGrant(t *testing.T) {
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Refresh token revoked"}`))
	}))
	t.Cleanup(tok.Close)
	var n atomic.Int32
	c, _ := newTestClient(t, tok.URL, func(w http.ResponseWriter, r *http.Request) { n.Add(1) })
	_, err := c.RecentlyPlayed(context.Background())
	if !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("err = %v, want ErrInvalidGrant", err)
	}
	if n.Load() != 0 || c.RefreshToken() != "rt-old" {
		t.Fatalf("api calls=%d refresh=%q; want 0, rt-old", n.Load(), c.RefreshToken())
	}
}

func TestRequestTimeout(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	})
	c.http.Timeout = 50 * time.Millisecond
	_, err := c.Me(context.Background())
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if n.Load() != 3 || !slices.Equal(*slept, []time.Duration{time.Second, 3 * time.Second}) {
		t.Fatalf("calls=%d slept=%v; want 3 calls, slept [1s 3s]", n.Load(), *slept)
	}
}

func TestRotatedRefreshToken(t *testing.T) {
	ok := func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"id":"u1"}`)) }

	c, _ := newTestClient(t, tokenServer(t, "rt-new"), ok)
	if _, err := c.Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.RefreshToken() != "rt-new" {
		t.Fatalf("RefreshToken = %q, want rt-new", c.RefreshToken())
	}

	c, _ = newTestClient(t, tokenServer(t, ""), ok)
	if _, err := c.Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.RefreshToken() != "rt-old" {
		t.Fatalf("RefreshToken = %q, want rt-old (not rotated)", c.RefreshToken())
	}
}

func TestOAuthConfig(t *testing.T) {
	oc := Config{ClientID: "id", ClientSecret: "s", RedirectURL: "http://127.0.0.1:8080/callback"}.OAuth()
	if oc.Endpoint.AuthURL != "https://accounts.spotify.com/authorize" || oc.Endpoint.TokenURL != "https://accounts.spotify.com/api/token" {
		t.Fatalf("endpoint = %+v", oc.Endpoint)
	}
	if !slices.Equal(oc.Scopes, []string{"user-read-recently-played", "user-read-private", "user-top-read"}) {
		t.Fatalf("scopes = %v", oc.Scopes)
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/spotify/`
Expected: FAIL — `undefined: New`, `undefined: Config`, etc.

- [ ] **Step 3: Implement**

`internal/spotify/client.go`:

```go
package spotify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

const (
	defaultAPIBase  = "https://api.spotify.com/v1"
	defaultAuthURL  = "https://accounts.spotify.com/authorize"
	defaultTokenURL = "https://accounts.spotify.com/api/token"

	requestTimeout = 15 * time.Second
	maxRateRetries = 3
	maxRetryAfter  = 60 * time.Second
)

// Scopes requested at login. user-top-read is unused today but requested up
// front so the larger project doesn't force every user to log in again.
var Scopes = []string{"user-read-recently-played", "user-read-private", "user-top-read"}

// serverBackoff is the wait before each retry of a 5xx or network error.
var serverBackoff = []time.Duration{1 * time.Second, 3 * time.Second}

// ErrInvalidGrant means the refresh token was revoked or expired; the user
// has to run `spotify-poller login` again.
var ErrInvalidGrant = errors.New("invalid_grant: re-run login")

// APIError is a non-2xx response from the Web API.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string { return fmt.Sprintf("spotify: HTTP %d: %s", e.Status, e.Body) }

// Config holds the app credentials. Empty AuthURL, TokenURL and APIBase mean
// the real Spotify endpoints; tests point them at fakes.
type Config struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string
	AuthURL      string
	TokenURL     string
	APIBase      string
}

func (c Config) OAuth() *oauth2.Config {
	return &oauth2.Config{
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret,
		RedirectURL:  c.RedirectURL,
		Scopes:       Scopes,
		Endpoint: oauth2.Endpoint{
			AuthURL:   or(c.AuthURL, defaultAuthURL),
			TokenURL:  or(c.TokenURL, defaultTokenURL),
			AuthStyle: oauth2.AuthStyleInHeader,
		},
	}
}

// Client makes Web API calls on behalf of one user.
type Client struct {
	http    *http.Client
	src     oauth2.TokenSource
	baseURL string
	sleep   func(context.Context, time.Duration) error
	refresh string // latest refresh token seen
}

// New returns a client that authenticates with a stored refresh token.
func New(ctx context.Context, cfg Config, refreshToken string) *Client {
	return NewFromToken(ctx, cfg, &oauth2.Token{RefreshToken: refreshToken})
}

// NewFromToken returns a client for a token from the authorization flow.
func NewFromToken(ctx context.Context, cfg Config, tok *oauth2.Token) *Client {
	hc := &http.Client{Timeout: requestTimeout}
	// Token refreshes go through the same client, so they get the timeout too.
	ctx = context.WithValue(ctx, oauth2.HTTPClient, hc)
	return &Client{
		http:    hc,
		src:     cfg.OAuth().TokenSource(ctx, tok),
		baseURL: or(cfg.APIBase, defaultAPIBase),
		sleep:   sleepCtx,
		refresh: tok.RefreshToken,
	}
}

// RefreshToken returns the newest refresh token seen. It differs from the
// one the client was built with only if Spotify rotated it.
func (c *Client) RefreshToken() string { return c.refresh }

func (c *Client) RecentlyPlayed(ctx context.Context) ([]PlayItem, error) {
	body, err := c.get(ctx, "/me/player/recently-played?limit=50")
	if err != nil {
		return nil, fmt.Errorf("recently-played: %w", err)
	}
	return DecodeRecentlyPlayed(body)
}

func (c *Client) Me(ctx context.Context) (User, error) {
	var u User
	body, err := c.get(ctx, "/me")
	if err != nil {
		return u, fmt.Errorf("me: %w", err)
	}
	if err := json.Unmarshal(body, &u); err != nil {
		return u, fmt.Errorf("decode me: %w", err)
	}
	return u, nil
}

func (c *Client) Artist(ctx context.Context, id string) (Artist, error) {
	var a Artist
	body, err := c.get(ctx, "/artists/"+url.PathEscape(id))
	if err != nil {
		return a, fmt.Errorf("artist %s: %w", id, err)
	}
	if err := json.Unmarshal(body, &a); err != nil {
		return a, fmt.Errorf("decode artist %s: %w", id, err)
	}
	return a, nil
}

func (c *Client) token() (*oauth2.Token, error) {
	tok, err := c.src.Token()
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) && bytes.Contains(re.Body, []byte("invalid_grant")) {
			return nil, ErrInvalidGrant
		}
		return nil, fmt.Errorf("token refresh: %w", err)
	}
	if tok.RefreshToken != "" {
		c.refresh = tok.RefreshToken
	}
	return tok, nil
}

// get performs a GET with Spotify's retry rules: 429 waits Retry-After (up to
// maxRateRetries times, never longer than maxRetryAfter); 5xx and network
// errors retry with serverBackoff; any other non-200 fails at once.
func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	rateRetries, serverRetries := 0, 0
	for {
		tok, err := c.token()
		if err != nil {
			return nil, err
		}
		body, status, retryAfter, err := c.do(ctx, path, tok)
		switch {
		case err == nil && status == http.StatusOK:
			return body, nil
		case err == nil && status == http.StatusTooManyRequests:
			if rateRetries >= maxRateRetries || retryAfter > maxRetryAfter {
				return nil, &APIError{Status: status, Body: snippet(body)}
			}
			rateRetries++
			if err := c.sleep(ctx, retryAfter); err != nil {
				return nil, err
			}
			continue
		case err == nil && status < 500:
			return nil, &APIError{Status: status, Body: snippet(body)}
		case err == nil:
			err = &APIError{Status: status, Body: snippet(body)}
		}
		// 5xx or network error.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if serverRetries >= len(serverBackoff) {
			return nil, err
		}
		if serr := c.sleep(ctx, serverBackoff[serverRetries]); serr != nil {
			return nil, serr
		}
		serverRetries++
	}
}

func (c *Client) do(ctx context.Context, path string, tok *oauth2.Token) ([]byte, int, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, 0, 0, err
	}
	tok.SetAuthHeader(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return body, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), err
}

func parseRetryAfter(v string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs < 0 {
		return time.Second
	}
	return time.Duration(secs) * time.Second
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/spotify/ -v`
Expected: PASS for every test in `client_test.go` and `types_test.go`. `TestRequestTimeout` takes about 150ms.

- [ ] **Step 5: Vet and commit**

```bash
go vet ./internal/spotify/
git add internal/spotify/
git commit -m "Add raw-HTTP Spotify client with retries and token rotation"
```

---

### Task 4: Migration 002 and the store package

**Files:**
- Create: `migrations/002_poller_rewrite.up.sql`, `migrations/002_poller_rewrite.down.sql`
- Create: `internal/store/store.go`
- Test: `internal/store/store_test.go`

**Interfaces:**
- Consumes: `spotify.PlayItem` and related types (Task 2); `spotify.Scopes` (Task 3, tests only).
- Produces (package `store`, import path `github.com/lyto/spotify-poller/internal/store`):
  - `type Store struct` (unexported fields); `func New(pool *pgxpool.Pool) *Store`
  - `type User struct { ID, SpotifyID, RefreshToken string; LastPlayedAt *time.Time }`
  - `type NewUser struct { SpotifyID, DisplayName, Country, RefreshToken string; Scopes []string }`
  - `func (*Store) ListPollableUsers(ctx) ([]User, error)`
  - `func (*Store) SavePlays(ctx, userID string, items []spotify.PlayItem) (int, error)`
  - `func (*Store) RecordFailure(ctx, userID string, cause error) error`
  - `func (*Store) SaveRefreshToken(ctx, userID, token string) error`
  - `func (*Store) UpsertUser(ctx, u NewUser) (created bool, err error)`
  - `func (*Store) ArtistsMissingImages(ctx, limit int) ([]string, error)`
  - `func (*Store) SetArtistImage(ctx, artistID, url string) error`

**Test database:** integration tests need `TEST_DATABASE_URL` pointing at a database used **only** for tests (never dev or prod). Each test creates and drops its own schema. On `music-db`:

```bash
sudo -u postgres createdb -O spotify spotify_poller_test
export TEST_DATABASE_URL='postgres://spotify:...@music-db:5432/spotify_poller_test?sslmode=disable'
```

Without it the tests **skip**. If you can't reach a test database, say so in your report: the store has not been verified until these tests have actually run.

- [ ] **Step 1: Write migration 002**

`migrations/002_poller_rewrite.up.sql`:

```sql
-- 002_poller_rewrite.up.sql
-- Columns the Spotify API no longer returns to this app (probe, 2026-09-30).
-- tracks.popularity only ever held 0s written by the old code.
ALTER TABLE tracks  DROP COLUMN popularity;
ALTER TABLE artists DROP COLUMN popularity,
                    DROP COLUMN followers;

-- Latest poll failure, so a broken user is diagnosable with one SELECT.
ALTER TABLE users   ADD  COLUMN last_error TEXT;
```

`migrations/002_poller_rewrite.down.sql`:

```sql
-- 002_poller_rewrite.down.sql
-- Restores the dropped columns empty; the old zeros were never real data.
ALTER TABLE users   DROP COLUMN last_error;
ALTER TABLE artists ADD  COLUMN popularity SMALLINT,
                    ADD  COLUMN followers  INT;
ALTER TABLE tracks  ADD  COLUMN popularity SMALLINT;
```

- [ ] **Step 2: Write the failing tests**

`internal/store/store_test.go`:

```go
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
```

- [ ] **Step 3: Run the tests to verify they fail**

Run: `go test ./internal/store/`
Expected: FAIL to compile — `undefined: New`, `undefined: Store`, etc.

- [ ] **Step 4: Implement**

`internal/store/store.go`:

```go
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
// no-ops. Album and track fields that are missing (NULL, or '' / 0 as the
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
// (image_url NULL). '' means checked and Spotify has none.
func (s *Store) ArtistsMissingImages(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM artists WHERE image_url IS NULL ORDER BY fetched_at, id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// SetArtistImage stores an artist's image URL ('' = Spotify has none).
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
```

- [ ] **Step 5: Run the tests to verify they pass**

Run: `go vet ./internal/store/ && TEST_DATABASE_URL=... go test ./internal/store/ -v`
Expected: PASS for all tests, **not SKIP**. If `TEST_DATABASE_URL` isn't available, run `go test ./internal/store/` to confirm it compiles (every test skips) and report the store as unverified.

- [ ] **Step 6: Commit**

```bash
git add migrations/002_poller_rewrite.up.sql migrations/002_poller_rewrite.down.sql internal/store/
git commit -m "Add migration 002 and store package"
```

---

### Task 5: Poller workflow

**Files:**
- Create: `internal/poller/poller.go`
- Test: `internal/poller/poller_test.go`

**Interfaces:**
- Consumes: `spotify.PlayItem`, `spotify.Artist`, `spotify.APIError` (Tasks 2–3); `store.User` (Task 4).
- Produces (package `poller`, import path `github.com/lyto/spotify-poller/internal/poller`):
  - `type Spotify interface { RecentlyPlayed(ctx) ([]spotify.PlayItem, error); Artist(ctx, id string) (spotify.Artist, error); RefreshToken() string }` — `*spotify.Client` satisfies it
  - `type Store interface` with the six `*store.Store` methods `ListPollableUsers`, `SavePlays`, `RecordFailure`, `SaveRefreshToken`, `ArtistsMissingImages`, `SetArtistImage` — `*store.Store` satisfies it
  - `type Poller struct { Store Store; NewClient func(refreshToken string) Spotify; Log *slog.Logger; EnrichLimit int }`
  - `type Result struct { Users, Failed int }`
  - `func (*Poller) Run(ctx) (Result, error)` — error only when users can't be listed
  - `func ExitCode(Result) int`

- [ ] **Step 1: Write the failing tests**

`internal/poller/poller_test.go`:

```go
package poller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lyto/spotify-poller/internal/spotify"
	"github.com/lyto/spotify-poller/internal/store"
)

var (
	t0   = time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	boom = errors.New("boom")
)

type fakeClient struct {
	items       []spotify.PlayItem
	err         error
	refresh     string // "" = not rotated
	artists     map[string]spotify.Artist
	artistErr   map[string]error
	artistCalls []string
}

func (f *fakeClient) RecentlyPlayed(context.Context) ([]spotify.PlayItem, error) { return f.items, f.err }
func (f *fakeClient) RefreshToken() string                                       { return f.refresh }
func (f *fakeClient) Artist(_ context.Context, id string) (spotify.Artist, error) {
	f.artistCalls = append(f.artistCalls, id)
	if err := f.artistErr[id]; err != nil {
		return spotify.Artist{}, err
	}
	return f.artists[id], nil
}

type fakeStore struct {
	users    []store.User
	listErr  error
	saveErr  map[string]error
	saved    map[string]int
	failures map[string]error
	tokens   map[string]string
	missing  []string
	images   map[string]string
}

func newFakeStore(users ...store.User) *fakeStore {
	return &fakeStore{users: users, saveErr: map[string]error{}, saved: map[string]int{},
		failures: map[string]error{}, tokens: map[string]string{}, images: map[string]string{}}
}

func (s *fakeStore) ListPollableUsers(context.Context) ([]store.User, error) { return s.users, s.listErr }
func (s *fakeStore) SavePlays(_ context.Context, userID string, items []spotify.PlayItem) (int, error) {
	if err := s.saveErr[userID]; err != nil {
		return 0, err
	}
	s.saved[userID] = len(items)
	return len(items), nil
}
func (s *fakeStore) RecordFailure(_ context.Context, userID string, err error) error {
	s.failures[userID] = err
	return nil
}
func (s *fakeStore) SaveRefreshToken(_ context.Context, userID, token string) error {
	s.tokens[userID] = token
	return nil
}
func (s *fakeStore) ArtistsMissingImages(context.Context, int) ([]string, error) { return s.missing, nil }
func (s *fakeStore) SetArtistImage(_ context.Context, id, url string) error {
	s.images[id] = url
	return nil
}

func user(name string) store.User {
	return store.User{ID: "id-" + name, SpotifyID: name, RefreshToken: "rt-" + name}
}

// plays returns n plays, newest first, 3 minutes apart.
func plays(n int, newest time.Time) []spotify.PlayItem {
	items := make([]spotify.PlayItem, n)
	for i := range items {
		items[i] = spotify.PlayItem{
			PlayedAt: newest.Add(-time.Duration(i) * 3 * time.Minute),
			Track:    spotify.Track{ID: fmt.Sprintf("t%d", i)},
		}
	}
	return items
}

func newTestPoller(st *fakeStore, clients map[string]*fakeClient) (*Poller, *bytes.Buffer) {
	var logs bytes.Buffer
	return &Poller{
		Store:       st,
		Log:         slog.New(slog.NewTextHandler(&logs, nil)),
		EnrichLimit: 20,
		NewClient: func(rt string) Spotify {
			c, ok := clients[rt]
			if !ok {
				panic("no fake client for " + rt)
			}
			return c
		},
	}, &logs
}

func TestRunContinuesAfterUserFailure(t *testing.T) {
	st := newFakeStore(user("a"), user("b"), user("c"))
	p, logs := newTestPoller(st, map[string]*fakeClient{
		"rt-a": {items: plays(2, t0)},
		"rt-b": {err: boom},
		"rt-c": {items: plays(3, t0)},
	})
	res, err := p.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res != (Result{Users: 3, Failed: 1}) {
		t.Fatalf("result = %+v", res)
	}
	if !maps.Equal(st.saved, map[string]int{"id-a": 2, "id-c": 3}) {
		t.Fatalf("saved = %v", st.saved)
	}
	if len(st.failures) != 1 || !errors.Is(st.failures["id-b"], boom) {
		t.Fatalf("failures = %v", st.failures)
	}
	if !strings.Contains(logs.String(), `msg="poll failed" user=b`) {
		t.Fatalf("missing failure log:\n%s", logs)
	}
	if !strings.Contains(logs.String(), `msg=polled user=a fetched=2 new=2`) {
		t.Fatalf("missing polled log:\n%s", logs)
	}
}

func TestRunRecordsSaveFailure(t *testing.T) {
	st := newFakeStore(user("a"))
	st.saveErr["id-a"] = boom
	p, _ := newTestPoller(st, map[string]*fakeClient{"rt-a": {items: plays(1, t0)}})
	res, err := p.Run(context.Background())
	if err != nil || res.Failed != 1 || !errors.Is(st.failures["id-a"], boom) {
		t.Fatalf("res=%+v err=%v failures=%v", res, err, st.failures)
	}
}

func TestRunSavesRotatedToken(t *testing.T) {
	st := newFakeStore(user("a"), user("b"), user("c"))
	p, _ := newTestPoller(st, map[string]*fakeClient{
		"rt-a": {items: plays(1, t0), refresh: "rt-a-new"},
		"rt-b": {items: plays(1, t0), refresh: "rt-b"},      // unchanged
		"rt-c": {err: boom, refresh: "rt-c-new"},             // rotated, then the fetch failed
	})
	if _, err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"id-a": "rt-a-new", "id-c": "rt-c-new"}
	if !maps.Equal(st.tokens, want) {
		t.Fatalf("tokens = %v, want %v", st.tokens, want)
	}
}

func TestRunGapDetection(t *testing.T) {
	ptr := func(ts time.Time) *time.Time { return &ts }
	cases := []struct {
		name string
		n    int
		last *time.Time
		want bool
	}{
		{"full page entirely after cursor", 50, ptr(t0.Add(-4 * time.Hour)), true},
		{"full page overlaps cursor", 50, ptr(t0.Add(-time.Hour)), false},
		{"partial page", 10, ptr(t0.Add(-4 * time.Hour)), false},
		{"first poll", 50, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := user("a")
			u.LastPlayedAt = tc.last
			p, logs := newTestPoller(newFakeStore(u), map[string]*fakeClient{"rt-a": {items: plays(tc.n, t0)}})
			if _, err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(logs.String(), `msg="possible gap"`); got != tc.want {
				t.Fatalf("gap logged = %v, want %v\n%s", got, tc.want, logs)
			}
		})
	}
}

func TestEnrich(t *testing.T) {
	st := newFakeStore(user("a"))
	st.missing = []string{"x", "y", "z"}
	p, logs := newTestPoller(st, map[string]*fakeClient{"rt-a": {
		items:     plays(1, t0),
		artists:   map[string]spotify.Artist{"x": {ID: "x", Images: []spotify.Image{{URL: "https://img/x-big"}, {URL: "https://img/x-small"}}}},
		artistErr: map[string]error{"y": &spotify.APIError{Status: 404}, "z": &spotify.APIError{Status: 503}},
	}})
	res, err := p.Run(context.Background())
	if err != nil || res.Failed != 0 {
		t.Fatalf("res=%+v err=%v; enrichment errors must not fail the poll", res, err)
	}
	want := map[string]string{"x": "https://img/x-big", "y": ""} // z left for a later run
	if !maps.Equal(st.images, want) {
		t.Fatalf("images = %v, want %v", st.images, want)
	}
	if !strings.Contains(logs.String(), "artist=z") || !strings.Contains(logs.String(), "msg=enriched artists=2") {
		t.Fatalf("logs:\n%s", logs)
	}
}

func TestEnrichUsesFirstSuccessfulUser(t *testing.T) {
	st := newFakeStore(user("a"), user("b"))
	st.missing = []string{"x"}
	a := &fakeClient{err: boom}
	b := &fakeClient{items: plays(1, t0), artists: map[string]spotify.Artist{"x": {Images: []spotify.Image{{URL: "u"}}}}}
	p, _ := newTestPoller(st, map[string]*fakeClient{"rt-a": a, "rt-b": b})
	if _, err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(a.artistCalls) != 0 || !slices.Equal(b.artistCalls, []string{"x"}) {
		t.Fatalf("a calls=%v b calls=%v", a.artistCalls, b.artistCalls)
	}
}

func TestEnrichSkippedWhenAllUsersFail(t *testing.T) {
	st := newFakeStore(user("a"))
	st.missing = []string{"x"}
	a := &fakeClient{err: boom}
	p, _ := newTestPoller(st, map[string]*fakeClient{"rt-a": a})
	if _, err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(a.artistCalls) != 0 || len(st.images) != 0 {
		t.Fatalf("enrichment ran: calls=%v images=%v", a.artistCalls, st.images)
	}
}

func TestRunListError(t *testing.T) {
	st := newFakeStore()
	st.listErr = boom
	p, _ := newTestPoller(st, nil)
	if _, err := p.Run(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
}

func TestExitCode(t *testing.T) {
	cases := map[Result]int{
		{Users: 0, Failed: 0}: 0,
		{Users: 3, Failed: 0}: 0,
		{Users: 3, Failed: 1}: 2,
	}
	for res, want := range cases {
		if got := ExitCode(res); got != want {
			t.Errorf("ExitCode(%+v) = %d, want %d", res, got, want)
		}
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/poller/`
Expected: FAIL to compile — `undefined: Poller`, `undefined: Spotify`, etc.

- [ ] **Step 3: Implement**

`internal/poller/poller.go`:

```go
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
		// Even after a failed fetch: Spotify may already have rotated the token.
		p.persistToken(ctx, u, c)
		if err != nil {
			res.Failed++
			p.Log.Error("poll failed", "user", u.SpotifyID, "err", err)
			if rerr := p.Store.RecordFailure(ctx, u.ID, err); rerr != nil {
				p.Log.Error("record failure", "user", u.SpotifyID, "err", rerr)
			}
			continue
		}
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
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go vet ./internal/poller/ && go test ./internal/poller/ -v`
Expected: PASS for all tests.

- [ ] **Step 5: Commit**

```bash
git add internal/poller/
git commit -m "Add multi-user poller with gap detection and artist enrichment"
```

---

### Task 6: Login command

**Files:**
- Create: `internal/login/login.go`
- Test: `internal/login/login_test.go`

**Interfaces:**
- Consumes: `spotify.Config`, `spotify.NewFromToken`, `(*spotify.Client).Me` (Task 3); `store.NewUser` (Task 4).
- Produces (package `login`, import path `github.com/lyto/spotify-poller/internal/login`):
  - `type Store interface { UpsertUser(ctx, store.NewUser) (bool, error) }` — `*store.Store` satisfies it
  - `type Options struct { Config spotify.Config; Store Store; Out io.Writer; Timeout time.Duration }` (`Timeout` 0 = 5 minutes)
  - `func Run(ctx context.Context, opts Options) error`
  - `func AuthURL(oc *oauth2.Config, state string) string`

- [ ] **Step 1: Write the failing tests**

`internal/login/login_test.go`:

```go
package login

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lyto/spotify-poller/internal/spotify"
	"github.com/lyto/spotify-poller/internal/store"
)

type fakeStore struct {
	got     store.NewUser
	created bool
	calls   int
}

func (s *fakeStore) UpsertUser(_ context.Context, u store.NewUser) (bool, error) {
	s.got = u
	s.calls++
	return s.created, nil
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

var authURLRe = regexp.MustCompile(`https://accounts\.spotify\.com/authorize\?\S+`)

func waitForAuthURL(t *testing.T, out *syncBuffer) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if m := authURLRe.FindString(out.String()); m != "" {
			return m
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("auth URL never printed; output:\n%s", out.String())
	return ""
}

func TestAuthURL(t *testing.T) {
	oc := spotify.Config{ClientID: "cid", RedirectURL: "http://127.0.0.1:8080/callback"}.OAuth()
	u, err := url.Parse(AuthURL(oc, "st8"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != "accounts.spotify.com" || u.Path != "/authorize" {
		t.Errorf("url = %s", u)
	}
	checks := map[string]string{
		"show_dialog":   "true",
		"state":         "st8",
		"client_id":     "cid",
		"response_type": "code",
		"redirect_uri":  "http://127.0.0.1:8080/callback",
		"scope":         "user-read-recently-played user-read-private user-top-read",
	}
	for k, want := range checks {
		if got := q.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestNewState(t *testing.T) {
	a, err := newState()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newState()
	if len(a) != 64 || a == b {
		t.Fatalf("states %q, %q; want two different 64-char values", a, b)
	}
}

func TestCallback(t *testing.T) {
	codes := make(chan string, 1)
	errs := make(chan error, 1)
	h := callback("good", codes, errs)
	serve := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, target, nil))
		return rec
	}

	if rec := serve("/callback?state=bad&code=abc"); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong state: status %d, want 400", rec.Code)
	}
	if rec := serve("/callback?state=good"); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing code: status %d, want 400", rec.Code)
	}
	select {
	case c := <-codes:
		t.Fatalf("code %q accepted from a bad request", c)
	case err := <-errs:
		t.Fatalf("unexpected error %v", err)
	default:
	}

	serve("/callback?state=good&error=access_denied")
	select {
	case err := <-errs:
		if !strings.Contains(err.Error(), "access_denied") {
			t.Fatalf("err = %v", err)
		}
	default:
		t.Fatal("denial not reported")
	}

	if rec := serve("/callback?state=good&code=abc"); rec.Code != http.StatusOK {
		t.Fatalf("good callback: status %d", rec.Code)
	}
	if c := <-codes; c != "abc" {
		t.Fatalf("code = %q", c)
	}
}

func TestRunEndToEnd(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") != "authorization_code" || r.FormValue("code") != "the-code" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at-login", "token_type": "Bearer", "expires_in": 3600,
			"refresh_token": "rt-login", "scope": "user-read-recently-played user-read-private user-top-read",
		})
	}))
	defer tokenSrv.Close()
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/me" || r.Header.Get("Authorization") != "Bearer at-login" {
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"id":"friend1","display_name":"Friend","country":"US"}`))
	}))
	defer apiSrv.Close()

	port := freePort(t)
	st := &fakeStore{created: true}
	out := &syncBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), Options{
			Config: spotify.Config{
				ClientID: "id", ClientSecret: "secret",
				RedirectURL: fmt.Sprintf("http://127.0.0.1:%d/callback", port),
				TokenURL:    tokenSrv.URL, APIBase: apiSrv.URL,
			},
			Store: st, Out: out, Timeout: 5 * time.Second,
		})
	}()

	authURL, err := url.Parse(waitForAuthURL(t, out))
	if err != nil {
		t.Fatal(err)
	}
	cb := fmt.Sprintf("http://127.0.0.1:%d/callback?state=%s&code=the-code", port, authURL.Query().Get("state"))
	resp, err := http.Get(cb)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback status %d", resp.StatusCode)
	}
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := store.NewUser{
		SpotifyID: "friend1", DisplayName: "Friend", Country: "US", RefreshToken: "rt-login",
		Scopes: []string{"user-read-recently-played", "user-read-private", "user-top-read"},
	}
	if st.calls != 1 || !reflect.DeepEqual(st.got, want) {
		t.Fatalf("upsert calls=%d got=%+v", st.calls, st.got)
	}
	if !strings.Contains(out.String(), `linked "Friend" (friend1) — new user, polling enabled`) {
		t.Fatalf("output:\n%s", out.String())
	}
	if strings.Contains(out.String(), "rt-login") || strings.Contains(out.String(), "at-login") {
		t.Fatal("output leaks a token")
	}
}

func TestRunTimesOut(t *testing.T) {
	err := Run(context.Background(), Options{
		Config: spotify.Config{ClientID: "id", RedirectURL: fmt.Sprintf("http://127.0.0.1:%d/callback", freePort(t))},
		Store:  &fakeStore{}, Out: &syncBuffer{}, Timeout: 100 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "no authorization received") {
		t.Fatalf("err = %v", err)
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/login/`
Expected: FAIL to compile — `undefined: AuthURL`, `undefined: Run`, etc.

- [ ] **Step 3: Implement**

`internal/login/login.go`:

```go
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
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go vet ./internal/login/ && go test ./internal/login/ -v`
Expected: PASS for all tests.

- [ ] **Step 5: Commit**

```bash
git add internal/login/
git commit -m "Add login command for onboarding users"
```

---

### Task 7: Wire up main, remove the old code, final verification

**Files:**
- Rewrite: `main.go`
- Create: `main_test.go`
- Delete: `store.go`, `convert.go` (repo root)
- Modify: `go.mod`, `go.sum` (via `go mod tidy`)

**Interfaces:**
- Consumes: everything above — `spotify.Config`, `spotify.New`, `store.New`, `poller.Poller`, `poller.Spotify`, `poller.ExitCode`, `login.Run`, `login.Options`.
- Produces: the binary. `func loadConfig(getenv func(string) string) (spotify.Config, string, error)` (package `main`, tested).

- [ ] **Step 1: Delete the old code and write the failing config test**

```bash
git rm store.go convert.go
```

`main_test.go`:

```go
package main

import (
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfig(t *testing.T) {
	cfg, dbURL, err := loadConfig(env(map[string]string{
		"SPOTIFY_ID": "id", "SPOTIFY_SECRET": "secret", "DATABASE_URL": "postgres://x",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientID != "id" || cfg.ClientSecret != "secret" || dbURL != "postgres://x" {
		t.Fatalf("cfg=%+v db=%q", cfg, dbURL)
	}
	if cfg.RedirectURL != "http://127.0.0.1:8080/callback" {
		t.Fatalf("redirect = %q, want the default", cfg.RedirectURL)
	}

	cfg, _, err = loadConfig(env(map[string]string{
		"SPOTIFY_ID": "id", "SPOTIFY_SECRET": "secret", "DATABASE_URL": "postgres://x",
		"SPOTIFY_REDIRECT_URI": "http://127.0.0.1:9999/cb",
	}))
	if err != nil || cfg.RedirectURL != "http://127.0.0.1:9999/cb" {
		t.Fatalf("override: cfg=%+v err=%v", cfg, err)
	}
}

func TestLoadConfigMissing(t *testing.T) {
	_, _, err := loadConfig(env(map[string]string{"SPOTIFY_ID": "id"}))
	if err == nil || !strings.Contains(err.Error(), "SPOTIFY_SECRET") || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("err = %v; want both missing variables named", err)
	}
}
```

- [ ] **Step 2: Run the test to verify it fails**

Run: `go test . -run LoadConfig`
Expected: FAIL to compile — `undefined: loadConfig` (and the old `main.go` no longer compiles without `store.go`/`convert.go`).

- [ ] **Step 3: Rewrite `main.go`**

```go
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
```

- [ ] **Step 4: Drop the zmb3 dependency**

Run: `go mod tidy && grep -c zmb3 go.mod go.sum`
Expected: `go.mod:0` and `go.sum:0`. Check `git diff go.mod`: `golang.org/x/oauth2` and `github.com/jackc/pgx/v5` are still at their pinned versions. If tidy bumped either one, put it back with `go get golang.org/x/oauth2@v0.0.0-20210810183815-faf39c7919d5 github.com/jackc/pgx/v5@v5.10.0 && go mod tidy`.

- [ ] **Step 5: Run the full verification**

Run: `gofmt -w . && gofmt -l . ; go vet ./... && go test ./... && go build -o spotify-poller .`
Expected: `gofmt -l` prints nothing (`-w` fixes any comment or field alignment in code pasted from this plan); vet is clean; every package passes (store tests skip unless `TEST_DATABASE_URL` is set; run them with it if available); build succeeds.

Then check the binary's error paths (no network or DB needed):

```bash
env -i ./spotify-poller; echo "exit=$?"
env -i ./spotify-poller bogus; echo "exit=$?"
env -i SPOTIFY_ID=x SPOTIFY_SECRET=y DATABASE_URL='postgres://nobody@127.0.0.1:1/none?connect_timeout=2' ./spotify-poller; echo "exit=$?"
```

Expected, in order:
1. `level=ERROR msg=config err="missing required environment variables: SPOTIFY_ID, SPOTIFY_SECRET, DATABASE_URL"`, then `exit=1`.
2. `usage: spotify-poller [login]` on stderr, then `exit=1`.
3. `level=ERROR msg="database unreachable" ...`, then `exit=1`.

- [ ] **Step 6: Confirm nothing from the old code is left**

Run: `grep -rn "315ykklpdrlu7xhzcyh7hv7binou\|abc123\|fmt.Println" --include=*.go . ; git status --short`
Expected: no grep matches. Status shows only this task's changes; the `spotify-poller` binary does not appear (it's ignored).

- [ ] **Step 7: Commit**

```bash
git add main.go main_test.go go.mod go.sum
git commit -m "Wire up poll and login commands; remove zmb3 and old single-user code"
```

---

## After the plan (manual, by the user)

Deployment follows `docs/db-migration-002.md`: dev database first, then prod with the timer stopped. Building and running against prod are not part of this plan.
