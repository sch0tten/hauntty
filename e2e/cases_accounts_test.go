//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"time"
)

// primarySID returns the session ID of this account's primary session on
// node, from `hauntty list`.
func (c *C) primarySID(node string) string {
	ident := c.est.User + "@" + node
	for _, r := range c.list().Rows {
		if r.Primary && r.Ident == ident {
			return r.SID
		}
	}
	c.Fatalf("no primary session of %s on %s", c.est.User, node)
	return ""
}

// ownForwarders returns the pids of this account's ssh processes on the
// client whose arguments name the socket of sid.
func (c *C) ownForwarders(sid string) []string {
	r := c.runCmd(defaultTimeout, nil, nil, "pgrep", "-u", c.est.User, "-x", "ssh", "-a")
	var pids []string
	for _, l := range r.lines() {
		if strings.Contains(l, "hauntty-"+sid+".sock") {
			pids = append(pids, strings.Fields(l)[0])
		}
	}
	return pids
}

// asClientSvc runs a script on the client as the second account, svc.
func (c *C) asClientSvc(script string) cmdRes {
	return c.runCmd(defaultTimeout, nil, nil, "sudo", "-n", "-u", "svc", "/bin/sh", "-c", script)
}

// controlBytes returns the control bytes (other than newline) in s.
func controlBytes(s string) []byte {
	var out []byte
	for i := 0; i < len(s); i++ {
		if b := s[i]; (b < 0x20 && b != '\n') || b == 0x7f {
			out = append(out, b)
		}
	}
	return out
}

// trust/reported-id-of-a-live-socket: a hostile second host reports, as the
// session ID of its daemon, the ID of the operator's live forward to the
// first host, and serves a socket of its own under that ID. The client's
// record of targets cannot be used at that moment (it is group-writable),
// so it is no evidence either way. connect refuses, because a live local
// socket of that ID exists that nothing binds to the second host: the first
// host's socket and forwarder survive, and the ID still reaches the first
// host.
func caseTrustReportedForeignSID(c *C) {
	if len(c.est.Nodes) < 2 {
		c.Skipf("needs two nodes")
	}
	a, b := c.first(), c.est.Nodes[1].Name
	sidA, sidB := c.primarySID(a), c.primarySID(b)
	c.eq("forwarders of "+a+" before", len(c.ownForwarders(sidA)), 1)

	// The hostile host: its /tmp/hauntty (this account's own file there, so
	// the guard passes it) answers version as the real build and lists
	// sidA as its primary; its state directory has a socket under sidA.
	ver := strings.TrimSpace(c.ok(c.ssh(b, "/tmp/hauntty version")).Out)
	fake := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\nversion) echo %s;;\nlist) echo '* %s  main                  %s@%s  seq=0     [alive]  cwd=/  created=x';;\n*) exit 1;;\nesac\n",
		shQuote(ver), sidA, c.est.User, b)
	c.ok(c.ssh(b, "cp /tmp/hauntty /tmp/hauntty-e2e-real && chmod 755 /tmp/hauntty-e2e-real"))
	c.cleanups = append(c.cleanups, func() {
		c.ssh(b, "mv -f /tmp/hauntty-e2e-real /tmp/hauntty; pkill -u "+c.est.User+" -f 'UNIX-LISTE[N]:.*/"+sidA+"/'; rm -rf ~/.hauntty/"+sidA+"; true")
	})
	c.ok(c.sshIn(b, "cat > /tmp/hauntty.e2e-fake && chmod 755 /tmp/hauntty.e2e-fake && mv -f /tmp/hauntty.e2e-fake /tmp/hauntty", []byte(fake)))
	c.ok(c.ssh(b, "mkdir -p ~/.hauntty/"+sidA+" && chmod 700 ~/.hauntty/"+sidA+" && "+
		"(nohup socat UNIX-LISTEN:$HOME/.hauntty/"+sidA+"/hauntty.sock,fork UNIX-CONNECT:$HOME/.hauntty/"+sidB+"/hauntty.sock >/dev/null 2>&1 </dev/null &)"))

	targets := clientHome + "/.hauntty/targets.json"
	c.ok(c.runCmd(defaultTimeout, nil, nil, "chmod", "g+w", targets))
	c.cleanups = append(c.cleanups, func() { c.runCmd(defaultTimeout, nil, nil, "chmod", "go-w", targets) })

	r := c.h("connect", b)
	c.truef(r.Code != 0, "connect to a host that reports the ID of a live socket succeeded")
	c.contains("the reason", r.Err, "live local socket")
	c.ok(c.runCmd(defaultTimeout, nil, nil, "chmod", "go-w", targets))

	c.eq("forwarders of "+a+" after", len(c.ownForwarders(sidA)), 1)
	c.eq("the ID still reaches "+a, c.sh(sidA, "hostname"), []string{a})
}

// uninstall/only-this-account: on a node where another account (svc) runs
// a daemon of its own and owns names in /tmp that look like this account's
// staged binary and staging directory, `uninstall` stops this account's
// daemon only, leaves svc's daemon and names alone, removes this account's
// staged binaries and a staging directory a failed deploy left, and does
// not stop a process of this account whose command line merely mentions
// "hauntty daemon".
func caseUninstallOnlyThisAccount(c *C) {
	n := c.sudoNode()
	uid := strings.TrimSpace(c.ok(c.ssh(n, "id -u")).Out)
	if len(c.daemonPIDs(n)) == 0 {
		c.ok(c.h("connect", n, "--name", "pre-scope"))
	}

	var svcPID string
	c.cleanups = append(c.cleanups, func() {
		if svcPID != "" {
			c.asSvc(n, "kill "+svcPID+" 2>/dev/null; true")
		}
		c.asSvc(n, "sleep 1; rm -rf /tmp/e2e-svc3 /tmp/hauntty-staged-"+uid+"-svcplant /tmp/hauntty-stage.svcplant; true")
		c.ssh(n, "pkill -u "+c.est.User+" -f '^e2e-bystander' ; rm -rf /tmp/hauntty-staged-"+uid+"-e2e /tmp/hauntty-stage.e2eleft; true")
	})
	r := c.ok(c.asSvc(n, `umask 077; mkdir -p /tmp/e2e-svc3 && HOME=/tmp/e2e-svc3 nohup /tmp/hauntty daemon --foreground --base-dir /tmp/e2e-svc3/state --orphan-grace 0 > /tmp/e2e-svc3/boot.out 2>&1 < /dev/null & echo $!`))
	svcPID = strings.TrimSpace(r.Out)
	c.truef(waitFor(20*time.Second, func() bool {
		return strings.Contains(c.asSvc(n, "cat /tmp/e2e-svc3/boot.out 2>/dev/null").Out, "HAUNTTY_SID=")
	}), "svc's daemon did not start on %s", n)
	c.ok(c.asSvc(n, "touch /tmp/hauntty-staged-"+uid+"-svcplant && mkdir /tmp/hauntty-stage.svcplant"))
	c.ok(c.ssh(n, "touch /tmp/hauntty-staged-"+uid+"-e2e && mkdir /tmp/hauntty-stage.e2eleft && touch /tmp/hauntty-stage.e2eleft/hauntty"))
	c.ok(c.ssh(n, `(nohup bash -c 'exec -a "e2e-bystander hauntty daemon" sleep 600' >/dev/null 2>&1 </dev/null &)`))
	c.truef(waitFor(5*time.Second, func() bool { return c.ssh(n, "pgrep -u "+c.est.User+" -f '^e2e-bystander'").Code == 0 }), "the bystander did not start")

	c.ok(c.h("uninstall", n))

	c.truef(waitFor(10*time.Second, func() bool { return len(c.daemonPIDs(n)) == 0 }), "this account's daemon is still running")
	c.eq("svc's daemon", strings.TrimSpace(c.asSvc(n, "kill -0 "+svcPID+" && echo alive").Out), "alive")
	c.eq("the bystander", c.ssh(n, "pgrep -u "+c.est.User+" -f '^e2e-bystander' >/dev/null && echo alive").lines(), []string{"alive"})
	c.eq("svc's names", c.ssh(n, "stat -c %U /tmp/hauntty-staged-"+uid+"-svcplant /tmp/hauntty-stage.svcplant").lines(), []string{"svc", "svc"})
	c.eq("this account's staged binary and staging directory", c.ssh(n, "ls -d /tmp/hauntty-staged-"+uid+"-e2e /tmp/hauntty-stage.e2eleft 2>/dev/null").lines(), []string(nil))

	// Leave a daemon for the cases after this one.
	c.ok(c.h("connect", n, "--name", "after-scope"))
}

// list/escaped-daemon-text: a session whose working directory holds an
// escape sequence, a line break and a control byte. `list` prints no
// control byte, the session stays one row, and the directory is printed in
// the escaped form the upgrade path reads back.
func caseListEscapesDaemonText(c *C) {
	const s = "esc-cwd"
	c.scratchSession(s)
	n := c.first()
	c.cleanups = append(c.cleanups, func() {
		c.runCmd(defaultTimeout, nil, nil, c.bin, "exec", "-s", s, "cd /")
		c.ssh(n, "rm -rf /tmp/e2e-esc*")
	})
	c.done(c.execJSON("-s", s, `d="$(printf '/tmp/e2e-esc\033[31m\nrow\001x')"; mkdir -p "$d" && cd "$d"`), 0)

	r := c.ok(c.h("list", "--last-cmd"))
	if bad := controlBytes(r.Out + r.Err); len(bad) > 0 {
		c.Errorf("list printed control bytes %q", bad)
	}
	c.contains("the row", r.Out, `cwd=/tmp/e2e-esc\x1b[31m\x0arow\x01x  created=`)
	c.truef(c.list().byName(s) != nil, "the session is not one row of list")
}

// trust/hard-linked-remote-binary: /tmp/hauntty with a second name is not
// run: another account could have put one of this account's own files at
// the name (fs.protected_hardlinks off). The link is made by this account
// here, which every kernel allows. The binary is the very build of this
// client, so a version probe that ran it would match and nothing would be
// deployed: connect deploying a fresh copy over the name is the proof that
// the guard refused to run it. The copy has one link.
func caseTrustHardLinkedBinary(c *C) {
	n := c.last()
	c.cleanups = append(c.cleanups, func() { c.ssh(n, "rm -f /tmp/hauntty-e2e-link; true") })
	c.ok(c.ssh(n, "ln /tmp/hauntty /tmp/hauntty-e2e-link"))
	c.eq("the guard's own verdict", strings.TrimSpace(c.ssh(n, `set -- $(ls -ln /tmp/hauntty); echo "$2"`).Out), "2")
	r := c.ok(c.h("connect", n))
	c.contains("refused, so replaced", r.Err, "deploying hauntty")
	c.eq("links of the deployed binary", strings.TrimSpace(c.ssh(n, "stat -c %h /tmp/hauntty").Out), "1")
}

// trust/foreign-forwarder-not-matched: another account on the client (svc)
// keeps a process named ssh alive whose arguments name the socket of this
// account's forward, started after that forward. `clean` prunes duplicate
// forwarders and keeps the youngest: a match that ignored the account would
// take svc's process for the youngest and end this account's forwarder.
// Nothing is ended, and the session still answers.
func caseTrustForeignForwarder(c *C) {
	n := c.first()
	sid := c.primarySID(n)
	own := c.ownForwarders(sid)
	c.eq("this account's forwarders before", len(own), 1)

	c.cleanups = append(c.cleanups, func() {
		c.asClientSvc("pkill -u svc -f '[e]2e-svc-fwd'; rm -rf /tmp/e2e-svc-fwd; true")
	})
	c.ok(c.asClientSvc(`mkdir -p /tmp/e2e-svc-fwd && printf '#!/bin/sh\nsleep 600\n' > /tmp/e2e-svc-fwd/ssh && chmod 755 /tmp/e2e-svc-fwd/ssh && ` +
		`(nohup /tmp/e2e-svc-fwd/ssh -L /tmp/hauntty-` + sid + `.sock:/x >/dev/null 2>&1 </dev/null &)`))
	planted := waitFor(5*time.Second, func() bool {
		return strings.Contains(c.runCmd(defaultTimeout, nil, nil, "pgrep", "-u", "svc", "-x", "ssh", "-a").Out, "hauntty-"+sid+".sock")
	})
	if !planted {
		c.Skipf("svc's stand-in is not a process named ssh here: the case would prove nothing")
	}

	r := c.ok(c.h("clean"))
	c.notContains("clean", r.Out+r.Err, "duplicate forwarder")
	c.eq("this account's forwarders after", c.ownForwarders(sid), own)
	c.eq("the session still answers", c.sh(sid, "hostname"), []string{n})
	c.eq("svc's process", len(strings.TrimSpace(c.runCmd(defaultTimeout, nil, nil, "pgrep", "-u", "svc", "-f", "e2e-svc-fwd").Out)) > 0, true)
}
