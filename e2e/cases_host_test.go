//go:build e2e

package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/e2e/estate"
)

// maxTransfer is protocol.MaxTransferBytes (16 MiB), restated here on
// purpose: the suite checks the documented number, not the constant.
const maxTransfer = 16 << 20

// FileResult is the `push --json` / `pull --json` object.
type FileResult struct {
	Op     string `json:"op"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Mode   string `json:"mode"`
	SHA256 string `json:"sha256"`
	Local  string `json:"local"`
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (c *C) transfer(args ...string) FileResult {
	r := c.ok(c.h(append(args, "--json")...))
	var f FileResult
	c.oneJSON(r.Out, &f)
	return f
}

// remoteStat is "mode size sha256" of a file on a node, through the session.
func (c *C) remoteStat(session, path string) string {
	out := c.sh(session, fmt.Sprintf(`echo "$(stat -c '%%a %%s' %s) $(sha256sum < %s | cut -d' ' -f1)"`, path, path))
	if len(out) != 1 {
		c.Fatalf("stat of %s printed %q", path, out)
	}
	return out[0]
}

func localMode(c *C, path string) string {
	st, err := os.Stat(path)
	if err != nil {
		c.Fatalf("stat %s: %v", path, err)
	}
	return fmt.Sprintf("%04o", st.Mode().Perm())
}

// transfer/push-pull-roundtrip: a file goes out and comes back byte for
// byte, and every party reports the same sha256.
func caseTransferRoundtrip(c *C) {
	c.done(c.execJSON("-s", c.S(), "rm -rf /tmp/e2e-xfer && mkdir /tmp/e2e-xfer && cd /tmp/e2e-xfer"), 0)
	data := []byte(randHex(2048)) // 4096 bytes
	local := c.writeLocal("blob.bin", data, 0o640)

	f := c.transfer("push", local, c.S()+":/tmp/e2e-xfer/blob.bin")
	c.eq("push result", f, FileResult{Op: "pushed", Path: "/tmp/e2e-xfer/blob.bin", Size: 4096, Mode: "0640", SHA256: sha(data), Local: local})
	c.eq("on the node (mode size sha256)", c.remoteStat(c.S(), "/tmp/e2e-xfer/blob.bin"), "640 4096 "+sha(data))

	_ = os.Remove("/work/back.bin")
	f = c.transfer("pull", c.S()+":/tmp/e2e-xfer/blob.bin", "/work/back.bin")
	c.eq("pull result", f, FileResult{Op: "pulled", Path: "/tmp/e2e-xfer/blob.bin", Size: 4096, Mode: "0640", SHA256: sha(data), Local: "/work/back.bin"})
	back, err := os.ReadFile("/work/back.bin")
	c.truef(err == nil && bytes.Equal(back, data), "pulled file differs from the pushed one (err %v)", err)
	c.eq("pulled file mode", localMode(c, "/work/back.bin"), "0640")

	// A relative remote path resolves against the SESSION's cwd; a trailing
	// slash keeps the local name; -s names the session when the path has no ref.
	f = c.transfer("push", local, c.S()+":relative.bin")
	c.eq("relative path", f.Path, "/tmp/e2e-xfer/relative.bin")
	f = c.transfer("push", local, c.S()+":/tmp/e2e-xfer/")
	c.eq("trailing slash", f.Path, "/tmp/e2e-xfer/blob.bin")
	f = c.transfer("push", local, "/tmp/e2e-xfer/by-flag.bin", "-s", c.S())
	c.eq("-s form", f.Path, "/tmp/e2e-xfer/by-flag.bin")
	c.eq("files on the node", c.sh(c.S(), "ls /tmp/e2e-xfer"), []string{"blob.bin", "by-flag.bin", "relative.bin"})

	// Nothing is created for a path that cannot be written, and no temp file
	// is left behind (the write is temp + rename).
	r := c.h("push", local, c.S()+":/srv/estate/not-allowed.bin")
	c.truef(r.Code != 0, "push into a root-owned directory exited 0")
	r = c.h("pull", c.S()+":/tmp/e2e-xfer/missing.bin", "/work/missing.bin")
	c.truef(r.Code != 0, "pull of a missing file exited 0")
	if _, err := os.Stat("/work/missing.bin"); err == nil {
		c.Errorf("a failed pull left a local file")
	}
	c.eq("files on the node after the refusals", c.sh(c.S(), "ls -A /tmp/e2e-xfer; ls -A /srv/estate"),
		[]string{"blob.bin", "by-flag.bin", "relative.bin", "app.conf", "deploy.sh", "node.id", "secret.key"})
}

// transfer/mode-preservation: a new file takes the local mode, an overwrite
// keeps the remote file's, --mode overrides both.
func caseTransferModes(c *C) {
	one := c.writeLocal("mode-a.txt", []byte("first\n"), 0o640)
	two := c.writeLocal("mode-b.txt", []byte("second, longer\n"), 0o644)
	dst := "/tmp/e2e-xfer/mode.txt"

	f := c.transfer("push", one, c.S()+":"+dst)
	c.eq("new file: the local mode", f.Mode, "0640")
	c.done(c.execJSON("-s", c.S(), "chmod 0600 "+dst), 0)

	f = c.transfer("push", two, c.S()+":"+dst)
	c.eq("overwrite: the remote mode is kept", f.Mode, "0600")
	c.eq("on the node", c.remoteStat(c.S(), dst), "600 15 "+sha([]byte("second, longer\n")))

	f = c.transfer("push", one, c.S()+":"+dst, "--mode", "0755")
	c.eq("--mode", f.Mode, "0755")
	c.eq("on the node", c.remoteStat(c.S(), dst), "755 6 "+sha([]byte("first\n")))

	_ = os.Remove("/work/mode-back.txt")
	f = c.transfer("pull", c.S()+":"+dst, "/work/mode-back.txt")
	c.eq("pull reports the mode", f.Mode, "0755")
	c.eq("pull applies the mode", localMode(c, "/work/mode-back.txt"), "0755")

	bad := c.h("push", one, c.S()+":"+dst, "--mode", "rwx")
	c.truef(bad.Code != 0, "--mode rwx exited 0")
}

// transfer/size-cap: 16 MiB is the limit in both directions; one byte more
// is refused with a message that names the right tool.
func caseTransferCap(c *C) {
	n := c.first()
	daemon := c.daemonPIDs(n)
	exact := make([]byte, maxTransfer)
	copy(exact, randHex(64))
	exactPath := c.writeLocal("exact.bin", exact, 0o644)
	overPath := c.writeLocal("over.bin", append(exact, 'x'), 0o644)

	f := c.transfer("push", exactPath, c.S()+":/tmp/e2e-xfer/exact.bin")
	c.eq("16 MiB push size", f.Size, int64(maxTransfer))
	c.eq("16 MiB push sha256", f.SHA256, sha(exact))
	c.eq("on the node", c.remoteStat(c.S(), "/tmp/e2e-xfer/exact.bin"), fmt.Sprintf("644 %d %s", maxTransfer, sha(exact)))

	r := c.h("push", overPath, c.S()+":/tmp/e2e-xfer/over.bin")
	c.eq("16 MiB + 1 push: exit code", r.Code, 1)
	c.contains("push refusal", r.Err, "scp/rsync")
	c.contains("push refusal names the limit", r.Err, fmt.Sprint(maxTransfer))
	c.eq("nothing written by the refused push", c.sh(c.S(), "ls /tmp/e2e-xfer/over.bin 2>/dev/null | wc -l"), []string{"0"})

	// The other direction is the daemon's refusal.
	c.done(c.execJSON("-s", c.S(), fmt.Sprintf("truncate -s %d /tmp/e2e-xfer/over-remote.bin", maxTransfer+1)), 0)
	_ = os.Remove("/work/over-back.bin")
	r = c.h("pull", c.S()+":/tmp/e2e-xfer/over-remote.bin", "/work/over-back.bin")
	c.eq("16 MiB + 1 pull: exit code", r.Code, 1)
	c.contains("pull refusal", r.Err, "scp/rsync")
	if _, err := os.Stat("/work/over-back.bin"); err == nil {
		c.Errorf("the refused pull left a local file")
	}

	_ = os.Remove("/work/exact-back.bin")
	f = c.transfer("pull", c.S()+":/tmp/e2e-xfer/exact.bin", "/work/exact-back.bin")
	c.eq("16 MiB pull sha256", f.SHA256, sha(exact))
	back, _ := os.ReadFile("/work/exact-back.bin")
	c.truef(bytes.Equal(back, exact), "16 MiB file came back different")

	c.eq("daemon untouched", c.daemonPIDs(n), daemon)
	c.done(c.execJSON("-s", c.S(), "cd; rm -rf /tmp/e2e-xfer"), 0)
	for _, p := range []string{exactPath, overPath, "/work/exact-back.bin"} {
		_ = os.Remove(p)
	}
}

// transfer/estate-files: every generated file is pulled and compared with
// the key; the root-only one is refused, and --sudo reads it only where the
// node has passwordless sudo.
func caseTransferEstateFiles(c *C) {
	for _, n := range c.est.Nodes {
		s := c.session[n.Name]
		dir := "/work/pull-" + n.Name
		_ = os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			c.Fatalf("mkdir: %v", err)
		}
		for _, f := range n.Files {
			base := f.Path[strings.LastIndexByte(f.Path, '/')+1:]
			if f.Owner != estate.User {
				r := c.h("pull", s+":"+f.Path, dir+"/"+base)
				c.eq(n.Name+" "+base+" without --sudo: exit code", r.Code, 1)
				c.contains(n.Name+" "+base+" without --sudo", r.Err, "permission denied")

				r = c.h("pull", s+":"+f.Path, dir+"/"+base, "--sudo", "--json")
				if !n.Expect.SecretPullSudo {
					c.eq(n.Name+" "+base+" --sudo on a node without sudo: exit code", r.Code, 1)
					if _, err := os.Stat(dir + "/" + base); err == nil {
						c.Errorf("%s: a refused pull left %s behind", n.Name, base)
					}
					continue
				}
				c.ok(r)
				var got FileResult
				c.oneJSON(r.Out, &got)
				c.eq(n.Name+" "+base+" --sudo sha256", got.SHA256, f.SHA256)
				c.eq(n.Name+" "+base+" local copy mode", localMode(c, dir+"/"+base), "0600")
				continue
			}
			got := c.transfer("pull", s+":"+f.Path, dir+"/")
			c.eq(n.Name+" "+base, got, FileResult{Op: "pulled", Path: f.Path, Size: int64(f.Size), Mode: f.Mode, SHA256: f.SHA256, Local: dir + "/" + base})
			body, err := os.ReadFile(dir + "/" + base)
			c.truef(err == nil && string(body) == f.Content, "%s: %s content differs from the key (err %v)", n.Name, base, err)
		}
	}
}

// Health is the part of `health --json` the suite reads.
type Health struct {
	Hostname string    `json:"hostname"`
	UptimeS  float64   `json:"uptime_s"`
	NumCPU   int       `json:"num_cpu"`
	LoadAvg  []float64 `json:"loadavg"`
	Pressure *struct {
		CPU    map[string]float64 `json:"cpu"`
		Memory map[string]float64 `json:"memory"`
		IO     map[string]float64 `json:"io"`
	} `json:"pressure"`
	Memory struct {
		TotalKB     int64 `json:"total_kb"`
		AvailableKB int64 `json:"available_kb"`
	} `json:"memory"`
	GPUs    []json.RawMessage `json:"gpus"`
	GPUNote string            `json:"gpu_note"`
}

// health/json: each node reports itself, and the numbers that have one true
// value (hostname, CPU count, total memory) match the node's own /proc.
func caseHealth(c *C) {
	for _, n := range c.est.Nodes {
		s := c.session[n.Name]
		r := c.ok(c.h("health", "-s", s, "--json"))
		var h Health
		c.oneJSON(r.Out, &h)
		truth := c.sh(s, `grep -c ^processor /proc/cpuinfo; awk '/^MemTotal:/{print $2}' /proc/meminfo; test -r /proc/pressure/cpu && echo psi || echo nopsi`)
		if len(truth) != 3 {
			c.Fatalf("%s: ground truth %q", n.Name, truth)
		}
		c.eq(n.Name+" hostname", h.Hostname, n.Name)
		c.eq(n.Name+" num_cpu", fmt.Sprint(h.NumCPU), truth[0])
		c.eq(n.Name+" memory.total_kb", fmt.Sprint(h.Memory.TotalKB), truth[1])
		c.truef(h.Memory.AvailableKB > 0 && h.Memory.AvailableKB <= h.Memory.TotalKB, "%s: available_kb %d of %d", n.Name, h.Memory.AvailableKB, h.Memory.TotalKB)
		c.eq(n.Name+" loadavg entries", len(h.LoadAvg), 3)
		c.truef(h.UptimeS > 0, "%s: uptime_s %v", n.Name, h.UptimeS)
		// PSI is reported exactly when the kernel exposes it.
		c.eq(n.Name+" pressure present", h.Pressure != nil, truth[2] == "psi")
		if h.Pressure != nil {
			_, ok := h.Pressure.CPU["some_avg10"]
			c.truef(ok, "%s: pressure.cpu has no some_avg10", n.Name)
		}
		// No GPU in the estate: an empty list plus the reason, not silence.
		c.eq(n.Name+" gpus", len(h.GPUs), 0)
		c.truef(h.GPUNote != "", "%s: no gpu_note explaining the absent GPU telemetry", n.Name)
	}

	r := c.ok(c.h("capabilities", "-s", c.S(), "--json"))
	var caps struct {
		Host      bool `json:"host_telemetry"`
		Inventory bool `json:"inventory"`
		GPU       bool `json:"gpu_telemetry"`
	}
	c.oneJSON(r.Out, &caps)
	c.truef(caps.Host && caps.Inventory && !caps.GPU, "capabilities: %s", r.Out)
}

// Inventory is the part of `inventory --json` the suite reads.
type Inventory struct {
	Hostname  string `json:"hostname"`
	MachineID string `json:"machine_id"`
	TakenAt   string `json:"taken_at"`
	Access    struct {
		Root bool   `json:"root"`
		Sudo string `json:"sudo"`
	} `json:"access"`
	VMs        []json.RawMessage `json:"vms"`
	Containers []json.RawMessage `json:"containers"`
	Units      []json.RawMessage `json:"units"`
	Ports      []Port            `json:"ports"`
	Sources    []struct {
		Area   string `json:"area"`
		Source string `json:"source"`
		Status string `json:"status"`
		Note   string `json:"note"`
	} `json:"sources"`
	Visibility *struct {
		Complete   bool     `json:"complete"`
		BlindSpots []string `json:"blind_spots"`
	} `json:"visibility"`
	Warnings []string `json:"warnings"`
	Via      string   `json:"via"`
	OS       struct {
		ID        string `json:"id"`
		VersionID string `json:"version_id"`
		Pkg       string `json:"pkg"`
	} `json:"os"`
}

type Port struct {
	Proto  string `json:"proto"`
	Addr   string `json:"addr"`
	Port   int    `json:"port"`
	UID    int    `json:"uid"`
	User   string `json:"user"`
	PID    int    `json:"pid"`
	Comm   string `json:"comm"`
	Origin string `json:"origin"`
}

// engineDNSAddr is where Docker's embedded DNS server listens inside every
// container on a user-defined network (random high ports, TCP and UDP). The
// census is right to list those sockets; they belong to the container engine,
// not to the estate, so the comparison with the key sets them aside.
const engineDNSAddr = "127.0.0.11"

// census takes one node's inventory through its session.
func (c *C) census(node string) Inventory {
	r := c.ok(c.h("inventory", "-s", c.session[node], "--json", "--no-save"))
	var inv Inventory
	c.oneJSON(r.Out, &inv)
	return inv
}

func estatePorts(c *C, node string, inv Inventory) []Port {
	var out []Port
	for _, p := range inv.Ports {
		if p.Addr == engineDNSAddr {
			c.Logf("%s: set aside the container engine's DNS listener %s/%s:%d", node, p.Proto, p.Addr, p.Port)
			continue
		}
		out = append(out, p)
	}
	return out
}

// inventory/ports-vs-key: the listening-port census of every node is exactly
// the key's — same sockets, same owners, same processes where the census can
// know them, and nothing for the service that crashed.
func caseInventoryPorts(c *C) {
	for _, n := range c.est.Nodes {
		inv := c.census(n.Name)
		c.eq(n.Name+" hostname", inv.Hostname, n.Name)
		c.eq(n.Name+" machine_id", inv.MachineID, n.MachineID)
		c.eq(n.Name+" via", inv.Via, "daemon")
		c.eq(n.Name+" os", fmt.Sprintf("%s %s %s", inv.OS.ID, inv.OS.VersionID, inv.OS.Pkg), "debian 12 dpkg")
		if t, err := time.Parse(time.RFC3339, inv.TakenAt); err != nil || time.Since(t) > 10*time.Minute || time.Until(t) > time.Minute {
			c.Errorf("%s: taken_at %q is not a recent RFC3339 time", n.Name, inv.TakenAt)
		}
		c.truef(len(inv.VMs) == 0 && len(inv.Containers) == 0 && len(inv.Units) == 0,
			"%s: census reports %d vms, %d containers, %d units on a node that has none", n.Name, len(inv.VMs), len(inv.Containers), len(inv.Units))

		got := map[string]Port{}
		for _, p := range estatePorts(c, n.Name, inv) {
			key := fmt.Sprintf("%s %s:%d", p.Proto, p.Addr, p.Port)
			if _, dup := got[key]; dup {
				c.Errorf("%s: %s listed twice", n.Name, key)
			}
			got[key] = p
		}
		for _, want := range n.Expect.Ports {
			key := fmt.Sprintf("%s %s:%d", want.Proto, want.Addr, want.Port)
			p, ok := got[key]
			if !ok {
				c.Errorf("%s: census is missing %s (%s, user %s)", n.Name, key, want.Comm, want.User)
				continue
			}
			delete(got, key)
			c.eq(n.Name+" "+key+" uid", p.UID, want.UID)
			c.eq(n.Name+" "+key+" user", p.User, want.User)
			if !want.Attributed {
				// What this vantage cannot know must be left empty, never guessed.
				c.truef(p.PID == 0 && p.Comm == "" && p.Origin == "", "%s: %s carries pid %d comm %q origin %q, but a census as %s on a %q-sudo node cannot read that process",
					n.Name, key, p.PID, p.Comm, p.Origin, estate.User, n.Sudo)
				continue
			}
			c.eq(n.Name+" "+key+" comm", p.Comm, want.Comm)
			c.eq(n.Name+" "+key+" origin", p.Origin, want.Origin)
			if c.truef(p.PID > 0, "%s: %s has no pid", n.Name, key) {
				// The pid really is that process, owned by that user.
				// And its cgroup is the one the key's origin rests on.
				truth := c.ssh(n.Name, fmt.Sprintf("cat /proc/%d/comm; stat -c %%u /proc/%d; cut -d: -f3- /proc/%d/cgroup | sort -u", p.PID, p.PID, p.PID))
				c.eq(n.Name+" "+key+" pid on the node", truth.lines(), []string{want.Comm, fmt.Sprint(want.UID), "/"})
			}
		}
		for key, p := range got {
			c.Errorf("%s: census lists %s (uid %d, comm %q), which the estate does not define", n.Name, key, p.UID, p.Comm)
		}
		crashed := n.Crashed()
		for _, p := range inv.Ports {
			c.truef(p.Port != crashed.Port, "%s: port %d of the crashed service %s is listed as listening", n.Name, crashed.Port, crashed.Name)
		}
	}
}

// inventory/visibility-honest: what the census could not read is part of the
// expected result. access, the per-area sources and visibility must say
// exactly what the node's flavor implies — including complete=false with the
// named blind spot on the nodes that have a Docker socket `ops` cannot open.
func caseInventoryVisibility(c *C) {
	var blind []string
	for _, n := range c.est.Nodes {
		inv := c.census(n.Name)
		x := n.Expect
		c.eq(n.Name+" access.root", inv.Access.Root, x.AccessRoot)
		c.eq(n.Name+" access.sudo", inv.Access.Sudo, x.AccessSudo)

		status := map[string]string{}
		for _, s := range inv.Sources {
			status[s.Area] = s.Status
			if s.Area == "ports" {
				c.eq(n.Name+" ports status", s.Status, "ok")
				c.eq(n.Name+" ports source", s.Source, x.PortsSource)
				// The note has to agree with the rows of this very census.
				// The key cannot say it: under docker every node has two
				// more listeners (the embedded DNS) that no process in the
				// container holds, and they count.
				unattributed := 0
				for _, p := range inv.Ports {
					if p.PID == 0 {
						unattributed++
					}
				}
				switch {
				case x.AccessSudo != "ok":
					c.eq(n.Name+" ports note", s.Note, x.PortsNote)
				case unattributed == 0:
					c.eq(n.Name+" ports note", s.Note, "")
				default:
					c.eq(n.Name+" ports note", s.Note, fmt.Sprintf("%d of %d listener(s) not attributed to a process (ss could not read them)", unattributed, len(inv.Ports)))
				}
			}
		}
		c.truef(status["ports"] != "", "%s: no `ports` source", n.Name)
		expected := map[string]bool{"ports": true}
		for _, a := range x.AbsentAreas {
			expected[a] = true
			c.eq(n.Name+" source "+a, status[a], "absent")
		}
		for _, a := range x.DeniedAreas {
			expected[a] = true
			c.eq(n.Name+" source "+a, status[a], "denied")
		}
		// An area this suite does not know yet may appear in a later build;
		// it must then say "absent" — anything else is a claim about the
		// estate that the key does not back.
		for a, st := range status {
			if !expected[a] && st != "absent" {
				c.Errorf("%s: unexpected source %s with status %q", n.Name, a, st)
			}
		}

		if inv.Visibility == nil {
			c.Errorf("%s: no visibility object", n.Name)
			continue
		}
		v := inv.Visibility
		c.eq(n.Name+" visibility.complete", v.Complete, x.VisibilityComplete)
		c.truef(v.BlindSpots != nil, "%s: blind_spots is null, the contract says always an array", n.Name)
		c.eq(n.Name+" number of blind spots", len(v.BlindSpots), len(x.BlindSpotPrefixes))
		for _, prefix := range x.BlindSpotPrefixes {
			found := false
			for _, b := range v.BlindSpots {
				found = found || strings.HasPrefix(b, prefix)
			}
			c.truef(found, "%s: no blind spot starting %q in %q", n.Name, prefix, v.BlindSpots)
		}
		// Internal consistency, whatever the key says.
		c.eq(n.Name+" complete == no blind spots", v.Complete, len(v.BlindSpots) == 0)
		for _, s := range inv.Sources {
			if s.Status == "denied" || s.Status == "error" || s.Status == "detected" || s.Status == "unsupported" {
				named := false
				for _, b := range v.BlindSpots {
					named = named || strings.HasPrefix(b, s.Area+":")
				}
				c.truef(named, "%s: source %s is %q but no blind spot names it", n.Name, s.Area, s.Status)
			}
		}
		c.eq(n.Name+" warnings", len(inv.Warnings), 0)
		if !v.Complete {
			blind = append(blind, n.Name)
		}
	}
	want := append([]string{}, c.est.Answers.BlindNodes...)
	sort.Strings(want)
	sort.Strings(blind)
	if blind == nil {
		blind = []string{}
	}
	c.eq("nodes whose census is not complete", blind, want)
}

// inventory/attribution-gap-is-named: when the census lists a listener
// without its process, it should say that attribution was partial — in the
// ports source note, a warning or a blind spot. It does on a node with no
// sudo ("own processes only"), and on a node where `sudo ss -p` runs but
// cannot read other users' processes (the note counts what is missing).
func caseInventoryGapNamed(c *C) {
	checked := 0
	for _, n := range c.est.Nodes {
		inv := c.census(n.Name)
		var unattributed []string
		for _, p := range estatePorts(c, n.Name, inv) {
			if p.PID == 0 {
				unattributed = append(unattributed, fmt.Sprintf("%s:%d (user %s)", p.Addr, p.Port, p.User))
			}
		}
		if len(unattributed) == 0 {
			continue
		}
		checked++
		said := []string{}
		for _, s := range inv.Sources {
			if s.Area == "ports" && s.Note != "" {
				said = append(said, "sources.ports.note="+s.Note)
			}
		}
		for _, w := range inv.Warnings {
			if strings.Contains(w, "port") {
				said = append(said, "warning="+w)
			}
		}
		if inv.Visibility != nil {
			for _, b := range inv.Visibility.BlindSpots {
				if strings.HasPrefix(b, "ports") {
					said = append(said, "blind_spot="+b)
				}
			}
		}
		c.Logf("%s (sudo %s): unattributed %v; census says %v", n.Name, n.Sudo, unattributed, said)
		c.truef(len(said) > 0, "%s (sudo %s): %d listener(s) have no process (%s) and nothing in sources, warnings or blind_spots says attribution was partial",
			n.Name, n.Sudo, len(unattributed), strings.Join(unattributed, ", "))
	}
	if checked == 0 {
		c.Logf("no node of this estate has a listener the census cannot attribute (that needs at least 2 nodes): nothing to check")
	}
}

// inventory/fleet-flat: one fleet census, one line per entity. The fleet
// questions — which node runs the beacon, which node owns each port — are
// answered by reading those lines, and the answers are the key's.
func caseInventoryFleet(c *C) {
	r := c.h("inventory", "--each", strings.Join(c.sessionNames(), ","), "--flat", "--no-save")
	lines := r.lines()
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "# hauntty census flat v1 ") {
		c.Fatalf("no flat v1 header: %q", clip(r.Out, 200))
	}
	header := lines[0]
	c.contains("header", header, fmt.Sprintf(" machines=%d ", len(c.est.Nodes)))
	c.contains("header", header, fmt.Sprintf(" complete=%t ", len(c.est.Answers.BlindNodes) == 0))
	c.eq("exit code (every target was censused)", r.Code, 0)

	have := map[string]bool{}
	for _, l := range lines {
		have[l] = true
	}
	portNode := map[int]string{}
	beacon := []string{}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 4 || f[1] != "port" || strings.Contains(l, "addrs="+engineDNSAddr) {
			continue
		}
		var port int
		if _, err := fmt.Sscanf(f[2], "tcp/%d", &port); err != nil {
			c.Errorf("unexpected port line %q", l)
			continue
		}
		if port != estate.SSHPort {
			portNode[port] = f[0]
		}
		if f[3] == "e2e-beacon" {
			beacon = append(beacon, f[0])
		}
	}
	c.eq("node running e2e-beacon", beacon, []string{c.est.Answers.BeaconNode})
	c.eq("port -> node, every listening service of the estate", portNode, c.est.Answers.PortToNode)

	for _, n := range c.est.Nodes {
		for _, p := range n.Expect.Ports {
			// The whole line: a key added to port lines changes what this
			// expects, here and in the estate's key, never a prefix match.
			want := fmt.Sprintf("%s port tcp/%d ? addrs=%s user=%s", n.Name, p.Port, p.Addr, p.User)
			if p.Attributed {
				want = fmt.Sprintf("%s port tcp/%d %s addrs=%s user=%s origin=%s", n.Name, p.Port, p.Comm, p.Addr, p.User, p.Origin)
			}
			c.truef(have[want], "flat census has no line %q", want)
		}
		blindLines := 0
		for _, l := range lines {
			if strings.HasPrefix(l, n.Name+" blind ") {
				blindLines++
			}
		}
		c.eq(n.Name+" blind lines", blindLines, len(n.Expect.BlindSpotPrefixes))
		for _, a := range n.Expect.DeniedAreas {
			found := false
			for _, l := range lines {
				found = found || strings.HasPrefix(l, n.Name+" blind "+a+" ")
			}
			c.truef(found, "flat census has no `%s blind %s …` line", n.Name, a)
		}
	}

	host := c.h("inventory", "--each", c.first(), "--flat", "--no-save")
	c.truef(host.Code != 0, "inventory --each with a host ref exited 0")
	c.contains("host ref refusal", host.Err+host.Out, "is a host, not a session")
}
