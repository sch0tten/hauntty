//go:build e2e

// Package e2e is the end-to-end suite: it drives the real hauntty binary
// through real ssh against a generated estate of containers and checks what
// comes back against the estate's answer key.
//
// It is built into a test binary by e2e/run.sh and executed INSIDE the
// estate's client container. It refuses to run anywhere else: outside that
// container `hauntty` would use the invoking user's ~/.ssh, ~/.hauntty and
// /tmp/hauntty-*.sock.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/e2e/estate"
)

// clientMarker is written by the image's entrypoint in the client role.
const clientMarker = "/run/e2e-client"

// Case outcomes.
const (
	statusPass      = "PASS"
	statusFail      = "FAIL"
	statusKnownFail = "KNOWN-FAIL" // failed as documented in KNOWN_FAILURES.md
	statusXPass     = "XPASS"      // marked as a known failure, but passed: remove the marker
	statusSkip      = "SKIP"
)

type caseResult struct {
	Name     string   `json:"name"`
	Status   string   `json:"status"`
	Seconds  float64  `json:"seconds"`
	Pointer  string   `json:"pointer,omitempty"`
	Failures []string `json:"failures,omitempty"`
}

// suite is the state shared by the cases, in the order they run.
type suite struct {
	t      *testing.T
	est    *estate.Estate
	bin    string // the hauntty under test
	oldBin string // the same source stamped with an older version
	only   *regexp.Regexp

	logMu   sync.Mutex
	results []caseResult

	// Set by the connect case: node name -> primary session name / SID.
	session map[string]string
	sid     map[string]string
	version string // `hauntty version` of the binary under test
	// A case that leaves the estate unusable for the ones after it says why.
	broken string
	// stdout of the two commands that restart a daemon, kept by the skew
	// cases for the case that checks what those commands print.
	connectUpgradeOut, fleetUpgradeOut string
}

// C is what a case body gets: assertions that record instead of aborting the
// whole run, and the command runners.
type C struct {
	*suite
	name     string
	failures []string
	cleanups []func() // run when the case ends, last registered first; they must not call Fatalf
}

type stopCase struct{}
type skipCase struct{ why string }

func (c *C) Logf(format string, a ...any) {
	c.logMu.Lock()
	defer c.logMu.Unlock()
	fmt.Printf("    "+format+"\n", a...)
}

// Errorf records a failed assertion and lets the case continue.
func (c *C) Errorf(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	c.logMu.Lock()
	c.failures = append(c.failures, msg)
	fmt.Printf("    ASSERT FAILED: %s\n", msg)
	c.logMu.Unlock()
}

// Fatalf records a failed assertion and ends the case.
func (c *C) Fatalf(format string, a ...any) {
	c.Errorf(format, a...)
	panic(stopCase{})
}

func (c *C) Skipf(format string, a ...any) { panic(skipCase{fmt.Sprintf(format, a...)}) }

// eq asserts got == want (deep).
func (c *C) eq(what string, got, want any) bool {
	if reflect.DeepEqual(got, want) {
		return true
	}
	c.Errorf("%s: got %#v, want %#v", what, got, want)
	return false
}

func (c *C) contains(what, haystack, needle string) bool {
	if strings.Contains(haystack, needle) {
		return true
	}
	c.Errorf("%s: %q does not contain %q", what, clip(haystack, 400), needle)
	return false
}

func (c *C) notContains(what, haystack, needle string) bool {
	if !strings.Contains(haystack, needle) {
		return true
	}
	c.Errorf("%s: unexpectedly contains %q", what, needle)
	return false
}

func (c *C) truef(ok bool, format string, a ...any) bool {
	if !ok {
		c.Errorf(format, a...)
	}
	return ok
}

// cmdRes is one finished command.
type cmdRes struct {
	Out, Err string
	Code     int
	Dur      time.Duration
}

func (r cmdRes) lines() []string {
	s := strings.TrimRight(r.Out, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("… (%d more bytes)", len(s)-n)
}

// runCmd runs one command with a deadline and logs it. stdin may be nil.
func (c *C) runCmd(timeout time.Duration, env []string, stdin []byte, name string, args ...string) cmdRes {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = "/work"
	cmd.Env = append(os.Environ(), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	start := time.Now()
	err := cmd.Run()
	res := cmdRes{Out: out.String(), Err: errb.String(), Dur: time.Since(start)}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case ctx.Err() != nil:
		res.Code = -2
		res.Err += fmt.Sprintf("\n[e2e: command exceeded its %s deadline and was killed]", timeout)
	case errors.As(err, &ee):
		res.Code = ee.ExitCode()
	default:
		res.Code = -3
		res.Err += "\n[e2e: " + err.Error() + "]"
	}

	c.logMu.Lock()
	fmt.Printf("    $ %s %s\n", shortName(name), strings.Join(quoteArgs(args), " "))
	fmt.Printf("      -> exit %d in %s\n", res.Code, res.Dur.Round(time.Millisecond))
	for _, part := range []struct{ label, text string }{{"stdout", res.Out}, {"stderr", res.Err}} {
		if t := strings.TrimRight(part.text, "\n"); t != "" {
			fmt.Printf("      %s: %s\n", part.label, strings.ReplaceAll(clip(t, 1500), "\n", "\n              "))
		}
	}
	c.logMu.Unlock()
	return res
}

func shortName(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		base := p[i+1:]
		if strings.Contains(p, "/old/") {
			return base + "(old)"
		}
		return base
	}
	return p
}

func quoteArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\n'\"$&|;<>()*") {
			out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		} else {
			out[i] = a
		}
	}
	return out
}

const defaultTimeout = 90 * time.Second

// h runs the hauntty under test.
func (c *C) h(args ...string) cmdRes { return c.runCmd(defaultTimeout, nil, nil, c.bin, args...) }

// hOld runs the old-stamped hauntty.
func (c *C) hOld(args ...string) cmdRes { return c.runCmd(defaultTimeout, nil, nil, c.oldBin, args...) }

// ssh runs a script on a node over plain ssh. It is the suite's independent
// look at a node: what hauntty reports is compared with what this returns.
func (c *C) ssh(node, script string) cmdRes {
	return c.runCmd(30*time.Second, nil, nil, "ssh", node, script)
}

// sshIn is ssh with stdin.
func (c *C) sshIn(node, script string, stdin []byte) cmdRes {
	return c.runCmd(30*time.Second, nil, stdin, "ssh", node, script)
}

// ok asserts exit status 0 and returns the result.
func (c *C) ok(r cmdRes) cmdRes {
	if r.Code != 0 {
		c.Fatalf("command failed with exit %d: %s", r.Code, clip(strings.TrimSpace(r.Err), 400))
	}
	return r
}

// ExecResult is the `exec --json` object (docs/protocol.md).
type ExecResult struct {
	SID            string   `json:"sid"`
	SessionName    string   `json:"session_name"`
	ResolvedVia    string   `json:"resolved_via"`
	Seq            int      `json:"seq"`
	State          string   `json:"state"`
	RC             *int     `json:"rc"`
	StdoutLines    int      `json:"stdout_lines"`
	StderrLines    int      `json:"stderr_lines"`
	CWD            string   `json:"cwd"`
	BackgroundPIDs []int    `json:"background_pids"`
	DurationMS     int64    `json:"duration_ms"`
	QueuedBehind   int      `json:"queued_behind"`
	Stdout         []string `json:"stdout"`
	StdoutOffset   int      `json:"stdout_offset"`
	StdoutRef      string   `json:"stdout_ref"`
	Stderr         []string `json:"stderr"`
	StderrRef      string   `json:"stderr_ref"`
	Redactions     int      `json:"redactions"`
	TimedOut       bool     `json:"timed_out"`
	StdinBytes     int      `json:"stdin_bytes"`
	Error          string   `json:"error"`
	ErrorCode      string   `json:"error_code"`
	Hint           string   `json:"hint"`

	raw  map[string]json.RawMessage
	proc cmdRes
}

func (e ExecResult) rc() int {
	if e.RC == nil {
		return -999
	}
	return *e.RC
}

func (e ExecResult) has(key string) bool { _, ok := e.raw[key]; return ok }

// oneJSON asserts that out is exactly one JSON object on one line (the
// contract for every --json when stdout is not a terminal) and decodes it.
func (c *C) oneJSON(out string, v any) {
	trimmed := strings.TrimRight(out, "\n")
	if trimmed == "" {
		c.Fatalf("expected one JSON object on stdout, got nothing")
	}
	if strings.Contains(trimmed, "\n") {
		c.Errorf("--json printed %d lines on a pipe, want exactly one", strings.Count(trimmed, "\n")+1)
	}
	if err := json.Unmarshal([]byte(trimmed), v); err != nil {
		c.Fatalf("stdout is not one JSON object (%v): %s", err, clip(trimmed, 300))
	}
}

// execJSON runs `hauntty exec --json <args>` and decodes its one object.
func (c *C) execJSON(args ...string) ExecResult {
	return c.execJSONWith(nil, args...)
}

func (c *C) execJSONWith(stdin []byte, args ...string) ExecResult {
	r := c.runCmd(defaultTimeout, nil, stdin, c.bin, append([]string{"exec", "--json"}, args...)...)
	var e ExecResult
	c.oneJSON(r.Out, &e)
	_ = json.Unmarshal([]byte(strings.TrimSpace(r.Out)), &e.raw)
	e.proc = r
	return e
}

// done asserts the command completed (state done) with the given rc.
func (c *C) done(e ExecResult, wantRC int) ExecResult {
	if e.State != "done" {
		c.Fatalf("exec state %q (error_code %q: %s), want done", e.State, e.ErrorCode, e.Error)
	}
	if e.rc() != wantRC {
		c.Errorf("exec rc: got %d, want %d (stderr %q, error %q)", e.rc(), wantRC, e.Stderr, e.Error)
	}
	return e
}

// sh runs a command in a session and returns its stdout lines; it must exit 0.
func (c *C) sh(session, command string) []string {
	return c.done(c.execJSON("-s", session, command), 0).Stdout
}

// writeLocal creates a file in the client's work directory.
func (c *C) writeLocal(name string, data []byte, mode os.FileMode) string {
	p := "/work/" + name
	_ = os.Remove(p)
	if err := os.WriteFile(p, data, mode); err != nil {
		c.Fatalf("write %s: %v", p, err)
	}
	if err := os.Chmod(p, mode); err != nil { // WriteFile's mode is subject to umask
		c.Fatalf("chmod %s: %v", p, err)
	}
	return p
}

// clientHome is the home directory of the account every hauntty command of
// the suite runs as, in the client container. The client's state directory
// (targets, saved censuses) is clientHome + "/.hauntty".
const clientHome = "/home/ops"

// writeClientFile creates a file at an absolute path in the client container
// (parents are made 0700) and removes it when the case ends.
func (c *C) writeClientFile(path string, data []byte, mode os.FileMode) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		c.Fatalf("mkdir for %s: %v", path, err)
	}
	_ = os.Remove(path)
	if err := os.WriteFile(path, data, mode); err != nil {
		c.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil { // WriteFile's mode is subject to umask
		c.Fatalf("chmod %s: %v", path, err)
	}
	c.cleanups = append(c.cleanups, func() { _ = os.Remove(path) })
}

// clientTree lists every path under the client's home directory, sorted,
// leaving out what is inside the ssh and hauntty state directories.
func (c *C) clientTree() []string {
	r := c.runCmd(defaultTimeout, nil, nil, "sh", "-c",
		"find "+clientHome+" -mindepth 1 -not -path '"+clientHome+"/.hauntty/*' -not -path '"+clientHome+"/.ssh/*' | sort")
	if r.Code != 0 {
		c.Fatalf("listing %s failed: %s", clientHome, r.Err)
	}
	return r.lines()
}

// added returns the entries of after that are not in before.
func added(before, after []string) []string {
	seen := map[string]bool{}
	for _, p := range before {
		seen[p] = true
	}
	var out []string
	for _, p := range after {
		if !seen[p] {
			out = append(out, p)
		}
	}
	return out
}

// daemonPIDs returns the pids of the hauntty daemons `ops` runs on a node,
// read over plain ssh.
func (c *C) daemonPIDs(node string) []string {
	r := c.ssh(node, "pgrep -u "+estate.User+" -x hauntty -a || true")
	var pids []string
	for _, l := range r.lines() {
		f := strings.Fields(l)
		if len(f) >= 3 && f[2] == "daemon" {
			pids = append(pids, f[0])
		}
	}
	sort.Strings(pids)
	return pids
}

// listRow is one session line of `hauntty list`.
type listRow struct {
	Primary bool
	SID     string
	Name    string
	Ident   string // user@host
	IP      string
	Alive   bool
	CWD     string
	Running int // seq running now, 0 = idle
	Line    string
}

var listRowRe = regexp.MustCompile(`^(\*| ) ([0-9a-f]{8})\s+(\S+)\s+(\S+@\S+)(?: \(([^)]*)\))?\s+seq=(\d+)\s+\[(alive|dead)\]\s+cwd=(.*?)\s+created=\S+`)
var runningRe = regexp.MustCompile(`running=seq (\d+)`)

type listing struct {
	Rows     []listRow
	Daemons  map[string]string // primary SID -> the `daemon …` line of list -v
	Warnings []string          // lines starting with "!"
	Other    []string
	Raw      string
}

func (l listing) byName(name string) *listRow {
	for i := range l.Rows {
		if l.Rows[i].Name == name {
			return &l.Rows[i]
		}
	}
	return nil
}

func parseList(out string) listing {
	l := listing{Daemons: map[string]string{}, Raw: out}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		trim := strings.TrimSpace(line)
		switch {
		case trim == "":
		case listRowRe.MatchString(line):
			m := listRowRe.FindStringSubmatch(line)
			row := listRow{Primary: m[1] == "*", SID: m[2], Name: m[3], Ident: m[4], IP: m[5], Alive: m[7] == "alive", CWD: m[8], Line: line}
			if rm := runningRe.FindStringSubmatch(line); rm != nil {
				fmt.Sscanf(rm[1], "%d", &row.Running)
			}
			l.Rows = append(l.Rows, row)
		case strings.HasPrefix(trim, "daemon "):
			if f := strings.Fields(trim); len(f) >= 2 {
				l.Daemons[f[1]] = trim
			}
		case strings.HasPrefix(trim, "!"):
			l.Warnings = append(l.Warnings, trim)
		case strings.HasPrefix(trim, "last:"):
		default:
			l.Other = append(l.Other, trim)
		}
	}
	return l
}

func (c *C) list(args ...string) listing {
	r := c.ok(c.h(append([]string{"list"}, args...)...))
	return parseList(r.Out)
}

// waitFor polls cond every 250 ms until it is true or the deadline passes.
func waitFor(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// kv reads KEY=value lines (connect, spawn).
func kv(out string) map[string]string {
	m := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && !strings.ContainsAny(k, " \t") {
			m[k] = v
		}
	}
	return m
}

var sidRe = regexp.MustCompile(`^[0-9a-f]{8}$`)

// run executes one case and records its outcome.
func (s *suite) run(name string, body func(c *C)) { s.runCase(name, "", body) }

// runCase is run with a pointer into KNOWN_FAILURES.md, which makes the case
// a documented known failure: failing is recorded as KNOWN-FAIL and does not
// fail the run; passing is XPASS and does, so the entry gets removed. A case
// is registered as one by calling runCase with its pointer instead of run.
func (s *suite) runCase(name, pointer string, body func(c *C)) {
	res := caseResult{Name: name, Pointer: pointer}
	s.t.Run(name, func(t *testing.T) {
		c := &C{suite: s, name: name}
		fmt.Printf("\n=== CASE %s\n", name)
		start := time.Now()
		skipped := ""
		func() {
			defer func() {
				for i := len(c.cleanups) - 1; i >= 0; i-- {
					c.cleanups[i]()
				}
			}()
			defer func() {
				switch r := recover().(type) {
				case nil, stopCase:
				case skipCase:
					skipped = r.why
				default:
					panic(r)
				}
			}()
			switch {
			case s.only != nil && !s.only.MatchString(name) && !strings.HasPrefix(name, "connect/"):
				c.Skipf("not selected by E2E_ONLY")
			case s.broken != "" && !strings.HasPrefix(name, "teardown/"):
				c.Skipf("skipped: %s", s.broken)
			}
			body(c)
		}()
		res.Seconds = time.Since(start).Seconds()
		res.Failures = c.failures
		switch {
		case skipped != "":
			res.Status = statusSkip
			res.Failures = []string{skipped}
		case len(c.failures) == 0 && pointer == "":
			res.Status = statusPass
		case len(c.failures) == 0:
			res.Status = statusXPass
		case pointer != "":
			res.Status = statusKnownFail
		default:
			res.Status = statusFail
		}
		line := fmt.Sprintf("%-10s %s (%.2fs)", res.Status, name, res.Seconds)
		switch res.Status {
		case statusSkip:
			fmt.Printf("%s — %s\n", line, skipped)
			t.Skip(skipped)
		case statusKnownFail:
			fmt.Printf("%s — known failure, see %s\n", line, pointer)
			t.Skipf("known failure (%s): %s", pointer, strings.Join(c.failures, "; "))
		case statusXPass:
			fmt.Printf("%s — marked as a known failure (%s) but it passed: remove the marker\n", line, pointer)
			t.Errorf("unexpected pass of a known failure (%s)", pointer)
		case statusFail:
			fmt.Println(line)
			for _, f := range c.failures {
				fmt.Printf("           - %s\n", f)
			}
			t.Errorf("%d assertion(s) failed", len(c.failures))
		default:
			fmt.Println(line)
		}
	})
	s.results = append(s.results, res)
}

// summary prints the table and writes results.json when E2E_RESULTS is set.
func (s *suite) summary() {
	counts := map[string]int{}
	fmt.Printf("\n==== hauntty e2e summary: seed=%d nodes=%d engine=%s version=%q ====\n",
		s.est.Seed, s.est.NodeCount, envOr("E2E_ENGINE", "?"), s.version)
	for _, r := range s.results {
		counts[r.Status]++
		extra := ""
		switch r.Status {
		case statusKnownFail:
			extra = "  see " + r.Pointer
		case statusSkip, statusFail:
			if len(r.Failures) > 0 {
				extra = "  " + clip(r.Failures[0], 160)
			}
		case statusXPass:
			extra = "  passed, but marked known-failure: " + r.Pointer
		}
		fmt.Printf("%-10s %-44s %6.2fs%s\n", r.Status, r.Name, r.Seconds, extra)
	}
	verdict := "OK"
	if counts[statusFail]+counts[statusXPass] > 0 || (counts[statusSkip] > 0 && s.only == nil) {
		verdict = "FAILED"
	}
	fmt.Printf("---- %d cases: %d passed, %d failed, %d known failures, %d unexpected passes, %d skipped — %s\n",
		len(s.results), counts[statusPass], counts[statusFail], counts[statusKnownFail], counts[statusXPass], counts[statusSkip], verdict)

	if p := os.Getenv("E2E_RESULTS"); p != "" {
		doc := map[string]any{
			"seed": s.est.Seed, "nodes": s.est.NodeCount, "engine": envOr("E2E_ENGINE", "?"),
			"version": s.version, "verdict": verdict, "counts": counts, "cases": s.results,
		}
		if b, err := json.MarshalIndent(doc, "", "  "); err == nil {
			_ = os.WriteFile(p, append(b, '\n'), 0o644)
		}
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// loadEstate reads the answer key and checks it against a fresh generation
// from its own seed: a key that was edited by hand, or written by another
// version of the generator than the one compiled into this driver, is
// refused rather than trusted.
func loadEstate(t *testing.T, path string) *estate.Estate {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read answer key: %v", err)
	}
	var onDisk estate.Estate
	if err := json.Unmarshal(b, &onDisk); err != nil {
		t.Fatalf("parse answer key %s: %v", path, err)
	}
	fresh, err := estate.Generate(onDisk.Seed, onDisk.NodeCount, onDisk.SubnetPrefix)
	if err != nil {
		t.Fatalf("regenerate estate: %v", err)
	}
	want, _ := json.Marshal(fresh)
	got, _ := json.Marshal(&onDisk)
	if !bytes.Equal(want, got) {
		t.Fatalf("answer key %s does not match Generate(seed=%d, nodes=%d): the key and the estate have drifted",
			path, onDisk.Seed, onDisk.NodeCount)
	}
	return fresh
}
