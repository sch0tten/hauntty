package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// hauntty kernel: "which machines have kernel errors, and what are they" as
// ONE call over a fleet. Each machine answers with its own
// `kernel --self --json` — on a host through the caller's session, staged when
// the daemon is older (ADR-0005); in a guest with the guest's hauntty over the
// agent, or, when that binary predates the verb, with the same query in POSIX
// sh + awk (daemon.KernelShellScript). Nothing is restarted, nothing is
// written into a guest.

// kernelDefaultTimeout is the per-machine deadline when -t is not given. It
// must exceed KernelSelf's own worst case — dmesg, the journal count and the
// journal read, each up to kernelCmdTimeout (30 s) and each possibly retried
// once under sudo -n: 6 × 30 s = 180 s — or a slow but healthy machine would
// be cut off and reported unreachable.
const kernelDefaultTimeout = 4 * time.Minute

// sessionRefsOrEnv is the target list a fleet verb acts on: --each, else -s,
// else $HAUNTTY_SID (the same default every -s documents). The refs are still
// resolved by SID or name only — a host in $HAUNTTY_SID is refused like one
// given with -s.
func sessionRefsOrEnv(each, session string) string {
	switch {
	case each != "":
		return each
	case session != "":
		return session
	}
	return strings.TrimSpace(os.Getenv("HAUNTTY_SID"))
}

// kernelSummary is the fleet verdict: with_errors + clean + unreachable =
// machines. A machine whose only lines were written by a process to
// /dev/kmsg is clean (and counted in injected_only).
type kernelSummary struct {
	Machines          int               `json:"machines"`
	WithErrors        int               `json:"with_errors"`
	Clean             int               `json:"clean"`
	Unreachable       int               `json:"unreachable"`
	InjectedOnly      int               `json:"injected_only,omitempty"`
	RingWrapped       int               `json:"ring_wrapped,omitempty"`
	Retried           int               `json:"retried,omitempty"` // machines whose query needed more than one try (attempts > 1)
	AllRunningGuests  *bool             `json:"all_running_guests,omitempty"`
	Coverage          []census.Coverage `json:"coverage,omitempty"`
	census.FanoutInfo                   // --guests: vm_match, vms_filtered, guest_parallel, guest_parallel_min, throttled (rolled up)
}

type kernelFleet struct {
	// Selection: how the machines were chosen, with --on / --on-ask /
	// --guests-only.
	Selection *fanSelection           `json:"selection,omitempty"`
	Machines  []protocol.KernelReport `json:"machines"`
	swept     bool                    // a guest sweep ran (coverage is printed)
	Skipped   []eachSkip              `json:"skipped,omitempty"`
	Summary   kernelSummary           `json:"summary"`
	Warnings  []string                `json:"warnings,omitempty"`
}

// kernelOptions are the flags of `hauntty kernel`.
type kernelOptions struct {
	session  string
	each     string
	guests   bool
	json     bool
	self     bool
	since    string
	priority string
	noSudo   bool
	timeout  time.Duration

	scope   guestScopeFlags
	fan     fanTargetFlags
	connect connectFlags
}

// kernelLong is the help text of `hauntty kernel`.
const kernelLong = `Answer "which machines have kernel errors, and what are they" in one call.

  hauntty kernel --each X-a,X-b --guests              the hosts and every running guest
  hauntty kernel --connect a,b --name X --guests      …connecting first, in the same call
  hauntty kernel --each X-a,X-b --on 'a/vm-{01,02}'   exactly these machines (or --on-ask '<query>')
  --guests-only  leave the hosts out      --dry-run  print the targets and stop
In a census it is one flag and one question: hauntty inventory … --ask 'kerr'

Per machine: the journal's kernel log for this boot (journalctl -k -b,
priority err and worse by default), falling back to dmesg; lines grouped by a
normalized message (PCI addresses, hex, numbers → <pci> <hex> <n>) with count,
worst priority and first/last seen. A wrapped ring buffer (dmesg holds far
less than the journal, or no longer starts at boot) is reported as
ring_wrapped. Lines a process wrote to /dev/kmsg — syslog facility other than
kern — are flagged userspace_injected: they look like kernel messages and are
not.

  hauntty kernel -s X-node02 [--json]
  hauntty kernel --each X-node02,X-node03 --guests --json   # hosts + every running guest
  hauntty kernel --self                                 # this machine, no daemon

Hosts answer through your session (refs are session SIDs or names, never
hosts); when the daemon is older than this client, a client-matching binary is
staged beside it and run there (ADR-0005) — no restart. Guests answer over the
guest agent (root): their own hauntty when it knows this verb, else the same
query in sh + awk.

--json is one object {machines:[{machine, via, source, ring_wrapped, total,
injected, groups:[{pattern,count,priority,facility,userspace_injected,first,
last,sample}]}], summary:{machines, with_errors, clean, unreachable,
all_running_guests}}. with_errors counts machines with at least one line that
is not userspace-injected. A guest's own hauntty runs only if it is this
client's build or root-owned and writable by no one else — never a file any
guest user could have planted.

Exit 1 when a machine was unreachable (or its log unreadable) or, with
--guests, a running guest was skipped; machines with kernel errors are a
finding, not a failure. -s defaults to $HAUNTTY_SID.`

// newKernelCmd is `hauntty kernel`, its flags bound to o.
func newKernelCmd(o *kernelOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "kernel",
		Short: "Kernel errors across machines: grouped, ring-buffer aware, injected lines flagged",
		Long:  kernelLong,
		RunE: func(cmd *cobra.Command, args []string) error {
			prio, err := daemon.ParsePriority(o.priority)
			if err != nil {
				return &codedError{Code: "usage", Msg: err.Error()}
			}
			since, err := daemon.ParseSince(o.since, time.Now())
			if err != nil {
				return &codedError{Code: "usage", Msg: err.Error()}
			}
			selecting := o.fan.selecting()
			if err := o.fan.usage(o.each, o.guests, "kernel"); err != nil {
				return err
			}
			if err := o.scope.needsGuests((o.guests || selecting) && !o.self, "add --guests"); err != nil {
				return err
			}
			if _, err := o.scope.scope(); err != nil {
				return err
			}
			if o.self {
				r := daemon.KernelSelf(prio, since, o.noSudo)
				if o.json {
					printJSON(r)
				} else {
					printKernelText(&kernelFleet{Machines: []protocol.KernelReport{*r}}, false, selecting)
				}
				return nil
			}
			if o.each != "" && o.session != "" {
				return &codedError{Code: "usage", Msg: "--each names every target; it cannot be combined with -s"}
			}
			connectHostsFirst, planned, err := o.connect.plannedSessions(o.each, o.session)
			if err != nil {
				return err
			}
			if planned != "" {
				o.each = planned
				if err := o.connect.connectFirst(connectHostsFirst); err != nil {
					return err
				}
			}
			refs := sessionRefsOrEnv(o.each, o.session)
			if refs == "" {
				return &codedError{Code: "no_session_ref", Msg: "kernel needs -s <session>, --each <sessions>, $HAUNTTY_SID, or --self", Hint: "hauntty list"}
			}
			fleet, err := runKernelFleet(o, splitRefs(refs), prio, since)
			if errors.Is(err, errDryRun) {
				return nil
			}
			if err != nil {
				return err
			}
			if o.json {
				printJSON(fleet)
			} else {
				printKernelText(fleet, fleet.swept, selecting)
			}
			if kernelIncomplete(fleet.Summary) {
				return &ExitError{Code: 1, Silent: true}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session SID or name whose host to ask, not a host ref (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().StringVar(&o.each, "each", "", "Comma-separated session SIDs/names: ask every one's host")
	cmd.Flags().BoolVar(&o.guests, "guests", false, "Also every running guest on those sessions' hypervisors (over the guest agent)")
	cmd.Flags().BoolVar(&o.json, "json", false, "One JSON object for the whole fleet (for agents)")
	cmd.Flags().BoolVar(&o.self, "self", false, "This machine, in this process — no daemon (what a host or guest runs per machine)")
	cmd.Flags().StringVar(&o.since, "since", "boot", "boot, or a window back from now: 30m, 6h, 2d")
	cmd.Flags().StringVar(&o.priority, "priority", "err", "Threshold: emerg|alert|crit|err|warning|notice|info|debug (and more severe)")
	cmd.Flags().BoolVar(&o.noSudo, "no-sudo", false, "Never escalate to read the journal or dmesg")
	cmd.Flags().VarP(newSecondsDuration(&o.timeout, 0), "timeout", "t", "Per-machine deadline (default 4m, above the per-machine query's own worst case); duration or bare seconds")
	o.scope.bind(cmd.Flags())
	o.fan.bind(cmd.Flags(), "ask")
	o.connect.bind(cmd)
	return cmd
}

var kernelCmd = newKernelCmd(&kernelOptions{})

// kernelSelfArgs is the per-machine invocation, as the staged or guest binary
// receives it. --since travels as an absolute instant so every machine
// answers for the same window.
func kernelSelfArgs(prio int, since time.Time, noSudo bool) string {
	a := fmt.Sprintf("kernel --self --json --priority %d", prio)
	if !since.IsZero() {
		a += fmt.Sprintf(" --since %ds", int(time.Since(since).Seconds())+1)
	}
	if noSudo {
		a += " --no-sudo"
	}
	return a
}

// guestKernelScript runs a guest-side hauntty that knows the verb, else the
// sh + awk query. The first line says which: "B <path>" then the JSON.
//
// The guest agent runs this as ROOT, and the candidate paths include /tmp,
// where any guest user can plant a file. So a candidate runs only under the
// guest-binary trust rule (daemon.GuestTrustFuncs): its digest is one of
// digests (this client's own linux builds), or it is root-owned on a path
// only root can write; either way it runs from a root-private, re-digested
// copy. Anything else is skipped — the shell query needs no binary at all.
func guestKernelScript(prio int, since time.Time, digests []string) string {
	args := kernelSelfArgs(prio, since, false)
	return daemon.GuestTrustFuncs(digests) + `HAUNTTY_JSON_PRETTY=0; export HAUNTTY_JSON_PRETTY
for b in ` + daemon.GuestHaunttyCandidates() + `; do
  k=$(__ht_trust "$b") || continue
  o=$(__ht_run "$b" "${k%% *}" "${k#* }" ` + args + ` 2>/dev/null) && [ "$(printf '%s' "$o" | cut -c1)" = "{" ] && { echo "B $b"; printf '%s\n' "$o"; exit 0; }
done
` + daemon.KernelShellScript(prio, since)
}

// clientLinuxDigests are the sha256 of this client's own linux builds — the
// guest binaries a kernel --guests sweep vouches for. A cross binary that is
// missing, or is not this client's build, simply contributes nothing.
func clientLinuxDigests() []string {
	var out []string
	for _, arch := range []string{"amd64", "arm64"} {
		if _, d, err := localBinary("linux", arch); err == nil {
			out = append(out, d)
		}
	}
	return out
}

// parseGuestKernel reads guestKernelScript's output into a report.
func parseGuestKernel(label string, lines []string, prio int, since time.Time) protocol.KernelReport {
	if len(lines) >= 2 && strings.HasPrefix(lines[0], "B ") {
		var r protocol.KernelReport
		if err := json.Unmarshal([]byte(strings.Join(lines[1:], "\n")), &r); err == nil {
			r.Machine, r.Via, r.Binary = label, "guest-binary", strings.TrimPrefix(lines[0], "B ")
			return r
		}
	}
	r, err := daemon.ParseKernelShell(strings.Join(lines, "\n"), prio, since)
	if err != nil {
		return protocol.KernelReport{Machine: label, Via: "guest-shell", Groups: []protocol.KernelGroup{},
			ErrorCode: "kernel_query_failed", Error: err.Error()}
	}
	r.Machine, r.Via = label, "guest-shell"
	return *r
}

// runKernelFleet asks every session's host, and with --guests every running
// guest on those hypervisors, concurrently.
func runKernelFleet(o *kernelOptions, refs []string, prio int, since time.Time) (*kernelFleet, error) {
	all, st, stErr := liveSessionsAndRecord()
	targets, err := resolveEachRefs(refs, all, st, stErr)
	if err != nil {
		return nil, err
	}
	timeout := o.timeout
	if timeout <= 0 {
		timeout = kernelDefaultTimeout
	}
	// Where it asks is decided first: a filtered sweep with zero matches is
	// an error, and --on / --on-ask / --guests-only narrow the machines.
	fp, err := o.fan.planFan(refs, targets, o.guests, o.scope)
	if err != nil {
		return nil, err
	}
	if o.fan.dryRun {
		fp.dryRun("kernel", targets, o.json)
		return nil, errDryRun
	}
	if !o.json {
		fp.announce(targets)
	}
	guests := fp.Guests

	asked := make([]bool, len(targets))
	hosts := make([]protocol.KernelReport, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		switch {
		case t.Err != nil:
			hosts[i], asked[i] = protocol.KernelReport{Machine: t.Ref, Groups: []protocol.KernelGroup{}, ErrorCode: t.Err.ErrorCode, Error: t.Err.Error}, true
			continue
		case !fp.Hosts[i]:
			continue // not a target: the host is left out
		}
		asked[i] = true
		wg.Add(1)
		go func(i int, t eachTarget) {
			defer wg.Done()
			hosts[i] = kernelOnSession(o, t, prio, since, timeout)
		}(i, t)
	}

	fleet := &kernelFleet{swept: guests}
	if fp.Sel != nil {
		fleet.Selection = fp.Sel
	}
	var coverage []census.Coverage
	var guestReports []protocol.KernelReport
	if guests {
		// The guest query only reads: a transport failure re-sends it.
		job := eachJob{Cmd: guestKernelScript(prio, since, clientLinuxDigests()), Timeout: timeout, Idempotent: true}
		res, skipped, cov, warns := runSweep(fp.Plan, targets, job, inlinePolicy{Limit: 1 << 20}, o.scope.scopeOrNone())
		fleet.Skipped, coverage, fleet.Warnings = skipped, cov, warns
		for _, r := range res {
			if r.RC == nil || *r.RC != 0 {
				guestReports = append(guestReports, protocol.KernelReport{Machine: r.Target, Via: "guest-agent",
					Groups:    []protocol.KernelGroup{},
					ErrorCode: orStr(r.ErrorCode, "kernel_query_failed"),
					Error:     orStr(r.Error, firstNonEmpty(strings.Join(r.Stderr, " "), strings.Join(r.Stdout, " "))),
					Attempts:  r.Attempts})
				continue
			}
			rep := parseGuestKernel(r.Target, r.Stdout, prio, since)
			rep.Attempts = r.Attempts
			guestReports = append(guestReports, rep)
		}
	}
	wg.Wait()

	for i := range hosts {
		if asked[i] {
			fleet.Machines = append(fleet.Machines, hosts[i])
		}
	}
	fleet.Machines = append(fleet.Machines, guestReports...)
	if fleet.Selection != nil {
		sel := *fleet.Selection
		sel.Targets = len(fleet.Machines)
		fleet.Selection = &sel
	}
	fleet.Summary = summarizeKernel(fleet.Machines)
	if guests {
		fleet.Summary.Coverage = coverage
		fleet.Summary.FanoutInfo = rollupFanout(coverage, o.scope.scopeOrNone().Globs)
		all := allRunningCovered(coverage)
		fleet.Summary.AllRunningGuests = &all
	}
	return fleet, nil
}

func orStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// kernelOnSession runs the staged `kernel --self` on one session's host.
func kernelOnSession(o *kernelOptions, t eachTarget, prio int, since time.Time, timeout time.Duration) protocol.KernelReport {
	label := targetHost(t.Info, t.Ref)
	out, info, n, err := runStagedAttempts(t.Sock, t.Info.SID, kernelSelfArgs(prio, since, o.noSudo), timeout)
	r := kernelOnSessionReport(label, out, info, err)
	r.Attempts = attemptsField(n)
	return r
}

// kernelOnSessionReport turns one staged run's outcome into the machine's row.
func kernelOnSessionReport(label, out string, info *protocol.StagedInfo, err error) protocol.KernelReport {
	if err != nil {
		r := protocol.KernelReport{Machine: label, Via: "staged-binary", Groups: []protocol.KernelGroup{}, ErrorCode: "kernel_query_failed", Error: err.Error()}
		if ce := (*codedError)(nil); errors.As(err, &ce) {
			r.ErrorCode = ce.Code
		}
		return r
	}
	var r protocol.KernelReport
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		return protocol.KernelReport{Machine: label, Via: "staged-binary", Groups: []protocol.KernelGroup{},
			ErrorCode: "kernel_query_failed", Error: "parse: " + err.Error()}
	}
	r.Machine, r.Via = label, "staged-binary"
	r.Binary = info.Path + " " + shortVersion(info.Version)
	return r
}

// kernelIncomplete is kernel's exit verdict: exit 1 when a machine could not
// be asked, or — with --guests — a running guest was skipped, so "0 with
// errors" is never read off a fleet that was not fully asked.
func kernelIncomplete(s kernelSummary) bool {
	return s.Unreachable > 0 || s.AllRunningGuests != nil && !*s.AllRunningGuests
}

// summarizeKernel counts the fleet verdict.
func summarizeKernel(ms []protocol.KernelReport) kernelSummary {
	s := kernelSummary{Machines: len(ms)}
	for _, m := range ms {
		switch {
		case m.ErrorCode != "":
			s.Unreachable++
		case m.Total-m.Injected > 0:
			s.WithErrors++
		default:
			s.Clean++
			if m.Injected > 0 {
				s.InjectedOnly++
			}
		}
		if m.RingWrapped {
			s.RingWrapped++
		}
		if m.Attempts > 1 {
			s.Retried++
		}
	}
	return s
}

// printKernelText is the human form: one line per machine, its largest
// groups under it, the verdict last. selected: --on or --on-ask chose the
// machines (the coverage verdict then speaks of the selected guests).
func printKernelText(f *kernelFleet, guests, selected bool) {
	printWarningsStderr(f.Warnings)
	sorted := append([]protocol.KernelReport{}, f.Machines...)
	sort.SliceStable(sorted, func(i, j int) bool { return census.GuestLess(sorted[i].Machine, sorted[j].Machine) })
	for _, m := range sorted {
		if m.ErrorCode != "" {
			fmt.Printf("%-24s unreachable  %s: %s%s\n", m.Machine, m.ErrorCode, m.Error, attemptsNote(m.Attempts))
			continue
		}
		ring := "ring ok"
		if m.RingWrapped {
			ring = "ring wrapped"
		} else if m.Ring != nil && !m.Ring.Readable {
			ring = "ring unread"
		}
		fmt.Printf("%-24s %-14s %d line(s) ≤%s in %d group(s)  %s  [%s]%s\n", m.Machine, m.Source, m.Total, m.Priority, len(m.Groups), ring, m.Via, attemptsNote(m.Attempts))
		for i, g := range m.Groups {
			if i == 5 {
				fmt.Printf("   … %d more group(s) (--json lists them)\n", len(m.Groups)-5)
				break
			}
			flag := ""
			if g.UserspaceInjected {
				flag = "  [userspace-injected, facility " + g.Facility + "]"
			}
			fmt.Printf("   %5d× %-7s %s%s\n", g.Count, g.Priority, clipText(g.Sample, 110), flag)
		}
	}
	for _, s := range f.Skipped {
		fmt.Printf("%-24s skipped: %s\n", s.Target, s.Reason)
	}
	s := f.Summary
	fmt.Printf("-- %d machine(s): %d with kernel errors, %d clean, %d unreachable", s.Machines, s.WithErrors, s.Clean, s.Unreachable)
	if s.InjectedOnly > 0 {
		fmt.Printf(" (%d clean but with userspace-injected lines)", s.InjectedOnly)
	}
	if s.RingWrapped > 0 {
		fmt.Printf("; %d ring buffer(s) wrapped", s.RingWrapped)
	}
	if s.Retried > 0 {
		fmt.Printf("; %d retried after a transport failure", s.Retried)
	}
	fmt.Println()
	if guests {
		printCoverageText(s.Coverage, true, selected)
	}
}

func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func init() {
	rootCmd.AddCommand(kernelCmd)
}
