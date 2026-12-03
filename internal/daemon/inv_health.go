package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Machine health as a census facet (--health, ADR-0008): one line per
// machine — uptime, load, PSI, memory, swap, CPU steal — and the flags they
// raise. Everything is a /proc read; the one thing that takes time is steal,
// which needs two /proc/stat samples about a second apart.
//
// ONE parser, healthFromProc, over the text of the files: the binary tier
// reads them here, the shell-probe tier prints them from the guest, and the
// two cannot disagree about the same numbers.

// The thresholds behind every health and GPU flag. They live here, in one
// place, and travel with every --health census (health_thresholds).
const (
	healthPSICPU      = 25.0 // psi-cpu: cpu some avg10 above this
	healthPSIMem      = 5.0  // psi-mem
	healthPSIIO       = 10.0 // psi-io
	healthLoadPerCPU  = 2.0  // load-high: load1 / cpus above this
	healthMemAvailPct = 10.0 // mem-low: MemAvailable below this % of MemTotal
	healthSwapUsedPct = 10.0 // swap-used: swap in use above this % of swap
	healthStealPct    = 10.0 // steal-high

	gpuHotMarginC  = 10   // gpu-hot: within this many °C of the card's slowdown threshold
	gpuPowerMaxPct = 95.0 // gpu-power-max: draw above this % of the limit
	gpuBusyUtilPct = 50   // clock and link are judged only above this utilization
	gpuClockLowPct = 80.0 // gpu-clock-low: clock below this % of max, when busy

	// healthStealGap is how far apart the two /proc/stat samples are.
	healthStealGap = time.Second
)

// Thresholds is the constants above as a census carries them.
func Thresholds() *protocol.HealthThresholds {
	return &protocol.HealthThresholds{
		PSICPU: healthPSICPU, PSIMem: healthPSIMem, PSIIO: healthPSIIO,
		LoadPerCPU: healthLoadPerCPU, MemAvailPct: healthMemAvailPct, SwapUsedPct: healthSwapUsedPct, StealPct: healthStealPct,
		GPUHotMarginC: gpuHotMarginC, GPUPowerMaxPct: gpuPowerMaxPct, GPUBusyUtilPct: gpuBusyUtilPct, GPUClockLowPct: gpuClockLowPct,
		GPUThrottleMask: "0x" + strconv.FormatUint(gpuThrottleFlagMask, 16), GPUThrottleInform: "0x" + strconv.FormatUint(gpuThrottleInformMask, 16),
	}
}

// procHealth is the text of the /proc files health is read from. An empty
// string is a file that could not be read.
type procHealth struct {
	uptime, loadavg, meminfo string
	psiCPU, psiMem, psiIO    string
	stat1, stat2             string // /proc/stat, about a second apart ("" = not sampled)
}

// healthFromProc builds a machine's health from the text of its /proc files.
func healthFromProc(p procHealth) *protocol.MachineHealth {
	h := &protocol.MachineHealth{Flags: []string{}}
	if f := strings.Fields(p.uptime); len(f) > 0 {
		h.UptimeS, _ = strconv.ParseFloat(f[0], 64)
	}
	if f := strings.Fields(p.loadavg); len(f) >= 3 {
		for _, s := range f[:3] {
			v, _ := strconv.ParseFloat(s, 64)
			h.Load = append(h.Load, v)
		}
	}
	h.CPUs = statCPUCount(firstNonBlank(p.stat2, p.stat1))
	mem := meminfoKB(p.meminfo)
	h.MemTotalKB, h.MemAvailKB = mem["MemTotal"], mem["MemAvailable"]
	h.SwapTotalKB = mem["SwapTotal"]
	if mem["SwapTotal"] >= mem["SwapFree"] {
		h.SwapUsedKB = mem["SwapTotal"] - mem["SwapFree"]
	}
	// PSI is all three or none: a kernel without it has none of the files.
	cpu, okC := psiSomeAvg10(p.psiCPU)
	memP, okM := psiSomeAvg10(p.psiMem)
	io, okI := psiSomeAvg10(p.psiIO)
	if okC && okM && okI {
		h.PSI = &protocol.PressureTriple{CPU: cpu, Mem: memP, IO: io}
	}
	if steal, ok := stealPct(p.stat1, p.stat2); ok {
		h.StealPct = &steal
	}

	flag := func(on bool, name string) {
		if on {
			h.Flags = append(h.Flags, name)
		}
	}
	if h.PSI != nil {
		flag(h.PSI.CPU > healthPSICPU, "psi-cpu")
		flag(h.PSI.Mem > healthPSIMem, "psi-mem")
		flag(h.PSI.IO > healthPSIIO, "psi-io")
	}
	flag(len(h.Load) > 0 && h.CPUs > 0 && h.Load[0]/float64(h.CPUs) > healthLoadPerCPU, "load-high")
	flag(h.MemTotalKB > 0 && float64(h.MemAvailKB)*100 < healthMemAvailPct*float64(h.MemTotalKB), "mem-low")
	flag(h.SwapTotalKB > 0 && float64(h.SwapUsedKB)*100 > healthSwapUsedPct*float64(h.SwapTotalKB), "swap-used")
	flag(h.StealPct != nil && *h.StealPct > healthStealPct, "steal-high")
	return h
}

// meminfoKB reads /proc/meminfo's "Key:   N kB" lines.
func meminfoKB(text string) map[string]uint64 {
	m := map[string]uint64{}
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if f := strings.Fields(v); len(f) > 0 {
			if n, err := strconv.ParseUint(f[0], 10, 64); err == nil {
				m[strings.TrimSpace(k)] = n
			}
		}
	}
	return m
}

// psiSomeAvg10 reads the `some avg10=` value of one /proc/pressure file.
func psiSomeAvg10(text string) (float64, bool) {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "some" {
			continue
		}
		for _, kv := range f[1:] {
			if v, ok := strings.CutPrefix(kv, "avg10="); ok {
				n, err := strconv.ParseFloat(v, 64)
				return n, err == nil
			}
		}
	}
	return 0, false
}

// statCPUCount counts the cpuN lines of /proc/stat: the online CPUs.
func statCPUCount(stat string) int {
	n := 0
	for _, line := range strings.Split(stat, "\n") {
		if strings.HasPrefix(line, "cpu") && len(line) > 3 && line[3] >= '0' && line[3] <= '9' {
			n++
		}
	}
	return n
}

// statCPUTotals reads the aggregate "cpu " line: the total of its time
// columns and the steal column (the 8th).
func statCPUTotals(stat string) (total, steal uint64, ok bool) {
	for _, line := range strings.Split(stat, "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		f := strings.Fields(line)[1:]
		if len(f) < 8 {
			return 0, 0, false
		}
		// user nice system idle iowait irq softirq steal — guest time is
		// already inside user and nice.
		for i, s := range f[:8] {
			v, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				return 0, 0, false
			}
			total += v
			if i == 7 {
				steal = v
			}
		}
		return total, steal, true
	}
	return 0, 0, false
}

// stealPct is the share of CPU time stolen between two /proc/stat samples.
func stealPct(stat1, stat2 string) (float64, bool) {
	t1, s1, ok1 := statCPUTotals(stat1)
	t2, s2, ok2 := statCPUTotals(stat2)
	if !ok1 || !ok2 || t2 <= t1 || s2 < s1 {
		return 0, false
	}
	return float64(s2-s1) * 100 / float64(t2-t1), true
}

// healthSampler takes the first /proc/stat sample when a census starts, so
// the second — taken when the census is done collecting — is at least
// healthStealGap later without the census waiting a second for nothing.
type healthSampler struct {
	stat1 string
	at    time.Time
}

func startHealthSampler() *healthSampler {
	return &healthSampler{stat1: readProcText("stat"), at: time.Now()}
}

func readProcText(rel string) string {
	b, err := os.ReadFile(filepath.Join(procRoot, rel))
	if err != nil {
		return ""
	}
	return string(b)
}

// finish reads the rest and builds the health line.
func (s *healthSampler) finish() *protocol.MachineHealth {
	if s.stat1 != "" {
		if wait := healthStealGap - time.Since(s.at); wait > 0 {
			time.Sleep(wait)
		}
	}
	return healthFromProc(procHealth{
		uptime: readProcText("uptime"), loadavg: readProcText("loadavg"), meminfo: readProcText("meminfo"),
		psiCPU: readProcText("pressure/cpu"), psiMem: readProcText("pressure/memory"), psiIO: readProcText("pressure/io"),
		stat1: s.stat1, stat2: readProcText("stat"),
	})
}
