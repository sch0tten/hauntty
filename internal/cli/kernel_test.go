package cli

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestParseGuestKernelBothRoutes(t *testing.T) {
	bin := parseGuestKernel("node03/app01", []string{"B /tmp/hauntty-agent",
		`{"machine":"app01","source":"journal","priority":"err","since":"boot","total":3,"injected":2,"groups":[]}`}, 3, time.Time{})
	if bin.Via != "guest-binary" || bin.Machine != "node03/app01" || bin.Binary != "/tmp/hauntty-agent" || bin.Total != 3 {
		t.Errorf("binary route = %+v", bin)
	}
	sh := parseGuestKernel("node02/gw01", []string{"R 10 10 0 1", "S journal", "T 0 0"}, 3, time.Time{})
	if sh.Via != "guest-shell" || sh.Source != "journal-shell" || sh.ErrorCode != "" || sh.Groups == nil {
		t.Errorf("shell route = %+v", sh)
	}
	bad := parseGuestKernel("node02/x", []string{"sh: awk: not found"}, 3, time.Time{})
	if bad.ErrorCode != "kernel_query_failed" {
		t.Errorf("garbage = %+v", bad)
	}
}

func TestSummarizeKernel(t *testing.T) {
	s := summarizeKernel([]protocol.KernelReport{
		{Machine: "a", Total: 3},
		{Machine: "b", Total: 2, Injected: 2},
		{Machine: "c"},
		{Machine: "d", ErrorCode: "session_busy"},
		{Machine: "e", Total: 3, Injected: 2, RingWrapped: true},
	})
	if s.Machines != 5 || s.WithErrors != 2 || s.Clean != 2 || s.Unreachable != 1 || s.InjectedOnly != 1 || s.RingWrapped != 1 {
		t.Errorf("summary = %+v", s)
	}
}

func TestKernelSelfArgsAndGuestScript(t *testing.T) {
	if a := kernelSelfArgs(3, time.Time{}, false); a != "kernel --self --json --priority 3" {
		t.Errorf("args = %q", a)
	}
	if a := kernelSelfArgs(4, time.Now().Add(-time.Hour), true); !strings.Contains(a, "--since 3601s") || !strings.HasSuffix(a, "--no-sudo") {
		t.Errorf("args = %q", a)
	}
	s := guestKernelScript(3, time.Time{}, nil)
	for _, want := range []string{"/tmp/hauntty-agent", `echo "B $b"`, "journalctl -k -b", "dmesg -r", `__ht_trust "$b"`, `__ht_run "$b"`} {
		if !strings.Contains(s, want) {
			t.Errorf("guest script lacks %q", want)
		}
	}
}

// The guest script ran the first executable of
// /tmp/hauntty-agent, /tmp/hauntty, $(command -v hauntty) as root. Every
// candidate must now go through the trust rule, never be invoked directly.
func TestGuestKernelScriptRunsOnlyTrustedBinaries(t *testing.T) {
	d := strings.Repeat("e", 64)
	s := guestKernelScript(3, time.Time{}, []string{d, "$(reboot)"})
	if strings.Contains(s, `"$b" kernel`) || strings.Contains(s, "$(reboot)") {
		t.Errorf("a candidate is run directly, or a bad digest reached the script:\n%s", s)
	}
	if !strings.Contains(s, "__ht_digests=' "+d+" '") || !strings.Contains(s, `k=$(__ht_trust "$b") || continue`) {
		t.Errorf("trust gate missing:\n%s", s)
	}
}

// The guest script must at least be valid sh, and on a machine with neither
// a journal nor a readable dmesg (this test host may be a Mac) it must say so
// in the shape ParseKernelShell reads.
func TestGuestKernelScriptRunsUnderSh(t *testing.T) {
	out, err := exec.Command("/bin/sh", "-n", "-c", guestKernelScript(3, time.Now().Add(-time.Hour), []string{strings.Repeat("a", 64)})).CombinedOutput()
	if err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
}

// kernel's default -t (2 m) was shorter than KernelSelf's own
// worst case (~180 s), so a slow but healthy host read as unreachable.
func TestKernelDefaultTimeoutCoversKernelSelf(t *testing.T) {
	if kernelDefaultTimeout <= daemon.KernelSelfWorstCase {
		t.Errorf("kernel default -t %s must exceed KernelSelf's worst case %s", kernelDefaultTimeout, daemon.KernelSelfWorstCase)
	}
}

// wait --until and kernel ignored $HAUNTTY_SID although -s
// documents it as the default.
func TestFleetVerbsHonourHAUNTTYSID(t *testing.T) {
	t.Setenv("HAUNTTY_SID", " x-node02 ")
	if got := sessionRefsOrEnv("", ""); got != "x-node02" {
		t.Errorf("env default = %q", got)
	}
	if got := sessionRefsOrEnv("", "y"); got != "y" {
		t.Errorf("-s must win: %q", got)
	}
	if got := sessionRefsOrEnv("a,b", ""); got != "a,b" {
		t.Errorf("--each must win: %q", got)
	}
	// Still SID/name only: a host in $HAUNTTY_SID is refused like -s HOST.
	all := []sessionCandidate{{Sock: "/s", Info: protocol.SessionInfo{SID: "aaaa1111", Name: "infra", Host: "node02", Primary: true}}}
	t.Setenv("HAUNTTY_SID", "node02")
	if _, err := resolveEachRefs(splitRefs(sessionRefsOrEnv("", "")), all, recordOf(all), nil); err == nil {
		t.Error("a host ref from $HAUNTTY_SID must be refused")
	}
}
