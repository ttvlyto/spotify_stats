# Spotify poller rewrite: design

**Date:** 2026-09-30
**Status:** Approved in brainstorming; awaiting written-spec review

## Goal

Clean up the existing Spotify history poller and make it multi-user. It is a self-hosted "Spotify Wrapped" data collector, and it will feed a larger project later. This phase is only about collecting listening history reliably and completely.

### What the user said
- Supports multiple users, onboarded in person at home (homelab).
- Clean up the script: it prints a lot of noise.
- Enrichment and collecting more data are wanted, but limited to what the API actually provides.
- Focus on history. Skip/listen-duration tracking is out of scope.
- Runs every 30 minutes as a systemd `Type=oneshot` service (`/etc/systemd/system/spotify-poller.service`, `EnvironmentFile=/etc/spotify-poller.env`, binary at `/opt/spotify-poller/spotify-poller`). This model stays.
- Postgres 18 is already deployed on the server with real data. Migrations must preserve it.

### Success criteria
- One run polls every enabled user, stores all new plays, and exits. One user's failure never blocks the others.
- No plays are lost at a 30-minute interval. Possible gaps (e.g. after downtime) are logged.
- Fields the API returns are no longer dropped: album type, release date (and precision), cover image, ISRC, and the raw JSON of each play.
- A new user is onboarded with one command, with no hand-written SQL.
- Output is a few log lines per run, readable in `journalctl`.

## API constraints (verified by probe, 2026-09-30)

The Spotify app is in development mode. A probe against the live API showed:

- **403 Forbidden:** `/artists?ids=`, `/tracks?ids=`, `/albums?ids=` (all batch lookups), `/artists/{id}/top-tracks`, `/artists/{id}/related-artists`, `/audio-features`.
- **`/artists/{id}`** returns only id, name, images and uri. There are no genres, popularity or followers.
- **Tracks** have no popularity. **ISRC is present** (50/50 recently-played items).
- **Albums** always return `genres: []`, have no label or popularity, and include a UPC.
- **`recently-played`** items already include album type, release date and precision, images, and ISRC. It returns at most 50 items and cannot page further back. Playback context was present on all sampled items.
- **`/me/top/*`** works.

Consequences: the only enrichment call worth making is `/artists/{id}` for artist images, one request per artist. Genres would need an external source later (e.g. MusicBrainz by ISRC), which is out of scope here.

## Architecture

One binary, two commands:

- `spotify-poller` (no arguments): poll all enabled users once, then exit. Run by the existing systemd unit.
- `spotify-poller login`: onboard or re-authorize a user through a browser.

The program uses one Spotify app (one client ID and secret) for all users. Each user's credential is the refresh token stored on their `users` row.

```
spotify-poller/
  main.go                  # config from env; dispatch: (none) → poll, "login" → login; exit codes
  internal/spotify/
    client.go              # per-user client from refresh token (golang.org/x/oauth2);
                           # RecentlyPlayed, Me, Artist; retries; timeouts
    types.go               # PlayItem/Track/Album/Artist/Image/PlayContext (+ Raw json.RawMessage)
  internal/store/
    store.go               # ListPollableUsers, SavePlays, RecordFailure, SaveRefreshToken,
                           # UpsertUser, ArtistsMissingImages, SetArtistImage
  internal/poller/
    poller.go              # per-user workflow; depends on small interfaces for spotify + store
  internal/login/
    login.go               # loopback OAuth flow
  migrations/
    001_init.up.sql / 001_init.down.sql   # moved from repo root
    002_poller_rewrite.up.sql / .down.sql
  docs/db-migration-002.md               # runbook for dev and prod migration
```

**Unit responsibilities:**
- `spotify`: turns a refresh token into authenticated API calls and decodes responses. It knows nothing about the database. It uses raw HTTP, not the zmb3 library, so no fields are dropped and the raw JSON can be kept.
- `store`: the only package that runs SQL.
- `poller`: handles one user per call. It depends on interfaces (`SpotifyClient`, `Store`) so it can be tested with fakes.
- `login`: runs the browser authorization and creates or updates the user's row.
- `main`: reads config, opens the DB pool, loops over users, and sets the exit code.

**Removed:** `convert.go`, the `github.com/zmb3/spotify/v2` dependency, all debug printing, the hardcoded `spotifyUserID`, and the hardcoded OAuth `state = "abc123"`.

**Housekeeping:** add a `.gitignore` covering the built `spotify-poller` binary, `probe-out/` and `*.dump`.

### Configuration (environment)

| Variable | Required | Default |
|---|---|---|
| `SPOTIFY_ID` | yes | |
| `SPOTIFY_SECRET` | yes | |
| `DATABASE_URL` | yes | (the current hardcoded localhost default is removed; a missing value is a config error) |
| `SPOTIFY_REDIRECT_URI` | no | `http://127.0.0.1:8080/callback` (login only) |

## Data flow: poll

For each user returned by `ListPollableUsers` (`poll_enabled AND refresh_token IS NOT NULL`, ordered by `last_polled_at NULLS FIRST`), handled one at a time:

1. **Fetch** `GET /me/player/recently-played?limit=50`. The `after` cursor is deliberately **not** used: the API cannot page past 50 items, and the `(user_id, played_at)` primary key already removes duplicates.
2. **Decode** `items` as `[]json.RawMessage`. Each element is decoded into `PlayItem`, and its exact bytes are kept in `PlayItem.Raw` and stored in `plays.raw`. Local files (empty track ID) are skipped.
3. **Gap check:** if 50 items came back and the oldest `played_at` is newer than the user's `last_played_at` (which is not NULL), log a `WARN "possible gap"`. Plays older than the window cannot be recovered.
4. **Save** with `SavePlays` in one transaction, in FK-safe order (artists → albums → tracks → track_artists → plays):
   - artists: `ON CONFLICT (id) DO NOTHING`.
   - albums: `ON CONFLICT (id) DO UPDATE SET col = COALESCE(NULLIF(albums.col, ''), EXCLUDED.col)` for `album_type`, `release_date`, `release_date_precision`, `image_url` (and `NULLIF(albums.total_tracks, 0)` for `total_tracks`). This fills in rows written by the old code, which stored unmapped fields as `''` or `0`, without ever overwriting real values. New rows store empty values as NULL.
   - tracks: same `COALESCE` fill-in for `isrc`, `explicit` and `album_id`.
   - track_artists, plays: `ON CONFLICT DO NOTHING`.
   - users: always set `last_polled_at = now()` and `poll_failures = 0`, clear `last_error`, and when the batch is not empty set `last_played_at = GREATEST(last_played_at, newest)`. This fixes the old behaviour, which skipped the update when the batch was empty.
   - The function returns the number of new plays inserted.
5. **Enrich artist images:** `ArtistsMissingImages(limit 20)` (global, not per user), then `GET /artists/{id}` for each, then `SetArtistImage` (sets `image_url`, `fetched_at = now()`) using the first (largest) image. An artist with no images is marked by setting `image_url = ''` so it is not fetched again. Enrichment errors are logged and never fail the poll. Enrichment runs once per run, after all users have been polled, using the first user whose poll succeeded.
6. **Persist a rotated refresh token** if the token source returned a different one.

## Schema changes: migration 002

```sql
-- up
ALTER TABLE tracks  DROP COLUMN popularity;
ALTER TABLE artists DROP COLUMN popularity, DROP COLUMN followers;
ALTER TABLE users   ADD  COLUMN last_error TEXT;

-- down
ALTER TABLE users   DROP COLUMN last_error;
ALTER TABLE artists ADD  COLUMN popularity SMALLINT, ADD COLUMN followers INT;
ALTER TABLE tracks  ADD  COLUMN popularity SMALLINT;
```

- `tracks.popularity` currently holds only zeros (the Go default value written by the old code), not real data.
- `artists.genres` is kept (empty), reserved for a future external genre source.
- Migrations are applied by hand with `psql -v ON_ERROR_STOP=1 -1 -f`. The poller does not run migrations.
- The old binary writes `tracks.popularity` and the new binary writes `users.last_error`, so the migration and the binary swap happen together with the timer stopped. The full procedure, including dev database setup, verification and rollback, is in `docs/db-migration-002.md`.

## Error handling

| Condition | Behaviour |
|---|---|
| Token refresh returns `invalid_grant` | User fails: `poll_failures += 1`, `last_error = "invalid_grant: re-run login"`. Never auto-disabled. |
| HTTP 429 | Sleep for `Retry-After` and retry, up to 3 times. If `Retry-After` > 60s, fail this user for this run. |
| HTTP 5xx / network error | Retry twice with 1s then 3s backoff, then fail the user. |
| Any error during enrichment (incl. 403) | Log a warning and continue. Never a user failure. |
| DB error in `SavePlays` | Transaction rolls back and the user fails. The plays remain in Spotify's last-50 window for the next run. |
| DB unreachable / config missing at startup | Log an error and exit 1. |

User failures are recorded with `RecordFailure(userID, err)`, which increments `poll_failures` and sets `last_error` (truncated to 500 characters).

**Exit codes:** `0` if all users succeeded (including when there are zero users), `1` for a config or DB startup failure, `2` if one or more users failed. Systemd shows both non-zero codes as a failed unit.

**Timeouts:** 15s per HTTP request (`http.Client.Timeout`) and a 5-minute overall `context` deadline per run.

**Logging:** `log/slog` text handler to stdout (journald captures it). One INFO line per user per run, plus WARN/ERROR as they occur:
```
level=INFO msg=polled user=lyto fetched=50 new=7
level=INFO msg=enriched artists=3
level=WARN msg="possible gap" user=lyto oldest_fetched=... last_played_at=...
level=ERROR msg="poll failed" user=friend err="invalid_grant: re-run login"
```
Logs use `spotify_id` (or display name) as the user label. Access and refresh tokens are never logged.

## Login command

`spotify-poller login`:

1. Listen on the host and port from `SPOTIFY_REDIRECT_URI` (default `127.0.0.1:8080`).
2. Generate `state` from 32 bytes of `crypto/rand`, hex-encoded.
3. Print the authorize URL with `show_dialog=true`. This forces Spotify's consent screen and its "Not you?" link, so onboarding a friend on a machine where your own Spotify session is logged in doesn't silently link your account again. The command does not open a browser itself.
4. On callback: reject a state mismatch (HTTP 400, keep waiting), treat `error=` as a failure, then exchange the code.
5. Call `GET /me` to get `id`, `display_name` and `country`.
6. `UpsertUser`: `INSERT ... ON CONFLICT (spotify_id) DO UPDATE` sets `refresh_token`, `display_name`, `country` and `scopes` (from the token response), with `poll_enabled = true`, `poll_failures = 0` and `last_error = NULL`. Running login again is how a broken user is fixed.
7. Print `linked "<display_name>" (<spotify_id>) — new user, polling enabled` or `— existing user, token refreshed`.
8. Give up after 5 minutes without a callback, and shut the listener down in every case.

**Scopes:** `user-read-recently-played`, `user-read-private`, `user-top-read`. `user-top-read` is requested now, although it is not used yet, so the larger project won't need every user to log in again. `user-read-currently-playing` and both `playlist-modify-*` scopes are dropped.

Remote access: open the URL on the machine running `login`, or use `ssh -L 8080:127.0.0.1:8080 <server>`. Each user must also be added to the app's allowlist in the Spotify developer dashboard, a manual step outside this tool.

The existing user's stored refresh token keeps working, so they don't need to log in again.

## Testing

- **`internal/spotify`** (unit, `httptest`): fixtures taken from the 2026-09-30 probe responses (with personal details trimmed). They cover decoding, exact preservation of each item's `Raw` bytes, skipping local files, 429 + `Retry-After`, 5xx retries, detecting `invalid_grant`, and the request timeout.
- **`internal/poller`** (unit, fake `SpotifyClient` and `Store`): gap detection, one user failing while the others succeed, saving a rotated token, enrichment errors not failing the poll, exit-code selection.
- **`internal/store`** (integration, only when `TEST_DATABASE_URL` is set, otherwise skipped): each test applies 001 and 002 to a fresh schema. They cover duplicate plays, COALESCE fill-in not overwriting existing values, `last_polled_at` updating on an empty batch, `RecordFailure` and the reset on success, rollback leaving no partial batch, and the `UpsertUser` insert and update paths.
- **`internal/login`**: unit-test state validation and the URL contents (scopes, `show_dialog`). The full browser flow is checked by hand.
- **Manual:** run against `spotify_history_dev` following `docs/db-migration-002.md` before prod.

## Out of scope

- Skip and listen-duration tracking (`/me/player` polling).
- Genre enrichment (MusicBrainz/Last.fm).
- Importing Spotify's Extended Streaming History export.
- Encrypting refresh tokens at rest (accepted risk: the database is on a private homelab server, and the client secret already sits in the same env file).
- Commands to disable or remove users (use SQL).
- A web-based sign-up flow (belongs to the larger project).
- Running inside Docker or a built-in scheduler (systemd stays responsible for scheduling).
