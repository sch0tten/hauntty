package cli

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Fuzz targets for the client's parsers of text a host or a guest prints.
// Each one checks a property the caller relies on, not only that the
// parser returns.

// FuzzParseStagedProbe: the staging probe prints the host's platform, the
// account's uid, then one "digest path" line per staged binary. A digest
// selects a path that is run later, so only the lines after the first two
// can contribute one, a digest is 64 characters, neither half carries
// whitespace, and the first line for a digest is the one that counts.
func FuzzParseStagedProbe(f *testing.F) {
	d := strings.Repeat("ab", 32)
	for _, s := range []string{
		"Linux x86_64\n1000\n" + d + "  /tmp/hauntty-staged-1000-v0.11.4-abababababab\n",
		"Darwin arm64\n501\n",
		"Linux aarch64\n",
		d + " /tmp/x\n" + d + " /tmp/y\n" + d + " /tmp/z\n",
		"Linux x86_64\n1000\n" + d + " /tmp/a b\n" + d + "\t/tmp/c\n",
		"",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, out string) {
		lines := strings.Split(out, "\n")
		uname, uid, have, err := parseStagedProbe(lines)
		if len(lines) < 2 {
			if err == nil {
				t.Fatalf("%d line(s) accepted", len(lines))
			}
			return
		}
		if err != nil {
			t.Fatalf("two or more lines refused: %v", err)
		}
		if uname != strings.TrimSpace(lines[0]) || uid != strings.TrimSpace(lines[1]) {
			t.Fatalf("uname %q uid %q are not the first two lines, trimmed", uname, uid)
		}
		for digest, path := range have {
			if len(digest) != 64 || path == "" || strings.ContainsAny(digest+path, " \t\n\r\v\f") {
				t.Fatalf("entry %q -> %q", digest, path)
			}
		}
		// The platform and uid lines never become a digest entry: the same
		// lines after two empty ones give the same map.
		_, _, again, _ := parseStagedProbe(append([]string{"", ""}, lines[2:]...))
		if !reflect.DeepEqual(have, again) {
			t.Fatalf("the first two lines changed the digests: %v vs %v", have, again)
		}
		// The first line for a digest wins: a later line cannot redirect it.
		for _, l := range lines[2:] {
			if fl := strings.Fields(l); len(fl) == 2 && len(fl[0]) == 64 {
				if have[fl[0]] != fl[1] {
					t.Fatalf("digest %s maps to %q, but its first line says %q", fl[0], have[fl[0]], fl[1])
				}
				break
			}
		}
	})
}

// FuzzParseUntil: the wait loop prints its verdict line, then the last
// attempt's output. The verdict is the first marker line, and nothing after
// it (the command's own output, which may print anything, a marker line
// included) can change it. last_output is the non-empty lines after the
// verdict, and only those.
func FuzzParseUntil(f *testing.F) {
	for _, s := range []string{
		untilMarker + "met=1 attempts=3 last_rc=0\nready\n",
		untilMarker + "met=0 attempts=40 last_rc=7\n\nnot yet\n" + untilMarker + "met=1 attempts=1 last_rc=0\n",
		"noise\n" + untilMarker + "attempts=x last_rc=\n",
		"no verdict at all\n",
		untilMarker,
		"",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, out string) {
		lines := strings.Split(out, "\n")
		var r untilResult
		err := parseUntil(&r, lines)
		first := -1
		for i, l := range lines {
			if strings.HasPrefix(l, untilMarker) {
				first = i
				break
			}
		}
		if first < 0 {
			if err == nil || !reflect.DeepEqual(r, untilResult{}) {
				t.Fatalf("no verdict line, yet err=%v result=%+v", err, r)
			}
			return
		}
		if err != nil {
			t.Fatalf("a verdict line was not read: %v", err)
		}
		var alone untilResult
		if err := parseUntil(&alone, lines[:first+1]); err != nil {
			t.Fatal(err)
		}
		if r.Met != alone.Met || r.Attempts != alone.Attempts || !reflect.DeepEqual(r.LastRC, alone.LastRC) {
			t.Fatalf("what followed the verdict changed it: %+v vs %+v", r, alone)
		}
		var want []string
		for _, l := range lines[first+1:] {
			if l != "" {
				want = append(want, l)
			}
		}
		if !reflect.DeepEqual(r.LastOutput, want) {
			t.Fatalf("last_output = %q, want the non-empty lines after the verdict %q", r.LastOutput, want)
		}
	})
}

// FuzzParseGuestKernel: a guest answers a kernel query either with its own
// hauntty's JSON report ("B <binary>" then JSON) or with the shell fallback's
// lines. Whatever it prints, the report is filed under the machine the
// client asked, with the transport the client used: a guest's text cannot
// name another machine or claim another path.
func FuzzParseGuestKernel(f *testing.F) {
	rep, _ := json.Marshal(map[string]any{"machine": "someone-else", "via": "self", "source": "journal", "total": 2, "groups": []any{}})
	for _, s := range []string{
		"B /tmp/hauntty-agent\n" + string(rep),
		"B /tmp/hauntty-agent\n{not json",
		"R 10 10 0 1\nS journal\nT 0 0",
		"sh: awk: not found",
		"B \n{}",
		"",
	} {
		f.Add(s, uint8(3))
	}
	const label = "hv01/web01"
	f.Fuzz(func(t *testing.T, out string, prio uint8) {
		lines := strings.Split(out, "\n")
		r := parseGuestKernel(label, lines, int(prio%8), time.Time{})
		if r.Machine != label {
			t.Fatalf("the report names machine %q, want %q", r.Machine, label)
		}
		switch r.Via {
		case "guest-binary":
			if len(lines) < 2 || !strings.HasPrefix(lines[0], "B ") || r.Binary != strings.TrimPrefix(lines[0], "B ") {
				t.Fatalf("guest-binary without a binary line: %+v", r)
			}
		case "guest-shell":
			if r.Binary != "" {
				t.Fatalf("a shell answer names a binary: %q", r.Binary)
			}
			if r.ErrorCode == "" && r.Groups == nil {
				t.Fatalf("a parsed shell answer has no groups list")
			}
		default:
			t.Fatalf("via %q", r.Via)
		}
	})
}
