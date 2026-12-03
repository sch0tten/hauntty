package daemon

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// gpusFromNVML must never panic and must honor its contract regardless of
// whether libnvidia-ml.so is present: on a host without the NVIDIA driver (e.g.
// CI runners) it returns (nil, false) so the caller falls back; on a GPU host
// it returns (gpus, true). We can't assume either environment, so assert the
// contract that holds in both.
func TestGpusFromNVMLContract(t *testing.T) {
	gpus, ok := gpusFromNVML()
	if !ok && gpus != nil {
		t.Fatalf("unavailable NVML must return nil slice, got %v", gpus)
	}
	if ok {
		for i, g := range gpus {
			if g.Name == "" && g.MemTotalMiB == nil {
				t.Errorf("gpu %d looks empty: %+v", i, g)
			}
		}
	}
}

func TestCstr(t *testing.T) {
	cases := map[string]string{
		"NVIDIA RTX\x00\x00\x00": "NVIDIA RTX",
		"\x00":                   "",
		"no-nul":                 "no-nul",
	}
	for in, want := range cases {
		if got := cstr([]byte(in)); got != want {
			t.Errorf("cstr(%q) = %q, want %q", in, got, want)
		}
	}
}

// GPU memory is read the way nvidia-smi reads it: v2, whose "used" is what
// processes allocated. An idle card is 0 used — v1 adds the driver's own
// reserve to "used", which is why an idle 96 GB card read mem=1/96G.
func TestDeviceMemoryPrefersV2(t *testing.T) {
	savedV1, savedV2 := nvmlMemInfo, nvmlMemInfoV2
	t.Cleanup(func() { nvmlMemInfo, nvmlMemInfoV2 = savedV1, savedV2 })
	const mib = 1 << 20
	v1 := func(_ uintptr, m *nvmlMemory) int32 {
		*m = nvmlMemory{Total: 97887 * mib, Free: 97308 * mib, Used: 579 * mib} // reserve counted as used
		return nvmlSuccess
	}
	var gotVersion uint32
	v2 := func(_ uintptr, m *nvmlMemoryV2) int32 {
		gotVersion = m.Version
		*m = nvmlMemoryV2{Version: m.Version, Total: 97887 * mib, Reserved: 579 * mib, Free: 97308 * mib, Used: 0}
		return nvmlSuccess
	}
	nvmlMemInfo, nvmlMemInfoV2 = v1, v2
	m, ok := deviceMemory(1)
	if !ok || m.used != 0 || m.reserved != 579 || m.total != 97887 || m.free != 97308 {
		t.Errorf("v2: %+v ok=%v", m, ok)
	}
	// The struct version the driver checks: sizeof (40, with C's padding) | 2<<24.
	if gotVersion != 0x02000028 || nvmlMemoryV2Version != 0x02000028 {
		t.Errorf("nvmlMemory_v2_t version = %#x, want 0x2000028", gotVersion)
	}
	// A driver that refuses v2 (or lacks the symbol) falls back to v1.
	nvmlMemInfoV2 = func(uintptr, *nvmlMemoryV2) int32 { return 25 } // NVML_ERROR_ARGUMENT_VERSION_MISMATCH
	if m, ok := deviceMemory(1); !ok || m.used != 579 || m.reserved != 0 {
		t.Errorf("v2 refused: %+v ok=%v", m, ok)
	}
	nvmlMemInfoV2 = nil
	if m, ok := deviceMemory(1); !ok || m.used != 579 {
		t.Errorf("no v2 symbol: %+v ok=%v", m, ok)
	}
	nvmlMemInfo = nil
	if _, ok := deviceMemory(1); ok {
		t.Error("no memory call at all must not read as zero memory")
	}
}

// nvmlProcessInfo is bound to nvmlDeviceGetComputeRunningProcesses_v3, whose
// argument nvml.h declares as nvmlProcessInfo_t = nvmlProcessInfo_v2_t:
// pid (unsigned int), usedGpuMemory (unsigned long long), gpuInstanceId and
// computeInstanceId (unsigned int). On the 64-bit ABIs this builds for the C
// struct is 24 bytes with the fields at 0, 8, 16 and 20; a Go struct that
// differs would read the driver's array at the wrong stride.
func TestNVMLProcessInfoLayout(t *testing.T) {
	var p nvmlProcessInfo
	if got := unsafe.Sizeof(p); got != 24 {
		t.Errorf("sizeof = %d, want 24", got)
	}
	for name, got := range map[string]uintptr{
		"pid": unsafe.Offsetof(p.Pid), "usedGpuMemory": unsafe.Offsetof(p.UsedGpuMemory),
		"gpuInstanceId": unsafe.Offsetof(p.GpuInstanceID), "computeInstanceId": unsafe.Offsetof(p.ComputeInstanceID),
	} {
		want := map[string]uintptr{"pid": 0, "usedGpuMemory": 8, "gpuInstanceId": 16, "computeInstanceId": 20}[name]
		if got != want {
			t.Errorf("offsetof(%s) = %d, want %d", name, got, want)
		}
	}
}

// stash sets one NVML binding to its zero value (nil: "not in the loaded
// library") for the test, and restores it after.
func stash[T any](t *testing.T, p *T) {
	t.Helper()
	old := *p
	var zero T
	*p = zero
	t.Cleanup(func() { *p = old })
}

// blankNVML unbinds every per-device call readGPU makes, so a test binds
// exactly the ones its fake driver answers and the rest read as absent.
func blankNVML(t *testing.T) {
	t.Helper()
	stash(t, &nvmlName)
	stash(t, &nvmlUUID)
	stash(t, &nvmlSerial)
	stash(t, &nvmlPciInfo)
	stash(t, &nvmlMemInfo)
	stash(t, &nvmlMemInfoV2)
	stash(t, &nvmlBar1)
	stash(t, &nvmlUtil)
	stash(t, &nvmlEnc)
	stash(t, &nvmlDec)
	stash(t, &nvmlTemp)
	stash(t, &nvmlTempThresh)
	stash(t, &nvmlFan)
	stash(t, &nvmlPower)
	stash(t, &nvmlPowerLimit)
	stash(t, &nvmlPowerMgmt)
	stash(t, &nvmlPowerDef)
	stash(t, &nvmlPowerConstr)
	stash(t, &nvmlClock)
	stash(t, &nvmlMaxClock)
	stash(t, &nvmlPstate)
	stash(t, &nvmlCompMode)
	stash(t, &nvmlPersist)
	stash(t, &nvmlMigMode)
	stash(t, &nvmlMigCount)
	stash(t, &nvmlMigHandle)
	stash(t, &nvmlMigGIID)
	stash(t, &nvmlMigCIID)
	stash(t, &nvmlThrottle)
	stash(t, &nvmlEccMode)
	stash(t, &nvmlEccTotal)
	stash(t, &nvmlRemapped)
	stash(t, &nvmlPcieGen)
	stash(t, &nvmlPcieWidth)
	stash(t, &nvmlPcieMaxGen)
	stash(t, &nvmlPcieMaxWid)
	stash(t, &nvmlPcieThrough)
	stash(t, &nvmlNvLinkState)
	stash(t, &nvmlCompProcs)
}

func putCString(p unsafe.Pointer, n uint32, s string) {
	copy(unsafe.Slice((*byte)(p), n), s+"\x00")
}

// The fake card: handle 1, in MIG mode with three instances (handles 101 to
// 103), as NVML answers for one: no utilization, no encoder or decoder
// reading, no fan, NVLink not supported; one ECC counter fails; three
// compute processes, each in an instance, one whose memory the driver does
// not report.
const migCard = uintptr(1)

func fakeMIGDriver(t *testing.T) {
	t.Helper()
	blankNVML(t)
	const mib = 1 << 20
	type inst struct {
		name, uuid  string
		gi, ci      uint32
		used, total uint64
	}
	insts := map[uintptr]inst{
		101: {"NVIDIA Example GPU 96G MIG 2g.48gb", "MIG-aa", 1, 0, 31633 * mib, 48512 * mib},
		102: {"NVIDIA Example GPU 96G MIG 1g.24gb", "MIG-bb", 5, 0, 15048 * mib, 24192 * mib},
		103: {"NVIDIA Example GPU 96G MIG 1g.24gb", "MIG-cc", 6, 0, 0, 24192 * mib},
	}
	nvmlName = func(dev uintptr, p unsafe.Pointer, n uint32) int32 {
		if i, ok := insts[dev]; ok {
			putCString(p, n, i.name)
		} else {
			putCString(p, n, "NVIDIA Example GPU 96G")
		}
		return nvmlSuccess
	}
	nvmlUUID = func(dev uintptr, p unsafe.Pointer, n uint32) int32 {
		if i, ok := insts[dev]; ok {
			putCString(p, n, i.uuid)
		} else {
			putCString(p, n, "GPU-0f3a")
		}
		return nvmlSuccess
	}
	notSupported := func(uintptr, *uint32, *uint32) int32 { return nvmlErrNotSupported }
	nvmlUtil = func(uintptr, *nvmlUtilization) int32 { return nvmlErrNotSupported }
	nvmlEnc, nvmlDec = notSupported, notSupported
	nvmlFan = func(uintptr, *uint32) int32 { return nvmlErrNotSupported }
	nvmlNvLinkState = func(uintptr, uint32, *uint32) int32 { return nvmlErrNotSupported }
	nvmlMemInfoV2 = func(dev uintptr, m *nvmlMemoryV2) int32 {
		if i, ok := insts[dev]; ok {
			*m = nvmlMemoryV2{Version: m.Version, Total: i.total, Free: i.total - i.used, Used: i.used}
			return nvmlSuccess
		}
		*m = nvmlMemoryV2{Version: m.Version, Total: 97887 * mib, Reserved: 543 * mib, Free: 50597 * mib, Used: 46746 * mib}
		return nvmlSuccess
	}
	nvmlMigMode = func(_ uintptr, cur, pend *uint32) int32 {
		*cur, *pend = featureEnabled, featureEnabled
		return nvmlSuccess
	}
	nvmlMigCount = func(_ uintptr, n *uint32) int32 { *n = 7; return nvmlSuccess }
	nvmlMigHandle = func(_ uintptr, i uint32, h *uintptr) int32 {
		if i >= 3 {
			return 6 // NVML_ERROR_NOT_FOUND: an empty slot
		}
		*h = 101 + uintptr(i)
		return nvmlSuccess
	}
	nvmlMigGIID = func(dev uintptr, id *uint32) int32 { *id = insts[dev].gi; return nvmlSuccess }
	nvmlMigCIID = func(dev uintptr, id *uint32) int32 { *id = insts[dev].ci; return nvmlSuccess }
	nvmlEccMode = func(_ uintptr, cur, pend *uint32) int32 {
		*cur, *pend = featureEnabled, featureEnabled
		return nvmlSuccess
	}
	nvmlEccTotal = func(_ uintptr, errType, counter uint32, n *uint64) int32 {
		if errType == eccCorrected && counter == eccAggregate {
			return nvmlErrNotSupported
		}
		*n = 0
		return nvmlSuccess
	}
	nvmlCompProcs = func(_ uintptr, count *uint32, infos *nvmlProcessInfo) int32 {
		procs := []nvmlProcessInfo{
			{Pid: 4101, UsedGpuMemory: 31498 * mib, GpuInstanceID: 1, ComputeInstanceID: 0},
			{Pid: 4102, UsedGpuMemory: 9534 * mib, GpuInstanceID: 5, ComputeInstanceID: 0},
			{Pid: 4103, UsedGpuMemory: nvmlValueNotAvailable, GpuInstanceID: 5, ComputeInstanceID: 0},
		}
		if *count < uint32(len(procs)) {
			*count = uint32(len(procs))
			return nvmlErrInsufficientLen
		}
		copy(unsafe.Slice(infos, *count), procs)
		*count = uint32(len(procs))
		return nvmlSuccess
	}
}

// A card in MIG mode: what the driver does not report is absent, with the
// reason, never a zero; the instances carry their ids and MIG UUIDs, and
// each process the ids of the instance it runs in.
func TestReadGPUInMIGMode(t *testing.T) {
	fakeMIGDriver(t)
	g := readGPU(0, migCard)

	if !g.MIGEnabled || g.UtilGPU != nil || g.UtilMem != nil || g.UtilNote != "not supported in MIG mode" {
		t.Errorf("utilization: gpu=%v mem=%v note=%q mig=%v", g.UtilGPU, g.UtilMem, g.UtilNote, g.MIGEnabled)
	}
	if g.UtilEncoder != nil || g.UtilDecoder != nil || g.FanSpeedPct != nil || g.NVLinkActiveLinks != nil {
		t.Errorf("unsupported readings must be absent: enc=%v dec=%v fan=%v nvlink=%v", g.UtilEncoder, g.UtilDecoder, g.FanSpeedPct, g.NVLinkActiveLinks)
	}
	if protocol.Deref(g.MemUsedMiB) != 46746 || protocol.Deref(g.MemTotalMiB) != 97887 {
		t.Errorf("memory = %v/%v", g.MemUsedMiB, g.MemTotalMiB)
	}
	if g.ECC == nil || g.ECC.AggregateCorrected != nil || g.ECC.VolatileCorrected == nil || *g.ECC.VolatileCorrected != 0 {
		t.Errorf("ecc: a failed counter is absent, a read 0 is 0: %+v", g.ECC)
	}

	wantMIG := []protocol.GPUInstance{
		{Index: 0, Profile: "2g.48gb", MemUsedMiB: protocol.Ptr(31633), MemTotalMiB: protocol.Ptr(48512), GPUInstanceID: protocol.Ptr(1), ComputeInstanceID: protocol.Ptr(0), UUID: "MIG-aa"},
		{Index: 1, Profile: "1g.24gb", MemUsedMiB: protocol.Ptr(15048), MemTotalMiB: protocol.Ptr(24192), GPUInstanceID: protocol.Ptr(5), ComputeInstanceID: protocol.Ptr(0), UUID: "MIG-bb"},
		{Index: 2, Profile: "1g.24gb", MemUsedMiB: protocol.Ptr(0), MemTotalMiB: protocol.Ptr(24192), GPUInstanceID: protocol.Ptr(6), ComputeInstanceID: protocol.Ptr(0), UUID: "MIG-cc"},
	}
	if !reflect.DeepEqual(g.MIG, wantMIG) {
		t.Errorf("mig = %s", mustJSON(t, g.MIG))
	}
	wantProcs := []protocol.GPUProcess{
		{PID: 4101, UsedMemMiB: protocol.Ptr(31498), GPUInstanceID: protocol.Ptr(1), ComputeInstanceID: protocol.Ptr(0)},
		{PID: 4102, UsedMemMiB: protocol.Ptr(9534), GPUInstanceID: protocol.Ptr(5), ComputeInstanceID: protocol.Ptr(0)},
		{PID: 4103, GPUInstanceID: protocol.Ptr(5), ComputeInstanceID: protocol.Ptr(0)},
	}
	if !reflect.DeepEqual(g.Processes, wantProcs) || g.ProcessesNote != "" {
		t.Errorf("processes = %s note=%q", mustJSON(t, g.Processes), g.ProcessesNote)
	}

	// On the wire: the fields are absent, the reason is there.
	raw := mustJSON(t, g)
	for _, absent := range []string{`"util_gpu_pct"`, `"util_mem_pct"`, `"util_encoder_pct"`, `"fan_speed_pct"`, `"nvlink_active_links"`, `"aggregate_corrected"`} {
		if strings.Contains(raw, absent) {
			t.Errorf("%s is in the JSON of a card that did not report it:\n%s", absent, raw)
		}
	}
	for _, present := range []string{`"util_note":"not supported in MIG mode"`, `"gpu_instance_id":6`, `"uuid":"MIG-cc"`, `"mem_used_mib":0`} {
		if !strings.Contains(raw, present) {
			t.Errorf("%s missing from:\n%s", present, raw)
		}
	}
}

// The same calls answering: every reading is present, a measured 0 included.
func TestReadGPUZeroIsAReading(t *testing.T) {
	fakeMIGDriver(t)
	nvmlMigMode = func(_ uintptr, cur, pend *uint32) int32 { *cur, *pend = 0, 0; return nvmlSuccess }
	nvmlUtil = func(_ uintptr, u *nvmlUtilization) int32 { *u = nvmlUtilization{}; return nvmlSuccess }
	zero := func(_ uintptr, v, p *uint32) int32 { *v, *p = 0, 167000; return nvmlSuccess }
	nvmlEnc, nvmlDec = zero, zero
	nvmlFan = func(_ uintptr, v *uint32) int32 { *v = 0; return nvmlSuccess }
	nvmlNvLinkState = func(_ uintptr, _ uint32, s *uint32) int32 { *s = 0; return nvmlSuccess }
	nvmlCompProcs = func(_ uintptr, count *uint32, infos *nvmlProcessInfo) int32 {
		// Outside MIG mode the driver sets the instance ids to 0xFFFFFFFF.
		*infos = nvmlProcessInfo{Pid: 4101, UsedGpuMemory: 512 << 20, GpuInstanceID: nvmlNoInstance, ComputeInstanceID: nvmlNoInstance}
		*count = 1
		return nvmlSuccess
	}
	g := readGPU(0, migCard)
	for name, p := range map[string]*int{"util_gpu": g.UtilGPU, "util_mem": g.UtilMem, "enc": g.UtilEncoder, "dec": g.UtilDecoder, "fan": g.FanSpeedPct, "nvlink": g.NVLinkActiveLinks} {
		if p == nil || *p != 0 {
			t.Errorf("%s = %v, want a reading of 0", name, p)
		}
	}
	if g.UtilNote != "" || g.MIG != nil {
		t.Errorf("note=%q mig=%v", g.UtilNote, g.MIG)
	}
	if len(g.Processes) != 1 || g.Processes[0].GPUInstanceID != nil || protocol.Deref(g.Processes[0].UsedMemMiB) != 512 {
		t.Errorf("processes outside MIG mode = %s", mustJSON(t, g.Processes))
	}
	raw := mustJSON(t, g)
	for _, present := range []string{`"util_gpu_pct":0`, `"util_mem_pct":0`, `"fan_speed_pct":0`, `"nvlink_active_links":0`} {
		if !strings.Contains(raw, present) {
			t.Errorf("%s missing from:\n%s", present, raw)
		}
	}
}

// Why a reading is absent is said in the driver's terms; a call the loaded
// library does not have is said too.
func TestUtilizationNotRead(t *testing.T) {
	blankNVML(t)
	if gpu, mem, note := readUtilization(migCard, false); gpu != nil || mem != nil || !strings.Contains(note, "not in the loaded NVML library") {
		t.Errorf("no symbol: %v %v %q", gpu, mem, note)
	}
	for rc, want := range map[int32]string{
		nvmlErrNotSupported: "not supported by this card or driver",
		nvmlErrNoPermission: "no permission",
		nvmlErrGPUIsLost:    "the GPU is lost (fell off the bus)",
		999:                 "NVML error 999",
	} {
		nvmlUtil = func(uintptr, *nvmlUtilization) int32 { return rc }
		if gpu, _, note := readUtilization(migCard, false); gpu != nil || note != want {
			t.Errorf("rc %d: %v %q, want %q", rc, gpu, note, want)
		}
	}
}

// A list of processes that could not be read is absent with a note, never
// an empty list; one longer than the first buffer is read again at the size
// the driver asks for, and listed up to maxGPUProcesses.
func TestComputeProcessesNotRead(t *testing.T) {
	blankNVML(t)
	if p, note := computeProcesses(migCard, true); p != nil || !strings.Contains(note, "not in the loaded NVML library") {
		t.Errorf("no symbol: %v %q", p, note)
	}
	nvmlCompProcs = func(uintptr, *uint32, *nvmlProcessInfo) int32 { return nvmlErrNoPermission }
	if p, note := computeProcesses(migCard, true); p != nil || note != "no permission" {
		t.Errorf("refused: %v %q", p, note)
	}
	const running = 70
	calls := 0
	nvmlCompProcs = func(_ uintptr, count *uint32, infos *nvmlProcessInfo) int32 {
		calls++
		if *count < running {
			*count = running // and nothing written: the buffer holds no readings
			return nvmlErrInsufficientLen
		}
		all := unsafe.Slice(infos, *count)
		for i := 0; i < running; i++ {
			all[i] = nvmlProcessInfo{Pid: uint32(5000 + i), UsedGpuMemory: 1 << 20, GpuInstanceID: nvmlNoInstance, ComputeInstanceID: nvmlNoInstance}
		}
		*count = running
		return nvmlSuccess
	}
	p, note := computeProcesses(migCard, false)
	if calls != 2 || note != "" || len(p) != maxGPUProcesses || p[0].PID != 5000 || p[maxGPUProcesses-1].PID != 5000+maxGPUProcesses-1 {
		t.Errorf("calls=%d note=%q listed=%d first=%+v", calls, note, len(p), p[0])
	}
	for _, q := range p {
		if q.PID == 0 {
			t.Fatal("an entry the driver did not write was listed as a process")
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
