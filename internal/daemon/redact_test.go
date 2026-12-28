package daemon

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestRedactCredentialPatterns(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://admin:s3cr3t!x@192.0.2.5:8443/s1", "https://admin:[REDACTED]@192.0.2.5:8443/s1"},
		{`{"url":"https://192.0.2.5/s1?user=admin&password=s3cr3tx"}`, `{"url":"https://192.0.2.5/s1?user=admin&password=[REDACTED]"}`},
		{"server --api-key sk-abcdef123456 --port 8000", "server --api-key [REDACTED] --port 8000"},
		{"TOKEN=abcdef123 other=1", "TOKEN=[REDACTED] other=1"},
		{`"password": "hunter22"`, `"password": "[REDACTED]"`},
		{"bypass=1 compass=north", "bypass=1 compass=north"}, // \b: no partial-word hits
		{"plain line, nothing here", "plain line, nothing here"},
	}
	for _, c := range cases {
		got, _ := redactBytes([]byte(c.in), nil, true)
		if string(got) != c.want {
			t.Errorf("redact(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
	if _, n := redactBytes([]byte("plain"), nil, true); n != 0 {
		t.Errorf("clean text counted %d redactions", n)
	}
}

// A credential printed as a header — `curl -v`, a proxy log, a `curl -H`
// command line, a JSON dump of request headers — is masked too. A line that
// merely talks about such a header, without a value behind it, is not touched.
func TestRedactCredentialHeaders(t *testing.T) {
	cases := []struct {
		in, want string
		n        int
	}{
		{"> Authorization: Bearer abc.def.ghi", "> Authorization: Bearer [REDACTED]", 1},
		{"authorization: basic dXNlcjpwYXNz", "authorization: basic [REDACTED]", 1},
		{"Proxy-Authorization: Basic Zm9vOmJhcg==", "Proxy-Authorization: Basic [REDACTED]", 1},
		{"curl -H 'Authorization: Bearer abc123' https://192.0.2.5/x", "curl -H 'Authorization: Bearer [REDACTED]' https://192.0.2.5/x", 1},
		{`{"Authorization": "Bearer abc123", "accept": "*/*"}`, `{"Authorization": "Bearer [REDACTED]", "accept": "*/*"}`, 1},
		{"Authorization: EXAMPLE-SCHEME Credential=example/today, Signature=0123abcd", "Authorization: [REDACTED]", 1},
		{"X-Api-Key: k-abcdef", "X-Api-Key: [REDACTED]", 1},
		{`-H "X-Auth-Token: tokabc" -H "Accept: text/plain"`, `-H "X-Auth-Token: [REDACTED]" -H "Accept: text/plain"`, 1},
		{"PRIVATE-TOKEN: abcdef", "PRIVATE-TOKEN: [REDACTED]", 1},
		{"authorization failed for user ops", "authorization failed for user ops", 0},
		{"Accept: text/plain", "Accept: text/plain", 0},
		{"the x-api-key header was missing", "the x-api-key header was missing", 0},
	}
	for _, c := range cases {
		got, n := redactBytes([]byte(c.in), nil, true)
		if string(got) != c.want || n != c.n {
			t.Errorf("redact(%q)\n got %q (%d masked)\nwant %q (%d masked)", c.in, got, n, c.want, c.n)
		}
	}
	in := "Authorization: Bearer abc123\nnext line stays\n"
	want := "Authorization: Bearer [REDACTED]\nnext line stays\n"
	got, n := redactBytes([]byte(in), nil, true)
	if string(got) != want || n != 1 {
		t.Errorf("redact(%q)\n got %q (%d masked)\nwant %q (1 masked)", in, got, n, want)
	}
}

func TestStdinSecretsDerivation(t *testing.T) {
	got := stdinSecrets([]byte("DB_PASS=Tr0ub4dor&3\nuser: admin\nyes\n"))
	has := func(s string) bool {
		for _, g := range got {
			if g == s {
				return true
			}
		}
		return false
	}
	if !has("Tr0ub4dor&3") || !has("DB_PASS=Tr0ub4dor&3") {
		t.Errorf("value and line should both be masked: %q", got)
	}
	if has("yes") || has("admin") {
		t.Errorf("short tokens must not be masked (they are not secrets): %q", got)
	}
}

// A command that echoes its own stdin (`bash -s` runs the payload as a
// script and prints "<secret>: command not found") must leave a masked
// record, and must not paint the secret into the PTY.
func TestStdinEchoIsMaskedInRecordAndPTY(t *testing.T) {
	c, sess := newTestController(t)
	const secret = "hunter2-SUPER-SECRET-TOKEN"
	srv, cli := net.Pipe()
	t.Cleanup(func() { srv.Close(); cli.Close() })
	res := &cmdResult{done: make(chan protocol.Response, 1)}
	dec := protocol.NewDecoder(cli)
	go func() {
		for {
			var r protocol.Response
			if err := dec.Decode(&r); err != nil {
				return
			}
			if r.Op == protocol.OpDone {
				res.done <- r
			}
		}
	}()
	if err := sess.ExecWith(1, "VAR=1 bash -s", ExecOptions{Stdin: []byte(secret + "\n"), Quiet: true}); err != nil {
		t.Fatal(err)
	}
	c.ExecCommandRedacted(sess, 1, "VAR=1 bash -s", protocol.NewEncoder(srv), false, 10*time.Second,
		RedactOptions{Secrets: stdinSecrets([]byte(secret + "\n"))})
	done := waitDone(t, res, 8*time.Second)
	if done.Redactions == 0 {
		t.Fatalf("expected the echoed secret to be counted as masked, got 0 (done=%+v)", done)
	}
	for _, stream := range []string{"stdout", "stderr"} {
		b, _ := os.ReadFile(filepath.Join(sess.Dir, "cmd.1", stream))
		if strings.Contains(string(b), secret) {
			t.Errorf("secret survived in cmd.1/%s: %q", stream, b)
		}
	}
	if strings.Contains(strings.Join(sess.Peek(200), "\n"), secret) {
		t.Errorf("secret reached the PTY buffer")
	}
}

// streamMask runs the masker over data with the given window and returns
// what it emitted, joined, with the count.
func streamMask(t *testing.T, data []byte, secrets []string, credentials bool, window int) ([]byte, int) {
	t.Helper()
	m := newMasker(secrets, credentials)
	if window > 0 {
		if window < 2*m.longest {
			t.Fatalf("window %d is below twice the longest secret (%d)", window, m.longest)
		}
		m.window = window
	}
	var out []byte
	err := m.run(bytes.NewReader(data), func(orig, masked []byte, changed bool) error {
		if changed == bytes.Equal(orig, masked) {
			t.Errorf("changed=%v for a block that reads %q -> %q", changed, orig, masked)
		}
		out = append(out, masked...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out, m.n
}

// Masking a record as a stream must give what masking it whole gives: the
// block boundaries are an implementation detail, and a secret or a pattern
// that falls on one must be masked like any other. The window is set to its
// smallest legal size so that nearly every secret meets a boundary.
func TestMaskerEqualsWholeBufferMasking(t *testing.T) {
	t.Parallel()
	const line = "key-0123456789-line-secret"
	payload := "first-line-of-payload\n" + line + "\nlast-line-of-payload"
	secrets := stdinSecrets([]byte(payload))

	// Deterministic text: short lines, some carrying a secret, the whole
	// payload, or a credential pattern, at every phase of the block size.
	var doc bytes.Buffer
	for i := 0; i < 4000; i++ {
		switch {
		case i%7 == 0:
			fmt.Fprintf(&doc, "%*sgot %s here\n", i%13, "", line)
		case i%11 == 0:
			fmt.Fprintf(&doc, "begin\n%s\nend %d\n", payload, i)
		case i%5 == 0:
			fmt.Fprintf(&doc, "%*scurl https://ops:pw-%d@infra.example/x?token=tk%d --password pw%d\n", i%17, "", i, i, i)
		case i%13 == 0:
			fmt.Fprintf(&doc, "%*s> Authorization: Bearer hdr%d.part%d\n< X-Api-Key: key%d\n", i%23, "", i, i, i)
		case i%17 == 0:
			fmt.Fprintf(&doc, "%*skey follows\n%s\n%s%s\n", i%29, "", keyMarker("BEGIN", "EC "), keyBody(3), keyMarker("END", "EC "))
		default:
			fmt.Fprintf(&doc, "%*sline %d of ordinary output\n", i%19, "", i)
		}
	}
	data := doc.Bytes()

	for _, credentials := range []bool{false, true} {
		want, wantN := redactBytes(append([]byte(nil), data...), secrets, credentials)
		if wantN == 0 {
			t.Fatal("the fixture masks nothing")
		}
		for _, window := range []int{2 * len(payload), 2*len(payload) + 1, 2*len(payload) + 37, 4096, 0} {
			got, n := streamMask(t, data, secrets, credentials, window)
			if !bytes.Equal(got, want) || n != wantN {
				t.Errorf("credentials=%v window=%d: stream masked %d and differs from whole-buffer masking (%d); first difference at byte %d",
					credentials, window, n, wantN, firstDiff(got, want))
			}
			for _, s := range secrets {
				if bytes.Contains(got, []byte(s)) {
					t.Errorf("credentials=%v window=%d: %q survived", credentials, window, s)
				}
			}
		}
	}
}

func firstDiff(a, b []byte) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// repeatReader yields the same unit over and over, up to total bytes, without
// ever holding more than the unit.
type repeatReader struct {
	unit  []byte
	total int64
	read  int64
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.read >= r.total {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) && r.read < r.total {
		c := copy(p[n:], r.unit[int(r.read%int64(len(r.unit))):])
		if rem := r.total - r.read; int64(c) > rem {
			c = int(rem)
		}
		n += c
		r.read += int64(c)
	}
	return n, nil
}

// A record of any size is masked holding two windows at most. The stream
// here is 96 MiB and is never in memory: the reader generates it and the
// sink only counts. The unit's length is prime, so the secret meets every
// position of a block boundary.
func TestMaskerHoldsABoundedAmount(t *testing.T) {
	const secret = "a-secret-that-must-not-survive"
	unit := []byte(strings.Repeat("x", 4093-len(secret)-1) + secret + "\n")
	const total = 96 << 20
	want := total / len(unit) // whole units, each with one secret

	m := newMasker([]string{secret}, false)
	var emitted int64
	tail := []byte{} // the end of the previous block, to catch a secret across two
	err := m.run(&repeatReader{unit: unit, total: int64(want * len(unit))}, func(_, masked []byte, _ bool) error {
		emitted += int64(len(masked))
		if bytes.Contains(append(tail, masked...), []byte(secret)) {
			t.Fatal("the secret survived, whole or across two blocks")
		}
		tail = append(tail[:0], masked[max(0, len(masked)-len(secret)):]...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.n != want {
		t.Errorf("masked %d occurrences, the stream has %d", m.n, want)
	}
	if wantLen := int64(want) * int64(len(unit)-len(secret)+len(redactedMark)); emitted != wantLen {
		t.Errorf("emitted %d bytes, want %d", emitted, wantLen)
	}
	if limit := 2 * maskWindow; m.peak > limit {
		t.Errorf("the masker held %d bytes at once, over its bound of %d", m.peak, limit)
	}
}

// A line with no newline in it for megabytes (a binary dump, a progress bar)
// is still masked in bounded memory, and a secret in it is still found
// wherever a block ends.
func TestMaskerCutsALineLongerThanItsWindow(t *testing.T) {
	const secret = "long-line-secret-value"
	var doc bytes.Buffer
	n := 0
	for doc.Len() < 3<<20 {
		doc.WriteString(strings.Repeat("z", 997))
		doc.WriteString(secret)
		n++
	}
	got, masked := streamMask(t, doc.Bytes(), []string{secret}, false, 0)
	if masked != n || bytes.Contains(got, []byte(secret)) {
		t.Errorf("masked %d of %d occurrences in a single long line", masked, n)
	}
}

// Credential patterns are matched within a line. That is the stated limit,
// and it is what keeps `--password` at the end of one line from eating the
// first word of the next.
func TestCredentialPatternsStayWithinALine(t *testing.T) {
	in := "run with --password\nnext-line-is-not-a-password\ntoken=abc123 and\npassword=second\n"
	want := "run with --password\nnext-line-is-not-a-password\ntoken=[REDACTED] and\npassword=[REDACTED]\n"
	got, n := redactBytes([]byte(in), nil, true)
	if string(got) != want || n != 2 {
		t.Errorf("got %q (%d masked)\nwant %q (2 masked)", got, n, want)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

// Masking rewrites the record in place. A background job that still holds
// the record open (in append mode, as the wrapper opens it) must find the
// same file afterwards, and what it writes then must follow the masked text:
// not overwrite it, and not leave a hole where the longer or shorter
// original ended.
func TestRedactFileKeepsTheInodeAndLaterWrites(t *testing.T) {
	for name, secret := range map[string]string{
		"mask longer than the secret":  "sh0rt1",                                   // 6 bytes -> 10
		"mask shorter than the secret": "a-rather-long-secret-value-0123456789abc", // 40 bytes -> 10
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "stdout")
			job, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer job.Close()
			fmt.Fprintf(job, "before\nvalue=%s end\nafter\n", secret)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}

			n, err := redactFile(path, []string{secret}, false)
			if err != nil || n != 1 {
				t.Fatalf("redactFile = %d, %v", n, err)
			}
			after, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(before, after) {
				t.Fatal("masking replaced the file: a job holding the old one now writes where nobody reads")
			}
			if got := dirNames(t, dir); len(got) != 1 {
				t.Errorf("masking left files behind: %v", got)
			}

			fmt.Fprint(job, "written by the job after masking\n")
			got, _ := os.ReadFile(path)
			want := "before\nvalue=" + redactedMark + " end\nafter\nwritten by the job after masking\n"
			if string(got) != want {
				t.Errorf("record after a later write:\n got %q\nwant %q", got, want)
			}
		})
	}
}

// A record with nothing to mask is not written to at all.
func TestRedactFileLeavesACleanRecordUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stdout")
	if err := os.WriteFile(path, []byte("nothing secret here\n"), 0o400); err != nil { // read-only: any write fails
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	n, err := redactFile(path, []string{"a-secret-not-in-the-file"}, true)
	if err != nil || n != 0 {
		t.Fatalf("redactFile = %d, %v", n, err)
	}
	st, _ := os.Stat(path)
	if !st.ModTime().Equal(old) {
		t.Errorf("a record with nothing to mask was rewritten (mtime moved)")
	}
	if got := dirNames(t, dir); len(got) != 1 {
		t.Errorf("masking left files behind: %v", got)
	}
	if n, err := redactFile(filepath.Join(dir, "stderr"), []string{"anything"}, true); n != 0 || err != nil {
		t.Errorf("a stream the command never wrote: %d, %v", n, err)
	}
}

// A multi-megabyte record on disk: masked through the same path the daemon
// uses, with secrets before, at and after every block boundary, and with the
// unchanged head of the record left as it was.
func TestRedactFileMasksALargeRecord(t *testing.T) {
	const secret = "disk-record-secret-value"
	dir := t.TempDir()
	path := filepath.Join(dir, "stdout")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	head := strings.Repeat("an ordinary line of output\n", 40000) // about 1 MiB with nothing to mask
	f.WriteString(head)
	want := 0
	for i := 0; i < 9000; i++ {
		fmt.Fprintf(f, "%s row %d %s\n", strings.Repeat("y", i%1021), i, secret)
		want++
	}
	f.Close()
	sizeBefore := func() int64 { st, _ := os.Stat(path); return st.Size() }()

	n, err := redactFile(path, []string{secret}, false)
	if err != nil || n != want {
		t.Fatalf("redactFile = %d, %v; want %d", n, err, want)
	}
	got, _ := os.ReadFile(path)
	if bytes.Contains(got, []byte(secret)) {
		t.Error("the secret survived in the record")
	}
	if !bytes.HasPrefix(got, []byte(head)) {
		t.Error("the unchanged head of the record was altered")
	}
	if wantSize := sizeBefore - int64(want*(len(secret)-len(redactedMark))); int64(len(got)) != wantSize {
		t.Errorf("record is %d bytes after masking, want %d", len(got), wantSize)
	}
}

// What a background job appended while the record was being masked is kept,
// behind the masked text.
func TestRewriteFromKeepsBytesAppendedDuringMasking(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stdout")
	const original = "head\nsecret-here\ntail\n"
	const late = "appended-while-masking\n"
	if err := os.WriteFile(path, []byte(original+late), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	spool, err := os.CreateTemp(dir, "masking-*")
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	spool.WriteString(redactedMark + "\ntail\n")

	if err := rewriteFrom(f, int64(len("head\n")), int64(len(original)), spool); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if want := "head\n" + redactedMark + "\ntail\n" + late; string(got) != want {
		t.Errorf("record:\n got %q\nwant %q", got, want)
	}
}

// A line longer than the masker's window is cut, and a credential pattern
// that holds a blank ("password": "…", --password VALUE) must not be cut
// at that blank: the key would end one block and the value open the next,
// and neither block would match. The lines here are just over the two
// windows the masker holds, minified JSON and a command line, whose only
// blanks are inside the credential, placed at every distance from the end
// of the first buffer.
func TestMaskerNeverCutsACredentialAtItsBlank(t *testing.T) {
	t.Parallel()
	const value = "pw_value_0123456789_x"
	shapes := map[string]struct{ head, cred, tail string }{
		"json":        {`{"data":"`, `","password": "` + value + `","more":"`, `"}`},
		"json spaced": {`{"data":"`, `","api_key"  :  "` + value + `","more":"`, `"}`},
		"flag":        {"run-", " --password " + value + " ", "-end"},
	}
	for name, sh := range shapes {
		blank := strings.IndexByte(sh.cred, ' ')
		for _, at := range []int{2*maskWindow - 1, 2*maskWindow - 3, 2*maskWindow - len(value), 2*maskWindow - 4096, 2*maskWindow - maskWindow/2 - 1, maskWindow + 7} {
			// One subtest per case, in parallel: each masks a line of about
			// two windows twice, which under -race is the slowest work of
			// the package.
			t.Run(fmt.Sprintf("%s/%d", name, at), func(t *testing.T) {
				t.Parallel()
				maskerCaseAtBlank(t, name, sh.head, sh.cred, sh.tail, value, blank, at)
			})
		}
	}
}

// maskerCaseAtBlank masks one line of TestMaskerNeverCutsACredentialAtItsBlank:
// the credential's blank at byte at, the file masker against the whole-buffer one.
func maskerCaseAtBlank(t *testing.T, name, head, cred, tail, value string, blank, at int) {
	t.Helper()
	pad := at - len(head) - blank
	line := head + strings.Repeat("x", pad) + cred + strings.Repeat("y", 2*maskWindow+4096-pad) + tail + "\n"
	path := filepath.Join(t.TempDir(), "stdout")
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := redactFile(path, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, wantN := redactBytes([]byte(line), nil, true)
	if bytes.Contains(got, []byte(value)) || n != 1 || !bytes.Equal(got, want) || wantN != 1 {
		t.Errorf("%s, blank at byte %d of a %d-byte line: masked %d (whole line: %d); value survived: %v", name, at, len(line), n, wantN, bytes.Contains(got, []byte(value)))
	}
}
