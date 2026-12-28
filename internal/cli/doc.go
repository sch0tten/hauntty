// Package cli is the hauntty command line: the client verbs (connect, exec,
// read, wait, inventory, guest, upgrade and the rest), the resolution of a
// session ref to a daemon, the fan-out over several hosts and guests, the
// censuses the client takes, saves and loads, and the agent contract that
// ships inside the binary (guide_brief.md, guide_contract.md). What is read
// from a census (its views, the diff, the answers, the contract registry)
// is package census: a verb hands it a census and its options and prints
// what it returns.
//
// The same binary is the daemon. `hauntty daemon` hands over to package
// daemon at once, and a few verbs exist to be run on the far side by a
// client: lease, inventory --self, kernel --self, bmc --self. One verb is run by an
// agent harness and answers it alone: `hauntty hook claude` (hook.go) reads
// a hook event on stdin and writes one JSON answer, and fails open.
//
// What this package must never do:
//
//   - dial a daemon socket other than through protocol.DialDaemon, or build
//     a socket path other than through protocol.SocketPath and SocketGlob;
//   - let what a daemon reports decide where a command goes. A daemon
//     reports its own host name and its sessions' names and IDs, and a
//     daemon on a host the operator does not control reports what it likes.
//     A ref resolves only to a session of the daemon behind a socket the
//     ref is bound to in the client's own record (targets.go, bindings.go):
//     the socket's own ID, a name or ID the operator created or adopted
//     through that socket, or the ssh target typed at connect. The daemons
//     are still asked every time, to see whether the bound session is
//     there, never to learn whose a ref is;
//   - trust what a daemon reports. A daemon's answer is input: a value that
//     becomes a path, a shell word, an ssh argument or a line the operator
//     evaluates is validated where it is used;
//   - change the machine it runs on as a side effect of an unrelated
//     command (shell completions are installed by `completion install`
//     only);
//   - bind a flag to a package variable. A verb's flags are fields of an
//     options value of its own, bound in its constructor (newExecCmd,
//     newInventoryCmd, …), and a group of flags several verbs take is one
//     type bound by one method (guestScopeFlags, fanTargetFlags,
//     connectFlags). Code that reads a flag is handed the value
//     (TestNoFlagInAPackageVariable).
//
// Invariants:
//
//   - Output that is parsed is a contract. --json goes through one printer
//     (jsonout.go); the flat and by-fact census formats are generated from
//     one registry (package census), from which the contract document and
//     the JSON Schemas under docs/ are generated too, and a test fails when
//     any of them is stale.
//   - guide_contract.md and guide_brief.md describe the build they are
//     embedded in: a change to agent-visible behaviour changes them in the
//     same commit.
//   - A fan-out target is retried in one place (retry.go) and only for a
//     transient transport failure. A request that is not idempotent is
//     retried only when it provably was not delivered: a daemon starts a
//     command before it acknowledges it.
//   - A client never asks an older daemon for something only a newer one
//     does safely: it checks the daemon's version first and reports a blind
//     spot or stages its own build instead (guesttrust.go, guestscope.go,
//     staged.go).
package cli
