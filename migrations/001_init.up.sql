-- 001_init.up.sql
-- Spotify listening history: initial schema

-- ---------------------------------------------------------------
-- users
-- ---------------------------------------------------------------
-- Internal UUID is the primary key rather than the Spotify ID, so
-- rows never have to change if a user re-links or you add another
-- provider later.

CREATE TABLE users (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    spotify_id        TEXT NOT NULL UNIQUE,
    display_name      TEXT,
    email             TEXT,
    country           TEXT,

    -- OAuth. Encrypt refresh_token at the application layer before
    -- it ever reaches this column; it is a long-lived credential.
    refresh_token     TEXT,
    scopes            TEXT[],

    -- Poller bookkeeping.
    last_polled_at    TIMESTAMPTZ,
    last_played_at    TIMESTAMPTZ,   -- cursor: newest play already stored
    poll_enabled      BOOLEAN NOT NULL DEFAULT TRUE,
    poll_failures     INT NOT NULL DEFAULT 0,

    -- Display preference; store plays in UTC, render in this zone.
    timezone          TEXT NOT NULL DEFAULT 'America/Los_Angeles',

    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The poller asks "who is due?" on every tick.
CREATE INDEX users_due_for_poll_idx
    ON users (last_polled_at NULLS FIRST)
    WHERE poll_enabled;

-- ---------------------------------------------------------------
-- artists
-- ---------------------------------------------------------------
-- Genres live here, not on tracks -- that is Spotify's model, not a
-- choice. fetched_at drives cache refresh so you hit /artists once
-- per artist rather than once per play.

CREATE TABLE artists (
    id          TEXT PRIMARY KEY,          -- Spotify artist ID
    name        TEXT NOT NULL,
    genres      TEXT[] NOT NULL DEFAULT '{}',
    popularity  SMALLINT,
    followers   INT,
    image_url   TEXT,
    fetched_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Supports: WHERE 'shoegaze' = ANY(genres)  /  genres && ARRAY[...]
CREATE INDEX artists_genres_idx ON artists USING GIN (genres);

-- Find stale artist metadata to re-fetch.
CREATE INDEX artists_fetched_at_idx ON artists (fetched_at);

-- ---------------------------------------------------------------
-- albums
-- ---------------------------------------------------------------
-- release_date is TEXT on purpose: Spotify returns "2019", "2019-04",
-- or "2019-04-26" depending on precision. Keep the raw value and the
-- precision flag; derive a real date in a view if you need one.

CREATE TABLE albums (
    id                    TEXT PRIMARY KEY,
    name                  TEXT NOT NULL,
    album_type            TEXT,            -- album | single | compilation
    release_date          TEXT,
    release_date_precision TEXT,           -- year | month | day
    total_tracks          INT,
    image_url             TEXT,
    fetched_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------
-- tracks
-- ---------------------------------------------------------------
-- Deduplicated metadata. A track played 200 times is one row here,
-- and `plays` only carries the foreign key.

CREATE TABLE tracks (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    album_id     TEXT REFERENCES albums(id) ON DELETE SET NULL,
    duration_ms  INT NOT NULL,
    explicit     BOOLEAN,
    popularity   SMALLINT,
    isrc         TEXT,                     -- stable across re-releases
    fetched_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX tracks_album_id_idx ON tracks (album_id);

-- ---------------------------------------------------------------
-- track_artists
-- ---------------------------------------------------------------
-- Many-to-many. `position` preserves credit order: position 0 is the
-- primary artist, which is what most "top artist" stats should count.

CREATE TABLE track_artists (
    track_id   TEXT NOT NULL REFERENCES tracks(id)  ON DELETE CASCADE,
    artist_id  TEXT NOT NULL REFERENCES artists(id) ON DELETE CASCADE,
    position   SMALLINT NOT NULL DEFAULT 0,
    PRIMARY KEY (track_id, artist_id)
);

CREATE INDEX track_artists_artist_id_idx ON track_artists (artist_id);

-- ---------------------------------------------------------------
-- plays
-- ---------------------------------------------------------------
-- The append-only fact table. Never updated, never deleted.
--
-- PK (user_id, played_at) makes dedupe free: the recently-played
-- endpoint returns overlapping windows, so every insert is
--   INSERT ... ON CONFLICT DO NOTHING
-- and replays silently no-op.

CREATE TABLE plays (
    user_id       UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    played_at     TIMESTAMPTZ NOT NULL,          -- always UTC
    track_id      TEXT        NOT NULL REFERENCES tracks(id),

    -- Where it was played from. Null for autoplay / radio.
    context_type  TEXT,                          -- playlist | album | artist
    context_uri   TEXT,

    -- Untouched API item. Cheap now, and it means a field you did not
    -- think to model is still recoverable historically.
    raw           JSONB,

    inserted_at   TIMESTAMPTZ NOT NULL DEFAULT now(),

    PRIMARY KEY (user_id, played_at)
);

-- "Top tracks for this user in a window" -- the core stats access path.
CREATE INDEX plays_user_track_idx ON plays (user_id, track_id);

-- Range scans across all users (global charts, backfill jobs).
CREATE INDEX plays_played_at_idx ON plays (played_at);

CREATE INDEX plays_context_idx ON plays (user_id, context_uri)
    WHERE context_uri IS NOT NULL;

-- ---------------------------------------------------------------
-- updated_at maintenance
-- ---------------------------------------------------------------

CREATE OR REPLACE FUNCTION set_updated_at() RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER users_set_updated_at
    BEFORE UPDATE ON users
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
