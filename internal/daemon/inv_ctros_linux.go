package daemon

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The procfs half of the per-container facts (inv_ctros.go): which pid is a
// container's, and reading files through /proc/<pid>/root.

// containerPIDs scans procfs once: container id → the lowest pid whose
// cgroup names it.
func containerPIDs() map[string]int {
	cgroups := map[int]string{}
	dirs, _ := filepath.Glob(filepath.Join(procRoot, "[0-9]*"))
	for _, d := range dirs {
		pid, err := strconv.Atoi(filepath.Base(d))
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d, "cgroup"))
		if err != nil || !strings.Contains(string(b), "/") {
			continue
		}
		cgroups[pid] = string(b)
	}
	return lowestPIDs(cgroups)
}

// procCtrRoot is /proc/<pid>/root as a ctrRoot. Paths are resolved by the
// kernel INSIDE that root (openat2 RESOLVE_IN_ROOT): an absolute symlink in
// the image leads into the image. On a kernel without openat2 (< 5.6) the
// fallback is os.Root, which refuses a link that would leave the root
// rather than follow it out.
type procCtrRoot struct{ pid int }

func (r procCtrRoot) path() string { return fmt.Sprintf("%s/%d/root", procRoot, r.pid) }

func (r procCtrRoot) openFD(rel string, flags int) (*os.File, error) {
	dirfd, err := unix.Open(r.path(), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, mapCtrErr(err)
	}
	defer unix.Close(dirfd)
	fd, err := unix.Openat2(dirfd, rel, &unix.OpenHow{Flags: uint64((flags | unix.O_CLOEXEC) & 0xffffffff), Resolve: unix.RESOLVE_IN_ROOT})
	if err == nil {
		return os.NewFile(uintptr(fd), rel), nil
	}
	if !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.E2BIG) {
		return nil, mapCtrErr(err)
	}
	// No openat2 here: os.Root confines the walk to the root too.
	root, rerr := os.OpenRoot(r.path())
	if rerr != nil {
		return nil, mapCtrErr(rerr)
	}
	defer root.Close()
	f, oerr := root.OpenFile(rel, flags&^unix.O_PATH, 0)
	if oerr != nil {
		return nil, mapCtrErr(oerr)
	}
	return f, nil
}

// mapCtrErr folds errno into the two verdicts a ctrRoot gives.
func mapCtrErr(err error) error {
	switch {
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM), errors.Is(err, fs.ErrPermission):
		return fs.ErrPermission
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP), errors.Is(err, unix.EXDEV):
		return fs.ErrNotExist
	}
	return err
}

func (r procCtrRoot) open(rel string) (io.ReadCloser, error) {
	// O_NONBLOCK: a FIFO or a device planted at the path must not block a
	// reader that may be root; only a regular file is read.
	f, err := r.openFD(rel, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fs.ErrNotExist
	}
	return f, nil
}

func (r procCtrRoot) exists(rel string) bool {
	f, err := r.openFD(rel, unix.O_PATH)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// ownMountNS is this process's mount namespace ("" unknown).
func ownMountNS() string {
	s, _ := os.Readlink(filepath.Join(procRoot, "self", "ns", "mnt"))
	return s
}

// procContainerFacts reads one container's facts through its pid's root. A
// pid in OUR mount namespace is not in a container's root: never read.
func procContainerFacts(pid int, pkgs []string, self string) (*ctrFacts, error) {
	ns, err := os.Readlink(filepath.Join(procRoot, strconv.Itoa(pid), "ns", "mnt"))
	if err != nil {
		return nil, errCtrDenied
	}
	if self == "" || ns == self {
		return nil, fmt.Errorf("same mount namespace")
	}
	return containerFacts(procCtrRoot{pid}, pkgs)
}

// gatherContainerFacts reads the OS and the asked-for packages of every
// running container on this machine, out-of-band. Root reads any container;
// another identity reads the containers it may (its own rootless ones) and
// asks `sudo -n` for the rest, with the same read in sh.
func gatherContainerFacts(inv *protocol.InventoryInfo, pkgs []string, sudoOK bool) {
	running := false
	for _, c := range inv.Containers {
		running = running || c.State == "running"
	}
	if !running {
		return
	}
	pids := containerPIDs()
	self := ownMountNS()
	root := os.Geteuid() == 0
	source := "procfs"
	annotateContainers(inv, pkgs, pids, func(pid int) (*ctrFacts, error) {
		f, err := procContainerFacts(pid, pkgs, self)
		if !errors.Is(err, errCtrDenied) || root || !sudoOK {
			return f, err
		}
		out, _, rerr := invRun("sudo", "-n", "sh", "-c", ctrShFuncs(pkgs)+`__cfacts "$1"`, "sh", strconv.Itoa(pid))
		if rerr != nil {
			return nil, errCtrDenied
		}
		source = "procfs+sudo"
		return parseCtrFactLines(strings.Split(strings.TrimRight(out, "\n"), "\n"), pkgs)
	}, "procfs")
	// Name the tier that was needed, once it is known.
	if source != "procfs" {
		for i := range inv.Sources {
			if inv.Sources[i].Area == containerOSArea || inv.Sources[i].Area == containerPkgsArea {
				inv.Sources[i].Source = source
			}
		}
	}
}
