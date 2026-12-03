package daemon

import (
	"os"
	"runtime"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// gatherHealth builds a host-health snapshot on the remote side: load average,
// PSI pressure, and memory from /proc (via prometheus/procfs; sysctl on darwin,
// health_darwin.go), always — plus
// GPU telemetry, chosen at run time by gatherGPUs (NVML, else nvidia-smi).
// Every metric is best-effort — a missing one becomes a warning or a note,
// never a failed request.
func gatherHealth() *protocol.HealthInfo {
	h := &protocol.HealthInfo{
		NumCPU: runtime.NumCPU(),
	}

	if hn, err := os.Hostname(); err == nil {
		h.Hostname = hn
	}
	gatherHostTelemetry(h)
	gatherGPUs(h)
	return h
}

// gatherGPUs fills in GPU telemetry using a purely runtime decision tree —
// one binary, no build variants:
//
//  1. NVML in-process (libnvidia-ml.so dlopen'd via purego) — full metric set.
//  2. nvidia-smi CLI — a reduced core set, used only when NVML is unavailable
//     (so its fork/exec tail latency is a last resort, never the default).
//  3. neither — host telemetry only; GPU is reported absent via a note.
//
// A CPU-only host (or a kernel/driver without NVIDIA) is healthy, not an error.
func gatherGPUs(h *protocol.HealthInfo) {
	if gpuUnsupportedNote != "" {
		h.GPUNote = gpuUnsupportedNote
		return
	}
	if gpus, ok := gpusFromNVML(); ok {
		h.GPUSource = "nvml"
		h.GPUs = gpus
		if len(gpus) == 0 {
			h.GPUNote = "NVML found no GPUs"
		}
		return
	}
	if gpus, ok := gpusFromSMI(); ok {
		h.GPUSource = "nvidia-smi"
		h.GPUs = gpus
		if len(gpus) == 0 {
			h.GPUNote = "nvidia-smi found no GPUs"
		}
		return
	}
	h.GPUNote = "no NVIDIA driver (libnvidia-ml.so and nvidia-smi both unavailable)"
}
