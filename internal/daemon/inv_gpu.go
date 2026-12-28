package daemon

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The GPU census (--health, ADR-0008): host first.
//
// A GPU is listed from the machine's PCI bus in sysfs — NOT from the NVIDIA
// driver — so a card is listed whatever holds it: the host's driver, vfio-pci
// on its way into a guest, or nothing. Then its PLACEMENT is established
// (who has it), and only then is telemetry read, where the card can be read
// from this machine. A card passed to a guest is read in that guest, and only
// such a guest is asked about GPUs at all.
//
// Nothing here invokes a tool to discover anything: sysfs files, libvirt's
// own domain XML, NVML in-process. nvidia-smi is the existing fallback for
// telemetry and runs only when its binary exists.

const (
	gpuArea = "gpus"

	// sysRoot is /sys; tests point the readers at a fixture tree instead.
	sysRootDefault = "/sys"
)

// The placement of a GPU card: who holds the device. A card passed to a
// domain is "vm:<domain>".
const (
	PlacementHost    = "host"
	PlacementHostMIG = "host+mig"
	PlacementVGPU    = "vgpu"
	PlacementUnbound = "unbound"
	placementVM      = "vm:"
)

// The clocks-throttle-reason bits nvml.h defines (nvmlClocksThrottleReason*).
// A bit that is not in this table has no name here and is printed raw.
var gpuReasonNames = []struct {
	bit  uint64
	name string
}{
	{0x001, "gpu-idle"},
	{0x002, "app-clocks"},
	{0x004, "sw-power-cap"},
	{0x008, "hw-slowdown"},
	{0x010, "sync-boost"},
	{0x020, "sw-thermal"},
	{0x040, "hw-thermal"},
	{0x080, "hw-power-brake"},
	{0x100, "display-clocks"},
}

const (
	// gpuThrottleFlagMask: the reasons that mean the card is being held
	// back — power cap, hardware slowdown, thermal (sw and hw), power brake.
	gpuThrottleFlagMask uint64 = 0x004 | 0x008 | 0x020 | 0x040 | 0x080
	// gpuThrottleInformMask: named, and never a flag — an idle card, clocks
	// an application or the display asked for, sync boost.
	gpuThrottleInformMask uint64 = 0x001 | 0x002 | 0x010 | 0x100
)

// decodeThrottleMask names the bits the driver's header defines and leaves
// every other bit RAW ("0x400"): an unknown bit is never mapped by guess.
func decodeThrottleMask(mask uint64) []string {
	var out []string
	rest := mask
	for _, r := range gpuReasonNames {
		if mask&r.bit != 0 {
			out = append(out, r.name)
			rest &^= r.bit
		}
	}
	for bit := uint64(1); rest != 0 && bit != 0; bit <<= 1 {
		if rest&bit != 0 {
			out = append(out, "0x"+strconv.FormatUint(bit, 16))
			rest &^= bit
		}
	}
	return out
}

// gpuFlags applies the flag table to one card's telemetry. Flags that
// depend on load check utilization first: an idle card legitimately sits at
// PCIe gen 1 and its lowest clocks.
func gpuFlags(g *protocol.GPUInfo) []string {
	flags := []string{}
	if g == nil {
		return flags
	}
	add := func(on bool, name string) {
		if on {
			flags = append(flags, name)
		}
	}
	add(g.ThrottleMaskRead && g.ThrottleMask&gpuThrottleFlagMask != 0, "gpu-throttled")
	add(g.TempSlowdownC > 0 && g.TempC > 0 && g.TempC >= g.TempSlowdownC-gpuHotMarginC, "gpu-hot")
	add(g.PowerLimitW > 0 && g.PowerDefaultLimitW > 0 && g.PowerLimitW < g.PowerDefaultLimitW, "gpu-capped")
	add(g.PowerLimitW > 0 && g.PowerW*100 > gpuPowerMaxPct*g.PowerLimitW, "gpu-power-max")
	// Utilization the driver did not report (a card in MIG mode) is not a
	// reading below the gate: clock and link are then not judged at all,
	// which the line's util=n/a says.
	if g.UtilGPU != nil && *g.UtilGPU > gpuBusyUtilPct {
		add(g.ClockMaxSMMHz > 0 && g.ClockSMMHz > 0 && float64(g.ClockSMMHz)*100 < gpuClockLowPct*float64(g.ClockMaxSMMHz), "gpu-clock-low")
		add(g.PCIeMaxGen > 0 && g.PCIeGen > 0 && g.PCIeGen < g.PCIeMaxGen ||
			g.PCIeMaxWidth > 0 && g.PCIeWidth > 0 && g.PCIeWidth < g.PCIeMaxWidth, "gpu-link-degraded")
	}
	ecc := g.ECC != nil && (nonZero(g.ECC.VolatileUncorrected) || nonZero(g.ECC.AggregateUncorrected))
	remap := g.RemappedRows != nil && (g.RemappedRows.Pending || g.RemappedRows.Failed)
	add(ecc || remap, "gpu-ecc")
	return flags
}

// nonZero: a count that was read and is above 0.
func nonZero(n *uint64) bool { return n != nil && *n > 0 }

// pciGPU is one display-class PCI device as sysfs lists it.
type pciGPU struct {
	addr, vendor, device, driver, iommu string
	mdevs                               []protocol.GPUMdev
}

// listPCIGPUs lists the display-class devices (PCI class 0x03xxxx) under
// <sys>/bus/pci/devices: address, ids, the bound driver ("none" when there
// is none), the IOMMU group, and the mediated devices carved from it.
func listPCIGPUs(sys string) []pciGPU {
	dirs, _ := filepath.Glob(filepath.Join(sys, "bus", "pci", "devices", "*"))
	sort.Strings(dirs)
	var out []pciGPU
	for _, d := range dirs {
		class := sysText(filepath.Join(d, "class"))
		if !strings.HasPrefix(class, "0x03") {
			continue
		}
		g := pciGPU{
			addr:   filepath.Base(d),
			vendor: strings.TrimPrefix(sysText(filepath.Join(d, "vendor")), "0x"),
			device: strings.TrimPrefix(sysText(filepath.Join(d, "device")), "0x"),
			driver: "none",
		}
		if t, err := os.Readlink(filepath.Join(d, "driver")); err == nil {
			g.driver = filepath.Base(t)
		}
		if t, err := os.Readlink(filepath.Join(d, "iommu_group")); err == nil {
			g.iommu = filepath.Base(t)
		}
		// Mediated devices are child directories named by their UUID.
		kids, _ := os.ReadDir(d)
		for _, k := range kids {
			if !isUUID(k.Name()) {
				continue
			}
			m := protocol.GPUMdev{UUID: k.Name()}
			if t, err := os.Readlink(filepath.Join(d, k.Name(), "mdev_type")); err == nil {
				m.Type = filepath.Base(t)
			}
			g.mdevs = append(g.mdevs, m)
		}
		out = append(out, g)
	}
	return out
}

func sysText(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// isUUID: the 8-4-4-4-12 hex form.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// normPCI brings a PCI address to sysfs' form, 0000:01:00.0 (NVML prints an
// 8-digit domain and upper-case hex).
func normPCI(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.IndexByte(s, ':'); i > 4 {
		s = s[i-4:]
	}
	return s
}

// domainDevices is what one libvirt domain's configuration hands it.
type domainDevices struct {
	name    string
	running bool
	pci     []string // host PCI addresses passed through whole
	mdev    []string // mediated-device UUIDs
}

// parseDomainHostdevs reads the <hostdev> elements of a domain's XML; text
// that is not XML names none.
func parseDomainHostdevs(xmlText string) (pci, mdev []string) {
	pci, mdev, _ = parseDomainHostdevsOK(xmlText)
	return pci, mdev
}

// parseDomainHostdevsOK is parseDomainHostdevs for a caller that must tell
// "names no host device" from "could not be parsed" (ok false).
func parseDomainHostdevsOK(xmlText string) (pci, mdev []string, ok bool) {
	var doc struct {
		Devices struct {
			Hostdevs []struct {
				Type   string `xml:"type,attr"`
				Source struct {
					Address struct {
						Domain   string `xml:"domain,attr"`
						Bus      string `xml:"bus,attr"`
						Slot     string `xml:"slot,attr"`
						Function string `xml:"function,attr"`
						UUID     string `xml:"uuid,attr"`
					} `xml:"address"`
				} `xml:"source"`
			} `xml:"hostdev"`
		} `xml:"devices"`
	}
	if xml.Unmarshal([]byte(xmlText), &doc) != nil {
		return nil, nil, false
	}
	hex := func(s string) (uint64, bool) {
		v, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "0x"), 16, 32)
		return v, err == nil
	}
	for _, h := range doc.Devices.Hostdevs {
		a := h.Source.Address
		switch h.Type {
		case "pci":
			d, ok1 := hex(orDefault(a.Domain, "0"))
			b, ok2 := hex(a.Bus)
			s, ok3 := hex(a.Slot)
			f, ok4 := hex(orDefault(a.Function, "0"))
			if ok1 && ok2 && ok3 && ok4 {
				pci = append(pci, fmt.Sprintf("%04x:%02x:%02x.%x", d, b, s, f))
			}
		case "mdev":
			if isUUID(a.UUID) {
				mdev = append(mdev, strings.ToLower(a.UUID))
			}
		}
	}
	return pci, mdev, true
}

// gpuTelemetry is the NVML → nvidia-smi gate for the cards this machine's
// NVIDIA driver holds: their telemetry and which source gave it ("" = none).
// Swappable: tests stand a fake driver in.
var gpuTelemetry = func() ([]protocol.GPUInfo, string) {
	if gpuUnsupportedNote != "" {
		return nil, ""
	}
	if gpus, ok := gpusFromNVML(); ok {
		return gpus, "nvml"
	}
	if gpus, ok := gpusFromSMICensus(invRun); ok {
		return gpus, "nvidia-smi"
	}
	return nil, ""
}

// placeGPUs is steps 1 and 2 over what was read: the cards sysfs lists, the
// devices each libvirt domain holds, and the telemetry of the cards the
// NVIDIA driver holds. It is pure — every placement is a fixture test.
func placeGPUs(cards []pciGPU, hd hostDomains, telemetry []protocol.GPUInfo, source string) []protocol.GPUCard {
	domains := hd.devices
	byPCI := map[string]*protocol.GPUInfo{}
	for i := range telemetry {
		if a := normPCI(telemetry[i].PCIBusID); a != "" {
			byPCI[a] = &telemetry[i]
		}
	}
	// A card the driver does not hold is the model of a card it does hold
	// when both have the same PCI vendor:device id — the id IS the model.
	model := map[string]string{}
	for _, c := range cards {
		if info := byPCI[c.addr]; info != nil && info.Name != "" {
			model[c.vendor+":"+c.device] = info.Name
		}
	}
	var out []protocol.GPUCard
	for _, c := range cards {
		g := protocol.GPUCard{PCI: c.addr, Vendor: c.vendor, Device: c.device, Driver: c.driver, IOMMUGroup: c.iommu, Flags: []string{}}
		holder := ""
		for _, d := range domains {
			for _, a := range d.pci {
				if a != c.addr {
					continue
				}
				if d.running {
					holder = d.name
				} else {
					g.ReservedFor = append(g.ReservedFor, d.name)
				}
			}
		}
		sort.Strings(g.ReservedFor)
		hostDriver := c.driver != "none" && c.driver != "vfio-pci" && c.driver != "pci-stub"
		switch {
		case holder != "":
			// A running domain has the whole card: the host cannot read it.
			g.Placement, g.Telemetry = placementVM+holder, protocol.TelemetryInGuest
		case hostDriver:
			g.Placement = PlacementHost
			info := byPCI[c.addr]
			switch {
			case c.vendor != "10de":
				g.Telemetry = protocol.TelemetryUnsupported
			case info == nil:
				g.Telemetry = protocol.TelemetryUnavailable
			default:
				cp := *info
				g.Info, g.Source, g.Name = &cp, source, cp.Name
				if cp.ThrottleMaskRead {
					g.Reasons = decodeThrottleMask(cp.ThrottleMask)
				}
				g.Flags = gpuFlags(&cp)
				if cp.MIGEnabled {
					g.Placement, g.MIG = PlacementHostMIG, cp.MIG
				}
			}
			if len(c.mdevs) > 0 {
				g.Placement = PlacementVGPU
				for _, m := range c.mdevs {
					for _, d := range domains {
						for _, u := range d.mdev {
							if strings.EqualFold(u, m.UUID) {
								m.Domain = d.name
							}
						}
					}
					g.VGPUs = append(g.VGPUs, m)
				}
			}
		default:
			// No host driver and no running domain has it: nothing reads it.
			// "unbound" is a hypervisor's word — given to nobody; a machine
			// with no libvirt places nothing, and driver=none says it all.
			g.Telemetry = protocol.TelemetryUnavailable
			if hd.hypervisor {
				g.Placement = PlacementUnbound
			}
			if c.vendor != "10de" {
				g.Telemetry = protocol.TelemetryUnsupported
			}
		}
		if g.Name == "" {
			g.Name = model[c.vendor+":"+c.device]
		}
		out = append(out, g)
	}
	return out
}

// gpuHolders is which domains hold a card of this census — whole or as a
// vGPU. Only they are asked about GPUs.
func gpuHolders(cards []protocol.GPUCard) map[string]bool {
	holders := map[string]bool{}
	for _, c := range cards {
		if d, ok := strings.CutPrefix(c.Placement, placementVM); ok {
			holders[d] = true
		}
		for _, m := range c.VGPUs {
			if m.Domain != "" {
				holders[m.Domain] = true
			}
		}
	}
	return holders
}

// gpuProcNames names who computes on a card: each compute process mapped
// through its cgroup to a container, a guest or a unit — the way the port
// census attributes a listener — else its own name.
func gpuProcNames(info *protocol.GPUInfo, inv *protocol.InventoryInfo) []string {
	if info == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range info.Processes {
		cg := readProcText(strconv.Itoa(p.PID) + "/cgroup")
		name := ""
		for _, id := range containerIDsInCgroup(cg) {
			for _, c := range inv.Containers {
				if c.ID != "" && strings.HasPrefix(id, c.ID) {
					name = c.Name
				}
			}
		}
		if unit := unitFromCgroup(cg); name == "" && unit != "" {
			if vm := vmFromUnit(unit); vm != "" {
				name = "vm:" + vm
			} else {
				name = unit
			}
		}
		if name == "" {
			name = strings.TrimSpace(readProcText(strconv.Itoa(p.PID) + "/comm"))
		}
		if name == "" {
			name = "pid:" + strconv.Itoa(p.PID)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// censusGPUs is the GPU census of this machine. hd is what libvirt says each
// domain holds (the zero value on a machine that is no hypervisor).
func censusGPUs(inv *protocol.InventoryInfo, sys string, hd hostDomains) {
	cards := listPCIGPUs(sys)
	if len(cards) == 0 {
		addSource(inv, gpuArea, "sysfs", "absent", "no display-class PCI device")
		// No card on this machine: a domain whose definition was read holds
		// none, which is an answer too.
		guestGPUFactsOf(inv, nil, hd)
		return
	}
	var telemetry []protocol.GPUInfo
	source := ""
	for _, c := range cards {
		if c.driver == "nvidia" {
			telemetry, source = gpuTelemetry()
			break
		}
	}
	inv.GPUs = placeGPUs(cards, hd, telemetry, source)
	guestGPUFactsOf(inv, cards, hd)
	for i := range inv.GPUs {
		inv.GPUs[i].Procs = gpuProcNames(inv.GPUs[i].Info, inv)
	}
	recordGPUSource(inv, hd.note)
}

// guestGPUFactsOf writes guest_has_gpu and guest_gpu_type on the vm lines of
// a hypervisor's census from the reads of its domains'
// definitions and the cards just listed and named. A census that lists no
// domain (one narrowed to other parts) states nothing about them.
func guestGPUFactsOf(inv *protocol.InventoryInfo, cards []pciGPU, hd hostDomains) {
	if len(inv.VMs) == 0 {
		return
	}
	applyGuestGPUFacts(inv, cards, gpuModelNames(inv.GPUs), hd)
}

// recordGPUSource says how complete the GPU census of a machine is.
func recordGPUSource(inv *protocol.InventoryInfo, domainsNote string) {
	var unread []string
	for _, g := range inv.GPUs {
		if g.Placement == PlacementHost && g.Telemetry == protocol.TelemetryUnavailable && g.Driver == "nvidia" {
			unread = append(unread, g.PCI)
		}
	}
	switch {
	case len(unread) > 0:
		addSource(inv, gpuArea, "sysfs", "error", "the NVIDIA driver holds "+strings.Join(unread, ", ")+" but neither NVML nor nvidia-smi answered for it")
	case domainsNote != "":
		// Without the domains' configuration a card held by a guest cannot
		// be told from an unbound one.
		addSource(inv, gpuArea, "sysfs", "error", "placement incomplete — "+domainsNote)
	default:
		addSource(inv, gpuArea, "sysfs", "ok", "")
	}
}

// smiCensusFields is the nvidia-smi query of the census, richer than the
// health verb's: the PCI address (to join with sysfs), the default power
// limit, max link and clock, and the throttle-reason mask. smiCensusBasic is
// what every driver generation answers, tried when the first is refused.
var (
	smiCensusFields = []string{"pci.bus_id", "index", "name", "utilization.gpu", "memory.used", "memory.total", "temperature.gpu",
		"power.draw", "power.limit", "power.default_limit", "fan.speed", "pstate",
		"pcie.link.gen.current", "pcie.link.gen.max", "pcie.link.width.current", "pcie.link.width.max",
		"clocks.current.sm", "clocks.max.sm", "clocks_throttle_reasons.active", "mig.mode.current", "utilization.memory"}
	smiCensusBasic = []string{"pci.bus_id", "index", "name", "utilization.gpu", "memory.used", "memory.total", "temperature.gpu",
		"power.draw", "power.limit", "pstate", "utilization.memory"}
)

// gpusFromSMICensus runs the census query through nvidia-smi — only when its
// binary exists — and falls back to the basic field list.
func gpusFromSMICensus(run cmdRunner) ([]protocol.GPUInfo, bool) {
	if !lookPathOK("nvidia-smi") {
		return nil, false
	}
	for _, fields := range [][]string{smiCensusFields, smiCensusBasic} {
		out, _, err := run("nvidia-smi", "--query-gpu="+strings.Join(fields, ","), "--format=csv,noheader,nounits")
		if err != nil {
			continue
		}
		gpus := parseSmiCensus(out, fields)
		for _, g := range gpus {
			if !g.MIGEnabled {
				continue
			}
			// MIG mode is on: the instances are in the device list.
			if list, _, err := run("nvidia-smi", "-L"); err == nil {
				mig := parseSmiMIG(list)
				for i := range gpus {
					gpus[i].MIG = mig[gpus[i].Index]
				}
			}
			break
		}
		return gpus, true
	}
	return nil, false
}

// parseSmiMIG reads the MIG instances out of `nvidia-smi -L`, by GPU index:
//
//	GPU 0: NVIDIA Example GPU 96G (UUID: GPU-…)
//	  MIG 1g.24gb     Device  0: (UUID: MIG-…)
//
// The list has the profile, the instance's index and its MIG UUID; not its
// memory, and not its GPU-instance or compute-instance id, which stay absent.
func parseSmiMIG(out string) map[int][]protocol.GPUInstance {
	mig := map[int][]protocol.GPUInstance{}
	gpu := -1
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) >= 2 && f[0] == "GPU" && strings.HasSuffix(f[1], ":"):
			gpu = -1
			if n, err := strconv.Atoi(strings.TrimSuffix(f[1], ":")); err == nil {
				gpu = n
			}
		case len(f) >= 4 && f[0] == "MIG" && f[2] == "Device" && gpu >= 0:
			n, err := strconv.Atoi(strings.TrimSuffix(f[3], ":"))
			if err != nil {
				continue
			}
			mig[gpu] = append(mig[gpu], protocol.GPUInstance{Index: n, Profile: f[1], UUID: smiMIGUUID(line)})
		}
	}
	return mig
}

// smiMIGUUID is the "MIG-…" UUID of an `nvidia-smi -L` device line, "" when
// the line has none in the form "(UUID: MIG-…)".
func smiMIGUUID(line string) string {
	_, rest, ok := strings.Cut(line, "(UUID: ")
	if !ok {
		return ""
	}
	u, _, ok := strings.Cut(rest, ")")
	if !ok || !strings.HasPrefix(u, "MIG-") || strings.ContainsAny(u, " \t") {
		return ""
	}
	return u
}

// parseSmiCensus maps `--format=csv,noheader,nounits` rows to GPUInfo by the
// field list that was asked. "[N/A]" and "[Not Supported]" are absent for a
// reading that can truly be 0 (utilization, memory, fan) and zero for one
// that cannot, which GPUInfo omits.
func parseSmiCensus(out string, fields []string) []protocol.GPUInfo {
	var gpus []protocol.GPUInfo
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		c := strings.Split(line, ",")
		if len(c) < len(fields) {
			continue
		}
		v := map[string]string{}
		for i, f := range fields {
			v[f] = strings.TrimSpace(c[i])
		}
		g := protocol.GPUInfo{
			PCIBusID: v["pci.bus_id"], Index: atoiSafe(v["index"]), Name: v["name"],
			MemUsedMiB: smiInt(v["memory.used"]), MemTotalMiB: smiInt(v["memory.total"]),
			TempC: atoiSafe(v["temperature.gpu"]), PowerW: atofSafe(v["power.draw"]), PowerLimitW: atofSafe(v["power.limit"]),
			PowerDefaultLimitW: atofSafe(v["power.default_limit"]), FanSpeedPct: smiInt(v["fan.speed"]), PerfState: v["pstate"],
			PCIeGen: atoiSafe(v["pcie.link.gen.current"]), PCIeMaxGen: atoiSafe(v["pcie.link.gen.max"]),
			PCIeWidth: atoiSafe(v["pcie.link.width.current"]), PCIeMaxWidth: atoiSafe(v["pcie.link.width.max"]),
			ClockSMMHz: atoiSafe(v["clocks.current.sm"]), ClockMaxSMMHz: atoiSafe(v["clocks.max.sm"]),
			MIGEnabled: strings.EqualFold(v["mig.mode.current"], "Enabled"),
		}
		g.UtilGPU, g.UtilMem, g.UtilNote = smiUtil(v["utilization.gpu"], v["utilization.memory"], g.MIGEnabled)
		if strings.HasPrefix(g.PerfState, "[") {
			g.PerfState = ""
		}
		if m := strings.TrimPrefix(strings.ToLower(v["clocks_throttle_reasons.active"]), "0x"); m != "" && !strings.HasPrefix(m, "[") {
			if mask, err := strconv.ParseUint(m, 16, 64); err == nil {
				g.ThrottleMask, g.ThrottleMaskRead = mask, true
				g.ThrottleReasons = pressureReasons(mask)
			}
		}
		gpus = append(gpus, g)
	}
	return gpus
}

// migProfile is the profile out of a MIG device's name ("… MIG 1g.24gb").
func migProfile(name string) string {
	f := strings.Fields(name)
	for i, w := range f {
		if w == "MIG" && i+1 < len(f) {
			return f[i+1]
		}
	}
	return strings.TrimSpace(name)
}

// markUnreadGuestGPUs runs after nesting: a card a running guest holds whose
// telemetry did not come back under that guest says so on the HOST's line,
// and — when the guest was in scope and could not be read — is a blind spot.
func markUnreadGuestGPUs(inv *protocol.InventoryInfo, globs []string) {
	for i := range inv.GPUs {
		g := &inv.GPUs[i]
		dom, ok := strings.CutPrefix(g.Placement, placementVM)
		if !ok {
			continue
		}
		reason := ""
		found := false
		for _, vm := range inv.VMs {
			if vm.Name != dom {
				continue
			}
			found = true
			switch {
			case vm.Nested != nil && len(vm.Nested.GPUs) > 0:
				// Read: it is under the guest's path.
			case vm.Nested != nil && vm.NestedTier == protocol.TierAgentInfo:
				reason = "the guest agent refuses guest-exec"
			case vm.Nested != nil:
				reason = "the guest's census lists no GPU"
				if s := sourceNote(vm.Nested, gpuArea); s != "" {
					reason = s
				}
			default:
				reason = orDefault(vm.NestNote, "the guest was not censused")
				if vm.Agent != nil && vm.Agent.Detail != "" && vm.NestNote == "" {
					reason = vm.Agent.Detail
				}
			}
		}
		switch {
		case !found && len(globs) > 0 && !VMMatches(globs, dom):
			g.Telemetry = protocol.TelemetryInGuest + " (not asked: outside --vm-match)"
		case !found:
			g.Telemetry = protocol.TelemetryInGuest + " (not readable: guests were not censused — add --guests)"
		case reason != "":
			g.Telemetry = protocol.TelemetryInGuest + " (not readable: " + reason + ")"
		}
	}
}

func sourceNote(inv *protocol.InventoryInfo, area string) string {
	for _, s := range inv.Sources {
		if s.Area == area && s.Status != "ok" {
			return s.Note
		}
	}
	return ""
}
