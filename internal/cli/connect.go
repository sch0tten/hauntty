package cli

import (
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
	"github.com/spf13/cobra"
)

// connectOptions are the flags of `hauntty connect`.
type connectOptions struct {
	binary   string // --binary: the hauntty to deploy ("" = this build)
	name     string
	upgrade  bool
	sid      string
	noDeploy bool
	force    bool
	// residentInventory: a daemon this connect starts is started with
	// --resident-inventory. A daemon found running is left as
	// it is, and the connect says so.
	residentInventory bool
	// residentTyped: --resident-inventory was on the command line. Not
	// typed, a restart by --upgrade keeps what the old daemon had.
	residentTyped bool
}

// residentNotStartedNote is what connect says when --resident-inventory was
// asked of a host whose daemon was already running.
func residentNotStartedNote(host string) string {
	return fmt.Sprintf("note: the daemon on %s was already running and keeps the flags it was started with: --resident-inventory takes effect when a daemon is started there (a restart ends every session on the host, so it is never implicit)", host)
}

// newConnectCmd is `hauntty connect`, its flags bound to o.
func newConnectCmd(o *connectOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "connect <user@host> [<user@host>...]",
		Short: "Connect to remote hosts (auto-deploy + start daemon + forward socket)",
		Long: `Connect to a remote host. This will:
  1. Check if hauntty is deployed on the remote host
  2. Deploy (scp) the binary if missing or version mismatch
  3. Start the daemon if not already running (an existing one is reused)
  4. Set up SSH unix socket forwarding
  5. Prove the forward with one request/response round-trip (a forward whose
     remote end is missing fails here, naming this account's daemon sockets that
     do exist)
  6. Print the session ID, name, and local socket path

Several hosts at once: 'hauntty connect node02 node03 --name X' connects to all
of them concurrently and names each session X-<host> (the target without
user@ and without its domain: X-node02, X-node03). It prints one line per target,
  HAUNTTY_NAME=X-node02 HAUNTTY_SID=<sid> host=node02 status=started|reused|spawned
errors go to stderr per target, and the exit code is non-zero if any failed.
Idempotent: re-running reuses each X-<host> session.

--no-deploy (or HAUNTTY_NO_DEPLOY=1): when a daemon already runs on the host,
never copy or replace the remote binary, even on a version mismatch — one
short skew note is printed instead. With no daemon running, the binary is
deployed as usual.

--resident-inventory: a daemon this connect starts keeps, on a host with
libvirt, each domain's host devices in memory (which guest has a GPU), read
from libvirt once a minute with no request in flight and never through a
guest agent. It is off unless asked, and a daemon that already runs is left
as it is (a note says so): a restart is never implicit. A restart by
--upgrade keeps it on a daemon that was started with it;
--resident-inventory=false drops it.

--sid <SID> skips steps 1-3 and forwards the socket of this account's daemon
with that ID (~/.hauntty/<SID>/hauntty.sock on the host) directly — the escape
hatch when the remote daemon is known and only the local forward is missing.
An ID with no socket of this account's own there is refused: every forward
ends in the account's own state directory, never at a shared name in /tmp.

Upgrades: the binary is deployed automatically on a version mismatch, but a
daemon that is already running keeps executing the old code until it restarts
— and restarting ends every session on that host, so it never happens
implicitly. connect reports the skew; pass --upgrade to restart the daemon and
adopt the deployed binary. Every session is re-created under its name, in its
working directory (env vars, shell state and background jobs are not); a
session running a command makes --upgrade refuse unless --force.

hauntty is SSH-only: it drives remote hosts. For work on the machine you are
already running on, use your normal shell.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o.residentTyped = cmd.Flags().Changed("resident-inventory")
			return o.run(args)
		},
	}
	cmd.Flags().StringVar(&o.binary, "binary", "", "Path to hauntty binary to deploy (default: self)")
	cmd.Flags().StringVar(&o.name, "name", "", "Name for the primary session (default: auto-generated, e.g. spectral-willow)")
	cmd.Flags().BoolVar(&o.upgrade, "upgrade", false, "If the running daemon is an older version, restart it to adopt the deployed binary (this ends every session on that host)")
	cmd.Flags().BoolVar(&o.force, "force", false, "With --upgrade: restart even when a session is running a command (that command is killed)")
	cmd.Flags().BoolVar(&o.residentInventory, "resident-inventory", false, "Start the daemon with --resident-inventory: on a host with libvirt it keeps each domain's host devices (which guest has a GPU) in memory, read from libvirt once a minute with no request in flight, never through a guest agent. Only a daemon this connect starts gets it; one already running is left as it is")
	cmd.Flags().BoolVar(&o.noDeploy, "no-deploy", false, "If a daemon already runs on the host, never copy/replace the remote binary, even on version mismatch (env HAUNTTY_NO_DEPLOY=1)")
	cmd.Flags().StringVar(&o.sid, "sid", "", "Forward the socket of this account's daemon with this session ID (~/.hauntty/<SID>/hauntty.sock on the host) directly — no deploy, no daemon discovery; an ID with no socket of this account there is refused")
	return cmd
}

var connectCmd = newConnectCmd(&connectOptions{})

// run connects the hosts: one host as the single-host flow, several
// concurrently (connectMulti).
func (o *connectOptions) run(args []string) error {
	noDeploy := o.noDeploy || envOn("HAUNTTY_NO_DEPLOY")
	if o.name != "" {
		if err := daemon.ValidateName(o.name); err != nil {
			return fmt.Errorf("--name: %w", err)
		}
	}
	if o.upgrade && noDeploy {
		return fmt.Errorf("--upgrade restarts the daemon onto a freshly deployed binary; it cannot be combined with --no-deploy")
	}
	if o.residentInventory && o.sid != "" {
		return fmt.Errorf("--resident-inventory is a flag of a daemon this connect starts; --sid forwards one that already runs")
	}
	hosts := dedupeArgs(args)
	if len(hosts) > 1 {
		return o.connectMulti(hosts, noDeploy)
	}
	host := hosts[0]

	var result *sshx.BootstrapResult
	var err error
	if o.sid != "" {
		if o.name != "" {
			return fmt.Errorf("--name cannot be combined with --sid (an existing daemon keeps its names)")
		}
		result, err = sshx.Forward(host, o.sid)
	} else {
		result, err = sshx.BootstrapWith(host, sshx.BootstrapOptions{
			Binary: o.binary, Name: o.name, NoDeploy: noDeploy, AcceptSID: acceptReportedSID(host),
			Daemon: sshx.DaemonFlags{ResidentInventory: o.residentInventory}})
	}
	if err != nil {
		return err
	}
	// started: this call started the daemon that is running now, at the
	// bootstrap or by the restart below, so it has the flags of this call.
	started := result.Started

	// A reused daemon may be running an older binary than the one just
	// deployed: that is reported, and the daemon is restarted only when
	// the caller asked for it.
	st := queryDaemon(result.SockPath)
	if st.Version != "" && st.Version != VersionString() {
		if o.upgrade {
			outcome, uerr := upgradeDaemon(host, result.SockPath, o.binary, o.name, o.force,
				restartFlags{typed: sshx.DaemonFlags{ResidentInventory: o.residentInventory}, residentTyped: o.residentTyped})
			if uerr != nil {
				return uerr
			}
			result = outcome.Result
			started = true
			st = queryDaemon(result.SockPath)
			fmt.Fprintf(os.Stderr, "upgraded: daemon now running %s; re-created %d of %d session(s):\n",
				shortVersion(st.Version), len(outcome.Restored), len(outcome.Before))
			printRestoreSummary(outcome, "   ")
			if len(outcome.Carried) > 0 {
				fmt.Fprintf(os.Stderr, "   %s\n", carriedNote(host, outcome.Carried))
			}
			fmt.Fprintf(os.Stderr, "   note: %s\n", notPreservedNote)
		} else if result.DeploySkipped {
			if note := shortSkewNote(st, host, true); note != "" {
				fmt.Fprintln(os.Stderr, note)
			}
		} else {
			reportVersionSkew(st, host, o.sid == "")
		}
	} else if o.upgrade {
		fmt.Fprintf(os.Stderr, "already up to date (%s); nothing to upgrade\n", shortVersion(VersionString()))
	}
	if o.residentInventory && !started {
		fmt.Fprintln(os.Stderr, residentNotStartedNote(host))
	}

	// --name on a daemon whose primary has another name: the named
	// session is what the caller gets, an existing one by that name or a
	// new spawned one. Handing back the primary under its own name would
	// leave the caller's next `exec -s <name>` with no such session, or
	// in someone else's.
	sid, name := result.SID, st.Name
	if o.name != "" && st.Name != "" && st.Name != o.name {
		nsid, created, nerr := ensureNamedSession(result.SockPath, o.name, st.All)
		if nerr != nil {
			return nerr
		}
		sid, name = nsid, o.name
		verb := "reusing its existing session"
		if created {
			verb = "spawned a new session"
		}
		fmt.Fprintf(os.Stderr, "note: %s already runs a daemon whose primary is \"%s\"; %s %q for you (address it with -s %s)\n",
			host, shown(st.Name), verb, o.name, o.name)
	}

	// sid and name were reported by the remote; see envlines.go.
	sid, err = envSID(sid, "the daemon on "+host)
	if err != nil {
		return err
	}
	name = envName(name, "the daemon on "+host)
	// Record what this connect established: the socket's target, and
	// the session handed back. A name is printed only if it is now a
	// ref for that session on this client.
	name, err = bindConnected(result.SID, host, sid, name, o.name)
	if err != nil {
		return err
	}
	if agentOut {
		// One key=value line per session, the line a multi-host connect prints.
		status := "reused"
		if result.Started {
			status = "started"
		}
		fmt.Println(agentSessionLine(name, sid, host, status))
		nextHint = connectNext([]string{firstNonEmpty(name, sid)})
		return nil
	}
	fmt.Print(connectLines(sid, name, result.SockPath, result.Host))
	return nil
}

// connectLines are what a single-host connect prints outside the agent
// profile: one KEY=value line each, the name only when there is one.
func connectLines(sid, name, sock, host string) string {
	out := "HAUNTTY_SID=" + sid + "\n"
	if name != "" {
		out += "HAUNTTY_NAME=" + name + "\n"
	}
	return out + "HAUNTTY_SOCK=" + sock + "\n" + "HAUNTTY_HOST=" + host + "\n"
}

// connectNext is the step after a connect in the known good flow: the one
// census, with the questions in it.
func connectNext(sessions []string) string {
	return "hauntty inventory --each " + strings.Join(sessions, ",") + " --ask '<query>' [--ask '<query>' …]   (these hosts; their guests are asked with hauntty ask '<host>/*' …)"
}

// envOn reports whether an environment switch is set to a true value.
func envOn(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// dedupeArgs drops repeated targets, keeping the first occurrence's order.
func dedupeArgs(args []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, a := range args {
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	return out
}

// hostLabel is the short form of an ssh target used in per-host session
// names: no user@, no domain (node02.infra.example → node02), an IPv4 address with
// dashes for dots, lowercased, anything outside [a-z0-9-] replaced by '-'.
func hostLabel(target string) string {
	h := target
	if i := strings.LastIndex(h, "@"); i >= 0 {
		h = h[i+1:]
	}
	h = strings.ToLower(h)
	if net.ParseIP(h) == nil {
		h, _, _ = strings.Cut(h, ".")
	}
	var b strings.Builder
	for _, c := range h {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' {
			b.WriteRune(c)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// perHostName is the session name a multi-host connect gives each target.
func perHostName(base, target string) (string, error) {
	if base == "" {
		return "", nil
	}
	name := base + "-" + hostLabel(target)
	if err := daemon.ValidateName(name); err != nil {
		return "", fmt.Errorf("session name %q for %s: %w", name, target, err)
	}
	return name, nil
}

// connectOutcome is one target's result in a multi-host connect.
type connectOutcome struct {
	Target string
	SID    string
	Name   string
	Sock   string
	Status string // started | reused | spawned
	Note   string // one short line for stderr (skew), or ""
}

// connectOne connects one target in a multi-host connect: the single-host
// flow minus --sid/--upgrade, reporting instead of printing. name is the
// target's own session name (hostConnect.prefix and the host).
func connectOne(target, name string, hc hostConnect) (*connectOutcome, error) {
	result, err := sshx.BootstrapWith(target, sshx.BootstrapOptions{
		Binary: hc.binary, Name: name, NoDeploy: hc.noDeploy, AcceptSID: acceptReportedSID(target), Quiet: hc.quiet,
		Daemon: sshx.DaemonFlags{ResidentInventory: hc.residentInventory}})
	if err != nil {
		return nil, err
	}
	if hc.residentInventory && !result.Started {
		fmt.Fprintln(os.Stderr, residentNotStartedNote(target))
	}
	st := queryDaemon(result.SockPath)
	out := &connectOutcome{Target: target, SID: result.SID, Name: st.Name, Sock: result.SockPath, Status: "reused"}
	if result.Started {
		out.Status = "started"
	}
	out.Note = shortSkewNote(st, target, result.DeploySkipped)

	if name != "" && st.Name != "" && st.Name != name {
		nsid, created, nerr := ensureNamedSession(result.SockPath, name, st.All)
		if nerr != nil {
			return nil, nerr
		}
		out.SID, out.Name = nsid, name
		if created {
			out.Status = "spawned"
		}
	}
	if out.SID, err = envSID(out.SID, "the daemon on "+target); err != nil {
		return nil, err
	}
	out.Name, err = bindConnected(result.SID, target, out.SID, envName(out.Name, "the daemon on "+target), name)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// bindConnected records what a connect to target established (the socket of
// psid, and the session sid it hands back under name) and returns the name
// the caller may print as a ref: name itself when it is bound to that
// session on this client, "" when it is not. typed is the name the operator
// asked for, "" when the daemon chose it.
//
// What the record says about refs is written to stderr. A session that
// could not be bound is an error only when it has no other handle: a
// spawned session's ID is a ref through the record alone, the ID of the
// socket's own session is one regardless.
func bindConnected(psid, target, sid, name, typed string) (string, error) {
	by := namedByDaemon
	if typed != "" && name == typed {
		by = namedByOperator
	}
	bound, notes, err := sessionBinding{PSID: psid, Target: target, SID: sid, Name: name, NamedBy: by}.record()
	for _, n := range notes {
		fmt.Fprintf(os.Stderr, "note: %s\n", n)
	}
	if err != nil {
		if sid != psid {
			return "", &codedError{Code: "session_not_bound", SID: sid,
				Msg:  fmt.Sprintf("connect %s: %v; session %s was not bound and cannot be addressed from this client", target, err, sid),
				Hint: "hauntty list"}
		}
		fmt.Fprintf(os.Stderr, "warning: %v: address this session by its ID (%s); names and host refs will not resolve\n", err, sid)
		return "", nil
	}
	if !bound {
		return "", nil
	}
	return name, nil
}

// acceptReportedSID is what connect answers when sshx asks about the session
// ID a host reported for its daemon, before the forward that replaces the
// local socket of that ID. The ID is the host's own text: a host that
// reports the ID of another host's forward would take that socket, and every
// command addressed to the ID or held in $HAUNTTY_SID would then go to it.
//
// The rule, which fails closed:
//
//   - The record binds the ID to this target: accepted. This is a
//     reconnect, and the socket it replaces is this target's own.
//   - The record binds the ID to another target: refused, whether the
//     recorded daemon is reachable at the moment or not.
//   - Anything else (no entry for the ID, an entry with no target, no
//     record yet, or a record that cannot be used): accepted only while no
//     live local socket has that ID, that is, while there is nothing to
//     take over. A socket of this account's that something listens behind
//     is refused, because nothing proves it is this target's.
//
// The first connect on a machine has no record and no socket, so it is
// accepted; a record that cannot be read does not block the connect that
// replaces it unless a live socket of the same ID would be replaced too.
//
// The same account on the same host reached under a second spelling reports
// the same ID too, and nothing in the report tells the two cases apart. So
// each refusal names the ways on that are the operator's to choose, among
// them typing the ID (connect --sid), which says the new target is meant and
// drops what was bound through the old one.
func acceptReportedSID(target string) func(sid string) error {
	return func(sid string) error {
		st, loadErr := loadState()
		d := st.Daemons[sid]
		if loadErr == nil && d != nil && d.Target != "" {
			if sameDaemonTarget(d.Target, target) {
				return nil
			}
			return &codedError{Code: "session_not_bound", SID: sid,
				Msg: fmt.Sprintf("connect %s: the host reports session ID %s for its daemon, and this client recorded that ID for %s. Forwarding it would replace the socket of that ID, so nothing was forwarded",
					target, sid, d.Target),
				Hint: fmt.Sprintf("the same account on the same host under two names: hauntty connect %s, or say this one is meant: hauntty connect %s --sid %s; the recorded host is gone: hauntty clean",
					d.Target, target, sid)}
		}
		if !localSocketAnswers(sid) {
			return nil
		}
		why := "this client's record has no target for that ID"
		if loadErr != nil {
			why = "this client's record cannot be used (" + loadErr.Error() + ")"
		}
		return &codedError{Code: "session_not_bound", SID: sid,
			Msg: fmt.Sprintf("connect %s: the host reports session ID %s for its daemon, a live local socket of that ID exists, and %s. Forwarding it would replace that socket, so nothing was forwarded",
				target, sid, why),
			Hint: fmt.Sprintf("the socket is this host's: hauntty connect %s --sid %s; it is another host's: leave it, or end that forward first (hauntty list shows where it leads)",
				target, sid)}
	}
}

// localSocketAnswers reports whether the well-known local socket of sid is
// one of this account's with a listener behind it: the owner and peer checks
// of a dial pass and the connection is accepted. A dead ssh forward accepts
// too, and counts: replacing it would still hand its ID to another host.
func localSocketAnswers(sid string) bool {
	conn, err := protocol.DialDaemonTimeout(protocol.SocketPath(sid), 500*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// connectMulti connects every target concurrently and prints one line per
// target in argument order; failures go to stderr and make the exit non-zero.
func (o *connectOptions) connectMulti(hosts []string, noDeploy bool) error {
	if o.sid != "" {
		return fmt.Errorf("--sid forwards one known daemon; it takes exactly one host")
	}
	if o.upgrade {
		return fmt.Errorf("--upgrade restarts one host's daemon; for several hosts use: hauntty upgrade %s", strings.Join(hosts, " "))
	}
	_, _, err := connectHosts(hosts, hostConnect{prefix: o.name, binary: o.binary, noDeploy: noDeploy, residentInventory: o.residentInventory})
	return err
}

// hostConnect is how connectHosts connects each host.
type hostConnect struct {
	prefix   string // the sessions are <prefix>-<host> ("" = the daemon names them)
	binary   string // the hauntty to deploy ("" = this build)
	noDeploy bool   // never replace the binary under a running daemon
	// residentInventory: start a daemon that has to be started with
	// --resident-inventory (connect's flag of that name).
	residentInventory bool
	// once: a one-shot (--once); its sessions are gone when the output is
	// read, so they are not advertised.
	once bool
	// quiet: the front door in the agent profile — a reused daemon or
	// session is not announced, the sessions opened are one line for the
	// call, a version-skew note is printed once an hour per caller and
	// host, and the connect's own next step is not offered.
	quiet bool
	// json: the call prints one JSON document on stdout, so its connect
	// lines go to stderr.
	json bool
}

// connectHosts is the multi-host connect itself (also what --connect on
// inventory / exec / kernel / wait runs): it returns the hosts that
// connected, the outcome per host (nil for a host that failed: what --once
// undoes), and a silent exit error when any did not.
func connectHosts(hosts []string, hc hostConnect) ([]string, []*connectOutcome, error) {
	names := make([]string, len(hosts))
	for i, h := range hosts {
		n, err := perHostName(hc.prefix, h)
		if err != nil {
			return nil, nil, err
		}
		names[i] = n
	}
	if err := distinctSessionNames(hosts, names); err != nil {
		return nil, nil, err
	}

	outs := make([]*connectOutcome, len(hosts))
	errs := make([]error, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Add(1)
		go func(i int, h string) {
			defer wg.Done()
			outs[i], errs[i] = connectOneFn(h, names[i], hc)
		}(i, h)
	}
	wg.Wait()

	// A --json call's stdout is its one document; the sessions it opened
	// are said on stderr (as a cleanup is, reapSocketsTo).
	out := os.Stdout
	if hc.json {
		out = os.Stderr
	}
	failed := 0
	var connected, okHosts, opened []string
	for i, h := range hosts {
		if errs[i] != nil {
			failed++
			fmt.Fprintf(os.Stderr, "hauntty: connect %s: %v\n", h, errs[i])
			continue
		}
		o := outs[i]
		if o.Note != "" && (!hc.quiet || skewNoteDue(h, time.Now())) {
			fmt.Fprintln(os.Stderr, o.Note)
		}
		line, lerr := formatConnectLine(o)
		if lerr != nil {
			failed++
			fmt.Fprintf(os.Stderr, "hauntty: connect %s: %v\n", h, lerr)
			continue
		}
		switch {
		case hc.quiet:
			if o.Status != "reused" {
				opened = append(opened, firstNonEmpty(o.Name, o.SID))
			}
		case !hc.once:
			fmt.Fprintln(out, line) // a one-shot's sessions are gone when this is read: not advertised
		}
		connected = append(connected, firstNonEmpty(o.Name, o.SID))
		okHosts = append(okHosts, h)
	}
	if len(opened) > 0 && !hc.once {
		// The front door, agent profile: one line for the whole call, and
		// nothing about the sessions it reused.
		fmt.Fprintf(out, "# sessions: %s (yours, opened now)\n", strings.Join(opened, " "))
	}
	if agentOut && !hc.quiet && len(connected) > 0 {
		nextHint = connectNext(connected)
	}
	if failed > 0 {
		return okHosts, outs, &ExitError{Code: 1, Silent: true}
	}
	return okHosts, outs, nil
}

// distinctSessionNames refuses a multi-host connect in which two targets are
// one host (node02 twice; node02 and u@node02.infra.example) or map to one session name
// (node02 and u@node02.infra.example are both X-node02) — BEFORE anything is
// bootstrapped: two concurrent bootstraps of one host race for its daemon,
// and with --name for the same name, so the second line would silently name
// the first's session.
func distinctSessionNames(hosts, names []string) error {
	for i := range hosts {
		for j := 0; j < i; j++ {
			if sameHostTarget(hosts[j], hosts[i]) {
				return &codedError{Code: "usage",
					Msg:  fmt.Sprintf("%s and %s are the same host — name each host once", hosts[j], hosts[i]),
					Hint: "for a second session on one host: hauntty spawn -s <session> --name <name>"}
			}
		}
	}
	first := map[string]string{}
	for i, n := range names {
		if n == "" {
			continue
		}
		if prev, ok := first[n]; ok {
			return &codedError{Code: "usage",
				Msg:  fmt.Sprintf("%s and %s both map to session name %q — name each host once (they may be the same machine), or connect them separately with their own --name", prev, hosts[i], n),
				Hint: fmt.Sprintf("hauntty connect %s --name %s", hosts[i], n+"-2")}
		}
		first[n] = hosts[i]
	}
	return nil
}

// sameHostTarget says whether two ssh targets name one host: user@ ignored,
// case and a trailing dot ignored, and a short name equal to the other's
// first label (node02 vs node02.infra.example). Two different FQDNs that share a
// first label are not the same host (the name check still catches them
// under --name).
func sameHostTarget(a, b string) bool {
	norm := func(t string) string {
		if i := strings.LastIndex(t, "@"); i >= 0 {
			t = t[i+1:]
		}
		return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(t)), ".")
	}
	ha, hb := norm(a), norm(b)
	if ha == "" || hb == "" {
		return false
	}
	if ha == hb {
		return true
	}
	if net.ParseIP(ha) != nil || net.ParseIP(hb) != nil {
		return false
	}
	short := func(h string) bool { return !strings.Contains(h, ".") }
	switch {
	case short(ha) && !short(hb):
		return strings.HasPrefix(hb, ha+".")
	case short(hb) && !short(ha):
		return strings.HasPrefix(ha, hb+".")
	}
	return false
}

// skewNoteDue says whether the version-skew note for this host is due for
// this caller (once an hour), and records that it is printed now.
func skewNoteDue(host string, now time.Time) bool {
	p := guideStamp("skew-" + autoPrefix() + "-" + censusLabel([]string{host}))
	if p == "" || stampFresh(p, now) {
		return false
	}
	touchStamp(p)
	return true
}

// formatConnectLine is a multi-host connect's one stdout line per target.
// The session ID and name were reported by the remote; see envlines.go.
func formatConnectLine(o *connectOutcome) (string, error) {
	sid, err := envSID(o.SID, "the daemon on "+o.Target)
	if err != nil {
		return "", err
	}
	line := ""
	if name := envName(o.Name, "the daemon on "+o.Target); name != "" {
		line = "HAUNTTY_NAME=" + name + " "
	}
	return line + fmt.Sprintf("HAUNTTY_SID=%s host=%s status=%s", sid, o.Target, o.Status), nil
}

// shortSkewNote is the one-line version-skew note (multi-host connect and
// --no-deploy): "" when the running daemon matches this client.
func shortSkewNote(st daemonState, host string, deploySkipped bool) string {
	if st.Version == "" || st.Version == VersionString() || sameCommit(st.Version, VersionString()) {
		return ""
	}
	note := fmt.Sprintf("note: %s daemon runs %s, client %s (%s)", host, shortVersion(st.Version), shortVersion(VersionString()), skewDirection(st.Version))
	switch {
	case compareVersions(st.Version, VersionString()) > 0:
		return note + " — update this client"
	case deploySkipped:
		return note + " — --no-deploy left the remote binary as is; restart when ready (ends its sessions): hauntty connect " + host + " --upgrade"
	}
	return note + fmt.Sprintf(" — the new binary runs only after a restart, which ends %d session(s): hauntty connect %s --upgrade", st.Sessions, host)
}

// daemonState is what a live daemon reports about itself on connect.
type daemonState struct {
	Name       string // primary session's name
	PrimarySID string
	Version    string // version of the binary the daemon is RUNNING
	Sessions   int
	All        []protocol.SessionInfo
}

// queryDaemon asks the (now-forwarded) daemon who it is. Works uniformly for
// fresh and reused daemons; fields are empty when the daemon predates them.
func queryDaemon(sockPath string) daemonState {
	var st daemonState
	conn, err := protocol.DialDaemon(sockPath)
	if err != nil {
		return st
	}
	defer conn.Close()
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
	if err != nil {
		return st
	}
	st.Version = resp.DaemonVersion
	st.Sessions = len(resp.Sessions)
	st.All = resp.Sessions
	for _, s := range resp.Sessions {
		if s.Primary {
			st.Name = s.Name
			st.PrimarySID = s.SID
		}
	}
	return st
}

// ensureNamedSession returns the SID of the session called name on the daemon
// behind sock, spawning it if no session has that name yet.
func ensureNamedSession(sock, name string, all []protocol.SessionInfo) (string, bool, error) {
	for _, s := range all {
		if s.Name == name {
			return s.SID, false, nil
		}
	}
	conn, err := protocol.DialDaemon(sock)
	if err != nil {
		return "", false, fmt.Errorf("spawn %s: %w", name, err)
	}
	defer conn.Close()
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpSpawn, Name: name})
	if err != nil {
		return "", false, fmt.Errorf("spawn %s: %w", name, err)
	}
	if resp.Op == protocol.OpError {
		return "", false, fmt.Errorf("spawn %s: %s", name, resp.Error)
	}
	return resp.SID, true, nil
}

// reportVersionSkew tells the caller when the RUNNING daemon is older than
// this client. Deploying a new binary does not change the code an already
// running daemon executes — only a restart does, and a restart destroys every
// session on that host, so it is never automatic. Returns true if skewed.
// deployed is false on the --sid path, which forwards without deploying.
func reportVersionSkew(st daemonState, host string, deployed bool) bool {
	if st.Version == "" || st.Version == VersionString() {
		return false
	}
	if sameCommit(st.Version, VersionString()) {
		fmt.Fprintf(os.Stderr, "note: this host's daemon is the same commit as this client (%s), only built at another time; no restart needed.\n", shortVersion(st.Version))
		return false
	}
	fmt.Fprintf(os.Stderr, "\nnote: this host's running daemon is %s; this client is %s (%s).\n", shortVersion(st.Version), shortVersion(VersionString()), skewDirection(st.Version))
	if compareVersions(st.Version, VersionString()) > 0 {
		fmt.Fprintf(os.Stderr, "      The daemon is newer than this client: --upgrade would downgrade it. Update this client instead.\n\n")
		return true
	}
	if deployed {
		fmt.Fprintf(os.Stderr, "      The new binary is deployed, but a running daemon keeps executing the old\n")
		fmt.Fprintf(os.Stderr, "      code until it restarts — and restarting ends all %d session(s) on this host.\n", st.Sessions)
	} else {
		fmt.Fprintf(os.Stderr, "      --sid deployed nothing; a restart would deploy and ends all %d session(s) on this host.\n", st.Sessions)
	}
	fmt.Fprintf(os.Stderr, "      To upgrade when you are ready:  hauntty connect %s --upgrade\n\n", host)
	return true
}

func init() {
	rootCmd.AddCommand(connectCmd)
}
