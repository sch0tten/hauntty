package daemon

import (
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// inventory --health: machine health (ADR-0008). The GPU half of the same
// ask is in inv_gpu_test.go.

const (
	procUptime  = "64140.32 2049873.11\n"
	procLoadavg = "0.49 0.98 1.17 2/1893 4021337\n"
	procMeminfo = "MemTotal:       97517568 kB\nMemFree:         1200000 kB\nMemAvailable:   37748736 kB\nBuffers:          100 kB\nSwapTotal:       8388608 kB\nSwapFree:        8388608 kB\n"
	psiQuiet    = "some avg10=0.00 avg60=0.01 avg300=0.00 total=12345\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n"
)

// procStat is /proc/stat with n CPUs and the given aggregate columns
// (user nice system idle iowait irq softirq steal).
func procStat(n int, cols ...uint64) string {
	var b strings.Builder
	b.WriteString("cpu ")
	for _, c := range cols {
		b.WriteString(" " + uitoa(c))
	}
	b.WriteString(" 0 0\n")
	for i := 0; i < n; i++ {
		b.WriteString("cpu" + uitoa(uint64(i)) + " 1 0 1 100 0 0 0 0 0 0\n")
	}
	b.WriteString("intr 12345\nctxt 999\n")
	return b.String()
}

func uitoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var d []byte
	for ; v > 0; v /= 10 {
		d = append([]byte{byte('0' + v%10)}, d...)
	}
	return string(d)
}

func healthyProc() procHealth {
	return procHealth{uptime: procUptime, loadavg: procLoadavg, meminfo: procMeminfo,
		psiCPU: psiQuiet, psiMem: psiQuiet, psiIO: psiQuiet,
		stat1: procStat(32, 1000, 0, 500, 100000, 100, 0, 50, 0),
		stat2: procStat(32, 1010, 0, 505, 103160, 100, 0, 50, 0)}
}

func TestHealthFromProc(t *testing.T) {
	h := healthFromProc(healthyProc())
	if h.UptimeS != 64140.32 || !reflect.DeepEqual(h.Load, []float64{0.49, 0.98, 1.17}) || h.CPUs != 32 {
		t.Errorf("uptime=%v load=%v cpus=%d", h.UptimeS, h.Load, h.CPUs)
	}
	if h.MemTotalKB != 97517568 || h.MemAvailKB != 37748736 || h.SwapTotalKB != 8388608 || h.SwapUsedKB != 0 {
		t.Errorf("memory: %+v", h)
	}
	if h.PSI == nil || *h.PSI != (protocol.PressureTriple{}) {
		t.Errorf("psi = %+v", h.PSI)
	}
	if h.StealPct == nil || *h.StealPct != 0 {
		t.Errorf("steal = %v", h.StealPct)
	}
	if len(h.Flags) != 0 || h.Flags == nil {
		t.Errorf("a healthy machine has an empty, non-null flag list: %#v", h.Flags)
	}
}

// Every flag rule, at and beyond its threshold.
func TestHealthFlagRules(t *testing.T) {
	psi := func(v string) string { return "some avg10=" + v + " avg60=0.00 avg300=0.00 total=1\n" }
	for name, tt := range map[string]struct {
		change func(p *procHealth)
		want   []string
	}{
		"cpu pressure above 25": {func(p *procHealth) { p.psiCPU = psi("25.01") }, []string{"psi-cpu"}},
		"cpu pressure AT 25":    {func(p *procHealth) { p.psiCPU = psi("25.00") }, nil},
		"memory pressure":       {func(p *procHealth) { p.psiMem = psi("5.10") }, []string{"psi-mem"}},
		"memory pressure AT 5":  {func(p *procHealth) { p.psiMem = psi("5.00") }, nil},
		"io pressure":           {func(p *procHealth) { p.psiIO = psi("10.50") }, []string{"psi-io"}},
		"all three":             {func(p *procHealth) { p.psiCPU, p.psiMem, p.psiIO = psi("90"), psi("60"), psi("40") }, []string{"psi-cpu", "psi-mem", "psi-io"}},
		"load above 2 per cpu":  {func(p *procHealth) { p.loadavg = "64.50 10.00 5.00 1/1 1\n" }, []string{"load-high"}},
		"load AT 2 per cpu":     {func(p *procHealth) { p.loadavg = "64.00 10.00 5.00 1/1 1\n" }, nil},
		"memory below 10%":      {func(p *procHealth) { p.meminfo = "MemTotal: 1000000 kB\nMemAvailable: 99999 kB\n" }, []string{"mem-low"}},
		"memory AT 10%":         {func(p *procHealth) { p.meminfo = "MemTotal: 1000000 kB\nMemAvailable: 100000 kB\n" }, nil},
		"swap above 10% in use": {func(p *procHealth) {
			p.meminfo += "SwapTotal: 1000 kB\nSwapFree: 899 kB\n"
			p.meminfo = strings.Replace(p.meminfo, "SwapTotal:       8388608 kB\nSwapFree:        8388608 kB\n", "", 1)
		}, []string{"swap-used"}},
		"no swap configured": {func(p *procHealth) {
			p.meminfo = "MemTotal: 1000000 kB\nMemAvailable: 900000 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n"
		}, nil},
		"steal above 10%": {func(p *procHealth) {
			p.stat1, p.stat2 = procStat(2, 100, 0, 100, 1000, 0, 0, 0, 100), procStat(2, 150, 0, 120, 1100, 0, 0, 0, 130)
		}, []string{"steal-high"}},
		"steal AT 10%": {func(p *procHealth) {
			p.stat1, p.stat2 = procStat(2, 0, 0, 0, 0, 0, 0, 0, 0), procStat(2, 50, 0, 0, 40, 0, 0, 0, 10)
		}, nil},
	} {
		p := healthyProc()
		tt.change(&p)
		got := healthFromProc(p).Flags
		if len(got) == 0 && len(tt.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: flags = %v, want %v", name, got, tt.want)
		}
	}
	// steal = stolen / total between the two samples.
	p := healthyProc()
	p.stat1, p.stat2 = procStat(1, 100, 0, 100, 1000, 0, 0, 0, 100), procStat(1, 150, 0, 120, 1100, 0, 0, 0, 130)
	if h := healthFromProc(p); h.StealPct == nil || *h.StealPct != 15 {
		t.Errorf("steal = %v, want 15 (30 of 200 ticks)", h.StealPct)
	}
}

// PSI absent: no psi at all (the line says n/a), and no pressure flag — and
// a machine sampled once has no steal, never "0%".
func TestHealthWithoutPSIOrSecondSample(t *testing.T) {
	p := healthyProc()
	p.psiCPU, p.psiMem, p.psiIO = "", "", ""
	h := healthFromProc(p)
	if h.PSI != nil || len(h.Flags) != 0 {
		t.Errorf("no PSI: psi=%+v flags=%v", h.PSI, h.Flags)
	}
	// One of the three missing is absent too: a triple is all or nothing.
	p = healthyProc()
	p.psiIO = ""
	if h := healthFromProc(p); h.PSI != nil {
		t.Errorf("partial PSI must read as absent: %+v", h.PSI)
	}
	p = healthyProc()
	p.stat1 = ""
	if h := healthFromProc(p); h.StealPct != nil || h.CPUs != 32 {
		t.Errorf("one sample: steal=%v cpus=%d", h.StealPct, h.CPUs)
	}
	// A counter that went backwards (a CPU went offline) is no reading.
	p = healthyProc()
	p.stat1, p.stat2 = p.stat2, p.stat1
	if h := healthFromProc(p); h.StealPct != nil {
		t.Errorf("reversed samples: steal=%v", *h.StealPct)
	}
	// No /proc at all: no health line, said as a source.
	inv := &protocol.InventoryInfo{}
	recordHealth(inv, healthFromProc(procHealth{}), "procfs")
	if inv.Health != nil || inv.HealthThresholds == nil || sourceOf(inv, healthArea).Status != "unsupported" {
		t.Errorf("no /proc: health=%+v sources=%+v", inv.Health, inv.Sources)
	}
}

// The thresholds live in one place and travel with the census.
func TestThresholdsAreReadable(t *testing.T) {
	th := Thresholds()
	want := protocol.HealthThresholds{PSICPU: 25, PSIMem: 5, PSIIO: 10, LoadPerCPU: 2, MemAvailPct: 10, SwapUsedPct: 10, StealPct: 10,
		GPUHotMarginC: 10, GPUPowerMaxPct: 95, GPUBusyUtilPct: 50, GPUClockLowPct: 80, GPUThrottleMask: "0xec", GPUThrottleInform: "0x113"}
	if *th != want {
		t.Errorf("thresholds = %+v", *th)
	}
}
