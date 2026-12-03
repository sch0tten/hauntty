package protocol

// A daemon listens on its own socket, <base dir>/<sid>/hauntty.sock, inside a
// state directory only its account can enter (DaemonSocketPath). It also
// publishes a symlink to that socket under a well-known name in a shared
// directory, <dir>/hauntty-<sid>.sock (SocketPath), which is how a client
// on the same machine, and a `hauntty` run on the host itself (list, kill,
// the lease holder of an older build), finds it. On the operator's machine
// the client's ssh forwarder listens under that same well-known name. The
// forward's far end is the daemon's own socket, never the shared name: sshd
// connects to whatever answers at a path, with no owner check, and a shared
// directory is one that every local account can write.
//
// This file is the only place that builds a well-known name (a test reads
// the source to keep it so).

// DefaultSocketDir is where those names live in production. It is shared and
// sticky, which is why every dial goes through DialDaemon's owner check.
const DefaultSocketDir = "/tmp"

// SocketDir is the directory this process publishes and looks for daemon
// sockets in. Nothing outside a test assigns it: a test suite points it at a
// private directory so that it can never list, dial or remove the sockets of
// sessions that are live on the machine it runs on.
var SocketDir = DefaultSocketDir

const (
	socketPrefix = "hauntty-"
	socketSuffix = ".sock"
)

// SocketPath is the well-known name of the primary socket of sid on this
// machine. The path is assembled, never cleaned: a caller may hand it a ref
// that is not a SID, to find that nothing exists under that name.
func SocketPath(sid string) string {
	return SocketDir + "/" + socketPrefix + sid + socketSuffix
}

// DaemonSocketName is the file name of a daemon's own socket in its primary
// session's directory.
const DaemonSocketName = "hauntty.sock"

// DaemonSocketPath is the socket a daemon whose base directory is base
// listens on for its primary session sid. Every release has listened there,
// so a client can forward to it whatever the daemon's version.
func DaemonSocketPath(base, sid string) string {
	return base + "/" + sid + "/" + DaemonSocketName
}

// SocketGlob matches every well-known socket name on this machine.
func SocketGlob() string {
	return SocketDir + "/" + socketPrefix + "*" + socketSuffix
}
