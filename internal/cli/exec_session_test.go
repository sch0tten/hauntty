package cli

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The command line against a real daemon: the test binary runs `hauntty
// exec`, `wait`, `poll`, `spawn` and `kill` in-process, and a daemon in a
// subprocess runs a real bash on a PTY. What is asserted is the contract an
// agent parses: the one JSON object, the text lines, the exit status.

// lines returns a JSON array field as strings.
func lines(t *testing.T, m map[string]any, key string) []string {
	t.Helper()
	raw, _ := m[key].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if !ok {
			t.Fatalf("%s is not an array of strings: %v", key, m[key])
		}
		out = append(out, s)
	}
	return out
}

func itoa(n int) string { return strconv.Itoa(n) }

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// runExecJSON runs one command with --json and returns the parsed result.
func runExecJSON(t *testing.T, ref string, args ...string) map[string]any {
	t.Helper()
	stdout, stderr, err := runCLI(t, append([]string{"exec", "-s", ref, "--json", "-t", "30"}, args...)...)
	if err != nil {
		t.Fatalf("exec %q: %v\nstdout: %s\nstderr: %s", args, err, stdout, stderr)
	}
	return oneJSON(t, stdout)
}

func TestExecCommandLineAgainstARealSession(t *testing.T) {
	useStateDir(t)
	t.Setenv("HAUNTTY_LEAN", "")
	t.Setenv("HAUNTTY_JSON_PRETTY", "")
	t.Setenv("HAUNTTY_SID", "")
	sid, _ := startTestDaemon(t, "work")
	bindSession(t, sessionBinding{PSID: sid, Target: "ops@node01.invalid", SID: sid, Name: "work"}) // what `connect --name work` records

	t.Run("the JSON result carries rc, both streams and how the ref resolved", func(t *testing.T) {
		m := runExecJSON(t, "work", "echo out; echo err >&2; (exit 3)")
		if m["state"] != "done" || m["rc"] != float64(3) || m["sid"] != sid || m["session_name"] != "work" || m["resolved_via"] != "name" {
			t.Errorf("result = %v", m)
		}
		// The subshell is a job of its own: on a loaded macOS host bash can
		// add its job-control notice to the stderr record (jobnotice_test.go).
		stderr, notices := ownLines(lines(t, m, "stderr"))
		if !reflect.DeepEqual(lines(t, m, "stdout"), []string{"out"}) || !reflect.DeepEqual(stderr, []string{"err"}) ||
			m["stdout_lines"] != float64(1) || m["stderr_lines"] != float64(1+notices) {
			t.Errorf("streams: %v", m)
		}
		if cwd, _ := m["cwd"].(string); !filepath.IsAbs(cwd) {
			t.Errorf("cwd = %v", m["cwd"])
		}
		if via := runExecJSON(t, sid, "true")["resolved_via"]; via != "sid" {
			t.Errorf("a SID ref resolved via %v", via)
		}
	})

	t.Run("the text form ends with the output after a rule", func(t *testing.T) {
		stdout, _, err := runCLI(t, "exec", "-s", sid, "-t", "30", `printf 'a\nb\n'`)
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`(?s)^seq: \d+\ncmd: printf 'a\\nb\\n'\nrc: 0\nstdout_lines: 2\nstderr_lines: 0\ncwd: /.*\nelapsed: [0-9.]+s\n---\na\nb\n$`).MatchString(stdout) {
			t.Errorf("stdout:\n%s", stdout)
		}
	})

	t.Run("--raw is the command's stdout and its exit status, nothing else", func(t *testing.T) {
		stdout, stderr, err := runCLI(t, "exec", "-s", "work", "--raw", "-t", "30", "echo only; echo diag >&2; (exit 4)")
		if !silentExit(err, 4) {
			t.Errorf("err = %v, want the command's exit status 4", err)
		}
		if stdout != "only\n" || ownText(stderr) != "diag\n" {
			t.Errorf("stdout=%q stderr=%q", stdout, stderr)
		}
		if _, _, err := runCLI(t, "exec", "-s", "work", "--raw", "-t", "30", "true"); err != nil {
			t.Errorf("rc 0 under --raw returned %v", err)
		}
	})

	t.Run("shell state persists between commands; --cwd and --script do not move it", func(t *testing.T) {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runExecJSON(t, "work", "cd / && export HX_STATE=kept")
		if got := lines(t, runExecJSON(t, "work", "--cwd", dir, "pwd"), "stdout"); !reflect.DeepEqual(got, []string{dir}) {
			t.Errorf("--cwd %s ran in %v", dir, got)
		}
		script := filepath.Join(dir, "s.sh")
		if err := os.WriteFile(script, []byte("cd /tmp\nHX_STATE=changed\necho \"$1|$2\"\nexit 7\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m := runExecJSON(t, "work", "--script", script, "--", "a b", "$HOME")
		if m["rc"] != float64(7) || !reflect.DeepEqual(lines(t, m, "stdout"), []string{"a b|$HOME"}) {
			t.Errorf("script: %v", m)
		}
		// The script changed directory, set a variable and exited: none of it
		// reached the session's shell, which is the same shell as before.
		if got := lines(t, runExecJSON(t, "work", "pwd; echo $HX_STATE"), "stdout"); !reflect.DeepEqual(got, []string{"/", "kept"}) {
			t.Errorf("after --cwd and a script that exits, the session is at %v", got)
		}
	})

	t.Run("a secret on stdin reaches the command and no result", func(t *testing.T) {
		const secret = "hx-secret-0f9a8b7c6d5e" // gitleaks:allow (a value invented for this test)
		file := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(file, []byte(secret+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, err := runCLI(t, "exec", "-s", "work", "--json", "-t", "30", "--stdin-file", file, "read -r tok; echo \"got ${#tok} bytes: $tok\"")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(stdout, secret) || strings.Contains(stderr, secret) {
			t.Fatalf("the secret is in the result:\n%s%s", stdout, stderr)
		}
		m := oneJSON(t, stdout)
		got := lines(t, m, "stdout")
		if len(got) != 1 || !strings.HasPrefix(got[0], "got 22 bytes: ") || m["stdin_bytes"] != float64(len(secret)+1) || m["redactions"] == nil {
			t.Errorf("result = %v", m)
		}
	})

	t.Run("output over the inline limit is counted and referenced, or tailed", func(t *testing.T) {
		m := runExecJSON(t, "work", "--max-lines", "2", "seq 1 5")
		seq := int(m["seq"].(float64))
		ref := "hauntty read -s work --seq " + itoa(seq) + " --stream stdout"
		if m["stdout_lines"] != float64(5) || m["stdout"] != nil || m["stdout_ref"] != ref {
			t.Errorf("over the limit: %v", m)
		}
		m = runExecJSON(t, "work", "--max-lines", "2", "--tail", "2", "seq 1 5")
		if !reflect.DeepEqual(lines(t, m, "stdout"), []string{"4", "5"}) || m["stdout_offset"] != float64(3) || m["stdout_ref"] == nil {
			t.Errorf("--tail 2: %v", m)
		}
		m = runExecJSON(t, "work", "--meta-only", "seq 1 2")
		if m["stdout"] != nil || m["stdout_lines"] != float64(2) || m["stdout_ref"] == nil {
			t.Errorf("--meta-only: %v", m)
		}
	})

	t.Run("a started command is collected by wait and poll; meanwhile the session refuses a second one", func(t *testing.T) {
		// The command runs until the checks below are made: a "sleep 1.5"
		// could end first on a loaded machine.
		gate := filepath.Join(t.TempDir(), "release")
		release := func() { os.WriteFile(gate, nil, 0o600) }
		t.Cleanup(release)
		m := runExecJSON(t, "work", "-w=false", "until [ -e "+gate+" ]; do sleep 0.05; done; echo late")
		if m["state"] != "started" || m["rc"] != nil {
			t.Fatalf("-w=false: %v", m)
		}
		seq := itoa(int(m["seq"].(float64)))

		stdout, _, err := runCLI(t, "exec", "-s", "work", "--json", "-t", "30", "echo must-not-run")
		if !silentExit(err, 1) {
			t.Errorf("exec on a busy session: err = %v", err)
		}
		busy := oneJSON(t, stdout)
		if busy["state"] != "error" || busy["error_code"] != "session_busy" || itoa(int(busy["seq"].(float64))) != seq {
			t.Errorf("busy refusal: %v", busy)
		}
		if stdout, _, err := runCLI(t, "poll", "-s", "work", "--seq", seq); err != nil || stdout != "state: running\n" {
			t.Errorf("poll while running: %q, %v", stdout, err)
		}

		release()
		stdout, _, err = runCLI(t, "wait", "-s", "work", "--seq", seq, "-t", "30")
		// Each sleep is a job of its own: on a loaded macOS host bash can add
		// its job-control notice to the stderr record (jobnotice_test.go).
		_, notices := ownLines(recordLines(t, "work", seq, "stderr"))
		if err != nil || stdout != "state: done\nrc: 0\nstdout_lines: 1\nstderr_lines: "+itoa(notices)+"\n" {
			t.Errorf("wait --seq: %q, %v", stdout, err)
		}
		if stdout, _, err := runCLI(t, "poll", "-s", "work", "--seq", seq); err != nil || stdout != "state: done\nrc: 0\n" {
			t.Errorf("poll when done: %q, %v", stdout, err)
		}
		// The refused command never ran: the next sequence number is the one after the sleep.
		next := runExecJSON(t, "work", "echo after")
		if itoa(int(next["seq"].(float64))) != itoa(atoi(t, seq)+1) {
			t.Errorf("seq after the refusal is %v, want %d: the refused command took a number", next["seq"], atoi(t, seq)+1)
		}
	})

	t.Run("wait says what it was not given, and times out as an error", func(t *testing.T) {
		if _, _, err := runCLI(t, "wait", "-s", "work"); err == nil || !strings.Contains(err.Error(), "exactly one of --pid, --seq or --file") {
			t.Errorf("wait with no target: %v", err)
		}
		if _, _, err := runCLI(t, "wait", "-s", "work", "--seq", "1", "--match", "x"); err == nil || !strings.Contains(err.Error(), "--match needs --file") {
			t.Errorf("--match without --file: %v", err)
		}
		missing := filepath.Join(t.TempDir(), "never")
		stdout, _, err := runCLI(t, "wait", "-s", "work", "--file", missing, "-t", "1")
		if err == nil || !strings.Contains(err.Error(), "wait timed out") || !strings.Contains(stdout, "state: timeout\n") {
			t.Errorf("wait for a file that never appears: %q, %v", stdout, err)
		}
		log := filepath.Join(t.TempDir(), "job.log")
		if err := os.WriteFile(log, []byte("starting\njob DONE in 3s\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stdout, _, err = runCLI(t, "wait", "-s", "work", "--file", log, "--match", "DONE|FAILED", "-t", "10")
		if err != nil || stdout != "state: matched\nline: job DONE in 3s\n" {
			t.Errorf("wait --file --match: %q, %v", stdout, err)
		}
	})

	t.Run("a spawned session is its own shell and ends alone; the primary takes the daemon with it", func(t *testing.T) {
		stdout, _, err := runCLI(t, "spawn", "-s", "work", "--name", "side")
		if err != nil {
			t.Fatal(err)
		}
		sm := regexp.MustCompile(`^HAUNTTY_SID=([0-9a-f]{8})\nHAUNTTY_NAME=side\n$`).FindStringSubmatch(stdout)
		if sm == nil {
			t.Fatalf("spawn printed %q", stdout)
		}
		pidWork := lines(t, runExecJSON(t, "work", "echo $$"), "stdout")
		pidSide := lines(t, runExecJSON(t, "side", "echo $$"), "stdout")
		if len(pidWork) != 1 || len(pidSide) != 1 || pidWork[0] == pidSide[0] {
			t.Errorf("the two sessions are shells %v and %v", pidWork, pidSide)
		}
		if _, _, err := runCLI(t, "kill", "work"); err == nil || !strings.Contains(err.Error(), "is the primary session") || !strings.Contains(err.Error(), "side ("+sm[1]) {
			t.Errorf("killing the primary beside a live session: %v", err)
		}
		if stdout, _, err := runCLI(t, "kill", "side"); err != nil || !strings.Contains(stdout, "a spawned session") {
			t.Errorf("kill side: %q, %v", stdout, err)
		}
		if _, _, err := runCLI(t, "exec", "-s", "side", "--json", "true"); err == nil {
			t.Error("the killed session still takes commands")
		}
		if got := lines(t, runExecJSON(t, "work", "echo $$"), "stdout"); !reflect.DeepEqual(got, pidWork) {
			t.Errorf("the primary's shell changed from %v to %v when a spawned session was killed", pidWork, got)
		}

		stdout, _, err = runCLI(t, "kill", "work")
		if err != nil || !strings.Contains(stdout, "it was the primary") {
			t.Errorf("kill work: %q, %v", stdout, err)
		}
		stdout, _, err = runCLI(t, "exec", "-s", sid, "--json", "true")
		var se *sessionError
		if !errors.As(err, &se) || oneJSON(t, stdout)["error_code"] != se.Code || !strings.HasPrefix(se.Code, "session_") && se.Code != "no_sessions" {
			t.Errorf("exec after the daemon was stopped: %v\n%s", err, stdout)
		}
	})
}
