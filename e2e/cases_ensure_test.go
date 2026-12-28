//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// ensure/plan-rehearse-rollout-undo: a change stated as the state wanted,
// on every node of the estate (hosts: the estate has no guests), through
// the caller's sessions: the plan changes nothing, the roll-out is refused
// until its cohort is rehearsed, the rehearsal leaves its canary as it
// found it, the roll-out writes the file whole on every node and proves it
// by digest, the proof goes into a report by reference, and the undo puts
// every node back, a file that was there before to its previous bytes and
// mode. Everything is checked on the nodes over plain ssh, outside hauntty.
func caseEnsureFlow(c *C) {
	c.frontCase()
	nodes := c.nodeNames()
	home := strings.TrimSpace(c.ok(c.ssh(nodes[0], `printf %s "$HOME"`)).Out)
	if !strings.HasPrefix(home, "/") {
		c.Fatalf("the nodes' home is %q", home)
	}
	conf, state := home+"/hauntty-e2e-ensure.conf", home+"/hauntty-e2e-ensure.state"
	content := "# hauntty e2e: forward everything to the log server\n*.* @@192.0.2.4:514\n"
	cleanup := fmt.Sprintf("rm -f %s %s", conf, state)
	for _, n := range nodes {
		c.ssh(n, cleanup)
	}
	c.cleanups = append(c.cleanups, func() {
		for _, n := range nodes {
			c.ssh(n, cleanup)
		}
	})
	// The last node had a file of that name: its bytes and mode come back.
	old := "*.* @192.0.2.9:514\n"
	last := nodes[len(nodes)-1]
	c.ok(c.ssh(last, fmt.Sprintf("printf %%s %s > %s && chmod 640 %s", shq(old), conf, conf)))

	spec := c.writeLocal("hauntty-e2e-ensure.change", []byte(strings.Join([]string{
		"hauntty change 1",
		"name      e2e-forward",
		"intent    the suite's forwarding file, and a state the check reads",
		"file      " + conf + " mode=0600 <<END",
		strings.TrimSuffix(content, "\n"),
		"END",
		"check     grep -qx marker=on " + state,
		"capture   cat " + state + " 2>/dev/null; true",
		"apply     echo marker=on > " + state,
		`undo      f=` + state + `; if read -r l && [ -n "$l" ]; then printf '%s\n' "$l" > "$f"; else rm -f "$f"; fi`,
		// The undo validates too, where the file is gone again or is the one
		// the last node had: any forwarding line is a good configuration.
		"validate  test ! -e " + conf + " || grep -Eq '@192[.]0[.]2[.][0-9]+:514$' " + conf,
		"reload    true",
		"persist   file " + conf,
		"not-shown that a log server reads the file",
		"timeout   30s",
		"",
	}, "\n")), 0o644)

	// 1. The plan: every node would change; nothing is written.
	r := c.front(2*time.Minute, append(append([]string{"ensure"}, nodes...), "--spec", spec)...)
	c.eq("plan exit status", r.Code, 0)
	h := handleOf(c, r.Out, "a")
	c.contains("the plan", r.Out, fmt.Sprintf("machines=%d read=%d unread=0 — nothing was changed", len(nodes), len(nodes)))
	c.truef(regexp.MustCompile(`(?m)^\[`+h+`\.1\] `+fmt.Sprint(len(nodes))+` would change os=`).MatchString(r.Out), "not every node would change:\n%s", r.Out)
	for _, n := range nodes {
		c.eq("state after the plan on "+n, c.ssh(n, "test -e "+state+" && echo there || echo absent").Out, "absent\n")
	}

	// 2. Refused until the cohort is rehearsed, with the call that rehearses it.
	r = c.front(2*time.Minute, "ensure", "{{"+h+"}}", "--yes")
	c.truef(r.Code != 0, "an unrehearsed roll-out exited 0")
	c.contains("the refusal", r.Out+r.Err, "--rehearse=")
	c.eq("state after the refusal", c.ssh(nodes[0], "test -e "+state+" && echo there || echo absent").Out, "absent\n")

	// 3. The rehearsal, on the plan's canary: left as found.
	r = c.ok(c.front(2*time.Minute, "ensure", "{{"+h+"}}", "--rehearse"))
	c.contains("the rehearsal", r.Out, "# rehearsed: changed, already on a second pass, undone, left as found")
	m := regexp.MustCompile(`rehearsal e2e-forward spec=\S+ on (\S+) `).FindStringSubmatch(r.Out)
	if !c.truef(m != nil, "the rehearsal names no canary:\n%s", r.Out) {
		return
	}
	canary := m[1]
	c.eq("the canary after the rehearsal", c.ssh(canary, fmt.Sprintf("ls %s %s 2>/dev/null | wc -l", conf, state)).Out,
		map[bool]string{true: "1\n", false: "0\n"}[canary == last])

	// 4. The roll-out: every node changed and verified, each file by digest.
	r = c.front(5*time.Minute, "ensure", "{{"+h+"}}", "--yes")
	c.eq("roll-out exit status", r.Code, 0)
	c.contains("the canary first", r.Out, "# wave 1 (canary): "+canary+"\n")
	c.contains("every node", r.Out, fmt.Sprintf("%d/%d changed and verified", len(nodes), len(nodes)))
	sum := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(sum[:])
	c.contains("the digest in the proof", r.Out, "→sha256:"+digest[:12])
	c.contains("what the proof does not show", r.Out, "not shown: that a log server reads the file")
	ch := handleOf(c, r.Out, "c")
	for _, n := range nodes {
		got := c.ssh(n, fmt.Sprintf("sha256sum < %s | cut -d' ' -f1; stat -c %%a %s; cat %s", conf, conf, state)).Out
		c.eq("the node after the roll-out: "+n, got, digest+"\n600\nmarker=on\n")
	}

	// 5. The proof, in a report by reference.
	tpl := c.writeLocal("hauntty-e2e-ensure.tpl", []byte("changed: {{"+ch+"}}\n{{"+ch+".proof}}\n"), 0o644)
	report := "/work/hauntty-e2e-ensure.md"
	c.ok(c.front(defaultTimeout, "fill", tpl, "-o", report))
	got := c.ok(c.runCmd(defaultTimeout, nil, nil, "cat", report)).Out
	c.contains("the report", got, fmt.Sprintf("%d/%d changed and verified", len(nodes), len(nodes)))

	// 6. The undo: a plan first, then every node as it was.
	r = c.ok(c.front(defaultTimeout, "undo", "{{"+ch+"}}"))
	c.contains("the undo's plan", r.Out, "nothing was changed")
	r = c.front(5*time.Minute, "undo", "{{"+ch+"}}", "--yes")
	c.eq("undo exit status", r.Code, 0)
	c.contains("every node undone", r.Out, fmt.Sprintf("%d/%d undone", len(nodes), len(nodes)))
	for _, n := range nodes {
		want := "absent\n"
		if n == last {
			want = old + "640\n"
		}
		c.eq("the node after the undo: "+n, c.ssh(n, fmt.Sprintf("if [ -e %s ]; then cat %s; stat -c %%a %s; else echo absent; fi; test -e %s && echo state-left", conf, conf, conf, state)).Out, want)
	}
}

// handleOf is the first handle of that letter an output prints ([a3] → a3).
func handleOf(c *C, out, letter string) string {
	m := regexp.MustCompile(`# \[(` + letter + `\d+)\]`).FindStringSubmatch(out)
	if m == nil {
		c.Fatalf("no [%sN] handle in:\n%s", letter, out)
	}
	return m[1]
}

// shq quotes a string for a POSIX shell.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
