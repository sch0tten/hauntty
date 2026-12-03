package daemon

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/sch0tten/hauntty/internal/osguard"
)

// Output redaction: what a command prints is recorded, so a secret a command
// prints would be in its record. A secret never reaches a record through
// input (the stdin payload is not recorded); output is the way it gets in.
//
// Two independent masks, applied to cmd.N/stdout and cmd.N/stderr after the
// command finishes and BEFORE the done message is sent, so the first reader
// already sees the masked record:
//
//   - the stdin payload (default ON whenever --stdin-file is used): a command
//     that echoes its own secret — `bash -s` running a creds file as a script,
//     a `cat` in the wrong place — must not turn the one channel that keeps a
//     secret out of the transcript into the way it gets in;
//   - credential-shaped text (opt-in, --redact): URL userinfo, password=/token=
//     style parameters and --api-key style flags.
//
// A command run with either mask does not echo its output into the PTY (the
// wrapper's "quiet" mode), because the PTY buffer is written before the
// daemon gets to see the files; `attach` shows the command line only, and
// `peek` says the output is withheld (peek.go).
//
// What the masks do not cover, by construction:
//
//   - A record is masked once, when its command ends. What a background job
//     of that command writes to the record afterwards, or while the record is
//     being masked, is appended as written, unmasked; bytes such a job writes
//     in the instant the record is rewritten can be lost.
//   - A credential pattern is matched within one line. A line longer than
//     the masker holds is cut into pieces, never inside a match the masker
//     can see whole: one that ends within half a window (maskWindow/2) of
//     the cut. A match longer than that (a value of more than 128 KiB) can
//     be cut and then is not masked. The stdin payload is matched wherever
//     it occurs, across lines too.

const redactedMark = "[REDACTED]"

var credentialPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	// scheme://user:password@host — keep the user, mask the password.
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://[^/\s:@]*):[^/\s@]+@`), "${1}:" + redactedMark + "@"},
	// key=value in query strings, env dumps and config lines.
	{regexp.MustCompile(`(?i)\b((?:password|passwd|pwd|pass|token|access_token|refresh_token|api[_-]?key|secret|client_secret|auth)=)[^&\s"'<>;,]+`), "${1}" + redactedMark},
	// "password": "value" in JSON.
	{regexp.MustCompile(`(?i)("(?:password|passwd|token|access_token|api[_-]?key|secret|client_secret)"\s*:\s*")[^"]*"`), "${1}" + redactedMark + `"`},
	// --api-key VALUE / --password=VALUE on a command line (ps, /proc/<pid>/cmdline).
	{regexp.MustCompile(`(?i)(--(?:api-key|apikey|password|passwd|token|secret)(?:=|\s+))[^\s"']+`), "${1}" + redactedMark},
}

// minSecretLen is the shortest part of a stdin payload that is masked on its
// own: a line, or the value of a KEY=VALUE or KEY: VALUE line. Shorter parts
// ("yes", "1", "root") are not secrets worth destroying unrelated output
// over. The whole payload is held to minWholeSecretLen instead.
const minSecretLen = 6

// minWholeSecretLen is the shortest whole stdin payload that is masked. The
// caller declared that text secret, so the bar is lower than for a part of
// it: a 4-digit PIN is masked. Below that a mask protects nothing and would
// rewrite every "y" or "1" the command prints.
const minWholeSecretLen = 4

// stdinSecrets derives the strings to mask from a stdin payload: the whole
// payload (trimmed of surrounding whitespace and quotes) when it is at least
// minWholeSecretLen long, and each line and the value side of KEY=VALUE and KEY: VALUE
// lines when they are at least minSecretLen long. Longest first, so a line
// is masked before a value inside it would leave fragments.
func stdinSecrets(payload []byte) []string {
	seen := map[string]bool{}
	clean := func(s string) string { return strings.Trim(strings.TrimSpace(s), `"'`) }
	add := func(s string) {
		if s = clean(s); len(s) >= minSecretLen {
			seen[s] = true
		}
	}
	if whole := clean(string(payload)); len(whole) >= minWholeSecretLen {
		seen[whole] = true
	}
	for _, line := range strings.Split(string(payload), "\n") {
		add(line)
		if _, v, ok := strings.Cut(line, "="); ok {
			add(v)
		}
		if _, v, ok := strings.Cut(line, ":"); ok {
			add(v)
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// redactBytes applies the masks to one block of output and reports how many
// occurrences it replaced. The stdin-derived secrets are replaced wherever
// they occur in the block; the credential patterns are applied line by line.
func redactBytes(data []byte, secrets []string, credentials bool) ([]byte, int) {
	n := 0
	for _, s := range secrets {
		if c := bytes.Count(data, []byte(s)); c > 0 {
			n += c
			data = bytes.ReplaceAll(data, []byte(s), []byte(redactedMark))
		}
	}
	if !credentials {
		return data, n
	}
	out := make([]byte, 0, len(data))
	for rest := data; len(rest) > 0; {
		line, nl := rest, 0
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, nl = rest[:i], 1
		}
		rest = rest[len(line)+nl:]
		out = append(out, maskCredentials(line, &n)...)
		if nl == 1 {
			out = append(out, '\n')
		}
	}
	return out, n
}

// maskCredentials applies the credential patterns to one line and adds the
// number of replacements to *n.
func maskCredentials(line []byte, n *int) []byte {
	for _, p := range credentialPatterns {
		// Count only real changes: a match that already reads [REDACTED]
		// (masked by an earlier pattern) is not a second secret.
		line = p.re.ReplaceAllFunc(line, func(m []byte) []byte {
			r := p.re.ReplaceAll(m, []byte(p.repl))
			if !bytes.Equal(r, m) {
				*n++
			}
			return r
		})
	}
	return line
}

// maskWindow is the least amount of output the masker looks at as one block.
// A command can print gigabytes, and a daemon that loaded a record whole to
// mask it would be killed for memory, taking every session on the host with
// it; so a record is masked as a stream, holding two windows at most.
const maskWindow = 256 << 10

// masker applies the masks to a stream in bounded memory. It cuts the stream
// into blocks at points where no mask can match across: after a newline
// (credential patterns are per line) that no occurrence of a stdin-derived
// secret spans (the whole payload is one of those secrets and can have many
// lines). A line longer than the window is cut at a blank, or failing that
// anywhere, and then moved out of any secret and any credential match that
// spans it: a pattern can hold a blank ("password": "…", --password VALUE).
type masker struct {
	secrets     []string
	credentials bool
	window      int // at least twice the longest secret
	longest     int // length of the longest secret
	n           int // occurrences masked so far
	peak        int // the most bytes held at once
}

func newMasker(secrets []string, credentials bool) *masker {
	m := &masker{secrets: secrets, credentials: credentials, window: maskWindow}
	for _, s := range secrets {
		if len(s) > m.longest {
			m.longest = len(s)
		}
	}
	if m.window < 2*m.longest {
		m.window = 2 * m.longest
	}
	return m
}

// lookahead is how many bytes a cut leaves after it unprocessed, so that a
// mask that begins before the cut is seen whole and can be seen to span it:
// the longest secret, and with the credential patterns half a window, since
// a pattern's match has no length of its own.
func (m *masker) lookahead() int {
	if m.credentials && m.window/2 > m.longest {
		return m.window / 2
	}
	return m.longest
}

// run reads r to its end and hands emit each block in order: the bytes as
// read, the same bytes masked, and whether masking changed them.
func (m *masker) run(r io.Reader, emit func(orig, masked []byte, changed bool) error) error {
	size := 2 * m.window
	buf := make([]byte, 0, size)
	for {
		got, err := io.ReadFull(r, buf[len(buf):size])
		buf = buf[:len(buf)+got]
		if len(buf) > m.peak {
			m.peak = len(buf)
		}
		eof := err == io.EOF || err == io.ErrUnexpectedEOF
		if err != nil && !eof {
			return err
		}
		cut := len(buf)
		if !eof {
			cut = m.cut(buf)
		}
		if cut > 0 {
			before := m.n
			masked, c := redactBytes(buf[:cut], m.secrets, m.credentials)
			m.n += c
			if err := emit(buf[:cut], masked, m.n != before); err != nil {
				return err
			}
		}
		if eof {
			return nil
		}
		buf = buf[:copy(buf, buf[cut:])]
	}
}

// cut chooses where a full buffer is split: the bytes before the cut are
// masked now, the rest waits for more input. The cut leaves lookahead bytes
// unprocessed, so a mask that begins before the cut and is no longer than
// that is entirely in the buffer and can be seen to span it.
func (m *masker) cut(buf []byte) int {
	limit := len(buf) - m.lookahead()
	cut := limit
	if i := bytes.LastIndexByte(buf[:limit], '\n'); i >= 0 {
		cut = i + 1
	} else if i := bytes.LastIndexAny(buf[:limit], " \t"); i >= 0 {
		cut = i + 1
	}
	// Move the cut out of any secret or credential match that spans it, to
	// the line start before that occurrence where there is one, else to
	// where the occurrence begins. Each move goes left, so this ends.
	for {
		start, end, spans := m.spanning(buf, cut)
		if !spans {
			start, end, spans = m.credentialSpanning(buf, cut)
		}
		if !spans {
			return cut
		}
		switch i := bytes.LastIndexByte(buf[:start], '\n'); {
		case i >= 0:
			cut = i + 1
		case start > 0:
			cut = start
		default:
			return end // the occurrence opens the buffer: take it whole
		}
	}
}

// credentialSpanning finds a match of a credential pattern that begins
// before cut and ends after it. Patterns are matched within a line, so a
// cut just after a newline is never inside one; otherwise the line around
// the cut is searched, as far as the buffer holds it.
func (m *masker) credentialSpanning(buf []byte, cut int) (start, end int, found bool) {
	if !m.credentials || cut <= 0 || cut >= len(buf) || buf[cut-1] == '\n' {
		return 0, 0, false
	}
	lo := bytes.LastIndexByte(buf[:cut], '\n') + 1
	hi := len(buf)
	if i := bytes.IndexByte(buf[cut:], '\n'); i >= 0 {
		hi = cut + i
	}
	line := buf[lo:hi]
	for _, p := range credentialPatterns {
		for _, loc := range p.re.FindAllIndex(line, -1) {
			if s, e := lo+loc[0], lo+loc[1]; s < cut && e > cut {
				return s, e, true
			}
		}
	}
	return 0, 0, false
}

// spanning finds an occurrence of a secret that begins before cut and ends
// after it.
func (m *masker) spanning(buf []byte, cut int) (start, end int, found bool) {
	for _, s := range m.secrets {
		lo := cut - len(s) + 1
		if lo < 0 {
			lo = 0
		}
		hi := cut + len(s) - 1
		if hi > len(buf) {
			hi = len(buf)
		}
		if i := bytes.Index(buf[lo:hi], []byte(s)); i >= 0 {
			return lo + i, lo + i + len(s), true
		}
	}
	return 0, 0, false
}

// redactFile masks a recorded output file. It reads the record as a stream
// and rewrites it only when something was masked, and then in place, from
// the first changed block on: the file keeps its inode, because a background
// job of the command may still hold a descriptor on it. The wrapper opens
// records for appending, so what such a job writes later lands at the end of
// the rewritten record (see the limits at the top of this file).
//
// An error means the file could not be read or rewritten, so it may still
// hold what should have been masked. The caller must not serve it.
func redactFile(path string, secrets []string, credentials bool) (int, error) {
	f, _, err := openRegularFile(path, os.O_RDWR|os.O_APPEND)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil // the command wrote nothing to this stream
		}
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	// The record as it is now. A background job may be appending; what it
	// adds from here on is not part of what the command wrote.
	size := st.Size()

	var (
		spool   *os.File // the masked text from the first changed block on
		first   int64    // where that block starts in the record
		scanned int64
	)
	defer func() {
		if spool != nil {
			spool.Close()
			osguard.Remove(spool.Name())
		}
	}()
	m := newMasker(secrets, credentials)
	err = m.run(io.NewSectionReader(f, 0, size), func(orig, masked []byte, changed bool) error {
		defer func() { scanned += int64(len(orig)) }()
		if spool == nil {
			if !changed {
				return nil
			}
			tmp, cerr := os.CreateTemp(filepath.Dir(path), "masking-*")
			if cerr != nil {
				return cerr
			}
			spool, first = tmp, scanned
		}
		_, werr := spool.Write(masked)
		return werr
	})
	if err != nil {
		return 0, err
	}
	if spool == nil {
		return 0, nil
	}
	return m.n, rewriteFrom(f, first, size, spool)
}

// rewriteFrom replaces the record's bytes [first, size) with the spooled
// text. Bytes a background job appended after size are kept, unmasked, behind
// it. The descriptor is in append mode, as every other writer's is: the
// record is cut at first and everything else is appended.
func rewriteFrom(f *os.File, first, size int64, spool *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if late := st.Size() - size; late > 0 {
		if _, err := io.Copy(spool, io.NewSectionReader(f, size, late)); err != nil {
			return err
		}
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := f.Truncate(first); err != nil {
		return err
	}
	_, err = io.Copy(f, spool)
	return err
}
