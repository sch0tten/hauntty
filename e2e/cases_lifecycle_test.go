//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

// Lease timing. The daemon evaluates its orphan state every 5 s (reaperTick)
// and the lease holder notices a dead link at its next heartbeat write, at
// most 20 s later — both are hauntty's constants, restated here because the
// bounds below are derived from them.
const (
	leaseGrace     = 8 * time.Second
	reaperTick     = 5 * time.Second
	leaseHeartbeat = 20 * time.Second
)

// stopDaemon ends whatever daemon `ops` runs on a node and waits until it is
// gone, so the cases below start from a node with no daemon.
func (c *C) stopDaemon(node string) {
	if len(c.daemonPIDs(node)) == 0 {
		return
	}
	l := c.list()
	for _, row := range l.Rows {
		if row.Primary && row.Ident == c.est.User+"@"+node {
			c.ok(c.h("kill", row.SID, "--daemon"))
		}
	}
	if !waitFor(10*time.Second, func() bool { return len(c.daemonPIDs(node)) == 0 }) {
		c.Fatalf("%s: daemon still running after kill --daemon", node)
	}
}

// forwarderPIDs returns the client-side ssh forwarders for a SID.
func (c *C) forwarderPIDs(sid string) []string {
	r := c.runCmd(defaultTimeout, nil, nil, "pgrep", "-x", "ssh", "-a")
	var pids []string
	for _, l := range r.lines() {
		if strings.Contains(l, "hauntty-"+sid+".sock") {
			pids = append(pids, strings.Fields(l)[0])
		}
	}
	return pids
}

// lease/orphan-reap: a daemon lives exactly as long as a client holds its
// lease. Started with a short --orphan-grace: it survives well past the
// grace while the forwarder is up, and once the forwarder is gone it reaps
// its session and exits — not before the grace, and not much after.
func caseLease(c *C) {
	n := c.last()
	c.stopDaemon(n)
	c.eq("daemons before", len(c.daemonPIDs(n)), 0)

	// The same command `connect` runs to start a daemon, plus the documented
	// flag. A daemon starts orphaned, so the forward must follow at once.
	start := c.ok(c.ssh(n, fmt.Sprintf(
		"/bin/sh -c 'mkdir -p ~/.hauntty && chmod 700 ~/.hauntty && { nohup /tmp/hauntty daemon --foreground --base-dir ~/.hauntty --name lease-probe --orphan-grace %s > ~/.hauntty/boot.out 2>&1 & sleep 1 && head -5 ~/.hauntty/boot.out; }'", leaseGrace)))
	sid := kv(start.Out)["HAUNTTY_SID"]
	if !sidRe.MatchString(sid) {
		c.Fatalf("daemon start printed no SID: %q", start.Out)
	}
	conn := c.ok(c.h("connect", n, "--sid", sid))
	c.eq("connect --sid", kv(conn.Out)["HAUNTTY_SID"], sid)
	daemon := c.daemonPIDs(n)
	c.eq("daemons after start", len(daemon), 1)

	l := c.list("-v")
	c.contains("daemon line", l.Daemons[sid], fmt.Sprintf("leases=1  orphan-grace=%s", leaseGrace))
	c.eq("no lease warning while leased", len(l.Warnings), 0)

	// Leased and idle for longer than grace + one reaper tick: still there.
	hold := leaseGrace + reaperTick + 2*time.Second
	c.Logf("holding the lease, idle, for %s (grace %s + tick %s + 2s)", hold, leaseGrace, reaperTick)
	time.Sleep(hold)
	c.eq("daemon alive past the grace while leased", c.daemonPIDs(n), daemon)
	if row := c.list().byName("lease-probe"); row == nil || !row.Alive {
		c.Errorf("session lease-probe not alive while the lease is held")
	}

	// Drop the forwarder: the client side of the link dies.
	fw := c.forwarderPIDs(sid)
	if len(fw) != 1 {
		c.Fatalf("expected one forwarder for %s, found %v", sid, fw)
	}
	c.runCmd(defaultTimeout, nil, nil, "kill", fw[0])
	dropped := time.Now()

	// The daemon notices at the holder's next heartbeat and says so to
	// anyone who asks it directly.
	sawWarning := false
	limit := leaseHeartbeat + leaseGrace + 2*reaperTick + 10*time.Second
	gone := waitFor(limit, func() bool {
		if !sawWarning {
			r := c.runCmd(30*time.Second, nil, nil, "ssh", n, "/tmp/hauntty list -v 2>&1 || true")
			sawWarning = strings.Contains(r.Out, "leases=0") && strings.Contains(r.Out, "no client lease held")
		}
		return len(c.daemonPIDs(n)) == 0
	})
	took := time.Since(dropped)
	if !gone {
		c.Fatalf("daemon still running %s after its forwarder died (grace %s)", took.Round(time.Second), leaseGrace)
	}
	c.Logf("daemon exited %s after the forwarder was killed", took.Round(100*time.Millisecond))
	c.truef(took >= leaseGrace, "daemon exited %s after the drop, sooner than its %s grace", took, leaseGrace)
	c.truef(sawWarning, "the orphaned daemon's own `list -v` never showed leases=0 with the no-lease warning")

	log := c.ok(c.ssh(n, "tail -n 12 ~/.hauntty/hauntty.log")).Out
	c.contains("daemon log", log, "lease: dropped by")
	c.contains("daemon log", log, "reaper: reaped session "+sid+" (lease-probe)")
	c.contains("daemon log", log, "daemon exiting")
	c.eq("daemon socket on the node", strings.TrimSpace(c.ssh(n, "ls /tmp/hauntty-"+sid+".sock 2>/dev/null | wc -l").Out), "0")
	c.eq("session shells left on the node", strings.TrimSpace(c.ssh(n, "pgrep -u ops -f '[b]ash --norc --noprofile' | wc -l").Out), "0")
	c.eq("lease holders left on the node", strings.TrimSpace(c.ssh(n, "pgrep -u ops -x hauntty | wc -l").Out), "0")

	// The client reports the dead forward instead of a session, and cleans up.
	after := c.ok(c.h("list"))
	c.truef(parseList(after.Out).byName("lease-probe") == nil, "list still shows lease-probe as a session")
	c.ok(c.h("clean"))
	if _, err := os.Stat("/tmp/hauntty-" + sid + ".sock"); err == nil {
		c.Errorf("local socket for the reaped daemon still exists after clean")
	}
}

// resident/no-libvirt-no-poller: the resident inventory is asked for at
// connect and reaches the daemon's command line, and on a host with no
// libvirt socket nothing starts: the daemon says so once in its log, and
// the census it gives is, line for line, the census of a daemon started
// without the flag. The nodes of this estate have no libvirt, so that is
// all the suite can show; the poller itself is tested against fixtures.
func caseResidentNoLibvirt(c *C) {
	n := c.last()
	const name = "resident-probe"
	flat := func() []string {
		r := c.ok(c.h("inventory", "-s", name, "--flat", "--no-save"))
		lines := r.lines()
		if len(lines) < 2 || !strings.HasPrefix(lines[0], "# hauntty census flat v1 ") {
			c.Fatalf("no flat v1 census: %q", clip(r.Out, 200))
		}
		return lines[1:] // the header carries the time of the census
	}

	c.stopDaemon(n)
	c.ok(c.h("connect", n, "--name", name))
	c.notContains("daemon started without the flag", c.ok(c.ssh(n, "pgrep -u "+c.est.User+" -x hauntty -a")).Out, "--resident-inventory")
	without := flat()

	c.stopDaemon(n)
	conn := c.ok(c.h("connect", n, "--name", name, "--resident-inventory"))
	c.notContains("connect that started the daemon", conn.Err, "was already running and keeps the flags it was started with")
	c.contains("daemon command line", c.ok(c.ssh(n, "pgrep -u "+c.est.User+" -x hauntty -a")).Out, "--resident-inventory")
	log := c.ok(c.ssh(n, "tail -n 20 ~/.hauntty/hauntty.log")).Out
	c.contains("daemon log", log, "resident inventory: asked for, and this host has no libvirt socket: not started")
	c.notContains("daemon log", log, "resident inventory: started")
	c.eq("census lines with the flag, against those without it", strings.Join(flat(), "\n"), strings.Join(without, "\n"))

	// With --health, where the guest GPU facts are collected on a
	// hypervisor: this node lists no domain, so it states none of them.
	health := c.ok(c.h("inventory", "-s", name, "--health", "--json", "--no-save")).Out
	for _, word := range []string{"guest_has_gpu", "guest_gpu_type", "vms/gpu", "age_s"} {
		c.notContains("census --health --json of a node with no libvirt", health, word)
	}

	// A daemon that is already running is not restarted for the flag.
	again := c.ok(c.h("connect", n, "--resident-inventory"))
	c.contains("connect to the running daemon", again.Err, "was already running and keeps the flags it was started with")

	c.stopDaemon(n)
	c.ok(c.h("clean"))
}

// makeSkew leaves a node running a daemon started by the OLD build, with a
// second session that has moved its cwd, and returns the old version string.
func (c *C) makeSkew(node, primary, second string) string {
	c.stopDaemon(node)
	oldVer := strings.TrimSpace(c.ok(c.hOld("version")).Out)
	if oldVer == c.version {
		c.Fatalf("the old and the new binary carry the same version %q", oldVer)
	}
	conn := c.ok(c.hOld("connect", node, "--name", primary))
	c.contains("old connect deploys its own build", conn.Err, "deploying hauntty")
	c.eq("binary on the node", strings.TrimSpace(c.ok(c.ssh(node, "/tmp/hauntty version")).Out), oldVer)
	c.ok(c.hOld("spawn", "-s", primary, "--name", second))
	var e ExecResult
	c.oneJSON(c.ok(c.hOld("exec", "--json", "-s", second, "cd /srv/estate && export SKEW_ENV=1")).Out, &e)
	c.eq("cwd of "+second, e.CWD, "/srv/estate")
	return oldVer
}

func short(version string) string {
	if f := strings.Fields(version); len(f) >= 2 {
		return f[1]
	}
	return version
}

// UpgradeResult is the `upgrade --json` object.
type UpgradeResult struct {
	ClientVersion string `json:"client_version"`
	Executed      bool   `json:"executed"`
	Hosts         []struct {
		Target        string `json:"target"`
		Status        string `json:"status"`
		DaemonVersion string `json:"daemon_version"`
		NowRunning    string `json:"now_running"`
		ErrorCode     string `json:"error_code"`
		Sessions      []struct {
			Name    string `json:"name"`
			SID     string `json:"sid"`
			Primary bool   `json:"primary"`
			CWD     string `json:"cwd"`
		} `json:"sessions"`
		Restored []struct {
			Name        string `json:"name"`
			SID         string `json:"sid"`
			OldSID      string `json:"old_sid"`
			Primary     bool   `json:"primary"`
			CWD         string `json:"cwd"`
			CWDRestored bool   `json:"cwd_restored"`
		} `json:"sessions_restored"`
		NotRestored []json.RawMessage `json:"sessions_not_restored"`
	} `json:"hosts"`
	Summary map[string]int `json:"summary"`
}

func (u UpgradeResult) host(target string) int {
	for i, h := range u.Hosts {
		if h.Target == target {
			return i
		}
	}
	return -1
}

// skew/list-and-connect-report: a daemon running an older build than the
// client is reported by list, by the upgrade plan and by connect — and a
// plain connect deploys the new binary WITHOUT restarting the daemon.
func caseSkewReport(c *C) {
	n := c.first()
	oldVer := c.makeSkew(n, "skew", "skew-b")
	oldDaemon := c.daemonPIDs(n)

	l := c.list("-v")
	skewLine := ""
	for _, w := range l.Warnings {
		if strings.Contains(w, "daemon runs "+short(oldVer)) {
			skewLine = w
		}
	}
	if c.truef(skewLine != "", "list has no skew warning naming %s: %q", short(oldVer), l.Warnings) {
		c.contains("list skew warning", skewLine, "client "+short(c.version))
		c.contains("list skew warning", skewLine, "--upgrade")
	}
	row := l.byName("skew")
	if row == nil {
		c.Fatalf("no session named skew in list")
	}
	c.contains("list -v daemon line", l.Daemons[row.SID], "daemon "+row.SID+"  "+short(oldVer)+"  ")

	var plan UpgradeResult
	c.oneJSON(c.ok(c.h("upgrade", "--json")).Out, &plan)
	c.eq("plan: executed", plan.Executed, false)
	c.eq("plan: client_version", plan.ClientVersion, c.version)
	if i := plan.host(n); c.truef(i >= 0, "plan has no host %s", n) {
		h := plan.Hosts[i]
		c.eq("plan: status", h.Status, "stale")
		c.eq("plan: daemon_version", h.DaemonVersion, oldVer)
		names := []string{}
		for _, s := range h.Sessions {
			names = append(names, s.Name)
		}
		c.eq("plan: sessions the restart would end (primary first)", names, []string{"skew", "skew-b"})
	}
	c.eq("plan: stale hosts", plan.Summary["stale"], 1)
	c.eq("plan restarted nothing", c.daemonPIDs(n), oldDaemon)

	// connect: deploys the client's build, reports the skew, restarts nothing.
	conn := c.ok(c.h("connect", n))
	c.eq("connect reuses the session", kv(conn.Out)["HAUNTTY_SID"], row.SID)
	c.contains("connect stderr", conn.Err, "deploying hauntty")
	c.contains("connect stderr", conn.Err, "running daemon is "+short(oldVer))
	c.contains("connect stderr", conn.Err, "this client is "+short(c.version))
	c.contains("connect stderr", conn.Err, "hauntty connect "+n+" --upgrade")
	c.eq("binary on the node is now the client's", strings.TrimSpace(c.ok(c.ssh(n, "/tmp/hauntty version")).Out), c.version)
	c.eq("the daemon was not restarted", c.daemonPIDs(n), oldDaemon)
	c.contains("daemon still reports the old build", c.list("-v").Daemons[row.SID], short(oldVer))
	// The old daemon keeps serving the new client.
	c.eq("exec through the old daemon", c.sh("skew-b", `echo "$PWD [$SKEW_ENV]"`), []string{"/srv/estate [1]"})
}

// skew/connect-upgrade: `connect --upgrade` restarts the daemon onto the
// deployed build and re-creates every session under its name, in its cwd —
// and says what it does not preserve.
func caseSkewConnectUpgrade(c *C) {
	n := c.first()
	before := c.list()
	oldPrimary, oldSecond := before.byName("skew"), before.byName("skew-b")
	if oldPrimary == nil || oldSecond == nil {
		c.Skipf("the skew sessions from the previous case are not there")
	}
	oldDaemon := c.daemonPIDs(n)

	// A session running a command blocks the restart unless --force.
	seq, slow := c.startSlow("skew-b", "sleep 4; echo survived")
	busy := c.h("connect", n, "--upgrade")
	c.truef(busy.Code != 0, "connect --upgrade exited 0 while skew-b was running seq %d", seq)
	c.contains("refusal", busy.Err, "running a command that a restart would kill")
	c.contains("refusal names the session", busy.Err, fmt.Sprintf("skew-b (seq %d", seq))
	c.eq("daemon after the refused upgrade", c.daemonPIDs(n), oldDaemon)
	c.eq("the running command finished", (<-slow).Stdout, []string{"survived"})

	up := c.ok(c.h("connect", n, "--upgrade"))
	c.connectUpgradeOut = up.Out
	newSID := kv(up.Out)["HAUNTTY_SID"]
	c.eq("HAUNTTY_NAME", kv(up.Out)["HAUNTTY_NAME"], "skew")
	c.truef(sidRe.MatchString(newSID) && newSID != oldPrimary.SID, "primary SID after the restart: %q (was %s)", newSID, oldPrimary.SID)
	c.contains("stderr", up.Err, "upgraded: daemon now running "+short(c.version))
	c.contains("stderr", up.Err, "re-created 2 of 2 session(s)")
	c.contains("stderr says what is lost", up.Err, "do not survive a restart")

	newDaemon := c.daemonPIDs(n)
	c.truef(len(newDaemon) == 1 && newDaemon[0] != oldDaemon[0], "daemon pids before %v, after %v", oldDaemon, newDaemon)
	l := c.list("-v")
	c.eq("skew warnings after the upgrade", len(l.Warnings), 0)
	c.contains("daemon line", l.Daemons[newSID], "daemon "+newSID+"  "+short(c.version)+"  leases=1")
	second := l.byName("skew-b")
	if second == nil {
		c.Fatalf("skew-b was not re-created")
	}
	c.truef(second.SID != oldSecond.SID, "skew-b kept its SID across a daemon restart")
	c.eq("skew-b cwd restored", second.CWD, "/srv/estate")
	c.eq("skew-b: cwd kept, env gone", c.sh("skew-b", `echo "$PWD [${SKEW_ENV:-}]"`), []string{"/srv/estate []"})

	again := c.ok(c.h("connect", n, "--upgrade"))
	c.contains("second --upgrade", again.Err, "already up to date")
	c.eq("second --upgrade restarts nothing", c.daemonPIDs(n), newDaemon)
	var plan UpgradeResult
	c.oneJSON(c.ok(c.h("upgrade", "--json")).Out, &plan)
	c.eq("plan after: stale hosts", plan.Summary["stale"], 0)
}

// skew/fleet-upgrade-yes: `upgrade --yes` restarts exactly the stale daemon
// and leaves an up-to-date one alone.
func caseSkewFleetUpgrade(c *C) {
	n := c.last()
	oldVer := c.makeSkew(n, "fleet", "fleet-b")
	// The client's cross-check needs the remote binary to be the new build
	// before the restart; `upgrade` deploys it itself.
	other := ""
	otherDaemon := []string(nil)
	if c.first() != n {
		other = c.first()
		otherDaemon = c.daemonPIDs(other)
	}
	oldDaemon := c.daemonPIDs(n)

	r := c.ok(c.h("upgrade", "--yes", "--json"))
	c.fleetUpgradeOut = r.Out
	// The result object is the last line; whether it is the only line is the
	// next case's question.
	var res UpgradeResult
	lines := r.lines()
	if len(lines) == 0 {
		c.Fatalf("upgrade --yes --json printed nothing")
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &res); err != nil {
		c.Fatalf("last stdout line is not the result object (%v): %s", err, clip(lines[len(lines)-1], 300))
	}
	c.eq("executed", res.Executed, true)
	i := res.host(n)
	if i < 0 {
		c.Fatalf("result has no host %s: %s", n, clip(r.Out, 400))
	}
	h := res.Hosts[i]
	c.eq("status", h.Status, "upgraded")
	c.eq("daemon_version (before)", h.DaemonVersion, oldVer)
	c.eq("now_running", h.NowRunning, c.version)
	c.eq("sessions_not_restored", len(h.NotRestored), 0)
	if c.eq("sessions_restored", len(h.Restored), 2) {
		c.eq("restored[0]", fmt.Sprintf("%s primary=%t cwd_restored=%t", h.Restored[0].Name, h.Restored[0].Primary, h.Restored[0].CWDRestored), "fleet primary=true cwd_restored=true")
		c.eq("restored[1]", fmt.Sprintf("%s %s cwd_restored=%t", h.Restored[1].Name, h.Restored[1].CWD, h.Restored[1].CWDRestored), "fleet-b /srv/estate cwd_restored=true")
		c.truef(h.Restored[1].SID != h.Restored[1].OldSID && sidRe.MatchString(h.Restored[1].SID), "restored SIDs: %+v", h.Restored[1])
	}
	c.eq("summary.upgraded", res.Summary["upgraded"], 1)

	newDaemon := c.daemonPIDs(n)
	c.truef(len(newDaemon) == 1 && newDaemon[0] != oldDaemon[0], "daemon pids before %v, after %v", oldDaemon, newDaemon)
	c.eq("binary on the node", strings.TrimSpace(c.ok(c.ssh(n, "/tmp/hauntty version")).Out), c.version)
	c.eq("fleet-b after the upgrade", c.sh("fleet-b", `echo "$PWD [${SKEW_ENV:-}]"`), []string{"/srv/estate []"})
	if other != "" {
		if j := res.host(other); c.truef(j >= 0, "result has no host %s", other) {
			c.eq(other+" status", res.Hosts[j].Status, "up_to_date")
		}
		c.eq(other+" daemon untouched", c.daemonPIDs(other), otherDaemon)
	}
	l := c.list("-v")
	c.eq("skew warnings left", len(l.Warnings), 0)
	versionRe := regexp.MustCompile(`^daemon [0-9a-f]{8}  ` + regexp.QuoteMeta(short(c.version)) + `  `)
	for sid, d := range l.Daemons {
		c.truef(versionRe.MatchString(d), "daemon %s does not run the client's build: %q", sid, d)
	}
}

// skew/upgrade-stdout-is-parseable: the two commands that restart a daemon
// print machine-readable stdout — `connect --upgrade` the KEY=value lines
// that are documented as eval-able, `upgrade --yes --json` one JSON object —
// and nothing else may share that stream: the client's own socket cleanup
// reports on stderr.
func caseUpgradeStdout(c *C) {
	if c.connectUpgradeOut == "" || c.fleetUpgradeOut == "" {
		c.Skipf("the upgrade cases before this one did not get as far as an upgrade")
	}
	keyLine := regexp.MustCompile(`^HAUNTTY_[A-Z]+=\S+$`)
	for _, l := range strings.Split(strings.TrimRight(c.connectUpgradeOut, "\n"), "\n") {
		c.truef(keyLine.MatchString(l), "connect --upgrade: stdout line is not KEY=value (eval of it fails): %q", l)
	}
	lines := strings.Split(strings.TrimRight(c.fleetUpgradeOut, "\n"), "\n")
	c.eq("upgrade --yes --json: stdout lines", len(lines), 1)
	c.truef(json.Valid([]byte(lines[0])), "upgrade --yes --json: first stdout line is not JSON: %q", clip(lines[0], 160))
}

// completion/install-only-when-asked: no verb writes a shell completion
// script as a side effect — not on the client, and not on a node, where
// `connect` runs the deployed binary. `completion <shell>` prints the script;
// `completion install` is the one command that writes it, and it writes
// exactly the file it names.
func caseCompletionInstall(c *C) {
	bashPath := clientHome + "/.local/share/bash-completion/completions/hauntty"
	zshPath := clientHome + "/.zsh/completions/_hauntty"

	// By now this client has run connect, exec, list, read, peek, push, pull,
	// spawn, kill, wait, health and inventory.
	before := c.clientTree()
	for _, p := range before {
		c.truef(!strings.Contains(strings.ToLower(p), "completion") && !strings.HasPrefix(p, clientHome+"/.local") &&
			!strings.HasPrefix(p, clientHome+"/.zsh") && !strings.HasPrefix(p, clientHome+"/.config"),
			"the client's home already holds %s before any `completion install`", p)
	}
	for _, top := range []string{".local", ".zsh"} {
		dir := clientHome + "/" + top
		if _, err := os.Lstat(dir); err != nil {
			c.cleanups = append(c.cleanups, func() { _ = os.RemoveAll(dir) })
		}
	}
	// Every node has run the binary too: the daemon, the lease holder, `list`
	// and `version` over ssh. A completion script there would sit in the home
	// directory of each host hauntty was ever deployed to.
	for _, n := range c.est.Nodes {
		r := c.ok(c.ssh(n.Name, `test -x /tmp/hauntty && find "$HOME" \( -ipath '*completion*' -o -name _hauntty -o -name hauntty.fish \) | wc -l`))
		c.eq(n.Name+": completion files in the home directory of a node that runs hauntty", strings.TrimSpace(r.Out), "0")
	}

	// Printing the script is not installing it.
	script := c.ok(c.h("completion", "bash"))
	c.truef(len(script.Out) > 1000 && strings.Contains(script.Out, "hauntty"), "`completion bash` printed %d bytes", len(script.Out))
	c.eq("client home after `completion bash`", c.clientTree(), before)

	// Asked, but for no shell it can name: refused, and nothing is written.
	r := c.runCmd(defaultTimeout, []string{"SHELL=/bin/sh"}, nil, c.bin, "completion", "install")
	c.truef(r.Code != 0, "`completion install` with SHELL=/bin/sh exited 0")
	c.contains("refusal", r.Err, "--shell")
	c.eq("client home after a refused install", c.clientTree(), before)

	// Asked: exactly the documented file, and the directories that lead to it.
	r = c.ok(c.h("completion", "install", "--shell", "bash"))
	c.contains("stdout", r.Out, "completions for bash written to "+bashPath+"\n")
	bashAdded := []string{
		clientHome + "/.local",
		clientHome + "/.local/share",
		clientHome + "/.local/share/bash-completion",
		clientHome + "/.local/share/bash-completion/completions",
		bashPath,
	}
	c.eq("what `completion install --shell bash` added to the home directory", added(before, c.clientTree()), bashAdded)
	if b, err := os.ReadFile(bashPath); err != nil {
		c.Errorf("read %s: %v", bashPath, err)
	} else {
		c.truef(string(b) == script.Out, "the installed file (%d bytes) is not what `completion bash` prints (%d bytes)", len(b), len(script.Out))
	}
	if st, err := os.Stat(bashPath); err == nil {
		c.eq("mode of the installed file", st.Mode().Perm(), os.FileMode(0o644))
	}

	// Without --shell the shell comes from $SHELL.
	r = c.ok(c.runCmd(defaultTimeout, []string{"SHELL=/usr/bin/zsh"}, nil, c.bin, "completion", "install"))
	c.contains("stdout", r.Out, "completions for zsh written to "+zshPath+"\n")
	c.eq("what both installs added", added(before, c.clientTree()),
		append(bashAdded, clientHome+"/.zsh", clientHome+"/.zsh/completions", zshPath))
}

// haunttyTraces lists what plain ssh finds of hauntty on a node: entries named
// for it in the places it writes (the binary, the socket links, the state
// directory), its processes, and the shells of its sessions.
func (c *C) haunttyTraces(node string) []string {
	return c.ssh(node, `find /tmp /var/tmp /dev/shm "$HOME" -maxdepth 1 -iname '*hauntty*' 2>/dev/null | LC_ALL=C sort; `+
		`pgrep -u ops -x hauntty -a; pgrep -u ops -f '[b]ash --norc --noprofile' -a; true`).lines()
}

// uninstall/leaves-nothing-on-the-node: `uninstall <host>` stops the daemon
// and removes the binary, the socket link and the state directory; on the
// client the forwarder and the local socket for that host go too, and no
// other host is touched. A `connect` afterwards starts from nothing, as it
// did on the node's first day.
//
// It runs on the last node, after every case that needs that node's daemon,
// and leaves a fresh daemon there for the teardown case.
func caseUninstall(c *C) {
	n := c.last()
	ident := c.est.User + "@" + n
	primaryOn := func(l listing) *listRow {
		for i := range l.Rows {
			if l.Rows[i].Primary && l.Rows[i].Ident == ident {
				return &l.Rows[i]
			}
		}
		return nil
	}
	row := primaryOn(c.list())
	if row == nil {
		c.ok(c.h("connect", n, "--name", "pre-uninstall"))
		if row = primaryOn(c.list()); row == nil {
			c.Fatalf("no primary session on %s to uninstall", n)
		}
	}
	sid := row.SID
	// A second session and a command record, so there is more than a bare
	// daemon to remove.
	c.ok(c.h("spawn", "-s", row.Name, "--name", "un-b"))
	c.done(c.execJSON("-s", "un-b", "cd /srv/estate && echo recorded"), 0)

	// What is there before, so that "nothing after" means something.
	pre := strings.Join(c.haunttyTraces(n), "\n") + "\n"
	for _, want := range []string{"/tmp/hauntty\n", "/tmp/hauntty-" + sid + ".sock\n", "/home/" + c.est.User + "/.hauntty\n", " daemon ", " lease " + sid, "bash --norc --noprofile"} {
		c.contains(n+" before uninstall", pre, want)
	}
	c.eq("forwarders for "+sid+" before", len(c.forwarderPIDs(sid)), 1)
	if _, err := os.Lstat("/tmp/hauntty-" + sid + ".sock"); err != nil {
		c.Errorf("local socket before: %v", err)
	}
	type other struct {
		node, sid string
		daemon    []string
	}
	var others []other
	for _, r := range c.list().Rows {
		if r.Primary && r.Ident != ident {
			node := strings.TrimPrefix(r.Ident, c.est.User+"@")
			others = append(others, other{node, r.SID, c.daemonPIDs(node)})
		}
	}

	r := c.ok(c.h("uninstall", n))
	c.contains("stdout", r.Out, "hauntty removed from "+n+"\n")

	// The daemon is signalled and exits by itself; wait for that, then look.
	var left []string
	waitFor(10*time.Second, func() bool { left = c.haunttyTraces(n); return len(left) == 0 })
	c.eq(n+": what plain ssh still finds of hauntty after uninstall", left, []string(nil))

	// The client: no forwarder, no local socket, no row for that host.
	var fw []string
	waitFor(10*time.Second, func() bool { fw = c.forwarderPIDs(sid); return len(fw) == 0 })
	c.eq("ssh forwarders for "+sid+" after", fw, []string(nil))
	if _, err := os.Lstat("/tmp/hauntty-" + sid + ".sock"); err == nil {
		c.Errorf("local socket /tmp/hauntty-%s.sock still exists after uninstall", sid)
	}
	after := c.ok(c.h("list"))
	c.notContains("list after uninstall", after.Out, sid)
	c.notContains("list after uninstall", after.Out, ident)

	// No other host was touched.
	for _, o := range others {
		c.eq(o.node+": daemon untouched by the uninstall of "+n, c.daemonPIDs(o.node), o.daemon)
		c.eq(o.node+": forwarders", len(c.forwarderPIDs(o.sid)), 1)
		c.eq(o.node+": still answers", c.sh(o.sid, "hostname"), []string{o.node})
	}

	// From nothing again: deploy, start, forward.
	conn := c.ok(c.h("connect", n, "--name", "after-uninstall"))
	c.contains("connect stderr", conn.Err, "deploying hauntty")
	c.contains("connect stderr", conn.Err, "starting hauntty daemon")
	c.eq("HAUNTTY_NAME", kv(conn.Out)["HAUNTTY_NAME"], "after-uninstall")
	// One session directory: the new daemon's. Nothing of the old ones came back.
	c.eq("the new session", c.sh("after-uninstall", `hostname; ls -d ~/.hauntty/*/ | wc -l`), []string{n, "1"})
}

// teardown/kill-daemons: `kill --daemon` stops every daemon cleanly: no
// process, no socket and no forwarder is left on either side.
func caseTeardown(c *C) {
	l := c.list()
	for _, row := range l.Rows {
		if row.Primary {
			r := c.ok(c.h("kill", row.SID, "--daemon"))
			c.contains("kill "+row.Name, r.Out, "the daemon on")
		}
	}
	for _, n := range c.est.Nodes {
		node := n.Name
		if !waitFor(10*time.Second, func() bool { return len(c.daemonPIDs(node)) == 0 }) {
			c.Errorf("%s: a daemon survived kill --daemon", node)
		}
		// Lease holders exit with their daemon; session shells with their session.
		left := ""
		waitFor(10*time.Second, func() bool {
			left = strings.TrimSpace(c.ssh(node, "pgrep -u ops -x hauntty -a; pgrep -u ops -f '[b]ash --norc --noprofile' -a; ls /tmp/hauntty-*.sock 2>/dev/null; true").Out)
			return left == ""
		})
		c.eq(node+": hauntty processes, session shells and sockets left", left, "")
	}
	out := c.ok(c.h("list")).Out
	c.eq("list", strings.TrimSpace(out), "no active sessions")
	socks := c.runCmd(defaultTimeout, nil, nil, "sh", "-c", "ls /tmp/hauntty-*.sock 2>/dev/null | wc -l")
	c.eq("local sockets left", strings.TrimSpace(socks.Out), "0")
	fw := c.runCmd(defaultTimeout, nil, nil, "sh", "-c", "pgrep -x ssh -a | grep -c hauntty- || true")
	c.eq("ssh forwarders left in the client", strings.TrimSpace(fw.Out), "0")
}
