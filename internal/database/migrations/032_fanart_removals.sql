-- +goose Up
-- Issue #3175: a record of the fanart files Stillwater ITSELF deleted from the
-- local library. A later slice removes stale platform backdrops only when the
-- local copy was deliberately deleted here and this record proves it. A file
-- that merely vanished from disk (a dead disk, a hand delete) must never
-- count: the scanner drops the registry rows of missing files after one pass,
-- so only this record, written when Stillwater deleted the bytes, survives.
--
-- Keyed by (artist, content hash), never by slot: a slot index shifts when the
-- survivors are renumbered, a hash does not. size_bytes lets a scan check
-- whether the bytes came back by reading only equal-size local images.
-- Re-removing the same bytes refreshes removed_at and size_bytes. Rows cascade
-- away with the artist.
--
-- The triggers below clear a record when the same bytes return through the
-- artist_images registry: any writer storing a fanart row with a NON-empty
-- content_hash. They do NOT fire for an EMPTY hash (a fresh scan row), and the
-- duplicate evaluation's hash backfill skips rows that already have a hash, so
-- a return through an un-hashed path never clears here. Two other paths cover
-- it: the scan compares local images against the records directly (size
-- first), and the quarantine restore and push repair clear explicitly.
--
-- REMAINING RISK: a record is cleared only when the returned bytes are
-- OBSERVED local. Bytes that come back and are removed again between two scans
-- are never observed, so the record survives. The later slice's delete-time
-- re-check sees only what is local at that moment, so it cannot catch this
-- either. The window is one scan interval.
--
-- WARNING: a future migration that rebuilds or replaces artist_images (DROP
-- TABLE + CREATE, or a rename-based rewrite) silently destroys these triggers,
-- because SQLite drops a table's triggers with it. Such a migration must
-- recreate both triggers below, or records stop being cleared.
-- +goose StatementBegin
CREATE TABLE fanart_removals (
    artist_id    TEXT NOT NULL REFERENCES artists(id) ON DELETE CASCADE,
    content_hash TEXT NOT NULL,
    size_bytes   INTEGER NOT NULL,
    removed_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    PRIMARY KEY (artist_id, content_hash)
);

CREATE TRIGGER fanart_removals_clear_on_fanart_insert
AFTER INSERT ON artist_images
FOR EACH ROW
WHEN NEW.image_type = 'fanart' AND NEW.content_hash != ''
BEGIN
    DELETE FROM fanart_removals
    WHERE artist_id = NEW.artist_id AND content_hash = NEW.content_hash;
END;

-- The UPDATE trigger fires only when one of the columns that can turn a row
-- into (or out of) a hash-bearing fanart row changes. The delete flows
-- themselves rewrite artist_images rows after unlinking (renumber plus flag
-- refresh), but they only ever clear content_hash to '' there, so the WHEN
-- guard keeps a record written moments earlier alive.
CREATE TRIGGER fanart_removals_clear_on_fanart_update
AFTER UPDATE OF content_hash, image_type, artist_id ON artist_images
FOR EACH ROW
WHEN NEW.image_type = 'fanart' AND NEW.content_hash != ''
BEGIN
    DELETE FROM fanart_removals
    WHERE artist_id = NEW.artist_id AND content_hash = NEW.content_hash;
END;
-- +goose StatementEnd

-- +goose Down
-- Drops only what this migration introduced.
-- +goose StatementBegin
DROP TRIGGER fanart_removals_clear_on_fanart_update;
DROP TRIGGER fanart_removals_clear_on_fanart_insert;
DROP TABLE fanart_removals;
-- +goose StatementEnd
