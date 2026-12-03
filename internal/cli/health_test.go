package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// healthDaemon answers `health` and `capabilities` with the given values.
func healthDaemon(t *testing.T, h *protocol.HealthInfo, caps *protocol.Capabilities) *scriptedDaemon {
	t.Helper()
	return startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		switch req.Op {
		case protocol.OpHealth:
			c.send(&protocol.Response{Op: protocol.OpHealth, Health: h})
			return true
		case protocol.OpCaps:
			c.send(&protocol.Response{Op: protocol.OpCaps, Caps: caps})
			return true
		}
		return false
	})
}

func TestHealthTextReport(t *testing.T) {
	d := healthDaemon(t, &protocol.HealthInfo{
		Hostname: "node01", NumCPU: 8, UptimeS: 93784, LoadAvg: []float64{4, 2, 1},
		Pressure: map[string]protocol.PSI{"memory": {SomeAvg10: 12.5, FullAvg10: 3}},
		Memory:   &protocol.MemInfo{TotalKB: 16 << 20, AvailableKB: 4 << 20, SwapTotalKB: 2 << 20, SwapFreeKB: 1 << 20},
		GPUs: []protocol.GPUInfo{{Index: 0, Name: "RTX", UtilGPU: protocol.Ptr(97), UtilMem: protocol.Ptr(0), MemUsedMiB: protocol.Ptr(3000), MemTotalMiB: protocol.Ptr(12000), TempC: 71,
			ThrottleReasons: []string{"thermal"}}},
		GPUSource: "nvml", Warnings: []string{"io pressure unavailable"},
	}, nil)
	stdout, _, err := runCLI(t, "health", "-s", d.SID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"host: node01  cpus=8  uptime=1d2h\n",
		"load: 4.00 2.00 1.00  (50% of 8 cores, 1m)\n",
		"  memory  some 12.50 / 0.00 / 0.00   full  3.00 / 0.00 / 0.00\n",
		"mem:  12.0/16.0 GiB used  (4.0 GiB avail)   swap 1.0/2.0 GiB\n",
		"gpu (nvml):\n  [0] RTX\n      util 97% gpu / 0% mem   mem 3000/12000 MiB (25%)\n      71°C\n      throttled: thermal\n",
		"warn: io pressure unavailable\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("health does not print %q:\n%s", want, stdout)
		}
	}
	// --json is the daemon's structure, for a program.
	stdout, _, err = runCLI(t, "health", "-s", d.SID, "--json")
	if err != nil {
		t.Fatal(err)
	}
	if m := oneJSON(t, stdout); m["hostname"] != "node01" || m["num_cpu"] != float64(8) {
		t.Errorf("--json = %v", m)
	}
}

// Numbers no real host reports (no cores, no memory, a card with no memory,
// a load average of the wrong length) are printed as they are or left out.
// They never become a division by zero on the operator's terminal.
func TestHealthValuesNoHostWouldReport(t *testing.T) {
	d := healthDaemon(t, &protocol.HealthInfo{
		Hostname: "node01", NumCPU: 0, LoadAvg: []float64{1},
		Memory: &protocol.MemInfo{TotalKB: 0, AvailableKB: 1 << 20},
		GPUs:   []protocol.GPUInfo{{Index: -1, MemUsedMiB: protocol.Ptr(5), MemTotalMiB: protocol.Ptr(0), PowerW: 10}},
	}, nil)
	stdout, _, err := runCLI(t, "health", "-s", d.SID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout, "NaN") || strings.Contains(stdout, "Inf") {
		t.Errorf("health printed a number that is not one:\n%s", stdout)
	}
	if strings.Contains(stdout, "load:") {
		t.Errorf("a load average of one value was printed as three:\n%s", stdout)
	}
	if !strings.Contains(stdout, "mem 5/0 MiB (0%)") {
		t.Errorf("a card with no memory:\n%s", stdout)
	}
}

// A daemon that answers without the structure, or does not know the op, is
// an older daemon. The error says so; it is not an empty report.
func TestHealthAndCapabilitiesFromADaemonThatHasNone(t *testing.T) {
	empty := healthDaemon(t, nil, nil)
	for _, verb := range []string{"health", "capabilities"} {
		stdout, _, err := runCLI(t, verb, "-s", empty.SID)
		if err == nil || !strings.Contains(err.Error(), "old daemon?") || stdout != "" {
			t.Errorf("%s with an empty answer: %q, %v", verb, stdout, err)
		}
	}
	old := startScriptedDaemon(t, nil)
	for _, verb := range []string{"health", "caps"} {
		stdout, _, err := runCLI(t, verb, "-s", old.SID, "--json")
		if err == nil || !strings.Contains(err.Error(), "unknown op") || stdout != "" {
			t.Errorf("%s against a daemon without the op: %q, %v", verb, stdout, err)
		}
	}
}

func TestCapabilitiesTextReport(t *testing.T) {
	d := healthDaemon(t, nil, &protocol.Capabilities{HostTelemetry: true, GPUTelemetry: true, GPUSource: "nvidia-smi",
		GPUCount: 2, DriverVersion: "570.1", CUDAVersion: "12.8", GPUMetrics: []string{"util_gpu_pct", "temp_c"}})
	stdout, _, err := runCLI(t, "capabilities", "-s", d.SID)
	want := "host_telemetry: yes\ngpu_telemetry:  yes  via nvidia-smi (fallback)\ngpu_count: 2\ndriver: 570.1   cuda: 12.8\ngpu_metrics (2): util_gpu_pct, temp_c\n"
	if err != nil || stdout != want {
		t.Errorf("capabilities:\n%q\nwant\n%q (%v)", stdout, want, err)
	}

	off := healthDaemon(t, nil, &protocol.Capabilities{HostTelemetry: true, Note: "nvidia-smi not found"})
	stdout, _, err = runCLI(t, "capabilities", "-s", off.SID)
	if err != nil || stdout != "host_telemetry: yes\ngpu_telemetry:  no\nnote: nvidia-smi not found\n" {
		t.Errorf("no GPU source: %q, %v", stdout, err)
	}
}

// migCardJSON is a card in MIG mode as a daemon of this build reports it:
// no utilization (the driver has none for the whole card, and says so),
// three instances with their ids, processes tied to them.
const migCardJSON = `{"index":0,"name":"NVIDIA Example GPU 96G","uuid":"GPU-0f3a","pci_bus_id":"00000000:01:00.0",
 "util_note":"not supported in MIG mode",
 "mem_used_mib":46746,"mem_free_mib":50597,"mem_total_mib":97887,"mem_reserved_mib":543,
 "temp_c":64,"power_w":249.8,"power_limit_w":600,"clock_sm_mhz":2422,"clock_max_sm_mhz":2430,"clock_mem_mhz":12481,
 "perf_state":"P0","mig_enabled":true,"throttle_mask_read":true,
 "mig":[{"index":0,"profile":"2g.48gb","mem_used_mib":31633,"mem_total_mib":48512,"gpu_instance_id":1,"compute_instance_id":0,"uuid":"MIG-aa"},
        {"index":1,"profile":"1g.24gb","mem_used_mib":15048,"mem_total_mib":24192,"gpu_instance_id":5,"compute_instance_id":0,"uuid":"MIG-bb"},
        {"index":2,"profile":"1g.24gb","mem_used_mib":0,"mem_total_mib":24192,"gpu_instance_id":6,"compute_instance_id":0,"uuid":"MIG-cc"}],
 "processes":[{"pid":4101,"used_mem_mib":31498,"gpu_instance_id":1,"compute_instance_id":0},
              {"pid":4102,"used_mem_mib":9534,"gpu_instance_id":5,"compute_instance_id":0},
              {"pid":4103,"gpu_instance_id":5,"compute_instance_id":0}]}`

func decodeGPU(t *testing.T, raw string) protocol.GPUInfo {
	t.Helper()
	var g protocol.GPUInfo
	if err := json.Unmarshal([]byte(raw), &g); err != nil {
		t.Fatal(err)
	}
	return g
}

// The text view of a card in MIG mode: the mode on the card's line,
// utilization n/a with the driver's reason (never 0 %), one line per
// instance with its ids, and each process with the instance it runs in.
func TestHealthTextMIGCard(t *testing.T) {
	d := healthDaemon(t, &protocol.HealthInfo{Hostname: "node01", GPUSource: "nvml",
		GPUs: []protocol.GPUInfo{decodeGPU(t, migCardJSON)}}, nil)
	stdout, _, err := runCLI(t, "health", "-s", d.SID)
	if err != nil {
		t.Fatal(err)
	}
	want := "gpu (nvml):\n" +
		"  [0] NVIDIA Example GPU 96G  P0  MIG  GPU-0f3a\n" +
		"      util n/a (not supported in MIG mode)   mem 46746/97887 MiB (48%)\n" +
		"      64°C   250/600 W   sm 2422/2430 MHz  mem 12481 MHz\n" +
		"      mig [0] 2g.48gb  gi 1 ci 0   mem 31633/48512 MiB (65%)   MIG-aa\n" +
		"      mig [1] 1g.24gb  gi 5 ci 0   mem 15048/24192 MiB (62%)   MIG-bb\n" +
		"      mig [2] 1g.24gb  gi 6 ci 0   mem 0/24192 MiB (0%)   MIG-cc\n" +
		"      procs: pid 4101 (31498 MiB, gi 1 ci 0), pid 4102 (9534 MiB, gi 5 ci 0), pid 4103 (mem n/a, gi 5 ci 0)\n"
	if !strings.Contains(stdout, want) {
		t.Errorf("health of a MIG card:\n%s\nwant:\n%s", stdout, want)
	}
	if strings.Contains(stdout, "0% gpu") {
		t.Errorf("unreported utilization printed as a reading:\n%s", stdout)
	}
	// --json: the readings are absent and the reason is there.
	stdout, _, err = runCLI(t, "health", "-s", d.SID, "--json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout, "util_gpu_pct") || strings.Contains(stdout, "util_mem_pct") || !strings.Contains(stdout, `"util_note":"not supported in MIG mode"`) {
		t.Errorf("--json of a MIG card:\n%s", stdout)
	}
	// A MIG card whose instances were not listed says so; a process list
	// that was not read says why.
	g := decodeGPU(t, migCardJSON)
	g.MIG, g.Processes, g.ProcessesNote = nil, nil, "no permission"
	d = healthDaemon(t, &protocol.HealthInfo{Hostname: "node01", GPUSource: "nvml", GPUs: []protocol.GPUInfo{g}}, nil)
	stdout, _, _ = runCLI(t, "health", "-s", d.SID)
	if !strings.Contains(stdout, "      mig: no instance listed\n      procs: n/a (no permission)\n") {
		t.Errorf("unlisted instances and processes:\n%s", stdout)
	}
}

// A daemon from before utilization could be absent always sends it, and
// sends a MIG instance without ids, an idle instance without mem_used_mib.
// This client prints what it was given: 0 %, as that daemon claimed, and the
// instances without ids — and an omitted 0 as 0.
func TestHealthTextMIGCardFromAnOlderDaemon(t *testing.T) {
	old := decodeGPU(t, `{"index":0,"name":"NVIDIA Example GPU 96G","util_gpu_pct":0,"util_mem_pct":0,"mem_used_mib":46746,"mem_total_mib":97887,
		"perf_state":"P0","mig_enabled":true,"mig":[{"index":0,"profile":"1g.24gb","mem_total_mib":24192}],"processes":[{"pid":4101,"used_mem_mib":512}]}`)
	d := healthDaemon(t, &protocol.HealthInfo{Hostname: "node01", GPUSource: "nvml", GPUs: []protocol.GPUInfo{old}}, nil)
	stdout, _, err := runCLI(t, "health", "-s", d.SID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  [0] NVIDIA Example GPU 96G  P0  MIG\n",
		"      util 0% gpu / 0% mem   mem 46746/97887 MiB (48%)\n",
		"      mig [0] 1g.24gb   mem 0/24192 MiB (0%)\n",
		"      procs: pid 4101 (512 MiB)\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("missing %q:\n%s", want, stdout)
		}
	}
}
