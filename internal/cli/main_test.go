package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// TestMain keeps the suite off the machine it runs on: the socket directory
// and $HOME are private to this run (see package testenv), so the client
// state directory, which is derived from the home directory, is too.
func TestMain(m *testing.M) {
	testenv.Main(m, &protocol.SocketDir, func() {
		// The daemon command's --base-dir default was computed when the
		// package was initialised, before $HOME was redirected.
		daemonCmd.Flags().Lookup("base-dir").Value.Set(daemon.DefaultBaseDir())
		// No test opens an ssh connection: a test that reaches connect
		// without a stand-in of its own fails here instead of dialling a
		// real host.
		connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
			return nil, fmt.Errorf("test: connect %s was not stubbed (tests never open ssh)", target)
		}
	})
}

// useStateDir gives a test a client state directory of its own and returns
// it: the directory that is ~/.hauntty in production.
func useStateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), ".hauntty")
	saved := stateDir
	stateDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { stateDir = saved })
	return dir
}

// recordOf returns the client's record as it is after the operator created,
// through each socket, every session that socket's daemon lists: each
// session's ID and name are bound to the socket it is listed on, and the
// socket's target is the user and host its primary reports. Tests of
// what follows resolution start from it; tests of resolution itself build
// the record they are about.
func recordOf(all []sessionCandidate) *clientState {
	st := &clientState{Version: stateVersion, Daemons: map[string]*daemonBinding{}}
	for _, c := range all {
		psid := socketSID(c.Sock)
		d := st.daemon(psid)
		if c.Info.Primary && c.Info.Host != "" && d.Target == "" {
			d.Target = c.Info.User + "@" + c.Info.Host // as `connect <user>@<host>` records it
		}
		if c.Info.SID != psid && !containsString(d.SIDs, c.Info.SID) {
			d.SIDs = append(d.SIDs, c.Info.SID)
		}
		if c.Info.Name != "" {
			if d.Names == nil {
				d.Names = map[string]string{}
			}
			d.Names[c.Info.Name] = namedByOperator
		}
	}
	return st
}

// bindSession writes one binding into the client's record, as the command
// that created the session would have, and fails the test if it is not
// bound afterwards.
func bindSession(t *testing.T, b sessionBinding) {
	t.Helper()
	if b.NamedBy == "" {
		b.NamedBy = namedByOperator
	}
	bound, _, err := b.record()
	if err != nil || b.Name != "" && !bound {
		t.Fatalf("bind %+v: bound=%v err=%v", b, bound, err)
	}
}

// captureStderr runs fn with os.Stderr redirected and returns what it wrote.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	func() {
		defer func() {
			os.Stderr = saved
			w.Close()
		}()
		fn()
	}()
	return <-done
}

// stateDirOf returns the client state directory the code under test uses
// right now.
func stateDirOf(t *testing.T) string {
	t.Helper()
	dir, err := stateDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
