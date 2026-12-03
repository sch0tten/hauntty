package cli

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Fewer fixed calls.
//
// Connect inside the first real command: inventory, exec, kernel and wait
// take `--connect <host>[,<host>…] --name <X>` — create or reuse the
// sessions X-<host>, exactly as `hauntty connect <hosts> --name X` does and
// with the same lines printed first, then run as if `--each X-host1,X-host2`
// had been given. The known good flow's first fleet call is then connect,
// census and questions in ONE call.
//
// It names sessions by the caller's own prefix and nothing else: it creates
// or reuses X-<host>, and never touches a session of another name.

// connectFlags are --connect, --name and --once on a verb that takes --each
// (exec, inventory, kernel, wait), and what the call did with them. Each such
// verb's options hold a value of it, bound by bind; the front door fills one
// in from its targets.
type connectFlags struct {
	hosts string // --connect
	name  string // --name (beside --connect)
	once  bool   // --once: close what this call opened when it ends

	// quiet: the front door in the agent profile (hostConnect.quiet).
	quiet bool
	// json: the call prints one JSON document, so what the connect and
	// --once say goes to stderr (hostConnect.json).
	json bool
	// opened is what this call's --connect did, host by host: what --once
	// undoes when the call ends.
	opened []*connectOutcome
}

// connectOneFn connects one target; a variable so that tests need no host.
var connectOneFn = connectOne

// bind registers --connect / --name / --once on a verb that takes --each,
// bound to f. --once undoes the connect whatever the command returned: the
// command's RunE, which must be set first, is wrapped to do that, and the
// exit status stays the command's.
func (f *connectFlags) bind(c *cobra.Command) {
	c.Flags().StringVar(&f.hosts, "connect", "", "Connect first, in this same call: comma-separated hosts (user@host, or an ssh alias). Creates or reuses the sessions <name>-<host> — exactly what `hauntty connect <hosts> --name <name>` does — then runs as if --each <name>-<host>,… had been given. Needs --name")
	c.Flags().StringVar(&f.name, "name", "", "With --connect: the prefix of the sessions (yours: <name>-<host>)")
	c.Flags().BoolVar(&f.once, "once", false, "With --connect: one question, no follow-up — the sessions this call creates are closed when it ends, and a daemon it started is stopped unless another session uses it; sessions that already existed are left as they were. --name is then optional")
	if run := c.RunE; run != nil {
		c.RunE = func(cmd *cobra.Command, args []string) error {
			fl := cmd.Flags().Lookup("json")
			f.json = fl != nil && fl.Value.String() == "true"
			err := run(cmd, args)
			f.leaveNothing()
			return err
		}
	}
}

// onceName is the session prefix of a --once call that named none: its own,
// so that it can never be another caller's session — everything it connects
// to is then something it created, and closes.
func onceName() string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "once" + strconv.Itoa(os.Getpid())
	}
	return "once" + hex.EncodeToString(b[:])
}

// leaveNothing closes what this call's --connect opened (--once): a session
// it spawned is killed alone; a daemon it started is stopped — unless
// another session lives on it by now, which is then somebody's and stays. A
// session that already existed is not touched. One line says what was done.
func (f *connectFlags) leaveNothing() {
	opened := f.opened
	f.opened = nil
	if !f.once || len(opened) == 0 {
		return
	}
	nextHint = "" // nothing follows a one-shot
	var closed, left, closedSIDs []string
	for _, o := range opened {
		if o == nil || o.Status == "reused" {
			continue
		}
		name := firstNonEmpty(o.Name, o.SID)
		conn, err := protocol.DialDaemon(o.Sock)
		if err != nil {
			left = append(left, fmt.Sprintf("%s (cannot reach its daemon: %v)", name, err))
			continue
		}
		if o.Status == "started" {
			// The primary IS the daemon: stopping it ends every session there.
			lst, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
			var others []string
			if err == nil {
				for _, ses := range lst.Sessions {
					if ses.SID != o.SID {
						others = append(others, firstNonEmpty(ses.Name, ses.SID))
					}
				}
			}
			if err != nil || len(others) > 0 {
				why := fmt.Sprintf("%d other session(s) use the daemon this call started on %s: %s", len(others), o.Target, strings.Join(others, ", "))
				if err != nil {
					why = "its daemon did not answer: " + err.Error()
				}
				left = append(left, fmt.Sprintf("%s (%s)", name, why))
				conn.Close()
				continue
			}
		}
		resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpKill, SID: o.SID})
		conn.Close()
		switch {
		case err != nil:
			left = append(left, fmt.Sprintf("%s (%v)", name, err))
		case resp.Op == protocol.OpError:
			left = append(left, fmt.Sprintf("%s (%s)", name, resp.Error))
		default:
			closed = append(closed, name)
			closedSIDs = append(closedSIDs, o.SID)
		}
	}
	if len(closed) > 0 {
		onceReap(closedSIDs)
	}
	out := os.Stdout
	if f.json {
		out = os.Stderr
	}
	switch {
	case len(left) > 0:
		fmt.Fprintf(out, "# once: %d session(s) closed; left open: %s — close with: hauntty kill <name>\n", len(closed), strings.Join(left, "; "))
	case len(closed) > 0:
		fmt.Fprintf(out, "# once: %d session(s) opened and closed by this call, nothing left behind\n", len(closed))
	}
}

// onceReap removes the local sockets and forwarders of what was just
// closed — those sessions' and no other: a socket that is merely slow to
// answer may hold another agent's lease. A variable so that tests do not
// wait for a daemon to go.
var onceReap = func(sids []string) {
	time.Sleep(400 * time.Millisecond) // a daemon closes its socket ~100 ms after replying
	reapSIDs(sids)
}

// reapSIDs removes the socket and the ssh forwarder of each of these
// sessions whose daemon no longer answers. Nothing else is touched.
func reapSIDs(sids []string) {
	for _, sid := range sids {
		sock := protocol.SocketPath(sid)
		if !fileExists(sock) || !protocol.OwnedByCaller(sock) || socketAnswers(sock) {
			continue
		}
		_ = osguard.Remove(sock) // gone already, or refused outside a test run's own directory: nothing else to do
		killTunnel(sid)
		_ = forgetTarget(sid) // the record of a session that is gone; nothing to do if it cannot be updated
	}
}

// killTunnel ends the ssh forwarder of one session; a variable so that a
// test never looks for, or signals, a real process.
var killTunnel = sshx.KillTunnel

// plannedSessions is the --each value `--connect hosts --name X` will stand
// for, known BEFORE anything is connected — so that a call is validated as a
// whole first, and a typo in a query does not cost a connect.
func (f *connectFlags) plannedSessions(each, session string) (hosts []string, sessions string, err error) {
	usage := func(msg string) error { return &codedError{Code: "usage", Msg: msg} }
	if f.once {
		switch {
		case f.hosts == "":
			return nil, "", usage("--once closes what --connect opened when the call ends: add --connect <host>[,<host>…] (a session you already have is closed with: hauntty kill <name>)")
		case f.name == "":
			f.name = onceName()
		}
	}
	if f.hosts == "" {
		if f.name != "" {
			return nil, "", usage("--name names the sessions --connect creates: add --connect <host>[,<host>…] (to name sessions without running anything: hauntty connect <hosts> --name " + f.name + ")")
		}
		return nil, "", nil
	}
	switch {
	case f.name == "":
		return nil, "", usage("--connect creates or reuses sessions named <name>-<host>, so that they are yours and nobody else's: add --name <name>, e.g. --connect " + f.hosts + " --name x")
	case each != "" || session != "":
		return nil, "", usage("--connect makes the sessions and runs through them: drop --each / -s (or drop --connect, if the sessions exist: --each " + firstNonEmpty(each, session) + ")")
	}
	if err := daemon.ValidateName(f.name); err != nil {
		return nil, "", usage("--name: " + err.Error())
	}
	hosts = dedupeArgs(strings.FieldsFunc(f.hosts, func(r rune) bool { return r == ',' || r == ' ' }))
	if len(hosts) == 0 {
		return nil, "", usage("--connect needs at least one host: --connect hv1,hv2 --name x")
	}
	names := make([]string, len(hosts))
	for i, h := range hosts {
		if names[i], err = perHostName(f.name, h); err != nil {
			return nil, "", err
		}
	}
	if err := distinctSessionNames(hosts, names); err != nil {
		return nil, "", err
	}
	return hosts, strings.Join(names, ","), nil
}

// connectFirst connects the hosts (printing connect's own lines) and fails
// the call when one could not be: a census of half the fleet that looks
// whole is worse than no census.
func (f *connectFlags) connectFirst(hosts []string) error {
	if len(hosts) == 0 {
		return nil
	}
	connected, outs, err := connectHosts(hosts, hostConnect{prefix: f.name, noDeploy: envOn("HAUNTTY_NO_DEPLOY"), once: f.once, quiet: f.quiet, json: f.json})
	if f.once {
		f.opened = outs // what to undo, also when a host failed
	}
	if err != nil {
		return &codedError{Code: "connect_failed", Msg: fmt.Sprintf("--connect: %d of %d hosts could not be connected (above) — nothing else was run", len(hosts)-len(connected), len(hosts)),
			Hint: "fix the host (ssh <host> must work), or run it with the ones that connected: --connect " + strings.Join(connected, ",") + " --name " + f.name}
	}
	return nil
}

// ------------------------------------------------- unknown flag → nearest

// flowExamples is one working command per verb and flag of the known good
// flow: what an unknown-flag error offers.
var flowExamples = map[string]string{
	"exec --guests-only":  `hauntty exec --each x-a --guests --guests-only "uptime"`,
	"exec --guests":       `hauntty exec --each x-a,x-b --guests "uptime"`,
	"exec --on-ask":       `hauntty exec --on-ask 'unit x.service state=active' "systemctl disable --now x"`,
	"exec --on":           `hauntty exec --each x-a --on 'a/vm-{01,02}' "uptime"`,
	"exec --dry-run":      `hauntty exec --each x-a --guests --dry-run "uptime"`,
	"exec --per-machine":  `hauntty exec --each x-a,x-b --per-machine "uptime"`,
	"exec --connect":      `hauntty exec --connect a,b --name x "uptime"`,
	"exec":                `hauntty exec -s x-a "uptime"`,
	"inventory --ask":     `hauntty inventory --each x-a,x-b --guests --ask 'port tcp/22'`,
	"inventory --from":    `hauntty inventory --from last --ask 'count ctr>=3'`,
	"inventory --diff":    `hauntty inventory --each x-a,x-b --guests --diff`,
	"inventory --guests":  `hauntty inventory --each x-a,x-b --guests`,
	"inventory --connect": `hauntty inventory --connect a,b --name x --guests --ask 'port tcp/22'`,
	"inventory":           `hauntty inventory --each x-a,x-b --guests --ask 'port tcp/22'`,
	"kernel":              `hauntty kernel --each x-a,x-b --guests`,
	"wait":                `hauntty wait --each x-a --until 'curl -fsS localhost/health' -t 60s`,
	"connect":             `hauntty connect a b --name x`,
}

// flagNotes answer the flags agents looked for that do not exist because
// nothing needs them.
var flagNotes = func() map[string]string {
	saved := "a census is always saved, there is no flag for it: the first line's saved= names the file, and --from last (or --ask alone) reads it"
	m := map[string]string{}
	for _, f := range []string{"save", "out", "output", "o", "file", "save-to", "write"} {
		m["inventory "+f] = saved
	}
	for _, f := range []string{"hosts-only", "no-guests"} {
		m["exec "+f] = "without --guests a fan-out runs on the hosts only"
	}
	return m
}()

// unknownFlagError rewrites cobra's "unknown flag: --guest-only" into the
// nearest flags the verb does have and one command that works, so that the
// answer to a misspelt flag is not a --help look-up. Any other flag error is
// returned as it came.
func unknownFlagError(c *cobra.Command, err error) error {
	msg := err.Error()
	bad := ""
	switch {
	case strings.HasPrefix(msg, "unknown flag: "):
		bad = strings.TrimPrefix(msg, "unknown flag: ")
	case strings.HasPrefix(msg, "unknown shorthand flag: "):
		if i := strings.LastIndex(msg, " in -"); i >= 0 {
			bad = strings.TrimPrefix(msg[i:], " in ")
		}
	}
	if bad == "" {
		return err
	}
	want := strings.TrimLeft(strings.SplitN(bad, "=", 2)[0], "-")
	verb := c.Name()
	if note := flagNotes[verb+" "+want]; note != "" {
		// A flag for something that needs none.
		return &codedError{Code: "usage", Msg: "unknown flag " + bad + " — " + note, Hint: firstNonEmpty(flowExamples[verb], "hauntty "+verb+" --help")}
	}
	type cand struct {
		name string
		d    int
		raw  int
	}
	var cands []cand
	seen := map[string]bool{}
	visit := func(f *pflag.Flag) {
		if f.Hidden || seen[f.Name] {
			return
		}
		seen[f.Name] = true
		raw := editDistance(want, f.Name)
		d := raw
		if strings.Contains(f.Name, want) || strings.Contains(want, f.Name) {
			d = min(d, 2)
		}
		if d <= 3 && d < len(f.Name) {
			cands = append(cands, cand{f.Name, d, raw})
		}
	}
	c.Flags().VisitAll(visit)
	c.InheritedFlags().VisitAll(visit)
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].d != cands[j].d {
			return cands[i].d < cands[j].d
		}
		if cands[i].raw != cands[j].raw {
			return cands[i].raw < cands[j].raw
		}
		return cands[i].name < cands[j].name
	})
	out := &codedError{Code: "usage", Msg: "unknown flag " + bad + " — " + verb + " has no such flag"}
	if len(cands) > 0 {
		if len(cands) > 3 {
			cands = cands[:3]
		}
		names := make([]string, len(cands))
		for i, x := range cands {
			names[i] = "--" + x.name
		}
		out.Msg = "unknown flag " + bad + " — did you mean " + strings.Join(names, " or ") + "?"
		out.Hint = flowExamples[verb+" "+names[0]]
	}
	if out.Hint == "" {
		out.Hint = firstNonEmpty(flowExamples[verb], "hauntty "+c.CommandPath()[len(c.Root().Name()):]+" --help")
		out.Hint = strings.Replace(out.Hint, "hauntty  ", "hauntty ", 1)
	}
	return out
}

// ----------------------------------------------------- the guide, offered

// guideStampTTL: a guide read (or offered) this recently is not offered again.
const guideStampTTL = time.Hour

func guideStamp(name string) string {
	dir, err := stateDir() // the client's state directory (paths.go)
	if err != nil {
		return ""
	}
	return filepath.Join(dir, name)
}

func stampFresh(path string, now time.Time) bool {
	fi, err := os.Stat(path)
	return path != "" && err == nil && now.Sub(fi.ModTime()) < guideStampTTL
}

func touchStamp(path string) {
	if path == "" {
		return
	}
	// A stamp that cannot be written only means the guide is offered again.
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.WriteFile(path, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// noteGuideRead records that this user printed a guide just now.
func noteGuideRead() { touchStamp(guideStamp("guide-read")) }

// guideOffer is the line that offers the guide — the rules are one screen,
// and an agent should not have to hunt for them: the first hauntty command
// of a session that is not `guide` ends with it, unless a guide was printed
// (or already offered) by this user in the last hour.
func guideOffer(now time.Time) string {
	read, offered := guideStamp("guide-read"), guideStamp("guide-offered")
	if read == "" || stampFresh(read, now) || stampFresh(offered, now) {
		return ""
	}
	touchStamp(offered)
	return "hauntty guide   (the rules of this build; read it once)"
}

// onceLabel is the census label of a one-shot: by host, not by the session
// names of this one call, so that one-shots of the same hosts share a
// baseline to --diff against.
func onceLabel(hosts string) string {
	var refs []string
	for _, h := range dedupeArgs(strings.FieldsFunc(hosts, func(r rune) bool { return r == ',' || r == ' ' })) {
		if n, err := perHostName("once", h); err == nil {
			refs = append(refs, n)
		}
	}
	return censusLabel(refs)
}

// editDistance is the Levenshtein distance between a and b, in bytes.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
