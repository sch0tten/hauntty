package daemon

import "github.com/sch0tten/hauntty/internal/protocol"

// nvmlMetricKeys are the per-GPU metrics in-process NVML can populate (the
// full surface). smiMetricKeys are the reduced set the nvidia-smi fallback provides.
// Reported by the capabilities query so an agent knows what to expect before
// asking for health.
var (
	nvmlMetricKeys = []string{
		"name", "uuid", "serial", "pci_bus_id",
		"util_gpu", "util_mem", "util_encoder", "util_decoder",
		"mem_used", "mem_free", "mem_total", "bar1",
		"temp", "temp_slowdown", "temp_shutdown", "fan",
		"power", "power_limit", "power_default_limit", "power_min_max",
		"clocks_sm_mem_gfx_video", "clocks_max", "perf_state",
		"compute_mode", "persistence_mode", "mig", "throttle_reasons",
		"ecc", "remapped_rows",
		"pcie_gen_width", "pcie_throughput", "nvlink", "processes",
	}
	smiMetricKeys = []string{
		"name", "uuid", "util_gpu", "util_mem",
		"mem_used", "mem_free", "mem_total", "temp",
		"power", "power_limit", "clocks_sm", "clocks_mem",
		"perf_state", "pcie_gen", "pcie_width",
	}
)

// gatherCapabilities reports what telemetry this daemon can serve. Host
// telemetry (procfs) is always available; GPU telemetry depends on the host's
// driver and OS, resolved at run time the same way gatherGPUs picks a source.
func gatherCapabilities() *protocol.Capabilities {
	c := &protocol.Capabilities{HostTelemetry: true, Inventory: true, GuestReply: guestReplyMode()}
	if gpuUnsupportedNote != "" {
		c.Note = gpuUnsupportedNote
		return c
	}

	if ok, count, driver, nvml, cuda := nvmlCaps(); ok {
		c.GPUTelemetry = true
		c.GPUSource = "nvml"
		c.GPUCount = count
		c.DriverVersion = driver
		c.NVMLVersion = nvml
		c.CUDAVersion = cuda
		c.GPUMetrics = nvmlMetricKeys
		return c
	}

	if drv := smiDriverVersion(); drv != "" {
		c.GPUTelemetry = true
		c.GPUSource = "nvidia-smi"
		c.DriverVersion = drv
		c.GPUMetrics = smiMetricKeys
		c.Note = "NVML unavailable; using nvidia-smi fallback (reduced metric set)"
		return c
	}

	c.Note = "no NVIDIA driver (libnvidia-ml.so and nvidia-smi both unavailable)"
	return c
}
