package daemon

import (
	"fmt"
	"math"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// In-process GPU telemetry via NVML. We dlopen the NVIDIA driver's own
// libnvidia-ml.so.1 through purego at runtime (no cgo), so the build stays
// cgo-free and cross-compilable. purego pulls dlopen/dlsym from libc, which is
// why the binary dynamically links glibc (present on every mainstream Linux).
// When the library or a symbol is absent at runtime, the reader reports
// unavailable and the caller falls back to nvidia-smi, then to host-only — the
// gate is entirely runtime, so this is a single binary, not a build variant.

// The NVML enumeration values this file passes.
const (
	nvmlSuccess            = 0
	nvmlErrNotSupported    = 3 // NVML_ERROR_NOT_SUPPORTED
	nvmlErrNoPermission    = 4 // NVML_ERROR_NO_PERMISSION
	nvmlErrInsufficientLen = 7
	nvmlErrGPUIsLost       = 15 // NVML_ERROR_GPU_IS_LOST

	// nvmlValueNotAvailable is NVML_VALUE_NOT_AVAILABLE, (-1), in an
	// unsigned long long field: "the driver has no value for this".
	nvmlValueNotAvailable = math.MaxUint64
	// nvmlNoInstance is the instance id nvmlProcessInfo_t carries when MIG
	// is not enabled (0xFFFFFFFF).
	nvmlNoInstance = math.MaxUint32

	tempGPU         = 0 // NVML_TEMPERATURE_GPU
	threshShutdown  = 0 // NVML_TEMPERATURE_THRESHOLD_SHUTDOWN
	threshSlowdown  = 1 // NVML_TEMPERATURE_THRESHOLD_SLOWDOWN
	clockGraphics   = 0 // NVML_CLOCK_GRAPHICS
	clockSM         = 1 // NVML_CLOCK_SM
	clockMem        = 2 // NVML_CLOCK_MEM
	clockVideo      = 3 // NVML_CLOCK_VIDEO
	pcieUtilTx      = 0 // NVML_PCIE_UTIL_TX_BYTES (KB/s)
	pcieUtilRx      = 1 // NVML_PCIE_UTIL_RX_BYTES
	eccCorrected    = 0 // NVML_MEMORY_ERROR_TYPE_CORRECTED
	eccUncorrected  = 1 // NVML_MEMORY_ERROR_TYPE_UNCORRECTED
	eccVolatile     = 0 // NVML_VOLATILE_ECC
	eccAggregate    = 1 // NVML_AGGREGATE_ECC
	featureEnabled  = 1 // NVML_FEATURE_ENABLED
	nvmlPstateUnk   = 32
	nvLinkMaxLinks  = 18
	maxGPUProcesses = 64
)

// throttle reason bits (nvmlClocksThrottleReasons*), mapped to human strings.
// Only "pressure" reasons are surfaced — idle/app-clock/display aren't stalls.
var throttleBits = []struct {
	mask uint64
	name string
}{
	{0x0000000000000004, "sw_power_cap"},
	{0x0000000000000008, "hw_slowdown"},
	{0x0000000000000020, "sw_thermal_slowdown"},
	{0x0000000000000040, "hw_thermal_slowdown"},
	{0x0000000000000080, "hw_power_brake"},
}

type nvmlMemory struct{ Total, Free, Used uint64 }

// nvmlMemoryV2 mirrors nvmlMemory_v2_t. Go pads Version to 8 bytes as the C
// ABI does (40 bytes). In v2 Used is what processes have ALLOCATED and the
// driver's own bookkeeping is Reserved; v1's Used is the sum of the two, so
// an idle 96 GB card reads several hundred MiB "used" there while nvidia-smi
// (which reads v2) says 0.
type nvmlMemoryV2 struct {
	Version                     uint32
	Total, Reserved, Free, Used uint64
}

// nvmlMemoryV2Version is NVML_STRUCT_VERSION(Memory, 2): sizeof | 2<<24.
const nvmlMemoryV2Version = uint32(unsafe.Sizeof(nvmlMemoryV2{})) | 2<<24

type nvmlBAR1 struct{ Total, Free, Used uint64 }
type nvmlUtilization struct{ GPU, Memory uint32 }

// nvmlProcessInfo mirrors nvmlProcessInfo_v2_t, which nvml.h (NVML 13.5,
// NVIDIA/go-nvml gen/nvml/nvml.h) also names nvmlProcessInfo_t and passes
// to nvmlDeviceGetComputeRunningProcesses_v3:
//
//	unsigned int pid; unsigned long long usedGpuMemory;
//	unsigned int gpuInstanceId; unsigned int computeInstanceId;
//
// Go inserts 4 bytes of padding after Pid to 8-align UsedGpuMemory, as the
// C ABI does: 24 bytes, offsets 0, 8, 16, 20 (TestNVMLProcessInfoLayout).
// The instance ids are 0xFFFFFFFF when MIG is not enabled, and
// usedGpuMemory can be NVML_VALUE_NOT_AVAILABLE.
type nvmlProcessInfo struct {
	Pid               uint32
	UsedGpuMemory     uint64
	GpuInstanceID     uint32
	ComputeInstanceID uint32
}

var (
	nvmlOnce  sync.Once
	nvmlReady bool

	// System
	nvmlInitV2     func() int32
	nvmlShutdownFn func() int32
	nvmlDriverVer  func(unsafe.Pointer, uint32) int32
	nvmlNVMLVer    func(unsafe.Pointer, uint32) int32
	nvmlCudaVer    func(*int32) int32
	nvmlCount      func(*uint32) int32
	nvmlHandle     func(uint32, *uintptr) int32

	// Identity
	nvmlName    func(uintptr, unsafe.Pointer, uint32) int32
	nvmlUUID    func(uintptr, unsafe.Pointer, uint32) int32
	nvmlSerial  func(uintptr, unsafe.Pointer, uint32) int32
	nvmlPciInfo func(uintptr, unsafe.Pointer) int32

	// Utilization / memory
	nvmlMemInfo   func(uintptr, *nvmlMemory) int32
	nvmlMemInfoV2 func(uintptr, *nvmlMemoryV2) int32
	nvmlBar1      func(uintptr, *nvmlBAR1) int32
	nvmlUtil      func(uintptr, *nvmlUtilization) int32
	nvmlEnc       func(uintptr, *uint32, *uint32) int32
	nvmlDec       func(uintptr, *uint32, *uint32) int32

	// Thermal / power / fan
	nvmlTemp        func(uintptr, uint32, *uint32) int32
	nvmlTempThresh  func(uintptr, uint32, *uint32) int32
	nvmlFan         func(uintptr, *uint32) int32
	nvmlPower       func(uintptr, *uint32) int32
	nvmlPowerLimit  func(uintptr, *uint32) int32
	nvmlPowerMgmt   func(uintptr, *uint32) int32
	nvmlPowerDef    func(uintptr, *uint32) int32
	nvmlPowerConstr func(uintptr, *uint32, *uint32) int32

	// Clocks / state
	nvmlClock     func(uintptr, uint32, *uint32) int32
	nvmlMaxClock  func(uintptr, uint32, *uint32) int32
	nvmlPstate    func(uintptr, *uint32) int32
	nvmlCompMode  func(uintptr, *uint32) int32
	nvmlPersist   func(uintptr, *uint32) int32
	nvmlMigMode   func(uintptr, *uint32, *uint32) int32
	nvmlMigCount  func(uintptr, *uint32) int32
	nvmlMigHandle func(uintptr, uint32, *uintptr) int32
	nvmlMigGIID   func(uintptr, *uint32) int32
	nvmlMigCIID   func(uintptr, *uint32) int32
	nvmlThrottle  func(uintptr, *uint64) int32

	// Reliability
	nvmlEccMode  func(uintptr, *uint32, *uint32) int32
	nvmlEccTotal func(uintptr, uint32, uint32, *uint64) int32
	nvmlRemapped func(uintptr, *uint32, *uint32, *uint32, *uint32) int32

	// PCIe
	nvmlPcieGen     func(uintptr, *uint32) int32
	nvmlPcieWidth   func(uintptr, *uint32) int32
	nvmlPcieMaxGen  func(uintptr, *uint32) int32
	nvmlPcieMaxWid  func(uintptr, *uint32) int32
	nvmlPcieThrough func(uintptr, uint32, *uint32) int32

	// NVLink / processes
	nvmlNvLinkState func(uintptr, uint32, *uint32) int32
	nvmlCompProcs   func(uintptr, *uint32, *nvmlProcessInfo) int32
)

// reg binds one symbol, isolating a missing-symbol panic so optional/newer NVML
// functions that an old driver lacks just stay nil (guarded at call sites)
// instead of disabling the whole NVML path.
func reg(fptr any, lib uintptr, name string) {
	defer func() { _ = recover() }()
	purego.RegisterLibFunc(fptr, lib, name)
}

func nvmlLoad() {
	lib, err := purego.Dlopen("libnvidia-ml.so.1", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return
	}
	reg(&nvmlInitV2, lib, "nvmlInit_v2")
	reg(&nvmlShutdownFn, lib, "nvmlShutdown")
	reg(&nvmlDriverVer, lib, "nvmlSystemGetDriverVersion")
	reg(&nvmlNVMLVer, lib, "nvmlSystemGetNVMLVersion")
	reg(&nvmlCudaVer, lib, "nvmlSystemGetCudaDriverVersion_v2")
	reg(&nvmlCount, lib, "nvmlDeviceGetCount_v2")
	reg(&nvmlHandle, lib, "nvmlDeviceGetHandleByIndex_v2")

	reg(&nvmlName, lib, "nvmlDeviceGetName")
	reg(&nvmlUUID, lib, "nvmlDeviceGetUUID")
	reg(&nvmlSerial, lib, "nvmlDeviceGetSerial")
	reg(&nvmlPciInfo, lib, "nvmlDeviceGetPciInfo_v3")

	reg(&nvmlMemInfo, lib, "nvmlDeviceGetMemoryInfo")
	reg(&nvmlMemInfoV2, lib, "nvmlDeviceGetMemoryInfo_v2")
	reg(&nvmlBar1, lib, "nvmlDeviceGetBAR1MemoryInfo")
	reg(&nvmlUtil, lib, "nvmlDeviceGetUtilizationRates")
	reg(&nvmlEnc, lib, "nvmlDeviceGetEncoderUtilization")
	reg(&nvmlDec, lib, "nvmlDeviceGetDecoderUtilization")

	reg(&nvmlTemp, lib, "nvmlDeviceGetTemperature")
	reg(&nvmlTempThresh, lib, "nvmlDeviceGetTemperatureThreshold")
	reg(&nvmlFan, lib, "nvmlDeviceGetFanSpeed")
	reg(&nvmlPower, lib, "nvmlDeviceGetPowerUsage")
	reg(&nvmlPowerLimit, lib, "nvmlDeviceGetEnforcedPowerLimit")
	reg(&nvmlPowerMgmt, lib, "nvmlDeviceGetPowerManagementLimit")
	reg(&nvmlPowerDef, lib, "nvmlDeviceGetPowerManagementDefaultLimit")
	reg(&nvmlPowerConstr, lib, "nvmlDeviceGetPowerManagementLimitConstraints")

	reg(&nvmlClock, lib, "nvmlDeviceGetClockInfo")
	reg(&nvmlMaxClock, lib, "nvmlDeviceGetMaxClockInfo")
	reg(&nvmlPstate, lib, "nvmlDeviceGetPerformanceState")
	reg(&nvmlCompMode, lib, "nvmlDeviceGetComputeMode")
	reg(&nvmlPersist, lib, "nvmlDeviceGetPersistenceMode")
	reg(&nvmlMigMode, lib, "nvmlDeviceGetMigMode")
	reg(&nvmlMigCount, lib, "nvmlDeviceGetMaxMigDeviceCount")
	reg(&nvmlMigHandle, lib, "nvmlDeviceGetMigDeviceHandleByIndex")
	// nvmlReturn_t nvmlDeviceGetGpuInstanceId(nvmlDevice_t, unsigned int *)
	// and nvmlDeviceGetComputeInstanceId, the same shape: called with a
	// MIG device handle.
	reg(&nvmlMigGIID, lib, "nvmlDeviceGetGpuInstanceId")
	reg(&nvmlMigCIID, lib, "nvmlDeviceGetComputeInstanceId")
	reg(&nvmlThrottle, lib, "nvmlDeviceGetCurrentClocksThrottleReasons")

	reg(&nvmlEccMode, lib, "nvmlDeviceGetEccMode")
	reg(&nvmlEccTotal, lib, "nvmlDeviceGetTotalEccErrors")
	reg(&nvmlRemapped, lib, "nvmlDeviceGetRemappedRows")

	reg(&nvmlPcieGen, lib, "nvmlDeviceGetCurrPcieLinkGeneration")
	reg(&nvmlPcieWidth, lib, "nvmlDeviceGetCurrPcieLinkWidth")
	reg(&nvmlPcieMaxGen, lib, "nvmlDeviceGetMaxPcieLinkGeneration")
	reg(&nvmlPcieMaxWid, lib, "nvmlDeviceGetMaxPcieLinkWidth")
	reg(&nvmlPcieThrough, lib, "nvmlDeviceGetPcieThroughput")

	reg(&nvmlNvLinkState, lib, "nvmlDeviceGetNvLinkState")
	reg(&nvmlCompProcs, lib, "nvmlDeviceGetComputeRunningProcesses_v3")

	// The core set must be present to read anything at all.
	nvmlReady = nvmlInitV2 != nil && nvmlShutdownFn != nil &&
		nvmlCount != nil && nvmlHandle != nil
}

// nvmlSession initializes NVML, runs fn, and shuts down. Returns false if NVML
// is unavailable or init fails.
func nvmlSession(fn func()) bool {
	nvmlOnce.Do(nvmlLoad)
	if !nvmlReady || nvmlInitV2() != nvmlSuccess {
		return false
	}
	defer nvmlShutdownFn()
	fn()
	return true
}

// gpusFromNVML reads every supported per-GPU metric. Per-field NVML errors are
// tolerated: the field is absent (protocol.GPUInfo says how each kind of
// field shows it). Returns (nil, false) when NVML is unavailable so the
// caller falls back to nvidia-smi.
func gpusFromNVML() ([]protocol.GPUInfo, bool) {
	var gpus []protocol.GPUInfo
	ok := nvmlSession(func() {
		var count uint32
		if nvmlCount(&count) != nvmlSuccess {
			return
		}
		gpus = make([]protocol.GPUInfo, 0, count)
		for i := uint32(0); i < count; i++ {
			var dev uintptr
			if nvmlHandle(i, &dev) != nvmlSuccess {
				continue
			}
			gpus = append(gpus, readGPU(i, dev))
		}
	})
	return gpus, ok
}

func readGPU(i uint32, dev uintptr) protocol.GPUInfo {
	g := protocol.GPUInfo{Index: int(i)}

	g.Name = strCall(nvmlName, dev, 96)
	g.UUID = strCall(nvmlUUID, dev, 96)
	g.Serial = strCall(nvmlSerial, dev, 32)
	g.PCIBusID = pciBusID(dev)

	// MIG mode first: it is why several readings below are not there.
	g.MIGEnabled = migEnabled(dev)

	g.UtilGPU, g.UtilMem, g.UtilNote = readUtilization(dev, g.MIGEnabled)
	g.UtilEncoder = u32Pair(nvmlEnc, dev)
	g.UtilDecoder = u32Pair(nvmlDec, dev)

	if m, ok := deviceMemory(dev); ok {
		g.MemUsedMiB, g.MemFreeMiB, g.MemTotalMiB = &m.used, &m.free, &m.total
		g.MemReservedMiB = m.reserved
	}
	if nvmlBar1 != nil {
		var b nvmlBAR1
		if nvmlBar1(dev, &b) == nvmlSuccess {
			g.BAR1UsedMiB = protocol.Ptr(mibOf(b.Used))
			g.BAR1TotalMiB = mibOf(b.Total)
		}
	}

	g.TempC = u32Call(nvmlTempArg(tempGPU), dev)
	g.TempSlowdownC = u32Call(nvmlThreshArg(threshSlowdown), dev)
	g.TempShutdownC = u32Call(nvmlThreshArg(threshShutdown), dev)
	g.FanSpeedPct = u32Ptr(nvmlFan, dev)

	g.PowerW = wattsCall(nvmlPower, dev)
	g.PowerLimitW = wattsCall(nvmlPowerLimit, dev)
	g.PowerDefaultLimitW = wattsCall(nvmlPowerDef, dev)
	if nvmlPowerConstr != nil {
		var lo, hi uint32
		if nvmlPowerConstr(dev, &lo, &hi) == nvmlSuccess {
			g.PowerMinLimitW = float64(lo) / 1000
			g.PowerMaxLimitW = float64(hi) / 1000
		}
	}

	g.ClockGraphicsMHz = u32Call(nvmlClockArg(clockGraphics), dev)
	g.ClockSMMHz = u32Call(nvmlClockArg(clockSM), dev)
	g.ClockMemMHz = u32Call(nvmlClockArg(clockMem), dev)
	g.ClockVideoMHz = u32Call(nvmlClockArg(clockVideo), dev)
	g.ClockMaxSMMHz = u32Call(nvmlMaxClockArg(clockSM), dev)
	g.ClockMaxMemMHz = u32Call(nvmlMaxClockArg(clockMem), dev)

	if nvmlPstate != nil {
		var ps uint32
		if nvmlPstate(dev, &ps) == nvmlSuccess && ps != nvmlPstateUnk {
			g.PerfState = fmt.Sprintf("P%d", ps)
		}
	}
	g.ComputeMode = computeMode(dev)
	g.PersistenceMode = boolFeature(nvmlPersist, dev)
	g.ThrottleMask, g.ThrottleMaskRead = throttleMask(dev)
	g.ThrottleReasons = pressureReasons(g.ThrottleMask)
	if g.MIGEnabled {
		g.MIG = migInstances(dev)
	}

	g.ECC = readECC(dev)
	g.RemappedRows = readRemapped(dev)

	g.PCIeGen = u32Call(nvmlPcieGen, dev)
	g.PCIeWidth = u32Call(nvmlPcieWidth, dev)
	g.PCIeMaxGen = u32Call(nvmlPcieMaxGen, dev)
	g.PCIeMaxWidth = u32Call(nvmlPcieMaxWid, dev)
	if nvmlPcieThrough != nil {
		var tx, rx uint32
		if nvmlPcieThrough(dev, pcieUtilTx, &tx) == nvmlSuccess {
			g.PCIeTxMBps = protocol.Ptr(int(tx / 1024)) // KB/s → MB/s
		}
		if nvmlPcieThrough(dev, pcieUtilRx, &rx) == nvmlSuccess {
			g.PCIeRxMBps = protocol.Ptr(int(rx / 1024))
		}
	}

	g.NVLinkActiveLinks = nvlinkActive(dev)
	g.Processes, g.ProcessesNote = computeProcesses(dev, g.MIGEnabled)
	return g
}

// readUtilization reads whole-card GPU and memory-controller utilization.
// When the driver does not answer, both are absent and the note says why:
// a value nobody measured is never written as 0 % (an idle card).
func readUtilization(dev uintptr, mig bool) (gpu, mem *int, note string) {
	if nvmlUtil == nil {
		return nil, nil, "nvmlDeviceGetUtilizationRates is not in the loaded NVML library"
	}
	var u nvmlUtilization
	if rc := nvmlUtil(dev, &u); rc != nvmlSuccess {
		return nil, nil, nvmlNotRead(rc, mig)
	}
	return protocol.Ptr(int(u.GPU)), protocol.Ptr(int(u.Memory)), ""
}

// nvmlNotRead says why an NVML call gave no value, in the words of the
// nvmlReturn_t it returned. NOT_SUPPORTED on a card in MIG mode says so,
// because that is the reason: nvml.h documents utilization, encoder and
// decoder readings as unsupported on MIG-enabled GPUs.
func nvmlNotRead(rc int32, mig bool) string {
	switch rc {
	case nvmlErrNotSupported:
		if mig {
			return "not supported in MIG mode"
		}
		return "not supported by this card or driver"
	case nvmlErrNoPermission:
		return "no permission"
	case nvmlErrGPUIsLost:
		return "the GPU is lost (fell off the bus)"
	}
	return fmt.Sprintf("NVML error %d", rc)
}

// --- small typed helpers over the guarded NVML calls ---

func strCall(fn func(uintptr, unsafe.Pointer, uint32) int32, dev uintptr, n uint32) string {
	if fn == nil {
		return ""
	}
	buf := make([]byte, n)
	if fn(dev, unsafe.Pointer(&buf[0]), n) != nvmlSuccess {
		return ""
	}
	return cstr(buf)
}

func u32Call(fn func(uintptr, *uint32) int32, dev uintptr) int {
	if p := u32Ptr(fn, dev); p != nil {
		return *p
	}
	return 0
}

// u32Ptr is a reading that can truly be 0: nil when the call is absent or
// failed, so "not reported" is never written as a zero.
func u32Ptr(fn func(uintptr, *uint32) int32, dev uintptr) *int {
	if fn == nil {
		return nil
	}
	var v uint32
	if fn(dev, &v) != nvmlSuccess {
		return nil
	}
	return protocol.Ptr(int(v))
}

func wattsCall(fn func(uintptr, *uint32) int32, dev uintptr) float64 {
	mw := u32Call(fn, dev)
	return float64(mw) / 1000
}

// u32Pair reads a (value, sampling period) utilization: nil when the call is
// absent or failed (a card in MIG mode has no encoder or decoder reading).
func u32Pair(fn func(uintptr, *uint32, *uint32) int32, dev uintptr) *int {
	if fn == nil {
		return nil
	}
	var v, period uint32
	if fn(dev, &v, &period) != nvmlSuccess {
		return nil
	}
	return protocol.Ptr(int(v))
}

// nvmlTempArg/nvmlClockArg/etc. close over an enum so u32Call can drive the
// two-arg (handle, enum, *out) NVML signatures with one helper.
func nvmlTempArg(sensor uint32) func(uintptr, *uint32) int32 {
	if nvmlTemp == nil {
		return nil
	}
	return func(dev uintptr, out *uint32) int32 { return nvmlTemp(dev, sensor, out) }
}
func nvmlThreshArg(t uint32) func(uintptr, *uint32) int32 {
	if nvmlTempThresh == nil {
		return nil
	}
	return func(dev uintptr, out *uint32) int32 { return nvmlTempThresh(dev, t, out) }
}
func nvmlClockArg(t uint32) func(uintptr, *uint32) int32 {
	if nvmlClock == nil {
		return nil
	}
	return func(dev uintptr, out *uint32) int32 { return nvmlClock(dev, t, out) }
}
func nvmlMaxClockArg(t uint32) func(uintptr, *uint32) int32 {
	if nvmlMaxClock == nil {
		return nil
	}
	return func(dev uintptr, out *uint32) int32 { return nvmlMaxClock(dev, t, out) }
}

func boolFeature(fn func(uintptr, *uint32) int32, dev uintptr) bool {
	return u32Call(fn, dev) == featureEnabled
}

func computeMode(dev uintptr) string {
	if nvmlCompMode == nil {
		return ""
	}
	var m uint32
	if nvmlCompMode(dev, &m) != nvmlSuccess {
		return ""
	}
	switch m {
	case 0:
		return "default"
	case 1:
		return "exclusive_thread"
	case 2:
		return "prohibited"
	case 3:
		return "exclusive_process"
	}
	return ""
}

func migEnabled(dev uintptr) bool {
	if nvmlMigMode == nil {
		return false
	}
	var cur, pend uint32
	if nvmlMigMode(dev, &cur, &pend) != nvmlSuccess {
		return false
	}
	return cur == featureEnabled
}

// throttleMask reads the driver's clocks-throttle-reason bitmask, whole.
func throttleMask(dev uintptr) (uint64, bool) {
	if nvmlThrottle == nil {
		return 0, false
	}
	var bits uint64
	if nvmlThrottle(dev, &bits) != nvmlSuccess {
		return 0, false
	}
	return bits, true
}

// pressureReasons names the "pressure" bits of a mask (throttleBits): what
// `hauntty health` has always listed. The census decodes the whole mask
// (inv_gpu.go decodeThrottleMask).
func pressureReasons(bits uint64) []string {
	var reasons []string
	for _, b := range throttleBits {
		if bits&b.mask != 0 {
			reasons = append(reasons, b.name)
		}
	}
	return reasons
}

// migInstances lists the MIG devices of a card in MIG mode: each is a device
// handle of its own, whose name carries the profile ("… MIG 1g.24gb"), whose
// memory is the instance's, whose UUID is the MIG-… one, and which answers
// for its GPU-instance and compute-instance ids. An id the library cannot
// give (the symbol is absent, or the call fails) is left out.
func migInstances(dev uintptr) []protocol.GPUInstance {
	if nvmlMigCount == nil || nvmlMigHandle == nil {
		return nil
	}
	var max uint32
	if nvmlMigCount(dev, &max) != nvmlSuccess {
		return nil
	}
	var out []protocol.GPUInstance
	for i := uint32(0); i < max && i < 64; i++ {
		var mig uintptr
		if nvmlMigHandle(dev, i, &mig) != nvmlSuccess || mig == 0 {
			continue // an empty slot
		}
		inst := protocol.GPUInstance{Index: int(i), Profile: migProfile(strCall(nvmlName, mig, 96))}
		if m, ok := deviceMemory(mig); ok {
			inst.MemUsedMiB, inst.MemTotalMiB = &m.used, &m.total
		}
		inst.GPUInstanceID = u32Ptr(nvmlMigGIID, mig)
		inst.ComputeInstanceID = u32Ptr(nvmlMigCIID, mig)
		inst.UUID = strCall(nvmlUUID, mig, 96)
		out = append(out, inst)
	}
	return out
}

// gpuMemMiB is a device's (or a MIG instance's) memory, in MiB.
type gpuMemMiB struct{ used, free, total, reserved int }

// mibOf is a byte count NVML reports, in whole MiB. The quotient is below
// 2^44 and fits an int on the 64-bit platforms this builds for; the clamp
// states that bound rather than relying on it.
func mibOf(n uint64) int {
	v := n >> 20
	if v > math.MaxInt {
		return math.MaxInt
	}
	return int(v)
}

// deviceMemory reads a device's memory the way nvidia-smi does: the v2 call,
// whose "used" is what processes allocated (the driver's reserve apart), so
// an idle card reads 0. Where the driver has no v2 — or refuses it for this
// handle — it is the v1 call, whose "used" includes the reserve and cannot
// be split.
func deviceMemory(dev uintptr) (gpuMemMiB, bool) {
	if nvmlMemInfoV2 != nil {
		m := nvmlMemoryV2{Version: nvmlMemoryV2Version}
		if nvmlMemInfoV2(dev, &m) == nvmlSuccess {
			return gpuMemMiB{used: mibOf(m.Used), free: mibOf(m.Free), total: mibOf(m.Total), reserved: mibOf(m.Reserved)}, true
		}
	}
	if nvmlMemInfo != nil {
		var m nvmlMemory
		if nvmlMemInfo(dev, &m) == nvmlSuccess {
			return gpuMemMiB{used: mibOf(m.Used), free: mibOf(m.Free), total: mibOf(m.Total)}, true
		}
	}
	return gpuMemMiB{}, false
}

func readECC(dev uintptr) *protocol.ECCInfo {
	if nvmlEccMode == nil {
		return nil
	}
	var cur, pend uint32
	if nvmlEccMode(dev, &cur, &pend) != nvmlSuccess {
		return nil // ECC not supported on this board
	}
	ecc := &protocol.ECCInfo{Enabled: cur == featureEnabled}
	// The counts are read only with ECC on; off, they stay absent.
	if ecc.Enabled && nvmlEccTotal != nil {
		ecc.VolatileCorrected = eccCount(dev, eccCorrected, eccVolatile)
		ecc.VolatileUncorrected = eccCount(dev, eccUncorrected, eccVolatile)
		ecc.AggregateCorrected = eccCount(dev, eccCorrected, eccAggregate)
		ecc.AggregateUncorrected = eccCount(dev, eccUncorrected, eccAggregate)
	}
	return ecc
}

// eccCount is one error counter, nil when the driver did not give it: a
// failed read is not "no errors".
func eccCount(dev uintptr, errType, counter uint32) *uint64 {
	var n uint64
	if nvmlEccTotal(dev, errType, counter, &n) != nvmlSuccess {
		return nil
	}
	return &n
}

func readRemapped(dev uintptr) *protocol.RemappedRows {
	if nvmlRemapped == nil {
		return nil
	}
	var corr, unc, pending, failure uint32
	if nvmlRemapped(dev, &corr, &unc, &pending, &failure) != nvmlSuccess {
		return nil
	}
	return &protocol.RemappedRows{
		Correctable:   int(corr),
		Uncorrectable: int(unc),
		Pending:       pending != 0,
		Failed:        failure != 0,
	}
}

// nvlinkActive counts the links in the active state. nil when no link's
// state could be read — a card without NVLink — so that 0 means a fabric
// whose links are all down.
func nvlinkActive(dev uintptr) *int {
	if nvmlNvLinkState == nil {
		return nil
	}
	active, read := 0, false
	for link := uint32(0); link < nvLinkMaxLinks; link++ {
		var state uint32
		if nvmlNvLinkState(dev, link, &state) == nvmlSuccess {
			read = true
			if state == 1 {
				active++
			}
		}
	}
	if !read {
		return nil
	}
	return &active
}

// maxProcessRead bounds the buffer offered to the driver when it says the
// first was too small: the list is re-read once at the size it asked for.
const maxProcessRead = 4096

// computeProcesses lists the compute processes on a card, at most
// maxGPUProcesses of them. A list that could not be read is nil with a note,
// never an empty list. On a card in MIG mode each process carries the ids
// of the instance it runs in.
func computeProcesses(dev uintptr, mig bool) ([]protocol.GPUProcess, string) {
	if nvmlCompProcs == nil {
		return nil, "nvmlDeviceGetComputeRunningProcesses_v3 is not in the loaded NVML library"
	}
	size := uint32(maxGPUProcesses)
	procs := make([]nvmlProcessInfo, size)
	count := size
	rc := nvmlCompProcs(dev, &count, &procs[0])
	if rc == nvmlErrInsufficientLen && count > size && count <= maxProcessRead {
		// The driver filled nothing and said how many there are: the
		// entries of the first buffer are not readings.
		size = count + 16
		procs = make([]nvmlProcessInfo, size)
		count = size
		rc = nvmlCompProcs(dev, &count, &procs[0])
	}
	if rc != nvmlSuccess {
		if rc == nvmlErrInsufficientLen {
			return nil, fmt.Sprintf("more processes than could be read (%d)", count)
		}
		return nil, nvmlNotRead(rc, mig)
	}
	count = min(count, size)
	var out []protocol.GPUProcess
	for i := uint32(0); i < count && len(out) < maxGPUProcesses; i++ {
		p := procs[i]
		gp := protocol.GPUProcess{PID: int(p.Pid)}
		if p.UsedGpuMemory != nvmlValueNotAvailable {
			gp.UsedMemMiB = protocol.Ptr(mibOf(p.UsedGpuMemory))
		}
		if mig && p.GpuInstanceID != nvmlNoInstance && p.ComputeInstanceID != nvmlNoInstance {
			gp.GPUInstanceID = protocol.Ptr(int(p.GpuInstanceID))
			gp.ComputeInstanceID = protocol.Ptr(int(p.ComputeInstanceID))
		}
		out = append(out, gp)
	}
	return out, ""
}

// pciBusID reads the human "0000:65:00.0" bus id. The Go struct is padded well
// past the C nvmlPciInfo_t size so the driver can never write out of bounds.
func pciBusID(dev uintptr) string {
	if nvmlPciInfo == nil {
		return ""
	}
	var buf [128]byte // C struct is 68 bytes; over-allocate for safety
	if nvmlPciInfo(dev, unsafe.Pointer(&buf[0])) != nvmlSuccess {
		return ""
	}
	// busId char[32] sits at offset 36: busIdLegacy[16] + 5*uint32(20).
	return cstr(buf[36:68])
}

// nvmlCaps reports runtime GPU-telemetry availability and driver versions for
// the capabilities query.
func nvmlCaps() (gpuTelemetry bool, count int, driver, nvml, cuda string) {
	ok := nvmlSession(func() {
		var c uint32
		if nvmlCount(&c) == nvmlSuccess {
			count = int(c)
		}
		driver = strCall3(nvmlDriverVer, 80)
		nvml = strCall3(nvmlNVMLVer, 80)
		if nvmlCudaVer != nil {
			var v int32
			if nvmlCudaVer(&v) == nvmlSuccess && v > 0 {
				cuda = fmt.Sprintf("%d.%d", v/1000, (v%1000)/10)
			}
		}
	})
	return ok, count, driver, nvml, cuda
}

// strCall3 drives the system version getters (buf, len) signature.
func strCall3(fn func(unsafe.Pointer, uint32) int32, n uint32) string {
	if fn == nil {
		return ""
	}
	buf := make([]byte, n)
	if fn(unsafe.Pointer(&buf[0]), n) != nvmlSuccess {
		return ""
	}
	return cstr(buf)
}

// cstr trims a NUL-terminated C string out of a fixed buffer.
func cstr(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
