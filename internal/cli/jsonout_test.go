package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// ---------------------------------------------------------------- compact JSON

func TestWriteJSONCompactAndPretty(t *testing.T) {
	v := map[string]any{"hint": "a && <b>", "n": 1}
	var compact, pretty bytes.Buffer
	if err := writeJSON(&compact, v, false); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(&pretty, v, true); err != nil {
		t.Fatal(err)
	}
	if got := compact.String(); got != `{"hint":"a && <b>","n":1}`+"\n" {
		t.Errorf("compact = %q", got)
	}
	if strings.Count(compact.String(), "\n") != 1 {
		t.Errorf("compact output must be one line: %q", compact.String())
	}
	if !strings.Contains(pretty.String(), "\n  \"hint\"") {
		t.Errorf("pretty output not indented: %q", pretty.String())
	}
}

func TestPrettyJSONEnvOverride(t *testing.T) {
	// `go test` stdout is not a terminal, so the default is compact.
	t.Setenv("HAUNTTY_JSON_PRETTY", "")
	if prettyJSON() && !isTTY(os.Stdout) {
		t.Error("non-TTY stdout must default to compact")
	}
	t.Setenv("HAUNTTY_JSON_PRETTY", "1")
	if !prettyJSON() {
		t.Error("HAUNTTY_JSON_PRETTY=1 must force pretty")
	}
	t.Setenv("HAUNTTY_JSON_PRETTY", "0")
	if prettyJSON() {
		t.Error("HAUNTTY_JSON_PRETTY=0 must force compact")
	}
}

// ---------------------------------------------------------------------- --lean

func leanMap(t *testing.T, v any) (map[string]any, string) {
	t.Helper()
	raw, err := leanJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("lean output is not JSON: %v: %s", err, raw)
	}
	return m, string(raw)
}

func TestLeanDropsRedundantAndEmptyFields(t *testing.T) {
	rc := 0
	full := execResult{SID: "aaaa1111", SessionName: "x-node02", ResolvedVia: "name", Seq: 4, State: "done",
		RC: &rc, StdoutLines: 0, StderrLines: 0, CWD: "/home/u", ElapsedS: 0.1, DurationMS: 123}
	m, raw := leanMap(t, full)
	for _, gone := range []string{"sid", "resolved_via", "elapsed_s", "stderr_lines"} {
		if _, ok := m[gone]; ok {
			t.Errorf("--lean kept %q: %s", gone, raw)
		}
	}
	for _, kept := range []string{"rc", "state", "seq", "stdout_lines", "session_name", "duration_ms", "cwd"} {
		if _, ok := m[kept]; !ok {
			t.Errorf("--lean dropped %q: %s", kept, raw)
		}
	}
	if m["rc"] != float64(0) {
		t.Errorf("rc 0 must survive as 0, got %v", m["rc"])
	}
	// Key order is preserved.
	if !strings.HasPrefix(raw, `{"session_name":"x-node02","seq":4,"state":"done","rc":0`) {
		t.Errorf("lean reordered keys: %s", raw)
	}

	// --lean output is strictly smaller than the full compact form.
	fb, _ := marshalNoEscape(full)
	if len(raw) >= len(fb) {
		t.Errorf("lean (%d B) not smaller than full (%d B)", len(raw), len(fb))
	}
}

func TestLeanKeepsSafetyRelevantFields(t *testing.T) {
	// resolved_via "host" means the command ran in a host's PRIMARY.
	m, raw := leanMap(t, execResult{SID: "aaaa1111", SessionName: "x", ResolvedVia: "host", State: "done", Seq: 1})
	if m["resolved_via"] != "host" {
		t.Errorf("resolved_via=host must survive --lean: %s", raw)
	}
	// No name: the sid is the only address, so it stays.
	m, raw = leanMap(t, execResult{SID: "aaaa1111", State: "started", Seq: 2})
	if m["sid"] != "aaaa1111" {
		t.Errorf("sid without session_name must survive: %s", raw)
	}
	// Error fields stay even when empty-ish; errors are never dropped.
	m, raw = leanMap(t, execResult{SessionName: "x", State: "detached", Seq: 3, ErrorCode: "transport_lost", Error: "gone", Hint: "hauntty wait"})
	for _, k := range []string{"error_code", "error", "hint"} {
		if _, ok := m[k]; !ok {
			t.Errorf("--lean dropped %q: %s", k, raw)
		}
	}
}

func TestLeanEnv(t *testing.T) {
	t.Setenv("HAUNTTY_LEAN", "1")
	if !leanEnabled(false) {
		t.Error("HAUNTTY_LEAN=1 must enable lean")
	}
	t.Setenv("HAUNTTY_LEAN", "")
	if leanEnabled(false) || !leanEnabled(true) {
		t.Error("lean must follow the flag when the env is unset")
	}
}
