# Components

This is the component reference for people who change hauntty's code: which
file holds what, which function is the single entry point, which test pins
which rule, and what has to change together.
[architecture.md](architecture.md) is the overview and should be read first.
The file, function and constant names here were checked against the code by
hand; no test holds them. A change that renames one updates this file in the
same commit.

All paths are under `internal/` unless they start with `docs/`, `e2e/` or
`main.go`. The sections follow a request from the client to the host and
into a guest.

The constants by which the code compares a daemon's version are named
below; their values, and what each changes, are in
[protocol.md, compatibility](protocol.md#compatibility-with-an-older-daemon).

Contents:
[Client verbs](#client-verbs) ·
[Session resolution](#session-resolution) ·
[Bootstrap and tunnel](#bootstrap-and-tunnel) ·
[Process and file guard](#process-and-file-guard) ·
[Wire protocol](#wire-protocol) ·
[Daemon and controller](#daemon-and-controller) ·
[Session and wrapper](#session-and-wrapper) ·
[Process monitor](#process-monitor) ·
[Leases](#leases) ·
[Output masking](#output-masking) ·
[File transfer](#file-transfer) ·
[Census collectors](#census-collectors) ·
[Nested census and guest tiers](#nested-census-and-guest-tiers) ·
[Guest-agent transport](#guest-agent-transport) ·
[Guest scope and fan-out](#guest-scope-and-fan-out) ·
[Staged binaries](#staged-binaries) ·
[Kernel query](#kernel-query) ·
[BMC inventory](#bmc-inventory) ·
[`wait --until`](#wait---until) ·
[Client-side shaping and views](#client-side-shaping-and-views) ·
[Transport retry](#transport-retry) ·
[Answers and the front door](#answers-and-the-front-door) ·
[The census data contract](#the-census-data-contract) ·
[Names, versions and upgrade](#names-versions-and-upgrade) ·
[The embedded guides](#the-embedded-guides)

## Client verbs

Every verb is one file in `cli/` that registers a cobra command in its
`init`. `hauntty <verb> --help` is the reference for flags; the rules an
agent must follow are in the embedded guides. Every verb binds its flags
to an options value of its own in the command's constructor
(`newInventoryCmd(o *inventoryOptions)`, `newExecCmd`, `newWaitCmd`, …) and
passes it, or the field it needs, to the code that reads them; no flag is
bound to a package variable. `defaultInventoryOptions` and
`defaultExecOptions` are a call with no flag set: the front door and `logs`
start from the first, `run` from the second, binding the flags it shares
with `exec` to it (`frontOptions.exec`).

A flag group that several verbs take is one small type, bound by one
method and held by each verb's options: `guestScopeFlags` (`--vm-match`,
`--guest-parallel`; `guestscope.go`), `fanTargetFlags` (`--on`, `--on-ask`,
`--from`, `--max-age`, `--guests-only`, `--dry-run`; `fantargets.go`) and
`connectFlags` (`--connect`, `--name`, `--once`; `connectfirst.go`), whose
`bind` also wraps the command so that `--once` closes what the call opened.
The front-door verbs (`ask`, `run`, `gc`, `baseline`, `changed`) share
`frontOptions` (`front.go`); `fill` takes the front door with a zero value.
`endOutput` reads `--no-hints`, and `--once` beside `--connect`, from the
command that ran.

| Verb | File | What it sends |
|---|---|---|
| `connect` | `cli/connect.go` | runs `sshx.BootstrapWith`, then one `list` to prove the forward. Its stdout is `connectLines`, or `agentSessionLine` in the agent profile; `cli/connect_recipe_test.go` runs the agent guide's `eval` recipe on both in bash and zsh |
| `exec` | `cli/exec.go`, `cli/each.go` for `--each` | `exec`, then `read` for the inlined output |
| `read`, `peek`, `poll`, `attach` | `cli/read.go`, `cli/readfollow.go`, `cli/peek.go`, `cli/poll.go`, `cli/attach.go` | `read`, `peek`, `poll`, `watch` |
| `wait` | `cli/wait.go`, `cli/until.go` for `--until` | `wait`; `--until` is one `exec` |
| `spawn`, `kill`, `list` | `cli/spawn.go`, `cli/kill.go`, `cli/list.go` | `spawn`, `kill`, `list` |
| `health`, `capabilities` | `cli/health.go`, `cli/capabilities.go` | `health`, `capabilities` |
| `push`, `pull` | `cli/transfer.go` | `push`, `pull` |
| `inventory` | `cli/inventory.go` and the `cli/inv*.go` files; the views in `census/` | `inventory`, or a staged `exec` |
| `kernel` | `cli/kernel.go` | a staged `exec` per host, `guest-exec` per guest |
| `bmc` | `cli/bmc.go`; the reading in `redfish/` | nothing, or with `-s` a staged `exec` carrying the BMC account as its stdin |
| `guest ls`, `exec`, `deploy`, `push`, `pull` | `cli/guest.go` | `guest-list`, `guest-exec`, `guest-deploy`, `guest-push`, `guest-pull` |
| `logs` | `cli/logs.go` | a census, then `exec` or `guest-exec` |
| `upgrade` | `cli/upgrade.go`, `cli/upgrade_sessions.go` | `list`, `kill`, then a bootstrap and `spawn` |
| `clean`, `uninstall` | `cli/clean.go`, `cli/uninstall.go` | `list`; `ssh` |
| `corpus` | `cli/corpus.go` | nothing: it reads `corpus.jsonl` on the machine it runs on, a line at a time; a line over 1 MiB or one that is not JSON is skipped and counted on stderr (`scanCorpus`) |
| `guide` | `cli/guide.go`, `cli/guide_local.go` | nothing |
| `completion install` | `cli/setup.go` | nothing; the only command that writes a completion script |
| `daemon`, `lease` | `cli/daemon.go`, `cli/lease.go` | run on the remote host; `lease` sends `lease` |

Aliases: `inventory` is also `inv` and `footprint`; `capabilities` is
`caps`; `guest` is `g`; `guide` is `agent-guide` and `contract`.

## Session resolution

`cli/conn.go`, `cli/bindings.go`, `cli/targets.go`. `dialRef` tries a ref
shaped like a session ID as a socket name first (`protocol.SocketPath`).
Otherwise it loads the client's record, `listAllDaemons` asks every local
socket for its `list`, and `clientState.match` applies the order in
[architecture.md](architecture.md#addressing-a-session). More than one
match is `ambiguous_ref`.

- A ref resolves only where this client bound it. `cli/targets.go` keeps
  `~/.hauntty/targets.json` (format 2): per forwarded socket, keyed by its
  session ID, the SSH target typed for it and the names and spawned session
  IDs created or adopted through it. The host and user a daemon reports are
  not recorded (an earlier build's are ignored): a host ref is the typed
  target or its host part. `cli/bindings.go` holds the rules (`bindDaemon`,
  `bindSID`, `bindName`, `hostRefOf`). A daemon's `list` only confirms
  that a bound session is still there; a session another daemon reports
  under the same name, ID or host is never selected.
- An unbound ref that some daemon reports is `unbound_ref`; a record that
  fails its acceptance check (`checkOwnStateFile`: a regular file of the
  calling account, not writable by group or others, at most 1 MiB) is
  `client_state_rejected`, and only a socket's own session ID resolves
  then. Writers take a lock and replace the file by rename.
- The session-ID tier is open only to a ref shaped like a session ID
  (`looksLikeSIDRef`). A host matches the primary session of the socket
  bound to it only.
- `resolution.Via` records how the ref matched: `sid`, `name`, `host`, or
  `unknown` when the daemon's `list` did not confirm it. It starts as
  `unknown`. Staged runs require `sid` or `name` (`namedSession`).
- `kill` never defaults to `$HAUNTTY_SID`. It lists the daemon's sessions
  first and refuses to kill a primary while others live unless `--daemon` is
  given (`cli/kill.go`). The daemon holds the same rule: its `kill` handler
  refuses (`primary_has_sessions`) unless the request sets `stop_daemon`.

## Bootstrap and tunnel

In `sshx/`: `bootstrap.go` (the steps of a bootstrap), `platform.go` (the
host's platform and the cross binary for it), `deploy.go` (the version check
and the copy), `remote.go` (finding, starting, probing and stopping a remote
daemon), `forward.go` (the forwarder and the proof that it works), `run.go`
(running `ssh`), `target.go`, `guard.go`, `tunnel.go`. The process table
`tunnel.go` reads is `osguard.Processes` (`osguard/processes_procfs.go`,
`osguard/processes_darwin.go`).

- `BootstrapWith` is the entry point. With `NoDeploy` (`connect
  --no-deploy`, or `HAUNTTY_NO_DEPLOY=1`) it looks for a running daemon
  before any probe or copy and leaves that host's binary alone.
- The host's `uname -sm` answer is held to a platform name (`checkPlatform`
  in `target.go`) before it becomes the name of a local file to copy.
- The binary is copied into a `mktemp -d /tmp/hauntty-stage.XXXXXX`
  directory (`validStageDir` in `deploy.go` checks the answer) and renamed
  over `/tmp/hauntty` with `mv -f`.
- Every remote invocation goes through `guardedSh`, which runs the binary
  only if it exists and is a regular file of the connecting account that
  group and others cannot write, in a directory owned by root or the
  account that is sticky or not writable by others; an absent binary
  returns 127 ([security model](security-model.md#other-local-users-and-tmp)).
- The daemon's start output goes to `~/.hauntty/boot.out`, which the start
  polls for the `HAUNTTY_SID=` line for up to 30 s. An earlier daemon's
  output is removed before the new daemon is started, so the line read is
  the new daemon's.
- `Forward` first asks the host where the daemon's own socket is
  (`privateSocket`: the socket and `~/.hauntty` and `~/.hauntty/<sid>` must
  be the account's and not writable by group or others), checks the answer
  (`checkPrivateSocketPath`), and refuses a session ID without one.
- The forwarder is `ssh` with `ExitOnForwardFailure=yes`,
  `ServerAliveInterval=60` and `ServerAliveCountMax=3`, from the local
  `/tmp/hauntty-<sid>.sock` to that socket. Its remote command
  (`leaseScript`) is `hauntty lease <sid>`, with a heartbeat loop only for a
  remote binary whose `lease --help` lacks the verb's usage line; a holder
  that exits ends the forward.
- `tunnel.go` finds forwarders among the processes `osguard.Processes`
  lists (`/proc` on Linux, `sysctl` on macOS): command name `ssh`, and one
  of its own arguments carries the socket path (`tunnelMatches`). It never
  matches whole command lines, and it signals only through
  `osguard.Signal`. `PruneDuplicateTunnels` keeps the newest forwarder per
  session ID.
- After a failed forward, `describeRemoteSockets` (`forward.go`) repeats only
  values with the exact shape of a session ID or a socket name from the
  host's answer, and counts the rest.
- `ProbeRemote` and `StopRemoteDaemon` let `upgrade` work on a host that has
  no local forward.
- `sshx` must not import `daemon`, so the session-name rule is repeated in
  `target.go`. `cli/names_rule_test.go` keeps the two copies in step.

The bootstrap steps are a struct of functions (`bootstrapSteps`), so a test
replaces one step. `sshx/stubssh_test.go` goes further and installs the test binary
as `ssh` and `scp` first on `PATH`, so the real code paths run against a
stand-in.

The `TestMain` of each of the four code packages calls `testenv.Main`
(`internal/testenv`), which gives the test binary a private socket directory
and `$HOME` and removes them afterwards, and confines the binary through
`osguard.Confine` (see [Process and file guard](#process-and-file-guard)). A
test therefore never lists, dials, signals or removes what belongs to
sessions that are live on the machine it runs on.

## Process and file guard

`osguard/osguard.go`, with the process table in `processes_procfs.go`
(Linux) and `processes_darwin.go` (macOS).

`internal/osguard` is the only place the module signals a process it holds
no handle for (`Signal`, `SignalGroup`), lists processes to choose one to act
on (`Processes`, and `GroupMembers` for the members of one process group),
or removes or renames a file (`Remove`, `RemoveAll`, `Rename`).
`cli/invariants_test.go` reads the source of the five code packages to keep
it so.

- Always: a signal never goes to pid 0 or 1, to every process, to the
  calling process or to its own process group.
- In a test binary: `testenv.Main` calls `Confine` before the first test.
  From then on `Processes` and `GroupMembers` list only processes the test
  run started (the binary's descendants, detached ones a test registered
  with `Adopt`, and the members of a session whose live leader is one of
  those: an orphan stays in its session, and every member of a session
  descends by fork from its leader), `Signal` and `SignalGroup` refuse any other, and the file
  calls refuse a path outside the run's private directory. In a group, a
  member that has already exited (a zombie) needs no proof. A refusal is
  recorded, and the run fails for it. The session is read from `/proc` on
  Linux and asked with `getsid` on macOS, which does not answer it for a
  zombie.
- It imports nothing of the module, so that `internal/testenv` can import
  it.

## Wire protocol

The wire types are in one file per subject: `protocol/messages.go` (the
request, the response, the ops and the size limits), `census.go`,
`guest.go`, `health.go`, `kernel.go`. Beside them `protocol/codec.go`
(framing), `protocol/readcap.go`, `protocol/dial.go` with
`dial_peer_linux.go`, `dial_peer_darwin.go` and `dial_peer_other.go`,
`protocol/socket.go`, and `protocol/fileerr.go` (which errno a failed pull
met: `ErrFileAbsent`, `ErrFileDenied`, and the fixed messages they are read
from, `AgentOpenErrno` and `HostPullErrno`). The operations, fields and compatibility rules are
documented in [protocol.md](protocol.md); keep that file in step with the
type files.

The census vocabulary both sides apply is here too, so that package
`census` can read a census without linking the collectors:
`protocol/values.go` names the values a census field takes (the guest
tiers `TierGuestBinary`, `TierShellProbe`, `TierAgentInfo`; the trust kinds
of a guest binary; the `Telemetry*` reasons a card has no readings; the
parts a census can be narrowed to, `CensusAreas`) and the name rules a
census request is checked by on both sides (`CleanUnitNames`,
`CleanPackageNames`). `protocol/derive.go` holds what is derived from a
census rather than read on a machine: `BuildVisibility`, `UnitCounts` and
`MergeFanout`. The health thresholds are not part of it: they stay in
`daemon/inv_health.go`, beside the comparisons that use them, and travel in
the census as `health_thresholds`. `protocol/shellquote.go` holds
`ShellQuote`, the one rule by which a value becomes a word for a POSIX
shell; `cli`, `daemon` and `census` each name it `shellQuote`.

The size limits (`MaxFrameBytes` in `codec.go`, `MaxReadBytes` in
`readcap.go`; `MaxTransferBytes`, `GuestFileChunk`, `MaxGuestReply`,
`MaxGuestExecUnpacked` and `MaxTimeoutS` in `messages.go`), their values and what each bounds are in
[protocol.md, size limits](protocol.md#size-limits-and-framing).

- A new request or response field is optional (`omitempty`). A daemon that
  predates it ignores it, so a client never relies on a newer field having
  been honoured: it reads the daemon's version, or the echo in the answer.
- `sid` on a session-directed op is a session ID or a session name; empty
  means the primary. On a guest op it only selects the daemon.
- `guest-list`, `guest-exec` and `guest-deploy` answer with their own op
  name. `guest-push` and `guest-pull` answer `ok`.
- `DialDaemon` is the only way to open a daemon socket. Before it connects
  it refuses a name, or the socket a name leads to, that the calling account
  does not own; after it connects, and before a byte is written, it asks
  the kernel for the listener's account (`peerUID`: `SO_PEERCRED` on Linux,
  `LOCAL_PEERCRED` on macOS; on any other platform every dial is refused)
  and closes the connection unless it is the caller's. `socket.go` is the
  only place that builds a socket path, and a test reads the source to keep
  it so. `SocketDir` is a variable only so that tests use a private
  directory.

## Daemon and controller

`daemon/daemon.go` starts the daemon and holds the request handlers;
`daemon/serve.go` accepts connections (`handleConn`), reads each
connection's frames on a reader of its own (`readRequests`) and dispatches
them through a table of ops (`route`: whether an op names a session, whether
it counts as activity). `daemon/controller.go` owns the sessions;
`daemon/monitor.go` runs one monitor goroutine per running command.
`daemon/wait.go` serves `wait`, `daemon/regular.go` opens a path only if it
is a regular file, and `daemon/recover.go` turns a panic while serving one
connection into a logged, closed connection.

- Nothing in package `daemon` exits the process. The daemon ends itself
  through `exitFn`, which is `Shutdown` and makes `Start` return; a test
  replaces it to see that it was called.
- `Controller.PrimarySID` is the first session; an empty `sid` resolves to
  it. `MaxSessions` is 16 (`AddSessionLimited`).
- `handleKill` refuses to end the primary while other sessions are alive
  unless the request sets `stop_daemon` (`primaryGuardError`, error code
  `primary_has_sessions`). `handleExec` admits a command through
  `Session.Admit`, which takes the busy check, the sequence number and the
  command's entry in the session's table under one lock. A number is
  assigned only there (`claimSeqLocked`): a named number that is not above
  every number the session has used is refused (`seq_used`), and one more
  than `maxSeqSkip` (1,000,000) above it is refused as `usage`.
  `requestTimeout` refuses a `timeout_s` outside 0 to
  `protocol.MaxTimeoutS`.
- `ExecCommandRedacted` starts `monitorCommand`, which runs `fastPhase` and
  then `slowPhase`. The cadences are the constants at the top of
  `monitor.go`: `fastPhaseTick` 50 ms for `fastPhaseTimeout` 1 s, then
  `slowPhaseRCTick` 100 ms for the exit-code file and
  `slowPhaseSampleInterval` 1 s for `/proc`; `statusInterval` 3 s;
  `DefaultHardDeadline` 10 minutes.
- Every command that ends gets one line in `session.log`
  (`appendSessionLog`, `daemon/log.go`) and one in `corpus.jsonl`
  (`appendCorpusEntry`, `daemon/corpus.go`), written by
  `Controller.record`. A command that ends without an exit code of its own
  is closed by `closeUnfinished`: its record gets `rc` -1 (`closeRecord`),
  and both lines say how it ended (`ended`: `timed_out`, `withdrawn`,
  `shell_exited`, `not_started`, `session_ended`).
- `neverStarted` recognises a command line the shell did not run: the shell
  is at its own prompt on two samples and the record directory does not
  exist. The command is reported as not run and the wrapper is sourced
  again. No record is read whole to find this out.
- Writes to a client from a monitor go through `commandHandle.send`, and
  `protocol.Encoder.Encode` writes each frame whole under a mutex.
- `SendInput` writes to the session's PTY (`input` op).
- Observation ops (`list`, `health`, `capabilities`, `lease`, `guest-list`,
  `guest-pull`, and `inventory` unless it deploys into guests) do not count
  as client activity for the orphan reaper; everything else, `guest-exec`,
  `guest-deploy` and `guest-push` included, calls `touch` (the route's
  `observe` and `activityIf`). A request refused before admission does not:
  an unknown op, one that fails its route's `check` (`timeout_s` of `exec`
  and `wait`, a census's options), or one whose `sid` names no session
  (`admit` resolves the session before it touches).
- `waitFile` (`wait --file`, `--match`) looks at the file every 500 ms
  (`waitFileTick`) and opens it only if it is a regular file. A `wait` ends
  as soon as its client has closed the connection (`peer.ctx`).
- `pull` reads only regular files (`openRegular`, decided on the opened
  descriptor). `pull --sudo` answers within `sudoPullTimeout` plus
  `sudoPullGrace` even when `sudo`, which runs as root, cannot be stopped.

## Session and wrapper

`daemon/session.go` (the session and its command table), `daemon/shell.go`
(the PTY, the shell, the ring buffer, restart and recovery),
`daemon/wrapper.go` (the shell function every command runs through, and
the prompt hook that closes the record of a line the shell abandoned),
`daemon/stop.go` (how a deadline ends a command line), `daemon/record.go` (a command's record on disk), `daemon/modes.go`,
`daemon/readcap.go`, `daemon/peek.go` (what `peek` shows).

- `startShell` starts `/bin/bash --norc --noprofile` on a PTY of 50 rows by
  200 columns and returns a channel that closes when the shell process has
  exited. `Session.exited` is the only evidence of shell death the daemon
  acts on (`shellRunning`).
- `injectWrapper` writes `.hauntty_wrapper.sh`, sources it, and waits up to
  `wrapperReadyTimeout` (5 s) for the shell to write a random token to
  `.wrapper_ready`. `wrapperScript` states what the wrapper guarantees and
  how ([architecture.md](architecture.md#running-a-command)).
- `ExecWith` writes `cmd.N.stdin` and `cmd.N.pending` (0600) and types
  `__hauntty_exec N <inline|sub> [q]`. `q` keeps the output out of the PTY
  and is set whenever the output will be masked. If the line cannot be
  typed, the command's entry is removed and the error returned, so the
  session is not left busy.
- `Poll` reports completion from `cmd.N/rc`, read with a bound
  (`readSmall`); a file that does not hold a number is not a result.
  `streamPath` is the one check of a read's seq, stream and offset, and the
  only place they become a path. `ReadOutputCapped` (`readcap.go`) streams
  the file by line up to one response's worth; `CountLines` reads in
  fixed-size chunks.
- `stopLine` (`stop.go`) ends a command line at its deadline. It freezes
  the session shell (SIGSTOP), reads its foreground group with the shell
  still, withdraws a command the shell had not reached and leaves a line
  the wrapper had finished to the wrapper. Otherwise `endGroup` kills the
  forks of the session shell in that group (same argument vector: a
  subshell, a pipeline's loop, the subshell of `--script`), sends SIGTERM
  to the rest, waits up to `Session.killGrace` (5 s; a test shortens it)
  for no live member to remain (`osguard.GroupMembers`: a zombie the
  frozen shell cannot reap does not count), then SIGKILL. The group is
  signalled whole through `osguard.SignalGroup`, or, when it is the
  shell's own group (a builtin, a command substitution), member by member
  through `osguard.Signal`. It writes the chosen exit code to `cmd.N/stop`
  (143, 137, 130), sends the shell SIGINT and thaws it. The group can hold
  a process whose parent has already exited (one that ignored the SIGTERM
  its subshell died of); in a test binary the guard knows it as the run's
  by its session, which is the session shell's.
- `onDeadline` (`monitor.go`) then waits up to `stopSettle` (5 s) for the
  shell to close the record through the wrapper's prompt hook
  (`__hauntty_prompt`), reads `cmd.N/went-on` when the wrapper itself got
  there (the line kept a SIGINT trap and went on), and replaces the shell
  with `rebuild` when it does not come back. It never types into the
  terminal and never sends `exit`.
- `restart` is single-flight: a caller that finds a rebuild in flight
  waits for it and returns its result (`restartFlight`). It keeps the session ID, directory and
  sequence counter, closes out every unfinished command with exit code -1,
  and resets the working directory to `$HOME`. A session that was killed
  never restarts.
- `withdraw` marks a queued command whose deadline passed
  (`cmd.N.withdrawn`); the wrapper then records it as never run.
- The PTY ring buffer (`ringBuffer`, 1000 lines and the line not yet
  ended) backs `peek`; `attach` streams the PTY's bytes as they come.
  `peek.go` adds, while a command runs, the tail of its record
  (`tailLines`: at most 64 KiB from the end of each stream, a line at most
  4 KiB), or says that a masked command's output is withheld
  (`commandState.Unmasked`). `capTerminalLines` keeps one reply within
  `MaxReadBytes`, leaving out the terminal's oldest lines first.
- `modes.go` holds the two modes of the daemon's own state, 0700 and 0600,
  and `ensureStateDir`, which also restricts a directory an earlier version
  created.

`Session.running` holds an entry only while a command runs, or while its
record waits for its masks (`settleLocked`).

Tests: `daemon/integration_test.go` drives a real bash on a PTY (an `exit`
restarts the session, a deadline in a `read` builtin leaves the session
usable, stdin is fed and never recorded); `daemon/wrapper_test.go` holds
the wrapper's guarantees (an interrupted command leaves the shell on its
terminal, descriptors a script opens or closes do not corrupt capture, a
background job appends to a rewritten record).

## Process monitor

`daemon/procmon.go` (classification), `procmon_procfs.go` (Linux),
`procmon_darwin.go` (macOS).

- `ProcMonitor.Sample` reads the shell's state, enumerates its descendants
  (`descendants`; on Linux from `/proc/<pid>/task/*/children` through
  `walkChildrenFiles`, with `buildPPIDMap` as the fallback) and partitions
  them by process group into foreground and background.
- Per process it reads `/proc/<pid>/stat` (state, group, `tpgid`, CPU
  jiffies) and `/proc/<pid>/io`. For a sleeping process, `terminalWait`
  reads `/proc/<pid>/task/<tid>/syscall` of every thread
  (`blockedReadFD`: blocked in `read`, `readv` or `splice`, and on which
  descriptor)
  and `/proc/<pid>/fd/<n>` (`fdIsTerminal`: is that descriptor the
  process's controlling terminal). The kernel shows these only to a reader
  allowed to trace the process; anything else is `waitUnreadable`.
- `classify` returns one of `running`, `waiting_input`, `io_wait`, `idle`,
  `zombie`, `done`, `unknown`. `waiting_input` is made only on that proof.
  A sleeping foreground process that cannot be read makes the status
  `unknown`, and `explainUnknown` fills `CommandStatus.Reason` (sent as
  `state_reason`), adding a note when the terminal reads a line with echo
  off, as a password prompt does (`hiddenInput`). A program that waits with
  `select` or `poll` before it reads (readline) is `idle`.
- `done` means the shell holds the terminal and is blocked reading it; the
  controller tells a prompt from a `read` builtin by the exit-code file and
  a two-sample debounce.
- On macOS (`procmon_darwin.go`) nothing shows what a sleeping process is
  blocked in, so no command is reported as `waiting_input` there.
- A sample with state `Z` or `tpgid` -1 classifies as `zombie`. The
  controller logs it and ignores it while the shell process is alive.
- CPU is computed from per-process jiffy deltas (`cpuPercent`), so a change
  in the set of foreground processes cannot underflow.

## Leases

`daemon/lease.go`, `cli/lease.go`, [ADR-0004](adr/0004-client-leases.md).

- `holdLease` (`hauntty lease <sid>`) dials the daemon's own socket in
  `~/.hauntty/<sid>/`, then the `/tmp` name, both through
  `protocol.DialDaemon`, opens one connection, sends `lease`, and writes to
  stdout every `leaseHeartbeat` (20 s). It stops retrying at another
  account's socket, and its exit ends the forward.
- `DefaultOrphanGrace` is the default grace
  ([protocol.md, Leases](protocol.md#leases); `daemon --orphan-grace`, 0
  disables reaping). `reaperLoop` calls `reapTick(now)` every `Daemon.reaperTick`
  (5 s; a test shortens it before `Start`); `reapTick` is the unit tests
  drive with a clock.
- The orphan clock starts in `Start`, when the socket is published
  (`leasesInit`), not when the process does
  (`TestTheGraceStartsWhenTheDaemonCanBeReached`).
- A session with a foreground command still monitored
  (`Controller.HasRunning`) is deferred to a later tick.
- When the last session is gone the reaper calls `exitFn`, which tests
  replace.
- A pass of the resident inventory (`resident.go`) is not client activity:
  it touches neither the leases nor the reaper's clock
  (`TestUnleasedDaemonWithAResidentInventoryStillReapsItself`).
- `list` carries `leases`, `orphaned_since`, `orphan_grace_s` and, per
  session, `last_active`.
- A daemon too old to know the `lease` op makes the holder degrade to a
  plain forward.

## Output masking

`daemon/redact.go`, applied by `Controller.finalizeOutput` after the command
ends and before `done` is sent.

- With a stdin payload, `stdinSecrets` masks the whole payload when it is at
  least `minWholeSecretLen` (4) bytes, and each of its lines and the value side of `KEY=VALUE` and
  `KEY: VALUE` lines that is at least `minSecretLen` (6) bytes, each after
  surrounding spaces and quotes are trimmed.
- With `exec --redact`, the credential patterns at the top of the file also
  apply (URL userinfo, `password=`-style pairs, JSON string fields,
  `--api-key`-style flags).
- `redactFile` reads the record as a stream (`masker`, holding at most two
  windows of `maskWindow`, 256 KiB, or twice the longest secret) and, if
  anything matched, rewrites it in place from the first changed block on.
  The file keeps its inode, because a background job of the command may
  still hold a descriptor on it, and the wrapper opens records for
  appending, so what such a job writes later lands after the masked text.
  What it writes after the command has ended is not masked.
- If masking fails, the command stays marked unmasked
  (`commandState.Unmasked`) and `read` refuses to serve it.

## File transfer

`daemon/transfer.go`, `daemon/fileattrs.go`, `cli/transfer.go`.

- `push` writes a temporary file in the destination directory and renames
  it. With `preserve_mode` an existing regular destination keeps its mode;
  `--mode` overrides.
- `daemon/fileattrs.go` is what a file is besides its bytes, for a caller
  that rewrites it and may have to put it back (`ensure`, `undo`; the
  request fields `no_follow` and `attrs`). `openNoFollow` says what is at the
  path itself; `noKeep` says why the account could not make a file with
  these attributes; `giveAttrs` sets owner, group and mode on the temporary
  file and reads them back before the rename; `guestLook` asks a guest, and
  its answer is parsed whole or refused (`parseGuestLook`). Pinned by
  `TestPullNoFollowSaysWhatIsAtThePath`,
  `TestPushWithAttrsKeepsThemOrWritesNothing` and
  `TestAGuestFileKeepsItsAttributes`.
- `pull` opens only a regular file (`openRegular`, `daemon/regular.go`);
  a FIFO, a device or a socket is refused before anything blocks on it.
- `pull --sudo` falls back to `sudo -n test -f` and `sudo -n cat` when the
  session user cannot open the file, bounded by `sudoPullTimeout` (2
  minutes) and by the transfer cap on the bytes read. The request is
  answered after `sudoPullGrace` more even if `sudo`, which runs as root,
  cannot be stopped.
- A failed `pull` or `guest-pull` carries `file_absent` or `file_denied` for
  those two errnos and no other (`TestAPullSaysWhichErrnoItMet`,
  `TestAGuestPullSaysWhichErrnoItMet`).
- A relative remote path resolves against the session's working directory.
- The result carries path, size, mode and sha256; the client verifies the
  digest before it reports success.
- A file over `MaxTransferBytes` is refused with a message that names `scp`
  and `rsync`.

## Census collectors

`daemon/inventory.go` is the entry point: `Census(CensusOpts)` takes the
host's census, then nests guests, under one guest fan-out (`censusRun`).
`Inventory(noSudo)` is the default census. `censusOptsFromRequest`
validates everything a client sent again. `protocol.BuildVisibility`
derives `visibility{complete, blind_spots[]}` from the recorded sources
and is rebuilt after nesting. `inventory --self` (`cli/inventory.go`,
`inventoryOptions.runSelf`) runs the same collectors in-process, so there is one
census implementation. Design: [ADR-0002](adr/0002-footprint-inventory.md).

Each probe records a source (`api`, `cli`, `sudo-cli`, `su`, `sudo-su`,
`store+procfs`, `libvirt`, `libvirt-ro`, `procfs+ss`, `crictl`, `kubectl`,
`systemctl`, `shell`, and escalated forms such as `sudo-crictl` and
`kubectl-admin`) and a status (`ok`, `absent`, `denied`, `error`,
`detected`, `unsupported`).

| File | Collects | Notes for a change |
|---|---|---|
| `inv_containers.go` | docker and podman containers per (runtime, scope) | API socket, then CLI, then `sudo -n` CLI. Rootful podman is read only through `sudo -n`, because the plain CLI answers for the rootless view. Every API connection goes through `dialRuntimeAPI` |
| `inv_ctrstate.go` | each listed container's restart count and policy, last exit status, start and finish times, networks and addresses (`containers/state`) | One call per scope after the list (`readCtrStates`): `<cli> container inspect --format inspectTemplate` over every id (`cliStateFetch`, `runInspect`), or one GET per id on the socket the list came from (`apiStateFetch`). `parseInspectLines` is the one parser of the template's text, shared with the shell probe's `ctr.*.state` sections; `applyCtrStates` states an exit status only where the list and the inspect agree the container is not running. Rows it could not stamp are one `containers/state` source per machine. Only hex ids reach an inspect (`isHexID`) |
| `inv_sockact.go` | whether a runtime socket may be connected to | `socketServed`: the socket's holders from `/proc/net/unix` and `/proc/<pid>/fd`; only systemd holding it is socket activation and it is not connected to (`socketNotServed`); unreadable holders fall back to the runtime's process (`runtimeRunning`). `sockIdleShell` is the same test for the shell probe; `socketIdleWhy` the words both use. Tested against a real listener behind a fake `/proc` (`inv_sockact_test.go`) |
| `inv_rootless.go` | other users' rootless podman | Users are discovered from `/run/user/<uid>`, never from the passwd file. Their socket, then their CLI under `su` or `sudo -n su`. Rows carry `owner` |
| `inv_store.go` | rootless podman with no usable CLI, read from its storage files and the owner's `conmon` processes | Read-only; files opened `O_NOFOLLOW` and owner-checked. One storage driver (`storeDriver`). Budget per store: `maxStoreBytes` 16 MiB, `maxStoreRows` 5000; past it, no rows and a blind spot (`errStoreTooLarge`) |
| `inv_k8s.go` | Kubernetes containers (`containers/k8s`) and Services with a node-level port (`k8s/services`) | `crictl ps -a`, then `kubectl get pods` for this node. The environment is probed once into `k8sEnv`, so tiers are testable and can run over the guest agent. A kubelet-configured CRI endpoint is accepted only from a root kubelet or a root-owned file, and only if the socket is root-owned (`pickKubeletEndpoint`) |
| `inv_vms.go`, `libvirt.go` | libvirt domains | Native RPC on the read-write socket, then the read-only socket, then `virsh`, then `sudo -n virsh` |
| `inv_ports.go`, `inv_ports_procfs.go`, `inv_ports_procnet.go`, `inv_ports_darwin.go` | listening sockets | The socket table, read from `/proc/net/{tcp,tcp6,udp,udp6}` as a stream by `inv_ports_procnet.go`, whose address parser the shell probe shares; plus `sudo -n ss -p` and `/proc/<pid>/{comm,cgroup}` for process, unit and origin (`originFromCgroup`, shared with the shell probe); a qemu machine scope is attributed as `vm:` |
| `inv_units.go` | running non-stock services, each running user manager's services, every failed unit | Collectors take a `cmdRunner`, so `supplementGuestCensus` runs them inside a guest whose own binary predates them |
| `inv_os.go` | machine facts `os{id, version_id, pretty, kernel, arch, init, pkg}` | From files only (`detectOS(root, have)`); nothing is executed. Units on a non-systemd init and packages with no known manager are `unsupported` |
| `inv_facets.go` | `--pkg`, `--unit`, `--kernel`, port `user`, unit `enabled` | Package names must match `pkgNameRE`, unit names `unitNameRE` |
| `inv_ctros.go`, `inv_ctros_linux.go`, `inv_ctros_other.go` | a container's OS and packages | Read through `/proc/<pid>/root`, never by exec. Paths resolve inside the container's root (`openat2` with `RESOLVE_IN_ROOT`, `os.Root` as fallback). The same read exists as a shell function (`ctrShFuncs`); `TestContainerFactsShMatchesGo` holds the two to shared fixtures |
| `inv_health.go` | `--health`: one health line per machine | `healthFromProc` is one parser over `/proc` text, used by the binary and by the shell probe. Thresholds are the constants at the top of the file and travel in the census (`Thresholds`) |
| `inv_gpu.go` | `--health`: the GPU census, host first | `listPCIGPUs` reads sysfs whatever driver holds the card; `placeGPUs` is pure; `gpuTelemetry` is the replaceable seam between the driver's library and `nvidia-smi`. Design: [ADR-0008](adr/0008-health-and-host-first-gpu-census.md) |
| `inv_guestgpu.go` | `--health` on a hypervisor: `guest_has_gpu` and `guest_gpu_type` on every `vm` line | `guestGPUFacts` is pure: one domain's host devices (`domainRead`) against the host's cards. `applyGuestGPUFacts` writes the facts and the `vms/gpu` source. An unread definition, or a mediated device no card lists, gives no fact, never `no` |
| `resident.go`, `resident_store.go` | the resident inventory: each domain's host devices kept in memory, when the daemon was started with `--resident-inventory` | The poller (`residentInventory`) gets libvirt through `residentLibvirt`, an interface with no agent and no write call (`TestResidentPollerCannotCallAnAgent` also bans them from the source). One call in flight, a deadline per call and per pass; a failed read never replaces a held value. `residentStore` is the bounded map by domain UUID. A census asks `serve`, which gives a held value only while it is younger than `residentMaxAge` and the domain's live id and state match; `TestResidentPropertyMemoryEqualsLive` holds a census served from memory equal to one read live. Tests drive it on a fake clock (`testing/synctest`) against the stand-in hypervisor |

Rules that hold across the collectors:

- Never run a CLI to find out whether a runtime exists: a bare `lxc` on
  Ubuntu installs LXD. Look for its socket or its binary on `PATH`.
- New collectors take a command runner or a filesystem root, so they can be
  tested against fixtures.
- External commands go through `commandContext` (`daemon/subproc.go`),
  which bounds the wait for their output. `cli/invariants_test.go` reads the
  source to keep `exec.CommandContext` out of the package.
- Only a guest that holds a GPU is asked about GPUs (`gpuHolders`,
  `CensusOpts.NoGPUs`). A held card whose guest was not read is marked by
  `markUnreadGuestGPUs` and becomes a blind spot.
- GPU flags that depend on load check utilisation first (`gpuFlags`), and
  are not judged when the driver reported none.
- Every NVML function is a package variable bound by `nvmlLoad`
  (`gpu_nvml.go`); a test unbinds them all (`blankNVML`) and binds a fake
  driver (`fakeMIGDriver`). A reading whose call is absent or fails is nil,
  never a zero (`u32Ptr`, `readUtilization`).
  `decodeThrottleMask` names only the bits the driver's header defines; an
  unknown bit is printed raw and is never a flag.

## Nested census and guest tiers

`daemon/inv_nest.go`, `daemon/inv_nest_supplement.go`; the shell probe in
`daemon/guest_probe.go` (the tier and the assembly of a census),
`guest_probe_script.go` (the script's text), `guest_probe_parse.go` (the
reply's framing) and `guest_probe_sections.go` (what each section means);
the agent-info tier in `daemon/guest_agentinfo.go`.
[ADR-0007](adr/0007-census-without-a-guest-binary.md).

Each guest in scope is censused over the agent by the first tier that
answers (`guestTiers`, `censusByTiers`); the tier is named on the guest as
`nested_tier`. `CensusOpts.Tiers` (`--guest-tier`) restricts the list.

| Tier | What runs in the guest |
|---|---|
| `guest-binary` | `inventory --self --json` by a hauntty found in the guest that passes the trust rule |
| `shell-probe` | one read-only POSIX `sh` script (`GuestProbeScript`); the default where there is no trusted binary |
| `agent-info` | the agent's own queries, for a guest whose agent refuses `guest-exec`; machine facts only, and the guest stays incomplete |

- The probe script only collects text. Go parses it with the same parsers
  the binary tier uses, so the two tiers cannot disagree about the same
  text. When a collector's command or parser changes, change the script's
  section with it and extend `TestShellTierMatchesBinaryTier`.
- The reply is framed (`#HAUNTTY-PROBE 1`, `#S`/`#E` sections, `#END`).
  `parseProbe` refuses a reply that is not complete. The fuzz targets in
  `daemon/guest_probe_parse_test.go`, `guest_probe_sections_test.go` and
  `guest_probe_test.go` hold that property.
- A test holds the script's text to "no redirection to a path, no writing
  command".
- A census narrowed to some parts (`CensusOpts.Areas`, a question of `hauntty
  ask`) gives the script only their sections and parses only those
  (`collects`, `collected` → `InventoryInfo.Collected`); a guest binary of
  this very build is passed `--collect` (`guestCensusArgs`). When only the
  domain list is asked (`needsNothingInside`), `nestOn` enters no guest and
  marks each `NotEnteredNote`. A host that is not a target
  (`CensusOpts.HostListOnly`, `--host-list-only`) reads only its domain list
  (`hostDomains`). `daemon/guest_probe_scope_test.go`,
  `daemon/inventory_areas_test.go`.
- The ports section reads `ss -Htlnupe` where the guest has it and `/proc`
  otherwise; both end in the same rows (`listenRow`; `parseSSListenRow` for
  the `ss` lines) and the same inode-to-pid pairs, so one assembly
  (`probePorts`) serves both. Each holder `ss` names is checked against its
  fd link in the guest. `daemon/guest_probe_ports_test.go` and its captured
  replies in `daemon/testdata/probe-ports/`.
- A census writes into a guest only with `CensusOpts.Deploy` (`--deploy`).
  `prepareGuest` then places this build first and never downgrades a newer
  release.
- A guest binary that is not this build and would leave a requested facet
  unasked steps aside (`staleGuestBinary`); the shell probe answers and the
  guest carries a note. `guestCensusArgs` passes a flag only to a binary
  that knows it (`guestKnowsScopedCensus`) and returns what was not asked.
- `supplementGuestCensus` (`inv_nest_supplement.go`) runs the unit and
  Kubernetes collectors over the agent for a guest whose own binary predates
  them.
- `guestCensusDeadline` is 90 s per guest. `--depth` bounds the cascade
  into guests that are hypervisors themselves.

## Guest-agent transport

`daemon/guest_agent.go` (the two interfaces through which the package
reaches libvirt), `daemon/libvirt.go` (connection, domains, addresses),
`daemon/guest.go` (the agent calls), `daemon/guest_reply.go` (bounded and
compressed command replies), `daemon/guest_install.go` (the write
path),
`daemon/guest_ops.go` (request handlers), `daemon/guest_trust.go` (which
guest binary may run), `daemon/guest_sshkeys.go` (`guest-ssh-keys`: the
agent's own ssh-key calls, used when `guest-info` lists them enabled,
`checkSSHKeysRequest` before libvirt is opened), `cli/guest.go`,
`cli/guesttrust.go`.
[ADR-0003](adr/0003-guest-agent-transport.md).

- `openLibvirt` tries the sockets in `libvirtSocketPaths`, read-write
  first. `libvirtDialTimeout` is 3 s.
- `agentCall` bounds every agent call with `agentTimeoutS` (15 s); a census
  uses `censusAgentTimeoutS` (5 s) through `agentCallT`. No call uses
  libvirt's blocking timeout.
- A guest's addresses come from the DHCP lease (`leaseIPs`). When the lease
  is silent and the agent has just answered, `agentIPs` asks the agent
  directly under the census deadline. It does not use libvirt's
  agent-sourced address call, which takes no timeout;
  `daemon/libvirt_test.go` holds the source to that.
- `agentWriteFile` and `agentReadFile` move `protocol.GuestFileChunk` (64
  KiB) per call. Do not raise it.
- What an agent permits (`exec`, `file_io`) is read from its
  `guest-info` answer (`agentProbe`). Some distribution images disable
  `guest-exec` and the file calls in the agent's configuration.
- `guest_ops.go` probes guests concurrently and writes results by index, so
  output order does not depend on scheduling.
- `agentShReply` (`guest_reply.go`) runs a command whose output is the
  answer: `execInGuest`, a census tier through `guestReach.sh`, and the
  collectors run over the agent (`guestRunner`). It wraps the command
  (`guestReplyScript`) so that each stream is cut inside the guest at its
  share of `protocol.MaxGuestReply` (`replyShareOut`, `replyShareErr`,
  `plainCap`), counted by `tee` and `wc -c`, and piped through `gzip -1`
  before the cut in a guest that has it. `unpackReply` turns the reply
  back into the command's bytes and a `protocol.GuestCut` when something
  was cut, refusing a reply without the wrapper's mark or end line
  (`splitReplyEnd`), a stream that does not unpack whole, bytes after a
  stream, an end line that claims less than arrived, or more than
  `protocol.MaxGuestExecUnpacked` unpacked. A guest without the wrapper's
  tools answers `replyMarkNoCap` and the command is not run. A guest
  without gzip is remembered by UUID (`guestReplies`, ten minutes).
  `agentSh` stays unwrapped for the short internal commands. The off
  switch is `SetGuestReplyCompression` (`daemon --guest-gzip`), which also
  sets `HAUNTTY_GUEST_GZIP=0` for the sessions the daemon starts (a staged
  census reads only the environment), or `HAUNTTY_GUEST_GZIP=0`;
  `capabilities` reports it as `guest_reply`.
- `translateAgentError` (`guest.go`) turns libvirt's errors into what
  happened and what recovers it, and classifies them (`guestError`,
  `guestErrorCode`, `protocol.ErrGuest*`): a channel libvirt holds broken
  is named as the hypervisor's side, not the guest agent's.
- `guestInstall` (used by `guest deploy`, `guest push` and a census with
  `--deploy`) writes to a file that `mktemp` creates beside the destination
  in the guest, then renames it. `checkGuestTemp` accepts only a name the
  template could have produced.
- `guestDeploy` is idempotent and digest-guarded, checks the guest's
  architecture, and defaults to `/tmp/hauntty-agent`. That is neither a
  system path nor `/tmp/hauntty`: a deploy runs as root, and a root-owned
  file under that name in a sticky `/tmp` would block `connect` for that
  guest.
- A guest-side hauntty is looked for at `guestHaunttyPaths`:
  `/tmp/hauntty-agent`, `/tmp/hauntty`, `/usr/local/bin/hauntty`.

The trust rule (`guest_trust.go`, described in the
[security model](security-model.md#which-guest-binary-may-run-as-root)): a candidate runs only if its sha256 is
vouched for, or it is a root-owned regular file on a path only root can
write. Either kind runs from a root-private copy that is digested again.
The copy is read through a descriptor that must be a regular file of at
most `guestRunCap` (64 MiB), within `guestCopyTimeoutS` (30 s). Anything
else is `untrusted` and is not executed, not even for `version`. The rule
lives in the daemon. `cli/guesttrust.go` (`daemonHasGuestTrust`,
`guestTrustMin`) keeps a client from asking an older daemon to run
guest binaries.

Every call the package makes to libvirt goes through the `hypervisor`
interface, and every call into a guest through `agentCaller`
(`guest_agent.go`); `*libvirt.Libvirt` satisfies both as it is. The tests
put a stand-in hypervisor and guest agent behind them
(`daemon/guest_agent_fake_test.go`) that speak the agent's JSON commands and
enforce the real agent's limits: a `guest-file-write` above 128 KiB wedges
the stand-in for good, a reply past libvirt's 10 MiB agent buffer breaks
the domain's channel for the rest of the test (and fails it), replies past
libvirt's 4 MiB string are refused, and a call without a deadline of its
own fails the test. The handlers, the deploy and push paths and the
nested census run against it (`daemon/guest_ops_test.go`,
`daemon/inv_nest_test.go`). Its scripts run in a real `sh` with the host's
gzip, or without one (`noGzip`); a test's canned answer to a wrapped
command comes back as the wrapper would send it, and
`daemon/guest_reply_test.go` compares every reply with the plain one, and
shows that no output, compressed or not, breaks the channel
(`TestGuestReplyNeverBreaksTheChannel`). No test runs against a real qemu-guest-agent.
The trust rule's shell functions are tested against a real `sh`
(`daemon/guest_trust_test.go`).

## Guest scope and fan-out

`daemon/guest_scope.go`, `cli/guestscope.go`.
[ADR-0006](adr/0006-scoped-guest-census.md).

`--vm-match <glob>[,…]` selects guests by domain name (`path.Match`), and
`--guest-parallel N|auto` bounds how many are in flight. Both are registered
by `guestScopeFlags.bind` on every verb that fans out over guests.

A filter must never widen silently. An older daemon drops request fields it
does not know, so the filter is enforced where this build's code runs:

| Path | Enforcement |
|---|---|
| sweeps and `guest ls` | `filterGuests`: the client narrows whatever list came back |
| `guest deploy` | one explicit request per matching guest, never `all_vms` plus a filter field |
| a staged or `--self` census | `censusRun.gatherVMs` |
| a census through an older daemon's own `inventory` op | refused (`scopedCensusRefusal`, `daemonHasScopedCensus`) |
| every filtered census | must echo the globs (`checkScopeEcho`) |

Zero matches is `vm_match_no_match`. Sweeps resolve their guests first
(`preflightSweep`), so nothing runs on a mistyped glob. Do not add a code
path that sends a filter to a daemon and trusts the answer.

Fan-out:

- `GuestLimiter` is an adaptive semaphore. `Tick` halves the in-flight
  bound when PSI says the hypervisor is under pressure, and grows it by one
  per quiet tick (floor and thresholds:
  [census.md](census.md#--guest-parallel-nauto)). `Watch` drives it once a
  second: from `/proc/pressure` on the hypervisor, or from the `health` op
  for a client-side sweep (`newSweepLimiter`). On a host with no PSI the
  guard is off and the result says so.
- `auto` is computed by `AutoGuestParallel` from the hypervisor's CPU
  count; an explicit N outside the accepted range is refused, never clamped
  (both in [census.md](census.md#--guest-parallel-nauto)).
- `virtPool` opens ⌈N/5⌉ libvirt connections and puts at most 5 guests on
  each, because libvirtd serves 5 requests at once per client connection by
  default.
- The result reports `guest_parallel`, `guest_parallel_min` and `throttled`
  (`protocol.GuestFanout`).
- The guard and the pool are tested with injected readings and a fake
  opener. Keep them free of real clocks and sockets.

## Staged binaries

`cli/staged.go`. [ADR-0005](adr/0005-staged-binaries.md).

When the session's daemon is older than the client, `inventory` and
`kernel` run the client's own build on the host as a command in the
caller's session. Nothing is restarted.

- `stageDecision` stages only for an older daemon: not for the same commit,
  not for a newer daemon, never from an unstamped development build.
- `stagingSupported` requires a daemon of at least `stagedMinDaemon`, one
  that honours `if_busy` and runs a subshell exec; otherwise the error is
  `daemon_too_old`.
- `stagedProbe` is one command: `uname -sm`, `id -u`, and the digests of
  the regular, non-symlink files the user owns under
  `/tmp/hauntty-staged-<uid>-*`. `/tmp/hauntty` is never reused, because
  another `connect` can rename a different binary over it.
- `ensureStaged` pushes the matching cross-compiled binary to
  `/tmp/hauntty-staged-<uid>-<version>-<sha8>` only if no digest matches.
  `verifyBuildStamp` refuses a cross binary whose embedded build stamp is
  not this client's (`stale_cross_binary`).
- `stagedCommand` is one shell line: not a symlink, a regular file, owned
  by the user, sha256 equal; then run. A failed guard exits `stagedBadDigestRC` (97) and the binary is staged again once.
- Every exec is a subshell with `if_busy: fail`, and only in a session the
  caller named by ID or name.
- Results carry `via: staged-binary` and `staged{}`.

A new read-only query follows this shape (`<verb> --self --json` plus a
staged run) before it adds a wire op: it reaches every deployed daemon
without a restart.

## Kernel query

`daemon/kernel.go` (one machine), `cli/kernel.go` (the fleet verb).

- `KernelSelf` reads `journalctl -k -b`, through `sudo -n` when the user
  sees only its own journal. The line count runs without `-q`, because `-q`
  hides the warning that signals the need for `sudo`. `dmesg -r` is the
  fallback, and is always read for evidence that the ring buffer wrapped.
- `ringWrapped`: the oldest `dmesg` record is more than 1 s after boot, or
  `dmesg` holds fewer than half the journal's lines.
- `NormalizeKernelMessage` groups messages: PCI address to `<pci>`, `0x…`
  to `<hex>`, digits to `<n>`, in that order. A facility other than `kern`
  marks a group `userspace_injected`.
- The fleet verb fans out like `exec --each`: hosts through a staged run,
  guests through `guest-exec`. A guest runs its own hauntty if that knows
  `kernel` and passes the trust rule; otherwise `KernelShellScript`, a
  POSIX `sh` and `awk` script with the same three rules. The script prints
  a failure line instead of a total when a read fails, and
  `ParseKernelShell` requires the total line, so a failed read is
  `kernel_query_failed` and never a clean result.
- `summary.with_errors` leaves out machines whose only lines were injected.
- The guest sweep runs once per machine: one socket, or two daemons that
  report the same machine ID and the same hostname (`sameMachine` in
  `cli/each.go`). Either alone is not enough. A merged target leaves a
  `covered_by` coverage row.
- A host without libvirt is coverage `domains: 0`, not a failure. Absent
  means no socket path exists and no qemu process runs
  (`qemuGuestsRunning`); a permission error is a failure.
- The verb exits 1 on any unreachable machine, or with `--guests` when
  `all_running_guests` is false.
- `kernelDefaultTimeout` is 4 minutes, above `daemon.KernelSelfWorstCase`
  (six command timeouts of 30 s).

## BMC inventory

`redfish/` (the reading), `cli/bmc.go` (the verb).

- `client.go`: `ParseEndpoint` refuses `http://`, a user-info part and a
  path. `NewClient` verifies TLS itself in `VerifyConnection` (the stdlib
  check is off so that the presented fingerprint is known whatever the
  verdict): a `--pin` match, else `--insecure`, else a chain to the roots
  that names the address (`verdict`); a refusal is a `TLSError` carrying
  the fingerprint. `getOnlyTransport` refuses every method but GET and any
  path under `/Actions/`; `CheckRedirect` refuses another host or port; no
  proxy. `ParseCredentials` reads `user:password`, split at the first colon.
- `crawl.go`: `Walk` is breadth first from `/redfish/v1`, one request at a
  time, within `Limits.MaxResources` and the context's deadline, one retry
  after a 503 or 429 with `Retry-After` (at most 10 s). `follow` skips action
  targets, `/JsonSchemas`, `/Registries`, `$metadata`, and the members of
  entry and signature collections unless `AllLogs` (`isBulk` also stops
  their next pages). Links are sorted, so the order is the same every run.
- `report.go`, `parts.go`: `Build` makes the report; `newNormalizer`
  dispatches on the bare `@odata.type`. `idValue` leaves a blank or
  placeholder identity out and names it in `Blank` (`clean` holds the
  placeholders); `add` strips an `Absent` part to its location; `finish`
  folds PCIe functions into their device, counts a socket's listed cores and
  threads and a secure-boot database's entries, and writes the notes.
  `biosSettings` diffs the `@Redfish.Settings` object against the current
  attributes (`pending`). A settings object is not a part of its own.
- `run.go`: `Inventory` reads the service root first, so TLS,
  reachability and "is this Redfish" are settled before the walk, and maps
  a whole-call failure to an error code.
- `cli/bmc.go`: in-process by default (`bmcLocal`), or `bmcStaged` through
  `runStagedAttemptsInput`, the staged run with a stdin payload
  (`sessionExecInput` in `cli/staged.go`). `bmcSelfArgs` puts the pins and
  limits on the command line and never the account. `--self --json` exits 0
  whenever it printed a report: the report carries the verdict, and a
  staged run that exits non-zero has its output treated as a failure.
  After the reads, a call that is not `--self` and not `--no-save` hands
  each report to `saveBMCReport`.
- `cli/bmcstore.go`: the report store, `~/.hauntty/bmc/<address>/` under
  `bmcStoreRoot`. `saveBMCReport` writes a read that did not fail as a whole,
  without `Resources`, through `writePrivate` (0600; directories 0700), and
  keeps the newest `bmcKeep` (20) of `savedBMCReports`, removing the rest
  through `osguard`. `loadBMCReports` reads the newest regular file of each
  BMC and skips, with a note, one that is not a `bmc/v1` report.
  `censusBMC` turns a report into what an answer needs: the system UUID, the
  host's MACs (`host_nic` `mac` and `permanent_mac`, `network_port` and
  `network_function` `mac`; a `bmc_nic` is not the host's), the secure-boot
  and credential-bootstrapping verdicts, the blind spots counted (an
  `absent` one excluded, a denied vendor one as `OEMUnreadable`), one
  `BMCPart` per part with its reading and units (no units without a
  reading), and the firmware rows.
- `census/bmc.go`: `BMCReport` is that shape; this package knows nothing of
  Redfish or files. `Doc.JoinBMC` joins the reports to the root machines by
  `HWUUID` or a shared MAC in `NICMACs`, never by name, refuses an
  ambiguous match either way and returns the notes; the result is
  `Doc.BMC`, by path. `bmcEntries` makes the `bmc`, `hw` and `fw` lines,
  which `flatMachinesBMC` adds to a root machine only. `AsksBMC` says
  whether a question needs the join; `HasHWIdentity` whether a census
  carries what it joins by. `BMCArea` (`bmc`) is the area `notReadFor`
  names on a machine with no report joined.
- `cli/frontresolve.go`: `frontAnswers` loads and joins the reports when a
  question `AsksBMC`, and prints each note on stderr (`hauntty: note:`).
  `frontAsk` does not answer such a question from a saved census without
  `HasHWIdentity`. `collectFor` narrows a question that needs only the BMC
  to the `vms` part.
- `daemon/inv_hwid.go`: `hardwareIdentity` reads the hardware identity a
  census records (`NICMACs`, `HWUUID` of `protocol.InventoryInfo`) from a
  sysfs root: the `address` of each interface under `class/net` that has a
  `device` link, and `class/dmi/id/product_uuid` where readable.
- Tests: `redfish/fake_bmc_test.go` is a TLS stand-in BMC that records
  every request. `TestOnlyGETIsEverSent`, `TestTransportRefusesWriteMethods`,
  `TestNoWriteMethodInSource`, `TestRedirectElsewhereRefused`,
  `TestCredentialsNeverInReport`, `TestTLSPinVerifiesAndRefuses` pin the
  rules above; `TestNormalisedInventory` the parts. `TestHardwareIdentity`
  (physical NICs only, the UUID), `TestBMCReportStore` (modes, what is left
  out, the newest kept, what an answer takes from a report), `TestJoinBMC`
  (by MAC, by UUID, both ambiguities, a census without identity),
  `TestAskBMCKinds` (answers, and `unread (bmc)` where nothing is joined)
  and `TestBMCEntriesLeaveOutWhatIsNotServed` pin the join and the store.

## `wait --until`

`cli/until.go`. One remote exec of a POSIX `sh` loop (`untilScript`). The
condition runs in a function inside a command substitution, so an `exit` in
it ends one attempt. The loop prints a `HAUNTTY_UNTIL met= attempts=
last_rc=` line and the last attempt's output (`untilOutputLines`, 20 lines
of 300 characters). Sessions run it through `sessionExec`, guests through
`guestSweep`; `--each` shares `resolveEachRefs`.

## Client-side shaping and views

All of this is in the client and changes nothing on the wire. The views
of a census are package `census`: functions of a census and explicit
options that print to a writer, with no flag, file or socket of their own.
The verbs in package `cli` take the census, save it and choose the view.

| File | Role |
|---|---|
| `cli/jsonout.go` | `printJSON` is the one `--json` printer: one compact line when stdout is not a terminal, indented on a terminal, `HAUNTTY_JSON_PRETTY=1` or `0` overrides. `leanJSON` implements `--lean` and never drops the fields in `leanKeep` (`rc`, `state`, `seq`, `stdout_lines`, `error`, `error_code`, `hint`, `target`, `via`) |
| `cli/each.go` | `exec --each`: `resolveEachRefs` accepts session IDs and names only (`host_ref_rejected`), runs ordinary exec requests concurrently, and with `--guests` sweeps each distinct hypervisor once (`planGuestSweep`, `guestSweep`), bounded by `newSweepLimiter` |
| `cli/inveach.go` | `inventory --each`: one census per target in parallel; stamps `owner` on the session user's own rootless rows (`census.StampOwnRootless`) |
| `census/census.go` | `Doc`, what one call produced or loaded: one host's census or a fleet's (`Fleet`), its reach and what its header states; `DecodeDoc` reads a saved census JSON |
| `census/summary.go` | `--summary`: one row per machine, using the blind-spot wording of the census itself (`protocol.BuildVisibility`). `cli/summarytable.go` prints the table |
| `census/flat.go` | `--flat`: one line per entity. It takes its blind lines from the summary, so the two views cannot disagree, and never renders volatile fields |
| `census/fact.go` | `--by-fact`: a view over the flat entries, one line per distinct fact with its machines, per level. `factsOf` normalises; `wildcardFacts` folds `factWildcardMin` (5) or more facts that differ in one field; `factSmallLevel` (3) and `factCommonMax` (20) bound the output; `--all` and `--full-names` undo the folding |
| `census/diff.go` | `--diff`: identity is path, kind and the registry's identity fields; volatile fields are never compared; `legacyPaths` skips fields a baseline from an older build cannot have |
| `cli/invsave.go` | every census the client takes is saved under `~/.hauntty/census/<label>/` (`saveCensus`, `censusKeep` 50); a JSON baseline is rendered again by the running build |
| `cli/inventory.go` | `chooseView`: an explicit flag wins; otherwise the tree for one or two machines and by-fact from `census.DedupMin` (3) |
| `cli/logs.go` | resolves a container ref against a live census, refuses an ambiguous ref with every match listed, and builds the tail command for the identity it runs as (`containerLogsCmd`). The tail is bounded; following and time windows are not implemented |
| `cli/connect.go` | several hosts run `connectOne` each, concurrently |

The view only changes what is printed. It never changes what is probed or
saved, and `--json` is never folded.

## Transport retry

`cli/retry.go`. `withRetry` and `withRetryBy` are the one place a fan-out
target is retried.

- Only a transient transport failure is retried: EOF, reset, broken pipe,
  refused, a timeout while dialling. An answer from a daemon is a result
  and is never retried.
- At most `fanoutMaxAttempts` (3) tries, with a pause of 250–500 ms and
  then 500–1000 ms.
- An idempotent request (`retryIdempotent`: `guest-list`, staged runs,
  `wait --until`, the census op) is retried on any such failure. Each call
  path wraps the retry once; do not nest it.
- A request that is not idempotent (`retryUndelivered`: `exec --each` on a
  session or a guest) is retried only when the failure happened before the
  request was delivered: the dial, or a `list` probe on the same connection
  before the command is written. The daemon starts a command before it
  writes the ack, so a missing ack does not mean the command did not run.
- `withRetryBy` gives every try what is left of the caller's deadline, and
  starts no try with less than `minTryBudget` (1 s) left.
- A verdict lost after the ack is collected, not run again (`sessionExecBy`,
  `collectSeq`).
- Result rows carry `attempts`; summaries carry `retried`.

## Answers and the front door

All client-side: no daemon request, response or field was added for any of
it. What an answer is computed from is in `internal/census`; the verbs, the
targets and the records of what was printed are in `internal/cli`. The gate an
agent harness runs (`hauntty hook`) is here too: the last four rows, which
judge a command line against these rules before the harness runs it.

| File | Holds |
|---|---|
| `census/derive.go` | The derived facts of one machine's lines: `ctr=` / `owner=` on a port a running container of the machine publishes (protocol, host port and address must agree), and its `count` line — written only for a machine that was read, and without the fields of a part a `blind` line says was not read. |
| `census/ask.go` | The `--ask` grammar (`ParseAsk`: every refusal is an `AskError` naming the valid tokens and a query that works), the level of an answer (`askLevelOf`, which also names a hypervisor whose domain list was denied as unread above), the evaluator (`evalAsk`) with the "not read" third state (`AskAreas`, `notReadFor`, which also reads a machine line's `collected=`), the facets a question implies (`ImpliedFacets`), the parts it needs (`CensusParts`, through `facetOf`: a container's OS is read through the containers) and the refusal of one the census did not collect or narrowed away (`AskFacetError`, reading `reach=`), the text writer (`WriteAsks`), a call's queries each on its own (`ParseAsksEach`: a refused query, `RefusedAsk`, names no kind and is answered by its refusal in its place), and the card of every kind and key (`WriteAskCard`, `hauntty ask --keys`). |
| `census/askv2.go` | The agent profile's answer text, `ask v2` (`writeAsksV2`, chosen by `AskTextVersion`): the lines a question prints (`printedLines`: the lean fact of `leanFact` and `askLeanKeys`, or a `by` value, or the set of values of each machine, `valueSetLines`; `v2Lines` picks), the unread block by reason (`unreadBlockV2`, the census's own reasons from `askUnreadWhy`), the machine lists with ranges and first-word groups (`AnswerNames`, in `census/askfold.go`, with `FuzzAnswerNames`), the output budget (`fitV2`: the commonest lines lose their lists first), and the answer as printed, which a handle records (`PrintedAnswer`). Tests: golden files per rule in v1 and v2 (`testdata/ask/v2/`), a property test that reads every machine back from the text alone (`TestAskV2TextIsTheAnswer`). |
| `census/pkgver.go` | Package versions compared by dpkg's and rpm's rules, in Go; anything else in plain version order, said in the answer. |
| `census/fact.go`, `census/class.go`, `census/agree.go`, `census/diff.go` | The by-fact digest (exceptions first, labelled sets, level totals and summaries that count "not read" apart), the class table (`(not read)` as a value; values an agreement allows left out), agreements (judged at one level, failing closed on a facet not collected), the grouped diff (a part one side could not read is a readability line, never a removal). |
| `cli/fantargets.go` | Where a fan-out runs, decided before anything runs: `--on` (named machines, folded or ranged, and per-host guest patterns resolved against that host's own guest list), `--on-ask`, `--guests-only`, `--dry-run`; host names matched exactly unless one side is short, and a name that fits two sessions of the call refused. |
| `cli/deadline.go` | The deadline of a command on several machines: `fleetReadTimeout`, the default of `run --read-only` on more than one machine (chosen in `runOnList`); `lateNote`, the line and the row hints that name the machines that did not answer within it, what became of their command, and the call that waits longer. Pinned by `TestOneSlowGuestHoldsAReadOnlyRunForTheShortDeadline`, `TestTheShortDeadlineIsOnlyADefault` and `TestASlowGuestHoldsOnlyItsOwnSlot`. |
| `cli/each.go`, `cli/eachlines.go` | A fan-out's result: by output, by line (masking only a full timestamp and a number in a process-id position; a line that would read as the view's own grammar quoted), or one machine's plain form; the queue wait; exit 1 for a failure, 3 for "did not run everywhere". `execOptions.plan` lets the front door's list stand for the plan; `guestRunFn` is the test seam of a guest command. |
| `cli/front.go` | The front door's grammar and verbs: the target grammar (`parseTargets`; an answer handle's machines taken literally), the caller's identity and its auto sessions (bound on this client when opened; only bound sessions are reused or swept), `ask`, `run` (the change guard), `gc`. |
| `cli/frontresolve.go` | The one list: `frontResolve` routes each host to the session this client bound for it and resolves its guests against its own guest list (`frontGuestsFn`); `frontCollect` takes the census of the list (`frontCensusFn`; full on a first look, else narrowed to `collectFor`'s parts; either is saved and recorded, a narrowed one with its parts (`frontRecord.Collected`) and never as a baseline; a proof's collections (`collectProof`) are not saved) and maps each session to its census root (`census.Fleet.RootOf`); `cutTo` / `frontAnswers` answer over the list and name every machine of it not read, with why; the caller's saved censuses and baselines (`front-<caller>.json`, stale after a change); `runOnList` / `fanPlan` run on the list and report what cannot run. |
| `cli/inventory.go` | `--collect` (hidden, refused outside the staged `--self` run and the front door): a census narrowed to some parts, run by this build's collectors in the caller's session; `applyCollect` / `trimCensus` (`trimOwn` for one machine's own parts: a host that is not a target keeps only its domain list) cut the record to those parts and say so (`collected=`, `+collect=` in `reach=`, `collected` on each machine). The in-process selector is `daemon.CensusOpts.Areas`, which no request sets. |
| `cli/handles.go`, `cli/fill.go` | Handles: records of what an output printed (`~/.hauntty/census/handles.json`, numbered under a lock, bound to the caller; a file that is not a store is refused and never written over: `readHandleStore`); `hauntty fill` (fails closed, writes through a temporary file and a rename; with targets, answers the template's `{{ask: …}}` about the list); the `.md` forms. |
| `cli/proof.go` | `run --change --verify` (the query collected on the list before and after, transitions grouped, every machine not verified named with why, named `[c1]`), `hauntty baseline` and `hauntty changed` (a full census of the targets diffed with the caller's first one by `--diff`'s code). |
| `cli/ensure.go` | `hauntty ensure`: the plan (a narrowed census for the cohort, the check on every machine, recorded as an answer with `handleRecord.Plan`), `--rehearse` (kept in `ensure/rehearsals-<caller>.json`), `--yes` (refused without a standing rehearsal per cohort; the canary of each cohort, then waves; `finishProof` records `[cN]` with `changeRecord.Converge`). Experimental, as `cli/undo.go` is. Waves are pinned by `TestEveryCohortsCanaryGoesAloneFirst`, `TestAnUnreadCanaryStopsTheRollout`, `TestAnUnverifiedMachineStopsTheNextWave` and, for what `--max-fail` never allows (`waveRun.halt`), `TestMaxFailToleratesNoCanaryAndNoUnknown`. |
| `cli/changes.go` | The change record, `~/.hauntty/changes/<change id>/`, from which an undo works: `changeStore` (`newChange`, `openChange`, `changesNamed`), one file per machine written and synced before the machine is touched (`writeDurable`), read only when it is the account's own (`readPrivate`), one call at a time (`tryLock`); which machines an undo looks at (`changeStore.undoable`: `mayDiffer`, and `landLater`, those that were unknown once); and what an interrupt does (`ensureSignals`, `stopper`). Pinned by `TestAClientThatDiesLeavesARecordAnUndoCanUse`, `TestAClientThatDiesInTheWavesCensusLeavesTheStateAfter`, `TestAMachineThatWasUnknownCanBeUndoneAgain`, `TestAMachineIsNotTouchedWithoutItsRecord`, `TestUndoRefusesARecordItCannotTrust` and `TestASignalStopsBeforeTheNextMachine`. |
| `cli/ensure_spec.go`, `cli/ensure_recipes.go` | The change spec format (`parseSpec`, `ensureSpec.validate`, `ensureSpec.digest`), the flags as a spec (`flagSpec`), and the recipe table (`recipes`, `writeRecipeCard`): each recipe builds a spec. |
| `cli/ensure_steps.go`, `cli/ensure_io.go` | The steps on one machine (`converger.converge`, `rehearse`, `undo`, `leftAsFound`) and what they ask of it (`ensureIO`: run, read, write, the agent's ssh calls; `realEnsureIO` through sessions, push/pull and guest-*; `ensureIOFn` is the test seam). A file at one moment is a `fileState`, and every comparison of one goes through `fileState.differs`: bytes, owner, group, mode, symlink. `notWritable` makes a file that could not be kept, or was not looked at, `cannot` before any write (`TestAHostFileTheAccountCannotKeepIsCannot`, `TestAPathNobodyLookedAtIsNotWritten`). `undone` is said only after `leftAsFound` (`TestAnUndoThatRestoresNothingIsNotUndone`, `TestAFailedApplyNothingCanJudgeIsNotUndone`), and a step that may still be running makes the machine `unknown`, with no undo started (`TestAGuestStepPastItsDeadlineIsUnknown`, `TestAWriteWithoutAnAnswerIsUnknown`). `stepOf` makes a step's result of a row: one with no exit code is no result (`TestAStepWithNoResult`, `TestACheckThatNeverRanIsNoAnswer`), and may still run unless the daemon says it never did (`protocol.SaysNeverRan`, `TestAHostStepWithNoExitCodeMayRunUnlessItNeverDid`). `captureCommand` ends a captured state with a mark, so that its last bytes are known and a cut one is not a state (`TestACapturedStateIsItsBytes`). `converger.look` is the first check with the ids of a wanted owner (`ownerCommand`), which go with the write (`fileState.give`, `TestTheWantedOwnerTravelsWithTheWrite`). An undo skips the reload only in the run that made the change, where neither an apply nor the reload was sent (`TestAnUndoInTheSameRunSkipsAReloadNobodyNeeds`, `TestAnUndoReloadsAfterAnApplyThatWasSent`, `TestALaterUndoAlwaysReloads`). An undo in the same run compares a state that was captured after the change before it restores (`converger.changedSince`, `TestAnEditDuringTheVerifyCensusIsNotOverwritten`). |
| `cli/undo.go` | `hauntty undo` by `{{cN}}` or change id: the undo from the change record (`converger.undoLater`), a plan unless `--yes`. Nothing is restored on a machine edited since (`TestUndoLeavesAFileChangedSince`, `TestUndoLeavesAStateChangedSince`); where there is no recorded state to compare with (`ensureSpec.uncompared`), the plan and the result say so (`TestAnUndoThatCannotCompareSaysSo`). A machine that is undone and was unknown once is only compared (`converger.lookAgain`, for the plan `undoOptions.look`), and taken back again only with `--again` (`TestAnUndoneMachineIsTakenBackAgainOnlyWhenAsked`, `TestAMachineThatDiffersAfterAnUndoStopsNothing`). |
| `cli/profile.go`, `cli/harness.go`, `cli/agentout.go` | Who is calling, decided once (the variables an agent harness sets are one table, `harnessVars`, which the contract's table equals); the agent profile's outputs: lines under contract, bounded, written once whatever stdout is, and a `next:` line that keeps the call's scope. |
| `cli/hook.go` | The gate's verb, `hauntty hook claude`: one JSON event in on stdin, at most one answer out in the harness's own hook format (a refusal, text added beside the command's result, or nothing), on the PreToolUse event for a `Bash` command and on the SessionStart event for a compaction or a clear. It does not rewrite the command, exits 0, writes nothing on stderr, makes no network call; it fails open (unreadable or oversized stdin, a line it cannot split, an unwritable state directory, an internal error: no answer and one `error` row), and a call with no `session_id` still gets refusals and notes, only no brief. `--print-settings` prints the settings stanza and reads nothing; no harness configuration is ever written, and `hook claude` is the only adapter built. Pinned by `TestTheHookFailsOpen` and `TestTheGateLogHoldsNoCommandText`. |
| `cli/gaterules.go` | What one command line decides: `judgeCommand` splits it, finds its hauntty calls (`gateCallsOf`: written as a command of this shell, under an output-condensing wrapper, or as the program `xargs` runs) and refuses in the order wrap, json, filter, redirect, the whole line that holds the call. `gateExemptVerbs` are the verbs a filter or a redirect is allowed for (the documents and the verbs that print remote raw material), `--help` on any call joins them. A refusal's three lines are the rule as the brief states it (`briefRule`, the prefix in `gateRulePrefix`), the pipeline as written, and the call to run; what the text cannot decide is one of `gateNotes` (a loop of this shell or `xargs`, a remote command that loops, an `ask` on targets `askedRecently` says this caller asked within `fanMaxAgeDefault`). Pinned by `TestTheGateRefusesWhatTheBriefForbids`, `TestTheGateNotesWhatItCannotDecide` and `TestEveryRuleTheGateQuotesIsALineOfTheBrief`. |
| `cli/shellsplit.go` | `splitShell`: one line of shell text into its simple commands, pipelines, redirections and the compounds around them, by the shell's own rules for quotes, here-document bodies, escapes, substitutions, reserved words and loops, so what the gate reads as a command is what the shell would run. Pure: it runs nothing, and a line it cannot split with certainty is an error the gate answers to by saying nothing. `FuzzSplitShell` holds that a line either splits or is refused whole. Pinned by `TestTheSplitterReadsCommandsAsAShellDoes`. |
| `cli/gatestate.go` | What the gate remembers between one call and the next, in the client's state directory: `claimBrief` says whether this harness session is being given the brief (one empty `gate/<digest>.brief`, created with `O_EXCL`, so of two racing calls one is the first), `forgetBrief` removes that record when the context is compacted or cleared, `pruneGateRecords` drops the records older than `gateRecordMaxAge` (called by `hauntty clean`), and `logGate` appends one `gateRow` to `gate.jsonl` with one write, so a line either is in the log whole or is not in it. No row holds the command, its arguments or a target. Pinned by `TestTheGateLogHoldsNoCommandText`, `TestGateRowsAreOneLineEachWithKeysInOrder` and `TestTheBriefRecordIsClaimedOncePerSession`. |

Tests: where a command runs and whose session is used are held in
`cli/fantargets_test.go` and `cli/front_targets_test.go`, that nothing
unread reads as clean in `census/ask_test.go` and `census/diff_test.go`;
`cli/proof_test.go`, `cli/front_test.go`,
`cli/front_targets_test.go` (over `cli/frontharness_test.go`, a fleet of
scripted daemons whose guest lists, censuses and guest commands the test
sets), `cli/fill_test.go`, `census/ask_property_test.go` (every answer
against a brute force over the flat lines), `census/class_test.go`,
`census/agree_test.go`; `internal/daemon/inventory_areas_test.go` holds the
collectors a narrowed census runs. `cli/ensure_test.go` drives plan,
rehearsal, roll-out, proof and undo on that fleet with the machines' files
and state in `cli/ensure_fake_test.go`, every refusal
(`TestEnsureRefusals`), and a property test that a rehearsal leaves its
machine byte-identical wherever it fails
(`TestEnsureRehearsalLeavesTheMachineByteIdentical`);
`cli/ensure_files_test.go` holds what a change may do to a file's owner,
group and mode, and to a symlink;
`cli/changes_test.go` holds the change record and `cli/ensure_waves_test.go`
the order of a roll-out;
`cli/ensure_recipes_sh_test.go` runs the recipes' shell with `/bin/sh`, and
`dash` where there is one, against a directory that stands for the machine;
`daemon/guest_sshkeys_test.go` drives `guest-ssh-keys` against the
stand-in agent, which models the three ssh calls.

## The census data contract

`census/contract.go` (the registry), `census/contractdoc.go` (the
document), `census/schema.go` (the JSON Schemas).
[ADR-0009](adr/0009-census-data-contract.md).

`kinds` is the single source for the flat and by-fact formats. Per
line kind (`machine`, `health`, `gpu`, `gpu-mig`, `vm`, `ctr`, `svc`,
`port`, `unit`, `pkg`, `kerr`, `blind`, and the comment lines `hauntty` and
`totals`) it lists the positional tokens and the fields: type, unit, enum
values (closed, or `Open`), class (`identity`, `stable`, `volatile`), how
`--by-fact` treats the field (`Fact`), and whether it may be folded
(`NoWild`).

Everything reads it: the writer orders fields by it, the parser takes
positional counts from it and skips a kind it does not know
(`errUnknownKind`), the diff takes identity and volatility from it, the
validators check lines against it, and `ContractDoc` renders
[census-contract.md](census-contract.md) from it, with the numbers it
states about the client's fan-out views, output budget and handles passed
in by the client (`ContractParams`, `cli/guide.go thisContract`). `hauntty inventory
--contract` prints that text from the running build; `--schema` prints the
schemas, generated by reflection over the marshalled types.

To add a field:

1. Add it to the registry after the kind's existing fields.
2. Set it in the writer.
3. Run `go test ./internal/census ./internal/cli -run
   'TestContract|TestSchemas|TestGolden' -update`.
4. Review the diff of `docs/census-contract.md`, `docs/schema/` and
   `internal/census/testdata/contract/` in the same commit.

The tests fail on a stale generated file, on a line the registry does not
describe, on a field out of order, on an enum value the build writes and
does not list, on a `--json` output that does not validate, and on a saved
census of an earlier format that no longer loads.

Within `v1` the registry only grows. Renaming, removing, reordering
positional tokens or closing an open enum is `v2` and a changelog entry.

## Names, versions and upgrade

`daemon/names.go`, `daemon/version.go`, `cli/upgrade.go`,
`cli/upgrade_sessions.go`.

- `names.go` generates session names and holds the name rule
  (`ValidateName`): unique per daemon, never shaped like a session ID.
- A daemon reports `daemon_version` in `list`, so a client sees when the
  running daemon is older than the deployed binary.
- `hauntty upgrade` prints a plan; `--yes` executes it. `upgradeDaemon`
  (shared with `connect --upgrade`) snapshots the daemon's `list` just
  before the kill, bootstraps with the old primary's name, spawns each
  other named session under its name, and runs `cd -- '<cwd>'` in each.
- The names this client bound through the old daemon's socket are bound
  to the re-created sessions (`moveBindings`); a name that was not bound
  before is not bound after.
- Environment, shell state, background jobs, session IDs and sequence
  numbers are not preserved; the plan and `--json` say so (`not_preserved`).
  A working directory that no longer exists is `cwd_restored: false`. A
  session without a name is `sessions_not_restored`.
- A session running a command makes `--yes` refuse that host
  (`session_running`) unless `--force` is given.
- The kill sends `stop_daemon`, which the daemon requires to end a primary
  beside other sessions. With no local forward, `upgradeViaRemoteCLI` takes
  the snapshot from the remote `list` output and stops the daemon with
  `kill <primary> --daemon`.
- `bootstrapHost`, `stopRemoteDaemon`, `probeRemote` and `reapAfterKill`
  are function variables. `cli/upgrade_test.go` drives real daemons as
  subprocesses of the test binary.

## The embedded guides

`cli/guide.go`, `cli/guide_brief.md`, `cli/guide_contract.md`,
`docs/agent-guide.md`, `cli/guide_local.go`.

- `hauntty guide` prints the brief; `--contract` prints every rule;
  `--full` prints `docs/agent-guide.md`. `main.go` embeds that file, because
  an embed pattern cannot leave its package directory, and assigns it to
  `cli.FullGuide`.
- `cli/guide_test.go` holds the rendered brief, with a release's version
  string, to `briefLimit` bytes and to a list of required terms, and the
  sizes that the help and the agent guide's table state to within 3% of
  what is printed.
- `cli/guide_flow_test.go` holds the brief's rules: each names only flags,
  fields, lines and verbs of this build
  (`TestBriefRulesAreConsistentWithTheBuild`); each is stated in the same
  words in the contract (once), the agent guide and `AGENTS.md`, and no
  capitalised NEVER, ALWAYS or DO NOT stands outside them
  (`TestTheBriefRulesAreTheSameWordsEverywhere`); and the flow it teaches
  runs end to end with its own forms on the fake fleet
  (`TestTheBriefAloneCarriesAnAuditAndAVerifiedChange`).
- `cli/teach.go` prints a note when a rule of the brief is broken where the
  tool can see it: `noteAskAgain` (an `ask` that collects targets the
  caller's previous ask collected less than `askAgainWindow` ago),
  `noteChange` (`run --change` without `--verify`, or on typed machines
  that one of the caller's answers names, `answerNaming`), `noteGuestLoop`
  (a command that loops over items, `guestLoopRE`, in guests, one of which
  took `guestLoopSlow` or more). One line on stderr each, at most once per
  call (`teach`), never in the script profile; nothing is refused. Pinned
  by `TestANoteNamesTheRuleWhereItIsBroken` and
  `TestNoNoteInTheScriptProfile`.
- Printing any form calls `noteGuideRead`, which writes the time to
  `~/.hauntty/guide-read`, and so does the harness gate when it delivers the
  brief (`runHook`, `cli/hook.go`). `guideOffer` (`cli/connectfirst.go`) ends an
  agent-profile command with an offer of the guide unless that stamp, or
  `guide-offered`, which the offer itself writes, is less than an hour old.
- All three forms append `~/.hauntty/guide.local.md` when it exists, under a
  heading that names the file. It is accepted only as a regular file, not a
  symlink, owned by the calling account, not writable by group or others,
  of at most 16 KiB (`guideLocalMax`), checked on the open descriptor.
  Otherwise the reason goes to stderr and the guide is printed without it.
- A change to anything an agent can observe changes `guide_contract.md`,
  and `guide_brief.md` if it is first-turn material, in the same commit.
