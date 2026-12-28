package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Native libvirt RPC. go-libvirt speaks the wire protocol in pure Go, so this
// costs no cgo, no libvirt-dev, and no `virsh` binary: nothing of the C
// library is linked. Two things come with it that the CLI cannot give:
// domain UUIDs (names collide across a fleet, UUIDs do not) and the
// qemu-guest-agent RPCs, which have no CLI equivalent fit for moving
// megabytes.

const libvirtDialTimeout = 3 * time.Second

type libvirtSocket struct {
	path     string
	readOnly bool
}

// libvirtSocketPaths in tier order: read-write first, because agent RPCs are
// writes and a read-only connection cannot make them. The -ro sockets are 0666
// on stock hosts, so a daemon whose user is not in the `libvirt` group can
// still enumerate domains — and must say plainly that it cannot reach them.
// Both /run and /var/run are listed for portability; duplicates are collapsed
// by resolving symlinks.
var libvirtSocketPaths = []libvirtSocket{
	{"/run/libvirt/libvirt-sock", false},
	{"/var/run/libvirt/libvirt-sock", false},
	{"/run/libvirt/virtqemud-sock", false},
	{"/var/run/libvirt/virtqemud-sock", false},
	{"/run/libvirt/libvirt-sock-ro", true},
	{"/var/run/libvirt/libvirt-sock-ro", true},
	{"/run/libvirt/virtqemud-sock-ro", true},
	{"/var/run/libvirt/virtqemud-sock-ro", true},
}

// virtConn is a live connection to the local libvirt daemon plus the two facts
// a caller must branch on: which socket answered, and whether it can do more
// than read.
type virtConn struct {
	l        hypervisor
	sock     string
	readOnly bool
	// again opens one more connection of the same kind (same socket, same
	// rights). A guest fan-out asks for it, because libvirtd serves a bounded
	// number of requests at a time on one connection.
	again func() (*virtConn, error)
}

// close ends the connection. Disconnect fails only on a connection that is
// already gone, and nothing more is asked of this one either way.
func (c *virtConn) close() {
	if c != nil && c.l != nil {
		_ = c.l.Disconnect()
	}
}

type unixDialer struct{ path string }

func (d unixDialer) Dial() (net.Conn, error) {
	return net.DialTimeout("unix", d.path, libvirtDialTimeout)
}

// openLibvirt connects to the local libvirt daemon, preferring a socket that
// permits agent commands. The returned error is the last real failure, phrased
// for someone who has to fix it.
func openLibvirt() (*virtConn, error) {
	return openLibvirtAmong(libvirtSocketPaths)
}

// openLibvirtAmong is openLibvirt over a list of sockets in the caller's
// order: the first that answers is the connection.
func openLibvirtAmong(paths []libvirtSocket) (*virtConn, error) {
	var lastErr error
	seen := map[string]bool{}

	for _, s := range paths {
		real := s.path
		if r, err := filepath.EvalSymlinks(s.path); err == nil {
			real = r
		}
		if seen[real] {
			continue
		}
		if _, err := os.Stat(s.path); err != nil {
			// Only "does not exist" is absence. EACCES (a daemon user that
			// cannot traverse /run/libvirt) or any other stat failure means a
			// libvirt may well be there: say so rather than "no hypervisor".
			if !errors.Is(err, os.ErrNotExist) {
				seen[real] = true
				lastErr = fmt.Errorf("%s: %w", s.path, err)
			}
			continue
		}
		seen[real] = true

		c, err := dialLibvirt(s.path, s.readOnly)
		if err != nil {
			lastErr = err
			continue
		}
		return c, nil
	}

	if lastErr != nil {
		return nil, lastErr
	}
	// No socket at all. That is a plain host only if nothing qemu runs here:
	// a hypervisor whose libvirt is stopped (or whose socket lives elsewhere)
	// still has guests, and calling it "absent" would read as 0 of 0 covered.
	if qemuGuestsRunning() {
		return nil, errors.New("libvirt socket missing but qemu guests are running (looked for libvirt-sock / virtqemud-sock under /run and /var/run; is libvirtd/virtqemud stopped?)")
	}
	return nil, fmt.Errorf("%w (looked for libvirt-sock / virtqemud-sock under /run and /var/run)", errLibvirtAbsent)
}

// dialLibvirt opens one connection on a known socket. The connection it
// returns opens its siblings (virtConn.again) on that same socket, so the
// extra connections of a guest fan-out's pool have the rights of the one the
// tier walk settled on.
func dialLibvirt(sockPath string, readOnly bool) (*virtConn, error) {
	l := libvirt.NewWithDialer(unixDialer{sockPath})
	if err := l.ConnectToURI(libvirt.QEMUSystem); err != nil {
		_ = l.Disconnect() // the connect error is the one reported
		return nil, fmt.Errorf("%s: %w", sockPath, err)
	}
	return &virtConn{l: l, sock: sockPath, readOnly: readOnly,
		again: func() (*virtConn, error) { return dialLibvirt(sockPath, readOnly) }}, nil
}

// qemuGuestsRunning says whether this machine runs qemu guests: a process
// whose comm is qemu-system-* or qemu-kvm, or a machine-qemu* scope in
// the cgroup tree. A variable so tests can stand in for a hypervisor.
var qemuGuestsRunning = func() bool {
	for _, pat := range []string{
		"/sys/fs/cgroup/machine.slice/machine-qemu*",
		"/sys/fs/cgroup/*/machine.slice/machine-qemu*",
	} {
		if m, _ := filepath.Glob(pat); len(m) > 0 {
			return true
		}
	}
	dirs, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, d := range dirs {
		b, err := os.ReadFile(d)
		if err != nil {
			continue
		}
		if isQemuComm(strings.TrimSpace(string(b))) {
			return true
		}
	}
	return false
}

func isQemuComm(c string) bool {
	return strings.HasPrefix(c, "qemu-system-") || c == "qemu-kvm"
}

// errLibvirtAbsent means the host runs no libvirt at all — a plain host, not a
// hypervisor whose libvirt failed. Clients match its text, so the text is
// part of the wire contract and does not change.
var errLibvirtAbsent = errors.New("no libvirt socket found")

// source names how this connection read, for the inventory's sources array.
func (c *virtConn) source() string {
	if c.readOnly {
		return "libvirt-ro"
	}
	return "libvirt"
}

// domains lists every domain the host defines, active or not, with the facts
// that make a census diffable: UUID as the fleet-unique key, plus vcpu/memory.
// A per-domain DomainGetInfo failure degrades that one row rather than the run.
func (c *virtConn) domains() ([]protocol.VMInfo, error) {
	doms, _, err := c.l.ConnectListAllDomains(1, 0)
	if err != nil {
		return nil, fmt.Errorf("list domains: %w", err)
	}
	sort.Slice(doms, func(i, j int) bool { return doms[i].Name < doms[j].Name })

	out := make([]protocol.VMInfo, 0, len(doms))
	for _, d := range doms {
		vm := protocol.VMInfo{Name: d.Name, UUID: uuidString(d.UUID), State: "unknown"}
		if state, maxMem, curMem, vcpu, _, err := c.l.DomainGetInfo(d); err == nil {
			vm.State = domainStateString(state)
			vm.VCPU = int(vcpu)
			vm.MemMiB = maxMem / 1024 // libvirt reports KiB
			// The balloon's actual size: what the guest holds right now. A
			// shut-off domain reports its configured current memory.
			vm.CurMiB = curMem / 1024
		}
		out = append(out, vm)
	}
	return out, nil
}

// domainRead is what one domain's definition says the host hands it: the
// host devices of its <hostdev> elements, or why they are not known. Every
// domain the host defines has one, whether it holds a device or not, so
// that "read, and holds none" and "not read" stay two different answers
// (an unread domain is never guest_has_gpu=no).
type domainRead struct {
	uuid, name string
	id         int32    // libvirt's id of the running instance (-1 when it is not running)
	state      string   // domainStateString; "unknown" when libvirt would not say
	pci        []string // host PCI addresses passed through whole
	mdev       []string // mediated-device UUIDs
	unread     string   // "" = the definition was read; else why its host devices are not known
}

const (
	// maxDomainHostdevs bounds the host devices kept of one domain. A
	// definition with more is not cut short, which could drop the one card
	// that matters: it is reported unread.
	maxDomainHostdevs = 64
	// maxDomainNameLen bounds a domain name kept in memory or in a note.
	maxDomainNameLen = 255
)

// newDomainRead is the read of a domain before its definition is asked for:
// who it is and, from DomainGetInfo, its state.
func newDomainRead(d libvirt.Domain, state uint8, infoErr error) domainRead {
	r := domainRead{uuid: uuidString(d.UUID), name: d.Name, id: d.ID, state: "unknown"}
	if len(r.name) > maxDomainNameLen {
		r.name = r.name[:maxDomainNameLen]
	}
	if infoErr == nil {
		r.state = domainStateString(state)
	}
	return r
}

// setXML records the answer to DomainGetXMLDesc: the <hostdev> elements are
// parsed out and nothing else of the text is kept.
func (r *domainRead) setXML(xmlText string, err error) {
	r.pci, r.mdev, r.unread = nil, nil, ""
	if err != nil {
		r.unread = "libvirt would not give its definition: " + firstLine(err.Error())
		return
	}
	pci, mdev, ok := parseDomainHostdevsOK(xmlText)
	switch {
	case !ok:
		r.unread = "its definition is not XML this build can read"
	case len(pci)+len(mdev) > maxDomainHostdevs:
		r.unread = fmt.Sprintf("its definition names more than %d host devices", maxDomainHostdevs)
	default:
		r.pci, r.mdev = pci, mdev
	}
}

// domainReads reads, for every domain the host defines, the host devices its
// configuration hands it — whole PCI devices and mediated devices — from
// libvirt's own XML. It reads configuration only; no guest is touched. A
// domain whose definition could not be read is in the list, marked unread.
func (c *virtConn) domainReads() ([]domainRead, error) {
	doms, _, err := c.l.ConnectListAllDomains(1, 0)
	if err != nil {
		return nil, fmt.Errorf("list domains: %w", err)
	}
	sort.Slice(doms, func(i, j int) bool { return doms[i].Name < doms[j].Name })
	out := make([]domainRead, 0, len(doms))
	for _, d := range doms {
		state, _, _, _, _, infoErr := c.l.DomainGetInfo(d)
		r := newDomainRead(d, state, infoErr)
		r.setXML(c.l.DomainGetXMLDesc(d, 0))
		out = append(out, r)
	}
	return out, nil
}

// deviceHolders is the domains of reads that hold a host device, as the
// placement of cards wants them. An unread domain holds none here: the
// placement says so in its own note.
func deviceHolders(reads []domainRead) []domainDevices {
	var out []domainDevices
	for _, r := range reads {
		if r.unread != "" || len(r.pci) == 0 && len(r.mdev) == 0 {
			continue
		}
		out = append(out, domainDevices{name: r.name, running: r.state == "running", pci: r.pci, mdev: r.mdev})
	}
	return out
}

// domainDevices is the domains that hold a host device (deviceHolders of
// domainReads).
func (c *virtConn) domainDevices() ([]domainDevices, error) {
	reads, err := c.domainReads()
	if err != nil {
		return nil, err
	}
	return deviceHolders(reads), nil
}

// hostDomains is what this machine's libvirt says its domains hold.
type hostDomains struct {
	hypervisor bool            // a libvirt is here: cards can be placed
	devices    []domainDevices // the domains that hold a host device
	note       string          // libvirt is here and could not be asked: placement is incomplete

	// What the guest_has_gpu and guest_gpu_type facts are computed from:
	// every domain's read, which libvirt socket answered, and,
	// when some of the reads were served from the daemon's resident
	// inventory, how many and how old the oldest of them is.
	reads      []domainRead
	source     string // "libvirt" | "libvirt-ro"
	fromMemory int    // reads served from the resident inventory
	ageS       int    // seconds since the oldest of those was read
}

// hostDomainDevicesVia is what this machine's libvirt says its domains hold:
// nothing on a machine that is no hypervisor, and a note when a libvirt is
// there and could not be asked. ri is the daemon's resident inventory (nil:
// none, and every definition is read for this call). The domain list and
// each domain's state are read for this call, as ever; a domain's
// definition is read only when the memory cannot serve it
// (residentInventory.serve).
func hostDomainDevicesVia(ri *residentInventory) hostDomains {
	c, err := openLibvirt()
	if err != nil {
		if errors.Is(err, errLibvirtAbsent) {
			return hostDomains{}
		}
		return hostDomains{hypervisor: true, note: "libvirt could not be asked which domains hold a card: " + firstLine(err.Error())}
	}
	defer c.close()
	return c.hostDomains(ri, time.Now())
}

// hostDomains is hostDomainDevicesVia on an open connection, at a given
// time.
func (c *virtConn) hostDomains(ri *residentInventory, now time.Time) hostDomains {
	doms, _, err := c.l.ConnectListAllDomains(1, 0)
	if err != nil {
		return hostDomains{hypervisor: true, note: "libvirt could not be asked which domains hold a card: " + firstLine(fmt.Errorf("list domains: %w", err).Error())}
	}
	sort.Slice(doms, func(i, j int) bool { return doms[i].Name < doms[j].Name })
	hd := hostDomains{hypervisor: true, source: c.source(), reads: make([]domainRead, 0, len(doms))}
	var oldest time.Duration
	for _, d := range doms {
		state, _, _, _, _, infoErr := c.l.DomainGetInfo(d)
		r := newDomainRead(d, state, infoErr)
		if age, ok := ri.serve(&r, now, residentMaxAge); ok {
			hd.fromMemory++
			if age > oldest {
				oldest = age
			}
		} else {
			r.setXML(c.l.DomainGetXMLDesc(d, 0))
		}
		hd.reads = append(hd.reads, r)
	}
	hd.ageS = int(oldest / time.Second)
	hd.devices = deviceHolders(hd.reads)
	return hd
}

// lookup resolves a domain by name, falling back to a UUID string so callers
// can address a guest by the key that is unique across the fleet.
func (c *virtConn) lookup(ref string) (libvirt.Domain, error) {
	if d, err := c.l.DomainLookupByName(ref); err == nil {
		return d, nil
	}
	if u, ok := parseUUID(ref); ok {
		if d, err := c.l.DomainLookupByUUID(u); err == nil {
			return d, nil
		}
	}
	return libvirt.Domain{}, fmt.Errorf("no domain named %q on this host (hauntty guest ls -s <host> lists them)", ref)
}

// leaseIPs reads a guest's IPv4 addresses from the DHCP lease. The agent
// source is deliberately NOT tried here: it reaches into the guest, and a
// wedged agent would stall a census that has no other reason to touch it.
// Callers that already know the agent answers can ask for it explicitly.
func (c *virtConn) leaseIPs(d libvirt.Domain) []string {
	ifaces, err := c.l.DomainInterfaceAddresses(d, 0, 0) // 0 = virDomainInterfaceAddressesSourceLease
	if err != nil {
		return nil
	}
	var out []string
	for _, ifc := range ifaces {
		for _, a := range ifc.Addrs {
			if a.Type == 0 && a.Addr != "" && !isLoopback(a.Addr) { // 0 = IPv4
				out = append(out, a.Addr)
			}
		}
	}
	return out
}

// agentIPs reads a guest's IPv4 addresses from its agent, for a guest whose
// agent has just answered and whose DHCP lease is silent.
//
// It does not ask libvirt for them. virDomainInterfaceAddresses with the
// agent source takes no timeout: it waits on the agent for as long as
// libvirt's own setting says, which by default is for ever. This is the
// same question (guest-network-get-interfaces) put through agentCallT, under
// the census deadline like every other agent RPC of a listing.
func (c *virtConn) agentIPs(d libvirt.Domain) []string {
	body, err := agentCallT(c.l, d, map[string]any{"execute": "guest-network-get-interfaces"}, censusAgentTimeoutS)
	if err != nil {
		return nil
	}
	return agentInterfaceIPs(body)
}

// maxGuestIPs bounds how many addresses one guest's reply contributes.
const maxGuestIPs = 64

// agentInterfaceIPs reads the IPv4 addresses, loopback left out, from a
// guest-network-get-interfaces reply. The reply is written inside the guest:
// only a value that parses as an IPv4 address is kept, in its canonical
// form, and the list is bounded.
func agentInterfaceIPs(reply []byte) []string {
	var r struct {
		Return []struct {
			Addrs []struct {
				Type string `json:"ip-address-type"`
				Addr string `json:"ip-address"`
			} `json:"ip-addresses"`
		} `json:"return"`
	}
	if err := json.Unmarshal(reply, &r); err != nil {
		return nil
	}
	var out []string
	for _, ifc := range r.Return {
		for _, a := range ifc.Addrs {
			ip := net.ParseIP(a.Addr).To4()
			if a.Type != "ipv4" || ip == nil || ip.IsLoopback() {
				continue
			}
			if out = append(out, ip.String()); len(out) == maxGuestIPs {
				return out
			}
		}
	}
	return out
}

func isLoopback(ip string) bool {
	return len(ip) >= 4 && ip[:4] == "127."
}

func uuidString(u libvirt.UUID) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// parseUUID accepts the canonical dashed form and the bare 32-hex form.
func parseUUID(s string) (libvirt.UUID, bool) {
	var u libvirt.UUID
	var hex []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '-' {
			continue
		}
		hex = append(hex, s[i])
	}
	if len(hex) != 32 {
		return u, false
	}
	for i := 0; i < 16; i++ {
		hi, ok1 := hexVal(hex[i*2])
		lo, ok2 := hexVal(hex[i*2+1])
		if !ok1 || !ok2 {
			return u, false
		}
		u[i] = hi<<4 | lo
	}
	return u, true
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// domainStateString maps the libvirt domain state enum to the same words
// `virsh list` prints, so a census reads the same whichever tier produced it.
func domainStateString(state uint8) string {
	switch libvirt.DomainState(state) {
	case libvirt.DomainRunning:
		return "running"
	case libvirt.DomainPaused:
		return "paused"
	case libvirt.DomainShutoff:
		return "shut off"
	case libvirt.DomainShutdown:
		return "shutdown"
	case libvirt.DomainPmsuspended:
		return "pmsuspended"
	case libvirt.DomainCrashed:
		return "crashed"
	case libvirt.DomainBlocked:
		return "blocked"
	default:
		return "unknown"
	}
}
