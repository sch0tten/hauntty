package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Rootless podman that cannot get a user namespace cannot be asked what it
// runs. Its containers are then read from the store on disk, with what could
// not be established recorded as the area's status.

// mkProcEntry writes a fake /proc/<pid> with comm, status (real uid) and cmdline.
func mkProcEntry(t *testing.T, proc, pid, comm string, uid int, args ...string) {
	t.Helper()
	d := filepath.Join(proc, pid)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	u := strconv.Itoa(uid)
	os.WriteFile(filepath.Join(d, "comm"), []byte(comm+"\n"), 0o644)
	os.WriteFile(filepath.Join(d, "status"), []byte("Name:\t"+comm+"\nUid:\t"+u+"\t"+u+"\t"+u+"\t"+u+"\n"), 0o644)
	os.WriteFile(filepath.Join(d, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0o644)
}

func withProcRoot(t *testing.T, dir string) {
	t.Helper()
	saved := procRoot
	procRoot = dir
	t.Cleanup(func() { procRoot = saved })
}

const (
	redisID = "4044ed5b32a2db5c42c7486806b6f710697255a4f9d8fd56e7632427eb503398"
	oldID   = "1111111111111111111111111111111111111111111111111111111111111111"
	imgID   = "bb8953020f6597e47d5d699a9910a25d77a69608dbd58e0f722940598ed85fc0"
	img2ID  = "2222222222222222222222222222222222222222222222222222222222222222"
)

// containersJSON is a containers/storage containers.json as podman 5 writes
// it (taken from a live rootless store; layer/flags fields trimmed). The
// second record has no podman metadata, so its image name comes from
// images.json.
const containersJSON = `[
 {"id":"` + redisID + `","names":["bench-inv-redis"],"image":"` + imgID + `","layer":"aa",
  "metadata":"{\"image-name\":\"docker.io/library/redis:7-alpine\",\"image-id\":\"` + imgID + `\",\"name\":\"bench-inv-redis\",\"created-at\":1796082193}",
  "created":"2026-11-30T23:43:13.271888097Z","flags":{"MountLabel":""}},
 {"id":"` + oldID + `","names":["zz-buildah-working"],"image":"` + img2ID + `","layer":"bb","created":"2026-11-01T00:00:00Z"}
]`

const imagesJSON = `[{"id":"` + img2ID + `","names":["quay.io/example/tool:1"]},{"id":"` + imgID + `","names":["docker.io/library/redis:7-alpine"]}]`

func writeStore(t *testing.T, graph string) {
	t.Helper()
	for dir, body := range map[string]string{
		"overlay-containers/containers.json": containersJSON,
		"overlay-images/images.json":         imagesJSON,
	} {
		p := filepath.Join(graph, dir)
		os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadStoreContainers(t *testing.T) {
	graph := filepath.Join(t.TempDir(), "storage")
	writeStore(t, graph)
	uid := os.Getuid()

	cs, note, err := readStoreContainers(storeLayout{graphRoot: graph, runRoot: filepath.Join(t.TempDir(), "none")}, uid,
		map[string]int{redisID: 36782})
	if err != nil || note != "" {
		t.Fatalf("read: %v %q", err, note)
	}
	if len(cs) != 2 {
		t.Fatalf("rows = %+v", cs)
	}
	r := cs[0]
	if r.Name != "bench-inv-redis" || r.ID != redisID[:12] || r.Image != "docker.io/library/redis:7-alpine" ||
		r.State != "running" || !strings.Contains(r.Status, "conmon pid 36782") || r.Runtime != "podman" || r.Scope != "user" {
		t.Errorf("running row = %+v", r)
	}
	o := cs[1]
	if o.Name != "zz-buildah-working" || o.Image != "quay.io/example/tool:1" || o.State != "stopped" {
		t.Errorf("stopped row (image via images.json) = %+v", o)
	}

	// The node03 shape: the store directory exists (db.sql, libpod/) but no
	// container was ever created — zero rows, no error.
	empty := filepath.Join(t.TempDir(), "storage")
	os.MkdirAll(filepath.Join(empty, "libpod"), 0o700)
	os.WriteFile(filepath.Join(empty, "db.sql"), []byte("x"), 0o600)
	if cs, note, err := readStoreContainers(storeLayout{graphRoot: empty}, uid, nil); err != nil || note != "" || len(cs) != 0 {
		t.Errorf("empty store: %+v %q %v", cs, note, err)
	}
	// No store at all: zero rows, with a note.
	if cs, note, err := readStoreContainers(storeLayout{graphRoot: filepath.Join(t.TempDir(), "nope")}, uid, nil); err != nil ||
		!strings.Contains(note, "no container storage") || len(cs) != 0 {
		t.Errorf("no store: %+v %q %v", cs, note, err)
	}
	// Volatile containers in the runroot are read too.
	run := filepath.Join(t.TempDir(), "containers")
	os.MkdirAll(filepath.Join(run, "overlay-containers"), 0o700)
	os.WriteFile(filepath.Join(run, "overlay-containers", "volatile-containers.json"),
		[]byte(`[{"id":"`+img2ID+`","names":["tmp1"],"image":"`+imgID+`"}]`), 0o600)
	if cs, _, err := readStoreContainers(storeLayout{graphRoot: empty, runRoot: run}, uid, nil); err != nil || len(cs) != 1 || cs[0].Name != "tmp1" {
		t.Errorf("volatile: %+v %v", cs, err)
	}
	// A store the census cannot read stays an error (the caller's blind spot).
	if os.Geteuid() != 0 {
		locked := filepath.Join(t.TempDir(), "storage")
		writeStore(t, locked)
		os.Chmod(locked, 0o000)
		t.Cleanup(func() { os.Chmod(locked, 0o700) })
		if _, _, err := readStoreContainers(storeLayout{graphRoot: locked}, uid, nil); err == nil {
			t.Error("unreadable store must be an error, not an empty list")
		}
	}
	// Garbage in containers.json is an error, not zero containers.
	bad := filepath.Join(t.TempDir(), "storage")
	os.MkdirAll(filepath.Join(bad, "vfs-containers"), 0o700)
	os.WriteFile(filepath.Join(bad, "vfs-containers", "containers.json"), []byte("not json"), 0o600)
	if _, _, err := readStoreContainers(storeLayout{graphRoot: bad}, uid, nil); err == nil {
		t.Error("unparseable store must be an error")
	}
}

func TestReadOwnedFileRefusals(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "containers.json")
	os.WriteFile(f, []byte("[]"), 0o600)
	link := filepath.Join(dir, "link.json")
	os.Symlink(f, link)
	uid := os.Getuid()

	if b, err := readOwnedFile(f, uid); err != nil || string(b) != "[]" {
		t.Errorf("own file: %q %v", b, err)
	}
	// The owner's own symlink is followed (dotfile managers).
	if _, err := readOwnedFile(link, uid); err != nil {
		t.Errorf("owner's symlink: %v", err)
	}
	// Read on behalf of another uid: a symlink is never followed, and a file
	// that uid does not own is refused.
	if _, err := readOwnedFile(link, uid+1); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("other uid's symlink followed: %v", err)
	}
	if _, err := readOwnedFile(f, uid+1); err == nil || !strings.Contains(err.Error(), "owned by") {
		t.Errorf("ownership not checked: %v", err)
	}
	if _, err := readOwnedFile(filepath.Join(dir, "missing"), uid); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file must be ErrNotExist: %v", err)
	}
	if _, err := readOwnedFile(dir, uid); err == nil {
		t.Error("a directory is not a store file")
	}
}

func TestRootlessStoreLayout(t *testing.T) {
	u := storeUser{uid: 1000, name: "alice", home: "/home/alice"}
	none := func(string) (string, bool) { return "", false }
	if l := rootlessStoreLayout(u, none); l.graphRoot != "/home/alice/.local/share/containers/storage" || l.runRoot != "/run/user/1000/containers" {
		t.Errorf("defaults = %+v", l)
	}
	u2 := u
	u2.xdgData, u2.runtimeDir = "/data/alice", "/run/user/1000"
	if l := rootlessStoreLayout(u2, none); l.graphRoot != "/data/alice/containers/storage" {
		t.Errorf("XDG_DATA_HOME = %+v", l)
	}

	files := map[string]string{
		"/etc/containers/storage.conf": "[storage]\ndriver = \"overlay\"\nrootless_storage_path = \"/srv/podman/$USER/$UID\"\n[storage.options]\ngraphroot = \"/wrong\"\n",
	}
	read := func(p string) (string, bool) { s, ok := files[p]; return s, ok }
	if l := rootlessStoreLayout(u, read); l.graphRoot != "/srv/podman/alice/1000" || l.driver != "overlay" {
		t.Errorf("system rootless_storage_path + driver = %+v", l)
	}
	files["/home/alice/.config/containers/storage.conf"] = "# mine\n[storage]\ngraphroot = '$HOME/podstore' # comment\nrunroot = \"/tmp/alice-run\"\n"
	if l := rootlessStoreLayout(u, read); l.graphRoot != "/home/alice/podstore" || l.runRoot != "/tmp/alice-run" {
		t.Errorf("user graphroot wins = %+v", l)
	}
	// The user's driver wins over the system's; one that is not a single
	// plain path element is ignored (it becomes part of a path root reads).
	files["/home/alice/.config/containers/storage.conf"] = "[storage]\ndriver = \"vfs\"\n"
	if l := rootlessStoreLayout(u, read); l.driver != "vfs" {
		t.Errorf("user driver = %+v", l)
	}
	files["/home/alice/.config/containers/storage.conf"] = "[storage]\ndriver = \"../../etc\"\n"
	if l := rootlessStoreLayout(u, read); l.driver != "overlay" {
		t.Errorf("path-shaped driver must be ignored: %+v", l)
	}
}

// Only ONE driver's files are read — a stale driver directory
// must not add phantom containers, and N hard links of one big
// containers.json in N "x-containers" directories must not multiply what a
// root census parses.
func TestStoreReadsOneDriver(t *testing.T) {
	uid := os.Getuid()
	graph := filepath.Join(t.TempDir(), "storage")
	writeStore(t, graph) // overlay-containers: 2 containers
	stale := `[{"id":"` + oldID + `","names":["phantom"],"image":"` + imgID + `"}]`
	for _, d := range []string{"vfs-containers", "x-containers", "evil-containers"} {
		os.MkdirAll(filepath.Join(graph, d), 0o700)
		os.WriteFile(filepath.Join(graph, d, "containers.json"), []byte(stale), 0o600)
	}
	cs, _, err := readStoreContainers(storeLayout{graphRoot: graph}, uid, nil)
	if err != nil || len(cs) != 2 {
		t.Fatalf("overlay preferred, others ignored: %+v %v", cs, err)
	}
	for _, c := range cs {
		if c.Name == "phantom" {
			t.Errorf("stale driver directory read: %+v", cs)
		}
	}
	// storage.conf's driver wins, even over a present overlay directory.
	cs, _, err = readStoreContainers(storeLayout{graphRoot: graph, driver: "vfs"}, uid, nil)
	if err != nil || len(cs) != 1 || cs[0].Name != "phantom" {
		t.Errorf("configured driver: %+v %v", cs, err)
	}
	// A configured driver with no directory is an empty store, not a fallback.
	cs, _, err = readStoreContainers(storeLayout{graphRoot: graph, driver: "btrfs"}, uid, nil)
	if err != nil || len(cs) != 0 {
		t.Errorf("configured driver, no files: %+v %v", cs, err)
	}
}

func TestStoreCapsRowsAndBytes(t *testing.T) {
	uid := os.Getuid()
	mk := func(body string) string {
		graph := filepath.Join(t.TempDir(), "storage")
		os.MkdirAll(filepath.Join(graph, "overlay-containers"), 0o700)
		os.WriteFile(filepath.Join(graph, "overlay-containers", "containers.json"), []byte(body), 0o600)
		return graph
	}
	// Past maxStoreRows records: no rows, errStoreTooLarge (the caller's blind spot).
	many := "[" + strings.Repeat("{},", maxStoreRows) + "{}]"
	if cs, _, err := readStoreContainers(storeLayout{graphRoot: mk(many)}, uid, nil); !errors.Is(err, errStoreTooLarge) || cs != nil {
		t.Errorf("row cap: %d rows, %v", len(cs), err)
	}
	// Exactly maxStoreRows is still read.
	exact := "[" + strings.Repeat("{},", maxStoreRows-1) + "{}]"
	if cs, _, err := readStoreContainers(storeLayout{graphRoot: mk(exact)}, uid, nil); err != nil || len(cs) != maxStoreRows {
		t.Errorf("at the row cap: %d rows, %v", len(cs), err)
	}
	// The row cap spans containers.json + volatile-containers.json.
	graph := mk("[" + strings.Repeat("{},", maxStoreRows-2) + "{}]")
	run := filepath.Join(t.TempDir(), "run")
	os.MkdirAll(filepath.Join(run, "overlay-containers"), 0o700)
	os.WriteFile(filepath.Join(run, "overlay-containers", "volatile-containers.json"), []byte("[{},{}]"), 0o600)
	if _, _, err := readStoreContainers(storeLayout{graphRoot: graph, runRoot: run}, uid, nil); !errors.Is(err, errStoreTooLarge) {
		t.Errorf("row cap across files: %v", err)
	}
	// The byte cap spans files: two files that each fit but together do not.
	half := maxStoreBytes/2 + 1
	big := "[" + strings.Repeat(" ", half-2) + "]"
	graph = mk(big)
	os.WriteFile(filepath.Join(run, "overlay-containers", "volatile-containers.json"), []byte(big), 0o600)
	if _, _, err := readStoreContainers(storeLayout{graphRoot: graph, runRoot: run}, uid, nil); !errors.Is(err, errStoreTooLarge) ||
		!strings.Contains(err.Error(), "store larger than the census reads") {
		t.Errorf("byte cap across files: %v", err)
	}
	if _, _, err := readStoreContainers(storeLayout{graphRoot: graph}, uid, nil); err != nil {
		t.Errorf("one file under the cap: %v", err)
	}

	// Through censusRootlessStore: the area stays a blind spot, named.
	home := t.TempDir()
	sg := filepath.Join(home, ".local", "share", "containers", "storage", "overlay-containers")
	os.MkdirAll(sg, 0o700)
	os.WriteFile(filepath.Join(sg, "containers.json"), []byte(many), 0o600)
	withProcRoot(t, t.TempDir())
	inv := &protocol.InventoryInfo{}
	ok, why := censusRootlessStore(inv, "containers/podman-user", "", storeUser{uid: uid, name: "me", home: home, runtimeDir: filepath.Join(home, "run")}, "x")
	if ok || !strings.Contains(why, "store larger than the census reads") || len(inv.Containers) != 0 || len(inv.Sources) != 0 {
		t.Errorf("over the cap must stay a blind spot: ok=%v why=%q %+v", ok, why, inv)
	}
}

func TestDecodeStoreList(t *testing.T) {
	var n int
	count := func(storeImage) { n++ }
	for body, want := range map[string]int{"null": 0, "[]": 0, " [ {} , {} ]\n": 2} {
		n = 0
		if err := decodeStoreList([]byte(body), 10, count); err != nil || n != want {
			t.Errorf("%q: n=%d %v", body, n, err)
		}
	}
	for _, body := range []string{"{}", "not json", "[{}", "[{}] [{}]"} {
		if err := decodeStoreList([]byte(body), 10, count); err == nil {
			t.Errorf("%q must be an error", body)
		}
	}
	// Image names past the budget fall back to ids, never a partial map.
	dir := t.TempDir()
	p := filepath.Join(dir, "images.json")
	os.WriteFile(p, []byte(imagesJSON), 0o600)
	if m := readStoreImages(p, os.Getuid(), &storeBudget{bytes: int64(len(imagesJSON))}); len(m) != 2 {
		t.Errorf("images within budget: %v", m)
	}
	if m := readStoreImages(p, os.Getuid(), &storeBudget{bytes: 10}); len(m) != 0 {
		t.Errorf("images past budget: %v", m)
	}
}

func TestConmonContainers(t *testing.T) {
	proc := t.TempDir()
	// The node03 shape: a ROOTFUL container's conmon (uid 0) must never be
	// credited to the user's rootless store.
	mkProcEntry(t, proc, "76613", "conmon", 0, "/usr/bin/conmon", "--api-version", "1", "-c", oldID, "-u", oldID, "-n", "bench-inv-web")
	mkProcEntry(t, proc, "36782", "conmon", 1000, "/usr/bin/conmon", "--api-version", "1", "-c", redisID, "-u", redisID)
	mkProcEntry(t, proc, "500", "conmon", 1000, "/usr/bin/conmon", "--cid="+img2ID)
	mkProcEntry(t, proc, "501", "bash", 1000, "bash", "-c", imgID)
	withProcRoot(t, proc)

	m := conmonContainers(procsByComm("conmon"), 1000)
	if len(m) != 2 || m[redisID] != 36782 || m[img2ID] != 500 {
		t.Errorf("uid 1000 conmons = %v", m)
	}
	if m := conmonContainers(procsByComm("conmon"), 0); len(m) != 1 || m[oldID] != 76613 {
		t.Errorf("uid 0 conmons = %v", m)
	}
}

func TestUsernsFailure(t *testing.T) {
	for _, s := range []string{
		"cannot clone: Permission denied\nError: cannot re-exec process",
		"cannot set up namespace using \"/usr/bin/newuidmap\": exit status 1",
		"Error: write to uid_map failed: Operation not permitted",
		"Error: cannot clone: Operation not permitted\nuser namespaces are not enabled",
	} {
		if !usernsFailure(s) {
			t.Errorf("not recognised as a userns failure: %q", s)
		}
	}
	for _, s := range []string{
		"Error: cannot connect to Podman socket: permission denied",
		"Error: database is locked",
	} {
		if usernsFailure(s) {
			t.Errorf("wrongly treated as a userns failure: %q", s)
		}
	}
}

func TestCensusRootlessStoreRecordsArea(t *testing.T) {
	home := t.TempDir()
	proc := t.TempDir()
	os.MkdirAll(filepath.Join(proc, "sys", "kernel"), 0o755)
	os.WriteFile(filepath.Join(proc, "sys", "kernel", "apparmor_restrict_unprivileged_userns"), []byte("1\n"), 0o644)
	uid := os.Getuid()
	mkProcEntry(t, proc, "36782", "conmon", uid, "/usr/bin/conmon", "-c", redisID)
	withProcRoot(t, proc)
	writeStore(t, filepath.Join(home, ".local", "share", "containers", "storage"))
	u := storeUser{uid: uid, name: "me", home: home, runtimeDir: filepath.Join(home, "run")}

	inv := &protocol.InventoryInfo{Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}}
	ok, why := censusRootlessStore(inv, "containers/podman-user", "", u, usernsReason("cannot clone: Permission denied"))
	if !ok {
		t.Fatalf("fallback failed: %s", why)
	}
	s := inv.Sources[len(inv.Sources)-1]
	if s.Source != storeSource || s.Status != "ok" || !strings.Contains(s.Note, "apparmor_restrict_unprivileged_userns=1") ||
		!strings.Contains(s.Note, "read from storage") {
		t.Errorf("source = %+v", s)
	}
	if len(inv.Containers) != 2 || inv.Containers[0].State != "running" {
		t.Errorf("containers = %+v", inv.Containers)
	}
	protocol.BuildVisibility(inv)
	if !inv.Visibility.Complete {
		t.Errorf("store read must not be a blind spot: %+v", inv.Visibility)
	}

	// Another user's store, read as root, carries their name as owner.
	inv = &protocol.InventoryInfo{}
	if ok, _ := censusRootlessStore(inv, "containers/podman-user-alice", "alice", u, "no podman CLI installed"); !ok ||
		inv.Containers[0].Owner != "alice" || !strings.HasPrefix(inv.Sources[0].Note, "no podman CLI installed;") {
		t.Errorf("other user: %+v %+v", inv.Sources, inv.Containers)
	}

	// Unknown home: no relative-path guessing, the caller keeps its blind spot.
	inv = &protocol.InventoryInfo{}
	if ok, why := censusRootlessStore(inv, "a", "", storeUser{uid: 4242}, "x"); ok || !strings.Contains(why, "unknown") || len(inv.Sources) != 0 {
		t.Errorf("unknown home: ok=%v why=%q %+v", ok, why, inv.Sources)
	}
}
