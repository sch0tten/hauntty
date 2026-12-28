package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// What a file is besides its bytes, for a caller that rewrites it and may
// have to put it back: its owner, group and mode, and whether the path is a
// symlink. Asked for with no_follow; a pull or push without it is as before.

// openNoFollow is openRegular for the path itself. Exactly one of f, link
// and absent is set when err is nil.
func openNoFollow(path string) (f *os.File, st fs.FileInfo, link string, absent bool, err error) {
	st, err = os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil, "", true, nil
	case err != nil:
		return nil, nil, "", false, err
	case st.Mode()&fs.ModeSymlink != 0:
		link, err = os.Readlink(path)
		return nil, nil, link, false, err
	case !st.Mode().IsRegular():
		return nil, nil, "", false, &notRegularError{path: path, kind: fileKind(st.Mode())}
	}
	// A link put there since fails the open (ELOOP).
	f, st, err = openCheckedFile(path, os.O_RDONLY|syscall.O_NOFOLLOW)
	return f, st, "", false, err
}

// modeBits is a file's mode as chmod(2) counts it, at most 07777. It is made
// from the portable mode, because Stat_t.Mode has another type on each system.
func modeBits(m fs.FileMode) uint32 {
	bits := uint32(m.Perm())
	for _, b := range []struct {
		in  fs.FileMode
		out uint32
	}{{fs.ModeSetuid, 0o4000}, {fs.ModeSetgid, 0o2000}, {fs.ModeSticky, 0o1000}} {
		if m&b.in != 0 {
			bits |= b.out
		}
	}
	return bits
}

// attrsOf is the attributes of an open file.
func attrsOf(st fs.FileInfo) (*protocol.FileAttrs, error) {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("this system does not say who owns a file")
	}
	a := &protocol.FileAttrs{UID: sys.Uid, GID: sys.Gid, Mode: modeBits(st.Mode())}
	u, g := strconv.FormatUint(uint64(a.UID), 10), strconv.FormatUint(uint64(a.GID), 10)
	if x, err := user.LookupId(u); err == nil {
		u = x.Username
	}
	if x, err := user.LookupGroupId(g); err == nil {
		g = x.Name
	}
	a.Owner = u + ":" + g
	return a, nil
}

// account is who a push writes as: a variable of the test's making in tests.
type account struct {
	uid    int
	groups []int
}

func thisAccount() account {
	gs, _ := os.Getgroups() // unreadable: only the group it runs as
	return account{uid: os.Geteuid(), groups: append(gs, os.Getegid())}
}

// noKeep says why the account could not make a file with these attributes.
func (who account) noKeep(a *protocol.FileAttrs) string {
	switch {
	case a.Mode&^0o777 != 0:
		return fmt.Sprintf("its mode is %04o, and a push sets permission bits only", a.Mode)
	case who.uid == 0:
		return ""
	case int64(a.UID) != int64(who.uid):
		return fmt.Sprintf("it belongs to %s (uid %d), and this account (uid %d) cannot give a file to another", ownerName(a), a.UID, who.uid)
	case !slices.Contains(who.groups, int(a.GID)):
		_, g, _ := strings.Cut(a.Owner, ":")
		return fmt.Sprintf("its group is %s (gid %d), and this account (uid %d) is not in it", g, a.GID, who.uid)
	}
	return ""
}

func ownerName(a *protocol.FileAttrs) string {
	u, _, _ := strings.Cut(a.Owner, ":")
	return u
}

// giveAttrs makes a new file's owner, group and mode these, and checks that
// they are: the kernel may drop bits without an error.
func giveAttrs(f *os.File, a *protocol.FileAttrs) error {
	if why := thisAccount().noKeep(a); why != "" {
		return errors.New("the file's owner and mode cannot be kept: " + why)
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if has, err := attrsOf(st); err != nil {
		return err
	} else if has.UID != a.UID || has.GID != a.GID {
		if err := f.Chown(int(a.UID), int(a.GID)); err != nil {
			return err
		}
	}
	if err := f.Chmod(os.FileMode(a.Mode)); err != nil {
		return err
	}
	if st, err = f.Stat(); err != nil {
		return err
	}
	if has, err := attrsOf(st); err != nil {
		return err
	} else if has.UID != a.UID || has.GID != a.GID || has.Mode != a.Mode {
		return fmt.Errorf("the new file is %d:%d %04o, not the %d:%d %04o asked for", has.UID, has.GID, has.Mode, a.UID, a.GID, a.Mode)
	}
	return nil
}

// guestLookScript says what is at a path in a guest: "link" and its target,
// "file" with uid, gid, mode and the owner by name, "other", or "none".
func guestLookScript(path string) string {
	q := shellQuote(path)
	return "if [ -L " + q + " ]; then printf 'link '; readlink " + q +
		"; elif [ -f " + q + " ]; then stat -c 'file %u %g %a %U:%G' " + q +
		"; elif [ -e " + q + " ]; then echo other; else echo none; fi"
}

// guestLook asks a guest what is at a path itself. The answer is the
// guest's text: it is parsed whole or refused.
func guestLook(l agentCaller, dom libvirt.Domain, path string) (*protocol.FileInfo, error) {
	out, errOut, rc, _, err := agentSh(l, dom, guestLookScript(path), 15*time.Second)
	if err != nil || rc != 0 {
		return nil, shFailure("read the owner and mode of "+path+" in the guest", rc, errOut, err)
	}
	return parseGuestLook(path, out)
}

func parseGuestLook(path, out string) (*protocol.FileInfo, error) {
	kind, rest, _ := strings.Cut(strings.TrimSuffix(out, "\n"), " ")
	bad := fmt.Errorf("the guest answered %q for the owner and mode of %s", clip(out, 120), path)
	switch kind {
	case "none":
		return &protocol.FileInfo{Path: path, Absent: true}, nil
	case "other":
		return nil, &notRegularError{path: path, kind: "something else"}
	case "link":
		if rest == "" {
			return nil, bad
		}
		return &protocol.FileInfo{Path: path, Link: rest}, nil
	case "file":
		f := strings.SplitN(rest, " ", 4)
		if len(f) != 4 {
			return nil, bad
		}
		uid, e1 := strconv.ParseUint(f[0], 10, 32)
		gid, e2 := strconv.ParseUint(f[1], 10, 32)
		mode, e3 := strconv.ParseUint(f[2], 8, 32)
		if errors.Join(e1, e2, e3) != nil || mode > 0o7777 {
			return nil, bad
		}
		return &protocol.FileInfo{Path: path, Mode: uint32(mode), Attrs: &protocol.FileAttrs{UID: uint32(uid), GID: uint32(gid), Mode: uint32(mode), Owner: f[3]}}, nil
	}
	return nil, bad
}
