package pinning

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/audit"
)

func TestSQLiteSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	s, err := OpenSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	mustTrust(t, s, "fs", readV1)
	v2 := pinOf(t, readV2)
	if err := s.Quarantine(ctx, "fs", "read", v2, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = OpenSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	known, tools := mustLoad(t, s, "fs")
	v1 := pinOf(t, readV1)
	if read := tools["read"]; !known || !samePin(read.Approved, &v1) || !samePin(read.Pending, &v2) {
		t.Errorf("after reopen: known %v, read %+v; want v1 approved, v2 pending", known, read)
	}
}

// The pin tables share the audit log's file. Opening either first must
// work, and pinning must leave the audit schema version alone.
func TestSQLiteSharesFileWithAuditLog(t *testing.T) {
	for _, pinsFirst := range []bool{true, false} {
		name := "audit first"
		if pinsFirst {
			name = "pins first"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "gateway.db")
			var pins *SQLiteStore
			openPins := func() {
				var err error
				if pins, err = OpenSQLite(ctx, path); err != nil {
					t.Fatal(err)
				}
			}
			if pinsFirst {
				openPins()
			}
			auditStore, err := audit.OpenSQLite(ctx, path)
			if err != nil {
				t.Fatalf("audit.OpenSQLite: %v", err)
			}
			if !pinsFirst {
				openPins()
			}

			mustTrust(t, pins, "fs", readV1)
			entry := audit.Entry{
				RequestID: "r1", Time: time.Now(), Agent: "a", Tool: "fs__read", Arguments: []byte(`{}`),
				Decision: audit.Allowed, Status: audit.StatusOK,
			}
			if err := auditStore.Write(ctx, []audit.Entry{entry}); err != nil {
				t.Fatalf("audit write next to pins: %v", err)
			}
			if err := errors.Join(auditStore.Close(), pins.Close()); err != nil {
				t.Fatal(err)
			}

			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var version int
			if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
				t.Fatal(err)
			}
			if version != 1 {
				t.Errorf("user_version = %d, want the audit log's 1", version)
			}
			// And the audit log reopens fine afterwards.
			again, err := audit.OpenSQLite(ctx, path)
			if err != nil {
				t.Fatalf("reopen audit log: %v", err)
			}
			if err := again.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSQLiteRejectsBadPaths(t *testing.T) {
	for _, path := range []string{"", "pins.db?mode=memory", "pins.db#x", "file:pins.db"} {
		if s, err := OpenSQLite(context.Background(), path); err == nil {
			s.Close()
			t.Errorf("OpenSQLite(%q) worked, want an error", path)
		}
	}
}

// The schema itself refuses broken rows, as a backstop for bugs in the
// code that writes them.
func TestSQLiteSchemaRefusesBrokenRows(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite(ctx, filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustTrust(t, s, "fs")

	const at = "2026-12-13T10:00:00.000000000Z"
	cases := []struct {
		name string
		args []any
	}{
		{"upstream never trusted", []any{"db", "read", "h", "{}", at, nil, nil, nil}},
		{"hash without definition", []any{"fs", "read", "h", nil, at, nil, nil, nil}},
		{"approved without time", []any{"fs", "read", "h", "{}", nil, nil, nil, nil}},
		{"pending without time", []any{"fs", "read", nil, nil, nil, "h", "{}", nil}},
		{"no version at all", []any{"fs", "read", nil, nil, nil, nil, nil, nil}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.db.ExecContext(ctx, `INSERT INTO tool_pins (upstream, tool, approved_hash, approved_definition,
				approved_at, pending_hash, pending_definition, pending_since) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, tc.args...)
			if err == nil {
				t.Error("broken row was saved")
			}
		})
	}
}
