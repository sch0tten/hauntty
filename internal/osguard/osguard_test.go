package osguard

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests run confined to a root of their own. They cannot use
// internal/testenv, which imports this package. Every signal a test sends to
// a process it did not start is signal 0, which asks and delivers nothing:
// if the guard under test were wrong, nothing would happen to that process.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "osguard")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := Confine(root); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}

// child starts a process of this test that sleeps, and ends it afterwards.
func child(t *testing.T, attr *syscall.SysProcAttr) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = attr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd
}

// foreign returns a process this run did not start, with a process group
// that is neither this test's nor group 0 or 1: the kind of process a wrong
// match would reach.
func foreign(t *testing.T) Process {
	t.Helper()
	all := table()
	tbl := byPID(all)
	for _, p := range all {
		if p.PID > 1 && !p.Zombie && p.PGID > 1 && p.PGID != syscall.Getpgrp() && !confined.owns(p.PID, tbl) && syscall.Kill(p.PID, 0) == nil {
			return p
		}
	}
	t.Skip("no process of this account outside the test run")
	return Process{}
}

// refusedOnForeign calls try on processes this run did not start until one
// is still there to be refused: a foreign process is the machine's, and it
// can exit between being chosen and being asked about (ESRCH), which says
// nothing about the guard. It returns the process that was refused.
func refusedOnForeign(t *testing.T, what string, try func(Process) error) Process {
	t.Helper()
	for i := 0; i < 20; i++ {
		other := foreign(t)
		err := try(other)
		if errors.Is(err, syscall.ESRCH) {
			continue
		}
		refused(t, what, err)
		return other
	}
	t.Skip("every process of another run chosen exited before it was asked about")
	return Process{}
}

func refused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrRefused) {
		t.Errorf("%s: err = %v, want a refusal", what, err)
	}
}

// The rules that hold with or without a test: nothing here ever signals
// init, "every process", the caller or the caller's own group.
func TestSignalsThatAreNeverSent(t *testing.T) {
	for _, pid := range []int{0, 1, -1, -2, -os.Getpid(), os.Getpid()} {
		refused(t, fmt.Sprintf("Signal(%d)", pid), Signal(pid, 0))
	}
	for _, pgid := range []int{0, 1, -1, -5, syscall.Getpgrp()} {
		refused(t, fmt.Sprintf("SignalGroup(%d)", pgid), SignalGroup(pgid, 0))
	}
}

func TestATestRunSignalsOnlyWhatItStarted(t *testing.T) {
	mine := child(t, nil)
	if err := Signal(mine.Process.Pid, 0); err != nil {
		t.Errorf("a child of this test was refused: %v", err)
	}

	before := len(Violations())
	other := refusedOnForeign(t, "a process of another run", func(p Process) error { return Signal(p.PID, 0) })
	if v := Violations(); len(v) != before+1 || !strings.Contains(v[len(v)-1], strconv.Itoa(other.PID)) {
		t.Errorf("the refusal was not recorded: %v", v)
	}

	// A pid nobody has is not there; that is not a refusal.
	if err := Signal(1<<22-3, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("a pid that does not exist: err = %v, want ESRCH", err)
	}
}

func TestATestRunSignalsOnlyGroupsItStarted(t *testing.T) {
	mine := child(t, &syscall.SysProcAttr{Setpgid: true})
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := SignalGroup(mine.Process.Pid, 0)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the group of a child of this test: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	refusedOnForeign(t, "the group of a process of another run", func(p Process) error { return SignalGroup(p.PGID, 0) })
	if err := SignalGroup(1<<22-3, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("a group that does not exist: err = %v, want ESRCH", err)
	}
}

// What a wrong match would be chosen from: a test run's list holds its own
// processes and none of the machine's others.
func TestATestRunListsOnlyWhatItStarted(t *testing.T) {
	mine := child(t, nil)
	other := foreign(t)
	var saw bool
	deadline := time.Now().Add(10 * time.Second)
	for !saw && time.Now().Before(deadline) {
		for _, p := range Processes("sleep") {
			if p.PID == mine.Process.Pid {
				saw = true
				if len(p.Args) != 2 || p.Args[1] != "60" || p.Start == 0 || p.PPID != os.Getpid() {
					t.Errorf("the child is listed as %+v", p)
				}
			}
		}
	}
	if !saw {
		t.Errorf("a child of this test is not in the list")
	}
	for _, p := range Processes(other.Comm) {
		if p.PID == other.PID {
			t.Errorf("the list holds pid %d (%s), which this run did not start", p.PID, p.Comm)
		}
	}
}

// A group's live members are counted whatever their account, its exited
// members not at all, and only the run's own are listed to choose from.
func TestGroupMembersListsTheLiveMembersOfOneGroup(t *testing.T) {
	leader := child(t, &syscall.SysProcAttr{Setpgid: true})
	pgid := leader.Process.Pid
	second := exec.Command("sleep", "61")
	second.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { second.Process.Kill(); second.Wait() })

	var mine []Process
	var live int
	deadline := time.Now().Add(10 * time.Second)
	for {
		if mine, live = GroupMembers(pgid); live == 2 && len(mine) == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if live != 2 || len(mine) != 2 {
		t.Fatalf("group %d: %d live, listed %+v; want both children", pgid, live, mine)
	}
	for _, p := range mine {
		// The last arguments are the command's: an emulator (qemu-user)
		// shows its own path in front of them.
		if n := len(p.Args); p.PGID != pgid || n < 2 || !strings.HasSuffix(p.Args[n-2], "sleep") {
			t.Errorf("member listed as %+v", p)
		}
	}

	// An exited member that nobody has reaped yet is not live.
	second.Process.Kill()
	for {
		if _, live = GroupMembers(pgid); live == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if live != 1 {
		t.Errorf("after one member exited (unreaped) the group has %d live members, want 1", live)
	}

	if mine, live := GroupMembers(1); mine != nil || live != 0 {
		t.Errorf("group 1 is never read: %v %d", mine, live)
	}
	// A group of a process this run did not start lists none of it.
	all := table()
	tbl := byPID(all)
	for _, other := range all {
		if other.PID <= 1 || other.Zombie || other.PGID <= 1 || confined.owns(other.PID, tbl) {
			continue
		}
		m, _ := GroupMembers(other.PGID)
		for _, p := range m {
			if p.PID == other.PID {
				t.Errorf("the list holds pid %d (%s), which this run did not start", p.PID, p.Comm)
			}
		}
		break
	}
}

// A process that left its parent, as a forwarder started by `ssh -f` does,
// is nobody's descendant. It is the run's only once a test adopted it, and
// an adoption does not pass to another process that gets the same pid.
func TestAdoptedProcessIsTheRuns(t *testing.T) {
	out, err := exec.Command("sh", "-c", "sleep 60 >/dev/null 2>&1 & echo $!").Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	gone := func() bool { return syscall.Kill(pid, 0) != nil }
	t.Cleanup(func() {
		if !gone() {
			_ = Adopt(pid)
			_ = Signal(pid, syscall.SIGKILL)
		}
	})
	orphaned := func() bool {
		p, ok := byPID(table())[pid]
		return ok && p.PPID != os.Getpid() && !confined.owns(pid, byPID(table()))
	}
	for deadline := time.Now().Add(10 * time.Second); !orphaned(); {
		if time.Now().After(deadline) {
			t.Skip("the process did not leave this test's descendants")
		}
		time.Sleep(10 * time.Millisecond)
	}
	refused(t, "a detached process before it is adopted", Signal(pid, 0))

	if err := Adopt(pid); err != nil {
		t.Fatal(err)
	}
	if err := Signal(pid, 0); err != nil {
		t.Errorf("an adopted process was refused: %v", err)
	}
	// The same pid with another start time is another process.
	mark := filepath.Join(confined.root, adoptedDir, strconv.Itoa(pid))
	if err := os.WriteFile(mark, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(t, "a process that has an adopted one's pid", Signal(pid, 0))
	if err := Adopt(pid); err != nil {
		t.Fatal(err)
	}
	if err := Signal(pid, syscall.SIGKILL); err != nil {
		t.Errorf("ending the adopted process: %v", err)
	}
	if err := Adopt(1<<22 - 3); err == nil {
		t.Error("a pid that does not exist was adopted")
	}
}

// sessionWithOrphan starts, as a child of this test, the leader of a new
// session that stays alive, and in that session a sleep whose parent has
// exited: an orphan, reparented to init, that no walk up the parents leads
// back to this test. It is what a command's foreground group holds when a
// subshell is killed and the process it had just forked is not.
func sessionWithOrphan(t *testing.T) (leader *exec.Cmd, leaderGone <-chan struct{}, orphan int) {
	t.Helper()
	leader = exec.Command("sh", "-c", `sh -c 'sleep 60 >/dev/null 2>&1 & echo $!'; exec sleep 60`)
	leader.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := leader.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() { leader.Wait(); close(gone) }()
	t.Cleanup(func() { leader.Process.Kill(); <-gone })
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if orphan, err = strconv.Atoi(strings.TrimSpace(line)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if p, ok := byPID(table())[orphan]; ok && !p.Zombie {
			_ = Adopt(orphan)
			_ = Signal(orphan, syscall.SIGKILL)
		}
	})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		tbl := byPID(table())
		// $! is the pid as soon as the subshell forks, before it has
		// exec'd sleep: wait for the exec too, or the orphan is still "sh".
		if p, ok := tbl[orphan]; ok && !p.Zombie && p.Comm == "sleep" && !confined.started(orphan, tbl) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d did not become an orphan", orphan)
		}
	}
	return leader, gone, orphan
}

// goneOrDead reports whether pid has ended: reaped, or exited and waiting
// for init to reap it.
func goneOrDead(pid int) bool {
	p, ok := byPID(table())[pid]
	return !ok || p.Zombie
}

// An orphan in a session whose leader is a live process of this run is the
// run's: it descends by fork from that leader. It is listed, it can be
// signalled, and so can a group it is in.
func TestAnOrphanInTheRunsSessionIsTheRuns(t *testing.T) {
	leader, leaderGone, orphan := sessionWithOrphan(t)
	before := len(Violations())

	if err := Signal(orphan, 0); err != nil {
		t.Fatalf("an orphan in a session this run leads was refused: %v", err)
	}
	listed := false
	for _, p := range Processes("sleep") {
		listed = listed || p.PID == orphan
	}
	if !listed {
		t.Error("the orphan is not in the run's list of sleep processes")
	}
	// sh -c does no job control: the leader's group holds the orphan too.
	if err := SignalGroup(leader.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("the group of a session this run leads, an orphan in it, was refused: %v", err)
	}
	<-leaderGone
	for deadline := time.Now().Add(5 * time.Second); !goneOrDead(orphan); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the orphan (pid %d) outlived the SIGKILL of its group", orphan)
		}
	}
	if v := Violations(); len(v) != before {
		t.Errorf("refusals were recorded: %v", v[before:])
	}
}

// A session proves nothing once its leader has exited: the number is then
// all that is left, and nothing in the process table says which process
// created the session. The orphan is refused until a test adopts it.
func TestASessionWhoseLeaderExitedProvesNothing(t *testing.T) {
	leader, leaderGone, orphan := sessionWithOrphan(t)
	if err := leader.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-leaderGone
	refused(t, "an orphan whose session leader has exited", Signal(orphan, 0))
	refused(t, "the group of that orphan", SignalGroup(leader.Process.Pid, 0))
}

// A zombie has exited: no signal reaches it, and on macOS its session can no
// longer be read. It counts as a member of its group and needs no proof; a
// live member next to it still does.
func TestAZombieInAGroupNeedsNoProof(t *testing.T) {
	const pg = 1<<22 - 7 // no such process: nothing here is signalled
	zombie := Process{PID: pg, PPID: 1, PGID: pg, Comm: "sleep", Zombie: true}
	live := Process{PID: pg + 1, PPID: 1, PGID: pg, Comm: "sleep"}
	if n, s := confined.group(pg, []Process{zombie}); n != 1 || s != nil {
		t.Errorf("a group of one zombie: members=%d stranger=%v", n, s)
	}
	if _, s := confined.group(pg, []Process{zombie, live}); s == nil || s.PID != live.PID {
		t.Errorf("a live member nobody can prove is the run's was not named: %v", s)
	}
}

// The other direction, against processes that are really not the run's.
// Where the test binary runs in a container, the script that starts it
// first starts, outside it, a session of its own that mirrors the one
// sessionWithOrphan makes:
//
//	setsid sh -c 'sh -c "sleep 86398 >/dev/null 2>&1 &"; exec sleep 86399' &
//
// and hands the leader's pid over in HAUNTTY_OSGUARD_DECOY. Its leader and
// its orphan are refused, alone and as a group, and both are still alive
// afterwards. The test acts only on processes with those exact arguments.
func TestAForeignSessionSurvives(t *testing.T) {
	v := os.Getenv("HAUNTTY_OSGUARD_DECOY")
	if v == "" {
		t.Skip("needs a decoy session started outside the test binary (the container run starts one)")
	}
	leader, err := strconv.Atoi(v)
	if err != nil || leader <= 1 {
		t.Fatalf("HAUNTTY_OSGUARD_DECOY=%q", v)
	}
	want := map[string]bool{"86399": true, "86398": true}
	var decoys []Process
	for _, p := range table() {
		if p.PGID != leader {
			continue
		}
		args := arguments(p.PID)
		if p.Comm != "sleep" || len(args) != 2 || !want[args[1]] || p.Zombie {
			t.Fatalf("pid %d in the decoy's group is not a decoy: %s %q", p.PID, p.Comm, args)
		}
		if s, ok := session(p); !ok || s != leader {
			t.Fatalf("pid %d is not in the decoy session %d (%d, %v)", p.PID, leader, s, ok)
		}
		delete(want, args[1])
		decoys = append(decoys, p)
	}
	if len(want) != 0 {
		t.Fatalf("the decoy session is incomplete: missing %v", want)
	}
	tbl := byPID(table())
	for _, p := range decoys {
		if confined.owns(p.PID, tbl) {
			t.Fatalf("pid %d of a session this run did not start counts as the run's", p.PID)
		}
		refused(t, fmt.Sprintf("SIGKILL to decoy pid %d", p.PID), Signal(p.PID, syscall.SIGKILL))
	}
	refused(t, "SIGKILL to the decoy's group", SignalGroup(leader, syscall.SIGKILL))
	time.Sleep(100 * time.Millisecond) // a SIGKILL that got through would have landed by now
	for _, p := range decoys {
		if goneOrDead(p.PID) {
			t.Errorf("decoy pid %d did not survive", p.PID)
		}
	}
}

func TestATestRunRemovesOnlyInsideItsRoot(t *testing.T) {
	inside := filepath.Join(confined.root, "work")
	if err := os.MkdirAll(filepath.Join(inside, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(inside) })
	// A directory this test made outside the root stands for the machine's
	// own files; the test removes it itself.
	outside, err := os.MkdirTemp(filepath.Dir(confined.realRoot), "osguard-outside")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(outside) })
	write := func(path string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	exists := func(path string) bool { _, err := os.Lstat(path); return err == nil }

	a := write(filepath.Join(inside, "a"))
	if err := Rename(a, filepath.Join(inside, "b")); err != nil {
		t.Errorf("rename inside the root: %v", err)
	}
	if err := Remove(filepath.Join(inside, "b")); err != nil {
		t.Errorf("remove inside the root: %v", err)
	}
	if err := RemoveAll(filepath.Join(inside, "sub")); err != nil || exists(filepath.Join(inside, "sub")) {
		t.Errorf("remove all inside the root: %v", err)
	}

	theirs := write(filepath.Join(outside, "theirs"))
	mine := write(filepath.Join(inside, "mine"))
	refused(t, "remove outside", Remove(theirs))
	refused(t, "remove all outside", RemoveAll(outside))
	refused(t, "rename from outside", Rename(theirs, filepath.Join(inside, "taken")))
	refused(t, "rename onto outside", Rename(mine, theirs))
	refused(t, "the root itself", RemoveAll(confined.root))
	refused(t, "a path that climbs out", Remove(filepath.Join(inside, "..", "..", filepath.Base(outside), "theirs")))

	// A directory inside the root that is a link to the outside: a path
	// through it is outside. The link itself is the run's to remove.
	link := filepath.Join(inside, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	refused(t, "a path through a link that leaves the root", Remove(filepath.Join(link, "theirs")))
	if !exists(theirs) || !exists(mine) {
		t.Fatal("a refused call removed or moved a file")
	}
	if err := Remove(link); err != nil || !exists(theirs) {
		t.Errorf("removing the link: %v (target still there: %v)", err, exists(theirs))
	}
}

func TestConfineNeedsADirectory(t *testing.T) {
	saved := confined
	defer func() { confined = saved }()
	for _, bad := range []string{"", "relative/dir", filepath.Join(saved.root, "no-such-dir")} {
		if err := Confine(bad); err == nil {
			t.Errorf("Confine(%q) accepted", bad)
		}
	}
	if confined != saved {
		t.Error("a refused Confine changed the confinement")
	}
}
