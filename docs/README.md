# spotify-poller: technical overview

`spotify-poller` is a single Go binary (module `github.com/lyto/spotify-poller`) that stores Spotify recently-played history in Postgres for multiple users. A run polls each enabled user once and exits. The repo contains no scheduler, systemd unit, Dockerfile or Makefile; how you run it periodically is outside the code. (Older design docs mention a 30-minute systemd oneshot; that is not something this repo ships or the code enforces.)

For the migration runbook see [db-migration-002.md](db-migration-002.md).

## Commands

| Invocation | Effect |
|---|---|
| `spotify-poller` | Poll every pollable user once, then exit. |
| `spotify-poller login` | Interactive OAuth onboarding for one user. |
| anything else (including `login` with extra args, or `poll`) | Prints `usage: spotify-poller [login]` to stderr, exit 1, before config is read. |

There are no flags.

### Exit codes

- `0`: poll run finished with no failed users (including zero users); login succeeded.
- `1`: bad usage, missing env vars, database unreachable (10s ping), login failure, or the user list could not be fetched.
- `2`: the run completed but one or more users failed.

## Configuration

| Variable | Required | Default | Notes |
|---|---|---|---|
| `SPOTIFY_ID` | yes | | OAuth client ID. |
| `SPOTIFY_SECRET` | yes | | OAuth client secret. |
| `DATABASE_URL` | yes | | pgx connection string. |
| `SPOTIFY_REDIRECT_URI` | no | `http://127.0.0.1:8080/callback` | Only used by `login`, but read by both commands. |
| `TEST_DATABASE_URL` | tests only | | Enables store tests. |

Empty values count as unset. All missing required variables are reported together (`missing required environment variables: A, B`). Because config is checked first, `login` also needs `DATABASE_URL` and a working database.

Logging is `slog` text format on stdout.

## Architecture

All code besides `main.go` is under `internal/`.

- `main.go`: parses args, loads config, connects to Postgres, wires dependencies, dispatches.
- `internal/spotify`: Spotify HTTP client and types. Handles OAuth token refresh, retries, and decoding. Knows nothing about the database.
- `internal/store`: the only package containing SQL. Users, plays, artists, albums, tracks, failure records.
- `internal/poller`: the poll loop. Defines small `Spotify` and `Store` interfaces, satisfied by `*spotify.Client` and `*store.Store`.
- `internal/login`: local-callback OAuth onboarding.
- `migrations/`: SQL migrations (`001_init`, `002_poller_rewrite`, each with up and down). Applied manually.

Spotify endpoints used: `GET /me/player/recently-played?limit=50`, `GET /me`, `GET /artists/{id}`. Requested scopes: `user-read-recently-played`, `user-read-private`, `user-top-read` (no code currently calls a top-items endpoint).

## Data flow of a poll run

1. `main` loads env, connects (10s ping), and creates a context with a 5-minute deadline.
2. `Poller.Run` lists pollable users: `poll_enabled` and a non-empty `refresh_token`, ordered by `last_polled_at NULLS FIRST, spotify_id`. If listing fails, the run returns an error (exit 1).
3. Users are processed sequentially. For each: create a client from the stored refresh token, fetch the 50 most recent plays (no `after` cursor), run gap detection, then `SavePlays` in one transaction. A `polled` line is logged with `fetched` and `new` counts.
4. After each user, success or failure, bookkeeping runs under a context detached from the run deadline with its own 10s timeout: save a rotated refresh token if one appeared, and, if the poll failed, record the failure.
5. After all users, if at least one succeeded, artist enrichment runs once using the first successful user's client.
6. The exit code is `0` or `2` depending on whether any user failed.

### What `SavePlays` writes

Per item (items without a track ID are skipped), in one transaction: artists (id and name, insert-if-absent), albums, tracks, `track_artists` (with position), then the play (`ON CONFLICT DO NOTHING` on `(user_id, played_at)`). Albums and tracks only fill in missing values (null, empty or zero) and never overwrite `name` or `duration_ms`. `plays.raw` holds each item's original JSON. Finally the user row is updated: `last_polled_at = now()`, `last_played_at = GREATEST(existing, newest)` (never moves backward), `poll_failures = 0`, `last_error = NULL`. This update runs even for an empty batch. Any error rolls back the whole transaction. The newest timestamp is computed from all items with a track ID, not only newly inserted ones. The returned count is the number of newly inserted plays.

Local files and items with no track ID are dropped at decode time.

## Database schema summary

Defined by `migrations/001_init.up.sql` plus `002_poller_rewrite.up.sql`:

- `users`: `id` (UUID), `spotify_id` (unique), `display_name`, `email`, `country`, `refresh_token`, `scopes`, `last_polled_at`, `last_played_at`, `poll_enabled` (default true), `poll_failures`, `last_error` (added in 002), `timezone`, `created_at`, `updated_at` (trigger-maintained).
- `artists`: `id`, `name`, `genres TEXT[]`, `image_url`, `fetched_at`. `image_url` NULL means not yet checked; `''` means checked, none available.
- `albums`: `id`, `name`, `album_type`, `release_date`, `release_date_precision`, `total_tracks`, `image_url`, `fetched_at`.
- `tracks`: `id`, `name`, `album_id`, `duration_ms`, `explicit`, `isrc`, `fetched_at`.
- `track_artists`: PK `(track_id, artist_id)`, `position`.
- `plays`: PK `(user_id, played_at)`, `track_id`, `context_type`, `context_uri`, `raw` (JSONB), `inserted_at`.

Migration 002 drops `tracks.popularity`, `artists.popularity` and `artists.followers`, and adds `users.last_error`. The code never writes `users.email`, `users.timezone` (default only) or `artists.genres` (stays empty).

The migrations are not run by the program. See [db-migration-002.md](db-migration-002.md) for the upgrade and rollback procedure.

## Behavior worth knowing

### Gap detection

A warning `possible gap` is logged when the user has a `last_played_at`, the decoded result has at least 50 items (the limit; local files and items without a track ID are dropped before the count, so a page where Spotify returned 50 items but one was dropped does not trigger the warning), and the oldest fetched `played_at` is strictly after `last_played_at`. That suggests plays were missed between runs. It only logs; nothing is backfilled, the saved data is unchanged, and the exit code is unaffected.

### Artist enrichment

Once per run (not per user) after all users, up to 20 artists with `image_url IS NULL` (oldest `fetched_at` first) are fetched via `GET /artists/{id}`, and the first image URL is stored (`''` if none). A 404 is stored as `''`. Other errors log a WARN `enrich artist` and the artist is retried on a later run. Enrichment never fails the run. It uses the run context, so it stops being possible after the 5-minute deadline. Only images are enriched; genres, popularity and followers are not fetched.

### Token rotation

The client tracks the latest non-empty refresh token returned by the OAuth token source. After each user's poll (even a failed one), if it differs from the stored one it is saved. A failure to save is logged (`save rotated refresh token`, ERROR) but does not count as a user failure. A refresh error whose body contains `invalid_grant` becomes `ErrInvalidGrant` ("invalid_grant: re-run login"). Users are never auto-disabled; set `poll_enabled = FALSE` by hand if desired.

### Deadlines, timeouts and retries

- Poll run: 5-minute context. Token refreshes also run under it.
- Each HTTP request (including token refresh): 15s client timeout.
- Bookkeeping writes (token save, failure record): detached from the run context, 10s each, so they still happen after the deadline. `SavePlays` and enrichment are not detached and fail once the deadline passes. After the deadline, remaining users are still iterated; their fetch fails immediately and a failure is recorded.
- Retries: on 429, wait `Retry-After` seconds (1s if missing or unparsable) and retry up to 3 times; if `Retry-After` exceeds 60s or retries are exhausted, return an `APIError`. Other non-200 responses below 500 fail immediately. 5xx and network errors are retried up to 2 times with 1s then 3s waits. If the context is done, `ctx.Err()` is returned.
- Login waits up to 5 minutes for the callback; its HTTP server uses a 10s `ReadHeaderTimeout`. The 5-minute run deadline does not apply to login.

### Failure records

When a user's poll fails, `poll failed` is logged at ERROR, the failed count increases, and the user's `poll_failures` is incremented and `last_error` set (truncated to 500 runes). Other users continue. A later successful `SavePlays`, or a re-login, resets both fields. Error text is prefixed by the stage, for example `recently-played: ...` or `save plays: ...`; an expired grant is recorded as `recently-played: invalid_grant: re-run login`.

## Login flow

`spotify-poller login`:

1. Listens on the host:port of `SPOTIFY_REDIRECT_URI` and serves its path, using a random 32-byte hex `state`.
2. Prints instructions and the authorize URL (with `show_dialog=true`). It does not open a browser. It also prints an `ssh -L` tunnel hint for headless servers.
3. Waits up to 5 minutes. A state mismatch or missing code returns 400 and keeps waiting. An `error` parameter returns 403 and aborts with `authorization denied: ...`.
4. Exchanges the code, requires a refresh token, calls `GET /me`, and upserts the user with the granted scopes. Re-login of an existing user refreshes the token, resets failure counters and sets `poll_enabled = TRUE`.
5. Prints `linked "<name>" (<id>) — new user, polling enabled` or `— existing user, token refreshed`.

The redirect URI must match one registered in the Spotify app. The code does not validate that the host is loopback or has a port. There is no PKCE.

## Testing

```sh
go test ./...
```

Store tests are skipped unless `TEST_DATABASE_URL` is set. When it is, each test creates a schema `test_<unixnano>`, sets `search_path`, applies `001_init.up.sql` and `002_poller_rewrite.up.sql` from `migrations/`, and drops the schema afterwards. Other packages (`main`, `login`, `poller`, `spotify`) test without a database.

## Known limitations

- Refresh tokens are stored in plaintext (a comment in `001_init.up.sql` says to encrypt at the application layer; the code does not).
- Only the latest 50 plays are fetched, with no cursor, so gaps can occur if more than 50 plays happen between runs; this is only logged.
- Users are polled sequentially under one 5-minute deadline.
- Only artist images are enriched. Genres stay empty, though `001_init.up.sql` comments suggest otherwise.
- No automatic disabling of broken users and no built-in scheduling.
- Postgres version is not enforced; the SQL needs `gen_random_uuid()` (PG13+).

## Docs vs code

- The design spec says `last_error` for an expired grant is `invalid_grant: re-run login`; the code stores `recently-played: invalid_grant: re-run login`.
- The spec describes `poller` as handling one user per call and `main` as looping; in code `Poller.Run` loops over all users and `main` only wires and dispatches.
- The spec/plan mention a `poll` subcommand; the code accepts no arguments for polling, and `poll` prints usage and exits 1.
- The spec says the 5-minute deadline covers a run; it applies to polling only, not login.
- The spec says token persistence happens after enrichment; the code persists it right after each user's poll.
- `ListPollableUsers` also excludes empty-string refresh tokens and tie-breaks by `spotify_id`, beyond what the spec states.
- `001_init.up.sql` comments about encrypting tokens and about genres and `fetched_at` driving cache refresh do not match the code (see above).
