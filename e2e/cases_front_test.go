//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/e2e/estate"
)

// The front door (`ask`, `run`) over real sessions: what an agent drives.
// Every call here runs as one caller in the agent profile, so the text is
// the one an agent reads; each case closes that caller's sessions when it
// ends, so the cases after it find the daemons as they were.

// frontCaller is the caller every front-door call of the suite runs as.
const frontCaller = "e2e-front"

// fleetReadDefault is the per-machine deadline of a read-only run on more
// than one machine, as the contract states it ("Deadlines on several
// machines").
const fleetReadDefault = 20 * time.Second

// front runs `hauntty <args>` as the suite's caller in the agent profile.
func (c *C) front(timeout time.Duration, args ...string) cmdRes {
	env := []string{"HAUNTTY_CALLER=" + frontCaller, "HAUNTTY_PROFILE=agent"}
	return c.runCmd(timeout, env, nil, c.bin, args...)
}

// frontCase closes the caller's own sessions when the case ends.
func (c *C) frontCase() {
	c.cleanups = append(c.cleanups, func() {
		c.front(defaultTimeout, "gc", "--idle", "0")
	})
}

// autoSessions is the number of front-door sessions of the suite's caller
// that `list` shows (the caller's sessions are named auto-<8 hex>-<host>).
func (c *C) autoSessions() int {
	n := 0
	for _, row := range c.list().Rows {
		if strings.HasPrefix(row.Name, "auto-") {
			n++
		}
	}
	return n
}

// AskJSON is the part of `ask --json` the suite reads (docs/json-output.md).
type AskJSON struct {
	Asks []struct {
		Handle  string    `json:"handle"`
		Query   string    `json:"query"`
		Read    int       `json:"read"`
		Unread  []any     `json:"unread"`
		Facts   int       `json:"facts"`
		Error   string    `json:"error"`
		Try     string    `json:"try"`
		Valid   string    `json:"valid"`
		NotRead []NotRead `json:"not_read"`
		Answers []struct {
			Fact     string   `json:"fact"`
			Count    int      `json:"count"`
			Machines []string `json:"machines"`
		} `json:"answers"`
	} `json:"asks"`
}

type NotRead struct {
	Area     string   `json:"area"`
	Machines []string `json:"machines"`
}

// matched is every machine an ask's answer lines name, sorted.
func matched(a AskJSON, i int) []string {
	seen := map[string]bool{}
	for _, l := range a.Asks[i].Answers {
		for _, m := range l.Machines {
			seen[m] = true
		}
	}
	out := []string{}
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

func sorted(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

// ask/keys-card: `ask --keys` is the whole vocabulary of a question in about
// 1 KiB, printed without a target and without contacting anything; the keys
// this release added are on it.
func caseAskKeys(c *C) {
	c.frontCase()
	before := c.autoSessions()
	r := c.ok(c.front(defaultTimeout, "ask", "--keys"))
	c.truef(len(r.Out) <= 1344, "ask --keys printed %d bytes; the card is held under 1,344 (census.CardBudget)", len(r.Out))
	c.eq("ask --keys stderr", strings.TrimSpace(r.Err), "")
	lines := map[string]string{}
	for _, l := range r.lines() {
		if kind, rest, ok := strings.Cut(l, ":"); ok && !strings.HasPrefix(l, "#") {
			lines[strings.Fields(kind)[0]] = rest
		}
	}
	for kind, keys := range map[string][]string{
		"port":  {"addrs", "user", "bind", "origin"},
		"ctr":   {"image", "state", "restarts", "restart", "exit", "ip", "net", "bind"},
		"count": {"ctr.restarted", "port.tcp"},
	} {
		have := " " + lines[kind] + " "
		for _, k := range keys {
			c.truef(strings.Contains(have, " "+k+" "), "the card's %s line has no key %q: %q", kind, k, lines[kind])
		}
	}
	c.contains("the card's last line", r.Out, "no such fact: hauntty run <targets> --read-only")
	g := c.ok(c.front(defaultTimeout, "guide", "--keys"))
	c.eq("guide --keys is the same card", g.Out, r.Out)
	c.eq("sessions opened by the card", c.autoSessions(), before)
}

// ask/answers-what-it-can: a call with one bad question answers the others,
// reports the bad one where its answer would be with the query to run
// instead, ends with the count and exits 2; the answer it gives is the key's.
// A call whose every question is bad contacts nothing.
func caseAskPartial(c *C) {
	c.frontCase()
	nodes := c.nodeNames()
	r := c.front(defaultTimeout, append(append([]string{"ask"}, nodes...), "port tcp/22", "ctr by imgae")...)
	c.eq("exit status with a bad question", r.Code, 2)
	out := r.Out
	c.truef(regexp.MustCompile(`(?m)^# \[a\d+\] port tcp/22 +\d+ of \d+ read`).MatchString(out), "no answer to the good question:\n%s", out)
	c.truef(regexp.MustCompile(`(?m)^# \[a\d+\] ctr by imgae$`).MatchString(out), "the bad question is not reported under its handle:\n%s", out)
	c.contains("the error", out, `error: "imgae" is not a key of a ctr line`)
	c.contains("the query to run instead", out, "run instead: hauntty ask "+quoteEach(nodes)+" 'ctr by image'")
	lines := r.lines()
	if c.truef(len(lines) > 0, "ask printed nothing") {
		c.truef(regexp.MustCompile(`^# answered 1 of 2 questions; not answered: \[a\d+\] \(exit status 2\)$`).MatchString(lines[len(lines)-1]),
			"last line %q", lines[len(lines)-1])
	}

	// The same in JSON, checked against the key: sshd is named where the
	// census can know the process, and the port is there on every node.
	j := c.front(defaultTimeout, append(append([]string{"ask", "--json"}, nodes...), "port tcp/22 sshd", "ctr by imgae")...)
	c.eq("--json exit status with a bad question", j.Code, 2)
	var a AskJSON
	c.oneJSON(j.Out, &a)
	if !c.eq("questions in the JSON", len(a.Asks), 2) {
		return
	}
	var sshd []string
	for _, n := range c.est.Nodes {
		for _, p := range n.Expect.Ports {
			if p.Comm == "sshd" && p.Attributed {
				sshd = append(sshd, n.Name)
			}
		}
	}
	c.eq("machines with a known sshd on tcp/22", matched(a, 0), sorted(sshd))
	c.eq("the good question has no error", a.Asks[0].Error, "")
	c.eq("the bad question's error", a.Asks[1].Error, `"imgae" is not a key of a ctr line`)
	c.eq("the bad question's correction", a.Asks[1].Try, "ctr by image")
	c.eq("the bad question has no answer", len(a.Asks[1].Answers), 0)

	// Every question bad: refused before any machine is contacted.
	c.front(defaultTimeout, "gc", "--idle", "0")
	before := c.autoSessions()
	bad := c.front(defaultTimeout, append(append([]string{"ask"}, nodes...), "ctr by imgae", "port bogus=1")...)
	c.eq("exit status when no question can be answered", bad.Code, 2)
	c.notContains("a census header when nothing could be answered", bad.Out, "# hauntty ask")
	c.eq("sessions opened when nothing could be answered", c.autoSessions(), before)
}

// quoteEach is how hauntty writes the call's targets back: each one in
// single quotes.
func quoteEach(ts []string) string {
	q := make([]string, len(ts))
	for i, t := range ts {
		q[i] = "'" + t + "'"
	}
	return strings.Join(q, " ")
}

// ask/unread-is-not-clean: a node whose containers the census could not read
// (the planted Docker socket `ops` cannot open) is named unread for a
// container question, the new container-state keys included, and never
// counted in it.
func caseAskUnread(c *C) {
	c.frontCase()
	nodes := c.nodeNames()
	r := c.ok(c.front(defaultTimeout, append(append([]string{"ask", "--json"}, nodes...), "ctr restarts>0", "count ctr.restarted>0")...))
	var a AskJSON
	c.oneJSON(r.Out, &a)
	if !c.eq("questions in the JSON", len(a.Asks), 2) {
		return
	}
	want := sorted(c.est.Answers.BlindNodes)
	for i, area := range []string{"containers", "containers/state"} {
		var got []string
		for _, nr := range a.Asks[i].NotRead {
			if nr.Area == area {
				got = append(got, nr.Machines...)
			}
		}
		c.eq(a.Asks[i].Query+": machines unread for "+area, sorted(got), want)
		c.eq(a.Asks[i].Query+": machines matched", matched(a, i), []string{})
	}
	// And the text says so on the line the brief tells an agent to copy.
	t := c.ok(c.front(defaultTimeout, append(append([]string{"ask"}, nodes...), "ctr restarts>0")...))
	if len(want) > 0 {
		c.truef(regexp.MustCompile(`(?m)^unread \(containers\): `+fmt.Sprint(len(want))+` `).MatchString(t.Out), "no `unread (containers):` line naming %v:\n%s", want, t.Out)
	}
}

// ask/origin: what started each listener (origin=) is a key a question can
// compare, and the answer is the key's: every listener whose process the
// census can know was started by the node's entrypoint, in a cgroup no
// systemd manager made.
func caseAskOrigin(c *C) {
	c.frontCase()
	nodes := c.nodeNames()
	// `origin!=none` alone also matches a listener whose origin is unknown
	// (key!=value holds where the key is absent); `origin=*` asks for one.
	r := c.ok(c.front(defaultTimeout, append(append([]string{"ask", "--json"}, nodes...),
		"port origin="+estate.ListenerOrigin, "port origin=* origin!="+estate.ListenerOrigin, "port origin=session")...))
	var a AskJSON
	c.oneJSON(r.Out, &a)
	if !c.eq("questions in the JSON", len(a.Asks), 3) {
		return
	}
	var on []string
	known := 0
	for _, n := range c.est.Nodes {
		k := 0
		for _, p := range n.Expect.Ports {
			if p.Origin != "" {
				k++
			}
		}
		if k > 0 {
			on = append(on, n.Name)
		}
		known += k
	}
	c.eq("machines with a listener of origin "+estate.ListenerOrigin, matched(a, 0), sorted(on))
	c.eq("listeners of origin "+estate.ListenerOrigin, a.Asks[0].Facts, known)
	c.eq("machines with a listener of another origin", matched(a, 1), []string{})
	c.eq("machines with a listener started in a login session", matched(a, 2), []string{})
}

// json/stdout-is-one-document: with --json, stdout is the one JSON document
// even when the call opens sessions or closes them (`--once`): what it says
// about its sessions goes to stderr.
func caseFrontJSONPure(c *C) {
	c.frontCase()
	nodes := c.nodeNames()
	for _, call := range [][]string{
		// --max-age 0: collected now, so the call has sessions to talk about.
		append(append([]string{"ask", "--idle", "0", "--max-age", "0", "--json"}, nodes...), "port tcp/22"),
		append(append([]string{"ask", "--once", "--json"}, nodes...), "port tcp/22"),
		append(append([]string{"run", "--idle", "0", "--json", "--read-only"}, nodes...), "hostname"),
		append(append([]string{"run", "--once", "--json", "--read-only"}, nodes...), "hostname"),
		{"run", "--idle", "0", "--json", nodes[0], "hostname"},
	} {
		r := c.ok(c.front(defaultTimeout, call...))
		var v map[string]json.RawMessage
		c.oneJSON(r.Out, &v)
		// Something was said about the sessions, and it went to stderr.
		c.contains(strings.Join(call[:3], " ")+": stderr speaks of the sessions", r.Err, "session")
	}
}

// run/fleet-deadline-names-late-machine: a read-only run on several
// machines gives each one the documented default deadline, so one machine
// that does not answer cannot hold the others; the late one is named with
// what became of its command and the call that waits longer.
func caseRunFleetDeadline(c *C) {
	if len(c.est.Nodes) < 2 {
		c.Skipf("the default applies to more than one machine; this estate has one node")
	}
	c.frontCase()
	nodes := c.nodeNames()
	late := c.last()
	cmd := fmt.Sprintf(`if [ "$(hostname)" = %s ]; then sleep 307; else echo ready; fi`, late)
	start := time.Now()
	r := c.front(defaultTimeout, append(append([]string{"run", "--read-only"}, nodes...), cmd)...)
	took := time.Since(start)
	c.eq("exit status (a timeout is a failure on a machine it ran on)", r.Code, 1)
	c.truef(took >= fleetReadDefault && took < 3*fleetReadDefault, "a run with one late machine took %s; the default deadline is %s", took, fleetReadDefault)
	want := fmt.Sprintf("# not answered within the %s default deadline of a read-only run on several machines: 1   %s   (stopped at the deadline); %d of %d machine(s) answered; to wait longer: hauntty run %s --read-only -t 10m ",
		fleetReadDefault, late, len(nodes)-1, len(nodes), quoteEach(nodes))
	c.contains("the line naming the late machine", r.Out, want)
	c.truef(regexp.MustCompile(fmt.Sprintf(`(?m)^%d/%d rc=0 out=ready +on: `, len(nodes)-1, len(nodes))).MatchString(r.Out), "the machines that answered are not one line:\n%s", r.Out)
	// On a host the command is stopped at the deadline.
	left := c.ssh(late, "pgrep -x sleep -a | grep -c 'sleep 307$' || true")
	c.eq("the late command left running on "+late, strings.TrimSpace(left.Out), "0")

	// The same row in JSON, with an explicit -t (the default is shown above).
	j := c.front(defaultTimeout, append(append([]string{"run", "--read-only", "--json", "-t", "2s"}, nodes...), cmd)...)
	c.eq("--json exit status", j.Code, 1)
	var res struct {
		Results []struct {
			Target   string `json:"target"`
			RC       *int   `json:"rc"`
			TimedOut bool   `json:"timed_out"`
			Hint     string `json:"hint"`
		} `json:"results"`
	}
	c.oneJSON(j.Out, &res)
	for _, row := range res.Results {
		if row.Target == late {
			c.eq(late+" timed_out", row.TimedOut, true)
			c.contains(late+" hint", row.Hint, "not answered within the -t deadline (2s)")
		} else {
			c.eq(row.Target+" timed_out", row.TimedOut, false)
		}
	}
	c.eq("rows", len(res.Results), len(nodes))
}

// ask/narrowed-collection-says-what-it-read: after the first look, a
// question collects only the parts it needs, each machine says which
// (collected=), and that collection answers a later question about the
// same part. (One about a part it did not read is answered from a census
// that read it, here the first look; the fake fleet's tests hold that it
// never answers 0 from one that did not.)
func caseAskNarrowed(c *C) {
	c.frontCase()
	nodes := c.nodeNames()
	// The first look of this caller at these targets is a full census.
	c.ok(c.front(defaultTimeout, append(append([]string{"ask"}, nodes...), "port tcp/22")...))
	// --max-age 0: collected now, narrowed to what the question needs (a
	// machine question would need every part). The script profile's header
	// names the saved file; its machine lines say what was read.
	env := []string{"HAUNTTY_CALLER=" + frontCaller, "HAUNTTY_PROFILE=script"}
	r := c.ok(c.runCmd(defaultTimeout, env, nil, c.bin, append(append([]string{"ask", "--max-age", "0"}, nodes...), "port tcp/22")...))
	// Not narrowed is said on stderr (a daemon the staged run could not
	// go through); the transcript then names why.
	c.notContains("a narrowing refused", r.Err, "collected in full")
	m := regexp.MustCompile(` saved=(\S+)`).FindStringSubmatch(r.Out)
	if m == nil || m[1] == "-" {
		c.Fatalf("the narrowed collection names no saved file:\n%s", r.Out)
	}
	flat, err := os.ReadFile(m[1])
	if err != nil {
		c.Fatalf("reading the saved census: %v", err)
	}
	for _, n := range c.est.Nodes {
		re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(n.Name) + ` machine .* collected=ports( |$)`)
		c.truef(re.Match(flat), "%s: its machine line does not say collected=ports:\n%s", n.Name, clip(string(flat), 800))
	}
	// The same targets within --max-age: a question about the ports is
	// answered from a saved census, nothing contacted.
	saved := c.ok(c.front(defaultTimeout, append(append([]string{"ask"}, nodes...), "not port tcp/22")...))
	c.contains("a ports question within --max-age", saved.Out, " source=saved ")
}

// run/change-verify-changed-fill: the verified change, end to end on real
// sessions, as the brief teaches it: an answer names the machines, a change
// runs on exactly them by its handle with its proof, `changed` shows it
// against the first look, and `fill` writes the report from the handles
// after collecting again. The change is a listener the census reads (a port
// of the account's own), and it is undone when the case ends.
func caseRunChangeVerify(c *C) {
	c.frontCase()
	nodes := c.nodeNames()
	const port = "4471"
	query := "port tcp/" + port
	c.cleanups = append(c.cleanups, func() {
		for _, n := range nodes {
			c.ssh(n, "pkill -u ops -f 'socat TCP-LISTEN:"+port[:3]+"["+port[3:]+"]' || true") // [x]: not this shell's own line
		}
	})

	// 1. The first look: no node listens there, and the answer names them all.
	a := c.ok(c.front(defaultTimeout, append(append([]string{"ask"}, nodes...), "not "+query)...))
	m := regexp.MustCompile(`(?m)^# \[(a\d+)\] not ` + regexp.QuoteMeta(query) + `   (\d+) of (\d+) `).FindStringSubmatch(a.Out)
	if m == nil {
		c.Fatalf("the answer has no handle line for %q:\n%s", "not "+query, a.Out)
	}
	c.eq("machines without the listener", m[2], fmt.Sprint(len(nodes)))
	// The step after a question is read-only.
	c.notContains("the next step after a question", a.Out, "next: hauntty run '{{"+m[1]+"}}' --change")

	// 2. The change, on exactly the machines of the answer, with its proof.
	start := "(setsid socat TCP-LISTEN:" + port + ",fork,reuseaddr SYSTEM:true </dev/null >/dev/null 2>&1 &); " +
		"for i in $(seq 50); do ss -Hltn \"sport = :" + port + "\" | grep -q . && break; sleep 0.1; done; " +
		"ss -Hltn \"sport = :" + port + "\" | grep -q ." // its status is the rc: never `exit` in a session
	r := c.front(defaultTimeout, "run", "{{"+m[1]+"}}", "--change", start, "--verify="+query)
	c.eq("run --change --verify exit status", r.Code, 0)
	c.contains("the proof line", r.Out, fmt.Sprintf("# proof: %s   before → after on %d machine(s); the command: rc=0 on %d", query, len(nodes), len(nodes)))
	c.truef(regexp.MustCompile(fmt.Sprintf(`(?m)^%d/%d .*→ .*   on: `, len(nodes), len(nodes))).MatchString(r.Out),
		"the proof is not one transition on every machine:\n%s", r.Out)
	c.notContains("a machine not verified", r.Out, "not verified")
	ch := regexp.MustCompile(`\[(c\d+)\]`).FindStringSubmatch(r.Out)
	if ch == nil {
		c.Fatalf("the change has no handle:\n%s", r.Out)
	}
	// What the node says, by plain ssh: the listener is there.
	for _, n := range nodes {
		c.eq(n+": a listener on "+port, strings.TrimSpace(c.ssh(n, "ss -Hltn 'sport = :"+port+"' | wc -l").Out), "1")
	}

	// 3. What changed since the first look of these targets: the listener.
	d := c.front(defaultTimeout, append([]string{"changed"}, nodes...)...)
	c.truef(d.Code == 0 || d.Code == 1, "changed exit status %d: %s", d.Code, d.Err)
	// From 3 machines the diff is grouped (`<n> + <line>   on: …`), else one line per machine.
	c.truef(regexp.MustCompile(`(?m)^(\d+ )?\+ port `+regexp.QuoteMeta("tcp/"+port)+` `).MatchString(d.Out), "changed does not show the new listener as added:\n%s", d.Out)

	// 4. The report, by reference: the change's machines and its proof from
	// the handle, and a question answered about the list, collected now.
	tpl := c.writeLocal("change-report.tpl", []byte("changed: {{"+ch[1]+"}}\nlisteners now: {{ask.count: "+query+"}}\n"), 0o600)
	out := "/work/change-report.md"
	c.cleanups = append(c.cleanups, func() { _ = os.Remove(out); _ = os.Remove(tpl) })
	c.ok(c.front(defaultTimeout, append(append([]string{"fill"}, nodes...), tpl, "-o", out)...))
	report, err := os.ReadFile(out)
	if err != nil {
		c.Fatalf("fill wrote no report: %v", err)
	}
	for _, n := range nodes {
		c.contains("the report's changed machines", string(report), n)
	}
	c.contains("the report's count, collected after the change", string(report), fmt.Sprintf("listeners now: %d\n", len(nodes)))
}
