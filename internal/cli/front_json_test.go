package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// With --json, stdout is exactly one JSON document: the sessions the front
// door opened (and a one-shot's closing line) are said on stderr, never
// before or after the document. Text mode keeps them on stdout.
func TestFrontDoorJSONIsOneDocument(t *testing.T) {
	f := fleetOne(t)
	h := f.hosts[0]
	savedFn, savedReap := connectOneFn, onceReap
	t.Cleanup(func() { connectOneFn, onceReap = savedFn, savedReap })
	onceReap = func([]string) {}
	connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
		h.d.mu.Lock()
		h.d.Sessions = []protocol.SessionInfo{{SID: h.d.SID, Name: name, Host: h.name, User: "ops", Primary: true, Alive: true}}
		h.d.mu.Unlock()
		bindScriptedDaemons(t)
		return &connectOutcome{Target: target, SID: h.d.SID, Name: name, Sock: h.d.Sock, Status: "started"}, nil
	}
	for _, args := range [][]string{
		{"run", "hv1/web-1", "--read-only", "--json", "true"},
		{"run", "hv1/db-1", "hv1/web-1", "--read-only", "--json", "true"},
		{"run", "hv1/db-1", "hv1/web-1", "--read-only", "--json", "--once", "true"},
		{"ask", "hv1/web-1", "--json", "port tcp/22"},
	} {
		stdout, stderr, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, stdout)
		}
		var v any
		dec := json.NewDecoder(strings.NewReader(stdout))
		if derr := dec.Decode(&v); derr != nil || dec.More() {
			t.Errorf("%v: stdout is not one JSON document (%v):\n%s", args, derr, stdout)
		}
		if want := "HAUNTTY_SID="; strings.Contains(strings.Join(args, " "), "--once") && !strings.Contains(stderr, "# once:") || !strings.Contains(strings.Join(args, " "), "--once") && !strings.Contains(stderr, want) {
			t.Errorf("%v: the session line is lost, stderr:\n%s", args, stderr)
		}
	}
	out, _, err := runCLI(t, "run", "hv1/web-1", "--read-only", "true")
	if err != nil || !strings.Contains(out, "HAUNTTY_SID=") {
		t.Errorf("text mode: %v\n%s", err, out)
	}
}
