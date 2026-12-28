package daemon

import (
	"sync"
	"time"
)

// The memory of the resident inventory: what a pass of the poller
// last read of each domain's definition, kept between requests so that a
// census need not ask libvirt for a definition the memory can serve.
//
// It is only the memory. No goroutine lives here, no timer, no libvirt call
// and no clock: the poller that owns a store calls update once per pass with
// the time it observed, and a census calls get. A census never waits on a
// lock it cannot bound, so every method takes the mutex only for as long as it
// touches the map.
//
// The key is always the domain's UUID — the one thing about a domain that
// libvirt names, that no user of the host can rename, that cannot collide
// with another host's domain, and that cannot be written into a path. A name
// is stored and returned, never keyed on: whatever a definition calls itself
// is data here, however long or however odd it is.

// residentEntry is what the resident inventory holds of one domain.
type residentEntry struct {
	read   domainRead
	readAt time.Time
}

// residentStore is the memory of the resident inventory, keyed by domain UUID.
type residentStore struct {
	mu         sync.Mutex
	max        int
	entries    map[string]residentEntry
	notIndexed int
}

// newResidentStore makes an empty store that keeps at most max domains
// (max <= 0 means residentMaxDomains).
func newResidentStore(max int) *residentStore {
	if max <= 0 {
		max = residentMaxDomains
	}
	return &residentStore{max: max, entries: map[string]residentEntry{}}
}

// limit is the bound on entries held. A store not made by newResidentStore
// bounds itself the same way rather than holding nothing (0) or everything.
func (s *residentStore) limit() int {
	if s.max <= 0 {
		return residentMaxDomains
	}
	return s.max
}

// residentCopyStrings copies a device list, so that neither the caller nor the
// store can reach through it into the other. A nil list stays nil: "read, and
// holds no device" is not an empty list, and a census must keep them apart.
func residentCopyStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// get returns the entry of a domain UUID. The entry's pci and mdev slices are
// copies: a caller may not change the store through them.
func (s *residentStore) get(uuid string) (residentEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok := s.entries[uuid]
	if !ok {
		return residentEntry{}, false
	}
	e.read.pci = residentCopyStrings(e.read.pci)
	e.read.mdev = residentCopyStrings(e.read.mdev)
	return e, true
}

// wants says whether a read of this UUID could be stored now: it has an entry,
// or there is room for one. The poller asks it before reading a definition it
// would otherwise throw away.
func (s *residentStore) wants(uuid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.entries[uuid]; ok {
		return true
	}
	return len(s.entries) < s.limit()
}

// update applies one pass of the poller: forgets the domains the host no
// longer defines, stores what this pass read of the domains it does, and
// recount how many of the listed domains the store does not hold.
func (s *residentStore) update(listed []string, reads []domainRead, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.entries == nil {
		s.entries = map[string]residentEntry{}
	}
	set := make(map[string]bool, len(listed))
	for _, u := range listed {
		if u != "" { // "" keys nothing; a read without a UUID is not a domain
			set[u] = true
		}
	}

	// 1. A domain the host no longer defines is forgotten. Its entry would
	//    else be served to a census as if the guest were still there. A
	//    renamed domain keeps its UUID, so it stays this entry with a new
	//    name; a recreated one is a new UUID and starts empty.
	for u := range s.entries {
		if !set[u] {
			delete(s.entries, u)
		}
	}

	// 2. What this pass read, in order. A failed read is never stored: the
	//    devices of the last pass that answered are better than nothing, and
	//    they keep the time they were read, so a census can still see how old
	//    they are. Where they are not held yet, a failure makes no entry —
	//    "not read" and "read, holds none" stay different answers.
	max := s.limit()
	for _, r := range reads {
		if r.unread != "" || r.uuid == "" || !set[r.uuid] {
			continue
		}
		if _, ok := s.entries[r.uuid]; !ok && len(s.entries) >= max {
			continue // past the cap: this domain stays for the census to read
		}
		kept := r
		kept.pci = residentCopyStrings(r.pci)
		kept.mdev = residentCopyStrings(r.mdev)
		s.entries[r.uuid] = residentEntry{read: kept, readAt: at}
	}

	// 3. How many of the domains the host lists this store does not hold:
	//    none while there is room, and past it the ones a census must read
	//    for itself. Duplicates in listed are one domain.
	if len(s.entries) < max {
		s.notIndexed = 0
		return
	}
	missing := 0
	for u := range set {
		if _, ok := s.entries[u]; !ok {
			missing++
		}
	}
	s.notIndexed = missing
}

// stats returns how many domains are held and how many are not indexed.
func (s *residentStore) stats() (held, notIndexed int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.entries), s.notIndexed
}
