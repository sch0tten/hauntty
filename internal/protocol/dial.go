package protocol

import (
	"fmt"
	"math"
	"net"
	"os"
	"syscall"
	"time"
)

// Daemon sockets are reached through names in /tmp, a directory every local
// account can write to. A client that dialed whatever answers at such a name
// would hand its command text, --stdin-file payloads and push bodies to
// another user who created the name first.
//
// DialDaemon therefore checks twice. Before connecting it refuses a name, or
// the socket a name leads to, that the calling user does not own: /tmp is
// sticky, so a name the caller owns cannot be replaced by anyone else. That
// check cannot cover a name that does not exist yet, which any account may
// create between the check and the connect. So after connecting, and before
// the caller can write a byte, it asks the kernel which account holds the
// other end (SO_PEERCRED on Linux, LOCAL_PEERCRED on macOS) and closes the
// connection unless it is the caller's own. The second check is the one that
// decides; the first keeps the client from connecting to a stranger at all
// and gives the more useful error.

// ErrForeignSocket is wrapped by the error DialDaemon returns for a path
// that is not the caller's own socket, and for a connection whose other end
// is not the caller's own process.
var ErrForeignSocket = fmt.Errorf("not this user's daemon socket")

// DialDaemon connects to a daemon's unix socket after checking who owns it.
func DialDaemon(path string) (net.Conn, error) {
	return DialDaemonTimeout(path, 0)
}

// DialDaemonTimeout is DialDaemon with a connect timeout (0 means none).
func DialDaemonTimeout(path string, timeout time.Duration) (net.Conn, error) {
	return dialer{uid: EUID(), peerUID: peerUID}.dial(path, timeout)
}

// EUID is the effective user ID of this process as the uint32 that stat and
// the kernel's peer credentials report. A user ID outside that range does not
// exist on the systems this program runs on; if os.Geteuid ever returned one,
// the answer is math.MaxUint32, the "no user" value that owns no file and no
// process, so an ownership check made with it refuses.
func EUID() uint32 {
	id := os.Geteuid()
	if id < 0 || id > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(id)
}

// dialer holds what a dial is checked against: the account every name and
// every peer has to belong to, and the question put to the kernel about a
// connected socket's other end.
type dialer struct {
	uid     uint32
	peerUID func(*net.UnixConn) (uint32, error)
}

func (d dialer) dial(path string, timeout time.Duration) (net.Conn, error) {
	if err := checkSocketOwner(path, d.uid); err != nil {
		return nil, err
	}
	conn, err := net.DialTimeout("unix", path, timeout) // 0 means no timeout
	if err != nil {
		return nil, err
	}
	if err := d.checkPeer(path, conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// checkPeer refuses a connection whose other end is held by another account.
// A peer whose account cannot be read is refused as well: without the answer
// there is nothing that says the listener is the caller's own.
func (d dialer) checkPeer(path string, conn net.Conn) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("%s: %w (not a unix socket connection)", path, ErrForeignSocket)
	}
	uid, err := d.peerUID(uc)
	if err != nil {
		// Only ErrForeignSocket is wrapped: it is the verdict a caller
		// matches on, and the failed lookup is text for the reader.
		return fmt.Errorf("%s: %w (the listener's account could not be read: %s)", path, ErrForeignSocket, err.Error())
	}
	if uid != d.uid {
		return fmt.Errorf("%s: %w (the listener runs as uid %d, you are uid %d)", path, ErrForeignSocket, uid, d.uid)
	}
	return nil
}

// checkSocketOwner accepts a socket owned by the caller, or a symlink owned
// by the caller that leads to one (the daemon publishes its socket in /tmp
// as a symlink into its own directory). A path that does not exist is left
// for the dial to report: whoever creates the name after this check is met
// by the peer check that follows the connect.
func checkSocketOwner(path string, me uint32) error {
	li, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if uid, ok := ownerOf(li); !ok || uid != me {
		return fmt.Errorf("%s: %w (owned by uid %d, you are uid %d)", path, ErrForeignSocket, uid, me)
	}
	fi := li
	if li.Mode()&os.ModeSymlink != 0 {
		if fi, err = os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				return nil // dangling: the dial reports it
			}
			return err
		}
		if uid, ok := ownerOf(fi); !ok || uid != me {
			return fmt.Errorf("%s: %w (it leads to a socket owned by uid %d, you are uid %d)", path, ErrForeignSocket, uid, me)
		}
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s: %w (not a socket)", path, ErrForeignSocket)
	}
	return nil
}

func ownerOf(fi os.FileInfo) (uint32, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

// OwnedByCaller reports whether the name at path (not what a symlink leads
// to) belongs to the calling account. For code that lists or cleans up the
// sockets in /tmp, where other accounts' sockets sit beside one's own.
func OwnedByCaller(path string) bool {
	li, err := os.Lstat(path)
	if err != nil {
		return false
	}
	uid, ok := ownerOf(li)
	return ok && uid == EUID()
}
