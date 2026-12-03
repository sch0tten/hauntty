package cli

import (
	"errors"
	"strings"
	"testing"
)

func TestHostLabelAndPerHostName(t *testing.T) {
	for in, want := range map[string]string{
		"node02":                   "node02",
		"ops@node02":               "node02",
		"ops@node02.infra.example": "node02",
		"root@192.0.2.13":          "192-0-2-13",
		"NODE03.example.com":       "node03",
		"user@weird_host.lan":      "weird-host",
		"ops@remote01.corp.local":  "remote01",
	} {
		if got := hostLabel(in); got != want {
			t.Errorf("hostLabel(%q) = %q, want %q", in, got, want)
		}
	}
	if n, err := perHostName("x", "ops@node02.infra.example"); err != nil || n != "x-node02" {
		t.Errorf("perHostName = %q, %v", n, err)
	}
	if n, err := perHostName("", "node02"); err != nil || n != "" {
		t.Errorf("no --name must leave naming to the daemon: %q, %v", n, err)
	}
	if _, err := perHostName("a-very-long-session-name-prefix", "node02"); err == nil {
		t.Error("an over-long per-host name must be refused before connecting")
	}
	if got := dedupeArgs([]string{"node02", "node03", "node02"}); strings.Join(got, ",") != "node02,node03" {
		t.Errorf("dedupeArgs = %v", got)
	}
}

func TestConnectLine(t *testing.T) {
	got, _ := formatConnectLine(&connectOutcome{Target: "node02", SID: "aaaa1111", Name: "x-node02", Status: "spawned"})
	if got != "HAUNTTY_NAME=x-node02 HAUNTTY_SID=aaaa1111 host=node02 status=spawned" {
		t.Errorf("line = %q", got)
	}
}

// connect node02 u@node02.infra.example --name X mapped both to X-node02
// and bootstrapped both.
func TestMultiConnectRefusesDuplicateNames(t *testing.T) {
	hosts := []string{"node02", "u@node02.infra.example", "node03"}
	names := make([]string, len(hosts))
	for i, h := range hosts {
		names[i], _ = perHostName("x", h)
	}
	err := distinctSessionNames(hosts, names)
	if err == nil || !strings.Contains(err.Error(), "u@node02.infra.example") {
		t.Errorf("duplicate host not refused: %v", err)
	}
	// Two different hosts whose short labels collide under --name.
	hosts = []string{"node02.infra.example", "node02.lab.example"}
	names = []string{"x-node02", "x-node02"}
	if err := distinctSessionNames(hosts, names); err == nil || !strings.Contains(err.Error(), `"x-node02"`) {
		t.Errorf("duplicate names not refused: %v", err)
	}
	if err := distinctSessionNames([]string{"node02", "node03"}, []string{"X-node02", "X-node03"}); err != nil {
		t.Errorf("distinct names refused: %v", err)
	}
	if err := distinctSessionNames([]string{"node02", "node03"}, []string{"", ""}); err != nil {
		t.Errorf("no --name, distinct hosts: %v", err)
	}
}

// Without --name, connect node02 node02 and connect node02
// u@node02.infra.example still bootstrapped one host twice, concurrently.
func TestMultiConnectRefusesDuplicateHostsWithoutName(t *testing.T) {
	for _, hosts := range [][]string{
		{"node02", "node02"},
		{"node02", "u@node02"},
		{"node02", "u@NODE02.infra.example."},
		{"x@192.0.2.5", "192.0.2.5"},
		{"web", "node03", "web.example.com"},
	} {
		err := distinctSessionNames(hosts, make([]string, len(hosts)))
		if err == nil || !strings.Contains(err.Error(), "same host") {
			t.Errorf("%v: not refused (%v)", hosts, err)
		}
	}
	for _, hosts := range [][]string{
		{"node02", "node03"},
		{"node02.infra.example", "node02.lab.example"}, // two FQDNs: different hosts
		{"192.0.2.20", "192.0.2.200"},
		{"ai0", "node02.infra.example"},
	} {
		if err := distinctSessionNames(hosts, make([]string, len(hosts))); err != nil {
			t.Errorf("%v refused: %v", hosts, err)
		}
	}
}

// What connect records is what makes its output a set of refs. The name the
// operator typed is bound as theirs; a name the daemon generated is bound
// as the daemon's choice. The host the daemon reports is not recorded: the
// typed target is the host ref.
func TestConnectBindsTheSessionItHandsBack(t *testing.T) {
	useStateDir(t)
	// `connect ops@node01`: the primary, under the name its daemon chose.
	if name, err := bindConnected("aaaa1111", "ops@node01", "aaaa1111", "spectral-willow", ""); err != nil || name != "spectral-willow" {
		t.Fatalf("name = %q, %v", name, err)
	}
	// `connect ops@node01 --name infra`: the session of that name.
	if name, err := bindConnected("aaaa1111", "ops@node01", "bbbb2222", "infra", "infra"); err != nil || name != "infra" {
		t.Fatalf("name = %q, %v", name, err)
	}
	st, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	d := st.Daemons["aaaa1111"]
	if d == nil || d.Target != "ops@node01" ||
		d.Names["spectral-willow"] != namedByDaemon || d.Names["infra"] != namedByOperator || !containsString(d.SIDs, "bbbb2222") {
		t.Errorf("record = %+v", d)
	}
}

// A daemon names its own primary session. When connect is handed a name
// that this client has bound at another target, it does not pass the name
// on: printed as HAUNTTY_NAME it would be used as a ref, and the ref means
// the other target's session.
func TestConnectDoesNotHandBackANameBoundAtAnotherTarget(t *testing.T) {
	useStateDir(t)
	bindSession(t, sessionBinding{PSID: "aaaa1111", Target: "ops@db01", SID: "aaaa1111", Name: "prod"})
	var name string
	var err error
	stderr := captureStderr(t, func() {
		name, err = bindConnected("cccc3333", "ops@node02", "cccc3333", "prod", "")
	})
	if err != nil || name != "" {
		t.Errorf("name = %q, %v; want none", name, err)
	}
	if !strings.Contains(stderr, `"prod"`) || !strings.Contains(stderr, "ops@db01") {
		t.Errorf("stderr does not say whose name that is: %q", stderr)
	}
	st, _ := loadState()
	if d := st.Daemons["cccc3333"]; d == nil || d.Target != "ops@node02" || d.Names["prod"] != "" {
		t.Errorf("the claiming daemon's entry: %+v", d)
	}
	if m := st.match(nil, "prod"); len(m.Bound) != 1 || m.Bound[0] != "aaaa1111" {
		t.Errorf("prod is bound through %v", m.Bound)
	}
	if m := st.match(nil, "db01"); len(m.Bound) != 1 || m.Bound[0] != "aaaa1111" {
		t.Errorf("db01 is bound through %v", m.Bound)
	}
}

// A host that reports, for its own daemon, the session ID this client
// recorded for another target is refused before anything is forwarded: the
// forward would replace that ID's socket. The same target, another spelling
// of it, and an ID nobody recorded with no live socket of that ID are not
// refused (connect_accept_test.go has the rest of the rule).
func TestConnectRefusesAReportedIDRecordedForAnotherTarget(t *testing.T) {
	useStateDir(t)
	bindSession(t, sessionBinding{PSID: "aaaa1111", Target: "ops@db01", SID: "aaaa1111", Name: "prod"})

	err := acceptReportedSID("ops@node02")("aaaa1111")
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "session_not_bound" {
		t.Fatalf("err = %v, want session_not_bound", err)
	}
	for _, want := range []string{"ops@db01", "ops@node02", "aaaa1111", "nothing was forwarded"} {
		if !strings.Contains(ce.Msg, want) {
			t.Errorf("message lacks %q: %s", want, ce.Msg)
		}
	}
	if !strings.Contains(ce.Hint, "hauntty connect ops@node02 --sid aaaa1111") || !strings.Contains(ce.Hint, "hauntty connect ops@db01") {
		t.Errorf("hint does not name both ways on: %s", ce.Hint)
	}
	st, _ := loadState()
	if d := st.Daemons["aaaa1111"]; d == nil || d.Target != "ops@db01" || d.Names["prod"] == "" {
		t.Errorf("a refusal changed the record: %+v", d)
	}

	for _, ok := range []struct{ target, sid string }{
		{"ops@db01", "aaaa1111"},   // the recorded target
		{"db01", "aaaa1111"},       // the same host, no user typed
		{"ops@node02", "cccc3333"}, // an ID nobody recorded
	} {
		if err := acceptReportedSID(ok.target)(ok.sid); err != nil {
			t.Errorf("connect %s reporting %s was refused: %v", ok.target, ok.sid, err)
		}
	}
}

// With the ID typed (connect --sid), the operator has said which target is
// meant: the socket is that target's now, and none of the names bound
// through the old one come with it.
func TestConnectToAHostReportingAnotherSocketsIDInheritsNothing(t *testing.T) {
	useStateDir(t)
	bindSession(t, sessionBinding{PSID: "aaaa1111", Target: "ops@db01", SID: "aaaa1111", Name: "prod"})
	bindSession(t, sessionBinding{PSID: "aaaa1111", SID: "bbbb2222", Name: "build"})
	stderr := captureStderr(t, func() {
		if name, err := bindConnected("aaaa1111", "ops@node02", "aaaa1111", "main", ""); err != nil || name != "main" {
			t.Errorf("name = %q, %v", name, err)
		}
	})
	if !strings.Contains(stderr, "ops@db01") || !strings.Contains(stderr, "were dropped") {
		t.Errorf("stderr = %q", stderr)
	}
	st, _ := loadState()
	if d := st.Daemons["aaaa1111"]; d == nil || d.Target != "ops@node02" || d.Names["prod"] != "" || d.Names["build"] != "" || len(d.SIDs) != 0 {
		t.Errorf("entry = %+v", d)
	}
}

// The refusal is wired into connect itself: a host whose daemon list names,
// as its primary, an ID recorded for another target is not forwarded. The
// stand-in ssh sees the one question put to the host and no forwarder.
func TestConnectForwardsNothingForAnIDRecordedElsewhere(t *testing.T) {
	useStateDir(t)
	bindSession(t, sessionBinding{PSID: "aaaa1111", Target: "ops@db01", SID: "aaaa1111", Name: "prod"})
	ssh := installFakeSSH(t)
	ssh.reply(1, "* aaaa1111  main  ops@node02 (192.0.2.12)  seq=1  [alive]  cwd=/home/ops\n", 0)

	_, _, err := runCLI(t, "connect", "ops@node02", "--no-deploy")
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "session_not_bound" || !strings.Contains(ce.Msg, "ops@db01") {
		t.Fatalf("err = %v, want session_not_bound naming the recorded target", err)
	}
	calls := ssh.calls()
	if len(calls) != 1 {
		t.Fatalf("ssh ran %d times, want only the question about the host's sessions: %v", len(calls), calls)
	}
	for _, a := range calls[0] {
		if a == "-L" || a == "-f" {
			t.Errorf("a forwarder was started for a refused ID: %v", calls[0])
		}
	}
}
