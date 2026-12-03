package sshx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// What a remote host prints during connect, probe and upgrade is input: the
// text of its `list`, its version line, the SID a daemon start reports, the
// answer to `uname -sm`, the directory mktemp made. These targets hold the
// parsers of that text to what the rest of the client relies on, for any
// text at all.
//
//	tools/ci/fuzz.sh FuzzParseRemoteProbe 30s

// listRow is one session as `hauntty list` prints it (internal/cli/list.go).
func listRow(primary bool, sid, name, cwd string, runningSeq int) string {
	marker, running := "  ", ""
	if primary {
		marker = "* "
	}
	if runningSeq > 0 {
		running = fmt.Sprintf("  running=seq %d (3m0s)", runningSeq)
	}
	// The cwd as list prints it (cli.shownCWD): escaped, and a "  created="
	// inside it written with its first space as \x20.
	cwd = strings.ReplaceAll(protocol.TermEscape(cwd), "  created=", `\x20 created=`)
	return fmt.Sprintf("%s%-10s  %-20s  %-35s  seq=%-4d  [%s]  cwd=%s  created=%s%s%s\n",
		marker, sid, name, "ops@node01 (192.0.2.11)", 40, "alive", cwd, "2026-12-01T01:00:00Z", "  idle=2m", running)
}

var listSeeds = []string{
	"* 33cc44dd  node01  ops@node01 (192.0.2.11)  seq=40  [alive]  cwd=/home/ops  created=2026-12-01T01:00:00Z  idle=2m\n" +
		"  22bb33cc  build   ops@node01 (192.0.2.11)  seq=7   [alive]  cwd=/srv/build   created=2026-12-01T01:00:00Z  idle=1s  running=seq 7 (3m0s)\n",
	"  11aa22bb  build-a    ops@node01  seq=9   [alive]\n* 33cc44dd  node01   ops@node01  seq=200 [alive]\n",
	"  77aa8811    ops@node01 (192.0.2.11)   seq=1   [alive]  cwd=/tmp\n",
	"no active sessions\n",
	"66ff7700    (stale, removed)\nab12cd34    (error: connection reset)\n",
	"66ff7700  [stale: forward dead] the local ssh forward is up\nab12cd34  [unresponsive] no reply within 5s through node01\n",
	"* notahexsid  ops@node01  seq=0  [alive]\n",
	"*\n* \n*  *  *\n",
	"  ! daemon runs v0.11.4 (client v0.12.0) — restart to adopt the client's build: hauntty connect x --upgrade\n* 33cc44dd  node01  ops@node01  seq=1  [alive]  cwd=/\n",
	"  ! daemon runs \n* 33cc44dd  node01  ops@node01  seq=1  [alive]  cwd=/\n",
	"* 33cc44dd  node01  ops@node01  seq=1  [alive]  cwd=/srv/backup (stale)  created=2026-12-01T01:00:00Z\n",
	"sh: 1: /tmp/hauntty: not found\n",
	"",
}

var problemMarker = regexp.MustCompile(`\(stale|\(error|\[stale|\[unresponsive`)

// livePrimaryRow reports whether the text has a row that marks a live
// primary: "*", then a SID, and no problem marker in front of the cwd column.
func livePrimaryRow(out string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		head, _, _ := strings.Cut(line, "  cwd=")
		if len(f) >= 2 && f[0] == "*" && looksLikeSID(f[1]) && !problemMarker.MatchString(head) {
			return f[1], true
		}
	}
	return "", false
}

// FuzzParsePrimarySID: the SID connect forwards is always a session ID and
// always the one a starred row carries, never the "*" itself or a word from
// elsewhere on the page; and "no sessions", the answer that lets connect
// start a daemon, is never given while a live primary row is there.
func FuzzParsePrimarySID(f *testing.F) {
	for _, s := range listSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, out string) {
		sid, err := parsePrimarySID(out)
		want, live := livePrimaryRow(out)
		if err != nil {
			if sid != "" {
				t.Fatalf("an error came with a SID: %q, %v", sid, err)
			}
			if live {
				t.Fatalf("a live primary row (%s) was read as %v", want, err)
			}
			return
		}
		if !looksLikeSID(sid) {
			t.Fatalf("returned %q, which is not a session ID", sid)
		}
		if !live || sid != want {
			t.Fatalf("returned %q; the first live primary row carries %q (found=%v)", sid, want, live)
		}
	})
}

// FuzzParseRemoteProbe: whatever the host printed, the probe's result holds
// together. Every session has a real SID; the count is the number of
// sessions listed; a working directory comes from one line (a newline in it
// was escaped there); the primary named is one of them; a version is one line
// that starts "hauntty "; and nothing after the version marker can add a
// session.
func FuzzParseRemoteProbe(f *testing.F) {
	for _, s := range listSeeds {
		f.Add(s + "__HAUNTTY_VERSION__\nhauntty v0.11.4 (abc1234, 2026-12-01T00:00:00Z)\n")
		f.Add(s)
	}
	f.Add("__HAUNTTY_VERSION__\nhauntty v0.11.4\n* 33cc44dd  node01  ops@node01  seq=1  [alive]  cwd=/\n")
	f.Add("x daemon runs ")
	blank := regexp.MustCompile(`\s`)
	f.Fuzz(func(t *testing.T, out string) {
		st := parseRemoteProbe(out)
		if st.Sessions != len(st.List) {
			t.Fatalf("Sessions = %d with %d sessions listed", st.Sessions, len(st.List))
		}
		primaries := 0
		for _, s := range st.List {
			if !looksLikeSID(s.SID) {
				t.Fatalf("session with SID %q", s.SID)
			}
			if blank.MatchString(s.Name) || strings.Contains(s.Name, "@") || strings.HasPrefix(s.Name, "seq=") {
				t.Fatalf("session %s: name %q is another column", s.SID, s.Name)
			}
			// A row is one line. A cwd holds a newline only where the row
			// spelled one escaped, as list prints it (\x0a).
			if strings.Contains(s.CWD, "\n") && !strings.Contains(strings.ToLower(out), `\x0a`) {
				t.Fatalf("session %s: cwd %q spans lines", s.SID, s.CWD)
			}
			if s.Primary {
				primaries++
			}
		}
		if (st.PrimarySID != "") != (primaries > 0) {
			t.Fatalf("PrimarySID %q with %d primary rows", st.PrimarySID, primaries)
		}
		if st.PrimarySID != "" {
			found := false
			for _, s := range st.List {
				found = found || (s.Primary && s.SID == st.PrimarySID)
			}
			if !found || !looksLikeSID(st.PrimarySID) {
				t.Fatalf("PrimarySID %q is not a listed primary: %+v", st.PrimarySID, st.List)
			}
		}
		if blank.MatchString(st.PrimaryName) || strings.Contains(st.PrimaryName, "@") {
			t.Fatalf("PrimaryName %q is another column", st.PrimaryName)
		}
		if v := st.BinaryVersion; v != "" && (!strings.HasPrefix(v, "hauntty ") || strings.Contains(v, "\n")) {
			t.Fatalf("BinaryVersion %q", v)
		}
		if v := st.DaemonVersion; v != "" && v != st.BinaryVersion {
			word, ok := strings.CutPrefix(v, "hauntty ")
			if !ok || word == "" || blank.MatchString(word) {
				t.Fatalf("DaemonVersion %q is not one word after \"hauntty \"", v)
			}
		}
		// Sessions come from the listing only: what follows the version
		// marker is the version probe's output.
		listing, _, _ := strings.Cut(out, "__HAUNTTY_VERSION__")
		if only := parseRemoteProbe(listing); len(only.List) != len(st.List) || only.PrimarySID != st.PrimarySID {
			t.Fatalf("text after the version marker changed the sessions: %+v vs %+v", st.List, only.List)
		}
	})
}

// FuzzSSHXListRows: a listing made of real rows is read back exactly,
// whatever the working directories are called: the same sessions, the same
// primary, each directory byte for byte, the same running command. A
// directory name cannot hide a session, add one, or move the primary marker.
//
// list prints a directory escaped (protocol.TermEscape), so a newline, a
// control byte or a "  created=" in it reads back exactly. Two printable
// texts still break the format and are skipped here: "running=seq", which
// is searched for from the left, and the version marker.
func FuzzSSHXListRows(f *testing.F) {
	f.Add("/home/ops", "/srv/build", uint8(0), uint16(7))
	f.Add("/srv/backup (stale)", "/tmp/[unresponsive]", uint8(1), uint16(0))
	f.Add("/tmp/build ", "  /x  cwd=/y", uint8(2), uint16(65535))
	f.Add("", "* 33cc44dd daemon runs v9 ops@node01 seq=1", uint8(1), uint16(1))
	f.Add("/a\tb/(error: x)", "/c  d/[stale: y]/é\xff", uint8(0), uint16(12))
	f.Fuzz(func(t *testing.T, cwdA, cwdB string, order uint8, runningSeq uint16) {
		for _, cwd := range []string{cwdA, cwdB} {
			for _, breaks := range []string{"running=seq", "__HAUNTTY_VERSION__"} {
				if strings.Contains(cwd, breaks) {
					t.Skip()
				}
			}
		}
		want := []RemoteSession{
			{SID: "33cc44dd", Name: "node01", Primary: true, CWD: cwdA},
			{SID: "22bb33cc", Name: "build", CWD: cwdB, RunningSeq: int(runningSeq)},
			{SID: "55ee66ff", CWD: "/tmp"}, // a daemon that predates names
		}
		n := int(order) % len(want)
		want = append(want[n:], want[:n]...)
		list := ""
		for _, s := range want {
			list += listRow(s.Primary, s.SID, s.Name, s.CWD, s.RunningSeq)
		}

		if sid, err := parsePrimarySID(list); err != nil || sid != "33cc44dd" {
			t.Fatalf("parsePrimarySID = %q, %v\n%s", sid, err, list)
		}
		st := parseRemoteProbe(list + "__HAUNTTY_VERSION__\nhauntty v0.11.4 (abc1234, 2026-12-01T00:00:00Z)\n")
		if st.PrimarySID != "33cc44dd" || st.PrimaryName != "node01" || st.Sessions != len(want) || len(st.List) != len(want) {
			t.Fatalf("probe = %+v\n%s", st, list)
		}
		for i, w := range want {
			if st.List[i] != w {
				t.Fatalf("session %d = %+v, want %+v\n%s", i, st.List[i], w, list)
			}
		}
	})
}

// FuzzParseSID: what a daemon start printed after HAUNTTY_SID= is taken as
// it is, and it is the forward that checks it. So whatever comes out and is
// not a session ID must be refused by everything that would turn it into a
// local path or a remote command, before any ssh runs.
func FuzzParseSID(f *testing.F) {
	for _, s := range []string{
		"HAUNTTY_SID=0badc0de\nHAUNTTY_NAME=infra\n",
		"nohup: ignoring input\nHAUNTTY_SID=0badc0de\n",
		"HAUNTTY_SID=../../../etc/passwd\n",
		"HAUNTTY_SID=0badc0de; id\n",
		"HAUNTTY_SID=*\n",
		"HAUNTTY_SID=\n",
		" HAUNTTY_SID=0badc0de\n",
		"listen unix: bind: permission denied\n",
		"",
	} {
		f.Add(s)
	}
	h := newStubHost(f)
	h.on("ssh", "", stubReply{})
	f.Fuzz(func(t *testing.T, out string) {
		sid, err := parseSID(out)
		if err != nil {
			if sid != "" {
				t.Fatalf("an error came with a SID: %q", sid)
			}
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, "HAUNTTY_SID=") {
					t.Fatalf("the line %q was not read", line)
				}
			}
			return
		}
		if strings.Contains(sid, "\n") || !strings.Contains("\n"+out, "\nHAUNTTY_SID="+sid) {
			t.Fatalf("SID %q is not the rest of a HAUNTTY_SID= line of %q", sid, out)
		}
		if looksLikeSID(sid) {
			return
		}
		if res, err := Forward(h.name, sid); err == nil || res != nil || !strings.Contains(err.Error(), "not a session ID") {
			t.Fatalf("Forward(%q) = %+v, %v", sid, res, err)
		}
		if _, err := forwardSocket(h.name, sid, homeSocket(sid)); err == nil || !strings.Contains(err.Error(), "not a session ID") {
			t.Fatalf("forwardSocket(%q): %v", sid, err)
		}
		if err := StopRemoteDaemon(h.name, sid); err == nil || !strings.Contains(err.Error(), "not a session ID") {
			t.Fatalf("StopRemoteDaemon(%q): %v", sid, err)
		}
		if _, err := os.Stat(filepath.Join(h.dir, "calls.jsonl")); err == nil {
			t.Fatalf("ssh ran for %q, which is not a session ID", sid)
		}
	})
}

// FuzzSSHXPlatform: the answer to `uname -sm` decides which local file is
// copied to the host. Whatever the host answers, that file is one beside the
// client, under one of the two names a cross binary has; an answer cannot
// reach any other file (it could: "Linux x/../../keys/id_ed25519").
func FuzzSSHXPlatform(f *testing.F) {
	for _, s := range []string{
		"Linux x86_64\n", "Linux aarch64\n", "Darwin arm64\n", "x86_64\n", "FreeBSD amd64\n", "CYGWIN_NT-10.0 x86_64\n",
		"Linux x/../../keys/id_ed25519\n", "x/../../keys/id_ed25519 y\n", "Linux /../keys/id_ed25519\n", "Linux ..\n", ".. ..\n",
		"Linux\n", "", " \n", "Linux x86_64 extra\n", "linux amd64/../hauntty\n",
	} {
		f.Add(s)
	}
	base := f.TempDir()
	dir := filepath.Join(base, "bin")
	for _, p := range []string{filepath.Join(dir, "hauntty"), filepath.Join(dir, "hauntty-linux-amd64"), filepath.Join(dir, "hauntty_arm64"), filepath.Join(base, "keys", "id_ed25519")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			f.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			f.Fatal(err)
		}
	}
	f.Fuzz(func(t *testing.T, uname string) {
		goos, goarch := parseUnameSM(uname)
		got, err := findCrossBinary(filepath.Join(dir, "hauntty"), goos, goarch)
		if err != nil {
			var missing *missingCrossBinaryError
			if errors.As(err, &missing) && filepath.Dir(missing.Want) != dir {
				t.Fatalf("uname %q: the missing binary is expected at %q, outside %s", uname, missing.Want, dir)
			}
			return
		}
		if filepath.Dir(got) != dir {
			t.Fatalf("uname %q selected %q, a file outside %s", uname, got, dir)
		}
		if name := filepath.Base(got); name != "hauntty-"+goos+"-"+goarch && name != "hauntty_"+goarch {
			t.Fatalf("uname %q selected %q, which is not a cross binary's name for %s/%s", uname, got, goos, goarch)
		}
	})
}

// FuzzSSHXStageDir: the staging directory's name comes back from the host
// and is put on command lines. The only names accepted are the ones the
// mktemp template can produce.
func FuzzSSHXStageDir(f *testing.F) {
	for _, s := range []string{
		"/tmp/hauntty-stage.Ab12Cd", "/tmp/hauntty-stage.", "/tmp/hauntty-stage.Ab12Cd; id", "/tmp/hauntty-stage.Ab12Cd/..",
		"/tmp/hauntty-stage.Ab12Cd\n", "/tmp/hauntty-stage.$(id)", "/etc", "", "/tmp/hauntty-stage.aaaaaaaaaaaaaaaaaaaaaaaa", "/tmp/hauntty-stage.é",
	} {
		f.Add(s)
	}
	template := regexp.MustCompile(`\A/tmp/hauntty-stage\.[A-Za-z0-9]{1,16}\z`)
	f.Fuzz(func(t *testing.T, d string) {
		if got, want := validStageDir(d), template.MatchString(d); got != want {
			t.Fatalf("validStageDir(%q) = %v, want %v", d, got, want)
		}
	})
}

// FuzzSSHXDeployDecision: the remote version line can keep the client from
// replacing the remote binary in one way only, by being this client's own
// version line. Anything else, an empty answer and two unstamped builds
// included, is a deploy.
func FuzzSSHXDeployDecision(f *testing.F) {
	const v = "hauntty v0.11.4 (abc1234, 2026-12-01T00:00:00Z)"
	for _, pair := range [][2]string{
		{v, v}, {v + "\n", v}, {"", ""}, {"", v}, {v, ""}, {"hauntty dev", "hauntty dev"},
		{"hauntty v0.12.0 (fffffff, 2026-11-30T00:00:00Z)", v}, {v + "\nextra", v}, {"sh: 1: /tmp/hauntty: not found", v},
	} {
		f.Add(pair[0], pair[1])
	}
	f.Fuzz(func(t *testing.T, remote, local string) {
		if needsDeployDecision(remote, local) {
			return
		}
		r, l := strings.TrimSpace(remote), strings.TrimSpace(local)
		if r == "" || r != l || r == "hauntty dev" {
			t.Fatalf("no deploy for remote %q against local %q", remote, local)
		}
	})
}
