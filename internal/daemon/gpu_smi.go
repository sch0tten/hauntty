package daemon

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// nvidia-smi fallback GPU reader. Used only when in-process NVML is
// unavailable (libnvidia-ml.so is absent or will not load on this host; the
// decision is made at run time, as there is one binary and no build variant). It shells out once with a hard timeout — a
// last-resort path, never the default when NVML is available, so its fork/exec
// tail latency is only paid when there's no better option. It returns a solid
// core metric set; the full bells-and-whistles surface is NVML-only.

// smiQueryFields are the --query-gpu fields, in order; parseSmiCSV maps by index.
const smiQueryFields = "index,name,uuid,utilization.gpu,utilization.memory,memory.used,memory.free,memory.total,temperature.gpu,power.draw,power.limit,clocks.current.sm,clocks.current.memory,pstate,pcie.link.gen.current,pcie.link.width.current"

// gpusFromSMI queries nvidia-smi for GPU telemetry. Returns (gpus, true) when
// nvidia-smi is present and runs; (nil, false) so the caller falls through to
// host-only otherwise.
func gpusFromSMI() ([]protocol.GPUInfo, bool) {
	smi, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	out, err := commandContext(ctx, smi,
		"--query-gpu="+smiQueryFields,
		"--format=csv,noheader,nounits",
	).Output()
	if err != nil {
		return nil, false
	}
	return parseSmiCSV(string(out)), true
}

// smiDriverVersion returns the NVIDIA driver version via nvidia-smi, for the
// capabilities query when NVML isn't the active source. "" if unavailable.
func smiDriverVersion() string {
	smi, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := commandContext(ctx, smi,
		"--query-gpu=driver_version", "--format=csv,noheader").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
}

// parseSmiCSV parses --format=csv,noheader,nounits output, one GPU per line,
// mapping columns positionally to smiQueryFields. nvidia-smi emits "[N/A]" /
// "[Not Supported]" for fields a board doesn't report. A reading that can
// truly be 0 (utilization, memory) is then absent, with util_note saying
// what nvidia-smi printed; one that cannot (temperature, power, clocks)
// degrades to 0, which GPUInfo omits.
func parseSmiCSV(out string) []protocol.GPUInfo {
	var gpus []protocol.GPUInfo
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		c := strings.Split(line, ",")
		for i := range c {
			c[i] = strings.TrimSpace(c[i])
		}
		if len(c) < 8 {
			continue
		}
		g := protocol.GPUInfo{
			Index:       atoiSafe(col(c, 0)),
			Name:        col(c, 1),
			UUID:        col(c, 2),
			MemUsedMiB:  smiInt(col(c, 5)),
			MemFreeMiB:  smiInt(col(c, 6)),
			MemTotalMiB: smiInt(col(c, 7)),
			TempC:       atoiSafe(col(c, 8)),
			PowerW:      atofSafe(col(c, 9)),
			PowerLimitW: atofSafe(col(c, 10)),
			ClockSMMHz:  atoiSafe(col(c, 11)),
			ClockMemMHz: atoiSafe(col(c, 12)),
			PerfState:   col(c, 13), // already "P0".."P15"
			PCIeGen:     atoiSafe(col(c, 14)),
			PCIeWidth:   atoiSafe(col(c, 15)),
		}
		g.UtilGPU, g.UtilMem, g.UtilNote = smiUtil(col(c, 3), col(c, 4), false)
		gpus = append(gpus, g)
	}
	return gpus
}

func col(c []string, i int) string {
	if i < len(c) {
		return c[i]
	}
	return ""
}

// atoiSafe parses an int, tolerating "[N/A]" / "[Not Supported]" as 0.
func atoiSafe(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

// smiInt parses a reading that can truly be 0: nil when nvidia-smi printed
// something other than a number ("[N/A]", "[Not Supported]").
func smiInt(s string) *int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return nil
	}
	return &n
}

// smiUtil reads the GPU and memory utilization columns. When either is not
// a number, the note says what nvidia-smi printed in its place (a card in
// MIG mode prints [N/A]); mig adds that the card is in MIG mode, where the
// query says so.
func smiUtil(gpuCol, memCol string, mig bool) (gpu, mem *int, note string) {
	gpu, mem = smiInt(gpuCol), smiInt(memCol)
	if gpu != nil && mem != nil {
		return gpu, mem, ""
	}
	raw := gpuCol
	if gpu != nil {
		raw = memCol
	}
	raw = strings.TrimSpace(raw)
	if len(raw) > 32 {
		raw = raw[:32]
	}
	if raw == "" {
		note = "nvidia-smi printed nothing"
	} else {
		note = "nvidia-smi printed " + raw
	}
	if mig {
		note += " in MIG mode"
	}
	return gpu, mem, note
}

func atofSafe(s string) float64 {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return f
}
