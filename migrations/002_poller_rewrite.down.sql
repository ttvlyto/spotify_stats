-- 002_poller_rewrite.down.sql
-- Restores the dropped columns empty; the old zeros were never real data.
ALTER TABLE users   DROP COLUMN last_error;
ALTER TABLE artists ADD  COLUMN popularity SMALLINT,
                    ADD  COLUMN followers  INT;
ALTER TABLE tracks  ADD  COLUMN popularity SMALLINT;
