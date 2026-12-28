package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// sudoPullTimeout is the deadline of a `pull --sudo` read: both sudo
// commands run under it. sudoPullGrace is how much longer the handler waits
// for a sudo that outlived the deadline before it answers without it (the
// deadline's kill, the wait for the output pipe, and a margin). Variables so
// that a test can shorten them.
var (
	sudoPullTimeout = 2 * time.Minute
	sudoPullGrace   = subprocWaitDelay + 3*time.Second
)

// Small-file transfer over the channel that is already open and already
// authenticated. Deliberately not a general file-transfer tool: the size cap
// is enforced here as well as client-side, and relative paths resolve against
// the session's CWD — a session is a working directory, so `push x.conf
// etc/app.conf` means what it looks like it means.

// resolvePath makes a request path absolute relative to the session's CWD.
func resolvePath(sess *Session, p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("path required")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(sess.GetCWD(), p)
	}
	return filepath.Clean(p), nil
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func handlePushFile(sess *Session, req *protocol.Request) (*protocol.FileInfo, error) {
	if int64(len(req.Data)) > protocol.MaxTransferBytes {
		return nil, fmt.Errorf("file is %d bytes; hauntty push is for operational files up to %d bytes — use scp/rsync for anything larger",
			len(req.Data), protocol.MaxTransferBytes)
	}
	path, err := resolvePath(sess, req.Path)
	if err != nil {
		return nil, err
	}
	// Permission bits only. The number is a Unix mode on the wire and a
	// Go FileMode here, and the two agree on nothing above 0777: 04755 was
	// reported back as set while the file got 0755, and Go's own setuid bit
	// (1<<23) did set setuid.
	if req.Mode&^0o777 != 0 {
		return nil, fmt.Errorf("mode %#o: push sets permission bits only (0777 and below)", req.Mode)
	}
	mode := os.FileMode(req.Mode)
	if mode == 0 {
		mode = 0644
	}
	// Overwriting keeps the destination's mode unless one was asked for: the
	// temp+rename below creates a new inode, and giving it the local file's
	// mode would silently drop the +x of a script on the host.
	if req.PreserveMode {
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
			mode = st.Mode().Perm()
		}
	}

	// Write via a temp file in the destination directory, then rename: a
	// reader on the host never observes a half-written config.
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".hauntty-push-*")
	if err != nil {
		return nil, fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer osguard.Remove(tmpName) // no-op after a successful rename

	if _, err := tmp.Write(req.Data); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("write: %w", err)
	}
	if req.Attrs != nil {
		mode = os.FileMode(req.Attrs.Mode)
		if err := giveAttrs(tmp, req.Attrs); err != nil {
			tmp.Close()
			return nil, fmt.Errorf("%s was not written: %w", path, err)
		}
	} else if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("chmod: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("close: %w", err)
	}
	if req.NoFollow {
		if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s is a symlink: it is not replaced", path)
		}
	}
	if err := osguard.Rename(tmpName, path); err != nil {
		return nil, fmt.Errorf("rename into place: %w", err)
	}

	return &protocol.FileInfo{
		Path:   path,
		Size:   int64(len(req.Data)),
		Mode:   uint32(mode),
		SHA256: hashBytes(req.Data),
	}, nil
}

func handlePullFile(sess *Session, req *protocol.Request) (*protocol.FileInfo, []byte, error) {
	path, err := resolvePath(sess, req.Path)
	if err != nil {
		return nil, nil, err
	}
	// Only a regular file is read, and that is decided on the descriptor:
	// see openRegular.
	info := &protocol.FileInfo{Path: path}
	var f *os.File
	var st os.FileInfo
	if req.NoFollow {
		f, st, info.Link, info.Absent, err = openNoFollow(path)
		if err == nil && f == nil {
			return info, nil, nil
		}
	} else {
		f, st, err = openRegular(path)
	}
	if err != nil {
		if req.Sudo && os.IsPermission(err) {
			return pullViaSudo(path)
		}
		var special *notRegularError
		if errors.As(err, &special) {
			return nil, nil, fmt.Errorf("%s is %s: hauntty pull transfers single regular files", path, special.kind)
		}
		return nil, nil, err
	}
	defer f.Close()
	if st.Size() > protocol.MaxTransferBytes {
		return nil, nil, fmt.Errorf("%s is %d bytes; hauntty pull is for operational files up to %d bytes — use scp/rsync for anything larger",
			path, st.Size(), protocol.MaxTransferBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, protocol.MaxTransferBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > protocol.MaxTransferBytes {
		return nil, nil, fmt.Errorf("%s grew past the %d-byte transfer cap while reading", path, protocol.MaxTransferBytes)
	}

	info.Size, info.Mode, info.SHA256 = int64(len(data)), uint32(st.Mode().Perm()), hashBytes(data)
	if req.NoFollow {
		if info.Attrs, err = attrsOf(st); err != nil {
			return nil, nil, err
		}
		info.NoKeep = thisAccount().noKeep(info.Attrs)
	}
	return info, data, nil
}

// sudoRead is what `sudo -n` returned for one file: its bytes, or over when
// there were more than the transfer cap.
type sudoRead struct {
	data []byte
	over bool
	err  error
}

// sudoReadFile reads path as root. It is a variable so that a test can put
// a read that never returns in its place.
var sudoReadFile = func(ctx context.Context, path string) sudoRead {
	// `test -f` is the portable regular-file check (GNU and BSD stat disagree
	// on flags); the size cap is enforced on the bytes read below.
	if err := commandContext(ctx, "sudo", "-n", "test", "-f", path).Run(); err != nil {
		return sudoRead{err: fmt.Errorf("%s: permission denied, and `sudo -n test -f` failed (%w) — pull --sudo needs passwordless sudo and a regular file", path, err)}
	}
	// A file over the cap must end the read, not block it: see outputCapped.
	data, over, werr, err := outputCapped(commandContext(ctx, "sudo", "-n", "cat", "--", path), protocol.MaxTransferBytes)
	if err == nil && !over && werr != nil {
		err = fmt.Errorf("sudo -n cat %s: %w", path, werr)
	}
	return sudoRead{data: data, over: over, err: err}
}

// pullViaSudo reads a file this user cannot open through `sudo -n` (never a
// password prompt: a session has no one to answer it). Opt-in per request
// (`pull --sudo`) and read-only; the cap is enforced on the bytes read, so a
// file larger than the transfer limit is refused, not truncated.
//
// The request is answered within sudoPullTimeout plus sudoPullGrace whatever
// sudo does. The deadline's kill cannot be relied on: sudo runs as root, and
// an account that is not root may not signal it. A `cat` that blocks (a FIFO
// put at the path after `test -f` looked) would then hold the handler for as
// long as it lives, so past the grace the handler stops waiting for it and
// says so; the command is left to end with its own open.
func pullViaSudo(path string) (*protocol.FileInfo, []byte, error) {
	if _, err := exec.LookPath("sudo"); err != nil {
		return nil, nil, fmt.Errorf("%s: permission denied, and sudo is not installed", path)
	}
	read, limit := sudoReadFile, sudoPullTimeout+sudoPullGrace
	ctx, cancel := context.WithTimeout(context.Background(), sudoPullTimeout)
	done := make(chan sudoRead, 1)
	go func() {
		defer cancel()
		done <- read(ctx, path)
	}()
	var r sudoRead
	select {
	case r = <-done:
	case <-time.After(limit):
		return nil, nil, fmt.Errorf("%s: `sudo -n cat` did not end within %s and could not be stopped (it runs as root); nothing was read", path, limit)
	}
	if r.err != nil {
		return nil, nil, r.err
	}
	if r.over {
		return nil, nil, fmt.Errorf("%s is larger than the %d-byte transfer cap — use scp or rsync for bulk data", path, protocol.MaxTransferBytes)
	}
	// The real mode is root's business; the local copy of a file this user
	// could not read is written owner-only.
	return &protocol.FileInfo{
		Path:   path,
		Size:   int64(len(r.data)),
		Mode:   0600,
		SHA256: hashBytes(r.data),
	}, r.data, nil
}
