package cli

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// What the command tests share: running one command line in-process. The
// daemon that answers whatever a test tells it to is in
// scripted_daemon_test.go, the stand-in for ssh in fakessh_test.go.

// runCLI runs one hauntty command line through the root command, as main
// does, and returns what it wrote to stdout and stderr and the error it
// returned. Every flag in the tree is afterwards what it was before, so a
// test never inherits the flags of the one before it. The sessions of the
// scripted daemons that are serving are bound in the client's record first,
// as if the operator had created them (bindScriptedDaemons).
func runCLI(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	bindScriptedDaemons(t)
	resetTeach() // one command line is one call: its notes are its own
	outR, outW, perr := os.Pipe()
	if perr != nil {
		t.Fatal(perr)
	}
	errR, errW, perr := os.Pipe()
	if perr != nil {
		t.Fatal(perr)
	}
	drain := func(r *os.File) chan string {
		c := make(chan string, 1)
		go func() {
			var b bytes.Buffer
			_, _ = b.ReadFrom(r)
			r.Close()
			c <- b.String()
		}()
		return c
	}
	outC, errC := drain(outR), drain(errR)
	restoreFlags := snapshotFlags(rootCmd)
	savedOut, savedErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	rootCmd.SetArgs(args)
	func() {
		defer func() {
			os.Stdout, os.Stderr = savedOut, savedErr
			outW.Close()
			errW.Close()
			rootCmd.SetArgs(nil)
			restoreFlags()
		}()
		err = rootCmd.Execute()
	}()
	return <-outC, <-errC, err
}

// snapshotFlags records the value of every flag of cmd and of its
// subcommands and returns the function that puts them back: a command's
// flags are bound to values that live as long as the command does, and
// outlive a command line. The values are restored, not reset to the flags'
// defaults: a default computed when the package was initialised (daemon
// --base-dir) names the developer's real home directory, which TestMain
// has since replaced.
func snapshotFlags(cmd *cobra.Command) (restore func()) {
	var undo []func()
	save := func(f *pflag.Flag) {
		changed := f.Changed
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			saved := append([]string(nil), sv.GetSlice()...)
			undo = append(undo, func() { _ = sv.Replace(saved); f.Changed = changed })
			return
		}
		saved := f.Value.String()
		undo = append(undo, func() { _ = f.Value.Set(saved); f.Changed = changed })
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		c.Flags().VisitAll(save)
		c.PersistentFlags().VisitAll(save)
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(cmd)
	return func() {
		for _, u := range undo {
			u()
		}
	}
}

// The harness itself: a command line leaves no flag behind, and does not
// put the daemon command's --base-dir back at the default it had before
// TestMain moved the home directory.
func TestRunCLIRestoresFlags(t *testing.T) {
	t.Setenv("HAUNTTY_SID", "")
	base := daemonCmd.Flags().Lookup("base-dir").Value.String()
	_, _, err := runCLI(t, "poll", "--seq", "3", "-s", "no-such-session")
	if err == nil {
		t.Fatal("poll on a session that does not exist returned no error")
	}
	seq, session := pollCmd.Flags().Lookup("seq").Value.String(), pollCmd.Flags().Lookup("session").Value.String()
	if seq != "0" || session != "" {
		t.Errorf("flags outlived the command line: --seq=%s -s=%q", seq, session)
	}
	if got := daemonCmd.Flags().Lookup("base-dir").Value.String(); got != base {
		t.Errorf("daemon --base-dir changed from %q to %q", base, got)
	}
}

// codedOf is the coded error inside err, if there is one.
func codedOf(err error) (*codedError, bool) {
	var ce *codedError
	ok := errors.As(err, &ce)
	return ce, ok
}
