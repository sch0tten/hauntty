//go:build !darwin

package daemon

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/prometheus/procfs"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// gpuUnsupportedNote is empty where the NVML → nvidia-smi decision tree applies.
const gpuUnsupportedNote = ""

// gatherHostTelemetry fills uptime, load, PSI and memory from /proc.
func gatherHostTelemetry(h *protocol.HealthInfo) {
	if up, err := readUptime(); err == nil {
		h.UptimeS = up
	}

	fs, err := procfs.NewDefaultFS()
	if err != nil {
		h.Warnings = append(h.Warnings, fmt.Sprintf("procfs unavailable: %v", err))
	} else {
		if la, err := fs.LoadAvg(); err == nil {
			h.LoadAvg = []float64{la.Load1, la.Load5, la.Load15}
		} else {
			h.Warnings = append(h.Warnings, fmt.Sprintf("loadavg: %v", err))
		}

		h.Pressure = map[string]protocol.PSI{}
		for _, res := range []string{"cpu", "memory", "io"} {
			psi, err := fs.PSIStatsForResource(res)
			if err != nil {
				// Kernel without CONFIG_PSI, or resource not exposed — skip quietly
				// the first time, note it once.
				continue
			}
			p := protocol.PSI{}
			if psi.Some != nil {
				p.SomeAvg10 = psi.Some.Avg10
				p.SomeAvg60 = psi.Some.Avg60
				p.SomeAvg300 = psi.Some.Avg300
			}
			if psi.Full != nil {
				p.FullAvg10 = psi.Full.Avg10
				p.FullAvg60 = psi.Full.Avg60
				p.FullAvg300 = psi.Full.Avg300
			}
			h.Pressure[res] = p
		}
		if len(h.Pressure) == 0 {
			h.Pressure = nil
			h.Warnings = append(h.Warnings, "pressure stall info unavailable (kernel lacks CONFIG_PSI?)")
		}

		if mi, err := fs.Meminfo(); err == nil {
			h.Memory = &protocol.MemInfo{
				TotalKB:     derefKB(mi.MemTotal),
				AvailableKB: derefKB(mi.MemAvailable),
				FreeKB:      derefKB(mi.MemFree),
				CachedKB:    derefKB(mi.Cached),
				SwapTotalKB: derefKB(mi.SwapTotal),
				SwapFreeKB:  derefKB(mi.SwapFree),
			}
		} else {
			h.Warnings = append(h.Warnings, fmt.Sprintf("meminfo: %v", err))
		}
	}

}

func derefKB(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

func readUptime() (float64, error) {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0, fmt.Errorf("empty /proc/uptime")
	}
	return strconv.ParseFloat(fields[0], 64)
}

// readLocalPressure is this machine's PSI for the guest fan-out's pressure
// guard: cpu and memory `some avg10`. No /proc/pressure (kernel without
// CONFIG_PSI, or psi=0) is Present false, not an error.
func readLocalPressure() (Pressure, error) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return Pressure{}, nil
	}
	cpu, cerr := fs.PSIStatsForResource("cpu")
	mem, merr := fs.PSIStatsForResource("memory")
	if cerr != nil || merr != nil || cpu.Some == nil || mem.Some == nil {
		return Pressure{}, nil
	}
	return Pressure{CPU: cpu.Some.Avg10, Mem: mem.Some.Avg10, Present: true}, nil
}
