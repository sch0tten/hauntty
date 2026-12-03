package osguard

import (
	"os"
	"testing"
	"time"
)

// The owner a process is matched by is the kernel's answer for that process:
// this test binary is the caller's, and a process of another account (init,
// or any system daemon, when the tests do not run as root) is not.
func TestRealUIDIsTheKernelsAnswer(t *testing.T) {
	if uid, ok := realUID(os.Getpid()); !ok || uid != os.Getuid() {
		t.Fatalf("realUID(self) = %d, %v; want %d", uid, ok, os.Getuid())
	}
	if !ownedByCaller(os.Getpid()) {
		t.Error("this process is not the caller's own")
	}
	if _, ok := realUID(1<<22 - 3); ok {
		t.Error("a pid nobody has has an owner")
	}
	for _, p := range table() {
		if uid, ok := realUID(p.PID); ok && uid != os.Getuid() {
			if ownedByCaller(p.PID) {
				t.Errorf("pid %d (%s) runs as uid %d and was taken for the caller's (uid %d)", p.PID, p.Comm, uid, os.Getuid())
			}
			return
		}
	}
	t.Skip("every process on this machine runs as the caller's user")
}

// A process of another account is not listed, whatever it is called and
// whatever its arguments say: a forwarder is chosen from this list and then
// signalled. The test makes its own child look like another account's.
func TestProcessesListsOnlyTheCallersAccount(t *testing.T) {
	mine := child(t, nil)
	listed := func() bool {
		for _, p := range Processes("sleep") {
			if p.PID == mine.Process.Pid {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(3 * time.Second)
	for !listed() {
		if time.Now().After(deadline) {
			t.Fatal("the child of this test is not listed as the caller's: the test would prove nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}

	saved := ownerUID
	t.Cleanup(func() { ownerUID = saved })
	ownerUID = func(pid int) (int, bool) {
		if pid == mine.Process.Pid {
			return os.Getuid() + 1, true
		}
		return saved(pid)
	}
	if listed() {
		t.Error("a process of another account was listed")
	}
	ownerUID = func(pid int) (int, bool) {
		if pid == mine.Process.Pid {
			return 0, false
		}
		return saved(pid)
	}
	if listed() {
		t.Error("a process whose owner could not be read was listed")
	}
}
