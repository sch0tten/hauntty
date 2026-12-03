package cli

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// inventory --each: the census of several hosts in ONE call, taken in
// parallel, one combined result. Targets resolve exactly as exec/kernel
// --each resolve them (resolveEachRefs: SID or session name, a host ref is
// refused for the whole call) and each host's census is the same censusFor a
// single -s takes — staged binary on an older daemon, --nest / --via-agent
// composed per host. Built only from each.go's existing helpers, so the
// fan-out code there stays the one place transport behaviour lives.

func (o *inventoryOptions) runInventoryEach(refs []string) (*census.Fleet, error) {
	all, st, stErr := liveSessionsAndRecord()
	targets, err := resolveEachRefs(refs, all, st, stErr)
	if err != nil {
		return nil, err
	}
	fleet := &census.Fleet{TakenAt: time.Now().UTC().Format(time.RFC3339), Machines: []*protocol.InventoryInfo{}, RootOf: map[string]string{}}

	// One census per machine: a second session on a machine already asked
	// (same daemon socket, or same machine-id AND hostname — sameMachine) is
	// reported as covered, never censused twice into duplicate lines.
	var run []eachTarget
	coveredBy := map[string]string{} // a session's ref → the ref whose census covers it
	for _, t := range targets {
		if t.Err != nil {
			fleet.Errors = append(fleet.Errors, census.FleetError{Target: t.Ref, ErrorCode: t.Err.ErrorCode, Error: t.Err.Error, Hint: t.Err.Hint})
			fleet.RootOf[t.Ref] = t.Ref
			continue
		}
		covered := false
		for _, k := range run {
			if sameMachine(k, t) {
				fleet.Covered = append(fleet.Covered, census.Coverage{Hypervisor: targetHost(t.Info, t.Ref), Session: sessionRef(t), CoveredBy: sessionRef(k)})
				covered = true
				coveredBy[t.Ref] = k.Ref
				break
			}
		}
		if !covered {
			run = append(run, t)
		}
	}

	invs := make([]*protocol.InventoryInfo, len(run))
	errs := make([]*census.FleetError, len(run))
	var wg sync.WaitGroup
	for i, t := range run {
		wg.Add(1)
		go func(i int, t eachTarget) {
			defer wg.Done()
			inv, err := o.censusOfTarget(t)
			if err != nil {
				e := &census.FleetError{Target: targetHost(t.Info, t.Ref), ErrorCode: "census_failed", Error: err.Error()}
				if ce, ok := asCodedError(err); ok {
					e.ErrorCode, e.Hint = ce.Code, ce.Hint
				}
				errs[i] = e
				return
			}
			invs[i] = inv
		}(i, t)
	}
	wg.Wait()
	for i := range run {
		if errs[i] != nil {
			fleet.Errors = append(fleet.Errors, *errs[i])
			fleet.RootOf[run[i].Ref] = errs[i].Target
			continue
		}
		fleet.Machines = append(fleet.Machines, invs[i])
		fleet.RootOf[run[i].Ref] = census.HostPath(invs[i], "")
	}
	for ref, by := range coveredBy {
		fleet.RootOf[ref] = fleet.RootOf[by]
	}
	sort.SliceStable(fleet.Machines, func(i, j int) bool {
		return census.HostPath(fleet.Machines[i], "") < census.HostPath(fleet.Machines[j], "")
	})
	fleet.Summary = census.SummarizeFleet(fleet, len(targets))
	return fleet, nil
}

// censusOfTarget takes one resolved session's census, as -s would. The census
// is read-only, so a transient transport failure (transientTransport) is retried — but only
// where it happens, once: the staged run inside runStaged, the daemon's own
// census op inside censusFor (daemonCensus). Wrapping the whole census again
// here would nest those (3×3 tries, each with the full -t).
func (o *inventoryOptions) censusOfTarget(t eachTarget) (*protocol.InventoryInfo, error) {
	inv, err := o.censusOnce(t)
	if err != nil {
		if errors.Is(err, errDial) {
			return nil, &codedError{Code: "session_unreachable", Msg: fmt.Sprintf("session %s: daemon went away: %v", sessionRef(t), err), Hint: connectHint(sessionRef(t))}
		}
		return nil, err
	}
	return inv, nil
}

var errDial = errors.New("dial")

func (o *inventoryOptions) censusOnce(t eachTarget) (*protocol.InventoryInfo, error) {
	// Only the dial is retried here: nothing has been asked yet.
	conn, _, err := withRetry(retryIdempotent, nil, func() (net.Conn, error) {
		return protocol.DialDaemonTimeout(t.Sock, 2*time.Second)
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errDial, err)
	}
	defer conn.Close()
	via := "name"
	if t.Info.SID == t.Ref {
		via = "sid"
	}
	// resolveEachRefs matched the ref against the daemon's own session list,
	// so the session is confirmed as the one the caller named.
	res := resolution{Via: via, Name: t.Info.Name, Sock: t.Sock, Primary: t.Info.Primary, User: t.Info.User}
	inv, err := o.censusFor(conn, t.Info.SID, res)
	if err != nil {
		return nil, err
	}
	o.finishCensus(inv, res.User)
	return inv, nil
}

// finishCensus is what the client adds to a host's census after it comes
// back: the caller's own rootless containers named by owner, and with
// --nest / --via-agent the guests composed in.
func (o *inventoryOptions) finishCensus(inv *protocol.InventoryInfo, user string) {
	census.StampOwnRootless(inv, user)
	if o.nest || o.viaAgent {
		o.nestVMs(inv)
		protocol.BuildVisibility(inv)
	}
}
