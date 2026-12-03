package osguard

import "golang.org/x/sys/unix"

// realUID reads the real user ID of a process with sysctl kern.proc.pid.
func realUID(pid int) (int, bool) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || k == nil || int(k.Proc.P_pid) != pid {
		return 0, false
	}
	return int(k.Eproc.Pcred.P_ruid), true
}
