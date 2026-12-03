package osguard

import (
	"bytes"
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// szomb is p_stat of a process that has exited and not been reaped
// (<sys/proc.h>).
const szomb = 5

// table reads every process with sysctl kern.proc.all.
func table() []Process {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	out := make([]Process, 0, len(procs))
	for i := range procs {
		k := &procs[i]
		out = append(out, Process{
			PID:    int(k.Proc.P_pid),
			PPID:   int(k.Eproc.Ppid),
			PGID:   int(k.Eproc.Pgid),
			Comm:   cString(k.Proc.P_comm[:]),
			Start:  startMicros(k.Proc.P_starttime),
			Zombie: k.Proc.P_stat == szomb,
		})
	}
	return out
}

// session asks the kernel for p's session: kinfo_proc carries only a
// session pointer, which is not shown to user space. A zombie's session is
// not answered (getsid fails with ESRCH).
func session(p Process) (int, bool) {
	if p.PID <= 0 || p.Zombie {
		return 0, false
	}
	sid, err := unix.Getsid(p.PID)
	return sid, err == nil
}

// startMicros is a process start time in microseconds since the epoch. The
// kernel reports no start time before the epoch; one would read as 0, the
// oldest, rather than wrap around to the youngest.
func startMicros(tv unix.Timeval) uint64 {
	if tv.Sec < 0 || tv.Usec < 0 {
		return 0
	}
	return uint64(tv.Sec)*1_000_000 + uint64(tv.Usec)
}

func cString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// arguments reads a process's argument vector with sysctl kern.procargs2,
// nil when the kernel does not show it to this account.
func arguments(pid int) []string {
	buf, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil
	}
	return parseProcArgs2(buf)
}

// parseProcArgs2 decodes kern.procargs2: a 32-bit argc, the executable
// path, NUL padding, then argc NUL-terminated arguments (the environment
// follows and is not read).
func parseProcArgs2(buf []byte) []string {
	if len(buf) < 4 {
		return nil
	}
	argc := int(binary.LittleEndian.Uint32(buf[:4]))
	rest := buf[4:]
	i := bytes.IndexByte(rest, 0) // end of the executable path
	if i < 0 {
		return nil
	}
	rest = rest[i:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	var args []string
	for len(args) < argc && len(rest) > 0 {
		j := bytes.IndexByte(rest, 0)
		if j < 0 {
			args = append(args, string(rest))
			break
		}
		args = append(args, string(rest[:j]))
		rest = rest[j+1:]
	}
	return args
}
