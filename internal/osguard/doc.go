// Package osguard holds the calls by which hauntty can affect something it
// did not create: sending a signal to a process it has no handle to, listing
// the machine's processes to choose one, and removing or renaming a file.
//
// The rest of the module makes those calls only through this package (a test
// reads the source to keep it so). That gives them two properties no caller
// has to remember:
//
//   - Rules that hold always. A signal never goes to pid 0 or 1, to "every
//     process" (kill -1), to the calling process or to its own process
//     group. A wrong number computed from a misread /proc line stops here.
//     Processes and GroupMembers list only processes of the calling
//     account.
//   - Confinement in a test binary. internal/testenv calls Confine before
//     the first test of every package. From then on Processes and
//     GroupMembers list only processes the test run started, Signal and
//     SignalGroup refuse any other, and Remove, RemoveAll and Rename refuse
//     a path outside the run's private directory. A refusal is recorded,
//     and testenv fails the run for it.
//
// The second property is what keeps a wrong change from reaching past the
// test that would have caught it. The code that finds ssh forwarders scans
// the process table and signals what matches; with a broken match it would
// match every ssh process of the account, on a machine where real forwarders
// and real sessions run. Confined, it cannot see or signal them.
//
// What a test run "started" is decided from the kernel's process table, not
// from what the code under test claims: the test binary's descendants, the
// detached processes a test registered with Adopt (a stand-in forwarder
// that left its parent, as `ssh -f` does), and every member of a session
// whose leader is alive and one of those. The last rule keeps an orphan
// recognisable: a process whose parent exited (a command's child that
// outlived its subshell) is reparented to init but stays in its session,
// and every member of a session descends by fork from its leader. A
// session whose leader has exited proves nothing. In a process group, a
// member that has already exited (a zombie) needs no proof: no signal
// reaches it.
//
// This package imports nothing of the module, so that internal/testenv, and
// through it every package's tests, can import it.
package osguard
