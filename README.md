# spotify-poller

Collects Spotify listening history for one or more linked users into Postgres. Each run polls every enabled user's recently-played list once, stores new plays, and exits. Scheduling is up to you (cron, a systemd timer, etc.); the repo ships no scheduler or unit file.

## Requirements

- Go 1.26.5 (see `go.mod`)
- PostgreSQL (needs `gen_random_uuid()`, built in since PG13)
- A Spotify app (client ID and secret) whose redirect URI matches `SPOTIFY_REDIRECT_URI`

## Environment variables

| Variable | Required | Default |
|---|---|---|
| `SPOTIFY_ID` | yes | |
| `SPOTIFY_SECRET` | yes | |
| `DATABASE_URL` | yes | |
| `SPOTIFY_REDIRECT_URI` | no | `http://127.0.0.1:8080/callback` |

Both commands require all three required variables and a reachable database.

## Setup

Build:

```sh
go build -o spotify-poller .
```

The program does not apply migrations. Apply them by hand, in order:

```sh
psql "$DATABASE_URL" -f migrations/001_init.up.sql
psql "$DATABASE_URL" -f migrations/002_poller_rewrite.up.sql
```

Link a Spotify account (prints an authorize URL; open it in a browser):

```sh
./spotify-poller login
```

Poll all enabled users once:

```sh
./spotify-poller
```

Exit codes: `0` success, `1` usage/config/database/login error or users could not be listed, `2` the run completed but at least one user failed.

## Tests

```sh
go test ./...
```

Store tests are skipped unless `TEST_DATABASE_URL` is set to a Postgres connection string; they create and drop a throwaway schema.

## More

See [docs/README.md](docs/README.md) for architecture, behavior details and known limitations.
