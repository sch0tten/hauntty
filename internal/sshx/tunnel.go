package sshx

import (
	"os"
	"sort"
	"strings"
	"syscall"

	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// forwarders returns the ssh forwarder processes holding
// /tmp/hauntty-<sid>.sock. The command must be "ssh" and one of its own
// arguments must carry the socket path: a shell whose command line merely
// mentions the path (the caller's own `bash -c`, a pgrep) is not a
// forwarder, and signalling it would end the caller. The calling process is
// never returned, and neither is a process of another account:
// osguard.Processes lists only the caller's (by real user ID), so another
// local user's process named ssh with this path in its arguments is neither
// pruned as a duplicate nor kept in place of this account's forwarder.
//
// The processes come from osguard.Processes and are signalled through
// osguard.Signal, never directly: what this function matches is ended, so a
// wrong match must not be able to reach further than the guard allows.
func forwarders(sid string) []osguard.Process {
	sock := protocol.SocketPath(sid)
	self := os.Getpid()
	var out []osguard.Process
	for _, p := range osguard.Processes("ssh") {
		if p.PID != self && tunnelMatches(p.Comm, p.Args, sock) {
			out = append(out, p)
		}
	}
	return out
}

// tunnelPIDs is the pids of forwarders(sid).
func tunnelPIDs(sid string) []int {
	var pids []int
	for _, p := range forwarders(sid) {
		pids = append(pids, p.PID)
	}
	return pids
}

// tunnelMatches is the pure decision: an ssh process with the socket path as
// (part of) one of its own arguments. An empty path matches nothing: it is
// part of every argument of every ssh process on the machine.
func tunnelMatches(comm string, args []string, sock string) bool {
	if comm != "ssh" || sock == "" {
		return false
	}
	for _, a := range args {
		if strings.Contains(a, sock) {
			return true
		}
	}
	return false
}

// interrupt ends one forwarder with SIGINT: ssh exits cleanly and the remote
// lease holder sees the link close. A forwarder that is already gone, or one
// the guard refuses, is not this function's to report: the caller's next
// look at the socket shows what is left.
func interrupt(p osguard.Process) {
	_ = osguard.Signal(p.PID, syscall.SIGINT)
}

// KillTunnel ends every ssh forwarder holding the given SID's socket.
func KillTunnel(sid string) {
	for _, p := range forwarders(sid) {
		interrupt(p)
	}
}

// PruneDuplicateTunnels keeps the newest forwarder for a SID and ends the
// rest. Running connect again binds a fresh forwarder at the same path
// (StreamLocalBindUnlink) and the previous one lingers, connected to
// nothing. Returns how many were ended.
func PruneDuplicateTunnels(sid string) int {
	fwd := forwarders(sid)
	if len(fwd) < 2 {
		return 0
	}
	sort.Slice(fwd, func(i, j int) bool { return fwd[i].Start < fwd[j].Start })
	for _, p := range fwd[:len(fwd)-1] {
		interrupt(p)
	}
	return len(fwd) - 1
}
