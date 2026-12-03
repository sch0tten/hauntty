package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Reading a rootless podman's containers without podman.
//
// The rootless CLI needs a user namespace before it will answer anything, even
// `podman ps`. Where the kernel refuses one to unprivileged users (Ubuntu
// 24.04+: kernel.apparmor_restrict_unprivileged_userns=1, no podman AppArmor
// profile) the CLI fails with "cannot clone: Permission denied", which alone
// would make a blind spot of a store that, more often than not, holds
// nothing. The containers are still described on disk, by
// containers/storage, in files the owner can read without any namespace:
//
//	<graphroot>/<driver>-containers/containers.json          (a JSON array)
//	<runroot>/<driver>-containers/volatile-containers.json   (transient ones)
//	<graphroot>/<driver>-images/images.json                  (image id → names)
//
// Each container entry carries "id", "names", "image" (the image ID),
// "created", and a "metadata" string that podman fills with its own JSON
// ({"image-name":…,"name":…}). Whether it runs is not in the store — that lives
// in libpod's database, which is sqlite and would mean linking a driver — so
// it is read from the process table: every running podman container has a
// conmon owned by its user whose command line names it (`-c <full id>`).
// A container with no conmon is reported "stopped": definitely not running,
// but the store cannot say whether it exited or was never started.
//
// Strictly read-only: files are opened for reading, nothing is created, and
// a file that is a symlink or is not owned by the store's user is refused —
// root reads another user's store with this code, and that user controls
// every path in it.

// storeSource is the source value for an area read this way.
const storeSource = "store+procfs"

// The census reads another user's store as root, and that user controls every
// byte of it, so what it reads is bounded per store, not per file:
//
//   - maxStoreBytes caps the bytes read across ALL of one user's store files
//     (containers.json + volatile-containers.json + images.json). A
//     containers.json is a few KB per container; past this is not a store
//     this census should parse.
//   - maxStoreRows caps the records decoded per store (containers, and
//     separately images). Records are decoded one at a time, so a 16 MiB
//     `[{},{},…]` costs at most this many rows of memory, not millions.
//
// Past either cap the store yields no rows at all and the area stays a blind
// spot ("store larger than the census reads"): a partial list would read as
// the whole store.
const (
	maxStoreBytes = 16 << 20
	maxStoreRows  = 5000
)

// errStoreTooLarge marks a store past maxStoreBytes or maxStoreRows.
var errStoreTooLarge = errors.New("store larger than the census reads")

// storeDrivers is the fixed preference among graph drivers when no
// storage.conf names one: containers/storage tries overlay first and falls
// back to vfs; btrfs and zfs are only ever configured, but a store that has
// only their directory was made by them.
var storeDrivers = []string{"overlay", "vfs", "btrfs", "zfs"}

// storeLayout is where one user's containers/storage lives.
type storeLayout struct {
	graphRoot string
	runRoot   string
	driver    string // from storage.conf; "" = the first of storeDrivers present
}

// storeBudget is what is left of one store's read allowance.
type storeBudget struct {
	bytes int64
}

func newStoreBudget() *storeBudget { return &storeBudget{bytes: maxStoreBytes} }

// storeUser is the identity whose store is read.
type storeUser struct {
	uid        int
	name       string
	home       string
	xdgData    string // "" = <home>/.local/share
	xdgConfig  string // "" = <home>/.config
	runtimeDir string // "" = /run/user/<uid>
}

// rootlessStoreLayout resolves a rootless user's graphroot and runroot the way
// containers/storage does: the default under XDG_DATA_HOME, overridden by the
// system storage.conf's rootless_storage_path, overridden in turn by the
// user's own storage.conf (graphroot, or its rootless_storage_path).
// readConf returns a file's text ("", false when unreadable).
func rootlessStoreLayout(u storeUser, readConf func(string) (string, bool)) storeLayout {
	data := u.xdgData
	if data == "" {
		data = filepath.Join(u.home, ".local", "share")
	}
	conf := u.xdgConfig
	if conf == "" {
		conf = filepath.Join(u.home, ".config")
	}
	rt := u.runtimeDir
	if rt == "" {
		rt = filepath.Join(userRuntimeRoot, strconv.Itoa(u.uid))
	}
	l := storeLayout{
		graphRoot: filepath.Join(data, "containers", "storage"),
		runRoot:   filepath.Join(rt, "containers"),
	}
	if t, ok := readConf("/etc/containers/storage.conf"); ok {
		kv := parseStorageConf(t)
		if p := kv["rootless_storage_path"]; p != "" {
			l.graphRoot = expandStorePath(p, u)
		}
		if d := kv["driver"]; validDriverName(d) {
			l.driver = d
		}
	}
	if !filepath.IsAbs(conf) {
		return l
	}
	if t, ok := readConf(filepath.Join(conf, "containers", "storage.conf")); ok {
		kv := parseStorageConf(t)
		if p := kv["rootless_storage_path"]; p != "" {
			l.graphRoot = expandStorePath(p, u)
		}
		if p := kv["graphroot"]; p != "" {
			l.graphRoot = expandStorePath(p, u)
		}
		if p := kv["runroot"]; p != "" {
			l.runRoot = expandStorePath(p, u)
		}
		if d := kv["driver"]; validDriverName(d) {
			l.driver = d
		}
	}
	return l
}

// validDriverName accepts a graph driver name as a single path element of
// lowercase letters, digits and '_' — the user writes it, and it becomes part
// of a path root reads.
func validDriverName(d string) bool {
	if d == "" || len(d) > 32 {
		return false
	}
	for _, r := range d {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

// parseStorageConf reads the plain `key = "value"` pairs of a storage.conf's
// [storage] table — the only part the layout needs. Sub-tables
// ([storage.options], …) are skipped.
func parseStorageConf(text string) map[string]string {
	kv := map[string]string{}
	in := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			in = strings.TrimSpace(strings.Trim(line, "[]")) == "storage"
			continue
		}
		if !in {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		kv[strings.TrimSpace(k)] = strings.Trim(v, `"'`)
	}
	return kv
}

// expandStorePath expands what containers/storage expands in a storage path:
// $UID, $HOME and $USER — the store owner's, not the census's.
func expandStorePath(p string, u storeUser) string {
	return os.Expand(p, func(k string) string {
		switch k {
		case "UID":
			return strconv.Itoa(u.uid)
		case "HOME":
			return u.home
		case "USER":
			return u.name
		}
		return ""
	})
}

// storeContainer is the subset of a containers/storage container record the
// census reads.
type storeContainer struct {
	ID       string   `json:"id"`
	Names    []string `json:"names"`
	ImageID  string   `json:"image"`
	Metadata string   `json:"metadata"`
	Created  string   `json:"created"`
}

type storeImage struct {
	ID    string   `json:"id"`
	Names []string `json:"names"`
}

// podmanMetadata is what podman writes into a container's metadata string.
type podmanMetadata struct {
	ImageName string `json:"image-name"`
	Name      string `json:"name"`
}

// readOwnedFile reads a store file read-only, refusing a symlink (unless the
// reader is its owner), a non-regular file, a file not owned by uid, and
// anything over maxStoreBytes.
// A missing file is os.ErrNotExist (callers treat it as "none").
func readOwnedFile(path string, uid int) ([]byte, error) {
	return readOwnedFileBudget(path, uid, newStoreBudget())
}

// readOwnedFileBudget is readOwnedFile charged against a store's budget: the
// file may use only what earlier files of the same store left, and an
// overrun is errStoreTooLarge.
func readOwnedFileBudget(path string, uid int, budget *storeBudget) ([]byte, error) {
	// O_NOFOLLOW makes the open itself refuse a symlink (no lstat-then-open
	// race for a user to swap a link in); O_NONBLOCK keeps a FIFO planted
	// where a store file should be from hanging the census. The checks then
	// run on the opened descriptor. A symlink is followed only when the
	// reader is the owner (dotfile managers link storage.conf): no privilege
	// boundary is crossed then. Root reading another user's store never does.
	flags := os.O_RDONLY | syscall.O_NONBLOCK
	if os.Geteuid() != uid {
		flags |= syscall.O_NOFOLLOW
	}
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s: a symlink, not followed", path)
		}
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
		return nil, fmt.Errorf("%s: owned by uid %d, not %d", path, st.Uid, uid)
	}
	if fi.Size() > budget.bytes {
		return nil, fmt.Errorf("%w (over %d MiB of store files at %s)", errStoreTooLarge, maxStoreBytes>>20, path)
	}
	b, err := io.ReadAll(io.LimitReader(f, budget.bytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > budget.bytes {
		return nil, fmt.Errorf("%w (over %d MiB of store files at %s)", errStoreTooLarge, maxStoreBytes>>20, path)
	}
	budget.bytes -= int64(len(b))
	return b, nil
}

// decodeStoreList decodes a containers/storage JSON array one record at a
// time, handing each to fn, and stops with errStoreTooLarge past max records —
// memory follows the record count, never the element count a file claims.
// "null" (a nil slice marshalled) is an empty list.
func decodeStoreList[T any](b []byte, max int, fn func(T)) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return errors.New("not a JSON array")
	}
	n := 0
	for dec.More() {
		if n++; n > max {
			return fmt.Errorf("%w (over %d records)", errStoreTooLarge, max)
		}
		var v T
		if err := dec.Decode(&v); err != nil {
			return err
		}
		fn(v)
	}
	if _, err := dec.Token(); err != nil { // the closing ']'
		return err
	}
	if dec.More() {
		return errors.New("data after the JSON array")
	}
	return nil
}

// storeDriver is the ONE graph driver whose files the census reads: the one
// storage.conf names, else the first of storeDrivers that has a
// <driver>-containers directory under graphRoot (or runRoot). Never every *-containers
// directory: a stale one (a driver switched away from) would report phantom
// containers, and each extra directory is another file a user can point at
// the census. "" = no store directory yet. A graphRoot that cannot be looked
// into is an error — "could not look" must never become "empty".
func storeDriver(l storeLayout) (string, error) {
	if l.driver != "" {
		return l.driver, nil
	}
	for _, d := range storeDrivers {
		for _, root := range []string{l.graphRoot, l.runRoot} {
			if root == "" {
				continue
			}
			_, err := os.Lstat(filepath.Join(root, d+"-containers"))
			if err == nil {
				return d, nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
	}
	return "", nil
}

// readStoreContainers lists a rootless store's containers as census rows.
// running maps a full container id to its conmon pid. note describes an
// absent store; err means the store exists and could not be read (the caller
// keeps that a blind spot).
func readStoreContainers(l storeLayout, uid int, running map[string]int) (cs []protocol.ContainerInfo, note string, err error) {
	if _, err := os.Stat(l.graphRoot); errors.Is(err, os.ErrNotExist) {
		return nil, "no container storage at " + l.graphRoot, nil
	} else if err != nil {
		return nil, "", err
	}
	driver, err := storeDriver(l)
	if err != nil {
		return nil, "", err
	}
	if driver == "" {
		return []protocol.ContainerInfo{}, "", nil
	}
	budget := newStoreBudget()
	files := []string{filepath.Join(l.graphRoot, driver+"-containers", "containers.json")}
	if l.runRoot != "" {
		files = append(files, filepath.Join(l.runRoot, driver+"-containers", "volatile-containers.json"))
	}
	var recs []storeContainer
	for _, f := range files {
		b, err := readOwnedFileBudget(f, uid, budget)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		err = decodeStoreList(b, maxStoreRows-len(recs), func(r storeContainer) { recs = append(recs, r) })
		if errors.Is(err, errStoreTooLarge) {
			return nil, "", fmt.Errorf("%w (over %d containers at %s)", errStoreTooLarge, maxStoreRows, f)
		}
		if err != nil {
			return nil, "", fmt.Errorf("%s: not a containers/storage container list", f)
		}
	}

	var images map[string]string // image id → first name, read only if needed
	imageName := func(id string) string {
		if images == nil {
			images = readStoreImages(filepath.Join(l.graphRoot, driver+"-images", "images.json"), uid, budget)
		}
		if n := images[id]; n != "" {
			return n
		}
		return shortID(id)
	}

	cs = []protocol.ContainerInfo{}
	for _, r := range recs {
		var md podmanMetadata
		_ = json.Unmarshal([]byte(r.Metadata), &md)
		c := protocol.ContainerInfo{
			Runtime: "podman",
			Scope:   "user",
			ID:      shortID(r.ID),
			Name:    md.Name,
			Image:   md.ImageName,
			State:   "stopped",
			Status:  "not running (no conmon: exited or never started)",
		}
		if len(r.Names) > 0 {
			c.Name = r.Names[0]
		}
		if c.Image == "" {
			c.Image = imageName(r.ImageID)
		}
		if pid, ok := running[r.ID]; ok {
			c.State = "running"
			c.Status = fmt.Sprintf("running (conmon pid %d)", pid)
		}
		cs = append(cs, c)
	}
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].Name < cs[j].Name })
	return cs, "", nil
}

// readStoreImages maps image id → its first name, from the store driver's
// images.json, charged to the same budget as its containers. Best effort: a
// failure — including a file past what is left of the budget or past
// maxStoreRows images — only costs the rows their human-readable image names
// (they show the image id instead); it never yields a partial map.
func readStoreImages(path string, uid int, budget *storeBudget) map[string]string {
	m := map[string]string{}
	b, err := readOwnedFileBudget(path, uid, budget)
	if err != nil {
		return m
	}
	err = decodeStoreList(b, maxStoreRows, func(im storeImage) {
		if len(im.Names) > 0 {
			m[im.ID] = im.Names[0]
		}
	})
	if err != nil {
		return map[string]string{}
	}
	return m
}

// procEntry is one process from the process table.
type procEntry struct {
	pid  int
	uid  int // real uid
	args []string
}

// procsByComm lists the processes whose comm is exactly comm. Read from
// procRoot, so a machine without /proc (darwin) simply has none.
func procsByComm(comm string) []procEntry {
	var out []procEntry
	dirs, _ := filepath.Glob(filepath.Join(procRoot, "[0-9]*"))
	for _, d := range dirs {
		b, err := os.ReadFile(filepath.Join(d, "comm"))
		if err != nil || strings.TrimSpace(string(b)) != comm {
			continue
		}
		pid, err := strconv.Atoi(filepath.Base(d))
		if err != nil {
			continue
		}
		st, err := os.ReadFile(filepath.Join(d, "status"))
		if err != nil {
			continue
		}
		uid := statusRealUID(string(st))
		if uid < 0 {
			continue
		}
		c, _ := os.ReadFile(filepath.Join(d, "cmdline"))
		out = append(out, procEntry{pid: pid, uid: uid, args: strings.Split(strings.TrimRight(string(c), "\x00"), "\x00")})
	}
	return out
}

// statusRealUID is the real uid on a /proc/<pid>/status "Uid:" line, -1 none.
func statusRealUID(status string) int {
	for _, l := range strings.Split(status, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "Uid:" {
			if n, err := strconv.Atoi(f[1]); err == nil {
				return n
			}
		}
	}
	return -1
}

// conmonContainers maps the full container id each conmon owned by uid is
// monitoring to that conmon's pid. conmon takes the id as `-c <id>`,
// `--cid <id>` or `--cid=<id>`.
func conmonContainers(procs []procEntry, uid int) map[string]int {
	m := map[string]int{}
	for _, p := range procs {
		if p.uid != uid {
			continue
		}
		for i, a := range p.args {
			switch {
			case (a == "-c" || a == "--cid") && i+1 < len(p.args):
				m[p.args[i+1]] = p.pid
			case strings.HasPrefix(a, "--cid="):
				m[strings.TrimPrefix(a, "--cid=")] = p.pid
			}
		}
	}
	return m
}

// usernsFailure says whether a rootless podman failed because it could not
// enter its user namespace — the one failure the store fallback answers.
// A permission error on the API socket or a broken install is not this.
func usernsFailure(stderr string) bool {
	s := strings.ToLower(stderr)
	for _, m := range []string{
		"cannot clone", "cannot re-exec process", "newuidmap", "newgidmap",
		"user namespace", "uid_map", "cannot set up namespace",
	} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// usernsReason names, as far as the kernel says, why unprivileged user
// namespaces are refused — for the note, so the reader learns the cause.
func usernsReason(cliErr string) string {
	read := func(p string) string {
		b, _ := os.ReadFile(filepath.Join(procRoot, "sys", "kernel", p))
		return strings.TrimSpace(string(b))
	}
	switch {
	case read("apparmor_restrict_unprivileged_userns") == "1":
		return "podman CLI cannot create a user namespace (kernel.apparmor_restrict_unprivileged_userns=1)"
	case read("unprivileged_userns_clone") == "0":
		return "podman CLI cannot create a user namespace (kernel.unprivileged_userns_clone=0)"
	}
	return "podman CLI cannot create a user namespace (" + firstLine(cliErr) + ")"
}

// censusRootlessStore is the fallback in one call: resolve u's store, read it,
// match conmons, and record the area; reason (why the CLI could not answer)
// leads the note. It reports false when the store could
// not be read, having recorded nothing — the caller then keeps the original
// blind spot, extended with why the fallback failed (returned as detail).
func censusRootlessStore(inv *protocol.InventoryInfo, area, owner string, u storeUser, reason string) (bool, string) {
	if !filepath.IsAbs(u.home) && !filepath.IsAbs(u.xdgData) {
		return false, "storage fallback failed: home directory of uid " + strconv.Itoa(u.uid) + " unknown"
	}
	l := rootlessStoreLayout(u, func(p string) (string, bool) {
		// The system storage.conf is root's file (a symlink there is root's
		// choice); a user's own is held to the owned-file rule.
		read := func() ([]byte, error) { return readOwnedFile(p, u.uid) }
		if strings.HasPrefix(p, "/etc/") {
			read = func() ([]byte, error) { return os.ReadFile(p) }
		}
		b, err := read()
		return string(b), err == nil
	})
	cs, absentNote, err := readStoreContainers(l, u.uid, conmonContainers(procsByComm("conmon"), u.uid))
	if err != nil {
		return false, "storage fallback failed: " + firstLine(err.Error())
	}
	if owner != "" {
		cs = withOwner(cs, owner)
	}
	inv.Containers = append(inv.Containers, cs...)
	note := reason + "; read from storage at " + l.graphRoot
	if absentNote != "" {
		note = reason + "; " + absentNote + " (nothing created yet)"
	}
	addSource(inv, area, storeSource, "ok", note)
	return true, ""
}
