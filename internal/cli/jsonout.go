package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Every --json printer goes through printJSON, so one rule decides the shape:
// compact (one json.Marshal line) when stdout is NOT a terminal — a pipe, a
// file, an agent's tool capture — and indented when a human is looking at a
// TTY. The field set is identical either way; only whitespace changes. An
// indented `exec --json` of `echo hi` was ~260 bytes, re-read by an agent on
// every later turn, of which a third was indentation.
//
// HAUNTTY_JSON_PRETTY=1 forces indented output, =0 forces compact.

// prettyJSON reports whether --json output should be indented.
func prettyJSON() bool {
	switch strings.TrimSpace(os.Getenv("HAUNTTY_JSON_PRETTY")) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return isTTY(os.Stdout)
}

// writeJSON encodes v to w on one line, or indented when pretty. No HTML
// escaping: hints carry <placeholders> and commands carry && —
// "<new>" is unreadable for a human and pointless for a parser.
func writeJSON(w io.Writer, v any, pretty bool) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if pretty {
		enc.SetIndent("", "  ")
	}
	return enc.Encode(v)
}

// printJSON is the one --json printer every command uses. The envelope says
// which caller profile shaped the defaults of this run (profile.go) — except
// in the script profile, whose output is what it always was.
func printJSON(v any) { printJSONProfile(v, false) }

// printJSONProfile is printJSON; always puts "profile" in the envelope in
// every profile.
func printJSONProfile(v any, always bool) {
	var b bytes.Buffer
	if err := writeJSON(&b, v, false); err != nil {
		fmt.Fprintf(os.Stderr, "encode result: %v\n", err)
		return
	}
	raw := withProfileJSON(b.Bytes(), always)
	if prettyJSON() {
		var pretty bytes.Buffer
		if json.Indent(&pretty, bytes.TrimRight(raw, "\n"), "", "  ") == nil {
			raw = append(pretty.Bytes(), '\n')
		}
	}
	_, _ = os.Stdout.Write(raw) // a stdout that cannot be written has nowhere to say so
}

// marshalNoEscape is json.Marshal without HTML escaping.
func marshalNoEscape(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := writeJSON(&b, v, false); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// leanEnabled reports whether --lean (or HAUNTTY_LEAN=1) is in effect.
func leanEnabled(flag bool) bool {
	if flag {
		return true
	}
	switch strings.TrimSpace(os.Getenv("HAUNTTY_LEAN")) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// leanKeep are the fields --lean never drops, even at their zero value: the
// verdict (rc, state, seq, stdout_lines) and anything that explains a failure.
// A missing "rc": 0 would read as "no rc", and a missing error_code as success.
var leanKeep = map[string]bool{
	"rc": true, "state": true, "seq": true, "stdout_lines": true,
	"error": true, "error_code": true, "hint": true,
	"target": true, "via": true,
}

// leanJSON re-encodes one JSON object without the fields an agent pays for on
// every later turn and never needs (the --lean contract, docs/protocol.md):
//
//   - elapsed_s, always (duration_ms carries the same wall time, exactly);
//   - sid, when session_name is present (either one addresses the session);
//   - resolved_via, unless it is "host" — that value is safety-relevant: it
//     means the command landed in a host's PRIMARY, possibly another agent's;
//   - every zero/empty value: 0, "", false, null, [], {}.
//
// Fields in leanKeep survive at any value. Key order is preserved.
func leanJSON(v any) (json.RawMessage, error) {
	raw, err := marshalNoEscape(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return raw, nil // not an object: nothing to lean
	}
	type kv struct {
		k string
		v json.RawMessage
	}
	var fields []kv
	hasName := false
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := kt.(string)
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		if key == "session_name" && !jsonEmpty(val) {
			hasName = true
		}
		fields = append(fields, kv{key, val})
	}

	var out bytes.Buffer
	out.WriteByte('{')
	first := true
	for _, f := range fields {
		switch {
		case f.k == "elapsed_s":
			continue
		case f.k == "sid" && hasName:
			continue
		case f.k == "resolved_via" && string(f.v) != `"host"`:
			continue
		case !leanKeep[f.k] && jsonEmpty(f.v):
			continue
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		kb, _ := marshalNoEscape(f.k)
		out.Write(kb)
		out.WriteByte(':')
		out.Write(f.v)
	}
	out.WriteByte('}')
	return json.RawMessage(out.Bytes()), nil
}

// jsonEmpty reports whether a raw JSON value is a zero value.
func jsonEmpty(v json.RawMessage) bool {
	s := strings.TrimSpace(string(v))
	switch s {
	case "", "null", `""`, "false", "[]", "{}":
		return true
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f == 0 {
		return true
	}
	return false
}

// printResultJSON prints one result object, leaned when asked.
func printResultJSON(v any, lean bool) {
	if !lean {
		printJSON(v)
		return
	}
	raw, err := leanJSON(v)
	if err != nil {
		printJSON(v)
		return
	}
	printJSON(raw)
}
