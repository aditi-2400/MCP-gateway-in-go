package pinning

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
)

// timeLayout matches the audit log's: UTC, nine fractional digits, so
// stored times all have the same width and sort as text.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

// busyTimeoutMs is how long a write waits for another connection to the
// file (the audit writer, or the pins CLI) before failing.
const busyTimeoutMs = 5000

// The tables live in the same file as the audit log. They don't touch
// user_version, which the audit log uses for its own schema.
//
// The CHECKs keep each version whole (hash, definition, and time together)
// and make sure every row has at least one version.
const schema = `
CREATE TABLE IF NOT EXISTS pin_upstreams (
	upstream    TEXT PRIMARY KEY,
	trusted_at  TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS tool_pins (
	upstream             TEXT NOT NULL REFERENCES pin_upstreams (upstream),
	tool                 TEXT NOT NULL,
	approved_hash        TEXT,
	approved_definition  TEXT,
	approved_at          TEXT,
	pending_hash         TEXT,
	pending_definition   TEXT,
	pending_since        TEXT,
	PRIMARY KEY (upstream, tool),
	CHECK ((approved_hash IS NULL) = (approved_definition IS NULL)
	   AND (approved_hash IS NULL) = (approved_at IS NULL)),
	CHECK ((pending_hash IS NULL) = (pending_definition IS NULL)
	   AND (pending_hash IS NULL) = (pending_since IS NULL)),
	CHECK (approved_hash IS NOT NULL OR pending_hash IS NOT NULL)
);
`

// SQLiteStore is a Store in a SQLite file.
type SQLiteStore struct {
	db *sql.DB
}

// OpenSQLite opens or creates the pin tables in the database at path,
// normally the same file as the audit log.
func OpenSQLite(ctx context.Context, path string) (*SQLiteStore, error) {
	if path == "" {
		return nil, errors.New("pinning: database path is empty")
	}
	if strings.ContainsAny(path, "?#") || strings.HasPrefix(path, "file:") {
		// The driver reads "?" as the start of options, and "file:" as a URI.
		return nil, fmt.Errorf("pinning: database path %q must be a plain file name", path)
	}
	dsn := fmt.Sprintf("%s?_pragma=busy_timeout(%d)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)", path, busyTimeoutMs)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("pinning: open %s: %w", path, err)
	}
	// Each connection gets the pragmas, but one is plenty: pins change
	// rarely, and a single connection keeps writes in order.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return nil, errors.Join(fmt.Errorf("pinning: %s: create schema: %w", path, err), db.Close())
	}
	return &SQLiteStore{db: db}, nil
}

// Close closes the database.
func (s *SQLiteStore) Close() error {
	return s.db.Close()
}

// Load implements Store.
func (s *SQLiteStore) Load(ctx context.Context, upstream string) (known bool, tools map[string]ToolRecord, err error) {
	// One transaction, so the two reads see the same state.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, nil, fmt.Errorf("pinning: begin: %w", err)
	}
	defer func() { err = errors.Join(err, rollback(tx)) }()

	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pin_upstreams WHERE upstream = ?`, upstream).Scan(&n); err != nil {
		return false, nil, fmt.Errorf("pinning: load %s: %w", upstream, err)
	}
	records, err := queryRecords(ctx, tx, `WHERE upstream = ?`, upstream)
	if err != nil {
		return false, nil, err
	}
	tools = make(map[string]ToolRecord, len(records))
	for _, r := range records {
		tools[r.Tool] = r
	}
	return n > 0, tools, nil
}

// List implements Store.
func (s *SQLiteStore) List(ctx context.Context) ([]ToolRecord, error) {
	return queryRecords(ctx, s.db, ``)
}

// Trust implements Store.
func (s *SQLiteStore) Trust(ctx context.Context, upstream string, pins map[string]Pin, at time.Time) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("pinning: begin: %w", err)
	}
	defer func() { err = errors.Join(err, rollback(tx)) }()

	// The insert decides whether this is the first time, so two gateways
	// sharing the file can't both trust the upstream.
	res, err := tx.ExecContext(ctx,
		`INSERT INTO pin_upstreams (upstream, trusted_at) VALUES (?, ?) ON CONFLICT (upstream) DO NOTHING`,
		upstream, formatTime(at))
	if err != nil {
		return fmt.Errorf("pinning: trust %s: %w", upstream, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("pinning: trust %s: %w", upstream, err)
	} else if n == 0 {
		return fmt.Errorf("%w: %s", ErrUpstreamKnown, upstream)
	}
	for tool, pin := range pins {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tool_pins (upstream, tool, approved_hash, approved_definition, approved_at) VALUES (?, ?, ?, ?, ?)`,
			upstream, tool, pin.Hash, string(pin.Definition), formatTime(at)); err != nil {
			return fmt.Errorf("pinning: trust %s tool %s: %w", upstream, tool, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("pinning: trust %s: commit: %w", upstream, err)
	}
	return nil
}

// Quarantine implements Store.
func (s *SQLiteStore) Quarantine(ctx context.Context, upstream, tool string, pin Pin, at time.Time) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("pinning: begin: %w", err)
	}
	defer func() { err = errors.Join(err, rollback(tx)) }()

	// Checked here to return ErrUnknownUpstream; the foreign key would
	// refuse the row anyway.
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pin_upstreams WHERE upstream = ?`, upstream).Scan(&n); err != nil {
		return fmt.Errorf("pinning: quarantine %s: %w", upstream, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrUnknownUpstream, upstream)
	}
	// The WHERE skips the update when this version is already pending, so
	// pending_since stays the time it was first seen.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO tool_pins (upstream, tool, pending_hash, pending_definition, pending_since) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (upstream, tool) DO UPDATE SET
	pending_hash = excluded.pending_hash,
	pending_definition = excluded.pending_definition,
	pending_since = excluded.pending_since
WHERE tool_pins.pending_hash IS NOT excluded.pending_hash`,
		upstream, tool, pin.Hash, string(pin.Definition), formatTime(at)); err != nil {
		return fmt.Errorf("pinning: quarantine %s tool %s: %w", upstream, tool, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("pinning: quarantine %s tool %s: commit: %w", upstream, tool, err)
	}
	return nil
}

// Approve implements Store.
func (s *SQLiteStore) Approve(ctx context.Context, upstream, tool, hash string, at time.Time) error {
	// Matching on pending_hash in the same statement means a version that
	// arrived after the person looked is never approved by mistake.
	res, err := s.db.ExecContext(ctx, `
UPDATE tool_pins SET
	approved_hash = pending_hash,
	approved_definition = pending_definition,
	approved_at = ?,
	pending_hash = NULL,
	pending_definition = NULL,
	pending_since = NULL
WHERE upstream = ? AND tool = ? AND pending_hash = ?`,
		formatTime(at), upstream, tool, hash)
	if err != nil {
		return fmt.Errorf("pinning: approve %s tool %s: %w", upstream, tool, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("pinning: approve %s tool %s: %w", upstream, tool, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrNothingPending, hash)
	}
	return nil
}

// querier is what *sql.DB and *sql.Tx have in common for reads.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryRecords(ctx context.Context, q querier, where string, args ...any) (records []ToolRecord, err error) {
	rows, err := q.QueryContext(ctx, `
SELECT upstream, tool, approved_hash, approved_definition, approved_at, pending_hash, pending_definition, pending_since
FROM tool_pins `+where+` ORDER BY upstream, tool`, args...)
	if err != nil {
		return nil, fmt.Errorf("pinning: query: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var r ToolRecord
		var approvedHash, approvedDef, approvedAt, pendingHash, pendingDef, pendingSince sql.NullString
		if err := rows.Scan(&r.Upstream, &r.Tool, &approvedHash, &approvedDef, &approvedAt, &pendingHash, &pendingDef, &pendingSince); err != nil {
			return nil, fmt.Errorf("pinning: scan: %w", err)
		}
		if r.Approved, r.ApprovedAt, err = scanVersion(approvedHash, approvedDef, approvedAt); err != nil {
			return nil, fmt.Errorf("pinning: %s tool %s approved version: %w", r.Upstream, r.Tool, err)
		}
		if r.Pending, r.PendingSince, err = scanVersion(pendingHash, pendingDef, pendingSince); err != nil {
			return nil, fmt.Errorf("pinning: %s tool %s pending version: %w", r.Upstream, r.Tool, err)
		}
		records = append(records, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pinning: query: %w", err)
	}
	return records, nil
}

// scanVersion turns three nullable columns into a Pin and its time. The
// schema's CHECKs keep them all set or all NULL.
func scanVersion(hash, definition, at sql.NullString) (*Pin, time.Time, error) {
	if !hash.Valid {
		return nil, time.Time{}, nil
	}
	t, err := time.Parse(timeLayout, at.String)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("bad time %q: %w", at.String, err)
	}
	return &Pin{Hash: hash.String, Definition: json.RawMessage(definition.String)}, t, nil
}

func formatTime(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

// rollback undoes tx unless it was already committed.
func rollback(tx *sql.Tx) error {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return fmt.Errorf("pinning: rollback: %w", err)
	}
	return nil
}
