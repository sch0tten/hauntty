// Package daemon is everything that runs on the remote host: the sessions
// (a PTY and a bash each), the monitor of every running command, the
// leases that tie sessions to a client, the census of what the host runs,
// and the reach into libvirt guests through their qemu-guest-agent.
//
// A Daemon listens on a unix socket and routes each request (package
// protocol) to a Controller, which owns the sessions. docs/architecture.md
// describes how a command runs and how it is watched; the decisions behind
// the census and the guest transport are ADR-0002 and ADR-0003.
//
// What this package must never do:
//
//   - install or leave anything on the host outside its base directory and
//     the socket link. A census detects a runtime by artifact (a socket, a
//     binary on PATH) and never by invoking a CLI that might install itself;
//   - write into a guest on its own account. A census reads; the writes
//     are the ones a caller asks for by name (guest push, guest deploy, a
//     census run with --deploy), and a deploy is idempotent, sha256-guarded
//     and never to a system path by default;
//   - execute a binary found in a guest unless its digest is vouched for or
//     it is a root-owned file on a root-only path (guest_trust.go).
//     Everything over the agent runs as root, and /tmp in a guest is
//     writable by any guest user;
//   - report an empty list for something it could not read. Every probe
//     records its source and status, and Visibility.Complete is false when
//     any of them was denied or failed.
//
// Invariants:
//
//   - A command is done when its rc file exists. The shell wrapper writes
//     the working directory first and renames the exit code into place, so
//     a reader that sees rc has both. Nothing is inferred from terminal
//     output.
//   - A shell is dead when its process has exited, observed by the
//     goroutine that waits on it (Session.exited), never from a sample of
//     /proc: a misread sample would restart a healthy shell.
//   - What a session is doing is read from the terminal's foreground
//     process group, not from the shell's children, so background jobs and
//     leftovers are never mistaken for the command.
//   - Commands on one session run in order, and a busy session refuses a
//     new command unless the caller asked to queue.
//   - External commands run only through commandContext, which bounds the
//     wait for their output; a descendant of sudo or su holding the pipe
//     would otherwise block a census forever (subproc.go). The one process
//     started without it is a session's shell, which has no deadline.
//   - A signal to a process group, and every removal or renaming of a file,
//     goes through internal/osguard. It never signals group 0 or 1 or the
//     daemon's own group, and in a test binary it refuses whatever the test
//     run did not create.
//   - Nothing in this package ends the process. A daemon stops by Start
//     returning, whichever of a signal, a kill of the primary or the reaper
//     asked for it.
//   - Every guest-agent RPC carries a bounded deadline, never libvirt's
//     blocking timeout, and a file is written to a guest in chunks of
//     protocol.GuestFileChunk.
//   - Recorded output that must be masked is masked before `done` is sent
//     and is not served until the masks are written (redact.go).
//   - A daemon with no client lease and no request for its grace period
//     ends its sessions and exits, except while a command still runs
//     (lease.go, ADR-0004).
//   - The daemon reads a host with no request in flight in one place only,
//     and only when it was started with ResidentInventory: the resident
//     inventory (resident.go) reads domain definitions from libvirt on an
//     interval. It has no agent call to make (residentLibvirt), a pass is
//     not client activity, and a census takes a held value only while the
//     domain's live id and state are the ones it was read under.
package daemon
