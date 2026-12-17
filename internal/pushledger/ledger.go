// Package pushledger records which fanart bytes Stillwater itself pushed to a
// platform item (#3175).
//
// The ledger is write-side bookkeeping for a positive allow-list: a platform
// image whose hash is NOT in the ledger was never written by Stillwater (an
// operator added it), so no cleanup may remove it. A missing row is always the
// safe direction, which is why a failed or skipped record never needs to fail a
// push.
//
// Rows are keyed by (connection, server URL, platform artist item, content hash)
// and never store an index, because indexes shift when a slot is deleted.
//
// The server URL scopes provenance to one server. Editing a connection's URL
// keeps its id, and platform item ids can repeat across servers, so a row
// recorded against the old server must not count as proof on the new one. The
// URL is compared EXACTLY as given, never normalized: a URL spelled differently
// loses its proof, which is the safe side. The residual limit: a DIFFERENT
// server later placed at the SAME URL is not detected here, so a consumer must
// check live server identity before deleting anything. The URL is never put in
// an error or log message, since a connection URL can embed credentials.
package pushledger

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"time"
)

// hashPattern is a lowercase hex sha256 digest, the form image.ContentHash
// returns. Rejecting anything else keeps a malformed value out of the table.
var hashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// timeLayout matches the strftime default the table's timestamp columns use.
const timeLayout = "2006-01-02T15:04:05.000Z"

// Ledger reads and writes the platform_fanart_pushes table.
type Ledger struct {
	db *sql.DB
}

// New returns a Ledger backed by db.
func New(db *sql.DB) *Ledger {
	return &Ledger{db: db}
}

// validate rejects an empty connection id, server URL, or platform artist id.
func validate(connectionID, serverURL, platformArtistID string) error {
	if connectionID == "" {
		return fmt.Errorf("connection id is required")
	}
	if serverURL == "" {
		return fmt.Errorf("server url is required")
	}
	if platformArtistID == "" {
		return fmt.Errorf("platform artist id is required")
	}
	return nil
}

// Record notes that the exact bytes with the given sha256 hex digest were pushed
// to the platform item on the server at serverURL (the connection's URL as
// stored, compared exactly). It is an upsert: the first push sets first_pushed_at and
// every later push of the same bytes only moves last_pushed_at forward, so
// recording is idempotent.
func (l *Ledger) Record(ctx context.Context, connectionID, serverURL, platformArtistID, contentHash string) error {
	if err := validate(connectionID, serverURL, platformArtistID); err != nil {
		return fmt.Errorf("recording fanart push: %w", err)
	}
	if !hashPattern.MatchString(contentHash) {
		return fmt.Errorf("recording fanart push: content hash must be 64 lowercase hex characters")
	}
	now := time.Now().UTC().Format(timeLayout)
	// The conflict branch deliberately leaves first_pushed_at untouched.
	_, err := l.db.ExecContext(ctx, `
		INSERT INTO platform_fanart_pushes
			(connection_id, server_url, platform_artist_id, content_hash, first_pushed_at, last_pushed_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (connection_id, server_url, platform_artist_id, content_hash)
		DO UPDATE SET last_pushed_at = excluded.last_pushed_at`,
		connectionID, serverURL, platformArtistID, contentHash, now, now)
	if err != nil {
		return fmt.Errorf("recording fanart push: %w", err)
	}
	return nil
}

// Hashes returns every content hash recorded for the platform item on the server
// at serverURL, sorted. An item with no rows (never pushed to, relinked to a new
// item, or the connection's URL changed) returns an empty slice and no error.
func (l *Ledger) Hashes(ctx context.Context, connectionID, serverURL, platformArtistID string) ([]string, error) {
	if err := validate(connectionID, serverURL, platformArtistID); err != nil {
		return nil, fmt.Errorf("reading fanart push hashes: %w", err)
	}
	rows, err := l.db.QueryContext(ctx, `
		SELECT content_hash FROM platform_fanart_pushes
		WHERE connection_id = ? AND server_url = ? AND platform_artist_id = ?
		ORDER BY content_hash`, connectionID, serverURL, platformArtistID)
	if err != nil {
		return nil, fmt.Errorf("reading fanart push hashes: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	hashes := []string{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, fmt.Errorf("scanning fanart push hash: %w", err)
		}
		hashes = append(hashes, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading fanart push hashes: %w", err)
	}
	return hashes, nil
}
