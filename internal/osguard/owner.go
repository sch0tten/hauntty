package osguard

import "os"

// ownerUID returns the real user ID of a process, and false when it cannot be
// read (the process is gone, or the kernel does not say). A variable so that
// a test can make a process of its own look like another account's.
var ownerUID = realUID

// ownedByCaller reports whether pid runs as the calling process's real user.
// Processes lists nothing else: a process of another account is never this
// account's to choose and signal, whatever its name and arguments say. A
// process whose owner cannot be read is not listed either.
func ownedByCaller(pid int) bool {
	uid, ok := ownerUID(pid)
	return ok && uid == os.Getuid()
}
