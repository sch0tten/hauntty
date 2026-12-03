package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// guestOptions are the flags of the guest verbs. Each of ls, exec, deploy,
// push and pull binds the flags it takes to a value of its own.
type guestOptions struct {
	session string        // -s: the hypervisor's session
	vm      string        // --vm
	json    bool          // --json
	all     bool          // deploy --all
	dest    string        // deploy --dest
	timeout time.Duration // exec -t
	scope   guestScopeFlags
}

// Guest RPCs are chattier than a session op — a deploy moves ~10 MiB in 64 KiB
// chunks, and an agent that has stopped answering costs libvirt's own bounded
// timeout before the daemon can say so. The client must outlast that, or a
// slow guest looks like a client i/o error.
const (
	guestListDeadline = 60 * time.Second
	guestFileDeadline = 180 * time.Second
)

var guestCmd = &cobra.Command{
	Use:     "guest",
	Aliases: []string{"g"},
	Short:   "Reach a libvirt guest through its qemu-guest-agent (no ssh, no credentials)",
	Long: `Reach into a libvirt guest through its qemu-guest-agent — a virtio-serial
device, not a network. No sshd, no guest credentials, no guest routing: the
host's daemon drives the agent through libvirt.

This is a reach, not a session. 'guest exec' is one-shot and runs as root in
the guest; nothing persists between calls and its output is bounded. Sessions
stay ssh-only.

-s names a session on the hypervisor host, exactly as everywhere else; --vm
names the domain to reach. 'ls' and 'pull' only read; 'exec' runs a command
in the guest as root, and 'deploy' and 'push' write files there.`,
}

// guestSend performs one guest op: resolve a session on the hypervisor, send,
// return what the daemon answered. Every verb below is exactly this call — all
// of the libvirt and qemu-guest-agent work happens daemon-side.
func (o *guestOptions) guestSend(req *protocol.Request, deadline time.Duration) (*protocol.Response, error) {
	conn, target, err := resolveSession(o.session)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return guestRequest(conn, target, req, deadline)
}

// guestRequest sends one guest op on an open connection to the hypervisor's
// daemon; target selects the daemon only, never the session's shell. Shared by
// the guest verbs and `exec --each --guests`.
func guestRequest(conn net.Conn, target string, req *protocol.Request, deadline time.Duration) (*protocol.Response, error) {
	conn.SetDeadline(time.Now().Add(deadline))
	req.SID = target
	resp, err := protocol.SendRequest(conn, req)
	if err != nil {
		return nil, err
	}
	if resp.Op == protocol.OpError {
		if strings.Contains(resp.Error, "unknown op") {
			return nil, fmt.Errorf("this daemon predates the guest-agent transport — restart it to upgrade: hauntty connect user@host --upgrade")
		}
		msg := fmt.Sprintf("%s: %s", req.Op, resp.Error)
		if resp.ErrorCode == "" {
			return nil, errors.New(msg)
		}
		// The class the daemon gave the failure travels with it, so that
		// a --json caller branches on error_code (guest_deadline, …).
		return nil, &codedError{Code: resp.ErrorCode, Msg: msg}
	}
	return resp, nil
}

// guestListTrustWarning is guestTrustWarning for the daemon behind ref ("" when
// it has the rule, or cannot be asked — fetchGuests then reports that).
func guestListTrustWarning(ref string) string {
	conn, sid, err := resolveSession(ref)
	if err != nil {
		return ""
	}
	defer conn.Close()
	ver, host := sessionDaemonInfo(conn, sid)
	if host == "" {
		host = ref
	}
	return guestTrustWarning(ver, host)
}

// requireVM keeps "which guest?" one command away from being answered.
func (o *guestOptions) requireVM() error {
	if o.vm != "" {
		return nil
	}
	hint := "hauntty guest ls"
	if o.session != "" {
		hint += " -s " + o.session
	}
	return &codedError{Code: "usage", Msg: "--vm is required — name a libvirt domain, or list them: " + hint}
}

// requireAbsolute refuses a relative guest path. A reach has no working
// directory to resolve one against: the agent would silently interpret it
// relative to qemu-ga's own cwd, which is not anywhere the caller meant.
func requireAbsolute(path string) error {
	if strings.HasPrefix(path, "/") {
		return nil
	}
	return fmt.Errorf("guest path %q must be absolute — a guest reach has no working directory", path)
}

// newGuestListCmd is `hauntty guest ls`, its flags bound to o.
func newGuestListCmd(o *guestOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List a host's libvirt guests and which of them are reachable",
		Long: `List the libvirt domains on a host with each one's qemu-guest-agent
reachability and the RPCs that agent will actually honour — this is how you
find which guests hauntty can reach without ssh. It only reads.

--vm-match 'web-*' lists only the domains whose name matches a glob (zero
matches is an error). mem shows current/max MiB when the balloon holds less
than the maximum (--json: cur_mib beside mem_mib).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// A daemon older than the guest-binary trust rule probes (and runs
			// --version of) guest binaries as root under the old rule while it
			// answers. The array stays the JSON contract, so the warning goes to
			// stderr in both modes.
			if w := guestListTrustWarning(o.session); w != "" {
				printWarningsStderr([]string{w})
			}
			scope, err := o.scope.scope()
			if err != nil {
				return err
			}
			guests, left, fanout, err := o.fetchGuestsScoped(scope)
			if err != nil {
				return err
			}
			if scope.filtered() && len(guests) == 0 {
				return vmNoMatchError(scope.Globs, []string{domainCount(firstNonEmpty(o.session, "this host"), left, "")})
			}
			// The array stays the JSON contract, so how the list was scoped and
			// probed goes to stderr in both modes.
			if scope.filtered() {
				fmt.Fprintf(os.Stderr, "hauntty: --vm-match %s: %d domain(s) listed, %d left out\n", scope.globList(), len(guests), left)
			}
			if n := fanoutNote(fanout); n != "" && (fanout.ThrottledS > 0 || fanout.Guard != "") {
				fmt.Fprintln(os.Stderr, "hauntty: guest fan-out: "+n)
			}
			if o.json {
				// An agent parsing this gets [], never null: "no guests" and "the
				// field is missing" must not look the same.
				printJSON(append([]protocol.GuestInfo{}, guests...))
				return nil
			}
			if len(guests) == 0 {
				fmt.Println("no libvirt domains — this host runs no VMs, or its daemon cannot read the libvirt socket")
				return nil
			}
			for _, g := range guests {
				g := *shownCopy(&g) // the daemon's and the guests' text, escaped
				fmt.Println(guestSpecLine(g))
				fmt.Println("   agent: " + agentState(g))
				if g.Hauntty != nil {
					fmt.Println(guestBinLine(g.Hauntty))
				}
			}
			return nil
		},
	}
	o.bindTarget(cmd, false)
	o.scope.bind(cmd.Flags())
	return cmd
}

// guestBinLine is the listing's line for the hauntty found in a guest. A
// version that could not be read is printed as the reason it was not.
func guestBinLine(b *protocol.GuestBin) string {
	state := "stale — 'hauntty guest deploy' replaces it"
	if b.Current {
		state = "current"
	}
	version := b.Version
	if version == "" && b.VersionNote != "" {
		version = "(" + b.VersionNote + ")"
	}
	return fmt.Sprintf("   hauntty: %s %s (%s)", b.Path, version, state)
}

func guestSpecLine(g protocol.GuestInfo) string {
	line := fmt.Sprintf("%-24s %-9s %s", g.Name, g.State, shortUUID(g.UUID))
	if g.VCPU > 0 {
		line += fmt.Sprintf("  %d vcpu", g.VCPU)
	}
	switch {
	case g.MemMiB > 0 && g.CurMiB > 0 && g.CurMiB != g.MemMiB:
		// The balloon holds less than the maximum: current/max.
		line += fmt.Sprintf("  %d/%d MiB", g.CurMiB, g.MemMiB)
	case g.MemMiB > 0:
		line += fmt.Sprintf("  %d MiB", g.MemMiB)
	}
	if len(g.IPs) > 0 {
		line += "  " + strings.Join(g.IPs, " ")
	}
	return strings.TrimRight(line, " ")
}

// agentState reports reachability for a guest, keeping "the domain is off"
// distinct from "the agent did not answer" — they look identical in the data
// and have nothing in common as problems.
func agentState(g protocol.GuestInfo) string {
	if g.State != "running" {
		return "n/a — domain is " + g.State
	}
	return agentLine(g.Agent)
}

// agentLine answers "can I reach this guest, and if not why" rather than
// printing booleans. The daemon writes Detail in plain language for the
// unreachable case, so it is passed through verbatim.
func agentLine(a *protocol.GuestAgent) string {
	switch {
	case a == nil:
		return "unknown — these domains were read without agent access (see 'hauntty inventory' sources)"
	case !a.Present && a.Detail != "":
		return "unreachable — " + a.Detail
	case !a.Present:
		return "unreachable — no qemu-guest-agent answering"
	}

	desc := "qemu-ga"
	if a.Version != "" {
		desc += " " + a.Version
	}
	switch {
	case !a.Exec && !a.FileIO:
		desc += " answers, but guest-exec and guest-file-* are both disabled in the guest"
	case !a.Exec:
		desc += " answers, but guest-exec is disabled in the guest (RHEL-family images gate it in /etc/sysconfig/qemu-ga) — file-io only"
	case !a.FileIO:
		desc += " · exec (guest-file-* disabled — push/pull/deploy will not work)"
	default:
		desc += " · exec · file-io"
	}
	if a.Hostname != "" {
		desc += " · " + a.Hostname
	}
	if a.Arch != "" {
		desc += " (" + a.Arch + ")"
	}
	return desc
}

// shortUUID keeps identity visible without eating the line. Fleets collide on
// names; the first block is enough to tell two domains apart by eye.
func shortUUID(u string) string {
	if i := strings.Index(u, "-"); i > 0 {
		return u[:i]
	}
	return u
}

// fetchGuests is the census every verb starts from: ls renders it, deploy
// picks targets out of it, and the refusal path lists it.
func (o *guestOptions) fetchGuests() ([]protocol.GuestInfo, error) {
	guests, _, _, err := o.fetchGuestsScoped(guestScope{})
	return guests, err
}

// fetchGuestsScoped is the guest list narrowed to a scope: the guests in it,
// how many domains its globs left out, and how the daemon's probe fan-out
// ran (nil from a daemon that predates the fan-out report). The narrowing is
// done here, whatever the daemon did with the vm_match it was sent.
func (o *guestOptions) fetchGuestsScoped(scope guestScope) ([]protocol.GuestInfo, int, *protocol.GuestFanout, error) {
	resp, err := o.guestSend(&protocol.Request{Op: protocol.OpGuestList,
		VMMatch: scope.Globs, GuestParallel: scope.Parallel}, guestListDeadline)
	if err != nil {
		return nil, 0, nil, err
	}
	guests, left := filterGuests(resp, scope.Globs)
	return guests, left, resp.Fanout, nil
}

// newGuestExecCmd is `hauntty guest exec`, its flags bound to o.
func newGuestExecCmd(o *guestOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "exec <command...>",
		Short: "Run one command inside a guest through its agent (root, stateless)",
		Long: `Run a single command inside a libvirt guest over its qemu-guest-agent — no
sshd, no guest credentials, no guest networking.

The command runs as root in the guest, and nothing persists between calls: no
working directory, no environment, no sequence history, no background pids to
wait on.

` + guestReplyBoundText + `

Exit status: 0 when the command ran, whatever its rc (the rc: line; rc
in --json), as for exec; 1 when it could not be run or its reply was lost.

With --json the result is one JSON object, and so is a failure
(error_code guest_deadline, guest_unpack_bound, guest_reply_too_large,
guest_channel_broken, guest_agent_unavailable, guest_no_bound,
guest_reply_lost, or a session error).`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.json {
				if err := o.guestExec(args); err != nil {
					return emitJSONError(err, "guest_exec_failed")
				}
				return nil
			}
			return o.guestExec(args)
		},
	}
	o.bindTarget(cmd, true)
	cmd.Flags().VarP(newSecondsDuration(&o.timeout, 10*time.Minute), "timeout", "t", "Hard deadline for the command inside the guest: a duration or bare seconds")
	return cmd
}

// guestReplyBoundText says what bounds a guest command's output, from the
// one constant that bounds it and the caps the wrapper cuts each stream at.
var guestReplyBoundText = func() string {
	out, errb, plainOut, plainErr := daemon.GuestReplyCaps()
	return fmt.Sprintf(`Output is bounded inside the guest, before the agent captures it: at most
%d bytes reach the agent, stdout and stderr together, because a larger
reply can make libvirt drop the domain's agent channel. Stdout is cut
after %d bytes and stderr after %d (a quarter of the bound; stdout has
the rest, less room for the reply's own marks), counted after compression
where the guest has gzip; where it has none, each is cut a 64th earlier:
stdout after %d bytes, stderr after %d. Output past it is cut there, the
result says truncated and how many bytes the command wrote and how many
came back, and the exit code is still the command's. Unpacked, a
compressed reply may hold at most %d MiB. For more, redirect to a file in
the guest and fetch it with 'hauntty guest pull'.`, protocol.MaxGuestReply, out, errb, plainOut, plainErr, protocol.MaxGuestExecUnpacked>>20)
}()

// guestExec is guest exec without its output mode for failures.
func (o *guestOptions) guestExec(args []string) error {
	if err := o.requireVM(); err != nil {
		return err
	}
	if len(args) == 0 {
		return &codedError{Code: "usage", Msg: fmt.Sprintf("provide a command to run in %s", o.vm)}
	}

	// The daemon enforces the deadline and reports the verdict; the client
	// waits longer so a command killed at the deadline reads as a result,
	// not as a client-side timeout.
	resp, err := o.guestSend(&protocol.Request{
		Op:       protocol.OpGuestExec,
		VM:       o.vm,
		Cmd:      strings.Join(args, " "),
		TimeoutS: int(o.timeout.Seconds()),
	}, o.timeout+30*time.Second)
	if err != nil {
		return err
	}
	if resp.Guest == nil {
		return fmt.Errorf("guest exec: empty response")
	}
	if o.json {
		printJSON(resp.Guest)
		return nil
	}

	// The command's own output is printed as it is; what the daemon says
	// about the run is escaped.
	g := shownCopy(resp.Guest)
	fmt.Printf("vm: %s\n", g.VM)
	fmt.Printf("transport: %s\n", g.Transport)
	fmt.Printf("rc: %d\n", g.RC)
	if g.ElapsedS > 0 {
		fmt.Printf("elapsed_s: %.2f\n", g.ElapsedS)
	}
	if g.Truncated {
		fmt.Println(guestTruncatedLine(g.Cut))
	}
	if g.Note != "" {
		fmt.Printf("note: %s\n", g.Note)
	}
	printGuestStream("---", resp.Guest.Stdout)
	printGuestStream("--- stderr", resp.Guest.Stderr)
	return nil
}

// guestTruncatedLine is the text form's line for output that is not whole.
func guestTruncatedLine(c *protocol.GuestCut) string {
	const next = " — bound the command, or redirect and 'hauntty guest pull'"
	if c == nil {
		return "truncated: the agent capped captured output" + next
	}
	count := func(n int64) string {
		if n < 0 {
			return "an unknown number of"
		}
		return fmt.Sprint(n)
	}
	return fmt.Sprintf("truncated: cut in the guest at the %d-byte reply bound: stdout %d of %s bytes, stderr %d of %s bytes returned%s",
		c.Bound, c.StdoutReturned, count(c.StdoutBytes), c.StderrReturned, count(c.StderrBytes), next)
}

func printGuestStream(header string, lines []string) {
	if len(lines) == 0 {
		return
	}
	fmt.Println(header)
	for _, l := range lines {
		fmt.Println(l)
	}
}

// newGuestDeployCmd is `hauntty guest deploy`, its flags bound to o.
func newGuestDeployCmd(o *guestOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Ship this host's hauntty binary into a guest (idempotent, sha256-guarded)",
		Long: `Copy the host daemon's own hauntty binary into a guest over the agent
channel, so the guest can be censused and driven from inside it.

It writes into the guest, as root, as 'push' does; 'ls' and 'pull' only read.
It is idempotent and sha256-guarded: a guest already holding this binary is
left untouched and reported as already current.

The destination defaults to /tmp/hauntty-agent, deliberately not a system
path: putting a binary in /usr/local/bin is an install, and installs are an
infrastructure decision rather than a transport one. Nor is it connect's
/tmp/hauntty: a deploy writes as root, and a root-owned file there would
block connect's scp into that guest.

With neither --vm, --all nor --vm-match it refuses and lists the candidates
instead of guessing which guests to write into.

--vm-match 'web-*,db-0?' deploys to the running guests whose domain name
matches a glob (alone, or narrowing --all). The set is resolved by this
client and each guest gets its own request, so a daemon too old to know the
filter can never widen it to every guest. --guest-parallel bounds the guests
in flight (default auto: the hypervisor's CPU count clamped to 4-64).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.vm != "" && o.all {
				return fmt.Errorf("--vm and --all are mutually exclusive — name one domain, or take every reachable one")
			}
			scope, err := o.scope.scope()
			if err != nil {
				return err
			}
			if scope.filtered() {
				if o.vm != "" {
					return fmt.Errorf("--vm and --vm-match are mutually exclusive — name one domain, or a set by glob")
				}
				return o.deployMatching(scope)
			}
			if o.vm == "" && !o.all {
				return o.deployCandidates()
			}

			// The daemon holds the libvirt connection, so it selects and writes the
			// fleet concurrently on one round trip; one unreachable guest comes
			// back as its own failed row rather than aborting the rest.
			deadline := guestFileDeadline
			if o.all {
				deadline = 10 * time.Minute
			}
			resp, err := o.guestSend(&protocol.Request{
				Op:            protocol.OpGuestDeploy,
				VM:            o.vm,
				AllVMs:        o.all,
				Dest:          o.dest,
				GuestParallel: scope.Parallel,
			}, deadline)
			if err != nil {
				return err
			}
			results := resp.GuestResults
			if len(results) == 0 {
				return fmt.Errorf("guest deploy: empty response")
			}
			return o.reportGuestDeploy(results, o.all, resp.Fanout)
		},
	}
	o.bindTarget(cmd, true)
	cmd.Flags().BoolVar(&o.all, "all", false, "Every running guest whose agent answers with file-io enabled")
	cmd.Flags().StringVar(&o.dest, "dest", "", "Path inside the guest (default /tmp/hauntty-agent)")
	o.scope.bind(cmd.Flags())
	return cmd
}

// reportGuestDeploy prints a deploy's per-guest results (an array with
// --all / --vm-match, one object with --vm) and returns its verdict.
func (o *guestOptions) reportGuestDeploy(results []protocol.GuestResult, many bool, fanout *protocol.GuestFanout) error {
	if n := fanoutNote(fanout); n != "" && many {
		// The array is the JSON contract; the fan-out's numbers go to stderr.
		fmt.Fprintln(os.Stderr, "hauntty: guest fan-out: "+n)
	}
	if o.json {
		if many {
			printJSON(results)
		} else {
			printJSON(results[0])
		}
	} else {
		for i := range results {
			printGuestDeploy(&results[i])
		}
	}
	failed := 0
	for _, r := range results {
		if r.RC != 0 {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d guest(s) failed to deploy", failed, len(results))
	}
	return nil
}

// deployMatching is `guest deploy --vm-match` (alone, or narrowing --all).
// The set is resolved here from the guest list and each guest gets its own
// explicit --vm request: all_vms beside a vm_match field is never sent,
// because a daemon that does not know the field would drop it and write into
// every running guest.
func (o *guestOptions) deployMatching(scope guestScope) error {
	conn, target, res, err := resolveSessionDetail(o.session)
	if err != nil {
		return err
	}
	resp, err := guestRequest(conn, target, &protocol.Request{Op: protocol.OpGuestList,
		VMMatch: scope.Globs, GuestParallel: scope.Parallel}, guestListDeadline)
	conn.Close()
	if err != nil {
		return err
	}
	if res.Sock == "" {
		return fmt.Errorf("guest deploy --vm-match: cannot tell which local socket reaches the hypervisor's daemon")
	}
	guests, left := filterGuests(resp, scope.Globs)
	host := firstNonEmpty(o.session, "this host")
	if len(guests) == 0 {
		return vmNoMatchError(scope.Globs, []string{domainCount(host, left, "")})
	}
	sort.SliceStable(guests, func(i, j int) bool { return guests[i].Name < guests[j].Name })

	// Running guests only, as --all: one whose agent cannot take a binary is
	// a skipped row, never a request.
	var results []protocol.GuestResult
	var send []int
	for _, g := range guests {
		if g.State != "running" {
			continue
		}
		r := protocol.GuestResult{VM: g.Name, Transport: "guest-agent"}
		if a := g.Agent; a == nil || !a.Present || !a.Exec || !a.FileIO {
			r.Skipped = true
			r.Note = "guest " + g.Name + ": " + agentLine(a)
		} else {
			send = append(send, len(results))
		}
		results = append(results, r)
	}
	if len(results) == 0 {
		return fmt.Errorf("no running guest matches %s on %s (%d matching domain(s), none running)", scope.globList(), host, len(guests))
	}

	var fanout *protocol.GuestFanout
	if len(send) > 0 {
		lim := newSweepLimiter(res.Sock, target, scope)
		var wg sync.WaitGroup
		for _, i := range send {
			lim.Acquire()
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				defer lim.Release()
				results[i] = o.deployOne(res.Sock, target, results[i].VM)
			}(i)
		}
		wg.Wait()
		lim.Stop()
		st := lim.Stats()
		fanout = &st
	}
	fmt.Fprintf(os.Stderr, "hauntty: --vm-match %s: %d running guest(s) in scope, %d domain(s) left out\n", scope.globList(), len(results), left)
	return o.reportGuestDeploy(results, true, fanout)
}

// deployOne sends one explicit per-guest deploy request.
func (o *guestOptions) deployOne(sock, target, vm string) protocol.GuestResult {
	fail := func(err error) protocol.GuestResult {
		return protocol.GuestResult{VM: vm, Transport: "guest-agent", RC: -1, Note: firstNonEmpty(err.Error())}
	}
	conn, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
	if err != nil {
		return fail(err)
	}
	defer conn.Close()
	resp, err := guestRequest(conn, target, &protocol.Request{Op: protocol.OpGuestDeploy, VM: vm, Dest: o.dest}, guestFileDeadline)
	if err != nil {
		return fail(err)
	}
	if len(resp.GuestResults) != 1 || resp.GuestResults[0].VM != vm {
		// One guest was asked for by name: anything else is not an answer
		// to this request.
		return fail(fmt.Errorf("guest deploy: the daemon answered for %d guest(s), not for %s alone", len(resp.GuestResults), vm))
	}
	return resp.GuestResults[0]
}

func printGuestDeploy(g *protocol.GuestResult) {
	g = shownCopy(g)
	// "Nothing moved" is the successful outcome of an idempotent write, not a
	// failure to hide: saying it keeps the digest guarantee visible.
	verb := "already current"
	switch {
	case g.Skipped:
		verb = "skipped"
	case g.RC != 0:
		verb = "failed"
	case g.Deployed:
		verb = "deployed"
	}
	if g.File == nil {
		fmt.Printf("%s: %s\n", g.VM, verb)
	} else {
		fmt.Printf("%s: %s %s  size=%d  sha256=%s\n", g.VM, verb, g.File.Path, g.File.Size, g.File.SHA256)
	}
	if g.Note != "" {
		fmt.Printf("   note: %s\n", g.Note)
	}
}

// deployCandidates is the refusal path: because deploy writes, an unnamed
// target is listed rather than assumed.
func (o *guestOptions) deployCandidates() error {
	guests, err := o.fetchGuests()
	if err != nil {
		return err
	}
	fmt.Println("deploy writes into a guest, so it will not pick one for you. Candidates:")
	if len(guests) == 0 {
		fmt.Println("  (none — this host has no libvirt domains its daemon can see)")
	}
	for _, g := range guests {
		g := *shownCopy(&g)
		fmt.Printf("  %-24s %-9s %s\n", g.Name, g.State, agentState(g))
	}
	return fmt.Errorf("name a target: --vm <domain>, or --all for every guest whose agent answers")
}

// newGuestPushCmd is `hauntty guest push`, its flags bound to o.
func newGuestPushCmd(o *guestOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "push <local-file> <guest-path>",
		Short: "Copy a small file into a guest over its agent channel",
		Long: `Write a local file into a libvirt guest through its qemu-guest-agent — no
sshd, no guest credentials, no scp. The agent runs as root, so the file lands
as root. The daemon returns the sha256 of what it wrote and this client checks
it against the bytes it sent before reporting success.

The guest path must be absolute: a reach has no working directory. Transfers
are capped at 16 MiB — use scp/rsync for archives, images and disks.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.requireVM(); err != nil {
				return err
			}
			localPath, guestPath := args[0], args[1]
			if err := requireAbsolute(guestPath); err != nil {
				return err
			}

			st, err := os.Stat(localPath)
			if err != nil {
				return err
			}
			if st.IsDir() {
				return fmt.Errorf("%s is a directory — push transfers single files", localPath)
			}
			if st.Size() > protocol.MaxTransferBytes {
				return fmt.Errorf("%s is %d bytes; push is for operational files up to %d — use scp/rsync",
					localPath, st.Size(), protocol.MaxTransferBytes)
			}
			data, err := os.ReadFile(localPath)
			if err != nil {
				return err
			}
			if strings.HasSuffix(guestPath, "/") {
				guestPath += filepath.Base(localPath)
			}

			resp, err := o.guestSend(&protocol.Request{
				Op:   protocol.OpGuestPush,
				VM:   o.vm,
				Path: guestPath,
				Data: data,
				Mode: uint32(st.Mode().Perm()),
			}, guestFileDeadline)
			if err != nil {
				return err
			}
			if resp.Guest == nil || resp.Guest.File == nil {
				return fmt.Errorf("guest push: empty response")
			}
			// Verify what landed matches what we sent, before telling anyone it worked.
			local := sha256.Sum256(data)
			if hex.EncodeToString(local[:]) != resp.Guest.File.SHA256 {
				return fmt.Errorf("guest push: checksum mismatch — local %s, guest %s",
					hex.EncodeToString(local[:]), resp.Guest.File.SHA256)
			}
			o.reportGuestFile("pushed", resp.Guest, localPath)
			return nil
		},
	}
	o.bindTarget(cmd, true)
	return cmd
}

// newGuestPullCmd is `hauntty guest pull`, its flags bound to o.
func newGuestPullCmd(o *guestOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pull <guest-path> [local-path]",
		Short: "Fetch a small file out of a guest over its agent channel",
		Long: `Read a file out of a libvirt guest through its qemu-guest-agent. Without a
local path the file is written into the current directory under its guest
basename.

The guest path must be absolute: a reach has no working directory. Capped at
16 MiB — use scp/rsync for anything larger.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.requireVM(); err != nil {
				return err
			}
			if err := requireAbsolute(args[0]); err != nil {
				return err
			}

			resp, err := o.guestSend(&protocol.Request{
				Op:   protocol.OpGuestPull,
				VM:   o.vm,
				Path: args[0],
			}, guestFileDeadline)
			if err != nil {
				return err
			}
			if resp.Guest == nil || resp.Guest.File == nil {
				return fmt.Errorf("guest pull: empty response")
			}
			sum := sha256.Sum256(resp.Data)
			if hex.EncodeToString(sum[:]) != resp.Guest.File.SHA256 {
				return fmt.Errorf("guest pull: checksum mismatch — the transfer was corrupted")
			}

			// Name and mode: see pullDestination and pullMode.
			local := ""
			if len(args) == 2 {
				local = args[1]
			}
			localPath, err := pullDestination(args[0], local)
			if err != nil {
				return err
			}
			if err := os.WriteFile(localPath, resp.Data, pullMode(resp.Guest.File.Mode)); err != nil {
				return err
			}
			o.reportGuestFile("pulled", resp.Guest, localPath)
			return nil
		},
	}
	o.bindTarget(cmd, true)
	return cmd
}

func (o *guestOptions) reportGuestFile(verb string, g *protocol.GuestResult, local string) {
	f := g.File
	if !o.json {
		g = shownCopy(g)
		f = g.File
	}
	if o.json {
		printJSON(map[string]any{
			"op": verb, "vm": g.VM, "transport": g.Transport, "path": f.Path,
			"size": f.Size, "mode": fmt.Sprintf("%04o", f.Mode), "sha256": f.SHA256, "local": local,
		})
		return
	}
	fmt.Printf("%s: %s:%s\nsize: %d\n", verb, g.VM, f.Path, f.Size)
	if f.Mode != 0 {
		fmt.Printf("mode: %04o\n", f.Mode)
	}
	fmt.Printf("sha256: %s\n", f.SHA256)
}

// bindTarget binds the flags every guest verb takes to o: -s and --json,
// and --vm unless the verb lists the guests.
func (o *guestOptions) bindTarget(cmd *cobra.Command, vm bool) {
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref for the hypervisor host: SID, name, or host (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().BoolVar(&o.json, "json", false, "Emit the result as JSON")
	if vm {
		cmd.Flags().StringVar(&o.vm, "vm", "", "Target libvirt domain (name or UUID)")
	}
}

func init() {
	for _, c := range []*cobra.Command{
		newGuestListCmd(&guestOptions{}),
		newGuestExecCmd(&guestOptions{}),
		newGuestDeployCmd(&guestOptions{}),
		newGuestPushCmd(&guestOptions{}),
		newGuestPullCmd(&guestOptions{}),
	} {
		guestCmd.AddCommand(c)
	}
	rootCmd.AddCommand(guestCmd)
}
