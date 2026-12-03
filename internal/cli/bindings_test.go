package cli

import (
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The fixtures: socket aaaa1111 was forwarded to ops@node01, socket cccc3333
// to ops@node02. sock names a socket the way protocol.SocketPath does, so
// that socketSID reads the ID back.
func sock(sid string) string { return protocol.SocketPath(sid) }

func cand(psid string, s protocol.SessionInfo) sessionCandidate {
	return sessionCandidate{Sock: sock(psid), Info: s}
}

func sidsOf(cs []sessionCandidate) []string {
	var out []string
	for _, c := range cs {
		out = append(out, socketSID(c.Sock)+"/"+c.Info.SID)
	}
	return out
}

func twoHostRecord() *clientState {
	return &clientState{Version: stateVersion, Daemons: map[string]*daemonBinding{
		"aaaa1111": {Target: "ops@node01",
			Names: map[string]string{"spectral-willow": namedByDaemon, "build": namedByOperator}, SIDs: []string{"bbbb2222"}},
		"cccc3333": {Target: "node02", Names: map[string]string{"phantom-owl": namedByDaemon}},
	}}
}

func twoHostSessions() []sessionCandidate {
	return []sessionCandidate{
		cand("aaaa1111", protocol.SessionInfo{SID: "aaaa1111", Name: "spectral-willow", User: "ops", Host: "node01-internal", Primary: true}),
		cand("aaaa1111", protocol.SessionInfo{SID: "bbbb2222", Name: "build", User: "ops", Host: "node01-internal"}),
		cand("cccc3333", protocol.SessionInfo{SID: "cccc3333", Name: "phantom-owl", User: "ops", Host: "node02", Primary: true}),
	}
}

// Every form of ref an operator types resolves to the session it was bound
// to: a socket's own ID, a spawned session's ID, a name, and a host as the
// typed target or its host part. A host ref is the primary, never a spawned
// session of that host. The host name a daemon reports is not a ref, also
// for that daemon: it is only reported.
func TestMatchResolvesEveryBoundForm(t *testing.T) {
	st, all := twoHostRecord(), twoHostSessions()
	for _, tc := range []struct {
		ref, tier string
		want      []string
	}{
		{"aaaa1111", tierSID, []string{"aaaa1111/aaaa1111"}},
		{"bbbb2222", tierSID, []string{"aaaa1111/bbbb2222"}},
		{"build", tierName, []string{"aaaa1111/bbbb2222"}},
		{"spectral-willow", tierName, []string{"aaaa1111/aaaa1111"}},
		{"ops@node01", tierHost, []string{"aaaa1111/aaaa1111"}},
		{"node01", tierHost, []string{"aaaa1111/aaaa1111"}},
		{"node02", tierHost, []string{"cccc3333/cccc3333"}},
		{"nope", "", nil},
	} {
		m := st.match(all, tc.ref)
		if m.Tier != tc.tier || !reflect.DeepEqual(sidsOf(m.Picked), tc.want) || len(m.Reported) != 0 {
			t.Errorf("match(%q) = tier %q picked %v reported %v, want tier %q picked %v", tc.ref, m.Tier, sidsOf(m.Picked), sidsOf(m.Reported), tc.tier, tc.want)
		}
	}
	for _, ref := range []string{"node01-internal", "ops@node01-internal"} {
		m := st.match(all, ref)
		if m.Tier != tierHost || len(m.Picked) != 0 || len(m.Bound) != 0 || !reflect.DeepEqual(sidsOf(m.Reported), []string{"aaaa1111/aaaa1111"}) {
			t.Errorf("match(%q) = tier %q picked %v bound %v reported %v, want only the report", ref, m.Tier, sidsOf(m.Picked), m.Bound, sidsOf(m.Reported))
		}
	}
}

// A session named like a host is the named session: the name tier is tried
// before the host tier.
func TestMatchNameBeforeHost(t *testing.T) {
	st, all := twoHostRecord(), twoHostSessions()
	st.Daemons["cccc3333"].Names["node01"] = namedByOperator
	st.Daemons["cccc3333"].SIDs = []string{"dddd4444"}
	all = append(all, cand("cccc3333", protocol.SessionInfo{SID: "dddd4444", Name: "node01", User: "ops", Host: "node02"}))
	if m := st.match(all, "node01"); m.Tier != tierName || !reflect.DeepEqual(sidsOf(m.Picked), []string{"cccc3333/dddd4444"}) {
		t.Errorf("match = tier %q picked %v", m.Tier, sidsOf(m.Picked))
	}
}

// The daemon at node02 reports, as its own, every ref that is bound at
// node01: the name of a session, the ID of a spawned session, the host.
// None of its reports is picked, whether node01 answers (the ref resolves to
// node01 and is not ambiguous) or does not (the ref resolves to nothing).
func TestMatchNeverPicksWhatADaemonOnlyReports(t *testing.T) {
	st := twoHostRecord()
	claims := []sessionCandidate{
		cand("cccc3333", protocol.SessionInfo{SID: "cccc3333", Name: "build", User: "ops", Host: "node01", Primary: true}),
		cand("cccc3333", protocol.SessionInfo{SID: "bbbb2222", Name: "spectral-willow", User: "ops", Host: "node01"}),
	}
	for _, ref := range []string{"build", "spectral-willow", "bbbb2222", "node01", "ops@node01"} {
		// The owner is away: only the claims are listed.
		m := st.match(claims, ref)
		if len(m.Picked) != 0 {
			t.Errorf("owner away: %q resolved to %v, a session it was never bound to", ref, sidsOf(m.Picked))
		}
		if !reflect.DeepEqual(m.Bound, []string{"aaaa1111"}) {
			t.Errorf("owner away: %q bound = %v, want the socket it was bound through", ref, m.Bound)
		}
		// The owner answers too: it is the one match.
		m = st.match(append(twoHostSessions()[:2:2], claims...), ref)
		if len(m.Picked) != 1 || socketSID(m.Picked[0].Sock) != "aaaa1111" {
			t.Errorf("owner present: %q picked %v, want exactly the session at aaaa1111", ref, sidsOf(m.Picked))
		}
	}
	// The claims are kept for the message, apart from what is picked.
	if m := st.match(claims, "build"); len(m.Reported) != 1 || m.Reported[0].Info.SID != "cccc3333" {
		t.Errorf("the claim is not reported: %v", sidsOf(m.Reported))
	}
}

// A ref nothing on this client was bound to is not resolved by a daemon
// listing it: one daemon, two, with or without the tier.
func TestMatchUnboundRefIsOnlyReported(t *testing.T) {
	st := &clientState{Version: stateVersion, Daemons: map[string]*daemonBinding{"aaaa1111": {Target: "ops@node01"}}}
	all := []sessionCandidate{
		cand("aaaa1111", protocol.SessionInfo{SID: "aaaa1111", Name: "main", User: "ops", Host: "db01", Primary: true}),
		cand("aaaa1111", protocol.SessionInfo{SID: "bbbb2222", Name: "build", User: "ops", Host: "db01"}),
	}
	for ref, tier := range map[string]string{"main": tierName, "build": tierName, "bbbb2222": tierSID, "db01": tierHost, "ops@db01": tierHost} {
		m := st.match(all, ref)
		if len(m.Picked) != 0 || len(m.Bound) != 0 || len(m.Reported) != 1 || m.Tier != tier {
			t.Errorf("match(%q) = tier %q picked %v bound %v reported %v, want only a report in tier %q",
				ref, m.Tier, sidsOf(m.Picked), m.Bound, sidsOf(m.Reported), tier)
		}
	}
	// The socket's own ID and the typed target need no further binding.
	for _, ref := range []string{"aaaa1111", "ops@node01", "node01"} {
		if m := st.match(all, ref); len(m.Picked) != 1 || m.Picked[0].Info.SID != "aaaa1111" {
			t.Errorf("match(%q) picked %v", ref, sidsOf(m.Picked))
		}
	}
}

// A name the operator typed is bound where it was typed, on as many targets
// as it was typed for. A name a daemon generated is bound only while no
// other target holds it, and gives way to a typed one.
func TestBindNameRules(t *testing.T) {
	newRecord := func() *clientState {
		return &clientState{Daemons: map[string]*daemonBinding{
			"aaaa1111": {Target: "ops@node01"}, "cccc3333": {Target: "ops@node02"}, "eeee5555": {Target: "node01"},
		}}
	}
	t.Run("a generated name another target holds is not bound", func(t *testing.T) {
		st := newRecord()
		st.bindName("aaaa1111", "prod", namedByOperator)
		bound, notes := st.bindName("cccc3333", "prod", namedByDaemon)
		if bound || st.Daemons["cccc3333"].Names["prod"] != "" || len(notes) != 1 ||
			!strings.Contains(notes[0], "ops@node02") || !strings.Contains(notes[0], "ops@node01") {
			t.Errorf("bound=%v names=%v notes=%q", bound, st.Daemons["cccc3333"].Names, notes)
		}
		// Not even when the holder's name was itself generated.
		st = newRecord()
		st.bindName("aaaa1111", "prod", namedByDaemon)
		if bound, _ := st.bindName("cccc3333", "prod", namedByDaemon); bound {
			t.Error("a second daemon took a name the first had generated")
		}
	})
	t.Run("a typed name displaces a generated one elsewhere", func(t *testing.T) {
		st := newRecord()
		st.bindName("cccc3333", "prod", namedByDaemon)
		bound, notes := st.bindName("aaaa1111", "prod", namedByOperator)
		if !bound || st.Daemons["aaaa1111"].Names["prod"] != namedByOperator || st.Daemons["cccc3333"].Names["prod"] != "" || len(notes) != 1 {
			t.Errorf("bound=%v record=%+v %+v notes=%q", bound, st.Daemons["aaaa1111"], st.Daemons["cccc3333"], notes)
		}
	})
	t.Run("a name typed on two targets is bound on both", func(t *testing.T) {
		st := newRecord()
		st.bindName("aaaa1111", "work", namedByOperator)
		bound, notes := st.bindName("cccc3333", "work", namedByOperator)
		if !bound || len(notes) != 0 || st.Daemons["aaaa1111"].Names["work"] == "" || st.Daemons["cccc3333"].Names["work"] == "" {
			t.Errorf("bound=%v notes=%q", bound, notes)
		}
	})
	t.Run("one account under two spellings is one target", func(t *testing.T) {
		st := newRecord()
		st.bindName("aaaa1111", "prod", namedByOperator)
		if bound, notes := st.bindName("eeee5555", "prod", namedByDaemon); !bound || len(notes) != 0 {
			t.Errorf("bound=%v notes=%q", bound, notes)
		}
	})
	t.Run("a typed name stays typed", func(t *testing.T) {
		st := newRecord()
		st.bindName("aaaa1111", "prod", namedByOperator)
		st.bindName("aaaa1111", "prod", namedByDaemon)
		if st.Daemons["aaaa1111"].Names["prod"] != namedByOperator {
			t.Errorf("names = %v", st.Daemons["aaaa1111"].Names)
		}
	})
}

// connect replaces the local socket of the ID a host reports. When that ID
// was recorded for another host, the daemon behind it is another one now,
// and nothing that was bound through the old socket is inherited.
func TestBindDaemonDropsWhatWasBoundWhenTheIDChangesHost(t *testing.T) {
	st := twoHostRecord()
	notes := st.bindDaemon("aaaa1111", "ops@node09")
	d := st.Daemons["aaaa1111"]
	if d.Target != "ops@node09" || len(d.Names) != 0 || len(d.SIDs) != 0 {
		t.Errorf("entry after the ID moved: %+v", d)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "ops@node01") || !strings.Contains(notes[0], "ops@node09") {
		t.Errorf("notes = %q", notes)
	}
	// Another account on the same host is another daemon.
	st = twoHostRecord()
	st.bindDaemon("aaaa1111", "deploy@node01")
	if d := st.Daemons["aaaa1111"]; len(d.Names) != 0 || len(d.SIDs) != 0 {
		t.Errorf("another account inherited the bindings: %+v", d)
	}
	// The same account spelled differently keeps them.
	for _, respelled := range []string{"node01", "ops@node01.infra.example", "ops@NODE01"} {
		st = twoHostRecord()
		if notes := st.bindDaemon("aaaa1111", respelled); len(notes) != 0 {
			t.Errorf("%s: notes = %q", respelled, notes)
		}
		if d := st.Daemons["aaaa1111"]; d.Target != respelled || len(d.Names) != 2 || len(d.SIDs) != 1 {
			t.Errorf("%s: entry = %+v", respelled, d)
		}
	}
}

// The host name a daemon reports is never a host ref: not while no other
// target is known under it, not for the daemon that reports it. Only the
// typed target and its host part are. A record an earlier build wrote, with
// the reported name in it, binds nothing through that name.
func TestAReportedHostNameIsNeverAHostRef(t *testing.T) {
	st := twoHostRecord()
	st.bindDaemon("eeee5555", "ops@192.0.2.10")
	all := []sessionCandidate{cand("eeee5555", protocol.SessionInfo{SID: "eeee5555", Name: "main", User: "ops", Host: "gateway-7", Primary: true})}
	for _, ref := range []string{"gateway-7", "ops@gateway-7"} {
		if m := st.match(all, ref); len(m.Picked) != 0 || len(m.Bound) != 0 || len(m.Reported) != 1 {
			t.Errorf("%s: picked %v bound %v reported %v", ref, sidsOf(m.Picked), m.Bound, sidsOf(m.Reported))
		}
	}
	for _, ref := range []string{"ops@192.0.2.10", "192.0.2.10"} {
		if m := st.match(all, ref); !reflect.DeepEqual(sidsOf(m.Picked), []string{"eeee5555/eeee5555"}) {
			t.Errorf("%s: picked %v", ref, sidsOf(m.Picked))
		}
	}
	old, err := parseState([]byte(`{"version":2,"daemons":{"eeee5555":{"target":"ops@192.0.2.10","host":"gateway-7","user":"ops"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if m := old.match(all, "gateway-7"); len(m.Picked) != 0 || len(m.Bound) != 0 {
		t.Errorf("an earlier record's reported name: picked %v bound %v", sidsOf(m.Picked), m.Bound)
	}
}

// A daemon reports the ID of the session it spawned. One that is another
// socket's own, or bound through another socket, is not bound a second time.
func TestBindSIDRefusesAnIDThatIsAnotherSessions(t *testing.T) {
	st := twoHostRecord()
	if err := st.bindSID("cccc3333", "aaaa1111"); err == nil || !strings.Contains(err.Error(), "ops@node01") {
		t.Errorf("the ID of another socket: %v", err)
	}
	if err := st.bindSID("cccc3333", "bbbb2222"); err == nil || !strings.Contains(err.Error(), "ops@node01") {
		t.Errorf("an ID bound through another socket: %v", err)
	}
	if err := st.bindSID("cccc3333", "not-a-sid"); err == nil {
		t.Error("a malformed ID was bound")
	}
	if len(st.Daemons["cccc3333"].SIDs) != 0 {
		t.Errorf("sids = %v", st.Daemons["cccc3333"].SIDs)
	}
	if err := st.bindSID("cccc3333", "dddd4444"); err != nil || !containsString(st.Daemons["cccc3333"].SIDs, "dddd4444") {
		t.Errorf("a new ID: %v, sids %v", err, st.Daemons["cccc3333"].SIDs)
	}
	// An earlier build recorded a spawned session it created as an entry of
	// its own, with the target and nothing else. That entry is this
	// session's, and does not stand in the way of binding it.
	st.Daemons["9999aaaa"] = &daemonBinding{Target: "ops@node07"}
	if err := st.bindSID("cccc3333", "9999aaaa"); err == nil {
		t.Error("an entry for another target gave way")
	}
	st.Daemons["9999aaaa"] = &daemonBinding{Target: "node02"}
	if err := st.bindSID("cccc3333", "9999aaaa"); err != nil || st.Daemons["9999aaaa"] != nil {
		t.Errorf("the earlier build's entry for the same target: %v, entry %+v", err, st.Daemons["9999aaaa"])
	}
}
