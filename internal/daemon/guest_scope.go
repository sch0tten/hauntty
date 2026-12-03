package daemon

import (
	"fmt"
	"math"
	"path"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Guest scope and guest fan-out (ADR-0006).
//
// Two questions every operation over "the guests of this hypervisor" has to
// answer, kept in one place so guest ls, guest deploy, the client sweeps and
// the nested census cannot answer them differently:
//
//   - WHICH guests: --vm-match globs on the libvirt domain name.
//   - HOW MANY AT ONCE: --guest-parallel, bounded by what the hypervisor can
//     take (the pressure guard) and by what one libvirt connection serves.

// ---------------------------------------------------------------- vm-match

// ParseVMMatch reads a --vm-match value: comma-separated globs (path.Match
// syntax) on the libvirt domain name. The result is sorted and deduplicated —
// the canonical form a census echoes and a saved census's reach= records.
// An empty value is no filter (nil).
func ParseVMMatch(s string) ([]string, error) {
	return CleanVMMatch(strings.Split(s, ","))
}

// CleanVMMatch validates and canonicalises a list of globs (the wire form).
func CleanVMMatch(globs []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, g := range globs {
		g = strings.TrimSpace(g)
		if g == "" || seen[g] {
			continue
		}
		for _, r := range g {
			// A glob is echoed into the flat header and into reach=, which
			// are split on spaces; a domain name holds neither.
			if unicode.IsSpace(r) || !unicode.IsPrint(r) {
				return nil, fmt.Errorf("--vm-match %q: a glob holds no whitespace or control characters", g)
			}
		}
		if _, err := path.Match(g, "x"); err != nil {
			return nil, fmt.Errorf("--vm-match %q: not a valid glob (*, ?, [a-z] — path.Match syntax)", g)
		}
		seen[g] = true
		out = append(out, g)
	}
	sort.Strings(out)
	return out, nil
}

// VMMatches says whether a domain name is in scope: no globs = every domain,
// else any glob matching the whole name.
func VMMatches(globs []string, name string) bool {
	if len(globs) == 0 {
		return true
	}
	for _, g := range globs {
		if ok, _ := path.Match(g, name); ok {
			return true
		}
	}
	return false
}

// filterVMs keeps the domains in scope and counts the rest.
func filterVMs(vms []protocol.VMInfo, globs []string) ([]protocol.VMInfo, int) {
	if len(globs) == 0 {
		return vms, 0
	}
	kept := vms[:0:0]
	for _, vm := range vms {
		if VMMatches(globs, vm.Name) {
			kept = append(kept, vm)
		}
	}
	return kept, len(vms) - len(kept)
}

// ---------------------------------------------------------- guest-parallel

// Bounds of --guest-parallel. Each guest in flight costs the hypervisor a
// little CPU for its agent calls and the guest-side work they start, and
// guests whose answers are waited for in parallel overlap their latencies.
// So the default follows the hypervisor's CPU count: below it a census waits
// on guests one after another, and well above it more guests in flight only
// add CPU pressure on a host that also runs those guests. The range keeps a
// small host from running guests one at a time and a large one from being
// loaded with more agent calls than any census needs; an explicit N is held
// to a wider range so an operator can choose otherwise.
const (
	GuestParallelMin      = 1   // explicit N: lowest accepted
	GuestParallelMax      = 128 // explicit N: highest accepted
	GuestParallelAutoMin  = 4   // auto: CPU count clamped to [4, 64]
	GuestParallelAutoMax  = 64
	GuestParallelFallback = 16 // auto, when the hypervisor's CPU count cannot be learned
)

// AutoGuestParallel is `--guest-parallel auto` for a hypervisor with ncpu
// CPUs: ncpu clamped to [4, 64]; an unknown count (<= 0) is the fallback.
func AutoGuestParallel(ncpu int) int {
	switch {
	case ncpu <= 0:
		return GuestParallelFallback
	case ncpu < GuestParallelAutoMin:
		return GuestParallelAutoMin
	case ncpu > GuestParallelAutoMax:
		return GuestParallelAutoMax
	}
	return ncpu
}

// ParseGuestParallel reads a --guest-parallel (or HAUNTTY_GUEST_PARALLEL)
// value: "" or "auto" → 0 (auto), else N in [1, 128]. Anything else is
// refused, never clamped: a typo must not silently become a different load.
func ParseGuestParallel(s string) (int, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || s == "auto" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("--guest-parallel %q: use auto or a number %d–%d", s, GuestParallelMin, GuestParallelMax)
	}
	if n < GuestParallelMin || n > GuestParallelMax {
		return 0, fmt.Errorf("--guest-parallel %d: out of range, use auto or %d–%d", n, GuestParallelMin, GuestParallelMax)
	}
	return n, nil
}

// CheckGuestParallel validates the wire form: 0 (= auto) or N in [1, 128].
func CheckGuestParallel(n int) error {
	if n == 0 {
		return nil
	}
	if n < GuestParallelMin || n > GuestParallelMax {
		return fmt.Errorf("--guest-parallel %d: out of range, use auto or %d–%d", n, GuestParallelMin, GuestParallelMax)
	}
	return nil
}

// localGuestParallel resolves a request's guest_parallel on THIS machine (the
// hypervisor): an explicit N as given, 0 = auto from this machine's CPUs.
func localGuestParallel(n int) int {
	if n >= GuestParallelMin && n <= GuestParallelMax {
		return n
	}
	return AutoGuestParallel(numCPU())
}

// numCPU is runtime.NumCPU, swappable in tests.
var numCPU = runtime.NumCPU

// ----------------------------------------------------------- pressure guard

// Pressure thresholds (PSI `some avg10`, percent): above either, a guest
// fan-out is taking the hypervisor away from its other tenants.
const (
	PressureCPUMax = 25.0
	PressureMemMax = 5.0
	// guardFloor is the lowest in-flight limit the guard throttles to.
	guardFloor = 2
	// PressureInterval is how often a fan-out samples the hypervisor's PSI.
	PressureInterval = time.Second
)

// Pressure is one PSI reading of a hypervisor: cpu and memory `some avg10`.
// Present is false on a machine with no PSI (kernel without CONFIG_PSI,
// darwin) — the guard is then off, and says so.
type Pressure struct {
	CPU, Mem float64
	Present  bool
}

// PressureFunc reads the hypervisor's pressure. An error is a reading that
// could not be taken this time (a lost health round trip): the guard keeps
// its current limit and tries again.
type PressureFunc func() (Pressure, error)

// GuestLimiter bounds the guests in flight on one hypervisor during one call
// and lowers that bound while the hypervisor is under pressure.
//
// It is an adaptive semaphore: Acquire blocks while `cur` guests are in
// flight; Tick (driven once a second by Watch, or by a test) halves cur — to
// no less than 2 — when the reading is above a threshold, and grows it by one
// per quiet tick back to the limit. Guests already in flight are never
// interrupted; a lowered bound takes effect as they finish.
type GuestLimiter struct {
	mu       sync.Mutex
	cond     *sync.Cond
	limit    int // the bound asked for
	cur      int // the bound right now
	min      int // lowest cur ever was
	inflight int
	peak     int // most guests ever in flight (tests)

	throttled time.Duration // time spent with cur < limit
	readings  int           // ticks that carried a PSI reading
	absent    bool          // a tick said this machine has no PSI
	lastErr   string

	stop chan struct{}
	done chan struct{}
}

// NewGuestLimiter makes a limiter for `limit` guests in flight (at least 1).
func NewGuestLimiter(limit int) *GuestLimiter {
	if limit < 1 {
		limit = 1
	}
	l := &GuestLimiter{limit: limit, cur: limit, min: limit}
	l.cond = sync.NewCond(&l.mu)
	return l
}

// Acquire takes one in-flight slot, waiting while the current bound is full.
func (l *GuestLimiter) Acquire() {
	l.mu.Lock()
	for l.inflight >= l.cur {
		l.cond.Wait()
	}
	l.inflight++
	if l.inflight > l.peak {
		l.peak = l.inflight
	}
	l.mu.Unlock()
}

// Release returns a slot.
func (l *GuestLimiter) Release() {
	l.mu.Lock()
	l.inflight--
	l.mu.Unlock()
	l.cond.Broadcast()
}

// SetLimit lowers the bound asked for (a connection pool that could not be
// opened as wide as asked). It never raises it.
func (l *GuestLimiter) SetLimit(n int) {
	if n < 1 {
		n = 1
	}
	l.mu.Lock()
	if n < l.limit {
		l.limit = n
		if l.cur > n {
			l.cur = n
		}
		if l.min > n {
			l.min = n
		}
	}
	l.mu.Unlock()
}

// Limit is the bound asked for.
func (l *GuestLimiter) Limit() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

// Tick applies one pressure reading taken dt after the previous one. It is
// the whole guard, separate from the clock so it can be driven by a test.
func (l *GuestLimiter) Tick(p Pressure, err error, dt time.Duration) {
	l.mu.Lock()
	switch {
	case err != nil:
		l.lastErr = firstLine(err.Error())
	case !p.Present:
		l.absent = true
	default:
		l.readings++
		l.absent = false
		if p.CPU > PressureCPUMax || p.Mem > PressureMemMax {
			floor := guardFloor
			if l.limit < floor {
				floor = l.limit
			}
			if next := l.cur / 2; next < floor {
				l.cur = floor
			} else {
				l.cur = next
			}
			if l.cur < l.min {
				l.min = l.cur
			}
		} else if l.cur < l.limit {
			l.cur++
		}
	}
	if l.cur < l.limit {
		l.throttled += dt
	}
	l.mu.Unlock()
	l.cond.Broadcast()
}

// Watch samples pressure now and then every interval until Stop. The first
// sample is taken before Watch returns, so a fan-out never starts blind on a
// hypervisor that is already under pressure.
func (l *GuestLimiter) Watch(sample PressureFunc, interval time.Duration) {
	if sample == nil || l.stop != nil {
		return
	}
	if interval <= 0 {
		interval = PressureInterval
	}
	p, err := sample()
	l.Tick(p, err, 0)
	l.stop, l.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(l.done)
		last := time.Now()
		t := time.NewTimer(interval)
		defer t.Stop()
		for {
			select {
			case <-l.stop:
				return
			case <-t.C:
			}
			// A slow reading (a health round trip over a loaded link) is not
			// overlapped: the next one is scheduled after this one returns.
			p, err := sample()
			now := time.Now()
			l.Tick(p, err, now.Sub(last))
			last = now
			t.Reset(interval)
		}
	}()
}

// Stop ends Watch (idempotent).
func (l *GuestLimiter) Stop() {
	if l.stop == nil {
		return
	}
	close(l.stop)
	<-l.done
	l.stop = nil
}

// Stats reports how the fan-out ran.
func (l *GuestLimiter) Stats() protocol.GuestFanout {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := protocol.GuestFanout{
		Parallel:    l.limit,
		ParallelMin: l.min,
		ThrottledS:  math.Round(l.throttled.Seconds()*10) / 10,
	}
	switch {
	case l.readings > 0:
	case l.absent:
		f.Guard = "off: this hypervisor exposes no PSI (/proc/pressure)"
	case l.lastErr != "":
		f.Guard = "off: pressure could not be read — " + l.lastErr
	default:
		f.Guard = "off: no pressure reading was taken"
	}
	return f
}

// ---------------------------------------------------------- connection pool

// libvirtConnRequests is how many requests libvirtd serves at once on ONE
// client connection (max_client_requests, default 5). More guests in flight
// than that on a single connection only queue inside libvirtd, so a fan-out
// of N opens ceil(N/5) connections and puts at most 5 guests on each.
const libvirtConnRequests = 5

// connOpener opens one more libvirt connection like the first.
type connOpener func() (*virtConn, error)

// virtPool is the connections one guest fan-out spreads over.
type virtPool struct {
	mu    sync.Mutex
	cond  *sync.Cond
	conns []*virtConn
	busy  []int // guests in flight per connection
	owned []bool
	note  string // why the pool is narrower than asked
}

// newVirtPool builds a pool for `want` guests in flight around an already
// open connection: ceil(want/5) connections in all. A connection that cannot
// be opened narrows the pool (see capacity and note) instead of failing the
// fan-out — the first connection alone still serves 5.
func newVirtPool(first *virtConn, want int, open connOpener) *virtPool {
	p := &virtPool{conns: []*virtConn{first}, busy: []int{0}, owned: []bool{false}}
	p.cond = sync.NewCond(&p.mu)
	need := poolSize(want)
	for len(p.conns) < need && open != nil {
		c, err := open()
		if err != nil {
			p.note = fmt.Sprintf("only %d of %d libvirt connections could be opened (%s)", len(p.conns), need, firstLine(err.Error()))
			break
		}
		p.conns = append(p.conns, c)
		p.busy = append(p.busy, 0)
		p.owned = append(p.owned, true)
	}
	return p
}

// poolSize is ceil(want/5), at least 1.
func poolSize(want int) int {
	if want < 1 {
		return 1
	}
	return (want + libvirtConnRequests - 1) / libvirtConnRequests
}

// capacity is how many guests the pool carries at once.
func (p *virtPool) capacity() int { return len(p.conns) * libvirtConnRequests }

// acquire returns the least-loaded connection, waiting while every one
// already carries 5 guests.
func (p *virtPool) acquire() (*virtConn, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		best := -1
		for i, n := range p.busy {
			if n < libvirtConnRequests && (best < 0 || n < p.busy[best]) {
				best = i
			}
		}
		if best >= 0 {
			p.busy[best]++
			return p.conns[best], best
		}
		p.cond.Wait()
	}
}

func (p *virtPool) release(i int) {
	p.mu.Lock()
	p.busy[i]--
	p.mu.Unlock()
	p.cond.Signal()
}

// close closes the connections the pool opened (never the caller's first).
func (p *virtPool) close() {
	for i, c := range p.conns {
		if p.owned[i] {
			c.close()
		}
	}
}

// ----------------------------------------------------------------- fan-out

// guestFan is one call's guest fan-out on this hypervisor: the limiter (and
// its pressure guard), shared by every phase of the call — a census probes
// the agents and then nests, under one bound and one set of numbers.
type guestFan struct {
	lim   *GuestLimiter
	notes []string
}

// localPressure reads this machine's PSI; swappable in tests.
var localPressure PressureFunc = readLocalPressure

// newGuestFan starts a fan-out bounded at guest_parallel `asked` (0 = auto),
// with the pressure guard watching this machine.
func newGuestFan(asked int) *guestFan {
	f := &guestFan{lim: NewGuestLimiter(localGuestParallel(asked))}
	f.lim.Watch(localPressure, PressureInterval)
	return f
}

// stop ends the guard and returns how the fan-out ran.
func (f *guestFan) stop() protocol.GuestFanout {
	f.lim.Stop()
	return f.lim.Stats()
}

// run calls fn(i, conn) for every index in idx, at most the limiter's bound
// in flight and at most 5 per libvirt connection. It returns when all are
// done. first is the caller's open connection; the pool around it is sized
// for min(bound, len(idx)) and closed before returning.
func (f *guestFan) run(first *virtConn, idx []int, fn func(i int, c *virtConn)) {
	if len(idx) == 0 {
		return
	}
	want := f.lim.Limit()
	if len(idx) < want {
		want = len(idx)
	}
	pool := newVirtPool(first, want, first.again)
	defer pool.close()
	if pool.note != "" {
		// Fewer connections than asked: the bound really used is what they
		// carry, and the census says so rather than reporting the wish.
		f.notes = append(f.notes, pool.note)
		f.lim.SetLimit(pool.capacity())
	}
	runFan(f.lim, pool, idx, fn)
}

// runFan is the scheduling itself, on a given limiter and pool (testable
// with a fake opener and injected pressure).
func runFan(lim *GuestLimiter, pool *virtPool, idx []int, fn func(i int, c *virtConn)) {
	var wg sync.WaitGroup
	for _, i := range idx {
		lim.Acquire()
		c, slot := pool.acquire()
		wg.Add(1)
		go func(i int, c *virtConn, slot int) {
			defer wg.Done()
			defer lim.Release()
			defer pool.release(slot)
			fn(i, c)
		}(i, c, slot)
	}
	wg.Wait()
}

// applyFanout writes a fan-out's numbers onto a census.
func applyFanout(inv *protocol.InventoryInfo, f protocol.GuestFanout) {
	t := f.ThrottledS
	inv.GuestParallel, inv.ParallelMin, inv.ThrottledS, inv.PressureGuard = f.Parallel, f.ParallelMin, &t, f.Guard
}
