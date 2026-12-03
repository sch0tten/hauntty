package census

import "github.com/sch0tten/hauntty/internal/protocol"

// Coverage is one hypervisor's --guests reach.
type Coverage struct {
	Hypervisor string `json:"hypervisor"`
	Domains    int    `json:"domains"`               // libvirt domains, any state (with --vm-match: the matching ones; vms_filtered counts the rest)
	Running    int    `json:"running"`               // running domains (with --vm-match: matching and running)
	Ran        int    `json:"ran"`                   // running guests the command ran in
	Skipped    int    `json:"skipped"`               // running guests it could not run in (see skipped[])
	ListFailed bool   `json:"list_failed,omitempty"` // the guest list itself failed: coverage unknown
	Note       string `json:"note,omitempty"`        // e.g. "no libvirt on this host" (domains 0, not a failure)
	// ListAttempts: tries the guest list took, when a transport failure was
	// retried (omitted when the first try was the only one).
	ListAttempts int `json:"list_attempts,omitempty"`
	// A target found to be the same machine as another (same machine-id AND
	// hostname, through a different daemon) is not swept twice — but it is
	// never dropped silently either: its row names the session (Session) and
	// the session whose sweep covered it (CoveredBy).
	Session   string `json:"session,omitempty"`
	CoveredBy string `json:"covered_by,omitempty"`
	// This hypervisor's scope and fan-out: vms_filtered, guest_parallel,
	// guest_parallel_min, throttled, pressure_guard.
	FanoutInfo
}

// FanoutInfo is how a guest fan-out was scoped and how it ran, as every
// --json result reports it: per hypervisor on a coverage row, and rolled up
// (the worst case) on a summary.
type FanoutInfo struct {
	VMMatch       []string `json:"vm_match,omitempty"`           // the --vm-match globs applied
	VMsFiltered   int      `json:"vms_filtered,omitempty"`       // domains the globs left out
	GuestParallel int      `json:"guest_parallel,omitempty"`     // in-flight limit used
	ParallelMin   int      `json:"guest_parallel_min,omitempty"` // lowest the pressure guard took it to
	ThrottledS    *float64 `json:"throttled,omitempty"`          // seconds spent below the limit; present (0 included) whenever guest_parallel is
	PressureGuard string   `json:"pressure_guard,omitempty"`     // "off: …" when the hypervisor's PSI could not be read
}

// SetFanout records how a hypervisor's guest fan-out ran.
func (i *FanoutInfo) SetFanout(f protocol.GuestFanout) {
	t := f.ThrottledS
	i.GuestParallel, i.ParallelMin, i.ThrottledS, i.PressureGuard = f.Parallel, f.ParallelMin, &t, f.Guard
}

// Fanout is the fan-out it records, nil when no guest fan-out ran.
func (i FanoutInfo) Fanout() *protocol.GuestFanout {
	if i.GuestParallel == 0 {
		return nil
	}
	f := &protocol.GuestFanout{Parallel: i.GuestParallel, ParallelMin: i.ParallelMin, Guard: i.PressureGuard}
	if i.ThrottledS != nil {
		f.ThrottledS = *i.ThrottledS
	}
	return f
}
