package sshx

import "testing"

// list prints a daemon's text escaped (protocol.TermEscape), with the first
// space of a "  created=" inside a working directory written \x20. The
// upgrade path reads the remote list and restores each session into its
// working directory: the directory it reads must be the real one, control
// characters, backslashes and a "  created=" of its own included.
func TestRemoteListRowsAreUnescaped(t *testing.T) {
	out := "* 0a1b2c3d  main                  ops@node01 (192.0.2.11)              seq=3     [alive]  cwd=/srv/a\\x0ab\\\\c\\x1b[0m  created=2026-12-01T10:00:00Z  idle=0m\n" +
		"  44dd55ee  build                 ops@node01 (192.0.2.11)              seq=1     [alive]  cwd=/tmp/x\\x20 created=y   created=2026-12-01T10:00:00Z  idle=0m\n" +
		"__HAUNTTY_VERSION__\nhauntty v0.11.4 (abc, 2026-12-01)\n"
	st := parseRemoteProbe(out)
	if len(st.List) != 2 {
		t.Fatalf("sessions = %+v", st.List)
	}
	if got, want := st.List[0].CWD, "/srv/a\nb\\c\x1b[0m"; got != want {
		t.Errorf("cwd = %q, want %q", got, want)
	}
	if got, want := st.List[1].CWD, "/tmp/x  created=y "; got != want {
		t.Errorf("cwd = %q, want %q", got, want)
	}
	if st.PrimaryName != "main" || st.List[1].Name != "build" {
		t.Errorf("names: %q, %q", st.PrimaryName, st.List[1].Name)
	}
	// A row of a binary that printed text as it was keeps a backslash that
	// starts no escape.
	old := parseRemoteProbe("* 0a1b2c3d  main  ops@node01  seq=1  [alive]  cwd=/srv/C:\\temp  created=x\n")
	if len(old.List) != 1 || old.List[0].CWD != `/srv/C:\temp` {
		t.Errorf("an unescaped row: %+v", old.List)
	}
}
