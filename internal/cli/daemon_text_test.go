package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A daemon's text reaches the operator's terminal only escaped (termtext.go).
// These are property tests: every string a daemon reports is filled with
// random text built from what acts on a terminal (escape sequences, carriage
// returns, line breaks, C1 controls, bidi overrides, bytes that are not
// UTF-8), and what the client prints must hold none of it.

// hostile returns random text made of terminal controls and ordinary text.
func hostile(r *rand.Rand) string {
	parts := []string{
		"\x1b[31m", "\x1b]0;owned\x07", "\x1b[2J\x1b[H", "\r", "\n", "\nHAUNTTY_SID=deadbeef\n", "\t", "\x00", "\x7f", "\b",
		"\u009b2J", "\u0085", "\u2028", "\u202e", "\xff", "\xc3", "\\", "  created=", "  cwd=/x", "seq=1",
		"node01", "/srv/app", " ", "é", "ops@node01",
	}
	var b strings.Builder
	b.WriteString(parts[r.Intn(len(parts))])
	for n := r.Intn(8); n > 0; n-- {
		if r.Intn(5) == 0 {
			b.WriteByte(byte(r.Intn(256)))
			continue
		}
		b.WriteString(parts[r.Intn(len(parts))])
	}
	return b.String()
}

// terminalControl returns the first thing in s that acts on a terminal, or
// "" when there is none. Newline is the only control a renderer may print.
func terminalControl(s string) string {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			return fmt.Sprintf("byte %#x at %d", s[i], i)
		case r == '\n':
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f, r == 0x2028, r == 0x2029, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return fmt.Sprintf("%U at %d", r, i)
		}
		i += size
	}
	return ""
}

// fillStrings sets every exported string reachable from v to hostile text,
// and gives every empty slice and nil pointer one element to fill.
func fillStrings(v reflect.Value, r *rand.Rand) {
	switch v.Kind() {
	case reflect.String:
		v.SetString(hostile(r))
	case reflect.Pointer:
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		fillStrings(v.Elem(), r)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fillStrings(v.Field(i), r)
			}
		}
	case reflect.Slice:
		if v.Len() == 0 && v.Type().Elem().Kind() != reflect.Uint8 {
			v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		}
		for i := 0; i < v.Len(); i++ {
			fillStrings(v.Index(i), r)
		}
	case reflect.Map:
		if v.Type().Key().Kind() == reflect.String {
			m := reflect.MakeMap(v.Type())
			k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			fillStrings(k, r)
			fillStrings(e, r)
			m.SetMapIndex(k, e)
			v.Set(m)
		}
	}
}

// captureStdoutOf runs fn with os.Stdout redirected and returns what it
// wrote.
func captureStdoutOf(t *testing.T, fn func()) string {
	t.Helper()
	rd, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(rd)
		done <- string(b)
	}()
	func() {
		defer func() {
			os.Stdout = saved
			w.Close()
		}()
		fn()
	}()
	return <-done
}

// `list -v` against a daemon whose every reported string is hostile: no
// control byte reaches stdout or stderr, each session is one row, and the
// error text, if any, is clean as printed. The last session of each round
// has ordinary names and a hostile working directory: its row gives the
// directory back exactly when it is cut as the upgrade path cuts a remote
// list row (sshx.parseRemoteSession) and unescaped. (A daemon that puts
// "  cwd=" in its own host name can only confuse the restore of its own
// sessions.)
func TestListPrintsNoControlByteOfADaemon(t *testing.T) {
	useStateDir(t)
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 40; i++ {
		d := startScriptedDaemon(t, nil)
		var sessions []protocol.SessionInfo
		for j := 0; j < 3; j++ {
			s := protocol.SessionInfo{
				SID: hostile(r), Name: hostile(r), Host: hostile(r), User: hostile(r), IP: hostile(r),
				CWD: hostile(r), Created: hostile(r), LastActive: hostile(r), LastCmd: hostile(r), LastCmdAt: hostile(r),
				LastSeq: 1000*(i+1) + j, Alive: true,
			}
			switch j {
			case 0:
				s.SID, s.Primary = d.SID, true
			case 2:
				s.SID, s.Name, s.Host, s.User, s.IP = testSID(t), "plain-name", "node01", "ops", "192.0.2.11"
			}
			sessions = append(sessions, s)
		}
		d.mu.Lock()
		d.Sessions, d.Version = sessions, "hauntty "+hostile(r)
		d.mu.Unlock()

		stdout, stderr, err := runCLI(t, "list", "-v")
		if c := terminalControl(stdout); c != "" {
			t.Fatalf("round %d: stdout carries %s:\n%q", i, c, stdout)
		}
		if c := terminalControl(stderr); c != "" {
			t.Fatalf("round %d: stderr carries %s:\n%q", i, c, stderr)
		}
		if err != nil {
			if c := terminalControl(ErrorText(err)); c != "" {
				t.Fatalf("round %d: the error carries %s: %q", i, c, ErrorText(err))
			}
		}
		for j, s := range sessions {
			var rows []string
			for _, l := range strings.Split(stdout, "\n") {
				if strings.Contains(l, fmt.Sprintf("seq=%-4d", s.LastSeq)) {
					rows = append(rows, l)
				}
			}
			if len(rows) != 1 {
				t.Fatalf("round %d: session seq=%d is on %d rows:\n%s", i, s.LastSeq, len(rows), stdout)
			}
			if j != 2 {
				continue
			}
			// What the client received: JSON carries a byte that is not
			// UTF-8 as U+FFFD.
			var cwd string
			b, _ := json.Marshal(s.CWD)
			_ = json.Unmarshal(b, &cwd)
			_, rest, _ := strings.Cut(rows[0], "  cwd=")
			field, _, _ := strings.Cut(rest, "  created=")
			if got := protocol.TermUnescape(field); got != cwd {
				t.Errorf("round %d: the cwd field %q of row %q reads back as %q, want %q", i, field, rows[0], got, cwd)
			}
		}
		d.stop()
	}
}

// The reports printed field by field go through shownCopy: health,
// capabilities, a guest's line and a guest deploy result, each filled with
// hostile text in every string at every depth.
func TestReportRenderersPrintNoControlByteOfADaemon(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	for i := 0; i < 30; i++ {
		var h protocol.HealthInfo
		var c protocol.Capabilities
		var g protocol.GuestInfo
		var res protocol.GuestResult
		for _, v := range []any{&h, &c, &g, &res} {
			fillStrings(reflect.ValueOf(v).Elem(), r)
		}
		res.Deployed = true
		out := captureStdoutOf(t, func() {
			printHealth(&h)
			printCaps(&c)
			sg := *shownCopy(&g)
			fmt.Println(guestSpecLine(sg))
			fmt.Println("   agent: " + agentState(sg))
			printGuestDeploy(&res)
		})
		if c := terminalControl(out); c != "" {
			t.Fatalf("round %d: the output carries %s:\n%q", i, c, out)
		}
	}
}

// shownCopy escapes every string at any depth and leaves the original as it
// was: what acts on a report (a resolution, a binding) still sees the
// daemon's own text.
func TestShownCopyEscapesEveryStringAndKeepsTheOriginal(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	var h protocol.HealthInfo
	fillStrings(reflect.ValueOf(&h).Elem(), r)
	before := fmt.Sprintf("%#v", h)
	cp := shownCopy(&h)
	if fmt.Sprintf("%#v", h) != before {
		t.Error("shownCopy changed the original")
	}
	var walk func(v reflect.Value, path string)
	walk = func(v reflect.Value, path string) {
		switch v.Kind() {
		case reflect.String:
			if c := terminalControl(v.String()); c != "" || strings.Contains(v.String(), "\n") {
				t.Errorf("%s = %q carries a control", path, v.String())
			}
		case reflect.Pointer:
			if !v.IsNil() {
				walk(v.Elem(), path)
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).IsExported() {
					walk(v.Field(i), path+"."+v.Type().Field(i).Name)
				}
			}
		case reflect.Slice:
			for i := 0; i < v.Len(); i++ {
				walk(v.Index(i), fmt.Sprintf("%s[%d]", path, i))
			}
		case reflect.Map:
			for _, k := range v.MapKeys() {
				walk(k, path+"[key]")
				walk(v.MapIndex(k), path+"[value]")
			}
		}
	}
	walk(reflect.ValueOf(cp).Elem(), "health")
}

// A command line is printed with its backslashes as they are, and with its
// control bytes escaped all the same.
func TestShownCommandKeepsBackslashesAndEscapesControls(t *testing.T) {
	if got := shownCommand(`printf 'a\nb\\c'`); got != `printf 'a\nb\\c'` {
		t.Errorf("backslashes changed: %q", got)
	}
	r := rand.New(rand.NewSource(4))
	for i := 0; i < 2000; i++ {
		if s := hostile(r); terminalControl(shownCommand(s)) != "" || strings.Contains(shownCommand(s), "\n") {
			t.Fatalf("shownCommand(%q) = %q", s, shownCommand(s))
		}
	}
}
