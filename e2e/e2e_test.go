//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestE2E runs every case, in order, against the estate named by E2E_ESTATE.
// The cases share sessions (connecting is itself a case), so the order below
// is part of the suite. To add a case: write a func(c *C) in one of the
// cases_*_test.go files and add one s.run line here.
func TestE2E(t *testing.T) {
	keyPath := os.Getenv("E2E_ESTATE")
	if keyPath == "" {
		t.Skip("E2E_ESTATE is not set: this suite runs inside the estate's client container, started by e2e/run.sh")
	}
	if _, err := os.Stat(clientMarker); err != nil {
		t.Fatalf("refusing to run: %s is missing, so this is not the e2e client container. "+
			"Outside it, hauntty would use this machine's ~/.ssh, ~/.hauntty and /tmp/hauntty-*.sock. Use e2e/run.sh.", clientMarker)
	}
	s := &suite{
		t:       t,
		est:     loadEstate(t, keyPath),
		bin:     envOr("E2E_HAUNTTY", "/opt/hauntty/new/hauntty"),
		oldBin:  envOr("E2E_HAUNTTY_OLD", "/opt/hauntty/old/hauntty"),
		session: map[string]string{},
		sid:     map[string]string{},
	}
	if expr := os.Getenv("E2E_ONLY"); expr != "" {
		re, err := regexp.Compile(expr)
		if err != nil {
			t.Fatalf("E2E_ONLY: %v", err)
		}
		s.only = re
	}
	defer s.summary()

	// Sessions.
	s.run("connect/all-nodes", caseConnectAll)
	s.run("list/sessions", caseListSessions)
	s.run("connect/idempotent", caseConnectIdempotent)
	s.run("resolve/sid-name-host", caseResolveRefs)

	// exec.
	s.run("exec/json-streams-rc", caseExecStreamsRC)
	s.run("exec/each-fanout", caseExecEach)
	s.run("exec/cwd-env-persist", caseExecPersist)
	s.run("exec/cwd-flag", caseExecCwdFlag)
	s.run("exec/raw-exit-code", caseExecRaw)
	s.run("exec/script-subshell", caseExecScriptSubshell)
	s.run("exec/script-inline", caseExecScriptInline)
	s.run("exec/self-heal-after-exit", caseExecSelfHeal)
	s.run("exec/deadline-kills-runaway", caseExecDeadline)
	s.run("exec/deadline-ends-the-command-line", caseExecDeadlineEndsTheLine)
	s.run("exec/deadline-on-builtin", caseExecDeadlineBuiltin)
	s.run("exec/deadline-on-builtin-record", caseExecDeadlineBuiltinRecord)
	s.run("exec/busy-refused", caseExecBusy)
	s.run("exec/queue", caseExecQueue)
	s.run("exec/queued-withdrawn-at-deadline", caseExecQueueWithdrawn)
	s.run("exec/concurrent-one-runs", caseExecConcurrentBusy)
	s.run("exec/large-output-ref", caseExecLargeOutput)
	s.run("exec/reattach-after-reconnect", caseExecReattach)

	// More sessions on one daemon.
	s.run("spawn/named-parallel", caseSpawnParallel)
	s.run("kill/primary-refused", caseKillPrimaryRefused)
	s.run("kill/spawned-only", caseKillSpawned)

	// Gates and records.
	s.run("wait/pid", caseWaitPID)
	s.run("wait/seq", caseWaitSeq)
	s.run("wait/file-match", caseWaitFile)
	s.run("read/streams", caseReadStreams)
	s.run("read/invalid-args-refused", caseReadInvalid)
	s.run("read/long-stream-in-parts", caseReadLongStream)

	// Secrets.
	s.run("secret/stdin-file", caseSecretStdin)
	s.run("secret/redact-flag", caseSecretRedact)
	s.run("secret/read-refused-while-running", caseSecretReadWhileRunning)

	// Files.
	s.run("transfer/push-pull-roundtrip", caseTransferRoundtrip)
	s.run("transfer/mode-preservation", caseTransferModes)
	s.run("transfer/size-cap", caseTransferCap)
	s.run("transfer/estate-files", caseTransferEstateFiles)

	// Host state against the answer key.
	s.run("health/json", caseHealth)
	s.run("inventory/ports-vs-key", caseInventoryPorts)
	s.run("inventory/visibility-honest", caseInventoryVisibility)
	s.run("inventory/attribution-gap-is-named", caseInventoryGapNamed)
	s.run("inventory/fleet-flat", caseInventoryFleet)

	// The front door, as an agent drives it.
	s.run("ask/keys-card", caseAskKeys)
	s.run("ask/answers-what-it-can", caseAskPartial)
	s.run("ask/unread-is-not-clean", caseAskUnread)
	s.run("ask/origin", caseAskOrigin)
	s.run("ask/narrowed-collection-says-what-it-read", caseAskNarrowed)
	s.run("json/stdout-is-one-document", caseFrontJSONPure)
	s.run("run/fleet-deadline-names-late-machine", caseRunFleetDeadline)
	s.run("run/change-verify-changed-fill", caseRunChangeVerify)
	s.run("ensure/plan-rehearse-rollout-undo", caseEnsureFlow)

	// What hauntty leaves in a home directory, asked and unasked.
	s.run("guide/local-addendum", caseGuideAddendum)
	s.run("completion/install-only-when-asked", caseCompletionInstall)

	// Escaping, accounts and the remote binary's link count.
	s.run("list/escaped-daemon-text", caseListEscapesDaemonText)
	s.run("trust/foreign-forwarder-not-matched", caseTrustForeignForwarder)
	s.run("trust/reported-id-of-a-live-socket", caseTrustReportedForeignSID)
	s.run("trust/hard-linked-remote-binary", caseTrustHardLinkedBinary)

	// These restart daemons, so they come last.
	s.run("lease/orphan-reap", caseLease)
	s.run("resident/no-libvirt-no-poller", caseResidentNoLibvirt)
	s.run("skew/list-and-connect-report", caseSkewReport)
	s.run("skew/connect-upgrade", caseSkewConnectUpgrade)
	s.run("skew/fleet-upgrade-yes", caseSkewFleetUpgrade)
	s.run("skew/upgrade-stdout-is-parseable", caseUpgradeStdout)
	s.run("uninstall/leaves-nothing-on-the-node", caseUninstall)
	s.run("uninstall/only-this-account", caseUninstallOnlyThisAccount)
	// Another account's sockets and binary in /tmp: these stop and remove
	// a node's daemon, so they come after everything that needs one.
	s.run("trust/foreign-socket-never-forwarded", caseTrustForeignSockets)
	s.run("trust/remote-binary-guard", caseTrustRemoteBinary)
	s.run("teardown/kill-daemons", caseTeardown)
}

func (s *suite) first() string { return s.est.Nodes[0].Name }
func (s *suite) last() string  { return s.est.Nodes[len(s.est.Nodes)-1].Name }

// S is the session most cases work in: the primary on the first node.
func (s *suite) S() string { return s.session[s.first()] }

func (s *suite) sessionNames() []string {
	var out []string
	for _, n := range s.est.Nodes {
		out = append(out, s.session[n.Name])
	}
	return out
}

func (s *suite) nodeNames() []string {
	var out []string
	for _, n := range s.est.Nodes {
		out = append(out, n.Name)
	}
	return out
}

// connect/all-nodes: one `connect` for the whole estate deploys the binary,
// starts a daemon per node and names each session.
func caseConnectAll(c *C) {
	ver := c.ok(c.h("version"))
	c.version = strings.TrimSpace(ver.Out)
	c.truef(strings.HasPrefix(c.version, "hauntty "), "version output %q", c.version)

	// Preconditions, over plain ssh: every node answers with the run's key and
	// carries no hauntty yet — `connect` is what puts it there.
	for _, n := range c.est.Nodes {
		r := c.ok(c.ssh(n.Name, "hostname; ls /tmp/hauntty 2>/dev/null | wc -l"))
		c.eq(n.Name+" hostname/pre-deploy state", r.lines(), []string{n.Name, "0"})
	}

	nodes := c.nodeNames()
	if len(nodes) == 1 {
		// A single target prints KEY=value lines instead of one line per host.
		name := "e2e-" + nodes[0]
		r := c.ok(c.h("connect", nodes[0], "--name", name))
		m := kv(r.Out)
		c.eq("HAUNTTY_NAME", m["HAUNTTY_NAME"], name)
		c.eq("HAUNTTY_HOST", m["HAUNTTY_HOST"], nodes[0])
		c.eq("HAUNTTY_SOCK", m["HAUNTTY_SOCK"], "/tmp/hauntty-"+m["HAUNTTY_SID"]+".sock")
		c.session[nodes[0]], c.sid[nodes[0]] = name, m["HAUNTTY_SID"]
	} else {
		r := c.h(append(append([]string{"connect"}, nodes...), "--name", "e2e")...)
		if r.Code != 0 {
			c.broken = "connect failed"
			c.Fatalf("multi-host connect exit %d", r.Code)
		}
		lines := r.lines()
		if !c.eq("one line per target", len(lines), len(nodes)) {
			c.broken = "connect printed an unexpected number of lines"
			c.Fatalf("stdout: %q", r.Out)
		}
		re := regexp.MustCompile(`^HAUNTTY_NAME=(\S+) HAUNTTY_SID=([0-9a-f]{8}) host=(\S+) status=(\S+)$`)
		for i, n := range nodes {
			m := re.FindStringSubmatch(lines[i])
			if m == nil {
				c.broken = "connect output not understood"
				c.Fatalf("line %d %q does not match the documented format", i, lines[i])
			}
			c.eq(n+" name", m[1], "e2e-"+n)
			c.eq(n+" host (lines are in argument order)", m[3], n)
			c.eq(n+" status", m[4], "started")
			c.session[n], c.sid[n] = m[1], m[2]
		}
	}

	seen := map[string]bool{}
	for _, n := range c.est.Nodes {
		sid := c.sid[n.Name]
		if !sidRe.MatchString(sid) {
			c.broken = "connect returned no usable SID"
			c.Fatalf("%s: SID %q is not 8 hex characters", n.Name, sid)
		}
		c.truef(!seen[sid], "SID %s was handed out twice", sid)
		seen[sid] = true

		if _, err := os.Stat("/tmp/hauntty-" + sid + ".sock"); err != nil {
			c.Errorf("%s: local forward socket missing: %v", n.Name, err)
		}
		// On the node: the deployed binary is this build, and one daemon runs.
		r := c.ok(c.ssh(n.Name, "/tmp/hauntty version"))
		c.eq(n.Name+" deployed version", strings.TrimSpace(r.Out), c.version)
		c.eq(n.Name+" daemons running", len(c.daemonPIDs(n.Name)), 1)
	}
}

// list/sessions: `list -v` shows one primary per node, named, alive, leased.
func caseListSessions(c *C) {
	l := c.list("-v")
	c.eq("session rows", len(l.Rows), len(c.est.Nodes))
	short := strings.Fields(c.version)[1]
	for _, n := range c.est.Nodes {
		row := l.byName(c.session[n.Name])
		if row == nil {
			c.Errorf("no row for session %s in:\n%s", c.session[n.Name], l.Raw)
			continue
		}
		c.eq(n.Name+" sid", row.SID, c.sid[n.Name])
		c.eq(n.Name+" primary marker", row.Primary, true)
		c.eq(n.Name+" identity", row.Ident, c.est.User+"@"+n.Name)
		c.eq(n.Name+" ip", row.IP, n.Address)
		c.eq(n.Name+" alive", row.Alive, true)
		c.eq(n.Name+" cwd", row.CWD, "/home/"+c.est.User)
		c.eq(n.Name+" idle", row.Running, 0)
		d, ok := l.Daemons[row.SID]
		if !c.truef(ok, "%s: no `daemon` line for %s", n.Name, row.SID) {
			continue
		}
		// One forwarder was started for this daemon, so it holds one lease;
		// the grace is the default because `connect` passes no flag.
		c.eq(n.Name+" daemon line", d, fmt.Sprintf("daemon %s  %s  leases=1  orphan-grace=5m0s", row.SID, short))
	}
	c.eq("warnings (no skew, no lease warning expected)", len(l.Warnings), 0)
	c.eq("unrecognised lines", l.Other, []string(nil))
}

// connect/idempotent: connecting again reattaches; nothing is started twice.
func caseConnectIdempotent(c *C) {
	n := c.first()
	r := c.ok(c.h("connect", n, "--name", c.session[n]))
	m := kv(r.Out)
	c.eq("HAUNTTY_SID is unchanged", m["HAUNTTY_SID"], c.sid[n])
	c.eq("HAUNTTY_NAME", m["HAUNTTY_NAME"], c.session[n])
	c.contains("stderr", r.Err, "found existing daemon")
	c.notContains("stderr (same version: no redeploy)", r.Err, "deploying hauntty")
	c.eq("daemons on "+n, len(c.daemonPIDs(n)), 1)

	// The newest forward replaces the previous one for that SID.
	fw := c.runCmd(defaultTimeout, nil, nil, "pgrep", "-x", "ssh", "-a")
	count := 0
	for _, l := range fw.lines() {
		if strings.Contains(l, "hauntty-"+c.sid[n]+".sock") {
			count++
		}
	}
	c.eq("ssh forwarders for "+c.sid[n], count, 1)

	if len(c.est.Nodes) > 1 {
		r := c.ok(c.h(append(append([]string{"connect"}, c.nodeNames()...), "--name", "e2e")...))
		for i, line := range r.lines() {
			node := c.est.Nodes[i].Name
			c.eq(node+" reconnect line", line, fmt.Sprintf("HAUNTTY_NAME=%s HAUNTTY_SID=%s host=%s status=reused", c.session[node], c.sid[node], node))
		}
		// Naming one host twice is refused before anything is bootstrapped.
		dup := c.h("connect", n, n+".", "--name", "e2e")
		c.truef(dup.Code != 0, "connect with one host named twice exited 0")
		c.contains("duplicate-host refusal", dup.Err, "same host")
	}

	l := c.list()
	c.eq("session rows after reconnect", len(l.Rows), len(c.est.Nodes))
	for _, n := range c.est.Nodes {
		if row := l.byName(c.session[n.Name]); row == nil || row.SID != c.sid[n.Name] || !row.Alive {
			c.Errorf("%s: session changed across reconnect: %+v", n.Name, row)
		}
	}
}

// resolve/sid-name-host: a session is addressable by SID, name and host, and
// the result says which one it was.
func caseResolveRefs(c *C) {
	n := c.first()
	for _, tc := range []struct{ ref, via string }{
		{c.sid[n], "sid"}, {c.session[n], "name"}, {n, "host"},
	} {
		e := c.done(c.execJSON("-s", tc.ref, "hostname"), 0)
		c.eq("resolved_via for "+tc.ref, e.ResolvedVia, tc.via)
		c.eq("session_name for "+tc.ref, e.SessionName, c.session[n])
		c.eq("sid for "+tc.ref, e.SID, c.sid[n])
		c.eq("stdout for "+tc.ref, e.Stdout, []string{n})
	}

	// An empty -s falls back to $HAUNTTY_SID.
	r := c.runCmd(defaultTimeout, []string{"HAUNTTY_SID=" + c.sid[c.last()]}, nil, c.bin, "exec", "--json", "hostname")
	var viaEnv ExecResult
	c.oneJSON(r.Out, &viaEnv)
	c.eq("$HAUNTTY_SID target", viaEnv.Stdout, []string{c.last()})

	// A ref that names nothing is an error object and exit 1, not a guess.
	miss := c.execJSON("-s", "no-such-session", "hostname")
	c.eq("unknown ref: exit code", miss.proc.Code, 1)
	c.eq("unknown ref: state", miss.State, "error")
	c.eq("unknown ref: error_code", miss.ErrorCode, "session_not_found")
	c.truef(miss.Seq == 0 && miss.RC == nil, "unknown ref ran something: %+v", miss)
}
