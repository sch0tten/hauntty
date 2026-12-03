package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// writeStateFile puts content where the client's record is read from.
func writeStateFile(t *testing.T, dir, content string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, stateFileName)
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // WriteFile's mode passes through the umask
		t.Fatal(err)
	}
	return path
}

const boundRecord = `{"version": 2, "daemons": {"%s": {"target": "ops@node01", "names": {"prod": "operator"}}}}`

// The record decides where a command runs, so it is read only as what this
// account wrote. A file that is anything else binds nothing, and the reason
// is in the error.
func TestStateFileIsAcceptedOnlyAsTheCallersOwn(t *testing.T) {
	good := fmt.Sprintf(boundRecord, "aaaa1111")
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  string // substring of the error; "" = accepted
	}{
		{"owner only", func(t *testing.T, dir string) { writeStateFile(t, dir, good, 0o600) }, ""},
		{"readable by others", func(t *testing.T, dir string) { writeStateFile(t, dir, good, 0o644) }, ""},
		{"writable by group", func(t *testing.T, dir string) { writeStateFile(t, dir, good, 0o660) }, "writable by group or others"},
		{"writable by others", func(t *testing.T, dir string) { writeStateFile(t, dir, good, 0o606) }, "writable by group or others"},
		{"a symbolic link", func(t *testing.T, dir string) {
			real := filepath.Join(t.TempDir(), "elsewhere.json")
			if err := os.WriteFile(real, []byte(good), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, filepath.Join(dir, stateFileName)); err != nil {
				t.Fatal(err)
			}
		}, "symbolic link"},
		{"a directory", func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, stateFileName), 0o700); err != nil {
				t.Fatal(err)
			}
		}, "not a regular file"},
		{"a FIFO", func(t *testing.T, dir string) {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(filepath.Join(dir, stateFileName), 0o600); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
		}, "not a regular file"},
		{"larger than the limit", func(t *testing.T, dir string) {
			writeStateFile(t, dir, good+strings.Repeat(" ", stateMaxBytes), 0o600)
		}, "the limit is"},
		{"not JSON", func(t *testing.T, dir string) { writeStateFile(t, dir, "{", 0o600) }, "not a JSON object"},
		{"a later format", func(t *testing.T, dir string) {
			writeStateFile(t, dir, `{"version": 3, "daemons": {}}`, 0o600)
		}, "format version 3"},
		{"neither format", func(t *testing.T, dir string) {
			writeStateFile(t, dir, `{"aaaa1111": {"target": "ops@node01"}}`, 0o600)
		}, "neither this format nor the earlier one"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t, useStateDir(t))
			st, err := loadState()
			if tc.want == "" {
				if err != nil || st.Daemons["aaaa1111"] == nil || st.Daemons["aaaa1111"].Names["prod"] != namedByOperator {
					t.Fatalf("loadState = %+v, %v", st.Daemons, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), stateFileName) {
				t.Errorf("err = %v, want one that names the file and says %q", err, tc.want)
			}
			if len(st.Daemons) != 0 {
				t.Errorf("a refused file still bound %+v", st.Daemons)
			}
		})
	}
	// The owner rule, on what stat reported: the test cannot create a file
	// that another account owns.
	fi, err := os.Stat(writeStateFile(t, useStateDir(t), good, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkOwnStateFile(fi, uint32(os.Geteuid())+1); err == nil || !strings.Contains(err.Error(), "owned by uid") {
		t.Errorf("a file of another account: %v", err)
	}
}

// With a record that is not accepted, a name does not resolve at all, not
// even to the one daemon that lists it: the command stays on the client and
// the error names the file and the reason. The socket's own ID still works.
func TestRefusedStateFileResolvesNoName(t *testing.T) {
	dir := useStateDir(t)
	t.Setenv("HAUNTTY_SID", "")
	d := startScriptedDaemon(t, ackExec)
	d.Unbound = true
	d.Sessions = []protocol.SessionInfo{{SID: d.SID, Name: "prod", Host: "node01", User: "ops", Primary: true, Alive: true}}
	path := writeStateFile(t, dir, fmt.Sprintf(boundRecord, d.SID), 0o600)

	if _, _, err := runCLI(t, "exec", "-s", "prod", "--json", "-t", "2", "true"); err != nil {
		t.Fatalf("with the record as this account wrote it: %v", err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := runCLI(t, "exec", "-s", "prod", "--json", "-t", "2", "true")
	if !silentExit(err, 1) {
		t.Errorf("err = %v", err)
	}
	m := oneJSON(t, stdout)
	if msg, _ := m["error"].(string); m["error_code"] != "client_state_rejected" || !strings.Contains(msg, path) || !strings.Contains(msg, "writable by group or others") {
		t.Errorf("result = %v", m)
	}
	// A socket is still forwarded here, so the form that writes a new record
	// is the one that types the session ID: a plain connect would be refused
	// for reporting the ID of a live local socket.
	if msg, _ := m["error"].(string); !strings.Contains(msg, "hauntty connect <user@host> --sid <SID>") {
		t.Errorf("the refusal does not name the connect form that works with a forwarded socket: %q", msg)
	}
	if got := newRecordCommand(0); !strings.Contains(got, "--name <name>") {
		t.Errorf("with nothing forwarded: %q", got)
	}
	stdout, _, _ = runCLI(t, "exec", "--each", "prod", "--json", "-t", "2", "true")
	if !strings.Contains(stdout, "client_state_rejected") {
		t.Errorf("--each resolved a name through a refused record: %s", stdout)
	}
	if n := len(d.requests(protocol.OpExec)); n != 1 {
		t.Errorf("the daemon received %d commands, want only the one sent while the record was accepted", n)
	}
	if _, _, err := runCLI(t, "exec", "-s", d.SID, "--json", "-t", "2", "true"); err != nil {
		t.Errorf("the socket's own ID: %v", err)
	}

	// The command the refusal names writes a new record: the refused file
	// is replaced, not built upon, the operator is told, and the name that
	// connect binds is a ref again.
	var name string
	stderr := captureStderr(t, func() {
		name, err = bindConnected(d.SID, "ops@node01", d.SID, "prod", "prod")
	})
	if err != nil || name != "prod" || !strings.Contains(stderr, "it was replaced") || !strings.Contains(stderr, "writable by group or others") {
		t.Errorf("connect over a refused record: name %q, %v, stderr %q", name, err, stderr)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the new record: %v, %v", fi, err)
	}
	if _, _, err := runCLI(t, "exec", "-s", "prod", "--json", "-t", "2", "true"); err != nil {
		t.Errorf("after connect wrote a new record: %v", err)
	}
}

// What an earlier build wrote (session ID to ssh target) is read as targets
// with nothing bound through them: a target was typed by the operator, a
// name was never recorded and is not made up.
func TestStateOfAnEarlierBuildKeepsTargetsAndBindsNoName(t *testing.T) {
	st, err := parseState([]byte(`{"aaaa1111": "ops@node01", "cccc3333": "node02", "not-a-sid": "x", "eeee5555": ""}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Daemons) != 2 || st.Daemons["aaaa1111"].Target != "ops@node01" || st.Daemons["cccc3333"].Target != "node02" {
		t.Fatalf("daemons = %+v", st.Daemons)
	}
	for sid, d := range st.Daemons {
		if len(d.Names) != 0 || len(d.SIDs) != 0 {
			t.Errorf("%s: an earlier entry binds %+v", sid, d)
		}
	}
	if st.targetOf("aaaa1111") != "ops@node01" {
		t.Errorf("targetOf = %q", st.targetOf("aaaa1111"))
	}
	if st, err := parseState(nil); err != nil || len(st.Daemons) != 0 {
		t.Errorf("an empty file: %+v, %v", st, err)
	}
}

// The record is replaced, never written in place: the file is 0600, no
// temporary file is left beside it, and a symlink planted at its name is
// replaced by the file instead of being written through.
func TestStateIsWrittenByRename(t *testing.T) {
	dir := useStateDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, stateFileName)
	if err := os.Symlink(victim, path); err != nil {
		t.Fatal(err)
	}
	err := rememberTarget("aaaa1111", "ops@node01")
	if err == nil || !strings.Contains(err.Error(), "symbolic link") || !strings.Contains(err.Error(), "replaced") {
		t.Errorf("the update that replaced a file it did not accept said: %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "untouched" {
		t.Errorf("the write went through the symlink: %q", b)
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the record is %v, %v; want a regular file, mode 0600", fi, err)
	}
	if targetFor("aaaa1111") != "ops@node01" {
		t.Errorf("the record does not hold the entry: %q", targetFor("aaaa1111"))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != stateFileName && e.Name() != stateLockName {
			t.Errorf("left beside the record: %s", e.Name())
		}
	}
	// An update that changes nothing does not rewrite the file.
	before, _ := os.Stat(path)
	if err := rememberTarget("aaaa1111", "ops@node01"); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(path); !os.SameFile(before, after) {
		t.Error("an update that changed nothing replaced the file")
	}
}

// TestHelperBindProcess is not a test: re-executed by
// TestConcurrentBindingsLoseNothing, it is one agent's process binding
// session names through one socket, one update per name.
func TestHelperBindProcess(t *testing.T) {
	dir := os.Getenv("HAUNTTY_TEST_BIND_DIR")
	if dir == "" {
		t.Skip("helper process of TestConcurrentBindingsLoseNothing")
	}
	stateDir = func() (string, error) { return dir, nil }
	psid, prefix := os.Getenv("HAUNTTY_TEST_BIND_PSID"), os.Getenv("HAUNTTY_TEST_BIND_PREFIX")
	for i := 0; i < 25; i++ {
		b := sessionBinding{PSID: psid, Target: "ops@node01", SID: psid, Name: fmt.Sprintf("%s-%d", prefix, i), NamedBy: namedByOperator}
		if bound, _, err := b.record(); err != nil || !bound {
			t.Fatalf("bind %s: bound=%v err=%v", b.Name, bound, err)
		}
	}
}

// Agents that share a client machine connect and spawn at the same moment,
// from separate processes. Every one of their bindings is in the record
// afterwards: an update reads the file inside the lock it writes under, so
// no writer works from a copy another writer has since replaced.
func TestConcurrentBindingsLoseNothing(t *testing.T) {
	dir := useStateDir(t)
	const procs, perProc = 6, 25
	psids := []string{"aaaa1111", "cccc3333"}
	var wg sync.WaitGroup
	errs := make([]error, procs)
	outs := make([][]byte, procs)
	for p := 0; p < procs; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperBindProcess$")
			cmd.Env = append(os.Environ(), "HAUNTTY_TEST_BIND_DIR="+dir,
				"HAUNTTY_TEST_BIND_PSID="+psids[p%len(psids)], fmt.Sprintf("HAUNTTY_TEST_BIND_PREFIX=agent%d", p))
			outs[p], errs[p] = cmd.CombinedOutput()
		}(p)
	}
	// This process binds too, from several goroutines.
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perProc; i++ {
				bindSession(t, sessionBinding{PSID: psids[g%len(psids)], Target: "ops@node01", SID: psids[g%len(psids)], Name: fmt.Sprintf("local%d-%d", g, i)})
			}
		}(g)
	}
	wg.Wait()
	for p, err := range errs {
		if err != nil {
			t.Fatalf("process %d: %v\n%s", p, err, outs[p])
		}
	}
	st, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, psid := range psids {
		if st.Daemons[psid] == nil {
			t.Fatalf("no entry for socket %s", psid)
		}
		total += len(st.Daemons[psid].Names)
	}
	if want := (procs + 4) * perProc; total != want {
		t.Errorf("%d names are bound, want %d: an update was lost", total, want)
	}
	for p := 0; p < procs; p++ {
		for i := 0; i < perProc; i++ {
			if name := fmt.Sprintf("agent%d-%d", p, i); st.Daemons[psids[p%len(psids)]].Names[name] != namedByOperator {
				t.Fatalf("%s is not bound", name)
			}
		}
	}
}

// Housekeeping removes what a socket bound when the socket is gone, and
// what a daemon no longer lists from that daemon's own entry. Neither can
// be made to touch another socket's entry.
func TestForgettingIsPerSocket(t *testing.T) {
	useStateDir(t)
	bindSession(t, sessionBinding{PSID: "aaaa1111", Target: "ops@node01", SID: "aaaa1111", Name: "prod"})
	bindSession(t, sessionBinding{PSID: "aaaa1111", SID: "bbbb2222", Name: "build"})
	bindSession(t, sessionBinding{PSID: "cccc3333", Target: "ops@node02", SID: "cccc3333", Name: "main"})

	// node02's daemon lists none of node01's sessions, and claims a few.
	lying := []protocol.SessionInfo{{SID: "cccc3333", Name: "main", Primary: true}, {SID: "bbbb2222", Name: "prod"}}
	st, _ := loadState()
	if err := forgetEndedSessions("cccc3333", lying, st); err != nil {
		t.Fatal(err)
	}
	st, _ = loadState()
	if d := st.Daemons["aaaa1111"]; d == nil || d.Names["prod"] == "" || d.Names["build"] == "" || !containsString(d.SIDs, "bbbb2222") {
		t.Fatalf("another daemon's list removed bindings of aaaa1111: %+v", d)
	}
	// node01's own daemon no longer lists the spawned session. Meanwhile
	// another process spawned and bound a session through the same socket,
	// after the list was taken: nothing is dropped on the strength of a
	// list that is older than the entry.
	listed := []protocol.SessionInfo{{SID: "aaaa1111", Name: "prod", Primary: true}}
	bindSession(t, sessionBinding{PSID: "aaaa1111", SID: "dddd4444", Name: "just-spawned"})
	if err := forgetEndedSessions("aaaa1111", listed, st); err != nil {
		t.Fatal(err)
	}
	st, _ = loadState()
	if d := st.Daemons["aaaa1111"]; d == nil || d.Names["just-spawned"] == "" || d.Names["build"] == "" || !containsString(d.SIDs, "dddd4444") {
		t.Fatalf("a list taken before a session was bound made the client forget it: %+v", d)
	}
	// With the record read before the list, as `list` does, what the daemon
	// no longer lists goes.
	listed = append(listed, protocol.SessionInfo{SID: "dddd4444", Name: "just-spawned"})
	if err := forgetEndedSessions("aaaa1111", listed, st); err != nil {
		t.Fatal(err)
	}
	st, _ = loadState()
	if d := st.Daemons["aaaa1111"]; d == nil || d.Names["prod"] == "" || d.Names["just-spawned"] == "" || d.Names["build"] != "" || containsString(d.SIDs, "bbbb2222") {
		t.Errorf("after its own daemon stopped listing build: %+v", d)
	}

	if err := forgetGoneSockets(func(sid string) bool { return sid == "aaaa1111" }); err != nil {
		t.Fatal(err)
	}
	st, _ = loadState()
	if st.Daemons["aaaa1111"] == nil || st.Daemons["cccc3333"] != nil {
		t.Errorf("after the socket of cccc3333 was gone: %+v", st.Daemons)
	}
	if err := forgetTarget("aaaa1111"); err != nil {
		t.Fatal(err)
	}
	if st, _ = loadState(); len(st.Daemons) != 0 {
		t.Errorf("after forgetTarget: %+v", st.Daemons)
	}
}

// Looking something up, or forgetting what was never recorded, creates
// nothing: a machine that never connected has no state directory.
func TestReadingTheRecordCreatesNothing(t *testing.T) {
	dir := useStateDir(t)
	if targetFor("aaaa1111") != "" {
		t.Error("a target out of nowhere")
	}
	if err := forgetTarget("aaaa1111"); err != nil {
		t.Error(err)
	}
	if err := forgetGoneSockets(func(string) bool { return false }); err != nil {
		t.Error(err)
	}
	if st, _ := loadState(); forgetEndedSessions("aaaa1111", nil, st) != nil {
		t.Error("forgetEndedSessions on an empty record failed")
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("the state directory was created: %v", err)
	}
}
