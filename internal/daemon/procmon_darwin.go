//go:build darwin

package daemon

import (
	"fmt"
	"math"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// coarseRunState: XNU reports SRUN for a runnable process AND a sleeping one,
// and kinfo_proc's wait message is always empty, so there is no R/S split and
// no wait channel. Two consequences, both deliberate:
//
//   - "running" is inferred from CPU consumed between samples (procmon.go);
//   - "waiting_input" is never reported. A tty read cannot be told apart from
//     `sleep` or the `wait` builtin, and a guess here is not harmless: with
//     `-y` it would type "yes" into whatever the shell reads next. A command
//     that really waits on the terminal runs to its hard deadline instead.
const coarseRunState = true

// XNU p_stat values (sys/proc.h).
const (
	darwinSIDL  = 1
	darwinSRUN  = 2
	darwinSSLP  = 3
	darwinSSTOP = 4
	darwinSZOMB = 5
)

// sysctlProcs reads processes through sysctl kern.proc.
type sysctlProcs struct{}

// systemProcesses is the running system.
func systemProcesses() processSource { return sysctlProcs{} }

// readProcessState reads one process of the running system.
func readProcessState(pid int) (ProcessState, error) { return sysctlProcs{}.state(pid) }

// terminalWait has no evidence here (see coarseRunState): nothing says what
// a sleeping process is blocked in, so none is ever reported as waiting for
// its terminal.
func (sysctlProcs) terminalWait(ProcessState) terminalWait { return waitNotTerminal }

// hiddenInput is asked only about a process terminalWait called unreadable,
// which this platform never does.
func (sysctlProcs) hiddenInput(int) bool { return false }

// state reads one process from sysctl kern.proc.pid, with CPU time and disk
// I/O from proc_pid_rusage (best-effort: it is refused for other users'
// processes, which then report zero).
func (sysctlProcs) state(pid int) (ProcessState, error) {
	ps := ProcessState{PID: pid}
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return ps, err // a gone pid comes back as EIO (empty answer)
	}
	if int(k.Proc.P_pid) != pid {
		return ps, fmt.Errorf("pid %d: no such process", pid)
	}
	fillFromKinfo(&ps, k)
	if ru, ok := pidRusage(pid); ok {
		ps.Utime = machToJiffies(ru.UserTime)
		ps.Stime = machToJiffies(ru.SystemTime)
		ps.IORead = clampInt64(ru.DiskioBytesRead)
		ps.IOWrite = clampInt64(ru.DiskioBytesWritten)
	}
	return ps, nil
}

func fillFromKinfo(ps *ProcessState, k *unix.KinfoProc) {
	switch k.Proc.P_stat {
	case darwinSIDL:
		ps.State = 'R'
	case darwinSSTOP:
		ps.State = 'T'
	case darwinSZOMB:
		ps.State = 'Z'
	default: // SRUN, SSLEEP: indistinguishable, see coarseRunState
		ps.State = 'S'
	}
	ps.Pgrp = int(k.Eproc.Pgid)
	ps.TTY = int(k.Eproc.Tdev)
	ps.Tpgid = int(k.Eproc.Tpgid)
	if k.Eproc.Tdev == -1 { // NODEV: no controlling terminal, as Linux's -1
		ps.Tpgid = -1
		ps.TTY = 0
	}
}

// descendants returns all descendant PIDs of pid from one kern.proc.all read.
func (sysctlProcs) descendants(pid int) []int {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	childrenOf := make(map[int][]int)
	for i := range procs {
		childrenOf[int(procs[i].Eproc.Ppid)] = append(childrenOf[int(procs[i].Eproc.Ppid)], int(procs[i].Proc.P_pid))
	}
	seen := make(map[int]bool)
	var out []int
	queue := append([]int(nil), childrenOf[pid]...)
	for len(queue) > 0 {
		c := queue[0]
		queue = queue[1:]
		if seen[c] || c == pid {
			continue
		}
		seen[c] = true
		out = append(out, c)
		queue = append(queue, childrenOf[c]...)
	}
	return out
}

// rusageInfoV2 mirrors struct rusage_info_v2 (sys/resource.h). Times are in
// mach absolute-time units; disk I/O in bytes.
type rusageInfoV2 struct {
	UUID                [16]byte
	UserTime            uint64
	SystemTime          uint64
	PkgIdleWkups        uint64
	InterruptWkups      uint64
	Pageins             uint64
	WiredSize           uint64
	ResidentSize        uint64
	PhysFootprint       uint64
	ProcStartAbstime    uint64
	ProcExitAbstime     uint64
	ChildUserTime       uint64
	ChildSystemTime     uint64
	ChildPkgIdleWkups   uint64
	ChildInterruptWkups uint64
	ChildPageins        uint64
	ChildElapsedAbstime uint64
	DiskioBytesRead     uint64
	DiskioBytesWritten  uint64
}

const rusageInfoV2Flavor = 2

// libSystem entry points, resolved once through purego (no cgo — the same
// mechanism gpu_nvml.go uses for libnvidia-ml on Linux).
var (
	libSystemOnce     sync.Once
	procPidRusage     func(pid int32, flavor int32, buf unsafe.Pointer) int32
	machTimebaseNumer uint64
	machTimebaseDenom uint64
)

func loadLibSystem() {
	libSystemOnce.Do(func() {
		lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return
		}
		var timebase func(info unsafe.Pointer) int32
		purego.RegisterLibFunc(&timebase, lib, "mach_timebase_info")
		var tb struct{ Numer, Denom uint32 }
		if timebase(unsafe.Pointer(&tb)) != 0 || tb.Denom == 0 {
			return
		}
		machTimebaseNumer, machTimebaseDenom = uint64(tb.Numer), uint64(tb.Denom)
		purego.RegisterLibFunc(&procPidRusage, lib, "proc_pid_rusage")
	})
}

func pidRusage(pid int) (rusageInfoV2, bool) {
	loadLibSystem()
	var ru rusageInfoV2
	if procPidRusage == nil || pid < 0 || pid > math.MaxInt32 { // a pid_t is an int32
		return ru, false
	}
	return ru, procPidRusage(int32(pid), rusageInfoV2Flavor, unsafe.Pointer(&ru)) == 0
}

// machToJiffies converts mach time to the 100 Hz ticks cpuPercent expects.
func machToJiffies(t uint64) uint64 {
	if machTimebaseDenom == 0 {
		return 0
	}
	ns := t / machTimebaseDenom * machTimebaseNumer
	return ns / 10_000_000
}

// clampInt64 is a byte counter the kernel reports as uint64, as the int64
// the process sample carries. A count past math.MaxInt64 (8 EiB) is not one
// a process reaches; it would read as the maximum rather than as negative.
func clampInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}
