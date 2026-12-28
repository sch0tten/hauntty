# Architecture

hauntty is one binary that plays two roles. On the operator's machine it is a
client. On each remote host it is a daemon that owns shell sessions. The two
talk line-delimited JSON over a Unix socket that SSH forwards.

![The client on the operator's machine, the SSH connection that forwards the
daemon's socket and holds the lease, and the daemon on the remote host with
its sessions, monitor, lease table, census collectors and libvirt
connection.](assets/architecture.svg)

This document says how the parts fit. The rest is elsewhere:

| Question | Document |
|---|---|
| Which file holds what, and what must change together | [components.md](components.md) |
| The wire format and every operation | [protocol.md](protocol.md) |
| What the CLI prints with `--json` | [json-output.md](json-output.md) |
| The census: schema, line formats, guest scope | [census.md](census.md) |
| Design decisions and their consequences | [adr/](adr/README.md) |
| The trust model and its known gaps | [SECURITY.md](../SECURITY.md) |

## Packages

| Package | Role |
|---|---|
| `internal/protocol` | Request and response types, the codec (one JSON object per line), [size limits](protocol.md#size-limits-and-framing), the socket dial that checks the owner of the name and the account of the listener, the socket's well-known name, and the census vocabulary both sides apply: the values a census field takes, the name rules of a census request, and what is derived from a census (visibility) |
| `internal/daemon` | Everything that runs on the remote host |
| `internal/sshx` | Deploying the binary, starting the daemon, forwarding its socket; all through the system `ssh` and `scp`, so the operator's SSH configuration applies |
| `internal/cli` | The CLI, the client's record of what it bound and session resolution through it, fan-out over several hosts and guests, saving and loading censuses, and the agent contract embedded in the binary |
| `internal/census` | What the client reads from a census: the flat, by-fact, summary and class views, the diff, answers to `--ask`, agreements, and the contract registry from which the contract document and the JSON Schemas are generated. Functions of a census and explicit options; it reads no file and opens no socket |
| `internal/osguard` | The only place that signals a process the caller holds no handle for, lists processes to choose one, or removes or renames a file. In a test binary it refuses anything the test run did not create |
| `internal/testenv` | Imported by tests only: gives each test binary a private socket directory and `$HOME`, and confines it through `osguard`, so the suite never touches live sessions on the machine it runs on |
| `internal/redfish` | A server's BMC read over Redfish: a GET-only HTTPS client, a bounded walk of the resource tree, and the normalised inventory (`hauntty bmc`). It knows nothing of sessions or daemons |
| `internal/census/censustest` | Imported by tests only: the census fixtures, the golden-file comparison and the schema validator the tests of `census` and `cli` share |

All of them are internal: nothing here is a Go API. `osguard` and `protocol`
import no other package of the module (nor does `redfish`), `sshx` imports only those two,
`census` imports only `protocol`, where the census vocabulary it shares
with the collectors is defined, and only `cli` imports `census`. `daemon`
never imports `cli` or `census`. Nothing in `daemon` exits the process: the
daemon ends by returning from `Start`. Each package's `doc.go` states what
it must never do.
`main.go` at the module root embeds `docs/agent-guide.md`, receives the
version stamp and hands over to `internal/cli`.

## Connecting

`hauntty connect user@host`:

1. asks the host for its platform (`uname -sm`) and picks the matching
   binary from beside the client;
2. compares version lines and, if they differ, copies the binary into a
   `mktemp` directory on the host and renames it over `/tmp/hauntty` (a
   rename is legal over a running executable; a truncating write is not);
3. reuses the host's running daemon if there is one, otherwise starts one
   under `/bin/sh` with `nohup`, as `hauntty daemon --foreground --base-dir
   ~/.hauntty` (`--foreground`: the `nohup` already detaches it; without the
   flag the daemon starts a copy of itself in the background and returns),
   with `--name` when `connect` was given one, and `--resident-inventory`
   when `connect` or `upgrade` was given that (off otherwise: on a
   hypervisor the daemon then reads libvirt every `--resident-interval`,
   60 s by default, with no request in flight:
   [the resident inventory](security-model.md#the-resident-inventory));
   `--orphan-grace` (5m by default, `0` = never) is the wait of
   [Leases](#leases). Nobody needs to run `hauntty daemon` by hand;
4. asks the host for the path of the daemon's own socket,
   `~/.hauntty/<sid>/hauntty.sock`, and refuses the session ID unless the
   socket and the two directories above it belong to the account and others
   cannot write them;
5. starts an `ssh` forwarder from the local `/tmp/hauntty-<sid>.sock` to that
   socket; the forwarder's remote command is `hauntty lease <sid>`.
   `connect` proves the forward with one real request before reporting
   success.

Every remote invocation of the binary runs behind a shell check that the
path exists and is a regular file owned by the connecting account that no
one else can write, in a directory where no one else can replace it. Why
each check is there is in
[security model](security-model.md#other-local-users-and-tmp).

A deployed binary does not replace a running daemon's code. The daemon keeps
executing what it started with until `hauntty upgrade` or `connect
--upgrade` restarts it, which ends that host's sessions and re-creates them
by name and working directory. A restart is therefore never implicit. Where
a newer client needs a read-only query that an older daemon lacks
(`inventory`, `kernel`), it runs its own build on the host as an ordinary
command in the caller's session instead
([ADR-0005](adr/0005-staged-binaries.md)).

## Addressing a session

Every verb takes a session ref: a session ID, a session name, or a host.
A ref resolves only where this client bound it. The client keeps a record,
`~/.hauntty/targets.json`, of what it established itself: for each
forwarded socket, the SSH target typed for it and the names and spawned
session IDs created or adopted through it. A ref is matched against that
record in order of precedence: an exact ID, then an exact name, then a
host, which is the typed target or its host part and means the primary
session of that socket. The daemon behind the
recorded socket is then asked only whether the session is still there.
More than one match in the winning tier is refused as ambiguous.

What a daemon reports about itself never selects a session. A name some
daemon reports and this client never bound is refused (`unbound_ref`), so
is the host name a daemon reports, also for that daemon (the message names
the typed target and the socket's ID, which do reach it), and
so is everything but a socket's own session ID when the record is not a
file of the calling account. What a daemon can still choose is in
[security model](security-model.md#what-a-client-trusts-from-a-daemon).

Sessions exist only on hosts reached over SSH. `hauntty guest …` is a
separate group of verbs because it is a different contract: a bounded
request and response in a libvirt guest, with no working directory, no
environment and no sequence number. On a guest verb `-s` names a session on
the hypervisor and `--vm` names the guest.

## Sessions

A session is a PTY with a bash started `--norc --noprofile`. The daemon
sources a wrapper function into it and waits for a readiness token before the
first command, so a loaded host cannot turn a command into `command not
found`. A daemon holds up to 16 sessions; the first is the primary, the rest
are spawned. Each has its own directory, environment and records, and a name
(`spectral-willow`, or one given with `--name`) that is unique in its daemon
and never shaped like a session ID.

The primary session is the daemon: when it is killed the daemon shuts down
and every session on that host ends. A spawned session ends alone.

### Running a command

1. The daemon writes the command text to `cmd.N.pending` (mode 0600) and, if
   there is a stdin payload, `cmd.N.stdin`; then types one line into the PTY:
   `__hauntty_exec N <mode>`.
2. The wrapper makes `cmd.N/`, copies the pending file to `cmd.N/cmdline`,
   and runs the command text in a function of its own, in the session shell
   or, for `--script`, in a subshell, so a script's `exit` ends only the
   subshell. The command's stdout and stderr are redirections of that one
   call, appending to `cmd.N/stdout` and `cmd.N/stderr`; bash undoes them
   when the call returns and also when it is interrupted. The shell's own
   descriptors are never pointed at a record. A stdin payload is the
   command's fd 0, and its file is removed before the command starts, so it
   is reachable only through that descriptor.
3. When the command returns, the wrapper writes `cmd.N/cwd`, opens the
   shell's stdin, stdout and stderr on its controlling terminal again, copies
   the captured output to the terminal (unless the output is to be masked),
   then writes the exit code beside `cmd.N/rc` and renames it into place.
   If the shell abandons the line instead (a deadline interrupts it), the
   wrapper's prompt hook, run from `PROMPT_COMMAND` before the next prompt,
   writes `cwd` and `rc` for it: the exit code the deadline left in
   `cmd.N/stop`, or else the status bash gives the abandoned line.

Every name the wrapper uses starts with `__hauntty_`, so a command's own
variables (`rc`, `cmd`) survive it, and a `return` in a command is that
command's exit code.

**Completion is the existence of `cmd.N/rc`.** Because `cwd` is written
first and `rc` appears atomically, a reader that sees an exit code has a
working directory and a complete number. Nothing is inferred from terminal
output.

### Monitoring

One goroutine per running command polls for the `rc` file: every 50 ms for
the first second, then every 100 ms. `/proc` is sampled separately, once a
second, to answer "what is it doing", and a status message goes to the
client every 3 s:

- The daemon reads the session shell's `tpgid`, the terminal's foreground
  process group. If it is the shell's own group, the shell holds the
  terminal (prompt, or a builtin such as `read`). If it is another group, a
  foreground command runs there, and only that group's processes are sampled
  for state, CPU and I/O.
- Jobs started with `&` live in other groups. They are reported as
  `background_pids` and never mistaken for the foreground command.
  `hauntty wait --pid N` blocks on one of them.
- A foreground process is reported as `waiting_input` only on proof that it
  is blocked in a read of its controlling terminal: the system call one of
  its threads is blocked in (`/proc/<pid>/task/<tid>/syscall`) is `read`,
  `readv` or `splice`, on a descriptor that is the terminal (`/proc/<pid>/fd/<n>`). The
  kernel shows that file only to a reader allowed to trace the process. A
  process of another user (`sudo`, `su`), or one that is not dumpable, is
  therefore reported as `unknown`, with a `state_reason` that says what
  could not be read. A program that waits with `select` or `poll` before it
  reads (readline) is `idle`.
- The shell itself sleeping in a terminal read, with no exit code for the
  command yet, is a builtin waiting for input. That is reported only after
  two consecutive samples, so a momentary gap between two commands is not
  taken for a prompt.

Commands on one session run in order. A second command sent to a busy
session is refused unless the caller asked to queue; a queued command's
monitor does not sample until the commands ahead of it are done. The busy
check and the command's place in the session are taken in one step, under
the session's lock.

### Deadlines and recovery

Every command has a hard deadline (10 minutes unless `-t` says otherwise).
At the deadline the daemon ends the command line, not only the process in
its foreground: an inline command runs in the session shell, which would
otherwise go on with the next statement of the same line. In order
(`internal/daemon/stop.go`):

1. The session shell is frozen (SIGSTOP), so no statement can start.
2. With the shell still, the daemon reads what it was running: the
   terminal's foreground group, or the shell's own group when a builtin
   (`read`, a loop of builtins) holds the terminal. A command the shell had
   not reached is withdrawn; a line the wrapper had already finished is left
   to the wrapper.
3. The forks of the session shell in that group (a subshell, a pipeline's
   loop, a command substitution, the subshell of `--script`) are killed at
   once, since they carry the rest of the line and a TERM trap in one of
   them would run it. The other processes get SIGTERM, then SIGKILL after
   5 s: the grace lets `sudo` relay the signal to its command.
4. The exit code that says how the line ended goes to `cmd.N/stop`: 143
   when SIGTERM ended what ran, 137 when something had to be killed, 130
   when nothing but the shell itself was running.
5. The shell gets SIGINT and is thawed. An interactive bash that receives
   SIGINT abandons the whole line, the wrapper included, and before its
   next prompt runs the wrapper's prompt hook (`PROMPT_COMMAND`), which
   writes the shell's real `cwd` and that exit code into the record.

The session keeps its shell, with the directory and environment the line
had given it up to the stop. Nothing is typed into the terminal, so a
command queued behind runs in its turn. A job the line started in the
background (`&`) has a process group of its own and keeps running; the
result names it in `background_pids`. In a `--script` subshell `&` jobs
share the subshell's group and end with it.

A line that sets its own trap on SIGINT in the session shell takes the
interrupt over: bash runs the trap and goes on with the line. The wrapper
then reaches its end, finds `cmd.N/stop`, records `cmd.N/went-on` and the
last statement's exit code, and the result says the line went on after the
deadline. A shell that has not closed the record 5 s after the stop is
replaced (rc -1, its directory and environment lost), which ends whatever
it was still running. The daemon never types `exit` into a session shell.
A command still queued at its deadline is withdrawn without touching the
command ahead of it.

On several machines the client chooses the default. `hauntty run
--read-only` on more than one machine gives each machine 20 seconds, so
that one machine that does not answer cannot hold every other machine's
answer for 10 minutes; one machine, `run --change` and `exec --each` keep
the 10-minute default, and `-t` always wins (`internal/cli/deadline.go`). A
command that a daemon runs in a guest over the agent has no session and no
process group on the daemon's side: at its deadline the daemon stops
waiting for the agent and answers that the command did not finish, and
sends nothing to stop it, so the command keeps running in the guest, as
root. The row is `timed_out` either way, and the call's text says which of
the two became of the command. A command whose output comes back compressed
([below](#guests)) behaves the same at its deadline: the same answer, and
the wrapper is left running with the command.

Shell death is the shell process exiting, observed by a goroutine waiting on
it, never a `/proc` reading. When it happens (a command ran `exit`, for
instance) the session starts a new PTY and bash under the same ID and
reports that its directory and environment were reset. A session that was
killed never restarts.

## Leases

A session should not outlive the client that can reach it. The forwarder's
remote command, `hauntty lease`, holds one connection to the daemon for as
long as the SSH link lives and writes a heartbeat to its stdout every 20 s,
so a dead link closes the channel and ends the holder. A daemon with no
lease and no client activity (a request to a session, or one that runs or
writes something in a guest) for the orphan grace
([protocol.md, Leases](protocol.md#leases)) reaps its sessions and exits,
except while a command is still running. A daemon starts in that state, so
a bootstrap that never completes leaves nothing behind
([ADR-0004](adr/0004-client-leases.md)).

## Records

On the remote host, under the account the daemon runs as:

```
~/.hauntty/                    0700
├── hauntty.log                daemon log
├── corpus.jsonl               one JSON line per command that ended, however it ended, all sessions
├── boot.out                   output of the last daemon start
└── <sid>/                     0700
    ├── hauntty.sock           the daemon's socket (0600), in the primary session's directory only;
    │                          the far end of the forward; /tmp/hauntty-<sid>.sock links to it
    ├── hauntty.pid            the session shell's process ID
    ├── session.log            command history of this session
    ├── .hauntty_wrapper.sh    the wrapper function (0600)
    ├── .wrapper_ready         the token the shell writes once it has sourced the wrapper
    ├── cmd.N.pending          command text until the wrapper has read it (0600)
    ├── cmd.N.stdin            stdin payload until the wrapper has opened it (0600)
    └── cmd.N/
        ├── cmdline  stdout  stderr  cwd
        ├── stop               the exit code a deadline chose (143, 137, 130), when one stopped it
        ├── went-on            present when the line went on after its deadline (its own SIGINT trap)
        └── rc                 its existence means the command is done
```

The session shell creates `cmd.N/` and the files in it under the account's
own umask; the 0700 directories above them are what restricts access.

Names outside that directory:

| Where | Path | What |
|---|---|---|
| remote host | `/tmp/hauntty` | the binary `connect` deploys |
| remote host | `/tmp/hauntty-<sid>.sock` | symlink to the primary session's socket, by which `list` and `kill`, run on the host, find the daemon; the forward does not use it |
| remote host | `/tmp/hauntty-staged-<uid>-<version>-<sha8>` | a newer client's build, staged for one query ([ADR-0005](adr/0005-staged-binaries.md)) |
| remote host | `/tmp/hauntty-stage.*` | the private directory a deploy copies through; removed when the deploy ends, left only if it is cut off |
| guest | `/tmp/hauntty-agent` | the binary `guest deploy` writes, when asked |
| operator's machine | `/tmp/hauntty-<sid>.sock` | the local end of the forward |
| operator's machine | `~/.hauntty/targets.json` | session ID to SSH target |
| operator's machine | `~/.hauntty/census/<label>/` | saved censuses (directories 0700, files 0600, newest 50) |
| operator's machine | `~/.hauntty/changes/<change id>/` | the record of one `ensure` roll-out or rehearsal: the previous bytes of each file and the captured state, which `hauntty undo` works from (directories 0700, files 0600; never removed by hauntty) |
| operator's machine | `~/.hauntty/census/ensure/` | the change specs of `ensure`, by digest, and each caller's rehearsals |
| operator's machine | `~/.hauntty/guide.local.md` | a site's own addendum to the embedded guide, if the operator wrote one |
| operator's machine | `~/.hauntty/guide-read`, `guide-offered`, `skew-*` | timestamps: when a guide was last printed or the harness gate last delivered the brief, when it was last offered, and when a version-skew note was last printed for a caller and host; each holds back a repeat for an hour |
| operator's machine | `~/.hauntty/gate.jsonl` | the harness gate's log (0600): one line per refusal, note, brief delivered, brief forgotten or failure; it holds no command text |
| operator's machine | `~/.hauntty/gate/` | one empty record (0600 in a 0700 directory) per harness session that was given the brief, named by a digest of its session id; `hauntty clean` removes those older than a week |

Every command that ends gets a line in `session.log` and in `corpus.jsonl`.
A command that ended without an exit code of its own (a withdrawal while
queued, a shell that exited or was replaced, a deadline that had to replace
the shell, a command the shell never ran, a session that ended) gets `rc`
-1 in its record, and both lines say how it ended (`ended`). A command
stopped at its deadline has the exit code the stop chose (143, 137, 130)
and `ended: timed_out`.

Output is read back as a stream, by line offset and limit. No path in the
daemon reads a record whole.

`cmd.N/stdout` and `stderr` hold what the command's processes wrote, and
that includes what bash writes in a child it forks for the command before
the child runs it. One such line can appear on a loaded macOS host. The
session shell runs with job control: each job's first process puts itself
in a process group of its own while bash does the same from the parent,
and the macOS kernel now and then refuses the child's call when the two
race. bash 3.2 then prints `bash: child setpgid (N to N): Operation not
permitted` on the child's stderr, which is the record, and the line counts
in `stderr_lines`. The line is bash's, not the command's; the daemon leaves
the record as written, and the exit code is unaffected. Measured with every
core of a Mac busy, between one job in 500 and one in 6 000 printed it;
none did on an idle Mac, and Linux does not show it. In about one case in
ten of those the parent's call failed as well, and the job ran in
the shell's own process group: while it runs it reads `idle` with no
foreground process, and at its deadline the daemon signals that process on
its own (it is in the shell's group, which is not signalled as a whole) and
interrupts the shell.

When a command ran with a stdin payload or `--redact`, the daemon masks its
recorded output after the command ends and before it reports `done`, keeps
that output out of the PTY buffer, and refuses to serve it until the masks
are written. Masking reads the record as a stream and rewrites it in place,
on the same inode, so that a background job of the command that still holds
the file keeps appending after the masked text. What such a job writes after
the command has ended is not masked.

`push` and `pull` move small files over the same socket: written to a
temporary file in the destination directory and renamed, digest returned and
verified by the client, up to the
[transfer limit](protocol.md#size-limits-and-framing).

## The census

`hauntty inventory` asks a host what it runs. Each area has an ordered list
of sources and uses the first that answers:

| Area | Sources, in order |
|---|---|
| Containers | the runtime's API socket, its CLI, its CLI through `sudo -n`; other users' rootless podman through their socket or `su` |
| Virtual machines | libvirt's read-write socket, its read-only socket, `virsh`, `sudo -n virsh` |
| Ports | the socket table in `/proc`, plus `sudo -n ss -p` for process and unit attribution |
| Units, Kubernetes, packages, kernel log | `systemctl`, `crictl` or `kubectl`, the package database, `journalctl` or `dmesg` |

Two rules hold for every collector. **A source is detected by an artifact**
(a socket, a binary on `PATH`), never by running something that might
install itself. **Every probe records its source and status**, and the
census carries one summary, `visibility`, that says whether anything could
not be read. `inventory --self` runs the same collectors in-process with no
daemon, which is what a newer client runs, staged in the caller's session,
against an older daemon ([ADR-0002](adr/0002-footprint-inventory.md),
[ADR-0005](adr/0005-staged-binaries.md)).

## Guests

On a hypervisor the daemon also holds a libvirt connection (a pure-Go
implementation of the wire protocol; no C library, no `virsh`). Through it,
it drives each guest's qemu-guest-agent over virtio-serial: execute, read a
file, write a file, and a user's authorized keys through the agent's own
ssh calls where the guest's agent has them. This path carries no session,
only bounded requests and responses, and everything on it runs as root in
the guest.

`hauntty ensure` and `hauntty undo` (a stated change: plan, rehearsal,
roll-out, undo; experimental) are built on these paths and on the session's.
The client orchestrates the ops above (exec, push, pull, guest-exec,
guest-push, guest-pull, guest-ssh-keys); no daemon knows of a change. The
plan, the rehearsals and the change record are on the operator's machine,
and a machine's part of the record is on disk before that machine is
touched, so an undo does not need the call, or the client process, that made
the change.

Three rules there are safety, not style
([ADR-0003](adr/0003-guest-agent-transport.md)): file writes go in 64 KiB
chunks, half the measured size at which the agent stops answering for good;
every agent call has a bounded deadline of hauntty's own, never libvirt's
blocking one, so a wedged agent is a reported blind spot and not a hang; and
no command whose output is the answer reaches the agent without its output
bounded inside the guest (`MaxGuestReply`), because a reply past libvirt's
10 MiB agent buffer makes libvirt drop the domain's agent channel until it
reconnects. What an agent permits is read from the agent, never assumed.

A command's output comes back whole when it ends, inside one reply. The
commands that answer something (`guest exec`, a census, the collectors run
over the agent) run in a wrapper that cuts each stream in the guest at its
share of `MaxGuestReply` and says how much the command wrote, keeping the
command's exit code ([protocol.md, bounded replies](protocol.md#bounded-replies)).
Where the guest has gzip, the wrapper pipes the output through gzip before
the cut and the daemon unpacks it, so the bound counts compressed bytes;
what a reply may unpack to has its own bound, because a guest is not
trusted ([protocol.md, compressed replies](protocol.md#compressed-replies)).

## Out-of-band inventory

`hauntty bmc` reads a server from its baseboard management controller, not
from a daemon on it: the BMC answers whether the host is up, down or
lying. Package `redfish` walks the BMC's Redfish tree from the service root,
breadth first and one GET at a time (a BMC's web server is small), skipping
action targets, the schema store and the members of log-entry and signature
collections unless `--all` is given. It turns the resources into parts by
their `@odata.type`, never by a vendor's path names, and records every
resource it could not read as a blind spot.

The walk runs in the client's process, or, with `-s`, on that session's
host as a staged run (`bmc --self --json`), for a BMC network only that host
reaches. The account then travels as the staged command's stdin; no wire op
is added. Nothing is installed on a BMC, and nothing but GET is sent to it.
The system's UUID in the report is the SMBIOS UUID the host itself reports,
the key on which a BMC and a censused host are the same machine.

The client keeps each report it reads (`~/.hauntty/bmc/`), and `hauntty
ask` joins the newest report of each BMC to a censused machine at answer
time, in the client (package `census`, `Doc.JoinBMC`). The join is by the
hardware: the SMBIOS UUID, or a MAC the BMC reports for the host's NICs
among the MACs of the machine's physical NICs, both of which the census
records. Never by a name. A joined report gives that machine `bmc`, `hw`
and `fw` lines; nothing contacts a BMC during `ask`, and the daemon and the
wire are unchanged but for the two census fields.

## Concurrency

- The encoder serialises writes, so a command monitor and the request loop
  can share one connection.
- Session state (`seq`, `cwd`, liveness, the running set) is reached only
  through locked accessors; PTY writes have their own lock and survive a
  restart of the shell.
- External commands run with a deadline and a bound on how long their output
  is waited for after they are gone.
- A panic while serving one request closes that connection and is logged; it
  does not take the daemon, and every session with it, down.

The test suite runs under the race detector against a real bash on a PTY.

## Platforms

The daemon runs on Linux (amd64, arm64) and on macOS on Apple Silicon.
Process monitoring, health and the port census have a `/proc` implementation
and a Darwin one. macOS shows nothing of what a sleeping process is blocked
in, so a command blocked on input is not reported as waiting there; `health` has no pressure figures;
and the port census may be limited to the caller's own listeners. `hauntty
guide` lists what differs for the build that is running.

## Dependencies

`go.mod` requires seven modules directly. None needs cgo, and every release
binary is built with `CGO_ENABLED=0`.

| Module | Used for |
|---|---|
| `github.com/creack/pty` | allocating the PTY of each session |
| `github.com/spf13/cobra` | the command line |
| `github.com/spf13/pflag` | cobra's flag library; the options of a verb bind their flags to a `pflag.FlagSet` |
| `github.com/prometheus/procfs` | parsing `/proc` for `health` and the port census |
| `github.com/ebitengine/purego` | loading `libnvidia-ml.so` at run time for GPU telemetry, and `libSystem` on macOS for per-process resource use |
| `github.com/digitalocean/go-libvirt` | the libvirt wire protocol in pure Go: domains and guest-agent calls with no `libvirt-dev`, no C toolchain and no `virsh` |
| `golang.org/x/sys` | system calls the standard library does not wrap (`openat2`, `sysctl`, `uname`, the peer credentials of a unix socket, terminal modes) |

Loading the GPU library at run time is why the Linux binary links glibc
dynamically. The only requirement on a remote Linux host is therefore glibc:
a musl host is not supported. GPU telemetry is chosen at run time, the
driver's library first, then `nvidia-smi`, then none, and `hauntty
capabilities` reports which one a daemon uses.
[ADR-0003](adr/0003-guest-agent-transport.md) records why the libvirt
client is a wire-protocol implementation and what it added to the binary.
