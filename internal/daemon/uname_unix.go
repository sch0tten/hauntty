package daemon

import "golang.org/x/sys/unix"

// unameFacts is this machine's kernel release (uname -r) and hardware name
// (uname -m), by syscall.
func unameFacts() (release, machine string) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "", ""
	}
	return unix.ByteSliceToString(u.Release[:]), unix.ByteSliceToString(u.Machine[:])
}
