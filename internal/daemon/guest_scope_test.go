package daemon

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// One call for a fleet of guests you cannot log into (ADR-0006).

// ---------------------------------------------------------------- vm-match

func TestParseVMMatch(t *testing.T) {
	got, err := ParseVMMatch(" web-0? , app-*,,app-* ")
	if err != nil || !reflect.DeepEqual(got, []string{"app-*", "web-0?"}) {
		t.Fatalf("ParseVMMatch = %v, %v (want sorted, deduplicated, blanks dropped)", got, err)
	}
	if got, err := ParseVMMatch(""); err != nil || got != nil {
		t.Errorf("an empty value is no filter: %v, %v", got, err)
	}
	for _, bad := range []string{"app-[", "a b", "x\ty", "[a-"} {
		if _, err := ParseVMMatch(bad); err == nil {
			t.Errorf("ParseVMMatch(%q) must be refused", bad)
		}
	}
}

func TestVMMatches(t *testing.T) {
	globs := []string{"app-*", "web-0?"}
	for name, want := range map[string]bool{
		"app-001": true, "app-": true, "web-01": true,
		"web-010": false, "xapp-001": false, "db01": false, "APP-001": false,
	} {
		if got := VMMatches(globs, name); got != want {
			t.Errorf("VMMatches(%q) = %v, want %v", name, got, want)
		}
	}
	// No globs is every domain — the unfiltered default must stay unfiltered.
	if !VMMatches(nil, "anything") {
		t.Error("no filter must match every domain")
	}
	// A glob matches the WHOLE name, never a substring.
	if VMMatches([]string{"app"}, "app-001") {
		t.Error("a glob without a wildcard must match the whole name only")
	}
}

func TestFilterVMsCountsWhatItLeavesOut(t *testing.T) {
	vms := []protocol.VMInfo{{Name: "app-001"}, {Name: "db01"}, {Name: "app-002"}, {Name: "edge"}}
	kept, left := filterVMs(vms, []string{"app-*"})
	if len(kept) != 2 || left != 2 || kept[0].Name != "app-001" || kept[1].Name != "app-002" {
		t.Fatalf("kept=%v left=%d", kept, left)
	}
	kept, left = filterVMs(vms, []string{"zz-*"})
	if len(kept) != 0 || left != 4 {
		t.Errorf("zero matches: kept=%v left=%d (the count is what the error names)", kept, left)
	}
	if kept, left := filterVMs(vms, nil); len(kept) != 4 || left != 0 {
		t.Errorf("no filter: kept=%d left=%d", len(kept), left)
	}
}

// ---------------------------------------------------------- guest-parallel

func TestAutoGuestParallel(t *testing.T) {
	for ncpu, want := range map[int]int{1: 4, 2: 4, 4: 4, 8: 8, 32: 32, 64: 64, 96: 64, 256: 64, 0: GuestParallelFallback, -3: GuestParallelFallback} {
		if got := AutoGuestParallel(ncpu); got != want {
			t.Errorf("AutoGuestParallel(%d) = %d, want %d", ncpu, got, want)
		}
	}
}

func TestParseGuestParallel(t *testing.T) {
	for in, want := range map[string]int{"": 0, "auto": 0, " AUTO ": 0, "1": 1, "8": 8, "128": 128} {
		if got, err := ParseGuestParallel(in); err != nil || got != want {
			t.Errorf("ParseGuestParallel(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	// Refused, never clamped: a typo must not become a different load.
	for _, bad := range []string{"0", "-1", "129", "1000", "eight", "8x", "1.5"} {
		if _, err := ParseGuestParallel(bad); err == nil {
			t.Errorf("ParseGuestParallel(%q) must be refused", bad)
		}
	}
}

func TestLocalGuestParallelAutoIsThisMachinesCPUs(t *testing.T) {
	saved := numCPU
	t.Cleanup(func() { numCPU = saved })
	numCPU = func() int { return 32 }
	if got := localGuestParallel(0); got != 32 {
		t.Errorf("auto on 32 CPUs = %d", got)
	}
	numCPU = func() int { return 2 }
	if got := localGuestParallel(0); got != 4 {
		t.Errorf("auto on 2 CPUs = %d, want the floor 4", got)
	}
	if got := localGuestParallel(100); got != 100 {
		t.Errorf("an explicit N is used as given: %d", got)
	}
}

// The limiter never lets more than its bound be in flight.
func TestGuestLimiterBoundsInFlight(t *testing.T) {
	lim := NewGuestLimiter(3)
	var cur, peak int32
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		lim.Acquire()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer lim.Release()
			n := atomic.AddInt32(&cur, 1)
			for {
				p := atomic.LoadInt32(&peak)
				if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
					break
				}
			}
			time.Sleep(2 * time.Millisecond)
			atomic.AddInt32(&cur, -1)
		}()
	}
	wg.Wait()
	if peak > 3 || peak < 2 {
		t.Errorf("peak in flight = %d, want <= 3 (and the bound actually used)", peak)
	}
	if st := lim.Stats(); st.Parallel != 3 || st.ParallelMin != 3 || st.ThrottledS != 0 {
		t.Errorf("an unthrottled run: %+v", st)
	}
}

// The pressure guard with injected PSI readings: halve on pressure (floor 2),
// grow by one per quiet tick back to the limit, count the seconds below it.
func TestPressureGuardHalvesAndRecovers(t *testing.T) {
	quiet := Pressure{CPU: 1, Mem: 0, Present: true}
	cpuHot := Pressure{CPU: 37, Mem: 0, Present: true}
	memHot := Pressure{CPU: 0, Mem: 6, Present: true}
	sec := time.Second

	lim := NewGuestLimiter(32)
	cur := func() int { lim.mu.Lock(); defer lim.mu.Unlock(); return lim.cur }

	lim.Tick(quiet, nil, 0)
	if cur() != 32 {
		t.Fatalf("quiet start: cur = %d", cur())
	}
	steps := []struct {
		p    Pressure
		want int
	}{
		{cpuHot, 16}, {cpuHot, 8}, {memHot, 4}, {cpuHot, 2}, {cpuHot, 2}, // halves, floor 2
		{quiet, 3}, {quiet, 4}, {quiet, 5}, // +1 per quiet second
		{Pressure{CPU: 25, Mem: 5, Present: true}, 6}, // AT the thresholds is not above them
		{Pressure{CPU: 25.1, Mem: 0, Present: true}, 3},
	}
	for i, s := range steps {
		lim.Tick(s.p, nil, sec)
		if got := cur(); got != s.want {
			t.Fatalf("step %d (%+v): cur = %d, want %d", i, s.p, got, s.want)
		}
	}
	st := lim.Stats()
	if st.Parallel != 32 || st.ParallelMin != 2 || st.ThrottledS != float64(len(steps)) || st.Guard != "" {
		t.Errorf("stats = %+v, want limit 32, min 2, throttled %ds, guard on", st, len(steps))
	}
	// Back at the limit: no more throttled time accrues.
	for cur() < 32 {
		lim.Tick(quiet, nil, sec)
	}
	before := lim.Stats().ThrottledS
	lim.Tick(quiet, nil, sec)
	if after := lim.Stats().ThrottledS; after != before {
		t.Errorf("throttled grew at the limit: %v → %v", before, after)
	}
}

// A lowered bound really holds new guests back, and a raised one lets them go.
func TestPressureGuardThrottlesAcquire(t *testing.T) {
	lim := NewGuestLimiter(8)
	lim.Tick(Pressure{CPU: 90, Present: true}, nil, time.Second) // 4
	lim.Tick(Pressure{CPU: 90, Present: true}, nil, time.Second) // 2
	lim.Acquire()
	lim.Acquire()
	got := make(chan struct{})
	go func() { lim.Acquire(); close(got) }()
	select {
	case <-got:
		t.Fatal("a third guest started while the guard held the bound at 2")
	case <-time.After(50 * time.Millisecond):
	}
	lim.Tick(Pressure{Present: true}, nil, time.Second) // quiet: 3
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("the bound grew back but the waiting guest never started")
	}
}

func TestPressureGuardFloorNeverAboveTheLimit(t *testing.T) {
	lim := NewGuestLimiter(1)
	lim.Tick(Pressure{CPU: 99, Present: true}, nil, time.Second)
	if st := lim.Stats(); st.ParallelMin != 1 || st.ThrottledS != 0 {
		t.Errorf("--guest-parallel 1 under pressure: %+v (floor 2 must not RAISE a limit of 1)", st)
	}
}

// No PSI: the guard is off, the bound untouched, and the result says so.
func TestPressureGuardOffWithoutPSI(t *testing.T) {
	lim := NewGuestLimiter(16)
	lim.Tick(Pressure{}, nil, 0)
	lim.Tick(Pressure{}, nil, time.Second)
	st := lim.Stats()
	if st.Parallel != 16 || st.ParallelMin != 16 || st.ThrottledS != 0 || !strings.HasPrefix(st.Guard, "off: ") || !strings.Contains(st.Guard, "PSI") {
		t.Errorf("stats without PSI = %+v", st)
	}
	// A reading that could not be TAKEN is not "no PSI", and not pressure.
	lim = NewGuestLimiter(16)
	lim.Tick(Pressure{}, errors.New("EOF"), 0)
	if st := lim.Stats(); st.ParallelMin != 16 || !strings.Contains(st.Guard, "could not be read") {
		t.Errorf("stats after a failed reading = %+v", st)
	}
	lim.Tick(Pressure{CPU: 1, Present: true}, nil, time.Second)
	if st := lim.Stats(); st.Guard != "" {
		t.Errorf("one good reading turns the guard on: %+v", st)
	}
}

// Watch drives Tick from a sampler: the first sample before any guest starts.
func TestGuestLimiterWatchSamplesFirstThenPeriodically(t *testing.T) {
	var n int32
	lim := NewGuestLimiter(8)
	lim.Watch(func() (Pressure, error) {
		atomic.AddInt32(&n, 1)
		return Pressure{CPU: 80, Present: true}, nil
	}, 5*time.Millisecond)
	if atomic.LoadInt32(&n) != 1 {
		t.Fatalf("Watch must take its first sample synchronously, took %d", n)
	}
	if st := lim.Stats(); st.ParallelMin != 4 {
		t.Errorf("a hypervisor already under pressure must start halved: %+v", st)
	}
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&n) < 3 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	lim.Stop()
	lim.Stop() // idempotent
	st := lim.Stats()
	lim.mu.Lock()
	throttled := lim.throttled
	lim.mu.Unlock()
	if atomic.LoadInt32(&n) < 3 || st.ParallelMin != 2 || throttled <= 0 {
		t.Errorf("samples=%d stats=%+v throttled=%v", n, st, throttled)
	}
}

// The connection pool: ceil(N/5) connections, never more than 5 guests on one.
func TestVirtPoolSizeAndPerConnectionBound(t *testing.T) {
	for want, size := range map[int]int{1: 1, 5: 1, 6: 2, 10: 2, 11: 3, 32: 7, 64: 13, 128: 26} {
		if got := poolSize(want); got != size {
			t.Errorf("poolSize(%d) = %d, want %d", want, got, size)
		}
	}
	opened := 0
	open := func() (*virtConn, error) {
		opened++
		return &virtConn{sock: fmt.Sprintf("fake-%d", opened)}, nil
	}
	first := &virtConn{sock: "first"}
	pool := newVirtPool(first, 16, open)
	if len(pool.conns) != 4 || opened != 3 || pool.capacity() != 20 || pool.conns[0] != first {
		t.Fatalf("pool for 16: %d conns, %d opened, capacity %d", len(pool.conns), opened, pool.capacity())
	}

	// 200 guests through a limiter of 16: per connection never above 5, in
	// all never above 16, and every connection carries some of the load.
	lim := NewGuestLimiter(16)
	var mu sync.Mutex
	per := map[string]int{}
	peakPer, total, peakTotal := map[string]int{}, 0, 0
	idx := make([]int, 200)
	for i := range idx {
		idx[i] = i
	}
	done := make([]bool, len(idx))
	runFan(lim, pool, idx, func(i int, c *virtConn) {
		mu.Lock()
		per[c.sock]++
		total++
		if per[c.sock] > peakPer[c.sock] {
			peakPer[c.sock] = per[c.sock]
		}
		if total > peakTotal {
			peakTotal = total
		}
		mu.Unlock()
		time.Sleep(time.Millisecond)
		mu.Lock()
		per[c.sock]--
		total--
		done[i] = true
		mu.Unlock()
	})
	for i, ok := range done {
		if !ok {
			t.Fatalf("guest %d never ran", i)
		}
	}
	if len(peakPer) != 4 {
		t.Errorf("load was not spread over the pool: %v", peakPer)
	}
	for sock, p := range peakPer {
		if p > libvirtConnRequests {
			t.Errorf("connection %s carried %d guests at once (libvirt serves %d per connection)", sock, p, libvirtConnRequests)
		}
	}
	if peakTotal > 16 || peakTotal < 6 {
		t.Errorf("peak in flight = %d, want <= 16 and above one connection's 5", peakTotal)
	}
}

// A pool that cannot open every connection narrows — and says so — instead
// of failing; the caller's own connection is never closed by the pool.
func TestVirtPoolNarrowsWhenConnectionsFail(t *testing.T) {
	calls := 0
	pool := newVirtPool(&virtConn{sock: "first"}, 32, func() (*virtConn, error) {
		calls++
		if calls > 2 {
			return nil, errors.New("too many clients")
		}
		return &virtConn{sock: fmt.Sprint(calls)}, nil
	})
	if len(pool.conns) != 3 || pool.capacity() != 15 || !strings.Contains(pool.note, "only 3 of 7") {
		t.Errorf("conns=%d capacity=%d note=%q", len(pool.conns), pool.capacity(), pool.note)
	}
	if pool.owned[0] || !pool.owned[1] {
		t.Errorf("ownership = %v (the first connection is the caller's)", pool.owned)
	}
	lim := NewGuestLimiter(32)
	lim.SetLimit(pool.capacity())
	if st := lim.Stats(); st.Parallel != 15 || st.ParallelMin != 15 {
		t.Errorf("the reported bound must be what the pool carries: %+v", st)
	}
	pool.close()
}
