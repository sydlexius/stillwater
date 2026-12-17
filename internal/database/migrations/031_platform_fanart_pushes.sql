-- +goose Up
-- Issue #3175: a ledger of the fanart bytes Stillwater itself pushed to a
-- platform item. A later slice uses it as a positive allow-list, so only an
-- image Stillwater wrote can ever be removed from a platform, never one an
-- operator added there.
--
-- Keyed by (connection, platform item, content hash), never by index: platform
-- indexes shift when a slot is deleted, a hash does not.
--
-- There is deliberately NO foreign key to artist_platform_ids. A relink moves an
-- artist to a different platform item, and provenance must not follow it: the
-- new item starts with no rows, so nothing on it is deletable. The rows cascade
-- away with the connection only.
-- +goose StatementBegin
CREATE TABLE platform_fanart_pushes (
    connection_id      TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
    platform_artist_id TEXT NOT NULL,
    content_hash       TEXT NOT NULL,
    first_pushed_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    last_pushed_at     TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    PRIMARY KEY (connection_id, platform_artist_id, content_hash)
);
-- +goose StatementEnd

-- +goose Down
-- Drops only data this migration introduced.
-- +goose StatementBegin
DROP TABLE platform_fanart_pushes;
-- +goose StatementEnd
