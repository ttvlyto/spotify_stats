-- 002_poller_rewrite.up.sql
-- Columns the Spotify API no longer returns to this app (probe, 2026-09-30).
-- tracks.popularity only ever held 0s written by the old code.
ALTER TABLE tracks  DROP COLUMN popularity;
ALTER TABLE artists DROP COLUMN popularity,
                    DROP COLUMN followers;

-- Latest poll failure, so a broken user is diagnosable with one SELECT.
ALTER TABLE users   ADD  COLUMN last_error TEXT;
