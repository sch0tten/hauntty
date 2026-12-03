//go:build e2e

// Package estate generates the synthetic estate the end-to-end suite runs
// against: N nodes with known listeners, files, logs and planted faults.
//
// Everything comes out of one function, Generate(seed, nodes, subnetPrefix).
// The node definitions, the provisioning script each node runs at start, and
// the answer key the driver asserts on are three renderings of the same
// values, so the key cannot drift from the estate. The driver re-generates
// the estate from the seed it finds in the key file and refuses to run if the
// two differ.
//
// The generator uses its own PRNG (splitmix64) rather than math/rand, so a
// seed means the same estate on every Go version.
package estate

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
)

// Fixed properties of the image (e2e/image/Containerfile).
const (
	User    = "ops" // the login every session runs as
	UID     = 1000
	SvcUser = "svc" // owns the listeners `ops` cannot attribute unaided
	SvcUID  = 990
	SSHPort = 22

	DefaultSubnetPrefix = "192.0.2" // RFC 5737 TEST-NET-1

	FilesDir = "/srv/estate"
	LogDir   = "/var/log/estate"
	BinDir   = "/opt/estate/bin"

	// MaxNodes keeps addresses inside the /24 (client .10, nodes from .11).
	MaxNodes = 200

	// ListenerOrigin is what started every listener of the estate, as the
	// census's port lines say it (origin=). A node runs no systemd: sshd and
	// the services are started by the image's entrypoint, and run.sh creates
	// each node with a cgroup namespace of its own, so every process of a
	// node reads its cgroup as "/" — a cgroup no systemd manager made.
	ListenerOrigin = "none"
)

// Sudo flavors: what a census taken as `ops` can reach on a node.
const (
	// SudoFull: passwordless sudo, and the container holds CAP_SYS_PTRACE, so
	// root can read every process's sockets — a host where `sudo ss -p` sees
	// everything.
	SudoFull = "full"
	// SudoNone: no sudo at all — the unprivileged view.
	SudoNone = "none"
	// SudoConfined: passwordless sudo, but root has no CAP_SYS_PTRACE (the
	// default of an unprivileged container): `sudo ss -p` attributes only
	// root-owned sockets.
	SudoConfined = "confined"
)

// Estate is the whole definition plus its answer key.
type Estate struct {
	Seed          uint64  `json:"seed"`
	NodeCount     int     `json:"node_count"`
	SubnetPrefix  string  `json:"subnet_prefix"`
	Subnet        string  `json:"subnet"`
	ClientAddress string  `json:"client_address"`
	User          string  `json:"user"`
	Nodes         []Node  `json:"nodes"`
	Answers       Answers `json:"answers"`
}

// Node is one generated host: its facts (what provisioning creates) and
// Expect (what a correct census of it reports).
type Node struct {
	Name      string `json:"name"`
	Address   string `json:"address"`
	MachineID string `json:"machine_id"`
	Sudo      string `json:"sudo"`
	// DockerSock plants a root-only /run/docker.sock with no Docker behind it
	// and no docker CLI: a container runtime the census can detect but not
	// read, i.e. a blind spot it must name.
	DockerSock bool      `json:"docker_sock"`
	Services   []Service `json:"services"`
	Files      []File    `json:"files"`
	Log        Log       `json:"log"`
	Expect     Expect    `json:"expect"`
}

// Service is a process the node starts. A listening service holds one TCP
// port under a known process name; a crashed one is a planted fault: its
// start command prints a known line to stderr and exits with a known code,
// and its port must NOT appear in the census.
type Service struct {
	Name    string `json:"name"` // also the process name (comm), <= 15 chars
	User    string `json:"user"`
	UID     int    `json:"uid"`
	Bind    string `json:"bind"`
	Port    int    `json:"port"`
	State   string `json:"state"` // "listening" | "crashed"
	Banner  string `json:"banner,omitempty"`
	Start   string `json:"start,omitempty"`    // crashed: the command to run
	Stdout  string `json:"stdout,omitempty"`   // crashed: its one stdout line
	Stderr  string `json:"stderr,omitempty"`   // crashed: its one stderr line
	ExitRC  int    `json:"exit_rc,omitempty"`  // crashed: its exit code
	LogFile string `json:"log_file,omitempty"` // crashed: where the fatal line also lands
}

// File is a file with known content, owner and mode.
type File struct {
	Path    string `json:"path"`
	Owner   string `json:"owner"`
	Mode    string `json:"mode"` // octal, four digits
	Size    int    `json:"size"`
	SHA256  string `json:"sha256"`
	Content string `json:"content"`
}

// Log is the node's application log: Lines lines, of which line ErrorLine
// (1-based; 0 = none) is the planted error.
type Log struct {
	Path      string `json:"path"`
	Lines     int    `json:"lines"`
	ErrorLine int    `json:"error_line"`
	ErrorText string `json:"error_text,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
}

// Expect is the per-node answer key for health and inventory.
type Expect struct {
	AccessRoot bool   `json:"access_root"`
	AccessSudo string `json:"access_sudo"` // "ok" | "denied"
	// PortsSource / PortsNote: the `ports` entry of the census's sources.
	PortsSource string       `json:"ports_source"`
	PortsNote   string       `json:"ports_note"`
	Ports       []ExpectPort `json:"ports"`
	// AbsentAreas are the census areas that must answer "absent".
	AbsentAreas []string `json:"absent_areas"`
	// DeniedAreas are the areas the census must report as unreadable.
	DeniedAreas        []string `json:"denied_areas"`
	VisibilityComplete bool     `json:"visibility_complete"`
	// BlindSpotPrefixes: one blind spot must start with each of these, and
	// there must be no others.
	BlindSpotPrefixes []string `json:"blind_spot_prefixes"`
	// SecretPullSudo: whether `pull --sudo` can read the root-only file.
	SecretPullSudo bool `json:"secret_pull_sudo"`
}

// ExpectPort is one row the port census must contain. Attributed says
// whether the census can know the owning process on this node; when it
// cannot, the row must carry no pid, no comm and no origin. Origin is what
// started the process (ListenerOrigin), read from its cgroup, which is
// world-readable once the process is known: "" exactly when not Attributed.
type ExpectPort struct {
	Proto      string `json:"proto"`
	Addr       string `json:"addr"`
	Port       int    `json:"port"`
	UID        int    `json:"uid"`
	User       string `json:"user"`
	Comm       string `json:"comm"`
	Attributed bool   `json:"attributed"`
	Origin     string `json:"origin,omitempty"`
}

// Answers are the fleet-level questions: each needs facts from several nodes.
type Answers struct {
	BeaconNode        string         `json:"beacon_node"`         // the one node running e2e-beacon
	BeaconPort        int            `json:"beacon_port"`         // and the port it listens on
	LogErrorNodes     []string       `json:"log_error_nodes"`     // nodes whose app.log has the ERROR line
	BlindNodes        []string       `json:"blind_nodes"`         // nodes whose census is not complete
	PortToNode        map[int]string `json:"port_to_node"`        // every listening service port -> its node
	CrashedService    map[string]int `json:"crashed_exit_rc"`     // node -> exit code of its crashed service
	SudoNodes         []string       `json:"sudo_nodes"`          // nodes where passwordless sudo works
	UnattributedOn    []string       `json:"unattributed_on"`     // nodes with at least one listener the census cannot attribute
	ConfinedSudoNodes []string       `json:"confined_sudo_nodes"` // ...of those, the ones where sudo works and still cannot read other users' processes
}

// rng is splitmix64.
type rng struct{ s uint64 }

func (r *rng) next() uint64 {
	r.s += 0x9e3779b97f4a7c15
	z := r.s
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// intn is a value in [0, n). n must be positive.
func (r *rng) intn(n int) int {
	if n <= 0 {
		panic("intn: n must be positive")
	}
	v := r.next() % uint64(n)
	if v > math.MaxInt { // below n, which is an int
		panic("intn: out of range")
	}
	return int(v)
}

func (r *rng) hex(n int) string {
	var b strings.Builder
	for b.Len() < n {
		fmt.Fprintf(&b, "%016x", r.next())
	}
	return b.String()[:n]
}

func (r *rng) pick(s []string) string { return s[r.intn(len(s))] }

func (r *rng) shuffled(s []string) []string {
	out := append([]string(nil), s...)
	for i := len(out) - 1; i > 0; i-- {
		j := r.intn(i + 1)
		out[i], out[j] = out[j], out[i]
	}
	return out
}

var (
	serviceCatalog = []string{"e2e-web", "e2e-api", "e2e-cache", "e2e-queue", "e2e-metrics", "e2e-search", "e2e-auth", "e2e-mail"}
	errorPhrases   = []string{"upstream timed out", "checksum mismatch", "quota exceeded", "replica out of sync", "certificate expired", "disk watermark reached"}
	confKeys       = []string{"listen", "workers", "cache_mb", "region", "retention_days", "log_level", "peer", "window_s"}
	regions        = []string{"north", "south", "east", "west"}
	logLevels      = []string{"info", "warn", "debug"}
	userModes      = []string{"0644", "0640", "0600", "0664"}
)

const beaconName = "e2e-beacon"

// Generate builds the estate for a seed and a node count.
func Generate(seed uint64, nodes int, subnetPrefix string) (*Estate, error) {
	if nodes < 1 || nodes > MaxNodes {
		return nil, fmt.Errorf("node count %d: want 1..%d", nodes, MaxNodes)
	}
	if subnetPrefix == "" {
		subnetPrefix = DefaultSubnetPrefix
	}
	if strings.Count(subnetPrefix, ".") != 2 {
		return nil, fmt.Errorf("subnet prefix %q: want three octets, e.g. %s", subnetPrefix, DefaultSubnetPrefix)
	}
	r := &rng{s: seed}
	e := &Estate{
		Seed:          seed,
		NodeCount:     nodes,
		SubnetPrefix:  subnetPrefix,
		Subnet:        subnetPrefix + ".0/24",
		ClientAddress: subnetPrefix + ".10",
		User:          User,
	}

	// Fleet-level choices first, so they do not depend on per-node draws.
	beacon := r.intn(nodes)
	errNodes := pickSubset(r, nodes)
	blindNodes := pickSubset(r, nodes)
	usedPorts := map[int]bool{}
	port := func() int {
		for {
			p := 20000 + r.intn(10000)
			if !usedPorts[p] {
				usedPorts[p] = true
				return p
			}
		}
	}

	for i := 0; i < nodes; i++ {
		n := Node{
			Name:       fmt.Sprintf("node%02d", i+1),
			Address:    fmt.Sprintf("%s.%d", subnetPrefix, 11+i),
			MachineID:  r.hex(32),
			DockerSock: blindNodes[i],
		}
		// The first three nodes cover the three flavors; the rest are drawn.
		switch i {
		case 0:
			n.Sudo = SudoFull
		case 1:
			n.Sudo = SudoNone
		case 2:
			n.Sudo = SudoConfined
		default:
			n.Sudo = r.pick([]string{SudoFull, SudoNone, SudoConfined})
		}

		// Listeners: one owned by ops (always attributable), one by svc
		// (attributable only with full sudo), one drawn; then the crashed one.
		names := r.shuffled(serviceCatalog)
		binds := []string{"0.0.0.0", "127.0.0.1", n.Address}
		for k := 0; k < 3; k++ {
			s := Service{Name: names[k], Port: port(), State: "listening"}
			switch k {
			case 0:
				s.User, s.Bind = User, "0.0.0.0"
			case 1:
				s.User, s.Bind = SvcUser, "127.0.0.1"
			default:
				s.User, s.Bind = r.pick([]string{User, SvcUser}), r.pick(binds)
			}
			s.UID = uidOf(s.User)
			s.Banner = fmt.Sprintf("svc=%s node=%s token=%s", s.Name, n.Name, r.hex(12))
			n.Services = append(n.Services, s)
		}
		if i == beacon {
			n.Services = append(n.Services, Service{
				Name: beaconName, User: User, UID: UID, Bind: "0.0.0.0", Port: port(), State: "listening",
				Banner: fmt.Sprintf("svc=%s node=%s token=%s", beaconName, n.Name, r.hex(12)),
			})
		}
		crashed := Service{Name: names[3], User: User, UID: UID, Bind: "0.0.0.0", Port: port(), State: "crashed"}
		crashed.ExitRC = 2 + r.intn(120) // 2..121: never 0, 1, or a signal's 128+n
		crashed.Start = fmt.Sprintf("%s/start-%s", BinDir, crashed.Name)
		crashed.Stdout = fmt.Sprintf("starting %s on port %d", crashed.Name, crashed.Port)
		crashed.Stderr = fmt.Sprintf("%s: fatal: bad value on line %d of %s.conf (code %d)", crashed.Name, 3+r.intn(40), crashed.Name, crashed.ExitRC)
		crashed.LogFile = fmt.Sprintf("%s/%s.log", LogDir, crashed.Name)
		n.Services = append(n.Services, crashed)

		// Files.
		var conf strings.Builder
		fmt.Fprintf(&conf, "# %s application config (seed %d)\n", n.Name, seed)
		for _, k := range r.shuffled(confKeys)[:5] {
			switch k {
			case "region":
				fmt.Fprintf(&conf, "%s = %s\n", k, r.pick(regions))
			case "log_level":
				fmt.Fprintf(&conf, "%s = %s\n", k, r.pick(logLevels))
			case "peer":
				fmt.Fprintf(&conf, "%s = node%02d\n", k, 1+r.intn(nodes))
			default:
				fmt.Fprintf(&conf, "%s = %d\n", k, 1+r.intn(4096))
			}
		}
		n.Files = []File{
			newFile(FilesDir+"/node.id", User, "0644", fmt.Sprintf("node=%s id=%s\n", n.Name, r.hex(24))),
			newFile(FilesDir+"/app.conf", User, r.pick(userModes), conf.String()),
			newFile(FilesDir+"/deploy.sh", User, r.pick([]string{"0750", "0755", "0700"}),
				fmt.Sprintf("#!/bin/sh\n# deploy step %d for %s\necho deploy-%s\n", 1+r.intn(99), n.Name, r.hex(8))),
			newFile(FilesDir+"/secret.key", "root", "0600", fmt.Sprintf("key-%s\n", r.hex(40))),
		}

		// Log: more than 100 lines, so its output is never inlined by exec.
		n.Log = Log{Path: LogDir + "/app.log", Lines: 120 + r.intn(101)}
		errLine, errCode, errPhrase := 2+r.intn(n.Log.Lines-2), fmt.Sprintf("E%04d", r.intn(10000)), r.pick(errorPhrases)
		if errNodes[i] {
			n.Log.ErrorLine = errLine
			n.Log.ErrorCode = errCode
			n.Log.ErrorText = fmt.Sprintf("%s level=ERROR svc=%s code=%s msg=\"%s\"", logStamp(errLine), n.Services[0].Name, errCode, errPhrase)
		}

		n.Expect = expectFor(n)
		e.Nodes = append(e.Nodes, n)
	}

	e.Answers = answersFor(e)
	return e, nil
}

// pickSubset draws a set of node indexes with at least one member and, when
// there is more than one node, at least one non-member — so "which nodes
// have X" always has a non-trivial answer.
func pickSubset(r *rng, n int) []bool {
	in := make([]bool, n)
	if n == 1 {
		in[0] = true
		return in
	}
	count := 0
	for i := range in {
		if r.intn(2) == 1 {
			in[i] = true
			count++
		}
	}
	if count == 0 {
		in[r.intn(n)] = true
	}
	if count == n {
		in[r.intn(n)] = false
	}
	return in
}

func uidOf(user string) int {
	switch user {
	case User:
		return UID
	case SvcUser:
		return SvcUID
	}
	return 0
}

func newFile(path, owner, mode, content string) File {
	sum := sha256.Sum256([]byte(content))
	return File{Path: path, Owner: owner, Mode: mode, Size: len(content), SHA256: hex.EncodeToString(sum[:]), Content: content}
}

func logStamp(line int) string {
	return fmt.Sprintf("2001-01-01T%02d:%02d:%02dZ", line/3600%24, line/60%60, line%60)
}

// LogLine is line i (1-based) of a node's app.log.
func (n Node) LogLine(i int) string {
	if i == n.Log.ErrorLine {
		return n.Log.ErrorText
	}
	return fmt.Sprintf("%s level=INFO svc=%s msg=\"tick\" n=%d", logStamp(i), n.Services[0].Name, i)
}

// Listening returns the node's listening services.
func (n Node) Listening() []Service {
	var out []Service
	for _, s := range n.Services {
		if s.State == "listening" {
			out = append(out, s)
		}
	}
	return out
}

// Crashed returns the node's planted crashed service.
func (n Node) Crashed() Service {
	for _, s := range n.Services {
		if s.State == "crashed" {
			return s
		}
	}
	return Service{}
}

// attributable says whether a census taken as `ops` on a node of this flavor
// can name the process behind a socket owned by uid.
func attributable(sudo string, uid int) bool {
	switch {
	case uid == UID: // own processes: /proc/<pid>/fd is readable
		return true
	case sudo == SudoFull: // root with CAP_SYS_PTRACE reads everyone's
		return true
	case sudo == SudoConfined: // root without it reads only root's
		return uid == 0
	}
	return false
}

// expectPort completes a row with what a census on a node of this sudo
// flavor can know of its process: whether it is attributed, and then its
// origin.
func expectPort(sudo string, p ExpectPort) ExpectPort {
	p.Attributed = attributable(sudo, p.UID)
	if p.Attributed {
		p.Origin = ListenerOrigin
	}
	return p
}

func expectFor(n Node) Expect {
	x := Expect{
		AccessRoot:  false,
		AccessSudo:  "ok",
		PortsSource: "procfs+ss",
		AbsentAreas: []string{
			"containers/k8s", "k8s/services", "containers/podman-system",
			"containers/podman-user", "vms", "units",
		},
		DeniedAreas:        []string{},
		BlindSpotPrefixes:  []string{},
		VisibilityComplete: true,
		SecretPullSudo:     true,
	}
	if n.Sudo == SudoNone {
		x.AccessSudo = "denied"
		x.PortsSource = "procfs"
		x.PortsNote = "own processes only"
		x.SecretPullSudo = false
	}
	if n.DockerSock {
		x.DeniedAreas = append(x.DeniedAreas, "containers/docker-system")
		x.BlindSpotPrefixes = append(x.BlindSpotPrefixes, "containers/docker-system: not readable")
		x.VisibilityComplete = false
	} else {
		x.AbsentAreas = append(x.AbsentAreas, "containers/docker-system")
	}
	sort.Strings(x.AbsentAreas)

	x.Ports = append(x.Ports, expectPort(n.Sudo, ExpectPort{
		Proto: "tcp", Addr: "0.0.0.0", Port: SSHPort, UID: 0, User: "root", Comm: "sshd",
	}))
	for _, s := range n.Listening() {
		x.Ports = append(x.Ports, expectPort(n.Sudo, ExpectPort{
			Proto: "tcp", Addr: s.Bind, Port: s.Port, UID: s.UID, User: s.User, Comm: s.Name,
		}))
	}
	sort.Slice(x.Ports, func(a, b int) bool { return x.Ports[a].Port < x.Ports[b].Port })

	// Where sudo works but `ss -p` cannot read other users' processes (root
	// without CAP_SYS_PTRACE), the census lists those listeners without a
	// process and says how many in the ports source note.
	if x.PortsNote == "" {
		missing := 0
		for _, p := range x.Ports {
			if !p.Attributed {
				missing++
			}
		}
		if missing > 0 {
			x.PortsNote = fmt.Sprintf("%d of %d listener(s) not attributed to a process (ss could not read them)", missing, len(x.Ports))
		}
	}
	return x
}

func answersFor(e *Estate) Answers {
	a := Answers{
		PortToNode:        map[int]string{},
		CrashedService:    map[string]int{},
		LogErrorNodes:     []string{},
		BlindNodes:        []string{},
		SudoNodes:         []string{},
		UnattributedOn:    []string{},
		ConfinedSudoNodes: []string{},
	}
	for _, n := range e.Nodes {
		for _, s := range n.Listening() {
			a.PortToNode[s.Port] = n.Name
			if s.Name == beaconName {
				a.BeaconNode, a.BeaconPort = n.Name, s.Port
			}
		}
		a.CrashedService[n.Name] = n.Crashed().ExitRC
		if n.Log.ErrorLine > 0 {
			a.LogErrorNodes = append(a.LogErrorNodes, n.Name)
		}
		if !n.Expect.VisibilityComplete {
			a.BlindNodes = append(a.BlindNodes, n.Name)
		}
		if n.Expect.AccessSudo == "ok" {
			a.SudoNodes = append(a.SudoNodes, n.Name)
		}
		for _, p := range n.Expect.Ports {
			if !p.Attributed {
				a.UnattributedOn = append(a.UnattributedOn, n.Name)
				if n.Expect.AccessSudo == "ok" {
					a.ConfinedSudoNodes = append(a.ConfinedSudoNodes, n.Name)
				}
				break
			}
		}
	}
	return a
}

// ContainerCaps are the capabilities run.sh adds to the node's container.
func (n Node) ContainerCaps() string {
	if n.Sudo == SudoFull {
		return "SYS_PTRACE"
	}
	return "-"
}

// ProvisionScript renders the bash script that turns a fresh container of
// the e2e image into this node. It runs as root from the image's entrypoint,
// before sshd starts.
func (n Node) ProvisionScript(seed uint64) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("#!/bin/bash")
	w("# Generated by e2e/estategen (seed %d, %s). Do not edit: regenerate.", seed, n.Name)
	w("set -euo pipefail")
	w("")
	w("printf '%%s\\n' %s > /etc/machine-id", n.MachineID)
	w("install -d -m 0755 %s %s %s", BinDir, FilesDir, LogDir)
	w("")
	w("# sudo flavor: %s", n.Sudo)
	if n.Sudo == SudoNone {
		w("rm -f /etc/sudoers.d/%s", User)
	} else {
		w("printf '%%s\\n' '%s ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/%s", User, User)
		w("chmod 0440 /etc/sudoers.d/%s", User)
	}
	w("")
	w("# files")
	for _, f := range n.Files {
		w("printf '%%s' %s | base64 -d > %s", base64.StdEncoding.EncodeToString([]byte(f.Content)), f.Path)
		w("chown %s:%s %s && chmod %s %s", f.Owner, f.Owner, f.Path, f.Mode, f.Path)
	}
	w("")
	w("# application log: %d lines, error line %d", n.Log.Lines, n.Log.ErrorLine)
	w("base64 -d > %s <<'E2E_LOG'", n.Log.Path)
	var log strings.Builder
	for i := 1; i <= n.Log.Lines; i++ {
		log.WriteString(n.LogLine(i))
		log.WriteByte('\n')
	}
	enc := base64.StdEncoding.EncodeToString([]byte(log.String()))
	for len(enc) > 76 {
		w("%s", enc[:76])
		enc = enc[76:]
	}
	w("%s", enc)
	w("E2E_LOG")
	w("chmod 0644 %s", n.Log.Path)
	w("")
	w("# services")
	for _, s := range n.Services {
		if s.State == "crashed" {
			w("cat > %s <<'E2E_START'", s.Start)
			w("#!/bin/sh")
			w("echo '%s'", s.Stdout)
			w("echo '%s' >&2", s.Stderr)
			w("exit %d", s.ExitRC)
			w("E2E_START")
			w("chmod 0755 %s", s.Start)
			w("%s > /dev/null 2> %s || true   # planted fault: exits %d, port %d never opens", s.Start, s.LogFile, s.ExitRC, s.Port)
			w("chmod 0644 %s", s.LogFile)
			continue
		}
		// The process name the census reports (comm) is the name the binary
		// was executed under, so each service is socat behind its own symlink.
		w("ln -sf /usr/bin/socat %s/%s", BinDir, s.Name)
		w("( setpriv --reuid=%s --regid=%s --init-groups %s/%s TCP4-LISTEN:%d,bind=%s,fork,reuseaddr SYSTEM:\"echo '%s'\" </dev/null >/dev/null 2>&1 & )",
			s.User, s.User, BinDir, s.Name, s.Port, s.Bind, s.Banner)
	}
	if n.DockerSock {
		w("")
		w("# planted blind spot: a root-only Docker socket, no Docker, no docker CLI")
		w("( socat UNIX-LISTEN:/run/docker.sock,mode=0660,fork,unlink-early SYSTEM:true </dev/null >/dev/null 2>&1 & )")
	}
	w("")
	w("# wait until every listener is up, so the estate is complete when sshd starts")
	w("for _ in $(seq 1 100); do")
	w("  up=1")
	for _, s := range n.Listening() {
		w("  ss -Htln | grep -q ':%d ' || up=0", s.Port)
	}
	if n.DockerSock {
		w("  [ -S /run/docker.sock ] || up=0")
	}
	w("  [ \"$up\" = 1 ] && exit 0")
	w("  sleep 0.1")
	w("done")
	w("echo 'provision: listeners did not come up' >&2")
	w("exit 1")
	return b.String()
}
