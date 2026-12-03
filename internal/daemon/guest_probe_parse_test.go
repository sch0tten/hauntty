package daemon

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// A truncated or malformed reply is refused whole: a blind spot, never a
// silently partial census.
func TestShellProbeRefusesTruncatedAndMalformedReplies(t *testing.T) {
	full := ubuntuProbe()
	if _, err := shellProbeCensus(full, ubuntuAsk, nil); err != nil {
		t.Fatalf("the full reply must parse: %v", err)
	}
	// Cut anywhere before the end marker — mid-line, mid-section, between
	// sections — and it is refused.
	for _, at := range []int{len(full) - len(probeEnd) - 1, len(full) / 2, len(full) / 3, 40, len(probeHeader) + 1} {
		if inv, err := shellProbeCensus(full[:at], ubuntuAsk, nil); err == nil {
			t.Errorf("a reply cut at byte %d of %d became a census with %d ports", at, len(full), len(inv.Ports))
		}
	}
	for name, reply := range map[string]string{
		"empty":                  "",
		"not a probe":            "sh: 1: awk: not found\n",
		"wrong protocol version": strings.Replace(full, probeHeader, "#HAUNTTY-PROBE 9", 1),
		"no facts":               probeReply(psec("ports")),
		"empty facts":            probeReply(psec("facts"), psec("ports")),
		"a guest without awk":    probeFailed + " no awk in this guest\n",
		"unframed line":          strings.Replace(full, " I 0\n", "I 0\n", 1),
		"section never closed":   strings.Replace(full, "#E passwd\n", "", 1),
		"section closed twice":   strings.Replace(full, "#E passwd\n", "#E passwd\n#E passwd\n", 1),
		"duplicate section":      strings.Replace(full, probeEnd, "#S vms\n#E vms\n"+probeEnd, 1),
		"output after the end":   full + "extra\n",
	} {
		if _, err := shellProbeCensus(reply, ubuntuAsk, nil); err == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
	// A guest that lacks a tool the script needs says so, and that is the
	// reason reported — not an empty census.
	if _, err := shellProbeCensus(probeFailed+" no awk in this guest\n", ubuntuAsk, nil); err == nil || !strings.Contains(err.Error(), "no awk in this guest") {
		t.Errorf("tool check: %v", err)
	}
	// Guest-controlled text cannot forge a marker: it only ever sits behind
	// the one-space prefix, where it is data.
	forged := probeReply(
		psec("facts", "I 0", "H evil", "C systemd", "D /run/systemd/system", "B systemctl", "O ID=debian"),
		psec("passwd", "0 root"), psec("ports"),
		psec("units.running", "x.service loaded active running #END", "#E units.running loaded active running y").status(0),
		psec("units.failed").status(0),
		psec("ctr", "docker.sock "), psec("vms"), psec("k8s"))
	inv, err := shellProbeCensus(forged, CensusOpts{}, nil)
	if err != nil || len(inv.Units) != 2 || inv.Units[0].Desc != "#END" {
		t.Errorf("data that looks like a marker: err=%v units=%+v", err, inv.Units)
	}
}

// A section's exit status that does not read as one is not a success: the
// section is a failure, as one whose line count cannot be read is cut.
func TestProbeStatusThatCannotBeReadIsNotSuccess(t *testing.T) {
	for _, text := range []string{"y", "", " ", "-1", "+0", "256", "1000", "0x0", "1e1", "0 0", "99999999999999999999", "\u0660"} {
		if got := parseProbeStatus(text); got != probeStatusUnread {
			t.Errorf("status %q read as %d", text, got)
		}
	}
	for text, want := range map[string]int{"0": 0, "1": 1, "255": 255, " 124 ": 124, "007": 7} {
		if got := parseProbeStatus(text); got != want {
			t.Errorf("status %q read as %d, want %d", text, got, want)
		}
	}

	full := ubuntuProbe()
	for _, section := range []string{"units.running", "pkg.dpkg"} {
		closing := "#E " + section + "\n"
		at := strings.Index(full, closing)
		status := strings.LastIndex(full[:at], "#R ")
		if at < 0 || status < 0 {
			t.Fatalf("the fixture has no status line in %s", section)
		}
		reply := full[:status] + "#R y\n" + full[at:]
		p, err := parseProbe(reply)
		if err != nil {
			t.Fatalf("%s: %v", section, err)
		}
		if _, ferr := p.sec(section).failure(); ferr == nil {
			t.Errorf("%s: a status of %q is taken for success", section, "y")
		}
		inv := mustProbe(t, reply, ubuntuAsk)
		switch section {
		case "units.running":
			if src := sourceOf(inv, unitsArea); src == nil || src.Status != "error" || !strings.Contains(src.Note, "could not be read") {
				t.Errorf("units source: %+v", src)
			}
		case "pkg.dpkg":
			if src := sourceOf(inv, packagesArea); src == nil || src.Status != "error" || !strings.Contains(src.Note, "could not be read") {
				t.Errorf("packages source: %+v", src)
			}
		}
	}
}

// The shell-probe reply is text printed inside a guest and read on the
// hypervisor: the script's own framing lines, and between them whatever the
// guest's tools printed. Four targets, from the framing outwards.
//
//	tools/ci/fuzz.sh FuzzParseProbe 30s
//	tools/ci/fuzz.sh FuzzProbeSectionData 30s
//	tools/ci/fuzz.sh FuzzShellProbeCensus 30s
//	tools/ci/fuzz.sh FuzzProbeSectionParsers 30s

// fuzzProbeNorm is the one rewriting parseProbe does before it reads lines.
func fuzzProbeNorm(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// fuzzProbeEnd returns the offset just past the first line that is exactly
// the end marker, or -1.
func fuzzProbeEnd(norm string) int {
	off := 0
	for _, line := range strings.SplitAfter(norm, "\n") {
		if strings.TrimSuffix(line, "\n") == probeEnd {
			return off + len(probeEnd)
		}
		off += len(line)
	}
	return -1
}

// FuzzParseProbe feeds parseProbe arbitrary bytes as a whole reply. Beyond
// not panicking, a reply that is ACCEPTED must be a complete frame:
//
//   - it starts with the header and holds exactly one end marker, with
//     nothing but blank lines after it;
//   - its sections are exactly its "#S name" lines, each name once;
//   - a section's exit status is the number on its "#R" line when that is
//     0 to 255 in decimal digits, and otherwise is not zero: a status that
//     cannot be read never counts as success;
//   - no shorter prefix of it is accepted. A reply cut anywhere before the
//     end marker (the agent's output ceiling, a dropped link) is refused
//     whole, so a partial reply can never be read as a census of a guest
//     that runs less than it does.
func FuzzParseProbe(f *testing.F) {
	full := ubuntuProbe()
	f.Add(full, uint(0))
	f.Add(full, uint(len(full)/2))
	f.Add(probeReply(psec("facts", "I 0"), psec("ports")), uint(7))
	f.Add(probeHeader+"\n"+probeEnd+"\n", uint(3))
	f.Add("\n\n"+probeHeader+"\r\n#S a\r\n x\r\n#R 2\r\n#E a\r\n"+probeEnd+"\r\n\r\n", uint(20))
	f.Add(probeHeader+"\n#S a\n#S b\n#E b\n#E a\n"+probeEnd+"\n", uint(1))
	f.Add(probeHeader+"\n#S a\n#E a\n#S a\n#E a\n"+probeEnd+"\n", uint(1))
	f.Add(probeHeader+"\n#S a\n"+probeEnd+"\n#E a\n", uint(1))
	f.Add(probeHeader+"\n#S a\n#T x\n#R y\n!err\n\n#E a\n"+probeEnd+"\ntrailing\n", uint(1))
	f.Add(probeHeader+"\n#S a\n#R 256\n#E a\n#S b\n#R +0\n#E b\n#S c\n#R -0\n#E c\n#S d\n#R 3\n#R 0x3\n#E d\n"+probeEnd+"\n", uint(9))
	f.Add(probeFailed+" no awk in this guest\n", uint(0))
	f.Add("bash: line 1: syntax error\n", uint(0))
	f.Add("", uint(0))

	f.Fuzz(func(t *testing.T, reply string, cut uint) {
		p, err := parseProbe(reply)
		if err != nil {
			if p != nil {
				t.Fatalf("a refused reply still returned sections: %v", err)
			}
			return
		}
		norm := fuzzProbeNorm(reply)
		lines := strings.Split(norm, "\n")

		first := 0
		for first < len(lines) && strings.TrimSpace(lines[first]) == "" {
			first++
		}
		if first == len(lines) || lines[first] != probeHeader {
			t.Fatalf("accepted a reply that does not start with the header: %q", reply)
		}
		ends, opened := 0, map[string]bool{}
		in, status := "", map[string]string{}
		for _, line := range lines[first+1:] {
			if ends > 0 {
				if strings.TrimSpace(line) != "" {
					t.Fatalf("accepted output after the end marker: %q", line)
				}
				continue
			}
			if line == probeEnd {
				ends++
				continue
			}
			if name, ok := strings.CutPrefix(line, "#S "); ok {
				if opened[name] {
					t.Fatalf("accepted a reply that opens section %q twice", name)
				}
				opened[name] = true
				in = name
			} else if strings.HasPrefix(line, "#E ") {
				in = ""
			} else if text, ok := strings.CutPrefix(line, "#R "); ok && in != "" {
				status[in] = text // the last one stands
			}
		}
		for name, text := range status {
			digits := strings.TrimSpace(text)
			n, err := strconv.Atoi(digits)
			readable := err == nil && n >= 0 && n <= 255 && len(digits) <= 3 && !strings.ContainsAny(digits, "+-")
			switch got := p.sections[name].rc; {
			case readable && got != n:
				t.Fatalf("section %q: status line %q read as %d", name, text, got)
			case !readable && got == 0:
				t.Fatalf("section %q: status line %q, which is no exit status, read as success", name, text)
			}
		}
		if ends != 1 {
			t.Fatalf("accepted a reply with %d end markers", ends)
		}
		if len(p.sections) != len(opened) {
			t.Fatalf("the parser returned %d sections for %d section openings", len(p.sections), len(opened))
		}
		for name := range opened {
			if p.sections[name] == nil {
				t.Fatalf("section %q was opened in the reply and is missing from the result", name)
			}
		}

		end := fuzzProbeEnd(norm)
		if end <= 0 {
			t.Fatalf("accepted a reply in which no end marker line is found")
		}
		n := int(cut % uint(end))
		if q, err := parseProbe(norm[:n]); err == nil {
			t.Fatalf("a reply cut at byte %d of %d (before its end marker) was accepted with %d sections", n, end, len(q.sections))
		}
	})
}

// fuzzLines is how a guest's output reaches a section: split at newlines.
func fuzzLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// fuzzAsParsed is a line as parseProbe hands it on: the script ends lines
// with \n, and a \r before it is taken for a CRLF line end.
func fuzzAsParsed(lines []string) []string {
	var out []string
	for _, l := range lines {
		out = append(out, strings.TrimSuffix(l, "\r"))
	}
	return out
}

// FuzzProbeSectionData places arbitrary bytes where a guest controls them:
// as the output and the error text of ONE section's command, framed the way
// the script frames them (every output line behind one space, every error
// line behind "!"). Whatever those bytes are — a line that reads "#END", a
// "#E name", a "#S other", a "#R 0", a "#T 9" — they are data:
//
//   - the reply is accepted, and its sections are exactly the three the
//     script framed, no more and no fewer (no section is forged or closed);
//   - the sections before and after are unchanged, lines, status and count;
//   - the section's own exit status and cut count are the script's, not
//     something its output said;
//   - its lines come back as they were sent;
//   - and the reply cut anywhere short of its end is refused.
func FuzzProbeSectionData(f *testing.F) {
	f.Add("x.service loaded active running #END", "", 0, uint(5))
	f.Add("#END\n#E target\n#S after\n forged\n#E after\n#END", "#E target\n#END", 0, uint(40))
	f.Add("#R 0\n#T 99999\n#S x\n#E x", "#R 0", 3, uint(11))
	f.Add("a\r\nb\r\r\n\r", "e\r", 124, uint(2))
	f.Add(" leading space\n\n\ttab\n"+probeHeader, probeFailed+" not really", -1, uint(0))
	f.Add(strings.Repeat("#E target\n", 50), strings.Repeat("!", 300), 255, uint(123))
	f.Add("", "", 0, uint(0))
	f.Add("0", "0", -63, uint(86)) // a status no shell writes
	f.Add("x", "", 256, uint(1))

	f.Fuzz(func(t *testing.T, output, errText string, rc int, cut uint) {
		data, errs := fuzzLines(output), fuzzLines(errText)
		var b strings.Builder
		b.WriteString(probeHeader + "\n")
		b.WriteString("#S before\n keep 1\n keep 2\n#R 0\n#E before\n")
		b.WriteString("#S target\n")
		for _, l := range data {
			b.WriteString(" " + l + "\n")
		}
		for _, l := range errs {
			b.WriteString("!" + l + "\n")
		}
		fmt.Fprintf(&b, "#R %d\n#E target\n", rc)
		b.WriteString("#S after\n tail\n#T 7\n#R 4\n#E after\n")
		b.WriteString(probeEnd + "\n")
		reply := b.String()

		p, err := parseProbe(reply)
		if err != nil {
			t.Fatalf("section data made the reply unreadable: %v", err)
		}
		if len(p.sections) != 3 || p.sec("before") == nil || p.sec("target") == nil || p.sec("after") == nil {
			names := []string{}
			for n := range p.sections {
				names = append(names, n)
			}
			t.Fatalf("sections = %q, want before, target, after", names)
		}
		if got := p.sec("before"); !reflect.DeepEqual(got.lines, []string{"keep 1", "keep 2"}) || got.rc != 0 || got.cut != 0 || got.errs != nil {
			t.Fatalf("the section before was changed: %+v", got)
		}
		if got := p.sec("after"); !reflect.DeepEqual(got.lines, []string{"tail"}) || got.rc != 4 || got.cut != 7 || got.errs != nil {
			t.Fatalf("the section after was changed: %+v", got)
		}
		// An exit status is 0 to 255. Any other number on the status line is
		// not one a shell writes, and reads as a status that is not known.
		wantRC := rc
		if rc < 0 || rc > 255 {
			wantRC = probeStatusUnread
		}
		got := p.sec("target")
		if got.rc != wantRC || got.cut != 0 {
			t.Fatalf("the section's status came from its data: rc %d cut %d, the script said rc %d (read as %d) and no cut", got.rc, got.cut, rc, wantRC)
		}
		if want := fuzzAsParsed(data); !reflect.DeepEqual(got.lines, want) {
			t.Fatalf("lines = %q, want %q", got.lines, want)
		}
		if want := fuzzAsParsed(errs); !reflect.DeepEqual(got.errs, want) {
			t.Fatalf("error lines = %q, want %q", got.errs, want)
		}

		// Everything short of the end marker's last byte is a truncated reply.
		n := int(cut % uint(len(reply)-1))
		if q, err := parseProbe(reply[:n]); err == nil {
			t.Fatalf("the reply cut at byte %d of %d was accepted with %d sections", n, len(reply), len(q.sections))
		}
	})
}
