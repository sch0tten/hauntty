package daemon

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The shell probe's inspect sections: the same template, the same parser
// as the binary tier, and the same blind spot when they are missing or
// failed. The section texts are the captured runtime output of
// testdata/ctr-state.

func dockerGuestReply(t *testing.T, state ...probeSec) string {
	t.Helper()
	secs := []probeSec{
		psec("facts", "I 0", "H app01", "K 6.1.0-28-amd64", "A x86_64", "C systemd", "D /run/systemd/system",
			"F /var/lib/dpkg/status", "B dpkg-query", "O ID=debian", `O VERSION_ID="12"`),
		psec("passwd", "0 root"),
		psec("ctr", "docker.sock /var/run/docker.sock", "docker.cli 1", "proc dockerd 0"),
		psec("ctr.docker", strings.Split(strings.TrimSpace(ctrStateFixture(t, "docker-ps.txt")), "\n")...).status(0),
	}
	secs = append(secs, state...)
	return probeReply(append(secs, psec("vms"), psec("k8s", "crictl=", "kubectl="))...)
}

func TestShellProbeReadsTheInspectSection(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(ctrStateFixture(t, "docker-inspect.txt")), "\n")
	inv := mustProbe(t, dockerGuestReply(t, psec("ctr.docker.state", lines...).status(0)), CensusOpts{Areas: []string{"containers"}})
	by := map[string]protocol.ContainerInfo{}
	for _, c := range inv.Containers {
		by[c.Name] = c
	}
	checkState(t, "probe", by["crashy"], stateWant{20, "always", intp(3), nil, []string{"bridge"}})
	checkState(t, "probe", by["multi"], stateWant{0, "no", nil, []string{"198.51.100.18", "192.0.2.19"}, []string{"backnet", "frontnet"}})
	if s := sourceOf(inv, protocol.ContainerStateArea); s != nil || !inv.Visibility.Complete {
		t.Errorf("state source %+v, visibility %+v", s, inv.Visibility)
	}
}

// No inspect section after a list that has containers, or one that failed:
// the containers are listed, their state is the one blind spot, and nothing
// is stated as zero.
func TestShellProbeStateNotReadIsABlindSpot(t *testing.T) {
	for name, reply := range map[string]string{
		"missing": dockerGuestReply(t),
		"failed":  dockerGuestReply(t, psec("ctr.docker.state").status(1, "template: inspect:1: can't evaluate field RestartCount")),
	} {
		inv := mustProbe(t, reply, CensusOpts{Areas: []string{"containers"}})
		if len(inv.Containers) != 9 {
			t.Fatalf("%s: %d containers listed", name, len(inv.Containers))
		}
		for _, c := range inv.Containers {
			if c.Restarts != nil || c.ExitCode != nil || c.RestartPolicy != "" {
				t.Errorf("%s: %s carries state it did not read: %+v", name, c.Name, c)
			}
		}
		s := sourceOf(inv, protocol.ContainerStateArea)
		if s == nil || s.Status != "error" || !strings.HasPrefix(s.Note, "docker-system: 9 of 9 containers not inspected") ||
			inv.Visibility.Complete || sourceOf(inv, "containers/docker-system").Status != "ok" {
			t.Errorf("%s: state source %+v, visibility %+v", name, s, inv.Visibility)
		}
	}
}

// The inspect sections come back through the compressed-reply wrapper byte
// for byte: the template's tabs, the trailing space after the last network
// word, the time strings, all through a real sh and a real gzip in the fake
// guest; and the census parsed from either reply is the same, state facet
// included.
func TestCtrStateSectionsThroughTheReplyWrapper(t *testing.T) {
	inspect := strings.Split(strings.TrimRight(ctrStateFixture(t, "docker-inspect.txt"), "\n"), "\n")
	reply := dockerGuestReply(t, psec("ctr.docker.state", inspect...).status(0))
	c, dom, agent := testGuest(t)
	if err := os.WriteFile(agent.hostPath("/srv/probe-reply"), []byte(reply), 0o644); err != nil {
		t.Fatal(err)
	}
	const script = "cat /srv/probe-reply"
	pOut, _, pRC, _, err := agentSh(c.l, dom, script, 20*time.Second)
	if err != nil || pRC != 0 {
		t.Fatalf("plain: rc=%d %v", pRC, err)
	}
	z, err := agentShReply(c.l, dom, script, 20*time.Second)
	if err != nil || z.reply != protocol.ReplyGzip || !lastWrapped(t, agent) {
		t.Fatalf("compressed: reply=%q err=%v", z.reply, err)
	}
	if z.stdout != reply || pOut != reply {
		t.Fatalf("the reply changed on the way: compressed equal=%v, plain equal=%v", z.stdout == reply, pOut == reply)
	}
	for _, l := range inspect {
		if !strings.Contains(z.stdout, "\n "+l+"\n") {
			t.Errorf("the section line %q is not in the reply as written", l)
		}
	}
	zi := mustProbe(t, z.stdout, CensusOpts{Areas: []string{"containers"}})
	pi := mustProbe(t, pOut, CensusOpts{Areas: []string{"containers"}})
	zj, _ := json.Marshal(zi.Containers)
	pj, _ := json.Marshal(pi.Containers)
	if !bytes.Equal(zj, pj) {
		t.Errorf("the containers differ:\ncompressed %s\nplain      %s", zj, pj)
	}
	stamped := 0
	for _, c := range zi.Containers {
		if c.Restarts != nil {
			stamped++
		}
	}
	if stamped != len(zi.Containers) || stamped != 9 || sourceOf(zi, protocol.ContainerStateArea) != nil {
		t.Errorf("%d of %d containers stamped, state source %+v", stamped, len(zi.Containers), sourceOf(zi, protocol.ContainerStateArea))
	}
	agent.requireSafe(t)
}
