// Package testenv keeps a test binary off the machine it runs on.
//
// hauntty's defaults are two shared places: /tmp, where a daemon's socket is
// published and a client looks for every daemon, and ~/.hauntty, where a
// daemon keeps its records and a client its target cache and saved censuses.
// On a developer's machine both are in use: a test that listed the sockets
// in /tmp would probe the operator's live sessions, and one that cleaned up
// would drop their tunnels.
//
// Every package's TestMain therefore calls Main, which gives the test binary
// one private root for its whole run and removes it afterwards:
//
//	<root>/s      the socket directory (the variable handed to Main)
//	<root>/home   $HOME, so that ~/.hauntty and anything else derived from
//	              the home directory resolves inside the root
//	<root>/tmp    $TMPDIR, so that t.TempDir and every temporary file the
//	              code under test makes are inside the root as well
//	<root>/d*     the directories ShortDir hands out
//
// Redirecting paths protects against code that is right. Main also confines
// the test binary through internal/osguard, which protects against code that
// is wrong: from then on the binary can list and signal only processes its
// own run started, and can remove or rename only paths inside the root. A
// call that was refused fails the run.
//
// It is imported by tests only. Of this module it imports osguard alone,
// which imports nothing of the module: the other packages hand it the
// variables to redirect, so that a package's own tests can use it without
// an import cycle.
package testenv

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sch0tten/hauntty/internal/osguard"
)

// Environment a test binary passes to the helper processes it starts from
// itself (a daemon in a subprocess, a stand-in for ssh): they run TestMain
// again, and must land in the parent's root, not in one of their own.
const (
	rootEnv     = "HAUNTTY_TEST_ROOT"
	hostHomeEnv = "HAUNTTY_TEST_HOST_HOME"
)

// maxBase is the longest temp directory the root is created in. A unix
// socket address holds 104 bytes on macOS, where the default temp directory
// alone is about fifty; a daemon's socket is <root>/d…/<sid>/hauntty.sock.
const maxBase = 24

var (
	root string
	// ownsRoot is true in the test binary that made the root, false in the
	// helper processes it starts from itself. Only the owner removes the
	// root and reports what the run was refused.
	ownsRoot bool
)

// Main isolates the test binary and runs m. socketDir is the package
// variable that names the socket directory (protocol.SocketDir). Each after
// runs once the isolation is in place and before the first test: it is for
// package state that was derived from the environment at init time.
//
//	func TestMain(m *testing.M) { testenv.Main(m, &protocol.SocketDir) }
func Main(m *testing.M, socketDir *string, after ...func()) {
	cleanup, err := isolate(socketDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testenv:", err)
		os.Exit(2)
	}
	for _, f := range after {
		f()
	}
	code := m.Run()
	if refused := osguard.Violations(); len(refused) > 0 && ownsRoot {
		fmt.Fprintf(os.Stderr, "testenv: this run tried %d time(s) to reach something it did not create:\n", len(refused))
		for _, v := range refused {
			fmt.Fprintln(os.Stderr, "  "+v)
		}
		if code == 0 {
			code = 1
		}
	}
	cleanup()
	os.Exit(code)
}

// Helper confines a process that a test binary started from itself and that
// leaves before Main runs (a stand-in for another program). It is in the
// parent's root and under the same confinement as the tests.
func Helper() {
	if os.Getenv(rootEnv) == "" {
		fmt.Fprintln(os.Stderr, "testenv: Helper called in a process that is not a test binary's helper")
		os.Exit(2)
	}
	if _, err := isolate(nil); err != nil {
		fmt.Fprintln(os.Stderr, "testenv:", err)
		os.Exit(2)
	}
}

func isolate(socketDir *string) (cleanup func(), err error) {
	cleanup = func() {}
	if inherited := os.Getenv(rootEnv); inherited != "" {
		// A helper process: the parent owns the root and removes it.
		root = inherited
	} else {
		ownsRoot = true
		base := os.TempDir()
		if len(base) > maxBase {
			base = "/tmp"
		}
		if root, err = os.MkdirTemp(base, "ht"); err != nil {
			return cleanup, err
		}
		cleanup = func() { os.RemoveAll(root) }
		if err := os.Setenv(rootEnv, root); err != nil {
			return cleanup, err
		}
		if err := os.Setenv(hostHomeEnv, os.Getenv("HOME")); err != nil {
			return cleanup, err
		}
	}
	socks, home, tmp := filepath.Join(root, "s"), filepath.Join(root, "home"), filepath.Join(root, "tmp")
	for _, dir := range []string{socks, home, tmp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return cleanup, err
		}
	}
	if socketDir != nil {
		*socketDir = socks
	}
	if err := os.Setenv("TMPDIR", tmp); err != nil {
		return cleanup, err
	}
	if err := os.Setenv("HOME", home); err != nil {
		return cleanup, err
	}
	return cleanup, osguard.Confine(root)
}

// Root is the private directory of this test run.
func Root() string { return root }

// HostScratchParents returns the cache and home directories of the account
// that started the test binary: what os.UserCacheDir and os.UserHomeDir
// answered before $HOME was redirected. They are for the one kind of test
// that cannot live under the root: one that needs a directory none of whose
// ancestors is writable by other accounts, which no path under /tmp is.
// Nothing else may use them, and such a test removes what it creates.
func HostScratchParents() []string {
	home := os.Getenv(hostHomeEnv)
	if home == "" {
		return nil
	}
	cache := filepath.Join(home, ".cache")
	if runtime.GOOS == "darwin" {
		cache = filepath.Join(home, "Library", "Caches")
	} else if xdg := os.Getenv("XDG_CACHE_HOME"); filepath.IsAbs(xdg) {
		cache = xdg
	}
	return []string{cache, home}
}

// ShortDir returns a new directory under the root, removed when the test
// ends. Use it instead of t.TempDir for anything that holds a unix socket:
// its path is short enough for a socket address on every platform.
func ShortDir(tb testing.TB) string {
	tb.Helper()
	if root == "" {
		tb.Fatal("testenv.ShortDir: the package has no TestMain that calls testenv.Main")
	}
	dir, err := os.MkdirTemp(root, "d")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}
