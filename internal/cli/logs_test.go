package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// callerUIDPath matches an XDG_RUNTIME_DIR built from a uid that was baked in
// when the command was generated. The client cannot know which identity the far
// end runs as, so every runtime directory has to be derived where the command
// executes.
var callerUIDPath = regexp.MustCompile(`/run/user/[0-9]`)

// mustLogsCmd is containerLogsCmd for a row logs has a command for.
func mustLogsCmd(t *testing.T, c protocol.ContainerInfo, tail int, escalate bool) string {
	t.Helper()
	cmd, err := containerLogsCmd(c, tail, escalate)
	if err != nil {
		t.Fatalf("containerLogsCmd(%+v): %v", c, err)
	}
	return cmd
}

// assertShellParses runs the generated command through a real shell's syntax
// checker. These strings are assembled from census fields and nested one level
// of quoting deep, which is exactly where a quoting regression hides until an
// operator meets it live.
func assertShellParses(t *testing.T, script string) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		return // no shell to check against; the substring assertions still apply
	}
	cmd := exec.Command(sh, "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("generated command is not valid shell (%v): %s\n%s", err, out, script)
	}
}

// TestContainerLogsCmdRootlessBecomesTheOwner covers the failure this branch
// was written for: a root guest-exec tailing another user's rootless container
// returned "no such container" — which reads as absence, not as a permission
// problem, and sends the reader looking for a container that is running fine.
func TestContainerLogsCmdRootlessBecomesTheOwner(t *testing.T) {
	c := protocol.ContainerInfo{
		Runtime: "podman", Scope: "user", Owner: "photos",
		ID: "abc123def456", Name: "photos-server",
	}

	got := mustLogsCmd(t, c, 50, true)
	assertShellParses(t, got)

	if !strings.Contains(got, `su -s /bin/sh 'photos' -c`) {
		t.Errorf("no switch to the owning user, so podman answers for the caller's own scope: %s", got)
	}
	// The uid is resolved by the switched shell, not by whoever generated the
	// command: a literal uid here is the caller's, and the runtime directory it
	// names holds none of the owner's containers.
	if !strings.Contains(got, `-c 'export XDG_RUNTIME_DIR=/run/user/$(id -u); `) {
		t.Errorf("the owner's runtime dir is not derived inside the switched shell: %s", got)
	}
	if callerUIDPath.MatchString(got) {
		t.Errorf("a uid was baked into the command: %s", got)
	}
	if !strings.Contains(got, `podman logs --tail 50 'abc123def456' 2>&1`) {
		t.Errorf("tail not bounded or id not quoted: %s", got)
	}
	// Merged streams: the log and any failure text arrive in one stream, in the
	// order they happened.
	if strings.Count(got, "2>&1") != 3 {
		t.Errorf("not every branch merges stderr: %s", got)
	}
	if !strings.Contains(got, `sudo -n su -s /bin/sh 'photos'`) {
		t.Errorf("escalate=true offers no sudo fallback for a caller who is neither the owner nor root: %s", got)
	}

	// Over the guest transport the command already runs as root, so there is no
	// sudo to fall back to — the root branch is the whole answer there.
	guest := mustLogsCmd(t, c, 50, false)
	assertShellParses(t, guest)
	if strings.Contains(guest, "sudo -n") {
		t.Errorf("escalate=false still invokes sudo: %s", guest)
	}
	if !strings.Contains(guest, `elif [ "$(id -u)" -eq 0 ]; then su -s /bin/sh 'photos' -c`) {
		t.Errorf("root does not become the owner, which is the case that returned \"no such container\": %s", guest)
	}
	// Nothing to escalate with and not the owner: refuse and say why, rather
	// than run a command whose empty output would read as an empty log.
	if !strings.Contains(guest, "exit 13") || !strings.Contains(guest, "needs root or sudo to read") {
		t.Errorf("no explained refusal for an unprivileged caller: %s", guest)
	}
}

func TestContainerLogsCmdRootlessWithoutOwner(t *testing.T) {
	// An unattributed rootless row can only have come from the census's own
	// scope, so there is nobody to switch to — and switching blindly would be a
	// guess about identity.
	c := protocol.ContainerInfo{Runtime: "podman", Scope: "user", ID: "aaa111", Name: "mine"}

	got := mustLogsCmd(t, c, 10, true)
	assertShellParses(t, got)

	if strings.Contains(got, "su -s") || strings.Contains(got, "sudo") {
		t.Errorf("an owner-less rootless container should be read as ourselves: %s", got)
	}
	if !strings.Contains(got, `export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"`) {
		t.Errorf("an already-set XDG_RUNTIME_DIR must win, with the uid as fallback: %s", got)
	}
	if callerUIDPath.MatchString(got) {
		t.Errorf("a uid was baked into the command: %s", got)
	}
	if !strings.Contains(got, `podman logs --tail 10 'aaa111' 2>&1`) {
		t.Errorf("tail command wrong: %s", got)
	}
}

func TestContainerLogsCmdSystemScope(t *testing.T) {
	c := protocol.ContainerInfo{Runtime: "docker", Scope: "system", ID: "deadbeefcafe", Name: "caddy"}
	tail := `docker logs --tail 100 'deadbeefcafe' 2>&1`

	// Over the guest transport the command already runs as root: nothing to escalate, and the
	// bare command is what should run.
	if got := mustLogsCmd(t, c, 100, false); got != tail {
		t.Errorf("containerLogsCmd(escalate=false) = %q, want %q", got, tail)
	}

	got := mustLogsCmd(t, c, 100, true)
	assertShellParses(t, got)

	if !strings.Contains(got, "sudo -n "+tail) {
		t.Errorf("no sudo fallback for a session whose user is not in the docker group: %s", got)
	}
	// The unprivileged attempt is CAPTURED, not streamed: if it fails on
	// permissions, its error must not already be on stdout ahead of the log the
	// escalated attempt returns.
	if !strings.Contains(got, "o=$("+tail+")") {
		t.Errorf("the unprivileged attempt is not captured: %s", got)
	}
	if !strings.Contains(got, `printf '%s\n' "$o"`) {
		t.Errorf("a captured log is never replayed: %s", got)
	}
	// Rootful containers do not live in a user runtime directory, and pointing
	// at one would send podman to the wrong scope.
	if strings.Contains(got, "XDG_RUNTIME_DIR") {
		t.Errorf("rootful command carries a user runtime dir: %s", got)
	}
}

// TestContainerLogsCmdQuotesCensusValues checks the quoting on values that come
// back from a runtime rather than from us. They are not attacker-controlled in
// any ordinary sense, which is a reason to keep them quoted rather than a
// reason to trust them.
func TestContainerLogsCmdQuotesCensusValues(t *testing.T) {
	c := protocol.ContainerInfo{
		Runtime: "podman", Scope: "user", Owner: "od'd",
		ID: "a'b; touch /tmp/pwned", Name: "odd",
	}
	got := mustLogsCmd(t, c, 5, true)
	assertShellParses(t, got)

	if strings.Contains(got, `'a'\''b; touch /tmp/pwned'`) == false {
		t.Errorf("container id not single-quoted with its embedded quote escaped: %s", got)
	}
	if !strings.Contains(got, `su -s /bin/sh 'od'\''d' -c`) {
		t.Errorf("owner not single-quoted with its embedded quote escaped: %s", got)
	}
}

func TestMatchContainers(t *testing.T) {
	inv := &protocol.InventoryInfo{
		Hostname: "node02",
		Containers: []protocol.ContainerInfo{
			{Runtime: "podman", Scope: "system", ID: "deadbeefcafe", Name: "caddy"},
			{Runtime: "podman", Scope: "system", ID: "deadbeefcafe0011", Name: "caddy-admin"},
			{Runtime: "docker", Scope: "user", ID: "0011223344", Name: "photos-server", Owner: "photos"},
		},
	}

	// An exact id wins outright: it is the least ambiguous thing a caller can
	// give, so a longer id that merely starts the same way must not make it
	// ambiguous.
	m := matchContainers(inv, "deadbeefcafe", "")
	if len(m) != 1 || m[0].c.Name != "caddy" {
		t.Errorf("exact id did not beat the longer prefix match: %+v", m)
	}
	if m[0].node != "node02" {
		t.Errorf("match not stamped with the node that reported it: %q", m[0].node)
	}

	// A census keeps short ids, so a full id pasted from `podman ps --no-trunc`
	// has to match in the other direction too.
	m = matchContainers(inv, "0011223344556677889900aabb", "")
	if len(m) != 1 || m[0].c.Name != "photos-server" {
		t.Errorf("full id did not match the census's short id: %+v", m)
	}

	if m = matchContainers(inv, "photos-server", ""); len(m) != 1 || m[0].c.ID != "0011223344" {
		t.Errorf("name match failed: %+v", m)
	}

	// Every match is returned so the caller can refuse and list them; picking
	// one would tail a container nobody named.
	if m = matchContainers(inv, "deadbeef", ""); len(m) != 2 {
		t.Errorf("ambiguous prefix returned %d matches, want both: %+v", len(m), m)
	}

	if m = matchContainers(inv, "nope", ""); len(m) != 0 {
		t.Errorf("ref matching nothing returned %+v", m)
	}
}

func TestLogsBlindSpots(t *testing.T) {
	inv := &protocol.InventoryInfo{
		Hostname: "node02",
		Sources: []protocol.SourceInfo{
			{Area: "containers/docker-system", Source: "api", Status: "ok"},
			{Area: "containers/podman-user-photos", Status: "denied", Note: "needs root or sudo -n to read"},
			{Area: "containers/podman-system", Source: "cli", Status: "absent"},
			{Area: "ports", Status: "denied", Note: "no sudo"},
			{Area: "containers/os", Source: "procfs", Status: "detected", Note: "no process found in the cgroup of 1 of 2 running container(s)"},
		},
	}

	// A runtime that could not be read has not established that the container is
	// absent — "not found" and "not there" are different claims, and only the
	// second is an answer.
	spots := logsBlindSpots(inv)
	if len(spots) != 1 {
		t.Fatalf("got %d blind spots, want 1 (only the denied container area): %v", len(spots), spots)
	}
	if !strings.Contains(spots[0], "containers/podman-user-photos") || !strings.Contains(spots[0], "needs root or sudo -n") {
		t.Errorf("denied area reported without its area or remedy: %q", spots[0])
	}
	joined := strings.Join(spots, "\n")
	// A readable area is not a hole, and an unrelated one (ports) does not hide
	// a container; naming either would bury the gap that matters here.
	// The OS of a listed container is a facet of it: it hides no container.
	for _, unwanted := range []string{"docker-system", "podman-system", "ports", "containers/os"} {
		if strings.Contains(joined, unwanted) {
			t.Errorf("%s should not be reported for a missing container: %v", unwanted, spots)
		}
	}

	// The rollup carries what an area entry cannot say — a guest nothing could
	// reach is exactly where a missing container may be hiding.
	inv.Visibility = &protocol.Visibility{
		Complete:   false,
		BlindSpots: []string{"containers/os: present but not censused — no process found", "vm svc-vm: contents not censused — no hauntty inside it"},
	}
	if spots = logsBlindSpots(inv); len(spots) != 2 || !strings.Contains(spots[1], "vm svc-vm") {
		t.Errorf("unreachable guest missing from the report: %v", spots)
	}

	inv.Visibility = &protocol.Visibility{Complete: true, BlindSpots: []string{"stale entry"}}
	if spots = logsBlindSpots(inv); len(spots) != 1 {
		t.Errorf("a complete census contributed blind spots: %v", spots)
	}

	clean := &protocol.InventoryInfo{
		Sources:    []protocol.SourceInfo{{Area: "containers/docker-system", Source: "api", Status: "ok"}},
		Visibility: &protocol.Visibility{Complete: true, BlindSpots: []string{}},
	}
	if spots = logsBlindSpots(clean); len(spots) != 0 {
		t.Errorf("a census that read everything reported blind spots: %v", spots)
	}
}

// TestUnreachableGuest pins that each cause keeps its own words. The caller
// cannot pick a remedy from a bare "unavailable", and these four have nothing
// in common as problems.
func TestUnreachableGuest(t *testing.T) {
	cases := []struct {
		name string
		vm   protocol.VMInfo
		want string
	}{
		{
			name: "domain is not running",
			vm:   protocol.VMInfo{Name: "svc01", State: "shut off"},
			want: "domain is shut off",
		},
		{
			name: "no agent at all",
			vm:   protocol.VMInfo{Name: "svc01", State: "running"},
			want: "its qemu-guest-agent does not answer",
		},
		{
			name: "agent detail passed through",
			vm: protocol.VMInfo{Name: "svc01", State: "running", Agent: &protocol.GuestAgent{
				Present: false, Detail: "read-only libvirt socket — agent commands need the read-write socket",
			}},
			want: "read-only libvirt socket",
		},
		{
			name: "agent answers but exec is gated",
			vm:   protocol.VMInfo{Name: "svc01", State: "running", Agent: &protocol.GuestAgent{Present: true, FileIO: true}},
			want: "guest-exec disabled",
		},
		{
			name: "reachable, nothing deployed there",
			vm:   protocol.VMInfo{Name: "svc-vm", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}},
			want: "hauntty guest deploy --vm svc-vm",
		},
	}
	for _, c := range cases {
		vm := c.vm
		if got := unreachableGuest(&vm); !strings.Contains(got, c.want) {
			t.Errorf("%s: unreachableGuest = %q, want it to name %q", c.name, got, c.want)
		}
	}
}

// TestAgentStateSeparatesOffFromUnreachable guards a distinction that is
// invisible in the data and total in practice: a stopped domain is not a
// problem, an unanswering agent is.
func TestAgentStateSeparatesOffFromUnreachable(t *testing.T) {
	off := agentState(protocol.GuestInfo{Name: "svc01", State: "shut off",
		Agent: &protocol.GuestAgent{Present: false, Detail: "the guest agent is not answering"}})
	if !strings.Contains(off, "domain is shut off") || strings.Contains(off, "unreachable") {
		t.Errorf("a powered-off domain reads as an agent failure: %q", off)
	}

	silent := agentState(protocol.GuestInfo{State: "running", Agent: &protocol.GuestAgent{Present: false}})
	if !strings.Contains(silent, "unreachable") {
		t.Errorf("a silent agent on a running domain: %q", silent)
	}

	// The read-only libvirt tier enumerates domains without ever asking their
	// agents, so "no agent info" must not be rendered as "no agent".
	unknown := agentState(protocol.GuestInfo{State: "running"})
	if !strings.Contains(unknown, "unknown") {
		t.Errorf("absent agent info reported as a verdict: %q", unknown)
	}

	full := agentLine(&protocol.GuestAgent{
		Present: true, Version: "8.2.2", Exec: true, FileIO: true, Hostname: "svc-vm", Arch: "x86_64",
	})
	for _, want := range []string{"8.2.2", "exec", "file-io", "svc-vm", "x86_64"} {
		if !strings.Contains(full, want) {
			t.Errorf("agentLine drops %q: %q", want, full)
		}
	}

	// Per-RPC capability is read from the agent, never assumed, so each gate has
	// to say which verbs it takes away.
	noExec := agentLine(&protocol.GuestAgent{Present: true, FileIO: true})
	if !strings.Contains(noExec, "guest-exec is disabled") {
		t.Errorf("a gated guest-exec is not reported: %q", noExec)
	}
	noFiles := agentLine(&protocol.GuestAgent{Present: true, Exec: true})
	if !strings.Contains(noFiles, "push/pull/deploy") {
		t.Errorf("a gated guest-file-* does not name the verbs it breaks: %q", noFiles)
	}
	neither := agentLine(&protocol.GuestAgent{Present: true})
	if !strings.Contains(neither, "both disabled") {
		t.Errorf("an agent with nothing enabled: %q", neither)
	}
}

func TestShortUUID(t *testing.T) {
	cases := []struct{ in, want string }{
		{"4f4a3b2c-1d0e-4f5a-9b8c-7d6e5f4a3b2c", "4f4a3b2c"},
		{"4f4a3b2c1d0e4f5a9b8c7d6e5f4a3b2c", "4f4a3b2c1d0e4f5a9b8c7d6e5f4a3b2c"}, // no dash: nothing to shorten at
		{"", ""},
	}
	for _, c := range cases {
		if got := shortUUID(c.in); got != c.want {
			t.Errorf("shortUUID(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The refusal branch put c.ID and c.Owner inside a
// double-quoted echo, where a census-supplied `$(…)` would run. Both are now
// single-quoted printf arguments: executed as written, the branch prints them
// literally and runs nothing else.
func TestContainerLogsCmdRefusalQuotesIDAndOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the refusal branch is only reached by a non-root caller")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "pwned")
	c := protocol.ContainerInfo{Runtime: "podman", Scope: "user",
		ID: "abc$(touch " + marker + ")'\"`id`", Owner: "nobody-$(touch " + marker + ")-x"}
	cmd := mustLogsCmd(t, c, 5, false)
	assertShellParses(t, cmd)
	out, err := exec.Command("/bin/sh", "-c", cmd).CombinedOutput()
	if ee := (*exec.ExitError)(nil); !errors.As(err, &ee) || ee.ExitCode() != 13 {
		t.Fatalf("want the exit-13 refusal, got %v: %s", err, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a $(…) in the container id or owner was executed")
	}
	if !strings.Contains(string(out), c.ID) || !strings.Contains(string(out), c.Owner) {
		t.Errorf("the refusal must name the id and owner literally: %s", out)
	}
}

// The runtime of a census row is the word the tail command starts with, and
// for a Kubernetes row it is text from the cluster's API. A row whose
// runtime is not one logs has a CLI for builds no command at all, so nothing
// it carries reaches a shell; a Kubernetes row is refused as what it is.
func TestContainerLogsCmdRunsOnlyKnownRuntimes(t *testing.T) {
	for _, runtime := range []string{
		"docker; id", "$(touch /tmp/x)", "`id`", "podman\nreboot", "docker logs x; reboot #", "sudo", "",
		"containerd", "cri-o", "Docker", "/usr/bin/docker", "docker ",
	} {
		for _, scope := range []string{"system", "user"} {
			for _, escalate := range []bool{true, false} {
				c := protocol.ContainerInfo{Runtime: runtime, Scope: scope, Owner: "ops", ID: "abc123def456", Name: "web"}
				cmd, err := containerLogsCmd(c, 5, escalate)
				var ce *codedError
				if !asCoded(err, &ce) || ce.Code != "logs_unsupported" || cmd != "" {
					t.Errorf("runtime %q scope %s: cmd %q, err %v; want no command and logs_unsupported", runtime, scope, cmd, err)
				}
			}
		}
	}
	// A scope logs does not know is refused too, whatever the runtime.
	if cmd, err := containerLogsCmd(protocol.ContainerInfo{Runtime: "docker", Scope: "system; id", ID: "abc"}, 5, true); err == nil || cmd != "" {
		t.Errorf("unknown scope: cmd %q, err %v", cmd, err)
	}
	for _, runtime := range []string{"containerd", "cri-o", "docker", "x; id"} {
		c := protocol.ContainerInfo{Runtime: runtime, Scope: "k8s", ID: "abc123def456", Name: "kube-system/coredns/coredns"}
		cmd, err := containerLogsCmd(c, 5, true)
		var ce *codedError
		if !asCoded(err, &ce) || ce.Code != "logs_unsupported" || cmd != "" || !strings.Contains(ce.Msg, "Kubernetes pod") || !strings.Contains(ce.Msg, "kubectl logs") {
			t.Errorf("k8s row with runtime %q: cmd %q, err %v", runtime, cmd, err)
		}
	}
	// The two it does run start with a word from the table, not from the row.
	for _, runtime := range []string{"docker", "podman"} {
		cmd := mustLogsCmd(t, protocol.ContainerInfo{Runtime: runtime, Scope: "system", ID: "abc"}, 5, false)
		if cmd != runtime+" logs --tail 5 'abc' 2>&1" {
			t.Errorf("%s: %q", runtime, cmd)
		}
	}
}

// End to end: the daemon's census names a container with a hostile runtime,
// and one of a Kubernetes pod. `logs` refuses both and sends the daemon no
// command.
func TestLogsSendsNoCommandForARowItCannotTail(t *testing.T) {
	useStateDir(t)
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpInventory {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpInventory, Inventory: &protocol.InventoryInfo{Hostname: "node01", Containers: []protocol.ContainerInfo{
			{Runtime: "docker; touch /tmp/x #", Scope: "system", ID: "aaaaaaaaaaaa", Name: "web"},
			{Runtime: "containerd", Scope: "k8s", ID: "bbbbbbbbbbbb", Name: "kube-system/coredns/coredns"},
		}}})
		return true
	})
	for ref, want := range map[string]string{"web": "runs nothing for any other row", "bbbbbbbbbbbb": "Kubernetes pod"} {
		stdout, _, err := runCLI(t, "logs", ref, "-s", d.SID)
		var ce *codedError
		if !asCoded(err, &ce) || ce.Code != "logs_unsupported" || !strings.Contains(ce.Msg, want) || stdout != "" {
			t.Errorf("logs %s: stdout %q, err %v", ref, stdout, err)
		}
	}
	if reqs := d.requests(protocol.OpExec); len(reqs) != 0 {
		t.Errorf("a command reached the daemon: %+v", reqs)
	}
	if reqs := d.requests(protocol.OpGuestExec); len(reqs) != 0 {
		t.Errorf("a guest command reached the daemon: %+v", reqs)
	}
}
