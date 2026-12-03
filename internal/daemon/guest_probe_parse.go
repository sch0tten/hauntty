package daemon

import (
	"fmt"
	"strconv"
	"strings"
)

// The framing of a shell-probe reply: sections, their data and error lines,
// their exit status and their cut marker (the line protocol is described in
// guest_probe.go). Nothing here knows what a section means.

// probeSection is one framed section of a probe reply.
type probeSection struct {
	lines []string // data lines, the one-space prefix removed
	errs  []string // stderr lines of a failed command
	rc    int      // the command's exit status (0 when the section has none; probeStatusUnread when it could not be read)
	cut   int      // > 0: the section really had this many lines and was capped
}

func (s *probeSection) linesOrNil() []string {
	if s == nil {
		return nil
	}
	return s.lines
}

func (s *probeSection) text() string {
	if s == nil {
		return ""
	}
	return strings.Join(s.lines, "\n")
}

// probeStatusUnread is the status of a section whose "#R" line does not
// hold an exit status. It is not one a command can exit with, and it is not
// zero: a status that cannot be read is never taken for success.
const probeStatusUnread = -1

// parseProbeStatus reads the text of a "#R" line: an exit status, 0 to 255
// in decimal digits, or probeStatusUnread.
func parseProbeStatus(text string) int {
	text = strings.TrimSpace(text)
	if len(text) == 0 || len(text) > 3 {
		return probeStatusUnread
	}
	rc := 0
	for _, c := range text {
		if c < '0' || c > '9' {
			return probeStatusUnread
		}
		rc = rc*10 + int(c-'0')
	}
	if rc > 255 {
		return probeStatusUnread
	}
	return rc
}

// failure is the cmdRunner-shaped outcome of a section's command: its stderr
// and a non-nil error when it exited non-zero, its status could not be
// read, or its output was cut.
func (s *probeSection) failure() (string, error) {
	switch {
	case s == nil:
		return "the probe has no answer for this", fmt.Errorf("not run")
	case s.rc == probeStatusUnread:
		msg := "the probe's exit status for this section could not be read — not taken for success"
		return msg, fmt.Errorf("%s", msg)
	case s.cut > 0:
		msg := fmt.Sprintf("the probe's output was cut (%d lines) — not a complete answer", s.cut)
		return msg, fmt.Errorf("%s", msg)
	case s.rc != 0:
		stderr := strings.Join(s.errs, "\n")
		if s.rc == 124 && stderr == "" {
			stderr = fmt.Sprintf("timed out after %ds in the guest", probeCmdTimeoutS)
		}
		return stderr, fmt.Errorf("exit status %d", s.rc)
	}
	return "", nil
}

// guestProbe is a parsed probe reply.
type guestProbe struct {
	sections map[string]*probeSection
}

func (p *guestProbe) sec(name string) *probeSection { return p.sections[name] }

// parseProbe reads a probe reply's framing. It refuses a reply that does not
// start with the header (not a probe's output at all) or does not end with
// #END (truncated): a partial reply must never become a partial census.
func parseProbe(out string) (*guestProbe, error) {
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	if i >= len(lines) || lines[i] != probeHeader {
		got := ""
		if i < len(lines) {
			got = lines[i]
		}
		if why, ok := strings.CutPrefix(got, probeFailed); ok {
			return nil, fmt.Errorf("the script could not run:%s", why)
		}
		return nil, fmt.Errorf("not a probe reply (first line %q)", firstLine(got))
	}
	p := &guestProbe{sections: map[string]*probeSection{}}
	var cur *probeSection
	curName := ""
	ended := false
	for _, line := range lines[i+1:] {
		if ended {
			if strings.TrimSpace(line) != "" {
				return nil, fmt.Errorf("output after the end marker")
			}
			continue
		}
		switch {
		case line == probeEnd:
			if cur != nil {
				return nil, fmt.Errorf("section %q was never closed", curName)
			}
			ended = true
		case strings.HasPrefix(line, "#S "):
			if cur != nil {
				return nil, fmt.Errorf("section %q opened inside %q", line[3:], curName)
			}
			curName = line[3:]
			if _, dup := p.sections[curName]; dup {
				return nil, fmt.Errorf("section %q appears twice", curName)
			}
			cur = &probeSection{}
		case strings.HasPrefix(line, "#E "):
			if cur == nil || line[3:] != curName {
				return nil, fmt.Errorf("unexpected section end %q", line[3:])
			}
			p.sections[curName] = cur
			cur = nil
		case cur == nil:
			// Between sections: nothing the script prints lands here.
			if strings.TrimSpace(line) != "" {
				return nil, fmt.Errorf("unframed output %q", firstLine(line))
			}
		case strings.HasPrefix(line, " "):
			cur.lines = append(cur.lines, line[1:])
		case strings.HasPrefix(line, "!"):
			cur.errs = append(cur.errs, line[1:])
		case strings.HasPrefix(line, "#R "):
			cur.rc = parseProbeStatus(line[3:])
		case strings.HasPrefix(line, "#T "):
			// A count that cannot be read still says the section was cut.
			cur.cut, _ = strconv.Atoi(strings.TrimSpace(line[3:]))
			if cur.cut <= 0 {
				cur.cut = 1
			}
		case line == "":
			// An empty line inside a section carries no data.
		default:
			return nil, fmt.Errorf("unframed line in section %q: %q", curName, firstLine(line))
		}
	}
	if !ended {
		return nil, fmt.Errorf("the reply ends without its end marker — truncated")
	}
	return p, nil
}
