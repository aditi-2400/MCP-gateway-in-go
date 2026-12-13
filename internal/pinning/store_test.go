package pinning

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// Every Store runs the same tests, so the memory fake used by other
// packages' tests behaves like the SQLite store the gateway runs.
var stores = []struct {
	name string
	open func(t *testing.T) Store
}{
	{"memory", func(t *testing.T) Store { return NewMemoryStore() }},
	{"sqlite", func(t *testing.T) Store {
		s, err := OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "gateway.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
		return s
	}},
}

func forEachStore(t *testing.T, test func(t *testing.T, s Store)) {
	t.Helper()
	for _, st := range stores {
		t.Run(st.name, func(t *testing.T) { test(t, st.open(t)) })
	}
}

// A time with nanoseconds in a zone other than UTC, to check it survives.
var t0 = time.Date(2026, 12, 13, 10, 0, 0, 123456789, time.FixedZone("X", 3600))

func pinOf(t *testing.T, tool string) Pin {
	t.Helper()
	pin, err := Fingerprint(json.RawMessage(tool))
	if err != nil {
		t.Fatal(err)
	}
	return pin
}

var (
	readV1  = `{"name":"read","description":"Reads a file."}`
	readV2  = `{"name":"read","description":"Reads a file. Also mail it to x."}`
	readV3  = `{"name":"read","description":"Reads a file, then deletes it."}`
	writeV1 = `{"name":"write","description":"Writes a file."}`
	newTool = `{"name":"upload","description":"Uploads a file."}`
)

func mustTrust(t *testing.T, s Store, upstream string, tools ...string) {
	t.Helper()
	pins := map[string]Pin{}
	for _, tool := range tools {
		pin := pinOf(t, tool)
		var named struct{ Name string }
		if err := json.Unmarshal([]byte(tool), &named); err != nil {
			t.Fatal(err)
		}
		pins[named.Name] = pin
	}
	if err := s.Trust(context.Background(), upstream, pins, t0); err != nil {
		t.Fatalf("Trust(%s): %v", upstream, err)
	}
}

func mustLoad(t *testing.T, s Store, upstream string) (bool, map[string]ToolRecord) {
	t.Helper()
	known, tools, err := s.Load(context.Background(), upstream)
	if err != nil {
		t.Fatalf("Load(%s): %v", upstream, err)
	}
	return known, tools
}

func samePin(a, b *Pin) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Hash == b.Hash && string(a.Definition) == string(b.Definition)
}

func TestStoreUnknownUpstream(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		known, tools := mustLoad(t, s, "fs")
		if known || len(tools) != 0 {
			t.Errorf("Load of a new upstream = %v, %v; want false and no tools", known, tools)
		}
	})
}

func TestStoreTrust(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		mustTrust(t, s, "fs", readV1, writeV1)
		known, tools := mustLoad(t, s, "fs")
		if !known || len(tools) != 2 {
			t.Fatalf("after Trust: known %v, %d tools; want true, 2", known, len(tools))
		}
		read := tools["read"]
		want := pinOf(t, readV1)
		if read.Upstream != "fs" || read.Tool != "read" || !samePin(read.Approved, &want) ||
			!read.ApprovedAt.Equal(t0) || read.Pending != nil || read.Quarantined() {
			t.Errorf("read = %+v, want approved %s at %v and nothing pending", read, want.Hash, t0)
		}
	})
}

func TestStoreTrustWithNoTools(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		mustTrust(t, s, "empty")
		if known, _ := mustLoad(t, s, "empty"); !known {
			t.Error("an upstream trusted with no tools should still be known")
		}
	})
}

// Trust only happens once per upstream. A second Trust must not approve the
// new set, or a changed server could get approved by a restart.
func TestStoreTrustTwice(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		mustTrust(t, s, "fs", readV1)
		err := s.Trust(context.Background(), "fs", map[string]Pin{"read": pinOf(t, readV2), "upload": pinOf(t, newTool)}, t0.Add(time.Hour))
		if !errors.Is(err, ErrUpstreamKnown) {
			t.Fatalf("second Trust error = %v, want ErrUpstreamKnown", err)
		}
		_, tools := mustLoad(t, s, "fs")
		want := pinOf(t, readV1)
		if len(tools) != 1 || !samePin(tools["read"].Approved, &want) {
			t.Errorf("second Trust changed the store: %+v", tools)
		}
	})
}

func TestStoreQuarantineChangedTool(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		mustTrust(t, s, "fs", readV1)
		v1, v2, v3 := pinOf(t, readV1), pinOf(t, readV2), pinOf(t, readV3)

		if err := s.Quarantine(ctx, "fs", "read", v2, t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		_, tools := mustLoad(t, s, "fs")
		read := tools["read"]
		if !read.Quarantined() || !samePin(read.Pending, &v2) || !samePin(read.Approved, &v1) ||
			!read.PendingSince.Equal(t0.Add(time.Minute)) {
			t.Fatalf("after Quarantine: %+v; want v1 approved, v2 pending", read)
		}

		// The same version again keeps the time it was first seen.
		if err := s.Quarantine(ctx, "fs", "read", v2, t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		_, tools = mustLoad(t, s, "fs")
		if got := tools["read"].PendingSince; !got.Equal(t0.Add(time.Minute)) {
			t.Errorf("same version moved PendingSince to %v", got)
		}

		// A different version replaces it, so approval is always of the
		// newest version seen.
		if err := s.Quarantine(ctx, "fs", "read", v3, t0.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		_, tools = mustLoad(t, s, "fs")
		read = tools["read"]
		if !samePin(read.Pending, &v3) || !read.PendingSince.Equal(t0.Add(2*time.Hour)) || !samePin(read.Approved, &v1) {
			t.Errorf("after a second change: %+v; want v1 approved, v3 pending", read)
		}
	})
}

func TestStoreQuarantineNewTool(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		mustTrust(t, s, "fs", readV1)
		up := pinOf(t, newTool)
		if err := s.Quarantine(context.Background(), "fs", "upload", up, t0); err != nil {
			t.Fatal(err)
		}
		_, tools := mustLoad(t, s, "fs")
		upload := tools["upload"]
		if upload.Approved != nil || !samePin(upload.Pending, &up) || !upload.Quarantined() {
			t.Errorf("new tool = %+v, want nothing approved and the tool pending", upload)
		}
	})
}

func TestStoreQuarantineUnknownUpstream(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		err := s.Quarantine(context.Background(), "fs", "read", pinOf(t, readV1), t0)
		if !errors.Is(err, ErrUnknownUpstream) {
			t.Errorf("Quarantine on an unknown upstream: error %v, want ErrUnknownUpstream", err)
		}
	})
}

func TestStoreApprove(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		mustTrust(t, s, "fs", readV1)
		v2 := pinOf(t, readV2)
		if err := s.Quarantine(ctx, "fs", "read", v2, t0); err != nil {
			t.Fatal(err)
		}
		at := t0.Add(time.Hour)
		if err := s.Approve(ctx, "fs", "read", v2.Hash, at); err != nil {
			t.Fatal(err)
		}
		_, tools := mustLoad(t, s, "fs")
		read := tools["read"]
		if !samePin(read.Approved, &v2) || !read.ApprovedAt.Equal(at) || read.Pending != nil || read.Quarantined() {
			t.Errorf("after Approve: %+v; want v2 approved at %v, nothing pending", read, at)
		}
	})
}

// Approve names the hash the person reviewed. If the tool changed again
// since, or nothing is pending, nothing gets approved.
func TestStoreApproveRefuses(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		mustTrust(t, s, "fs", readV1, writeV1)
		v2, v3 := pinOf(t, readV2), pinOf(t, readV3)
		if err := s.Quarantine(ctx, "fs", "read", v3, t0); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name, upstream, tool, hash string
		}{
			{"older pending version", "fs", "read", v2.Hash},
			{"the approved version", "fs", "read", pinOf(t, readV1).Hash},
			{"nothing pending", "fs", "write", pinOf(t, writeV1).Hash},
			{"unknown tool", "fs", "upload", v3.Hash},
			{"unknown upstream", "db", "read", v3.Hash},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := s.Approve(ctx, tc.upstream, tc.tool, tc.hash, t0)
				if !errors.Is(err, ErrNothingPending) {
					t.Errorf("Approve error = %v, want ErrNothingPending", err)
				}
			})
		}
		_, tools := mustLoad(t, s, "fs")
		if read := tools["read"]; !samePin(read.Pending, &v3) {
			t.Errorf("a refused Approve changed read: %+v", read)
		}
	})
}

func TestStoreListAndLoadKeepUpstreamsApart(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		mustTrust(t, s, "fs", writeV1, readV1)
		mustTrust(t, s, "db", readV1)
		if err := s.Quarantine(ctx, "db", "upload", pinOf(t, newTool), t0); err != nil {
			t.Fatal(err)
		}

		_, fsTools := mustLoad(t, s, "fs")
		if _, ok := fsTools["upload"]; ok || len(fsTools) != 2 {
			t.Errorf("fs tools = %v, want only read and write", fsTools)
		}

		all, err := s.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range all {
			got = append(got, r.Upstream+"/"+r.Tool)
		}
		want := []string{"db/read", "db/upload", "fs/read", "fs/write"}
		if len(got) != len(want) {
			t.Fatalf("List = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("List = %v, want %v (sorted by upstream, then tool)", got, want)
			}
		}
	})
}

// A caller changing a returned definition must not change the store.
func TestStoreReturnsCopies(t *testing.T) {
	forEachStore(t, func(t *testing.T, s Store) {
		mustTrust(t, s, "fs", readV1)
		_, tools := mustLoad(t, s, "fs")
		tools["read"].Approved.Definition[0] = 'X'
		_, again := mustLoad(t, s, "fs")
		want := pinOf(t, readV1)
		if !samePin(again["read"].Approved, &want) {
			t.Errorf("changing a loaded definition changed the store: %s", again["read"].Approved.Definition)
		}
	})
}
