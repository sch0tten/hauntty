package census

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The --health lines of the flat view (ADR-0008):
//
//	<path> health up=17h49m load=0.49/0.98/1.17 cpus=32 psi=0.0/0.0/0.0 mem_avail=36G/93G swap=0 steal=0.0% flags=ok
//	<path> gpu <pci> "<name>" placement=host driver=nvidia util=0% mem=1/96G temp=35C slowdown=95C power=32/600W default=600W fan=n/a pstate=P8 link=1/5x16 reasons=0x400 flags=ok
//	<path> gpu <pci> "<name>" placement=vm:<domain> driver=vfio-pci telemetry=in-guest
//	<path> gpu <pci> vendor=10de device=2bb5 driver=none telemetry=unavailable flags=ok
//	<path> gpu-mig <pci>/<n> profile=1g.24gb mem=0/24G
//
// Their NUMBERS change from one census to the next: the registry marks them
// volatile, so --diff and --by-fact compare the line's identity and its
// stable fields (placement, driver, telemetry, flags) and nothing else.

func flagList(flags []string) string {
	if len(flags) == 0 {
		return "ok"
	}
	return strings.Join(flags, ",")
}

// fmtUptime: 2d3h, 17h49m, 5m.
func fmtUptime(s float64) string {
	m := int(s) / 60
	switch {
	case m >= 24*60:
		return fmt.Sprintf("%dd%dh", m/(24*60), m%(24*60)/60)
	case m >= 60:
		return fmt.Sprintf("%dh%dm", m/60, m%60)
	}
	return fmt.Sprintf("%dm", m)
}

// fmtKB: 36G, 140M — whole gibibytes from 1 GiB up, else mebibytes.
func fmtKB(kb uint64) string {
	if kb >= 1<<20 {
		return fmt.Sprintf("%dG", (kb+(1<<19))>>20)
	}
	return fmt.Sprintf("%dM", (kb+(1<<9))>>10)
}

// FmtMiBPair: used/total in G ("1/96G"), or M below a gibibyte of total.
// Zero prints 0 — nothing is allocated — and only a non-zero value rounds
// UP, so anything in use is never printed as none.
func fmtMiBPair(used, total int) string {
	if total >= 1024 {
		g := 0
		if used > 0 {
			g = (used + 1023) / 1024
		}
		return fmt.Sprintf("%d/%dG", g, (total+512)/1024)
	}
	return fmt.Sprintf("%d/%dM", used, total)
}

func fmtWatts(w float64) string { return strconv.Itoa(int(w + 0.5)) }

// FlatHealth renders a machine's health and GPU lines.
func FlatHealth(inv *protocol.InventoryInfo, path string) []FlatEntry {
	var es []FlatEntry
	if h := inv.Health; h != nil {
		e := FlatEntry{Path: path, Kind: "health"}
		e.Set("up", fmtUptime(h.UptimeS))
		if len(h.Load) == 3 {
			e.Set("load", fmt.Sprintf("%.2f/%.2f/%.2f", h.Load[0], h.Load[1], h.Load[2]))
		}
		if h.CPUs > 0 {
			e.Set("cpus", strconv.Itoa(h.CPUs))
		}
		if p := h.PSI; p != nil {
			e.Set("psi", fmt.Sprintf("%.1f/%.1f/%.1f", p.CPU, p.Mem, p.IO))
		} else {
			e.Set("psi", "n/a") // this machine exposes no PSI: no pressure flag can be raised
		}
		if h.MemTotalKB > 0 {
			e.Set("mem_avail", fmtKB(h.MemAvailKB)+"/"+fmtKB(h.MemTotalKB))
		}
		switch {
		case h.SwapTotalKB == 0:
		case h.SwapUsedKB == 0:
			e.Set("swap", "0")
		default:
			e.Set("swap", fmtKB(h.SwapUsedKB)+"/"+fmtKB(h.SwapTotalKB))
		}
		if h.StealPct != nil {
			e.Set("steal", fmt.Sprintf("%.1f%%", *h.StealPct))
		}
		e.Set("flags", flagList(h.Flags))
		es = append(es, e)
	}
	for _, g := range inv.GPUs {
		e := FlatEntry{Path: path, Kind: "gpu", ID: []string{g.PCI}, sort: g.PCI}
		if g.Name != "" {
			e.ID = append(e.ID, g.Name)
		} else {
			e.Set("vendor", g.Vendor)
			e.Set("device", g.Device)
		}
		e.Set("placement", g.Placement)
		e.Set("driver", g.Driver)
		e.Set("reserved_for", sortedJoin(g.ReservedFor))
		if len(g.VGPUs) > 0 {
			var holders []string
			for _, m := range g.VGPUs {
				holders = append(holders, firstNonEmpty(m.Domain, "-"))
			}
			e.Set("vgpu", strings.Join(holders, ","))
		}
		e.Set("telemetry", g.Telemetry)
		if i := g.Info; i != nil {
			// Utilization the driver did not report is unknown, not idle.
			if i.UtilGPU != nil {
				e.Set("util", strconv.Itoa(*i.UtilGPU)+"%")
			} else {
				e.Set("util", "n/a")
			}
			if t := protocol.Deref(i.MemTotalMiB); t > 0 {
				e.Set("mem", fmtMiBPair(protocol.Deref(i.MemUsedMiB), t))
			}
			if i.TempC > 0 {
				e.Set("temp", strconv.Itoa(i.TempC)+"C")
			}
			if i.TempSlowdownC > 0 {
				e.Set("slowdown", strconv.Itoa(i.TempSlowdownC)+"C")
			}
			if i.PowerLimitW > 0 {
				e.Set("power", fmtWatts(i.PowerW)+"/"+fmtWatts(i.PowerLimitW)+"W")
			}
			if i.PowerDefaultLimitW > 0 {
				e.Set("default", fmtWatts(i.PowerDefaultLimitW)+"W")
			}
			// A passively cooled card reports no fan: say so.
			if i.FanSpeedPct != nil {
				e.Set("fan", strconv.Itoa(*i.FanSpeedPct)+"%")
			} else {
				e.Set("fan", "n/a")
			}
			e.Set("pstate", i.PerfState)
			if i.PCIeGen > 0 {
				link := strconv.Itoa(i.PCIeGen)
				if i.PCIeMaxGen > 0 {
					link += "/" + strconv.Itoa(i.PCIeMaxGen)
				}
				if i.PCIeWidth > 0 {
					link += "x" + strconv.Itoa(i.PCIeWidth)
					if i.PCIeMaxWidth > 0 && i.PCIeMaxWidth != i.PCIeWidth {
						link += "/" + strconv.Itoa(i.PCIeMaxWidth)
					}
				}
				e.Set("link", link)
			}
			if i.ThrottleMaskRead {
				// The driver's own mask, always raw: a bit no header names
				// stays a number.
				e.Set("reasons", "0x"+strconv.FormatUint(i.ThrottleMask, 16))
			}
			e.Set("procs", strings.Join(g.Procs, ","))
		}
		if !strings.HasPrefix(g.Telemetry, "in-guest") {
			// A card a guest holds is judged on the GUEST's line: the host
			// has no reading of it, so it has no verdict either.
			e.Set("flags", flagList(g.Flags))
		}
		es = append(es, e)
		for _, m := range g.MIG {
			me := FlatEntry{Path: path, Kind: "gpu-mig", ID: []string{g.PCI + "/" + strconv.Itoa(m.Index)}, sort: fmt.Sprintf("%s %04d", g.PCI, m.Index)}
			me.Set("profile", m.Profile)
			if t := protocol.Deref(m.MemTotalMiB); t > 0 {
				me.Set("mem", fmtMiBPair(protocol.Deref(m.MemUsedMiB), t))
			}
			es = append(es, me)
		}
	}
	return es
}
