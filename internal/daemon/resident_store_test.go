package daemon

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// The memory of the resident inventory, held to its three rules:
// bounded (a domain past the cap is not indexed), never overwritten by a
// failed read, and empty of the domains the host no longer lists.

// residentReadOf is a good read of one domain: its definition was read, it
// runs, and it holds pci.
func residentReadOf(uuid, name string, pci ...string) domainRead {
	return domainRead{uuid: uuid, name: name, state: "running", pci: pci}
}

// wantResidentEntry checks what the store holds of one domain.
func wantResidentEntry(t *testing.T, s *residentStore, uuid, name string, pci []string, readAt time.Time) {
	t.Helper()
	e, ok := s.get(uuid)
	if !ok {
		t.Fatalf("get(%q): no entry, want one", uuid)
	}
	if e.read.uuid != uuid || e.read.name != name || e.read.state != "running" {
		t.Errorf("get(%q) = %+v, want uuid %q, name %q, state running", uuid, e.read, uuid, name)
	}
	if !reflect.DeepEqual(e.read.pci, pci) {
		t.Errorf("get(%q).pci = %q, want %q", uuid, e.read.pci, pci)
	}
	if !e.readAt.Equal(readAt) {
		t.Errorf("get(%q).readAt = %v, want %v", uuid, e.readAt, readAt)
	}
}

func TestResidentStoreEmptyKeepsNothing(t *testing.T) {
	s := newResidentStore(0)
	if e, ok := s.get("u1"); ok {
		t.Errorf("get of an empty store = %+v, want no entry", e)
	}
	if !s.wants("u1") {
		t.Error("an empty store wants a domain, it has room")
	}
	if held, notIndexed := s.stats(); held != 0 || notIndexed != 0 {
		t.Errorf("stats() = %d, %d, want 0, 0", held, notIndexed)
	}
}

// TestResidentStorePasses walks two domains through pass after pass: read,
// failed read, rename, gone.
func TestResidentStorePasses(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	second := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	s := newResidentStore(0)

	// Read of the pass at t0.
	s.update([]string{"u1", "u2"}, []domainRead{
		residentReadOf("u1", "alpha", "0000:00:1f.2"),
		residentReadOf("u2", "beta", "0000:42:00.0"),
	}, t0)
	wantResidentEntry(t, s, "u1", "alpha", []string{"0000:00:1f.2"}, t0)
	wantResidentEntry(t, s, "u2", "beta", []string{"0000:42:00.0"}, t0)
	if held, notIndexed := s.stats(); held != 2 || notIndexed != 0 {
		t.Fatalf("stats() = %d, %d, want 2, 0", held, notIndexed)
	}

	// Rule 2: a failed read of u1 changes nothing at all — not its devices,
	// not the time they were read. u2, unread this pass, stays as it was.
	s.update([]string{"u1", "u2"}, []domainRead{{uuid: "u1", unread: "timeout"}}, second(1))
	wantResidentEntry(t, s, "u1", "alpha", []string{"0000:00:1f.2"}, t0)
	wantResidentEntry(t, s, "u2", "beta", []string{"0000:42:00.0"}, t0)

	// A renamed domain is the same UUID: the same entry, with what this pass
	// read of it.
	s.update([]string{"u1", "u2"}, []domainRead{residentReadOf("u1", "renamed", "0000:41:00.0")}, second(2))
	wantResidentEntry(t, s, "u1", "renamed", []string{"0000:41:00.0"}, second(2))
	wantResidentEntry(t, s, "u2", "beta", []string{"0000:42:00.0"}, t0)

	// Rule 3: u1 is off the host's list, so the store forgets it.
	s.update([]string{"u2"}, nil, second(3))
	if e, ok := s.get("u1"); ok {
		t.Errorf("a domain no longer listed is still held: %+v", e)
	}
	wantResidentEntry(t, s, "u2", "beta", []string{"0000:42:00.0"}, t0)
	if held, notIndexed := s.stats(); held != 1 || notIndexed != 0 {
		t.Errorf("stats() = %d, %d, want 1, 0", held, notIndexed)
	}
}

// TestResidentStoreUpdateSkips is what one pass stores and what it leaves
// alone, from an empty store.
func TestResidentStoreUpdateSkips(t *testing.T) {
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name           string
		max            int
		listed         []string
		reads          []domainRead
		wantHeld       int
		wantNotIndexed int
		held           []string // uuids that must have an entry
		noEntry        []string // uuids that must not
	}{
		{
			name:   "a read of a domain not listed is not stored",
			listed: []string{"u1"},
			reads: []domainRead{
				residentReadOf("u1", "alpha", "0000:41:00.0"),
				residentReadOf("u9", "stray", "0000:42:00.0"),
			},
			wantHeld: 1,
			held:     []string{"u1"},
			noEntry:  []string{"u9"},
		},
		{
			name:   "a failed read makes no entry where none is held",
			listed: []string{"u1"},
			reads: []domainRead{
				{uuid: "u1", name: "alpha", state: "running", unread: "libvirt would not give its definition"},
			},
			wantHeld: 0,
			noEntry:  []string{"u1"},
		},
		{
			name:   "a read without a uuid is not stored",
			listed: []string{"u1", ""},
			reads: []domainRead{
				residentReadOf("", "unnamed", "0000:41:00.0"),
				residentReadOf("u1", "alpha"),
			},
			wantHeld: 1,
			held:     []string{"u1"},
			noEntry:  []string{""},
		},
		{
			name:     "a pass with room left reports nobody unindexed, even one that read less than it listed",
			listed:   []string{"u1", "u2", "u3"},
			reads:    []domainRead{residentReadOf("u1", "alpha"), residentReadOf("u2", "beta")},
			wantHeld: 2,
			held:     []string{"u1", "u2"},
			noEntry:  []string{"u3"},
		},
		{
			name:     "a listed domain twice is one domain",
			max:      1,
			listed:   []string{"u1", "u2", "u2"},
			reads:    []domainRead{residentReadOf("u1", "alpha")},
			wantHeld: 1, wantNotIndexed: 1,
			held:    []string{"u1"},
			noEntry: []string{"u2"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newResidentStore(tc.max)
			s.update(tc.listed, tc.reads, at)
			if held, notIndexed := s.stats(); held != tc.wantHeld || notIndexed != tc.wantNotIndexed {
				t.Errorf("stats() = %d, %d, want %d, %d", held, notIndexed, tc.wantHeld, tc.wantNotIndexed)
			}
			for _, u := range tc.held {
				if _, ok := s.get(u); !ok {
					t.Errorf("no entry for %q, want one", u)
				}
			}
			for _, u := range tc.noEntry {
				if e, ok := s.get(u); ok {
					t.Errorf("entry for %q: %+v, want none", u, e)
				}
			}
		})
	}
}

func TestResidentStoreCapLeavesTheRestUnindexed(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	second := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	s := newResidentStore(2)

	// In order: the first two fit, the third is past the cap and gets no entry.
	s.update([]string{"u1", "u2", "u3"}, []domainRead{
		residentReadOf("u1", "alpha", "0000:41:00.0"),
		residentReadOf("u2", "beta", "0000:42:00.0"),
		residentReadOf("u3", "gamma", "0000:43:00.0"),
	}, t0)
	wantResidentEntry(t, s, "u1", "alpha", []string{"0000:41:00.0"}, t0)
	wantResidentEntry(t, s, "u2", "beta", []string{"0000:42:00.0"}, t0)
	if e, ok := s.get("u3"); ok {
		t.Errorf("a domain past the cap is held: %+v", e)
	}
	if held, notIndexed := s.stats(); held != 2 || notIndexed != 1 {
		t.Fatalf("stats() = %d, %d, want 2, 1", held, notIndexed)
	}
	if s.wants("u3") {
		t.Error("a full store wants a domain it cannot keep")
	}
	if !s.wants("u1") {
		t.Error("a full store must still want what it already holds, or it goes stale")
	}

	// u1 is gone before the reads of the next pass, so u3 takes its place.
	s.update([]string{"u2", "u3"}, []domainRead{residentReadOf("u3", "gamma", "0000:43:00.0")}, second(1))
	wantResidentEntry(t, s, "u3", "gamma", []string{"0000:43:00.0"}, second(1))
	if _, ok := s.get("u1"); ok {
		t.Error("u1 is no longer listed and still held")
	}
	if held, notIndexed := s.stats(); held != 2 || notIndexed != 0 {
		t.Errorf("stats() = %d, %d, want 2, 0", held, notIndexed)
	}
}

func TestResidentStoreDefaultCapIsResidentMaxDomains(t *testing.T) {
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s := newResidentStore(0)
	if got := s.limit(); got != residentMaxDomains {
		t.Fatalf("newResidentStore(0) keeps %d domains, want %d", got, residentMaxDomains)
	}

	var listed []string
	var reads []domainRead
	for i := 0; i < residentMaxDomains; i++ {
		u := fmt.Sprintf("u%d", i)
		listed = append(listed, u)
		reads = append(reads, residentReadOf(u, "dom"+u, "0000:41:00.0"))
	}
	s.update(listed, reads, at)
	if held, notIndexed := s.stats(); held != residentMaxDomains || notIndexed != 0 {
		t.Fatalf("stats() = %d, %d, want %d, 0", held, notIndexed, residentMaxDomains)
	}

	// One domain more than the cap: held stays at it, one is not indexed.
	over := fmt.Sprintf("u%d", residentMaxDomains)
	listed = append(listed, over)
	reads = append(reads, residentReadOf(over, "dom "+over, "0000:42:00.0"))
	s.update(listed, reads, at.Add(time.Minute))
	if held, notIndexed := s.stats(); held != residentMaxDomains || notIndexed != 1 {
		t.Errorf("stats() = %d, %d, want %d, 1", held, notIndexed, residentMaxDomains)
	}
	if _, ok := s.get(over); ok {
		t.Error("the 501st domain is held past the cap")
	}
}

// TestResidentStoreCopiesDeviceSlices: the store and its callers do not share
// a device slice, in either direction.
func TestResidentStoreCopiesDeviceSlices(t *testing.T) {
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s := newResidentStore(0)

	pci := []string{"0000:41:00.0"}
	mdev := []string{"mdev-1"}
	r := residentReadOf("u1", "alpha", pci...)
	r.mdev = mdev
	s.update([]string{"u1"}, []domainRead{r}, at)

	// The caller's own slices, changed after the call, do not reach the store.
	pci[0] = "0000:99:00.0"
	mdev[0] = "changed"
	wantResidentEntry(t, s, "u1", "alpha", []string{"0000:41:00.0"}, at)
	e, ok := s.get("u1")
	if !ok {
		t.Fatalf("get(%q): no entry, want one", "u1")
	}
	if !reflect.DeepEqual(e.read.mdev, []string{"mdev-1"}) {
		t.Errorf("get(%q).mdev = %q, want %q", "u1", e.read.mdev, []string{"mdev-1"})
	}

	// And what get returned is not the store's.
	e.read.pci[0] = "through"
	e.read.mdev[0] = "through"
	wantResidentEntry(t, s, "u1", "alpha", []string{"0000:41:00.0"}, at)
	if again, ok := s.get("u1"); !ok || !reflect.DeepEqual(again.read.mdev, []string{"mdev-1"}) {
		t.Errorf("a second get of %q gave mdev %q, want %q", "u1", again.read.mdev, []string{"mdev-1"})
	}
}

// TestResidentStoreKeepsHostileNamesAsValues: a name is never a key here, so
// however long or oddly written it is, it cannot push anything around — it is
// stored and returned as the data it is.
func TestResidentStoreKeepsHostileNamesAsValues(t *testing.T) {
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	long := strings.Repeat("A", 10000)
	odd := "../../etc/passwd\n\"quoted\"\x00"
	s := newResidentStore(0)

	// Two domains, the same name: two entries, because the key is the UUID.
	s.update([]string{"u1", "u2"}, []domainRead{
		residentReadOf("u1", long, "0000:41:00.0"),
		residentReadOf("u2", long, "0000:42:00.0"),
	}, at)
	if held, notIndexed := s.stats(); held != 2 || notIndexed != 0 {
		t.Fatalf("stats() = %d, %d, want 2, 0", held, notIndexed)
	}
	wantResidentEntry(t, s, "u1", long, []string{"0000:41:00.0"}, at)
	wantResidentEntry(t, s, "u2", long, []string{"0000:42:00.0"}, at)
	if _, ok := s.get(long); ok {
		t.Error("a domain name became a key of the store")
	}

	s.update([]string{"u1"}, []domainRead{residentReadOf("u1", odd)}, at.Add(time.Minute))
	wantResidentEntry(t, s, "u1", odd, nil, at.Add(time.Minute))
}

// TestResidentStoreIsSafeUnderConcurrentUse: a census reads while the poller
// writes. Run under -race.
func TestResidentStoreIsSafeUnderConcurrentUse(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s := newResidentStore(4)
	listed := []string{"u1", "u2", "u3", "u4"}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				s.update(listed, []domainRead{
					residentReadOf("u1", "alpha", "0000:41:00.0"),
					residentReadOf("u2", "beta", "0000:42:00.0"),
				}, t0.Add(time.Duration(i)*time.Second))
				e, ok := s.get("u1")
				if ok && e.read.name != "alpha" {
					t.Errorf("get(u1).name = %q, want %q", e.read.name, "alpha")
				}
				if ok {
					e.read.pci[0] = "written through"
				}
				s.wants("u3")
				held, notIndexed := s.stats()
				if held < 0 || held > 4 || notIndexed < 0 {
					t.Errorf("stats() = %d, %d, want at most 4 held", held, notIndexed)
				}
			}
		}(g)
	}
	wg.Wait()

	if held, notIndexed := s.stats(); held != 2 || notIndexed != 0 {
		t.Errorf("stats() = %d, %d, want 2, 0", held, notIndexed)
	}
	wantResidentEntry(t, s, "u1", "alpha", []string{"0000:41:00.0"}, t0.Add(49*time.Second))
}
