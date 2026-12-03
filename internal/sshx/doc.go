// Package sshx puts a hauntty daemon on a remote host and connects to it:
// it copies the binary, starts or finds the daemon, forwards the daemon's
// socket to the local machine, and finds and ends the forwarders it left.
//
// It does not speak SSH. It executes the system ssh and scp, so the
// operator's configuration (aliases, keys, jump hosts, agents) applies
// unchanged, which is also why the package is not called ssh: every
// importer of a package of that name has to alias it apart from
// golang.org/x/crypto/ssh, and the name would promise a protocol
// implementation.
//
// What this package must never do:
//
//   - import the daemon package. The session-name rule is repeated in
//     target.go for that reason, and a test in package cli keeps the two
//     rules in step;
//   - restart a running daemon on its own. A deployed binary does not
//     replace the code a daemon is executing, and a restart ends every
//     session on that host, so it happens only when the caller asks
//     (connect --upgrade, upgrade --yes);
//   - write the remote binary in place. It is copied beside the destination
//     and renamed over it: a rename is legal over a running executable, a
//     truncating open is ETXTBSY.
//
// Invariants:
//
//   - Every value that reaches ssh, scp or a remote shell is checked first
//     (CheckTarget, the session-name rule, the SID shape), and the
//     destination follows "--". Some of those values are reported by a
//     remote daemon, and none of them may become an option or a second
//     command.
//   - Every remote invocation of the binary goes through guardedSh, which
//     runs it only if it is a regular file owned by the connecting account.
//     The binary lives in /tmp, where another local user could have created
//     the name first.
//   - Forwarders are found by walking the process table for processes
//     whose command is ssh and whose own arguments carry the socket path,
//     never by matching command lines: pgrep -f also matches the shell
//     that called it. The table and the signal both come from
//     internal/osguard, so that a wrong match cannot reach, from a test, a
//     process the test run did not start.
//   - A forwarder's remote command is `hauntty lease <sid>`, so the lease on
//     the daemon lives exactly as long as the ssh link (ADR-0004).
package sshx
