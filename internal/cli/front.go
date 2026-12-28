package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/sys/unix"
)

// One front door (ADR-0010 §14).
//
// `hauntty ask <targets> '<query>'…` and `hauntty run <targets> '<command>'`:
// the caller states the request — which machines, what question or which
// command — and hauntty picks the route. The targets are first resolved to
// an EXPLICIT list of machines, host by host, through the session this
// client bound for each host (frontresolve.go); whatever the call prints is
// computed from that one list.

// ----------------------------------------------------------------- caller

// callerID identifies who is calling, once per invocation: HAUNTTY_CALLER
// if set, else the agent harness's session id, else the terminal's session.
func callerID() string {
	if v := strings.TrimSpace(os.Getenv("HAUNTTY_CALLER")); v != "" {
		return v
	}
	for _, k := range harnessNames(harnessCaller) {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	if sid, err := unix.Getsid(0); err == nil && sid > 0 {
		return "tty-session-" + strconv.Itoa(sid)
	}
	return "ppid-" + strconv.Itoa(os.Getppid())
}

// autoPrefix is the prefix of the sessions the front door opens for this
// caller: auto-<8 hex of the caller id's hash>. "My session on that host" is
// then auto-<…>-<host>, found without the caller naming anything, and two
// callers never share one.
func autoPrefix() string { return autoPrefixOf(callerID()) }

// autoPrefixOf is the auto prefix of the caller with that id.
func autoPrefixOf(caller string) string {
	sum := sha256.Sum256([]byte(caller))
	return "auto-" + hex.EncodeToString(sum[:4])
}

// ---------------------------------------------------------------- targets

// frontHost is what is wanted on one host.
type frontHost struct {
	Host   string   // as given: an ssh name, or a live session's name (@name)
	Label  string   // the host's short name (what names the caller's session there)
	Whole  bool     // the host itself is a target
	Guests []string // guests by name, taken literally
	Globs  []string // guests by pattern, matched as --vm-match matches (path.Match)
}

// frontTargets is a parsed target list.
type frontTargets struct {
	Hosts []*frontHost
	// Queries are the queries of the answers ({{a3}}) the targets came
	// from: what a bare --verify checks.
	Queries []string
}

var (
	answerTargetRE = regexp.MustCompile(`^\{\{\s*(a\d+)(?:\.(\d+))?\s*\}\}$`)
	changeTargetRE = regexp.MustCompile(`^\{\{\s*(c\d+)(?:\.([a-z][a-z.]*))?\s*\}\}$`)
	hostTokenRE    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@:-]*$`)
	labelTokenRE   = regexp.MustCompile(`^\[[A-Za-z]\d+(\.\d+)?\]$`)
)

// splitTargets cuts a target argument at spaces and commas that are not
// inside braces: hv1/vm-{001,002},web01 is two targets.
func splitTargets(args []string) []string {
	var out []string
	for _, a := range args {
		depth, start := 0, 0
		flush := func(end int) {
			if t := strings.TrimSpace(a[start:end]); t != "" {
				out = append(out, t)
			}
		}
		for i := 0; i < len(a); i++ {
			switch c := a[i]; {
			case c == '{':
				depth++
			case c == '}' && depth > 0:
				depth--
			case (c == ',' || c == ' ' || c == '\n' || c == '\t') && depth == 0:
				flush(i)
				start = i + 1
			}
		}
		flush(len(a))
	}
	return out
}

// handleTargets resolves an answer handle used as a target: the caller's
// own answer, no older than maxAge, its machines with the target that
// reached each host.
type handleTargets func(name string) (rec handleRecord, err error)

// myAnswer is the handleTargets of the front door: this caller's answers
// and changes, no older than maxAge.
func myAnswer(maxAge time.Duration) handleTargets {
	return func(name string) (handleRecord, error) {
		rec, err := myHandle(name)
		if err != nil {
			return rec, &codedError{Code: "usage", Msg: "target " + err.Error(),
				Hint: "a target is an answer of yours: '{{aN}}' (its machines) or '{{aN.M}}' (the machines of its line [aN.M]); or a change of yours: '{{cN}}' (the machines it changed), '{{cN.failed}}', '{{cN.unchanged}}', '{{cN.u}}' — hauntty inventory --handles lists yours"}
		}
		switch {
		case rec.Answer == nil && rec.Change == nil:
			return rec, &codedError{Code: "usage", Msg: fmt.Sprintf("target {{%s}}: its record is empty", name)}
		case rec.Answer != nil && rec.Answer.Error != "":
			return rec, &codedError{Code: "usage", Msg: fmt.Sprintf("target {{%s}}: that query was not answered (%s)", name, rec.Answer.Error)}
		}
		if age, ok := rec.age(time.Now()); !ok || age > maxAge {
			return rec, &codedError{Code: "census_stale", Msg: fmt.Sprintf("target {{%s}}: the census behind it (taken=%s) is older than %s, so it cannot choose machines: the fleet may have changed", name, firstNonEmpty(rec.Taken, "unknown"), maxAge),
				Hint: "ask the question again (hauntty ask <targets> '<query>'), then use its new handle, '{{aN}}' or '{{aN.M}}'"}
		}
		return rec, nil
	}
}

// parseTargets reads targets in the one grammar both verbs share: a host as
// ssh knows it (web01), one of your sessions (@name), a guest (hv1/vm-014),
// a folded or ranged form (hv1/vm-{001-050}), a pattern over a host's guests
// (hv1/*, hv1/web-*, hv1/vm-0[12]?), or an answer of yours ({{a3}}). The
// machines of an answer are taken literally: a domain named web* is that
// domain, never a pattern.
func parseTargets(args []string, handles handleTargets) (*frontTargets, error) {
	p := &targetParser{ft: &frontTargets{}, handles: handles}
	for _, tok := range splitTargets(args) {
		if err := p.add(tok); err != nil {
			return nil, err
		}
		if p.clash != nil {
			return nil, p.clash
		}
	}
	if len(p.ft.Hosts) == 0 {
		return nil, &codedError{Code: "usage", Msg: "no target: name the machines first", Hint: "hauntty ask web01 'port tcp/*'   ·   hauntty run hv1/vm-{001-050} --read-only 'uptime'"}
	}
	return p.ft, nil
}

// targetParser is the state of one parseTargets call.
type targetParser struct {
	ft      *frontTargets
	handles handleTargets
	clash   error // two targets that would share one session of yours
}

// host is the target host of that name, added on first use.
func (p *targetParser) host(name string) *frontHost {
	label := hostLabel(name)
	full := normHost(name[strings.LastIndex(name, "@")+1:])
	for _, h := range p.ft.Hosts {
		if h.Label != label {
			continue
		}
		// One label is one session of yours (auto-…-<label>): the same
		// host written short and in full is that session; two different
		// full names, or two accounts, would share it, and are refused.
		hFull := normHost(h.Host[strings.LastIndex(h.Host, "@")+1:])
		hu, nu := userOf(h.Host), userOf(name)
		if sameHostName(hFull, full) && strings.HasPrefix(h.Host, "@") == strings.HasPrefix(name, "@") && (hu == nu || hu == "" || nu == "") {
			return h
		}
		if p.clash == nil {
			p.clash = &codedError{Code: "usage", Msg: fmt.Sprintf("targets %q and %q would share your session %q on a host of that name: one call cannot hold both — run them in two calls", h.Host, name, label)}
		}
	}
	h := &frontHost{Host: name, Label: label}
	p.ft.Hosts = append(p.ft.Hosts, h)
	return h
}

// badTarget refuses the target tok, saying why and what a target is.
func badTarget(tok, why string) error {
	return &codedError{Code: "usage", Msg: fmt.Sprintf("target %q: %s", tok, why),
		Hint: "a target is a host (web01), a guest (hv1/vm-014), several guests (hv1/vm-{001-050}, hv1/*, hv1/web-*), one of your sessions (@name), an answer of yours ({{a3}}, or its line {{a3.2}}), or a change of yours ({{c1}}, {{c1.failed}}); separate them with spaces or commas"}
}

// addTargetGuest adds a guest name, or a pattern when glob, to fh once.
func addTargetGuest(fh *frontHost, name string, glob bool) {
	switch {
	case glob && !slices.Contains(fh.Globs, name):
		fh.Globs = append(fh.Globs, name)
	case !glob && !slices.Contains(fh.Guests, name):
		fh.Guests = append(fh.Guests, name)
	}
}

// add reads one target token.
func (p *targetParser) add(tok string) error {
	if m := answerTargetRE.FindStringSubmatch(tok); m != nil {
		return p.addAnswer(tok, m)
	}
	if m := changeTargetRE.FindStringSubmatch(tok); m != nil {
		return p.addChange(tok, m)
	}
	if strings.Contains(tok, "{{") || labelTokenRE.MatchString(tok) {
		return badTarget(tok, "only an answer of yours ({{aN}}, one of its lines {{aN.M}}) or a change of yours ({{cN}}, {{cN.failed}}, {{cN.unchanged}}, {{cN.u}}) is a target — a set label ([S3], [r1]) belongs to one output, and a query is not a list of machines")
	}
	h, guest, isGuest := strings.Cut(tok, "/")
	switch {
	case h == "*" || strings.ContainsAny(h, "*?[{"):
		return &hostPatternError{tok: tok, hosts: expandHostPattern(h), guest: guest, isGuest: isGuest}
	case !hostTokenRE.MatchString(strings.TrimPrefix(h, "@")):
		return badTarget(tok, "not a host name")
	case !isGuest:
		p.host(h).Whole = true
		return nil
	case guest == "" || strings.Contains(guest, "/"):
		return badTarget(tok, "a guest is <host>/<guest>")
	}
	names, err := census.ExpandMachines(guest)
	if err != nil || len(names) == 0 {
		return badTarget(tok, "the guest part does not read as a name, a folded list or a pattern")
	}
	fh := p.host(h)
	for _, n := range names {
		glob := strings.ContainsAny(n, "*?[")
		if glob {
			if _, err := daemon.CleanVMMatch([]string{n}); err != nil {
				return badTarget(tok, fmt.Sprintf("%q is not a pattern --vm-match reads (*, ?, [a-z])", n))
			}
		}
		addTargetGuest(fh, n, glob)
	}
	return nil
}

// addAnswer reads an answer handle, {{aN}} or {{aN.M}} (m: its
// answerTargetRE submatches), into the machines it names.
func (p *targetParser) addAnswer(tok string, m []string) error {
	if p.handles == nil {
		return badTarget(tok, "an answer handle chooses machines only where a change or a question names its targets (ask, run, fill)")
	}
	rec, err := p.handles(m[1])
	if err != nil {
		return err
	}
	if !slices.Contains(p.ft.Queries, rec.Answer.Query) {
		p.ft.Queries = append(p.ft.Queries, rec.Answer.Query)
	}
	machines := answerMachines(*rec.Answer)
	if m[2] != "" {
		// One line of the answer, [a3.2]: the machines on that line.
		k, _ := strconv.Atoi(m[2])
		if k < 1 || k > len(rec.Answer.Answers) || len(rec.Answer.Answers) < 2 {
			return &codedError{Code: "usage", Msg: fmt.Sprintf("target %s: your answer [%s] has no line %d (it has %d)", tok, m[1], k, max(len(rec.Answer.Answers), 1)),
				Hint: fmt.Sprintf("'{{%s}}' is every machine of the answer; '{{%s.<n>}}' the machines of its line [%s.<n>]", m[1], m[1], m[1])}
		}
		machines = rec.Answer.Answers[k-1].Machines
	}
	return p.addMachines(tok, rec, machines)
}

// addChange reads a change of the caller's, {{cN}} or {{cN.<list>}} (m: its
// changeTargetRE submatches), into the machines of that list.
func (p *targetParser) addChange(tok string, m []string) error {
	if p.handles == nil {
		return badTarget(tok, "a change of yours chooses machines only where a change or a question names its targets (ask, run, fill)")
	}
	rec, err := p.handles(m[1])
	if err != nil {
		return err
	}
	if rec.Change == nil {
		return badTarget(tok, "it names an answer: an answer is {{aN}}")
	}
	machines, ok := rec.Change.list(m[2])
	if !ok {
		return &codedError{Code: "usage", Msg: fmt.Sprintf("target %s: %q is not a list of machines of the change [%s]", tok, m[2], m[1]),
			Hint: fmt.Sprintf("'{{%[1]s}}' the machines it changed, '{{%[1]s.failed}}' where it failed or did not run, '{{%[1]s.unchanged}}', '{{%[1]s.u}}' the ones not read before or after", m[1])}
	}
	if rec.Change.Query != "" && !slices.Contains(p.ft.Queries, rec.Change.Query) {
		p.ft.Queries = append(p.ft.Queries, rec.Change.Query)
	}
	return p.addMachines(tok, rec, machines)
}

// addMachines adds the machines a handle names, each through the target
// that reached its host when the handle was made.
func (p *targetParser) addMachines(tok string, rec handleRecord, machines []string) error {
	if len(machines) == 0 {
		return &codedError{Code: "no_targets", Msg: fmt.Sprintf("target %s names no machine: nothing to do", tok)}
	}
	for _, mp := range machines {
		root, guest, isGuest := strings.Cut(mp, "/")
		via := rec.Hosts[root]
		switch {
		case via == "":
			return badTarget(tok, fmt.Sprintf("its machine %s was not reached through a target of yours (an offline census): name the machines", mp))
		case strings.Contains(guest, "/"):
			return badTarget(tok, fmt.Sprintf("its machine %s is a guest inside a guest, which a target does not reach", mp))
		case !isGuest:
			p.host(via).Whole = true
		default:
			addTargetGuest(p.host(via), guest, false)
		}
	}
	return nil
}

// hostPatternError refuses a pattern in a target's host part. Its remedy is
// the caller's own line with the hosts written out, when the pattern is a
// small class or brace list (frontBegin writes it).
type hostPatternError struct {
	tok     string
	hosts   []string // what the host pattern expands to (nil: it does not)
	guest   string
	isGuest bool
}

func (e *hostPatternError) Error() string {
	return fmt.Sprintf("usage: target %q: the host part is a name, not a pattern — \"every host\" has to be said by naming them (a change to everything must name what everything is)", e.tok)
}

// targets is the token with the hosts written out, each with its guest part
// as typed.
func (e *hostPatternError) targets() []string {
	var out []string
	for _, h := range e.hosts {
		if e.isGuest {
			h += "/" + e.guest
		}
		out = append(out, h)
	}
	return out
}

// expandHostPattern writes out a host pattern that is one [class] or one
// {brace list} (no *, no ?): at most 8 names, else nil.
func expandHostPattern(h string) []string {
	if strings.ContainsAny(h, "*?") || strings.Count(h, "[")+strings.Count(h, "{") != 1 {
		return nil
	}
	var out []string
	if i := strings.IndexByte(h, '['); i >= 0 {
		j := strings.IndexByte(h, ']')
		if j < i+2 {
			return nil
		}
		class := h[i+1 : j]
		for k := 0; k < len(class); k++ {
			lo, hi := class[k], class[k]
			if k+2 < len(class) && class[k+1] == '-' {
				hi, k = class[k+2], k+2
			}
			for c := lo; c <= hi && len(out) <= 8; c++ {
				out = append(out, h[:i]+string(c)+h[j+1:])
			}
		}
	} else {
		i, j := strings.IndexByte(h, '{'), strings.IndexByte(h, '}')
		if j < i {
			return nil
		}
		ms, err := census.ExpandMachines(h[:j+1])
		if err != nil {
			return nil
		}
		for _, m := range ms {
			out = append(out, m+h[j+1:])
		}
	}
	if len(out) == 0 || len(out) > 8 {
		return nil
	}
	for _, n := range out {
		if !hostTokenRE.MatchString(strings.TrimPrefix(n, "@")) {
			return nil
		}
	}
	return out
}

// frontRetry, set by each front-door verb, writes the caller's own line
// with other targets: what a refusal offers as the corrected call.
// Per-invocation state, like the output state in agentout.go.
var frontRetry func(targets []string) string

// retryLine is the caller's line with these targets, when it is short enough
// to be a remedy ("" otherwise).
func retryLine(targets []string) string {
	if frontRetry == nil || len(targets) == 0 {
		return ""
	}
	if l := frontRetry(targets); len(l) <= 400 {
		return l
	}
	return ""
}

// quoteAll quotes each argument for a shell.
func quoteAll(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

// looksLikeTargets says whether an argument with spaces is a list of targets
// (hv1/vm-001 hv1/vm-002), not a command.
func looksLikeTargets(a string) bool {
	for _, t := range splitTargets([]string{a}) {
		if strings.HasPrefix(t, "-") || !strings.Contains(t, "/") && !strings.HasPrefix(t, "@") && !strings.HasPrefix(t, "{{") {
			return false
		}
	}
	return true
}

// isBareWord: a target that is only a short name — no user, no domain, no
// address, no guest, not a session or an answer.
func isBareWord(t string) bool {
	return hostTokenRE.MatchString(t) && !strings.ContainsAny(t, "@.:/") && !strings.HasPrefix(t, "{{")
}

// knownHost says whether a bare word names a host this caller has: a
// session of theirs on it, a forward this client recorded for it, or an
// ssh configuration entry.
func knownHost(w string) bool {
	if liveSession(autoPrefix() + "-" + hostLabel(w)) {
		return true
	}
	if st, err := loadState(); err == nil && st != nil {
		for _, d := range st.Daemons {
			if d != nil && sameHostName(targetHostPart(d.Target), w) {
				return true
			}
		}
	}
	return sshConfigNames(w)
}

// sshConfigNames says whether ~/.ssh/config has a Host entry of that exact
// name (patterns are not expanded: a wildcard entry knows no host).
func sshConfigNames(w string) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(raw), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || !strings.EqualFold(f[0], "host") {
			continue
		}
		for _, n := range f[1:] {
			if strings.EqualFold(n, w) {
				return true
			}
		}
	}
	return false
}

// userOf is the user part of user@host ("" when there is none).
func userOf(tok string) string {
	if i := strings.LastIndex(tok, "@"); i > 0 {
		return tok[:i]
	}
	return ""
}

// String is the targets in their canonical form: what parseTargets reads
// back to the same targets.
// key names a set of targets whatever the order they were typed in: what
// a saved census and a baseline are recorded under.
func (ft *frontTargets) key() string {
	toks := strings.Fields(ft.String())
	sort.Strings(toks)
	return strings.Join(toks, " ")
}

// quoted is the canonical targets, each quoted for a shell: what a remedy
// or a next step writes, so that a pattern reaches hauntty as typed.
func (ft *frontTargets) quoted() string {
	toks := strings.Fields(ft.String())
	for i, t := range toks {
		toks[i] = shellQuote(t)
	}
	return strings.Join(toks, " ")
}

func (ft *frontTargets) String() string {
	var out []string
	for _, h := range ft.Hosts {
		if h.Whole {
			out = append(out, h.Host)
		}
		var paths []string
		for _, g := range h.Guests {
			paths = append(paths, h.Host+"/"+g)
		}
		if len(paths) > 0 {
			census.SortMachines(paths)
			out = append(out, census.RangedList(paths, false))
		}
		for _, g := range h.Globs {
			out = append(out, h.Host+"/"+g)
		}
	}
	return strings.Join(out, " ")
}

// count is how many machines are named (a pattern counts as many).
func (ft *frontTargets) count() int {
	n := 0
	for _, h := range ft.Hosts {
		if h.Whole {
			n++
		}
		n += len(h.Guests) + 2*len(h.Globs)
	}
	return n
}

// --------------------------------------------------------------- sessions

// frontOptions are the flags of the front-door verbs (ask, run, gc,
// baseline, changed), and what the call connected. Each verb binds the
// flags it takes to a value of its own; fill takes the front door with a
// zero value.
type frontOptions struct {
	once      bool          // --once
	idle      time.Duration // --idle
	hostsFile string        // --hosts-file
	maxAge    time.Duration // ask: --max-age
	readOnly  bool          // run: --read-only
	change    bool          // run: --change
	verify    string        // run: --verify
	dryRun    bool          // run: --dry-run
	json      bool          // ask, changed: --json
	level     string        // ask: --level
	all       bool          // ask: --all
	keys      bool          // ask: --keys
	// typed: run's targets name no answer or change of the caller's
	// ({{a3}}, {{c1}}): machines typed by hand (a note when an answer of
	// the caller's names exactly them, teach.go).
	typed bool

	// scope is --guest-parallel (ask, run, changed): the guests in flight per
	// hypervisor, in a census and in a run. Guests are named in the targets,
	// so --vm-match is not bound.
	scope guestScopeFlags
	// timeoutSet: run's -t was given, so no default chooses the deadline.
	timeoutSet bool
	// retryTimeout, when set, is the -t the caller's line is offered again
	// with (frontRetry): the call that waits longer.
	retryTimeout time.Duration

	// exec is what run hands the command to: the flags it shares with exec
	// (--script, --stdin-file, -t, --cwd, --json and the views of a
	// fan-out) are bound to it, and exec's own defaults hold for the rest.
	exec *execOptions

	// connect is what this call's targets connected (frontConnect), and
	// what --once undoes when the call ends.
	connect connectFlags

	// flags are the verb's own flags, to tell a value given from the
	// default: --idle 0 and --max-age 0 are values, not "use the default".
	flags *pflag.FlagSet
}

const (
	frontIdleDefault   = 15 * time.Minute
	frontMaxAgeDefault = 5 * time.Minute
)

// idleLimit is --idle when it was given (0: every auto session of the
// caller), else HAUNTTY_AUTO_IDLE when it is a positive duration, else 15m.
func (o *frontOptions) idleLimit() time.Duration {
	if o.given("idle") {
		return o.idle
	}
	if d, err := time.ParseDuration(os.Getenv("HAUNTTY_AUTO_IDLE")); err == nil && d > 0 {
		return d
	}
	return frontIdleDefault
}

// savedMaxAge is how old a saved census ask may answer from: --max-age when
// it was given (0: none, always collect), else 5m.
func (o *frontOptions) savedMaxAge() time.Duration {
	if o.given("max-age") {
		return o.maxAge
	}
	return frontMaxAgeDefault
}

// given says whether the flag of that name was on the command line.
func (o *frontOptions) given(name string) bool {
	return o.flags != nil && o.flags.Changed(name)
}

// sweepIdle closes the caller's own auto sessions that have been idle for
// longer than the limit — and nobody else's: a session is this caller's only
// by its name, auto-<this caller>-…. A primary with other sessions on its
// daemon is left (stopping it would end them). Client-side: list and kill.
func sweepIdle(limit time.Duration, now time.Time) (closed []string) {
	socks, _ := filepath.Glob(protocol.SocketGlob())
	prefix := autoPrefix() + "-"
	perDaemon := map[string]int{}
	cands := listAllDaemons(socks)
	for _, c := range cands {
		perDaemon[c.Sock]++
	}
	for _, c := range cands {
		if !strings.HasPrefix(c.Info.Name, prefix) || c.Info.RunningSeq > 0 || !boundHere(c) {
			continue // not this caller's — or not bound on this client, whatever its name says
		}
		last, err := time.Parse(time.RFC3339, c.Info.LastActive)
		if err != nil || now.Sub(last) < limit {
			continue
		}
		if c.Info.Primary && perDaemon[c.Sock] > 1 {
			continue
		}
		conn, err := protocol.DialDaemon(c.Sock)
		if err != nil {
			continue
		}
		resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpKill, SID: c.Info.SID})
		conn.Close()
		if err == nil && resp.Op != protocol.OpError {
			closed = append(closed, c.Info.Name)
		}
	}
	return closed
}

// liveSession reports whether a token names a live session bound on this
// client (naming a session is the caller's own decision).
func liveSession(name string) bool {
	socks, _ := filepath.Glob(protocol.SocketGlob())
	for _, c := range listAllDaemons(socks) {
		if c.Info.Name == name && boundHere(c) {
			return true
		}
	}
	return false
}

// boundHere says whether a session a daemon lists is bound on this client
// (bindings.go): its name or ID was recorded through the socket it is listed
// on. A daemon's own report of a name selects nothing.
func boundHere(c sessionCandidate) bool {
	psid := socketSID(c.Sock)
	d := bindingOf(psid)
	if d == nil {
		return false
	}
	return c.Info.SID == psid || containsString(d.SIDs, c.Info.SID) || c.Info.Name != "" && d.Names[c.Info.Name] != ""
}

// frontSessions routes the targets' hosts: either every host token is a live
// session's name (those sessions are used as they are), or the hosts are
// connected — the caller's own auto-<id>-<host> sessions, reused when they
// live, opened when they do not. It returns the sessions, or the hosts to
// connect and the prefix of their sessions.
func frontSessions(ft *frontTargets) (each, connect, prefix string, err error) {
	// A target is one of YOUR sessions only when it says so: written @name,
	// or named with your own auto prefix. A bare name is a host, even when
	// some session happens to carry that name — it may be another caller's,
	// on another host.
	mine := autoPrefix() + "-"
	live := 0
	names := make([]string, len(ft.Hosts))
	for i, h := range ft.Hosts {
		name := strings.TrimPrefix(h.Host, "@")
		names[i] = name
		switch {
		case strings.HasPrefix(h.Host, "@"):
			if !liveSession(name) {
				return "", "", "", &codedError{Code: "session_not_found", Msg: fmt.Sprintf("target %s: no live session of yours is named %s", h.Host, name),
					Hint: "hauntty list   (or name the host, without @: hauntty opens your own session on it)"}
			}
			live++
		case strings.HasPrefix(name, mine) && liveSession(name):
			live++
		}
	}
	switch {
	case live == len(ft.Hosts):
		return strings.Join(names, ","), "", "", nil
	case live > 0:
		return "", "", "", &codedError{Code: "usage", Msg: "the targets mix session names and hosts: name hosts (hauntty opens and reuses your own sessions) or sessions (@name), not both"}
	}
	return "", strings.Join(names, ","), autoPrefix(), nil
}

// frontBegin is what every front-door call does first: read the targets
// (also from --hosts-file) and close the caller's idle auto sessions. An
// answer handle among the targets is held to maxAge.
func (o *frontOptions) frontBegin(targetArgs []string, maxAge time.Duration) (*frontTargets, error) {
	if o.hostsFile != "" {
		raw, err := os.ReadFile(o.hostsFile)
		if err != nil {
			return nil, err
		}
		for _, l := range strings.Split(string(raw), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				targetArgs = append(targetArgs, l)
			}
		}
	}
	ft, err := parseTargets(targetArgs, myAnswer(maxAge))
	var hp *hostPatternError
	if errors.As(err, &hp) {
		ce := &codedError{Code: "usage", Msg: strings.TrimPrefix(hp.Error(), "usage: "),
			Hint: "name each host: one target per host, e.g. hv2/<guests> hv3/<guests>"}
		if hp.hosts != nil {
			var rewritten []string
			for _, a := range splitTargets(targetArgs) {
				if a == hp.tok {
					rewritten = append(rewritten, hp.targets()...)
					continue
				}
				rewritten = append(rewritten, a)
			}
			if l := retryLine(rewritten); l != "" {
				ce.Hint = l
			}
		}
		return nil, ce
	}
	if err != nil {
		return nil, err
	}
	sweepIdle(o.idleLimit(), time.Now())
	return ft, nil
}

// bindTargetFlags binds the flags of a front-door verb that takes targets
// (ask, run) to o.
func (o *frontOptions) bindTargetFlags(fs *pflag.FlagSet) {
	o.flags = fs
	fs.BoolVar(&o.once, "once", false, "One request, no follow-up: the sessions this call opens are closed when it ends, and nothing is saved (a session that existed is left as it was)")
	fs.DurationVar(&o.idle, "idle", 0, "First close your own auto sessions idle for longer than this; 0 closes every one of yours (default HAUNTTY_AUTO_IDLE, else 15m)")
	fs.StringVar(&o.hostsFile, "hosts-file", "", "Read (more) targets from a file, one or several per line")
	o.scope.bindParallel(fs)
}

// namesGuests says whether the targets name a guest (a name or a pattern).
func (ft *frontTargets) namesGuests() bool {
	for _, h := range ft.Hosts {
		if len(h.Guests)+len(h.Globs) > 0 {
			return true
		}
	}
	return false
}

// checkScope refuses --guest-parallel on targets that name no guest (it
// would bound nothing, and read as applied) and a value outside its range,
// before anything connects.
func (o *frontOptions) checkScope(ft *frontTargets) error {
	if err := o.scope.needsGuests(ft.namesGuests(), "name guests among the targets (hv1/*, hv1/vm-{001-050})"); err != nil {
		return err
	}
	_, err := o.scope.scope()
	return err
}

// ------------------------------------------------------------------- ask

// newAskCmd is `hauntty ask`, its flags bound to o.
func newAskCmd(o *frontOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ask <targets> '<query>' ['<query>' …]",
		Short: "Ask a question about machines: hauntty decides whether a saved census answers or one is taken, and through which sessions",
		Long: `Ask about machines. You state which machines and what; hauntty picks the
route — your own session on each host (opened, named and reused for you), the
guest agent for a VM, your saved census when it is fresh and was taken on
the same targets or on more (then the header says from=<its targets>, and
only the machines asked about are in the answer), a census taken now when
it is not.

  hauntty ask web01 'port tcp/*'                                one host
  hauntty ask web01 --once 'port tcp/*'                         …and leave nothing behind
  hauntty ask 'hv1/*' 'hv2/*' 'unit state=failed' 'count ctr>=3' 'not port tcp/22'
  hauntty ask 'hv1/web-*' 'pkg openssl version<3.0.13'          a question collects what it needs

Targets (first, in any number): a host as ssh knows it · a guest hv1/vm-014 ·
hv1/vm-{001-050} · hv1/* (every guest of hv1) · hv1/web-* · hv1/vm-0[12]? ·
one of your sessions, @name · an answer of yours, '{{a3}}' (no older than
15m, as on run) · a change of yours, '{{c1}}' or '{{c1.failed}}'. The
targets are resolved to machines first: a pattern that matches no guest of
its host is an error, and a guest that cannot be read is named on every
answer, never dropped. A guest target is about that guest only; a host is
in an answer only when it is a target.

Everything after the targets that starts with a kind (port, unit, ctr,
count, pkg, vm, kerr, machine, health, gpu, svc, blind, not) is a query: the
grammar of 'hauntty inventory --ask'. 'hauntty ask --keys' prints every kind
and its keys (about 1 KiB, no target, nothing contacted).

A question that cannot be answered as written (a kind or key that does not
exist, a token out of place, a fact the census was not taken with) is
reported where its answer would be, under its handle, with what to run
instead; the other questions of the call are answered, and the exit status
is 2. A call in which no question can be answered is refused before any
machine is contacted.

--guest-parallel bounds the guests in flight per hypervisor. There is no
-t: each guest of the census is bounded by the census's own limits (each
agent call, each command of the probe, the guest's whole census), and a
guest past them is named unread with the reason.

The header says where the answer came from: source=saved (no machine was
contacted) or source=collected. Answers name the machines that satisfy them
after "on:"; the unread line names the ones that were not read, with the
reason — never count those as clean. In the agent profile an answer is ask
v2: "[u1] unread …" once per call, then each question ("N of M read") and its
lines, rarest first, each the thing's identity and the keys asked (--all:
every field, the ask v1 text). Each answer has a handle ([a1]; [a1.2] its
2nd line as printed) for 'hauntty run' and 'hauntty fill'.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if o.keys {
				return nil
			}
			return cobra.MinimumNArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.keys {
				// Read from the registry: no target, nothing contacted. The
				// card is lines only: --json beside it is refused, not ignored.
				if o.json {
					return &codedError{Code: "usage", Msg: "--keys has no JSON form: the card is lines (hauntty ask --keys, about 1 KiB)"}
				}
				census.WriteAskCard(os.Stdout)
				return nil
			}
			targets, queries := splitTargetsAndQueries(args)
			if err := targetsBeforeQueries(targets, queries, o.json); err != nil {
				return err
			}
			frontRetry = func(ts []string) string { return "hauntty ask " + quoteAll(ts) + " " + quoteAll(queries) }
			ft, err := o.frontBegin(targets, fanMaxAgeDefault)
			if err != nil {
				return err
			}
			if err := o.checkScope(ft); err != nil {
				return err
			}
			return o.frontAsk(ft, queries)
		},
	}
	o.bindTargetFlags(cmd.Flags())
	cmd.Flags().DurationVar(&o.maxAge, "max-age", frontMaxAgeDefault, "Answer from your saved census of the same targets (or of more: from= in the header) when it covers the questions and is no older than this; 0 never answers from it (an answer used as a target is held to 15m, whatever this is)")
	cmd.Flags().StringVar(&o.level, "level", "", "The machines an answer is about: hosts, guests or all (default: all, the machines the targets name)")
	cmd.Flags().BoolVar(&o.json, "json", false, "The answers as one JSON object")
	cmd.Flags().BoolVar(&o.all, "all", false, "Every line and every field of an answer, the ask v1 text (without it the agent profile prints ask v2, every line within the output budget, and the other profiles print the lines with the most machines and with the fewest of a long answer, and count the ones between)")
	cmd.Flags().BoolVar(&o.keys, "keys", false, "Print every kind and its keys, the operators and the grammar, and stop: no target, nothing contacted (lines only: with --json it is refused)")
	return cmd
}

var askCmd = newAskCmd(&frontOptions{})

// targetsBeforeQueries explains an ask whose arguments do not split into
// machines then questions: a misspelt kind is named as one (as JSON with
// --json).
func targetsBeforeQueries(targets, queries []string, asJSON bool) error {
	if len(targets) > 0 && len(queries) > 0 {
		return nil
	}
	if len(targets) > 0 {
		// The last argument may be a question with a kind that does not
		// exist: say so, rather than "the machines first".
		last := targets[len(targets)-1]
		if strings.Contains(last, " ") || strings.ContainsAny(last, "=<>!") {
			if _, err := census.ParseAsk(last); err != nil {
				return askExit(err, asJSON)
			}
		}
	}
	msg := "ask takes the machines first, then the questions"
	if len(targets) > 0 && len(queries) == 0 {
		msg = "ask takes the machines first, then the questions — none was given: a question starts with a kind (port, unit, ctr, count, pkg, vm, kerr, machine, health, gpu, svc, blind) or not"
	}
	return &codedError{Code: "usage", Msg: msg,
		Hint: "hauntty ask web01 'port tcp/*'   ·   hauntty ask 'hv1/*' 'unit state=failed' 'count ctr>=3'"}
}

// splitTargetsAndQueries: the first argument that opens with a kind of the
// --ask grammar (or "not") starts the queries. The arguments just before it
// that hold a word and an operator (prot x=1: a kind misspelt) are no
// targets, which cannot hold one: they are questions too.
func splitTargetsAndQueries(args []string) (targets, queries []string) {
	kinds := census.AskKinds()
	for i, a := range args {
		if readsAsQuery(a, kinds) {
			j := i
			for j > 0 && strings.Contains(strings.TrimSpace(args[j-1]), " ") && strings.ContainsAny(args[j-1], "=<>!") {
				j--
			}
			return args[:j], args[j:]
		}
	}
	return args, nil
}

func readsAsQuery(a string, kinds []string) bool {
	first, _, _ := strings.Cut(strings.TrimSpace(a), " ")
	return first == "not" || slices.Contains(kinds, first)
}

// ------------------------------------------------------------------- run

// runLong is the help text of `hauntty run`.
const runLong = `Run a command on exactly the targets. A host runs it in your session on
that host, as the session's user (sudo -n is yours to write); a guest runs it
over its guest agent, as root, with /bin/sh.

  hauntty run web01 'ss -ltnp'                                 one machine: rc=… lines=…, then the output
  hauntty run 'hv1/*' --read-only 'systemctl is-active chronyd'
  hauntty run 'hv1/web-*' --read-only --dry-run 'uptime'      where it would run; nothing runs
  hauntty run '{{a3}}' --change 'systemctl disable --now x.service' --verify

The targets are resolved to machines before anything runs. A guest that is
named or matched but cannot be run in (shut off, no agent answering,
guest-exec disabled) is listed with the reason (unreachable=), never dropped.
An answer of yours ('{{a3}}', '{{a3.2}}') or a change of yours ('{{c1}}',
'{{c1.failed}}', '{{c1.unchanged}}', '{{c1.u}}') is a target: its machines.

Several targets: the result is one line per distinct output (or per distinct
line when outputs almost agree) with the machines that gave it.

Change guard: with more than one target, say what the command is —
--read-only (it only reads) or --change (the targets are printed first).
--verify (with --change): the query of the answer the targets came from (or
--verify='<query>') is evaluated before and after; the proof is named [c1].

Deadline (-t), per machine: a --read-only run on more than one machine
waits a short time for each machine (see -t below), so that one machine that
does not answer cannot hold the others' answer; one machine, and --change,
wait 10 minutes. A machine that did not answer in time is named with the
deadline and the call that waits longer. On a host the command is stopped at
the deadline; in a guest it is left running.

--guest-parallel bounds the guests in flight per hypervisor, as on
'hauntty exec'. --script <file>, --stdin-file, --cwd as on 'hauntty exec'.
--once closes the sessions the call opened.`

// newRunCmd is `hauntty run`, its flags bound to o and to o.exec.
func newRunCmd(o *frontOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run <targets> '<command>'",
		Short: "Run your command on exactly the machines named: hauntty opens and reuses your sessions and picks the transport",
		Long:  runLong,
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var targets, command []string
			switch {
			case o.exec.script != "":
				targets = args
			case len(args) < 2:
				return &codedError{Code: "usage", Msg: "run takes the machines first, then one command (quote it)", Hint: "hauntty run web01 'uptime'"}
			default:
				targets, command = args[:len(args)-1], args[len(args)-1:]
			}
			verifyHelp := &codedError{Code: "usage", Msg: "--verify takes a census query (e.g. --verify='unit x.service state=active'); to check with a command, run it afterwards with --read-only",
				Hint: "hauntty run <targets> --change '<command>' --verify='<query>'"}
			if o.verify != "" && o.verify != verifyFromTargets {
				if _, err := census.ParseAsk(o.verify); err != nil {
					return verifyHelp
				}
			}
			kinds := census.AskKinds()
			for _, a := range targets {
				if o.verify == verifyFromTargets && !readsAsQuery(a, kinds) && strings.ContainsAny(strings.TrimSpace(a), " \t") && !looksLikeTargets(a) {
					// --verify 'test -f /x': the check was meant as a command.
					return verifyHelp
				}
				if readsAsQuery(a, kinds) {
					// --verify 'unit x' (with a space) leaves the query among the
					// targets: refused before anything runs.
					return &codedError{Code: "usage", Msg: fmt.Sprintf("%q reads as a query, not a target: --verify takes its query with an = sign", a),
						Hint: "hauntty run <targets> --change '<command>' --verify='<query>'"}
				}
			}
			frontRetry = func(ts []string) string {
				l := "hauntty run " + quoteAll(ts)
				switch {
				case o.readOnly:
					l += " --read-only"
				case o.change:
					l += " --change"
				}
				if o.dryRun {
					l += " --dry-run"
				}
				if o.verify == verifyFromTargets {
					l += " --verify"
				} else if o.verify != "" {
					l += " --verify=" + shellQuote(o.verify)
				}
				if o.retryTimeout > 0 {
					l += " -t " + deadlineText(o.retryTimeout)
				}
				if o.exec.script != "" {
					return l + " --script " + shellQuote(o.exec.script)
				}
				return l + " " + quoteAll(command)
			}
			// An answer that chooses where a command runs comes from a census
			// no older than what --on-ask accepts.
			ft, err := o.frontBegin(targets, fanMaxAgeDefault)
			if err != nil {
				return err
			}
			if err := o.checkScope(ft); err != nil {
				return err
			}
			o.timeoutSet = cmd.Flags().Changed("timeout")
			many := ft.count() > 1
			switch {
			case o.readOnly && o.change:
				return &codedError{Code: "usage", Msg: "--read-only and --change: a command is one or the other"}
			case many && !o.readOnly && !o.change && !o.dryRun:
				return &codedError{Code: "change_guard", Msg: fmt.Sprintf("%s is more than one machine: say what the command is before it runs there", ft),
					Hint: "add --read-only when it only reads, or --change when it changes something (the targets are then printed first)"}
			case o.verify != "" && o.dryRun:
				return &codedError{Code: "usage", Msg: "--dry-run runs nothing, so there is nothing to verify: drop one of the two"}
			}
			// ONE command, the last argument: every word before it is a target.
			// A bare word among several targets that no session, record or ssh
			// configuration of yours knows is a stray word, not a host — refused
			// before anything connects.
			if toks := splitTargets(targets); len(toks) > 1 {
				for _, h := range ft.Hosts {
					if w := h.Host; h.Whole && isBareWord(w) && !knownHost(w) {
						return &codedError{Code: "usage", Msg: fmt.Sprintf("%q is not a target you have (no session, connect record or ssh configuration names it): run takes the machines, then one command, quoted — nothing was connected", w),
							Hint: "hauntty run <targets> '<the whole command, quoted>'   (a new host: write it as user@host or its full name)"}
					}
				}
			}
			o.typed = true
			for _, t := range splitTargets(targets) {
				if answerTargetRE.MatchString(t) || changeTargetRE.MatchString(t) {
					o.typed = false
				}
			}
			if o.verify != "" {
				return o.runVerified(ft, command)
			}
			return o.frontRun(ft, command)
		},
	}
	o.bindTargetFlags(cmd.Flags())
	cmd.Flags().BoolVar(&o.readOnly, "read-only", false, "Declare that the command only reads (needed, or --change, with more than one target)")
	cmd.Flags().BoolVar(&o.change, "change", false, "Declare that the command changes something: the resolved targets are printed first")
	cmd.Flags().BoolVar(&o.dryRun, "dry-run", false, "Print the machines it would run on, and the ones it could not, and stop: nothing is run")
	cmd.Flags().StringVar(&o.verify, "verify", "", "With --change: evaluate this query on the targets before and after, and print the transition (named [c1]); alone, the query of the answer the targets came from ({{a3}}). Write it with an = sign: --verify='<query>'")
	cmd.Flags().Lookup("verify").NoOptDefVal = verifyFromTargets
	cmd.Flags().StringVar(&o.exec.script, "script", "", "Run a local script file instead of a command")
	cmd.Flags().StringVar(&o.exec.stdinFile, "stdin-file", "", "Feed this file to the command's stdin (never recorded): secrets")
	cmd.Flags().VarP(newSecondsDuration(&o.exec.timeout, defaultExecTimeout), "timeout", "t", fmt.Sprintf("Hard deadline for the command on each machine: a duration (15m, 2h) or bare seconds. Without it, --read-only on more than one machine waits %s per machine", deadlineText(fleetReadTimeout)))
	cmd.Flags().StringVar(&o.exec.cwd, "cwd", "", "Run in this directory")
	cmd.Flags().BoolVar(&o.exec.json, "json", false, "One JSON object")
	cmd.Flags().BoolVar(&o.exec.byLine, "by-line", false, "One line per distinct output line with its machines")
	cmd.Flags().BoolVar(&o.exec.byOutput, "by-output", false, "One line per distinct whole output with its machines")
	cmd.Flags().BoolVar(&o.exec.perMachine, "per-machine", false, "Each machine's own output")
	cmd.Flags().BoolVar(&o.exec.common, "common", false, "With --by-line: also list the lines every machine printed")
	cmd.Flags().BoolVar(&o.exec.noMask, "no-mask", false, "With --by-line: compare the lines exactly as printed (by default a timestamp and a process id are masked)")
	return cmd
}

var runCmd = newRunCmd(&frontOptions{exec: defaultExecOptions()})

// -------------------------------------------------------------------- gc

// newGcCmd is `hauntty gc`, its flag bound to o.
func newGcCmd(o *frontOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gc",
		Short: "Close your own auto sessions that have been idle longer than --idle (what ask and run do first)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			limit := o.idleLimit()
			closed := sweepIdle(limit, time.Now())
			fmt.Printf("closed %d idle session(s) of yours (%s-…, idle over %s)", len(closed), autoPrefix(), limit)
			if len(closed) > 0 {
				fmt.Printf(": %s", strings.Join(closed, " "))
			}
			fmt.Println()
			return nil
		},
	}
	o.flags = cmd.Flags()
	cmd.Flags().DurationVar(&o.idle, "idle", 0, "Close your own auto sessions idle for longer than this; 0 closes every one of yours now (default HAUNTTY_AUTO_IDLE, else 15m)")
	return cmd
}

var gcCmd = newGcCmd(&frontOptions{})

func init() {
	rootCmd.AddCommand(askCmd, runCmd, gcCmd)
}

// verifyFromTargets is --verify given with no query: the query of the
// answer the targets came from. It is what --help shows, and no query
// starts with "@".
const verifyFromTargets = "@answer"
