package daemon

import (
	"net"
	"os"

	"github.com/sch0tten/hauntty/internal/osguard"
)

// The two file-system steps between binding the daemon's socket and serving
// on it. Anyone who can connect to the socket runs commands as the daemon's
// account, so a socket that could not be restricted to its owner is not
// served on; and the well-known link is the only name a client knows the
// socket by, so a daemon that could not publish it does not announce itself
// as running. They are variables so that a test can make each one fail.
var (
	restrictSocket = func(path string) error { return os.Chmod(path, 0o600) }
	publishSocket  = os.Symlink
)

// abortStart undoes what Start had set up when one of those steps failed:
// nothing listens, no socket file is left, and the session's shell is ended.
// It returns err.
func (d *Daemon) abortStart(ln net.Listener, sess *Session, sockPath string, err error) error {
	ln.Close()
	d.listener = nil
	osguard.Remove(sockPath)
	return endSession(sess, err)
}
