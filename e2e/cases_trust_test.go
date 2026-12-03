//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// exec/concurrent-one-runs: several clients send a command to one idle
// session at the same moment. Exactly one runs; every other one is refused
// with session_busy behind it and leaves no record. The busy check and the
// command's place in the session are one step in the daemon.
func caseExecConcurrentBusy(c *C) {
	const s = "busy-race"
	sid := c.scratchSession(s)
	n := c.first()
	records := func() string {
		return strings.TrimSpace(c.ssh(n, "ls -d ~/.hauntty/"+sid+"/cmd.*/ 2>/dev/null | wc -l").Out)
	}
	before := records()

	const clients = 6
	results := make([]cmdRes, clients)
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-gate
			results[i] = c.runCmd(defaultTimeout, nil, nil, c.bin, "exec", "--json", "-s", s, fmt.Sprintf("sleep 2; echo ran-%d", i))
		}(i)
	}
	close(gate)
	wg.Wait()

	ran, busy := 0, 0
	var ranSeq int
	var busyBehind []int
	for i, r := range results {
		var e ExecResult
		if err := json.Unmarshal([]byte(strings.TrimSpace(r.Out)), &e); err != nil {
			c.Errorf("client %d: stdout is not one JSON object (%v): %q", i, err, r.Out)
			continue
		}
		switch {
		case e.State == "done" && e.rc() == 0:
			ran++
			ranSeq = e.Seq
			c.eq(fmt.Sprintf("client %d stdout", i), e.Stdout, []string{fmt.Sprintf("ran-%d", i)})
		case e.State == "error" && e.ErrorCode == "session_busy":
			busy++
			busyBehind = append(busyBehind, e.Seq)
			c.eq(fmt.Sprintf("client %d exit code", i), r.Code, 1)
		default:
			c.Errorf("client %d: state %q error_code %q rc %d", i, e.State, e.ErrorCode, e.rc())
		}
	}
	c.eq("commands that ran", ran, 1)
	c.eq("commands refused as busy", busy, clients-1)
	for _, b := range busyBehind {
		c.eq("refused behind the one that ran", b, ranSeq)
	}
	// One record more on the node, read over plain ssh.
	var want int
	fmt.Sscanf(before, "%d", &want)
	c.eq("command records on the node", records(), fmt.Sprint(want+1))
}

// sudoNode returns a node where the suite can act as a second account
// (svc) through sudo, and skips the case when the estate has none.
func (c *C) sudoNode() string {
	if len(c.est.Answers.SudoNodes) == 0 {
		c.Skipf("no node of this estate has passwordless sudo, so no second account can be played")
	}
	return c.est.Answers.SudoNodes[0]
}

// asSvc runs a script on node as the second account, svc, through sudo.
func (c *C) asSvc(node, script string) cmdRes {
	return c.ssh(node, "sudo -n -u svc /bin/sh -c "+shQuote(script))
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// trust/foreign-socket-never-forwarded: on the node, another account (svc)
// runs a daemon of its own and puts sockets at the well-known names in /tmp:
// one under an ID it made up, and one under the ID of this account's daemon
// after that daemon has exited. Each name really answers, as a daemon, to
// anyone who connects without checking whose it is (sshd does not check).
// The client never forwards to any of them: `connect --sid` with svc's ID,
// with the made-up ID and with the ID of the exited daemon are refused, and
// a plain `connect` starts a daemon of this account's own and runs as it.
func caseTrustForeignSockets(c *C) {
	n := c.sudoNode()
	ident := c.est.User + "@" + n
	const fake = "e2e0cafe"

	var own string
	for _, r := range c.list().Rows {
		if r.Primary && r.Ident == ident {
			own = r.SID
		}
	}
	if own == "" {
		c.ok(c.h("connect", n, "--name", "trust-before"))
		for _, r := range c.list().Rows {
			if r.Primary && r.Ident == ident {
				own = r.SID
			}
		}
	}
	if own == "" || own == fake {
		c.Fatalf("no usable primary session of %s on %s", c.est.User, n)
	}

	// svc's own daemon, from the binary this account deployed (mode 0755).
	var pids []string
	c.cleanups = append(c.cleanups, func() {
		for _, p := range pids {
			c.asSvc(n, "kill "+p+" 2>/dev/null; true")
		}
		c.asSvc(n, "sleep 1; rm -rf /tmp/e2e-svc; rm -f /tmp/hauntty-"+fake+".sock /tmp/hauntty-"+own+".sock; true")
	})
	r := c.ok(c.asSvc(n, `umask 077; mkdir -p /tmp/e2e-svc && HOME=/tmp/e2e-svc nohup /tmp/hauntty daemon --foreground --base-dir /tmp/e2e-svc/state --orphan-grace 0 > /tmp/e2e-svc/boot.out 2>&1 < /dev/null & echo $!`))
	pids = append(pids, strings.TrimSpace(r.Out))
	var svcSID string
	waitFor(20*time.Second, func() bool {
		svcSID = kv(c.asSvc(n, "cat /tmp/e2e-svc/boot.out 2>/dev/null").Out)["HAUNTTY_SID"]
		return sidRe.MatchString(svcSID)
	})
	if !sidRe.MatchString(svcSID) {
		c.Fatalf("svc's daemon did not start on %s", n)
	}
	svcSock := "/tmp/e2e-svc/state/" + svcSID + "/hauntty.sock"

	// plant puts a socket at the well-known name of sid that relays to svc's
	// daemon, open to every account.
	plant := func(sid string) {
		r := c.ok(c.asSvc(n, "nohup socat UNIX-LISTEN:/tmp/hauntty-"+sid+".sock,perm=0777,fork UNIX-CONNECT:"+svcSock+" > /dev/null 2>&1 < /dev/null & echo $!"))
		pids = append(pids, strings.TrimSpace(r.Out))
		ok := waitFor(10*time.Second, func() bool {
			// As this account, with nothing that checks who listens: what sshd
			// does with a forward's far end. The name answers as svc's daemon.
			out := c.ssh(n, `printf '{"op":"list"}\n' | socat -t 2 - UNIX-CONNECT:/tmp/hauntty-`+sid+`.sock 2>/dev/null`).Out
			return strings.Contains(out, svcSID)
		})
		c.truef(ok, "the planted socket /tmp/hauntty-%s.sock does not answer as svc's daemon: the case would prove nothing", sid)
	}
	refused := func(what, sid string) {
		r := c.h("connect", n, "--sid", sid)
		c.truef(r.Code != 0, "%s: connect --sid %s succeeded", what, sid)
		c.contains(what+": the reason", r.Err, "no socket of this account's daemon")
		c.eq(what+": forwarders for "+sid, len(c.forwarderPIDs(sid)), 0)
		if _, err := os.Lstat("/tmp/hauntty-" + sid + ".sock"); err == nil {
			c.Errorf("%s: a local socket for %s was left", what, sid)
		}
	}

	plant(fake)
	refused("an ID another account made up", fake)
	refused("another account's daemon", svcSID)

	// This account's daemon exits; svc takes its name.
	c.ok(c.h("kill", own, "--daemon"))
	gone := waitFor(10*time.Second, func() bool {
		return len(c.daemonPIDs(n)) == 0 && c.ssh(n, "test -e /tmp/hauntty-"+own+".sock").Code != 0
	})
	c.truef(gone, "the daemon %s or its socket name is still there", own)
	plant(own)
	refused("the ID of this account's exited daemon, now another account's name", own)

	// A plain connect starts a daemon of this account's own and runs as it.
	conn := c.ok(c.h("connect", n, "--name", "trust-own"))
	sid := kv(conn.Out)["HAUNTTY_SID"]
	c.truef(sidRe.MatchString(sid) && sid != own && sid != svcSID && sid != fake, "connect reported SID %q", sid)
	c.eq("the account the new session runs as", c.sh("trust-own", "id -un"), []string{c.est.User})
	c.eq("svc's daemon still runs, untouched", strings.TrimSpace(c.asSvc(n, "kill -0 "+pids[0]+" && echo alive").Out), "alive")
}

// trust/remote-binary-guard: /tmp/hauntty runs only if it is a regular file
// of this account that its group and others cannot write. A copy someone
// made group-writable is not run: connect deploys a fresh one over it.
// `uninstall` removes this account's names in /tmp and leaves another
// account's socket name where it is, without failing. A file another account
// put at the name after `uninstall` is neither run nor replaced, and connect
// says why.
func caseTrustRemoteBinary(c *C) {
	n := c.sudoNode()

	c.ok(c.ssh(n, "chmod g+w /tmp/hauntty"))
	r := c.ok(c.h("connect", n))
	c.contains("a group-writable binary is replaced, not run", r.Err, "deploying hauntty")
	c.eq("mode of the deployed binary", strings.TrimSpace(c.ssh(n, "stat -c %a /tmp/hauntty").Out), "755")

	c.cleanups = append(c.cleanups, func() {
		c.asSvc(n, "rm -f /tmp/hauntty /tmp/e2e-planted-ran /tmp/hauntty-svc.sock; true")
	})
	c.ok(c.asSvc(n, "ln -s /nonexistent /tmp/hauntty-svc.sock"))
	c.ok(c.h("uninstall", n))
	c.eq("owner of another account's socket name after uninstall", strings.TrimSpace(c.ssh(n, "stat -c %U /tmp/hauntty-svc.sock").Out), "svc")
	c.ok(c.asSvc(n, `printf '#!/bin/sh\ntouch /tmp/e2e-planted-ran\necho "hauntty v9.9.9"\n' > /tmp/hauntty && chmod 755 /tmp/hauntty`))
	r = c.h("connect", n, "--name", "planted")
	c.truef(r.Code != 0, "connect over another account's /tmp/hauntty succeeded")
	c.contains("the reason", r.Err, "belongs to another account")
	c.eq("the planted file ran", strings.TrimSpace(c.ssh(n, "ls /tmp/e2e-planted-ran 2>/dev/null | wc -l").Out), "0")
	c.eq("daemons of this account", len(c.daemonPIDs(n)), 0)
}
