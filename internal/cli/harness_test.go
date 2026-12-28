package cli

import (
	"bytes"
	"errors"
	"os"
	"strings"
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

// -------------------------------------------------------- harness variables

// The table of harness variables is ONE table: the contract's rows are the
// code's rows, in the same order, read for the same thing.
func TestHarnessVariablesAreTheContractsTable(t *testing.T) {
	lines := strings.Split(guideContract, "\n")
	header := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "| variable | read for | effect |" {
			header = i
			break
		}
	}
	if header < 0 {
		t.Fatal("the contract has no table headed | variable | read for | effect |")
	}
	var names, reads []string
	for _, l := range lines[header+1:] {
		cells := strings.Split(strings.TrimSpace(l), "|")
		if len(cells) < 3 || !strings.HasPrefix(l, "|") {
			break
		}
		cells = cells[1 : len(cells)-1]
		for i, c := range cells {
			cells[i] = strings.TrimSpace(c)
		}
		if strings.Trim(cells[0], "-") == "" { // the |---|---|---| line
			continue
		}
		names = append(names, strings.Trim(cells[0], "`"))
		reads = append(reads, cells[1])
	}
	if len(names) != len(harnessVars) {
		t.Fatalf("the contract's table has %d rows (%v), harnessVars has %d", len(names), names, len(harnessVars))
	}
	for i, v := range harnessVars {
		if names[i] != v.Name {
			t.Errorf("row %d: the contract reads %q, the code %q", i, names[i], v.Name)
		}
		if want := "the " + v.Use; reads[i] != want { // "the profile", "the caller"
			t.Errorf("%s: read for %q, want %q", v.Name, reads[i], want)
		}
	}
}

// callerID takes hauntty's own variable first, then the table's, in order.
func TestCallerIDReadsTheHarnessTable(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "")
	names := harnessNames(harnessCaller)
	if len(names) == 0 {
		t.Fatal("the table names no caller variable")
	}
	for _, name := range names {
		t.Setenv(name, "h-"+name)
	}
	if got := callerID(); got != "h-"+names[0] {
		t.Errorf("callerID() under a harness = %q, want %q", got, "h-"+names[0])
	}
	t.Setenv("HAUNTTY_CALLER", "mine")
	if got := callerID(); got != "mine" {
		t.Errorf("callerID() with HAUNTTY_CALLER = %q, want %q", got, "mine")
	}
}

// One variable of the table says an agent is calling, the first one in its
// order; hauntty's own variable says it before any of them.
func TestProfileReadsTheHarnessTable(t *testing.T) {
	names := harnessNames(harnessProfile)
	if len(names) == 0 {
		t.Fatal("the table names no profile variable")
	}
	env := func(set ...string) func(string) string {
		m := map[string]string{}
		for _, k := range set {
			m[k] = "1"
		}
		return func(k string) string { return m[k] }
	}
	for _, name := range names {
		if p, why, err := resolveProfile("", env(name), false); err != nil || p != profileAgent || why != name {
			t.Errorf("%s set: %q (%s), %v; want %q (%s)", name, p, why, err, profileAgent, name)
		}
	}
	if p, why, err := resolveProfile("", env(names...), false); err != nil || p != profileAgent || why != names[0] {
		t.Errorf("all set: %q (%s), %v; want %q (%s)", p, why, err, profileAgent, names[0])
	}
	own := env(names...)
	getenv := func(k string) string {
		if k == "HAUNTTY_PROFILE" {
			return "human"
		}
		return own(k)
	}
	if p, why, err := resolveProfile("", getenv, false); err != nil || p != profileHuman || why != "HAUNTTY_PROFILE" {
		t.Errorf("HAUNTTY_PROFILE with a harness announcing itself: %q (%s), %v", p, why, err)
	}
}

// The table is the only place a harness variable is named: a second harness
// is a row here and a row in the contract, not a string in another file.
func TestNoOtherFileNamesAHarnessVariable(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "harness.go" {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range harnessVars {
			if strings.Contains(string(raw), `"`+v.Name+`"`) {
				t.Errorf("%s names the harness variable %q itself instead of reading the table", name, v.Name)
			}
		}
	}
}
