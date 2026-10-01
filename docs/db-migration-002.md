# DB migration 002: runbook

This migration goes with the poller rewrite (raw-HTTP client, multi-user, `login` command).
**The schema change and the new binary have to be deployed together.** See [Why the order matters](#why-the-order-matters).

## What changes

| Change | Why |
|---|---|
| Drop `tracks.popularity` | The Spotify API no longer returns it to this app (verified by probe, 2026-09-30). The existing values are all `0`: the old code wrote the Go default value, not real data. |
| Drop `artists.popularity`, `artists.followers` | No longer returned by `/artists/{id}`. Always NULL today. |
| Add `users.last_error TEXT` | The poller records the latest failure message per user, so a broken user can be diagnosed with one `SELECT`. |
| Keep `artists.genres` | Empty for now. Reserved for a future genre lookup (e.g. MusicBrainz by ISRC). |

No data you care about is lost: plays, tracks, albums, artists and users are untouched apart from the columns above.

### `migrations/002_poller_rewrite.up.sql`

```sql
ALTER TABLE tracks  DROP COLUMN popularity;
ALTER TABLE artists DROP COLUMN popularity,
                    DROP COLUMN followers;
ALTER TABLE users   ADD  COLUMN last_error TEXT;
```

### `migrations/002_poller_rewrite.down.sql`

```sql
ALTER TABLE users   DROP COLUMN last_error;
ALTER TABLE artists ADD  COLUMN popularity SMALLINT,
                    ADD  COLUMN followers  INT;
ALTER TABLE tracks  ADD  COLUMN popularity SMALLINT;
```

The down migration restores the columns **empty**. The old zero values are not restored, which is fine because they weren't real data.

## Why the order matters

- The **old** binary inserts into `tracks.popularity`. If 002 runs while the old binary is still scheduled, its next run fails.
- The **new** binary writes `users.last_error`. If it runs before 002, it fails.

So: stop the timer → migrate → install new binary → start the timer. Polling every 30 minutes means you have plenty of time. A pause of an hour or two loses nothing, because Spotify keeps your last 50 plays.

---

## Part 1: Dev database (do this first)

Run on `music-db`. Commands assume the `postgres` superuser and that the app role is `spotify`. Adjust if yours differ.

### 1. Create it

```sh
sudo -u postgres createdb -O spotify spotify_history_dev
```

### 2. Seed it from prod (optional, but useful for testing stats queries)

```sh
pg_dump -Fc -d spotify_history -f ~/prod-snapshot.dump
pg_restore --no-owner --role=spotify -d spotify_history_dev ~/prod-snapshot.dump
```

> ⚠️ The dump contains everyone's refresh tokens. Keep it out of git and delete it when you're done (`rm ~/prod-snapshot.dump`).

If you'd rather start empty, skip the restore and apply `001` instead:

```sh
psql -d spotify_history_dev -v ON_ERROR_STOP=1 -1 -f migrations/001_init.up.sql
```

### 3. Detach dev from prod tokens

A dev poller using a copied refresh token could have Spotify rotate it, and the new token would only be saved in dev. Clear the tokens in dev and log in fresh against dev instead:

```sh
psql -d spotify_history_dev -c "UPDATE users SET refresh_token = NULL;"
DATABASE_URL=postgres://spotify:...@music-db:5432/spotify_history_dev?sslmode=disable \
  ./spotify-poller login
```

### 4. Apply 002 to dev

```sh
psql -d spotify_history_dev -v ON_ERROR_STOP=1 -1 -f migrations/002_poller_rewrite.up.sql
```

`-1` runs the file in a single transaction. `ON_ERROR_STOP=1` aborts on the first error, so a failure leaves the schema unchanged.

### 5. Test it

```sh
DATABASE_URL=...spotify_history_dev... ./spotify-poller
```

Then check with the queries in [Verification](#verification). Also try the down migration and then the up migration again, to confirm both work:

```sh
psql -d spotify_history_dev -v ON_ERROR_STOP=1 -1 -f migrations/002_poller_rewrite.down.sql
psql -d spotify_history_dev -v ON_ERROR_STOP=1 -1 -f migrations/002_poller_rewrite.up.sql
```

---

## Part 2: Prod

### 1. Stop polling

```sh
sudo systemctl stop spotify-poller.timer
systemctl status spotify-poller.service   # make sure no run is in progress
```

### 2. Back up

```sh
pg_dump -Fc -d spotify_history -f ~/spotify_history-pre-002-$(date +%F).dump
```

Keep this until the new poller has run cleanly for a few days. Like any dump, it contains refresh tokens.

### 3. Record counts (for comparison afterwards)

```sh
psql -d spotify_history -c "
  SELECT (SELECT count(*) FROM plays)   AS plays,
         (SELECT count(*) FROM tracks)  AS tracks,
         (SELECT count(*) FROM artists) AS artists,
         (SELECT count(*) FROM users)   AS users;"
```

### 4. Migrate

```sh
psql -d spotify_history -v ON_ERROR_STOP=1 -1 -f migrations/002_poller_rewrite.up.sql
```

### 5. Install the new binary

```sh
sudo cp /opt/spotify-poller/spotify-poller /opt/spotify-poller/spotify-poller.old   # for rollback
sudo install -m 0755 spotify-poller /opt/spotify-poller/spotify-poller
```

`/etc/spotify-poller.env` and the unit file stay as they are.

### 6. Do one run manually and check it

```sh
sudo systemctl start spotify-poller.service
journalctl -u spotify-poller.service -n 20 --no-pager
```

You should see one `msg=polled` line per user and no `level=ERROR`. Run the [Verification](#verification) queries.

### 7. Resume polling

```sh
sudo systemctl start spotify-poller.timer
systemctl list-timers spotify-poller.timer
```

---

## Verification

```sql
-- Schema: these should return 0 rows
SELECT column_name FROM information_schema.columns
 WHERE (table_name = 'tracks'  AND column_name = 'popularity')
    OR (table_name = 'artists' AND column_name IN ('popularity', 'followers'));

-- Schema: this should return 1 row
SELECT column_name FROM information_schema.columns
 WHERE table_name = 'users' AND column_name = 'last_error';

-- Counts: should match step 3 (plays may be higher after a run)
SELECT (SELECT count(*) FROM plays)   AS plays,
       (SELECT count(*) FROM tracks)  AS tracks,
       (SELECT count(*) FROM artists) AS artists,
       (SELECT count(*) FROM users)   AS users;

-- Per-user poll health
SELECT spotify_id, last_polled_at, last_played_at, poll_failures, last_error
  FROM users ORDER BY spotify_id;
```

### Missing data fills in over time

The new poller fills in album/track fields the old code dropped, and fetches artist images (20 per run). These counts should go down over the following days. Albums and tracks only fill in when one of their tracks is played again, so old one-off plays may stay NULL.

```sql
-- The old poller stored unmapped album fields as '' (not NULL), hence NULLIF.
SELECT count(*) FILTER (WHERE NULLIF(album_type, '')   IS NULL) AS albums_missing_type,
       count(*) FILTER (WHERE NULLIF(release_date, '') IS NULL) AS albums_missing_release,
       count(*) FILTER (WHERE image_url IS NULL)                AS albums_missing_image
  FROM albums;
SELECT count(*) FILTER (WHERE isrc IS NULL) AS tracks_missing_isrc FROM tracks;
-- '' means "checked, Spotify has no image"; only NULL is still pending.
SELECT count(*) FILTER (WHERE image_url IS NULL) AS artists_missing_image FROM artists;
```

`plays.raw` is only filled for plays collected after the rewrite. Older plays stay NULL there, since that data can't be recovered.

---

## Rollback

If the new poller misbehaves:

```sh
sudo systemctl stop spotify-poller.timer
psql -d spotify_history -v ON_ERROR_STOP=1 -1 -f migrations/002_poller_rewrite.down.sql
sudo cp /opt/spotify-poller/spotify-poller.old /opt/spotify-poller/spotify-poller
sudo systemctl start spotify-poller.timer
```

Plays collected by the new poller in the meantime are kept. The old binary can read and write them normally.

If something goes badly wrong, restore the backup from step 2 instead:

```sh
sudo -u postgres dropdb spotify_history
sudo -u postgres createdb -O spotify spotify_history
pg_restore --no-owner --role=spotify -d spotify_history ~/spotify_history-pre-002-YYYY-MM-DD.dump
```

This discards any plays collected since the backup, but most will come back on the next run, as long as they're still in Spotify's last-50 window.
