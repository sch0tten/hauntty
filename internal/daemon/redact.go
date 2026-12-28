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
//     style parameters and --api-key style flags, credential headers
//     (Authorization, X-Api-Key), and private keys in PEM armour, from a
//     BEGIN … PRIVATE KEY marker to its END marker.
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
//   - A key block with no END marker is masked to the end of the output, and
//     a bare key with no armour — a hex string, an unarmoured base64 blob —
//     is not recognised: nothing marks where it begins and ends.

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
	// Authorization: Bearer VALUE / Proxy-Authorization: Basic VALUE, as curl -v, a proxy log, a `curl -H`
	// command line or a JSON dump of headers prints it. The scheme word is kept when it is one of the three
	// common ones; otherwise the whole value goes. The value ends at a quote or at the end of the line.
	{regexp.MustCompile(`(?i)\b((?:proxy-)?authorization["']?\s*[:=]\s*["']?(?:(?:bearer|basic|token)\s+)?)[^"'\r\n]+`), "${1}" + redactedMark},
	// X-Api-Key: VALUE and the other headers whose whole value is a credential.
	{regexp.MustCompile(`(?i)\b((?:x-api-key|x-auth-token|x-amz-security-token|private-token)["']?\s*[:=]\s*["']?)[^"'\s,;]+`), "${1}" + redactedMark},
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
// lines when they are at least minSecretLen long, except a line that is a
// private-key marker. Longest first, so a line is masked before a value
// inside it would leave fragments.
func stdinSecrets(payload []byte) []string {
	seen := map[string]bool{}
	clean := func(s string) string { return strings.Trim(strings.TrimSpace(s), `"'`) }
	add := func(s string) {
		// A key marker is not a secret, and masking it would hide where a
		// key begins: when the payload is a key and the command prints
		// another one, that key's markers must still be there to be seen.
		if s = clean(s); len(s) >= minSecretLen && !isKeyMarker(s) {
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

// The markers of a private key in PEM armour: RSA, EC, DSA, OPENSSH,
// ENCRYPTED, PKCS#8 (no label) and the PGP "PRIVATE KEY BLOCK". The label is
// bounded so that a marker is at most 59 bytes: the masker's lookahead must
// hold one whole.
var (
	pemBegin = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]{0,24}PRIVATE KEY[A-Z ]{0,8}-----`)
	pemEnd   = regexp.MustCompile(`-----END [A-Z0-9 ]{0,24}PRIVATE KEY[A-Z ]{0,8}-----`)
)

// isKeyMarker reports whether s is a private-key marker and nothing else.
func isKeyMarker(s string) bool {
	for _, re := range []*regexp.Regexp{pemBegin, pemEnd} {
		if loc := re.FindStringIndex(s); loc != nil && loc[0] == 0 && loc[1] == len(s) {
			return true
		}
	}
	return false
}

// redactBytes applies the masks to one whole buffer and reports how many
// occurrences it replaced; the buffer begins outside a private-key block.
func redactBytes(data []byte, secrets []string, credentials bool) ([]byte, int) {
	out, n, _ := redactBlock(data, secrets, credentials, false)
	return out, n
}

// redactBlock masks one block of a stream. inKey says the block begins inside
// a private-key block; the third result says whether it ends inside one. n
// counts stdin-secret occurrences, credential-pattern matches and key blocks
// BEGUN in this block.
//
// The stdin-derived secrets are replaced wherever they occur; with credentials
// the block is then walked left to right: the text outside a key gets the
// per-line credential patterns, a key block collapses to its BEGIN marker,
// [REDACTED] and its END marker. A key with no END marker masks the rest of
// the block and leaves the state set, so the next block knows to keep dropping.
func redactBlock(data []byte, secrets []string, credentials, inKey bool) (out []byte, n int, stillInKey bool) {
	for _, s := range secrets {
		if c := bytes.Count(data, []byte(s)); c > 0 {
			n += c
			data = bytes.ReplaceAll(data, []byte(s), []byte(redactedMark))
		}
	}
	if !credentials {
		return data, n, false
	}
	out = make([]byte, 0, len(data))
	rest := data
	for {
		if inKey {
			loc := pemEnd.FindIndex(rest)
			if loc == nil {
				return out, n, true // the body is dropped, the next block too
			}
			out = append(out, rest[loc[0]:loc[1]]...)
			rest, inKey = rest[loc[1]:], false
			continue
		}
		loc := pemBegin.FindIndex(rest)
		if loc == nil {
			return append(out, maskLines(rest, &n)...), n, false
		}
		out = append(out, maskLines(rest[:loc[0]], &n)...)
		out = append(out, rest[loc[0]:loc[1]]...)
		out = append(out, redactedMark...)
		n++
		rest, inKey = rest[loc[1]:], true
	}
}

// maskLines applies the credential patterns line by line and adds the number
// of replacements to *n. The last line, which may hold no newline, is where a
// key marker or the end of the block cuts a line short.
func maskLines(data []byte, n *int) []byte {
	out := make([]byte, 0, len(data))
	for rest := data; len(rest) > 0; {
		line, nl := rest, 0
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, nl = rest[:i], 1
		}
		rest = rest[len(line)+nl:]
		out = append(out, maskCredentials(line, n)...)
		if nl == 1 {
			out = append(out, '\n')
		}
	}
	return out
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
// spans it: a pattern can hold a blank ("password": "…", --password VALUE),
// and a key marker holds no newline. A key block that runs past a block is
// carried in inKey: what follows is dropped until the END marker is read.
type masker struct {
	secrets     []string
	credentials bool
	window      int  // at least twice the longest secret
	longest     int  // length of the longest secret
	inKey       bool // the next block begins inside a private-key block
	n           int  // occurrences masked so far
	peak        int  // the most bytes held at once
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
			masked, c, inKey := redactBlock(buf[:cut], m.secrets, m.credentials, m.inKey)
			m.n += c
			m.inKey = inKey
			// A block inside a key is dropped without a count, so only the
			// bytes themselves say whether anything changed.
			if err := emit(buf[:cut], masked, !bytes.Equal(buf[:cut], masked)); err != nil {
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

// credentialSpanning finds a match of a credential pattern, or of a key
// marker, that begins before cut and ends after it. Patterns are matched
// within a line, and a marker holds no newline, so a cut just after a newline
// is never inside one; otherwise the line around the cut is searched, as far
// as the buffer holds it.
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
	// Splitting a marker would lose the key it opens or closes: a piece of
	// one is no marker, so the key would read as ordinary text.
	for _, re := range []*regexp.Regexp{pemBegin, pemEnd} {
		for _, loc := range re.FindAllIndex(line, -1) {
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
