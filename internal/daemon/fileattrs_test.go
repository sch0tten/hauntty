package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A pull with no_follow says what is at the path itself, and a push with
// attrs and no_follow makes the file exactly that, or writes nothing.

// attrsAt is the attributes of a file of the test's.
func attrsAt(t *testing.T, path string) *protocol.FileAttrs {
	t.Helper()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := attrsOf(st)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// The setuid, setgid and sticky bits are part of a file's mode: a host's file
// with one of them is refused, so losing one here would lose it on the file.
func TestAModeKeepsItsHighBits(t *testing.T) {
	for m, want := range map[os.FileMode]uint32{
		0o644:                  0o644,
		os.ModeSetuid | 0o755:  0o4755,
		os.ModeSetgid | 0o750:  0o2750,
		os.ModeSticky | 0o777:  0o1777,
		os.ModeSymlink | 0o777: 0o777,
		os.ModeSetuid | os.ModeSetgid | os.ModeSticky | 0o7: 0o7007,
	} {
		if got := modeBits(m); got != want {
			t.Errorf("%v: %04o, want %04o", m, got, want)
		}
	}
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, os.ModeSetuid|0o700); err != nil {
		t.Fatal(err)
	}
	if a := attrsAt(t, file); a.Mode != 0o4700 {
		t.Errorf("a setuid file: %04o", a.Mode)
	}
}

func TestPullNoFollowSaysWhatIsAtThePath(t *testing.T) {
	sess, dir := xferSession(t)
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("x\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"link": file, "dangling": "/nowhere/at/all"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		info, data, err := handlePullFile(sess, &protocol.Request{Path: name, NoFollow: true})
		if err != nil || info.Link != target || info.Attrs != nil || info.Absent || len(data) != 0 {
			t.Errorf("%s: %+v %q %v", name, info, data, err)
		}
	}
	info, _, err := handlePullFile(sess, &protocol.Request{Path: "none", NoFollow: true})
	if err != nil || !info.Absent || info.Attrs != nil || info.Link != "" {
		t.Errorf("absent: %+v %v", info, err)
	}
	info, data, err := handlePullFile(sess, &protocol.Request{Path: "f", NoFollow: true})
	if err != nil || info.Attrs == nil || string(data) != "x\n" || info.SHA256 != hashBytes(data) {
		t.Fatalf("file: %+v %q %v", info, data, err)
	}
	if a := info.Attrs; int(a.UID) != os.Geteuid() || a.Mode != 0o640 || !strings.Contains(a.Owner, ":") {
		t.Errorf("attrs: %+v", a)
	}
	mkfifo(t, filepath.Join(dir, "pipe"))
	for _, p := range []string{"pipe", "."} {
		if info, _, err := handlePullFile(sess, &protocol.Request{Path: p, NoFollow: true}); err == nil {
			t.Errorf("%s: %+v", p, info)
		}
	}
	// Without it a pull is as it was: through the link, with none of these.
	info, data, err = handlePullFile(sess, &protocol.Request{Path: "link"})
	if err != nil || string(data) != "x\n" || info.Attrs != nil || info.Link != "" {
		t.Errorf("a plain pull: %+v %q %v", info, data, err)
	}
}

func TestPushWithAttrsKeepsThemOrWritesNothing(t *testing.T) {
	sess, dir := xferSession(t)
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(file, os.Geteuid(), os.Getegid()); err != nil {
		t.Fatal(err)
	}
	own := attrsAt(t, file)
	for _, mode := range []uint32{0o640, 0, 0o600} {
		a := *own
		a.Mode = mode
		if _, err := handlePushFile(sess, &protocol.Request{Path: "f", Data: []byte("new\n"), NoFollow: true, Attrs: &a}); err != nil {
			t.Fatal(err)
		}
		if got := attrsAt(t, file); *got != (protocol.FileAttrs{UID: a.UID, GID: a.GID, Mode: mode, Owner: own.Owner}) {
			t.Errorf("mode %04o: the file is %+v", mode, got)
		}
	}
	refused := map[string]*protocol.FileAttrs{"setuid": {UID: own.UID, GID: own.GID, Mode: 0o4755}}
	if os.Geteuid() != 0 {
		refused["another's"] = &protocol.FileAttrs{UID: own.UID + 1, GID: own.GID, Mode: 0o600}
	}
	for name, a := range refused {
		_, err := handlePushFile(sess, &protocol.Request{Path: "f", Data: []byte("bad\n"), NoFollow: true, Attrs: a})
		if err == nil || !strings.Contains(err.Error(), "was not written") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, target := range map[string]string{"link": file, "dangling": filepath.Join(dir, "ghost")} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		_, err := handlePushFile(sess, &protocol.Request{Path: name, Data: []byte("bad\n"), NoFollow: true})
		if got, _ := os.Readlink(filepath.Join(dir, name)); err == nil || !strings.Contains(err.Error(), "is a symlink") || got != target {
			t.Errorf("%s: %v, and it leads to %q", name, err, got)
		}
	}
	if got, _ := os.ReadFile(file); string(got) != "new\n" {
		t.Errorf("the file holds %q", got)
	}
	if extra := leftovers(t, dir, "f", "link", "dangling"); len(extra) != 0 {
		t.Errorf("left behind: %v", extra)
	}
}

func TestWhichFilesAnAccountCanKeep(t *testing.T) {
	ops := account{uid: 1000, groups: []int{1000, 4}}
	for name, c := range map[string]struct {
		who  account
		a    protocol.FileAttrs
		want string
	}{
		"its own":            {ops, protocol.FileAttrs{UID: 1000, GID: 1000, Mode: 0o600}, ""},
		"its own, group adm": {ops, protocol.FileAttrs{UID: 1000, GID: 4, Mode: 0o640}, ""},
		"root's":             {ops, protocol.FileAttrs{UID: 0, GID: 0, Mode: 0o644, Owner: "root:root"}, "it belongs to root (uid 0)"},
		"another group":      {ops, protocol.FileAttrs{UID: 1000, GID: 33, Mode: 0o644, Owner: "ops:web"}, "its group is web (gid 33)"},
		"setgid":             {ops, protocol.FileAttrs{UID: 1000, GID: 1000, Mode: 0o2755}, "its mode is 2755"},
		"root, any":          {account{}, protocol.FileAttrs{UID: 33, GID: 33, Mode: 0o600}, ""},
		"root, setuid":       {account{}, protocol.FileAttrs{Mode: 0o4755}, "its mode is 4755"},
	} {
		if got := c.who.noKeep(&c.a); (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestTheGuestsLookIsParsedWholeOrRefused(t *testing.T) {
	for out, want := range map[string]protocol.FileInfo{
		"none\n":                        {Absent: true},
		"link /srv/a b\n":               {Link: "/srv/a b"},
		"link  \n":                      {Link: " "},
		"file 0 4 640 root:adm\n":       {Attrs: &protocol.FileAttrs{GID: 4, Mode: 0o640, Owner: "root:adm"}},
		"file 7 7 0 UNKNOWN:UNKNOWN\n":  {Attrs: &protocol.FileAttrs{UID: 7, GID: 7, Owner: "UNKNOWN:UNKNOWN"}},
		"file 0 0 4755 root:root\n":     {Attrs: &protocol.FileAttrs{Mode: 0o4755, Owner: "root:root"}},
		"file 1 2 644 a:domain users\n": {Attrs: &protocol.FileAttrs{UID: 1, GID: 2, Mode: 0o644, Owner: "a:domain users"}},
	} {
		got, err := parseGuestLook("/etc/x", out)
		if err != nil || got.Absent != want.Absent || got.Link != want.Link || (got.Attrs == nil) != (want.Attrs == nil) || got.Attrs != nil && *got.Attrs != *want.Attrs {
			t.Errorf("%q: %+v %v", out, got, err)
		}
	}
	for _, out := range []string{"", "\n", "link\n", "link \n", "other\n", "file\n", "file 0 0 644\n", "file -1 0 644 a:b\n",
		"file 0 0 888 a:b\n", "file 0 0 100644 a:b\n", "file 4294967296 0 644 a:b\n", "yes\n"} {
		if got, err := parseGuestLook("/etc/x", out); err == nil {
			t.Errorf("%q was taken for %+v", out, got)
		}
	}
}

// gnuStat gives the guest the stat of its own system.
func gnuStat(a *fakeAgent) {
	if runtime.GOOS == "darwin" {
		// Its %Lp is the low permission bits; %Mp%Lp has the setuid ones too.
		a.setTool("stat", `shift 2; exec /usr/bin/stat -f 'file %u %g %Mp%Lp %Su:%Sg' "$@"`)
	}
}

func TestAGuestFileKeepsItsAttributes(t *testing.T) {
	h := newFakeHypervisor(t)
	agent := h.addGuest("app01").agent
	gnuStat(agent)
	dest := agent.hostPath("/srv/app.conf")
	if err := os.WriteFile(dest, []byte("old\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(dest, os.Geteuid(), os.Getegid()); err != nil {
		t.Fatal(err)
	}
	pull := func(path string) (*protocol.GuestResult, []byte) {
		t.Helper()
		res, data, err := pullFromGuest(h.conn(), &protocol.Request{VM: "app01", Path: path, NoFollow: true})
		if err != nil || res.File == nil {
			t.Fatalf("%s: %+v %v", path, res, err)
		}
		return res, data
	}
	res, data := pull("/srv/app.conf")
	if string(data) != "old\n" || res.File.Attrs == nil || res.File.Attrs.Mode != 0o640 || int(res.File.Attrs.UID) != os.Geteuid() {
		t.Fatalf("%+v %q", res.File, data)
	}
	if _, err := pushToGuest(h.conn(), &protocol.Request{VM: "app01", Path: "/srv/app.conf", Data: []byte("new\n"), NoFollow: true, Attrs: res.File.Attrs}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "new\n" || attrsAt(t, dest).Mode != 0o640 {
		t.Errorf("%q %+v", got, attrsAt(t, dest))
	}
	if res, _ := pull("/srv/none"); !res.File.Absent {
		t.Errorf("absent: %+v", res.File)
	}
	link := agent.hostPath("/srv/link")
	if err := os.Symlink("/srv/nowhere", link); err != nil {
		t.Fatal(err)
	}
	if res, _ := pull("/srv/link"); res.File.Link != "/srv/nowhere" {
		t.Errorf("a dangling link: %+v", res.File)
	}
	_, err := pushToGuest(h.conn(), &protocol.Request{VM: "app01", Path: "/srv/link", Data: []byte("x"), NoFollow: true})
	if to, _ := os.Readlink(link); err == nil || !strings.Contains(err.Error(), "symlink") || to != "/srv/nowhere" {
		t.Errorf("a push to a link: %v, and it leads to %q", err, to)
	}
	if extra := leftovers(t, agent.hostPath("/srv"), "app.conf", "link"); len(extra) != 0 {
		t.Errorf("left in the guest: %v", extra)
	}
	agent.requireSafe(t)
}

// Where no command runs, a read says that the path was not looked at, and a
// write that would have to keep something is refused.
func TestAGuestWithoutExecIsNotWrittenWithAttrs(t *testing.T) {
	h := newFakeHypervisor(t)
	agent := h.addGuest("app01").agent
	agent.disable("guest-exec", "guest-exec-status")
	dest := agent.hostPath("/srv/app.conf")
	if err := os.WriteFile(dest, []byte("old\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	res, data, err := pullFromGuest(h.conn(), &protocol.Request{VM: "app01", Path: "/srv/app.conf", NoFollow: true})
	if err != nil || string(data) != "old\n" || res.File.Attrs != nil || !strings.Contains(res.Note, "were not read") {
		t.Errorf("%+v %q %v", res, data, err)
	}
	for _, r := range []*protocol.Request{{NoFollow: true}, {Attrs: &protocol.FileAttrs{Mode: 0o600}}} {
		r.VM, r.Path, r.Data = "app01", "/srv/app.conf", []byte("new\n")
		if _, err := pushToGuest(h.conn(), r); err == nil || !strings.Contains(err.Error(), "was not written") {
			t.Errorf("%+v: %v", r, err)
		}
	}
	if got, _ := os.ReadFile(dest); string(got) != "old\n" {
		t.Errorf("it holds %q", got)
	}
}
