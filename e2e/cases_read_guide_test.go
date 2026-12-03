//go:build e2e

package e2e

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

// maxFrame is the wire's frame limit (protocol.MaxFrameBytes, docs/protocol.md):
// a decoder refuses a longer line.
const maxFrame = 32 << 20

// rawRead sends one `read` request to a node's daemon over the forwarded
// socket, the way a client that knows nothing of next_offset would, and
// returns the frame as it came and what it carries.
func (c *C) rawRead(node, sid string, seq, offset int) (frameLen int, lines []string, nextOffset int, hasNext bool) {
	conn, err := net.DialTimeout("unix", "/tmp/hauntty-"+c.sid[node]+".sock", 10*time.Second)
	if err != nil {
		c.Fatalf("dial the daemon of %s: %v", node, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(defaultTimeout))
	req := fmt.Sprintf(`{"op":"read","sid":%q,"seq":%d,"stream":"stdout","offset":%d}`+"\n", sid, seq, offset)
	if _, err := conn.Write([]byte(req)); err != nil {
		c.Fatalf("write the read request: %v", err)
	}
	frame, err := bufio.NewReaderSize(conn, 1<<20).ReadBytes('\n')
	if err != nil {
		c.Fatalf("read the response to a read of seq %d from offset %d: %v after %d bytes (a frame over the limit is a dropped connection for a real client)", seq, offset, err, len(frame))
	}
	var resp struct {
		Op         string   `json:"op"`
		Error      string   `json:"error"`
		Lines      []string `json:"lines"`
		NextOffset *int     `json:"next_offset"`
	}
	if err := json.Unmarshal(frame, &resp); err != nil {
		c.Fatalf("the response is not JSON: %v", err)
	}
	if resp.Op != "data" {
		c.Fatalf("read answered %q: %s", resp.Op, resp.Error)
	}
	if resp.NextOffset != nil {
		nextOffset, hasNext = *resp.NextOffset, true
	}
	return len(frame), resp.Lines, nextOffset, hasNext
}

// read/long-stream-in-parts: a command's output can be longer than one
// frame of the wire protocol (32 MiB). A daemon used to answer a read of it
// with one frame over that limit, which a client sees as a dropped
// connection. It now answers in parts: each response fits in a frame and
// carries next_offset, the line the next read continues from, until the
// stream ends. `hauntty read` follows that and returns the whole range; the
// bytes are the record's, checked against the file on the node.
func caseReadLongStream(c *C) {
	n := c.first()
	const s = "long-read"
	sid := c.scratchSession(s)

	// 440,000 lines of 100 bytes: 44 MB of output, 45 MB as JSON strings.
	const total = 440000
	e := c.done(c.execJSON("-s", s, "--meta-only", "-t", "120",
		fmt.Sprintf(`pad=$(printf '%%092d' 0); seq -f "%%07g $pad" 0 %d`, total-1)), 0)
	if !c.eq("stdout_lines", e.StdoutLines, total) {
		return
	}
	line := func(i int) string { return fmt.Sprintf("%07d %092d", i, 0) }
	record := fmt.Sprintf("$HOME/.hauntty/%s/cmd.%d/stdout", sid, e.Seq)
	onNode := strings.Fields(c.ok(c.ssh(n, "sha256sum "+record+" && wc -c < "+record)).Out)
	if len(onNode) != 3 {
		c.Fatalf("sha256sum and wc on the node printed %q", onNode)
	}
	c.eq("bytes in the record on the node", onNode[2], fmt.Sprint(total*101))

	// The wire, one request at a time.
	frameLen, lines, next, hasNext := c.rawRead(n, sid, e.Seq, 0)
	c.truef(frameLen <= maxFrame, "the first response is a %d-byte frame, over the %d a client's decoder accepts", frameLen, maxFrame)
	c.truef(frameLen > maxFrame/2, "the first response is only %d bytes: the cap is far below a frame", frameLen)
	if !c.truef(hasNext && next == len(lines) && next > 0 && next < total,
		"the first response carries %d lines and next_offset=%d (present: %v); want next_offset = the number of lines sent, short of %d", len(lines), next, hasNext, total) {
		return
	}
	c.eq("first line of the first part", lines[0], line(0))
	c.eq("last line of the first part", lines[len(lines)-1], line(next-1))
	got := len(lines)
	for parts := 1; hasNext; parts++ {
		if parts > 8 {
			c.Fatalf("still more after %d parts", parts)
		}
		offset := next
		frameLen, lines, next, hasNext = c.rawRead(n, sid, e.Seq, offset)
		c.truef(frameLen <= maxFrame, "a later response is a %d-byte frame", frameLen)
		if len(lines) == 0 || lines[0] != line(offset) {
			c.Fatalf("the part read from offset %d starts with %q, want %q", offset, strings.Join(lines[:min(1, len(lines))], ""), line(offset))
		}
		if hasNext && next != offset+len(lines) {
			c.Fatalf("next_offset=%d after %d lines from offset %d", next, len(lines), offset)
		}
		got += len(lines)
	}
	c.eq("lines over all the parts", got, total)

	// The client: `read` with no limit returns every line, and they are the
	// record's bytes.
	r := c.ok(c.h("read", "-s", s, "--seq", fmt.Sprint(e.Seq), "--stream", "stdout"))
	_, body, found := strings.Cut(r.Out, "---\n")
	if !c.truef(found, "read printed no --- separator") {
		return
	}
	sum := sha256.Sum256([]byte(body))
	c.eq("bytes `hauntty read` printed", len(body), total*101)
	c.eq("sha256 of what `hauntty read` printed, against the record on the node", hex.EncodeToString(sum[:]), onNode[0])
	c.eq("stderr of the read", r.Err, "")

	// A window that straddles the place the daemon split the stream.
	first := next
	if first == 0 { // the last part set none: recompute where the first split was
		_, _, first, _ = c.rawRead(n, sid, e.Seq, 0)
	}
	w := readBody(c.ok(c.h("read", "-s", s, "--seq", fmt.Sprint(e.Seq), "--stream", "stdout", "--offset", fmt.Sprint(first-2), "--limit", "4")))
	c.eq("a 4-line window across the split", w, []string{line(first - 2), line(first - 1), line(first), line(first + 1)})

	// The record is 44 MB on the node's disk; the next cases do not need it.
	c.cleanups = append(c.cleanups, func() { c.ssh(n, "rm -f "+record) })
}

// guide/local-addendum: a site can add its own rules to the guide an agent
// reads without building a binary: `hauntty guide` appends
// ~/.hauntty/guide.local.md, under a heading that names the file. The file
// is instructions to an agent, so it is taken only as a regular file of the
// calling account that nobody else can write, of at most 16 KiB; anything
// else is left out, with the reason on stderr and the guide unchanged.
func caseGuideAddendum(c *C) {
	path := clientHome + "/.hauntty/guide.local.md"
	if _, err := os.Lstat(path); err == nil {
		c.Fatalf("%s already exists in the client container", path)
	}
	forms := map[string][]string{"brief": {"guide"}, "contract": {"guide", "--contract"}, "full": {"guide", "--full"}}
	plain := map[string]string{}
	for name, args := range forms {
		r := c.ok(c.h(args...))
		c.eq(name+": stderr with no addendum", r.Err, "")
		// (The contract and the full guide describe the addendum, heading
		// included, so its absence is not looked for by text: what an
		// addendum adds is compared against this output below.)
		c.truef(len(r.Out) > 1000 && !strings.Contains(r.Out, "From "+path), "%s guide without an addendum: %d bytes", name, len(r.Out))
		plain[name] = r.Out
	}

	const rules = "## Rules of this site\n\n- Report a problem with a host to ops@infra.example, not to its owner.\n- node03 is off limits on Fridays (marker e2e-7c1d).\n"
	c.writeClientFile(path, []byte(rules), 0o600)
	for name, args := range forms {
		r := c.ok(c.h(args...))
		c.eq(name+": stderr with an accepted addendum", r.Err, "")
		rest, ok := strings.CutPrefix(r.Out, plain[name])
		if !c.truef(ok, "%s: the guide itself changed when an addendum was added", name) {
			continue
		}
		c.contains(name+": heading", rest, "# Site-local addendum (not part of hauntty)")
		c.contains(name+": where it came from", rest, "From "+path+" on this machine")
		c.truef(strings.HasSuffix(rest, rules), "%s: the addendum is not the end of the output, as written: …%q", name, rest[max(0, len(rest)-80):])
	}

	// Each way of not being the operator's own, private, small, regular file.
	refused := func(what, reason string) {
		for name, args := range forms {
			r := c.ok(c.h(args...))
			c.eq(what+", "+name+": stdout is the guide without the addendum", r.Out, plain[name])
			c.contains(what+", "+name+": stderr names the file", r.Err, "hauntty guide: ignoring "+path+":")
			c.contains(what+", "+name+": stderr says why", r.Err, reason)
		}
	}
	if err := os.Chmod(path, 0o664); err != nil {
		c.Fatalf("chmod: %v", err)
	}
	refused("group-writable", "writable by group or others (mode 0664)")
	if err := os.Chmod(path, 0o606); err != nil {
		c.Fatalf("chmod: %v", err)
	}
	refused("world-writable", "writable by group or others (mode 0606)")

	elsewhere := clientHome + "/elsewhere.md"
	c.writeClientFile(elsewhere, []byte(rules), 0o600)
	if err := os.Remove(path); err != nil {
		c.Fatalf("remove: %v", err)
	}
	if err := os.Symlink(elsewhere, path); err != nil {
		c.Fatalf("symlink: %v", err)
	}
	refused("a symlink to a file that would be accepted", "symbolic link")

	c.writeClientFile(path, []byte(strings.Repeat("x", 16<<10)+"\n"), 0o600)
	refused("one byte over 16 KiB", "the limit is 16384")

	// Exactly the limit is accepted; gone again, the guide is what it was.
	atLimit := strings.Repeat("y", 16<<10-1) + "\n"
	c.writeClientFile(path, []byte(atLimit), 0o600)
	r := c.ok(c.h("guide"))
	c.truef(strings.HasSuffix(r.Out, atLimit) && r.Err == "", "an addendum of exactly 16 KiB was not appended (stderr %q)", r.Err)
	if err := os.Remove(path); err != nil {
		c.Fatalf("remove: %v", err)
	}
	r = c.ok(c.h("guide"))
	c.eq("the brief guide after the file is removed", r.Out, plain["brief"])
	c.eq("stderr after the file is removed", r.Err, "")
}
