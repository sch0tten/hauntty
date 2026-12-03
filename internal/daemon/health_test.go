package daemon

import (
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestParseSmiCSV(t *testing.T) {
	// Field order matches smiQueryFields: index,name,uuid,util.gpu,util.mem,
	// mem.used,mem.free,mem.total,temp,power.draw,power.limit,clocks.sm,
	// clocks.mem,pstate,pcie.gen,pcie.width. Second GPU exercises "[N/A]".
	out := "0, NVIDIA Example GPU 96G, GPU-abc123, 0, 0, 66478, 31409, 97887, 52, 16.60, 300.00, 2100, 9500, P0, 5, 16\n" +
		"1, NVIDIA GeForce RTX 3090, GPU-def456, 73, 41, 12000, 12576, 24576, [N/A], [Not Supported], 350.00, 1800, 9750, P2, 4, 16\n"

	gpus := parseSmiCSV(out)
	if len(gpus) != 2 {
		t.Fatalf("got %d GPUs, want 2", len(gpus))
	}

	a := gpus[0]
	if a.Index != 0 || a.Name != "NVIDIA Example GPU 96G" || a.UUID != "GPU-abc123" {
		t.Errorf("gpu0 identity wrong: %+v", a)
	}
	if protocol.Deref(a.MemUsedMiB) != 66478 || protocol.Deref(a.MemFreeMiB) != 31409 || protocol.Deref(a.MemTotalMiB) != 97887 {
		t.Errorf("gpu0 memory wrong: %+v", a)
	}
	if a.TempC != 52 || a.PowerW != 16.60 || a.PowerLimitW != 300.0 {
		t.Errorf("gpu0 temp/power wrong: %+v", a)
	}
	if a.ClockSMMHz != 2100 || a.ClockMemMHz != 9500 || a.PerfState != "P0" {
		t.Errorf("gpu0 clocks/pstate wrong: %+v", a)
	}
	if a.PCIeGen != 5 || a.PCIeWidth != 16 {
		t.Errorf("gpu0 pcie wrong: %+v", a)
	}

	b := gpus[1]
	if b.Index != 1 || protocol.Deref(b.UtilGPU) != 73 || protocol.Deref(b.UtilMem) != 41 || b.PerfState != "P2" {
		t.Errorf("gpu1 fields wrong: %+v", b)
	}
	// "[N/A]" / "[Not Supported]" degrade to 0, not break the line.
	if b.TempC != 0 || b.PowerW != 0 {
		t.Errorf("gpu1 N/A fields should be 0: %+v", b)
	}
}

// A card in MIG mode: nvidia-smi prints [N/A] for its utilization. That is
// not 0 %: the fields are absent and the note says what was printed. A
// memory column that is not a number is absent too; a 0 that was printed is
// a reading.
func TestParseSmiCSVUtilizationNotReported(t *testing.T) {
	out := "0, NVIDIA Example GPU 96G, GPU-0f3a, [N/A], [N/A], 46746, 50597, 97887, 64, 249.83, 600.00, 2422, 12481, P0, 5, 16\n" +
		"1, NVIDIA Example GPU 96G, GPU-77c1, 0, 0, [Not Supported], [Not Supported], [Not Supported], 35, 15.58, 300.00, 180, 405, P8, 1, 16\n"
	gpus := parseSmiCSV(out)
	if len(gpus) != 2 {
		t.Fatalf("got %d GPUs", len(gpus))
	}
	mig, idle := gpus[0], gpus[1]
	if mig.UtilGPU != nil || mig.UtilMem != nil || mig.UtilNote != "nvidia-smi printed [N/A]" {
		t.Errorf("[N/A] utilization: gpu=%v mem=%v note=%q", mig.UtilGPU, mig.UtilMem, mig.UtilNote)
	}
	if protocol.Deref(mig.MemUsedMiB) != 46746 {
		t.Errorf("memory of the MIG card: %v", mig.MemUsedMiB)
	}
	if idle.UtilGPU == nil || *idle.UtilGPU != 0 || idle.UtilNote != "" {
		t.Errorf("a printed 0 is a reading: gpu=%v note=%q", idle.UtilGPU, idle.UtilNote)
	}
	if idle.MemUsedMiB != nil || idle.MemFreeMiB != nil || idle.MemTotalMiB != nil {
		t.Errorf("[Not Supported] memory must be absent: %v %v %v", idle.MemUsedMiB, idle.MemFreeMiB, idle.MemTotalMiB)
	}
	// One column a number, the other not: the number stays, the note names
	// what was printed instead.
	gpu, mem, note := smiUtil("12", "[Not Supported]", true)
	if protocol.Deref(gpu) != 12 || mem != nil || note != "nvidia-smi printed [Not Supported] in MIG mode" {
		t.Errorf("mixed: %v %v %q", gpu, mem, note)
	}
}

func TestParseSmiCSVEmptyAndShort(t *testing.T) {
	if g := parseSmiCSV(""); g != nil {
		t.Errorf("empty input should yield nil, got %v", g)
	}
	if g := parseSmiCSV("\n  \n"); len(g) != 0 {
		t.Errorf("blank lines should yield no GPUs, got %v", g)
	}
	// Fewer than 8 columns (the required core) is skipped, not panicked on.
	if g := parseSmiCSV("0, only-three, GPU-x"); len(g) != 0 {
		t.Errorf("short line should be skipped, got %v", g)
	}
}
