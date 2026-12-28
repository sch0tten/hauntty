package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The script itself: it is one POSIX sh program that only reads. Every
// command it can run is on the allow-list below; nothing in it redirects to
// a file, and it carries the asked-for names single-quoted.
func TestGuestProbeScriptIsReadOnly(t *testing.T) {
	script := GuestProbeScript(CensusOpts{Kernel: true, Packages: []string{"openssl", "libssl3:amd64"}, Units: []string{"metrics-agent.service"}})
	for _, must := range []string{
		"echo '" + probeHeader + "'", "echo '" + probeEnd + "'",
		"dpkg-query -W -f", "'openssl' 'libssl3:amd64'", "'metrics-agent.service'",
		"systemctl list-units --type=service --state=running --no-legend --plain --no-pager",
		"-p UnitFileState", "podman ps -a --format", "su -s /bin/sh", "/proc/net/$f",
		"podman container inspect --format \"$ITPL\" $i", "docker container inspect --format \"$ITPL\" $i",
	} {
		if !strings.Contains(script, must) {
			t.Errorf("the script lacks %q", must)
		}
	}
	// Nothing is written in the guest: no redirection to a path (only to
	// /dev/null and between descriptors), no file-creating or state-changing
	// command, no package manager verb that installs, no CLI that may
	// self-install.
	// (The kernel query is the script `hauntty kernel --guests` sends; it is
	// embedded verbatim and checked by that verb's own tests. The rules
	// below are checked on everything the probe adds around it.)
	if !strings.Contains(script, KernelShellScript(3, time.Time{})) {
		t.Error("the kernel query is not embedded verbatim")
	}
	code := stripAwkPrograms(GuestProbeScript(CensusOpts{Health: true, Packages: []string{"openssl", "libssl3:amd64"}, Units: []string{"metrics-agent.service"}}))
	for _, l := range strings.Split(code, "\n") {
		for _, redir := range redirTargets(l) {
			if redir != "/dev/null" && !strings.HasPrefix(redir, "&") {
				t.Errorf("the script redirects to %q: %s", redir, strings.TrimSpace(l))
			}
		}
	}
	for _, never := range []string{
		"mktemp", "tee ", "touch ", "mkdir", " rm ", "rm -", " mv ", " cp ", "chmod", "chown", " dd ", "install ",
		"apt-get", "apt ", "yum ", "dnf ", "apk add", "apk update", "pacman -S", "snap ", "lxc ", "lxd",
		"systemctl start", "systemctl stop", "systemctl restart", "systemctl enable", "systemctl disable", "daemon-reload",
		"docker run", "docker exec", "podman run", "podman exec", "podman start", "docker start",
		"kill ", "reboot", "shutdown", "curl ", "wget ",
	} {
		if strings.Contains(code, never) {
			t.Errorf("the script contains %q", never)
		}
	}
	// Without the facets, their sections are not even in the script.
	bare := GuestProbeScript(CensusOpts{})
	for _, absent := range []string{"dpkg-query -W", "rpm -q", "pacman -Q", "#S kernel", "journalctl"} {
		if strings.Contains(bare, absent) {
			t.Errorf("a facet nobody asked for is in the script: %q", absent)
		}
	}
}

// stripAwkPrograms blanks the single-quoted strings of a script (awk and sed
// programs, format strings), so that what remains is shell syntax.
func stripAwkPrograms(script string) string {
	// A ' inside double quotes is a character, not a quote (tr -d "\"'"),
	// and a " inside single quotes is one too.
	var b strings.Builder
	in, dq, esc := false, false, false
	for _, r := range script {
		switch {
		case in:
		case esc:
			esc = false
		case dq && r == '\\':
			esc = true
		case r == '"':
			dq = !dq
		}
		if r == '\'' && !dq {
			in = !in
			b.WriteRune(r)
			continue
		}
		if in && r != '\n' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// redirTargets lists what a shell line redirects output to.
func redirTargets(line string) []string {
	var out []string
	for i := 0; i < len(line); i++ {
		if line[i] != '>' {
			continue
		}
		j := i + 1
		if j < len(line) && line[j] == '>' {
			j++
		}
		rest := strings.TrimLeft(line[j:], " ")
		end := strings.IndexAny(rest, " ;)|")
		if end < 0 {
			end = len(rest)
		}
		if end > 0 {
			out = append(out, rest[:end])
		}
	}
	return out
}

// The script runs under real POSIX shells and its reply parses — whatever
// the machine: here it is whichever sh this test runs on (dash where it is
// installed, too).
func TestGuestProbeScriptRunsUnderSh(t *testing.T) {
	t.Parallel()
	script := GuestProbeScript(CensusOpts{Kernel: true, Packages: []string{"openssl"}, Units: []string{"ssh.service"}})
	shells := []string{"sh"}
	if _, err := exec.LookPath("dash"); err == nil {
		shells = append(shells, "dash")
	}
	if _, err := exec.LookPath("busybox"); err == nil {
		shells = append(shells, "busybox")
	}
	for _, sh := range shells {
		args := []string{"-c", script}
		if sh == "busybox" {
			args = append([]string{"sh"}, args...)
		}
		cmd := exec.Command(sh, args...)
		cmd.Env = append(os.Environ(), "PATH="+os.Getenv("PATH"))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: the script failed: %v", sh, err)
		}
		p, err := parseProbe(string(out))
		if err != nil {
			t.Fatalf("%s: the script's own reply does not parse: %v\n%s", sh, err, out)
		}
		for _, name := range []string{"facts", "passwd", "ports", "ctr", "vms", "k8s", "kernel"} {
			if p.sec(name) == nil {
				t.Errorf("%s: no %q section", sh, name)
			}
		}
		inv := probeCensus(p, CensusOpts{Kernel: true, Packages: []string{"openssl"}, Units: []string{"ssh.service"}}, nil)
		if inv.Hostname == "" || inv.OS == nil || inv.OS.Kernel == "" || inv.OS.Arch == "" {
			t.Errorf("%s: facts of this machine = host %q os %+v", sh, inv.Hostname, inv.OS)
		}
		for _, s := range inv.Sources {
			if s.Source != shellSource {
				t.Errorf("%s: source %+v not marked shell", sh, s)
			}
		}
	}
}

// Whatever the transport does, the probe script itself is ASCII-only, for
// every combination of options — and so is every other script hauntty
// hands to a guest's shell.
func TestScriptsSentToGuestsAreASCII(t *testing.T) {
	ascii := func(name, script string) {
		t.Helper()
		for i, r := range script {
			if r >= 0x80 {
				start := i - 40
				if start < 0 {
					start = 0
				}
				t.Errorf("%s: non-ASCII rune %q at byte %d: …%s…", name, r, i, script[start:i+4])
				return
			}
		}
	}
	for _, kernel := range []bool{false, true} {
		for _, pkgs := range [][]string{nil, {"openssl", "libssl3:amd64"}} {
			for _, units := range [][]string{nil, {"metrics-agent.service", "getty@tty1.service"}} {
				for _, health := range []string{"", "health", "health-no-gpu"} {
					o := CensusOpts{Kernel: kernel, Packages: pkgs, Units: units, Health: health != "", NoGPUs: health == "health-no-gpu"}
					ascii(fmt.Sprintf("probe script kernel=%v pkgs=%d units=%d %s", kernel, len(pkgs), len(units), health), GuestProbeScript(o))
				}
			}
		}
	}
	ascii("kernel shell query", KernelShellScript(3, time.Time{}))
	ascii("container facts", ctrShFuncs([]string{"openssl"}))
	ascii("k8s probe", guestK8sProbe())
	ascii("guest trust functions", GuestTrustFuncs([]string{strings.Repeat("a", 64)}))
	ascii("guest binary probe", guestHaunttyProbe(nil))
	ascii("guest census command", GuestBinCommand(nil, &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustRoot},
		"inventory --self --json --kernel --pkg 'openssl' --unit 'x.service'"))
	// The bullet systemd may print is still recognised — by its bytes.
	if !strings.Contains(GuestProbeScript(CensusOpts{}), `"\342\227\217"`) {
		t.Error("the script no longer matches the list-units bullet")
	}
}

// The bullet line, as a guest's awk reads it: the unit name is taken whether
// or not systemd printed a marker before it.
func TestProbeFirstFieldHandlesTheBullet(t *testing.T) {
	if _, err := exec.LookPath("awk"); err != nil {
		t.Skip("no awk")
	}
	cmd := exec.Command("awk", `{ if ($1 == "\342\227\217" || $1 == "*") print $2; else print $1 }`)
	cmd.Stdin = strings.NewReader("● logrotate.service loaded failed failed Rotate\n* data.mount loaded failed failed /data\nssh.service loaded active running OpenSSH\n")
	out, err := cmd.Output()
	if err != nil || string(out) != "logrotate.service\ndata.mount\nssh.service\n" {
		t.Errorf("awk first field = %q, %v", out, err)
	}
}
