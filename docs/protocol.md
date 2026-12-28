# Wire protocol

The hauntty client and daemon exchange line-delimited JSON over a Unix socket:
one request object per line, answered by one or more response objects, one per
line. This document specifies that protocol: the operations, the request and
response fields, the structures they carry, and the size limits.

Two companion documents cover what is built on it:

- [json-output.md](json-output.md): what the CLI prints with `--json`.
- [census.md](census.md): the census that `hauntty inventory` returns. Its
  result schema, guest scope and line formats.

The wire types are defined in `internal/protocol/messages.go` (the request,
the response and the ops) and, by subject, `census.go`, `guest.go`,
`health.go` and `kernel.go` beside it; the framing in
`internal/protocol/codec.go`. Every session-targeted operation accepts a `sid`
field; empty means the primary session, except on `kill`, which requires one.

The client and the daemon on a host can be different builds. What a client
does with a daemon older than itself is in one place,
[Compatibility with an older daemon](#compatibility-with-an-older-daemon).

## Contents

- [Command lifecycle](#command-lifecycle)
- [Gate lifecycle](#gate-lifecycle)
- [Operations](#operations)
- [Request fields](#request-fields)
- [Response fields](#response-fields)
- [The `list` reply](#the-list-reply)
- [Leases](#leases)
- [Exec, busy sessions and output masks](#exec-busy-sessions-and-output-masks)
- [Reading a long stream](#reading-a-long-stream)
- [File transfer: `push` and `pull`](#file-transfer-push-and-pull)
- [Host telemetry: `health` and `capabilities`](#host-telemetry-health-and-capabilities)
- [Guest-agent operations](#guest-agent-operations)
- [Size limits and framing](#size-limits-and-framing)
- [Session addressing](#session-addressing)
- [Process states](#process-states)
- [Compatibility with an older daemon](#compatibility-with-an-older-daemon)

## Command lifecycle

```
Client                          Daemon
  │                                │
  ├─ exec {cmd, sid} ────────────►│
  │◄──────────────── ack {seq} ───┤
  │                                │  ┌─ monitorCommand goroutine
  │◄──────────── status {state} ──┤  │  samples /proc every 1s
  │◄────── status {cpu,io_bytes} ─┤  │  sends status every 3s
  │◄───────── prompt {prompt} ────┤  │  if waiting_input detected
  │◄─ done {rc,cwd,background_pids}┤  └─ rc file appears
  │                                │
  ├─ read {seq, stream} ─────────►│
  │◄──────────── data {lines} ────┤
```

The command is done when its exit-code file exists. The monitor looks for
that file every 50 ms during the first second and every 100 ms after it;
`/proc` is sampled once a second from the second second on.

`exec` accepts `timeout_s`, a hard deadline per command, from 0 (the
default, 10 minutes) to 604800 (seven days); a value outside that range is
refused with `error_code: "usage"`. At the deadline the daemon ends the
whole command line: its processes are signalled (SIGTERM, then SIGKILL),
the session shell is interrupted so that no later statement of the line
runs, and the record's `rc` says how it was stopped (143, 137, 130;
[architecture](architecture.md#deadlines-and-recovery)). `done` and
`status` carry `background_pids`, the PIDs of the `&` jobs the command
left running; a deadline does not stop them. Gate on them with `wait`.

## Gate lifecycle

```
Client                          Daemon
  ├─ wait {wait_pid} ───────────►│  poll /proc/<pid> locally
  │◄──────────── done {state} ───┤  state="exited" when gone
  │                               │
  ├─ wait {seq} ────────────────►│  poll the command's rc file
  │◄────── done {seq, rc} ───────┤
  │                               │
  ├─ wait {wait_file} ──────────►│  poll the file (with wait_match: its new lines)
  │◄──── done {state, lines} ────┤  state="exists" or "matched"
```

The three gates are told apart by the request field that is set, checked in
this order: `wait_pid`, `wait_file`, `seq`. A request with none of them is an
`error`. A gate that reaches its deadline (`timeout_s`; absent = 10 minutes)
answers `status` with `state: "timeout"` and an `error` that says what was
still pending. It does not answer `done`. `wait {seq}` for a command number
the session has not issued answers `error` with `error_code: "no_such_seq"`.
`wait {wait_file}` opens only a regular file: a FIFO, a device or a socket
at the path is answered with `error` at once. A `wait` whose client closes
the connection ends there, not at its deadline.

## Operations

| Operation | Direction | Purpose |
|-----------|-----------|---------|
| `exec` | client → daemon | Execute a command in a session |
| `ack` | daemon → client | Confirm `exec`, return the seq number |
| `status` | daemon → client | Live status (state, CPU, I/O, elapsed) |
| `prompt` | daemon → client | The command waits for input |
| `done` | daemon → client | The command completed (rc, cwd, line counts) |
| `read` | client → daemon | Read stdout or stderr with offset and limit |
| `data` | daemon → client | Output lines |
| `peek` | client → daemon | Last N PTY lines and, while a command runs, the tail of its record ([Peek](#peek)) |
| `screen` | daemon → client | Reply to `peek`: the lines to print, ANSI sequences stripped |
| `poll` | client → daemon | Check whether command `seq` completed. Reply: `status` with `state` `done` (and `rc`) or `running` |
| `watch` | client → daemon | Spectate the live PTY stream. No JSON reply: after the request the connection carries raw PTY bytes until the client closes it. A command's output reaches the PTY when the command ends ([Peek](#peek)) |
| `spawn` | client → daemon | Create a new parallel session (at most 16 per daemon). Reply: `ok` with the new `sid` and `name` |
| `wait` | client → daemon | Block until a `pid` exits, a `seq` completes (the reply carries `stdout_lines`, `stderr_lines`, `cwd`), or a file exists or gains a line matching `wait_match` (`wait_file`; reply `state` `exists` or `matched`, the line in `lines`) |
| `list` | client → daemon | List all sessions (primary first, then by creation time). Reply: `sessions` |
| `sessions` | daemon → client | Reply to `list`: `sessions[]`, `daemon_version`, `machine_id`, `leases`, `orphaned_since`, `orphan_grace_s`, `resident_inventory`. See [The `list` reply](#the-list-reply) |
| `lease` | client → daemon | Hold a client lease for as long as this connection lives ([ADR-0004](adr/0004-client-leases.md)). Sent by `hauntty lease <sid>`, the ssh forwarder's remote command. One `ok` reply (with `leases`), then the connection stays open; its close drops the lease |
| `kill` | client → daemon | Kill a session. `sid` is required. Killing the primary session stops the daemon and every session with it. While other sessions live, the daemon refuses that (`error_code: "primary_has_sessions"`) unless the request sets `stop_daemon`, which `hauntty kill --daemon` sends |
| `input` | client → daemon | Write text to the session's PTY, as given. Reply: `ok` |
| `health` | client → daemon | Host load, PSI pressure, memory and GPU telemetry. Reply: `health`. See [Host telemetry](#host-telemetry-health-and-capabilities) |
| `capabilities` | client → daemon | What telemetry this daemon can provide. Reply: `capabilities` |
| `push` | client → daemon | Write a small file on the host (atomic; returns path, size, mode, sha256). Reply: `ok`. See [File transfer](#file-transfer-push-and-pull) |
| `pull` | client → daemon | Read a small file from the host (returns the contents and path, size, mode, sha256). Reply: `ok` |
| `inventory` | client → daemon | Take a census of the host: guests, containers, listening ports, units, each area with its source and status. Reply: `inventory`, carrying one [InventoryInfo](census.md#inventory-result-schema). With `nest_agent` the daemon also takes the census of guests through their guest agents. The op has no selector of parts: it always collects every part, and its reply has no `collected` (only a census narrowed in-process, `inventory --self --collect`, carries one) |
| `guest-list` | client → daemon | The host's libvirt domains with qemu-guest-agent reachability, the RPCs that agent will honour, and any hauntty already inside |
| `guest-exec` | client → daemon | One command inside a guest over its agent. It runs as root, keeps no state, and its output is bounded |
| `guest-deploy` | client → daemon | Write this daemon's own binary into a guest. Idempotent, sha256-guarded. An `inventory` with `nest_deploy` runs the same mechanics |
| `guest-push` | client → daemon | Write a file into a guest over its agent |
| `guest-pull` | client → daemon | Read a file out of a guest over its agent |
| `guest-ssh-keys` | client → daemon | A guest user's authorized keys through the agent's own `guest-ssh-{get,add,remove}-authorized-keys`, with no guest-exec and no guest-file-* |
| `ok` | daemon → client | Success reply of an op that has no reply op of its own: `spawn`, `kill`, `input`, `lease`, `push`, `pull`, `guest-push`, `guest-pull`, `guest-ssh-keys` |
| `error` | daemon → client | The request failed: `error` (text) and, for the failures a client branches on, `error_code`. An op this daemon does not know answers `error: "unknown op: <op>"`, which is how a client recognises a daemon older than the op |

`guest-deploy` and `guest-push` write a file inside a guest, `guest-ssh-keys`
with `ssh_action` add or remove has the agent rewrite a user's
`~/.ssh/authorized_keys`, and `guest-exec` runs whatever command it is
given. `guest-list`, `guest-pull` and an
`inventory` without `nest_deploy` place no file in a guest. When one of them
runs a hauntty found there, it runs a temporary root-private copy and
removes it afterwards ([GuestBin](#guestbin)).

## Request fields

One envelope, `Request`, carries every op. Empty and zero values are omitted
from the wire. A daemon ignores a field its op does not read, and a field its
build does not know. An older daemon never refuses a newer field, so a client
must not rely on one to enforce anything.

| Op | Request fields it reads | Reply |
|---|---|---|
| `exec` | `sid`, `cmd`, `seq`, `timeout_s`, `non_interactive`, `subshell`, `stdin`, `if_busy`, `redact`, `no_redact_stdin` | `ack`, then any number of `status` and at most one `prompt`, then `done` |
| `read` | `sid`, `seq`, `stream`, `offset`, `limit` | `data`; a stream longer than one response is answered in parts ([Reading a long stream](#reading-a-long-stream)) |
| `peek` | `sid`, `lines` | `screen` |
| `poll` | `sid`, `seq` | `status` |
| `wait` | `sid`, `timeout_s`, and one of `wait_pid`, `wait_file` (with or without `wait_match`), `seq` | `done`, or `status` with `state: "timeout"` |
| `watch` | `sid` | none: raw PTY bytes |
| `input` | `sid`, `input` | `ok` |
| `spawn` | `name` | `ok` with `sid`, `name` |
| `kill` | `sid` (required), `stop_daemon` | `ok` |
| `list` | none | `sessions` |
| `lease` | `client` | `ok` with `leases`, `orphan_grace_s`; the connection then stays open |
| `health` | none | `health` |
| `capabilities` | none | `capabilities` |
| `push` | `sid`, `path`, `data`, `mode`, `preserve_mode` | `ok` with `file` |
| `pull` | `sid`, `path`, `sudo` | `ok` with `file`, `data` |
| `inventory` | `no_sudo`, `nest_agent`, `nest_depth`, `nest_deploy`, `nest_tiers`, `vm_match`, `guest_parallel`, `facet_kernel`, `facet_health`, `facet_pkgs`, `facet_units` | `inventory` |
| `guest-*` | See [Guest-agent operations](#guest-agent-operations) | |

Any of them can answer `error` instead.

| Field | Type | Used by | Meaning |
|---|---|---|---|
| `op` | string | every request | The operation |
| `sid` | string | `exec`, `read`, `peek`, `poll`, `wait`, `watch`, `input`, `push`, `pull`, `kill` | Session ref: a SID or a session name ([Session addressing](#session-addressing)). Empty = the primary session, except on `kill`, which refuses an empty ref. The other ops do not resolve it; there the ref only tells the client which daemon to dial |
| `cmd` | string | `exec`, `guest-exec` | The command text |
| `seq` | int | `exec`, `read`, `poll`, `wait` | Command number within the session. Optional on `exec`: when absent or `0`, the daemon assigns the next one; a number that is not above every number the session has used is refused with `error_code: "seq_used"`, because it could name an existing record, and one more than 1,000,000 above the session's last is refused with `error_code: "usage"`. On `read` it must be 1 or more |
| `timeout_s` | int | `exec`, `wait`, `guest-exec` | Hard deadline in seconds; absent or `0` = 10 minutes. On `exec` and `wait` a value below 0 or above 604800 (`MaxTimeoutS`, seven days) is refused with `error_code: "usage"`. On `exec`, the time a command spends queued behind another counts against it |
| `stop_daemon` | bool | `kill` | Permit ending the primary session while other sessions are alive, which stops the daemon and ends them all. Without it that kill is refused with `error_code: "primary_has_sessions"`. A daemon that predates the field ends itself for any kill of its primary |
| `non_interactive` | bool | `exec` | `exec -y`. When the command is found waiting for terminal input, the daemon writes `yes` and a newline to the PTY, once per command, instead of sending `prompt` |
| `subshell` | bool | `exec` | Run the command in a subshell: its `exit` or `set -e` cannot end the session's shell, and its `cd` and `export` do not persist. Sent by `exec --script` unless `--inline` is given |
| `stdin` | bytes | `exec` | Bytes fed to the command's standard input (`--stdin-file`), base64 on the wire. Never written to `cmdline`, the session log or the PTY; masked in the recorded output unless `no_redact_stdin` is set |
| `if_busy`, `redact`, `no_redact_stdin` | string, bool, bool | `exec` | See [Exec, busy sessions and output masks](#exec-busy-sessions-and-output-masks) |
| `stream` | string | `read` | `stdout` (also when empty), `stderr` or `cmdline`. The name is matched against these three and never used as a path; anything else is an `error` |
| `offset` | int | `read` | Lines to skip from the start of the stream. A negative value is an `error` |
| `limit` | int | `read` | The most lines to return; absent or `0` = all that remain. One response never carries more than the read cap, whatever the limit ([Reading a long stream](#reading-a-long-stream)) |
| `lines` | int | `peek` | How many of the last PTY lines to return, and of each stream of a running command; absent or `0` = 20 |
| `name` | string | `spawn` | Name for the new session; empty = the daemon generates one |
| `input` | string | `input` | Text written to the session's PTY as given: no newline is added. Empty is refused |
| `wait_pid` | int | `wait` | Block until this PID has exited: it is gone from the daemon host's `/proc`, or a zombie |
| `wait_file` | string | `wait` | Block until this file exists. A relative path resolves against the session's working directory |
| `wait_match` | string | `wait`, with `wait_file` | Also block until one of the file's lines matches this regular expression (RE2). Each look reads only what was appended since the previous one |
| `path` | string | `push`, `pull`, `guest-push`, `guest-pull` | Remote path. A relative path resolves against the session's working directory; a guest path must be absolute |
| `data` | bytes | `push`, `guest-push` | The file's contents, base64 on the wire; at most 16 MiB |
| `mode` | int | `push`, `guest-push` | Permission bits for the file, as a number (`420` is `0644`); absent or `0` = `0644`. `push` refuses a value with any bit above `0777` (setuid, setgid, sticky, or anything else) |
| `preserve_mode`, `sudo` | bool | `push`, `pull` | See [File transfer](#file-transfer-push-and-pull) |
| `no_follow` | bool | `push`, `pull`, `guest-push`, `guest-pull` | See [The path itself, and what a file is besides its bytes](#the-path-itself-and-what-a-file-is-besides-its-bytes) |
| `attrs` | FileAttrs | `push`, `guest-push` | The same |
| `client` | string | `lease` | See [Leases](#leases) |
| `vm`, `all_vms`, `dest`, `nest_agent`, `nest_depth`, `no_sudo`, `vm_match`, `guest_parallel`, `nest_deploy`, `nest_tiers`, `facet_kernel`, `facet_health`, `facet_pkgs`, `facet_units` | | the guest ops, `inventory` | See [Request fields of the guest and census ops](#request-fields-of-the-guest-and-census-ops) |

## Response fields

One envelope, `Response`. `op` names the reply; every other field is omitted
when empty or zero. The exception is `rc`: `"rc": 0` is a reported exit code of
zero, and a reply with no `rc` key reports no exit code.

| Field | Type | Carried by | Meaning |
|---|---|---|---|
| `op` | string | every reply | The reply kind ([Operations](#operations)) |
| `sid`, `name` | string | `ok` reply to `spawn` | The new session's SID and name |
| `seq` | int | `ack`, `status`, `prompt`, `done`, `data`, `screen` | The command the message is about. On `screen`: the running command whose record the lines include; absent when none runs |
| `rc` | int | `done`; `status` reply to `poll` once the command finished | Exit code. `-1` = the command ended without one: the shell exited or was replaced, a deadline had to replace the shell, the shell never ran the command (its wrapper was gone, or the line was lost to an interrupt), the command was withdrawn at its deadline while still queued, or the session ended. The record and its `session.log` and corpus lines say which (`ended`) |
| `stdout_lines`, `stderr_lines` | int | `done` | Line counts of the recorded output: counts, not content |
| `cwd` | string | `done` | The session's working directory after the command |
| `state` | string | `status`, `prompt`, `done` reply to `wait` | See [Process states](#process-states) |
| `state_reason` | string | `status` | Present with `state: "unknown"`: which processes could not be inspected and why, and whether the terminal is reading a line with echo off, as a password prompt does |
| `stream` | string | `data` | The stream `lines` was read from |
| `next_offset` | int | `data` | Present only when the read cap ended this response before the range that was asked for: the line offset the next `read` continues from. Absent = nothing was held back ([Reading a long stream](#reading-a-long-stream)) |
| `lines` | string[] | `data`, `screen`, `done` reply to a `wait_file` gate | Output lines (`data`); the last PTY lines, ANSI sequences stripped, and the running command's part ([Peek](#peek)) (`screen`); the gate's evidence (`wait_file`: the resolved path, or the matching line, cut at 64 KiB) |
| `sessions`, `daemon_version` | SessionInfo[], string | `sessions` | See [The `list` reply](#the-list-reply) |
| `machine_id`, `leases`, `orphaned_since`, `orphan_grace_s` | string, int, string, int | `sessions`; `leases` and `orphan_grace_s` also on the `ok` reply to `lease` | See [Leases](#leases) |
| `error` | string | `error`; also `done` and `status` | Human-readable. On `error`: why the request failed. On `done`: why the command ended without a normal exit (deadline, shell exit, wrapper loss). On `status` with `state: "timeout"`: what a `wait` was still waiting for |
| `error_code` | string | `error` | Machine-readable class. The daemon sends `session_busy` and `seq_used` (`exec`), `no_such_seq` (`wait`), `usage` (`exec`: `timeout_s` or a named `seq` out of range; `wait`: `timeout_s` out of range; `inventory`, `guest-ssh-keys`: a request field failed validation), `primary_has_sessions` (`kill`), `libvirt_absent` (`guest-list`), `agent_ssh_disabled` and `guest_reply_too_large` (`guest-ssh-keys`), `file_absent` and `file_denied` (`pull`, `guest-pull`: [File transfer](#file-transfer-push-and-pull)), and for `guest-exec` `guest_deadline`, `guest_unpack_bound`, `guest_reply_too_large`, `guest_channel_broken`, `guest_agent_unavailable`, `guest_no_bound` and `guest_reply_lost` (`protocol.ErrGuest*`; an older daemon sends none). A failed `guest-pull` or `guest-ssh-keys` carries `guest_channel_broken` or `guest_agent_unavailable` too, where that is why. The client sets the others ([json-output.md](json-output.md#error-codes)) |
| `prompt` | string | `prompt` | A fixed text, `process waiting for terminal input (detected via /proc)`. The daemon reports that the command waits, not what it asked; `peek` shows it ([Peek](#peek)) |
| `cpu` | number | `status` | Estimated CPU use of the command's foreground process group, percent |
| `io_bytes` | int | `status` | Bytes read plus bytes written by the foreground group |
| `elapsed_s` | number | `status` | Seconds since the command started |
| `child_pid` | int | `status` | PID of the first process in the foreground group; absent when there is none |
| `background_pids` | int[] | `status`, `done` | PIDs of the `&` jobs the command left running |
| `health` | HealthInfo | `health` | See [Host telemetry](#host-telemetry-health-and-capabilities) |
| `capabilities` | Capabilities | `capabilities` | See [Capabilities](#capabilities) |
| `inventory` | InventoryInfo | `inventory` | See [census.md](census.md#inventory-result-schema). Since 0.11.4 it may carry `collected` (the parts a narrowed census read; never on this op's own reply), `ports[].origin` (what started each listener), and on each container `restarts`, `restart_policy`, `exit_code`, `started_at`, `finished_at` and `networks[]` (the runtime's inspect: [Restarts, exit status and addresses](census.md#restarts-exit-status-and-addresses)), with a `containers/state` source where some could not be inspected. An older daemon's reply has none of them: a client takes their absence for "not read". With `facet_health`, on a hypervisor, each `vms[]` entry may also carry `guest_has_gpu` and `guest_gpu_type`, and `sources[]` an entry for the area `vms/gpu`, which carries `age_s` when a daemon started with `--resident-inventory` served domain definitions from its memory ([Guest GPU facts](census.md#guest-gpu-facts-and-the-resident-inventory)); a daemon that predates them sends none, which again reads as "not read" |
| `file` | FileInfo | `ok` reply to `push`, `pull`, `guest-push`, `guest-pull` | See [FileInfo](#fileinfo) |
| `data` | bytes | `ok` reply to `pull`, `guest-pull` | The file's contents, base64 on the wire |
| `queued_behind`, `busy_for_s`, `redactions`, `timed_out` | int, number, int, bool | `ack`, `error`, `done` | See [Exec, busy sessions and output masks](#exec-busy-sessions-and-output-masks) |
| `guests`, `guest`, `guest_results`, `vm_match`, `vms_filtered`, `fanout` | | guest replies | See [Response fields of the guest ops](#response-fields-of-the-guest-ops) |

## Peek

A command's stdout and stderr go to its record (`cmd.N/stdout`,
`cmd.N/stderr`) and reach the session's terminal only when the command ends,
when the wrapper copies the record there. So the `screen` reply to `peek`
is, in this order:

1. The last `lines` lines of the terminal, ANSI sequences stripped and the
   wrapper's own lines left out. While a command runs, the line the
   terminal has not ended yet is the last of them: a program that asks on
   the terminal itself (`sudo`, `ssh`, `passwd`) ends no line before it is
   answered.
2. While a command runs, its part, after a line that names it:
   - `--- seq N is running: its output so far, from its record (the terminal shows it when the command ends) ---`,
     then the last `lines` lines of its stdout, each prefixed `[stdout] `,
     then those of its stderr, prefixed `[stderr] ` (the two files carry no
     order between them). A prompt printed without a newline is the last
     line of its stream. Each stream is read from at most its last 64 KiB;
     a line longer than 4 KiB keeps its last 4 KiB and starts with
     `… [N earlier bytes of this line not shown] `, and a line that began
     before the bytes read starts with `… [the start of this line is not shown] `.
     A line redrawn with carriage returns shows the text after the last one.
   - `--- seq N is running: no output yet (the terminal shows its output when the command ends) ---`
     when neither stream holds anything.
   - `--- seq N is running: its output is masked when it ends and is withheld until then ---`
     for a command run with `--stdin-file` (and its masks on) or `--redact`:
     none of its output is shown before the masks are written.

The running command is the session's earliest command that has not ended.
One whose `cmd.N/rc` exists has ended, and its output is on the terminal:
peek is then the terminal alone, as for any ended command. In the moment
between a command's end and its `rc`, the wrapper is copying the record to
the terminal, so a line can appear in both parts; the labelled part is the
record. `seq` on the reply names the running command, and is absent when
none runs.

One reply fits in one frame. The terminal keeps up to 1000 lines of up to
64 KiB each, and a byte can weigh six in the JSON, so its lines can weigh
more than a frame carries. The lines of a `screen` reply weigh at most
`MaxReadBytes`, counted as a `read` response counts them. The running
command's part is always whole (it is bounded by the 64 KiB read of each
stream); when the terminal's lines do not all fit, the oldest are left out
and the reply starts with
`… [N earlier lines of the terminal not shown: they are more than one peek reply carries]`.

The labelled part is in `lines`, so a client that predates it prints it as
it prints the terminal; a daemon that predates it sends the terminal only,
with no `seq`. `watch` (`hauntty attach`) is the terminal's byte stream and
nothing else: a command's output appears there when the command ends.

## The `list` reply

`list` takes no field and answers `op: "sessions"`:

| Field | Type | Meaning |
|---|---|---|
| `sessions` | SessionInfo[] | Every session of this daemon: the primary first, then by creation time |
| `daemon_version` | string | The version of the binary the running daemon executes. It differs from the binary deployed on the host until the daemon restarts, which is how `list` and `connect` detect version skew |
| `machine_id` | string | The daemon host's identity; see [Leases](#leases) |
| `leases`, `orphaned_since`, `orphan_grace_s` | int, string, int | The daemon's lease state; see [Leases](#leases) |
| `resident_inventory` | bool | The daemon was started with `--resident-inventory`. It says what was asked, not that a poller runs (none starts on a host with no libvirt socket). A restart by `upgrade` or `connect --upgrade` starts the new daemon with it unless the call says `--resident-inventory=false`. Absent = not asked, or a daemon that predates the field |

### SessionInfo

One row of `sessions`.

| Field | Type | Always? | Meaning |
|---|---|---|---|
| `sid` | string | yes | Session ID: 8 hex characters |
| `name` | string | when set | The session's name, unique within the daemon. Absent only from a daemon that predates session names |
| `user` | string | when known | `$USER` of the daemon process |
| `host` | string | when known | The daemon host's hostname |
| `ip` | string | when known | The host-side address of the SSH connection the daemon was started over (the third field of its `SSH_CONNECTION`) |
| `pid` | int | yes | PID of the session's shell |
| `created` | string | yes | RFC3339, UTC |
| `cwd` | string | yes | The session's last known working directory |
| `last_seq` | int | yes | The highest command number issued so far; `0` before the first command |
| `primary` | bool | only if true | The daemon's first session: the target of an empty `sid`, and the one whose `kill` stops the daemon |
| `alive` | bool | yes | The session's shell process is running. `false` once the shell has exited and was not, or not yet, restarted |
| `last_active` | string | yes | RFC3339. The last `exec` or `input` on the session, or its creation time |
| `running_seq` | int | while a command runs | The command running now |
| `running_for_s` | int | while a command runs | Whole seconds it has been running |
| `last_cmd` | string | once a command has run | The first line of the latest command, at most 120 characters |
| `last_cmd_at` | string | once a command has run | RFC3339 start time of that command |

Illustrative:

```json
{"op":"sessions","daemon_version":"hauntty v0.11.4 (…)","machine_id":"3f1c…","leases":1,"orphan_grace_s":300,
 "sessions":[
  {"sid":"11aa22bb","name":"build","user":"ops","host":"node01","ip":"192.0.2.11","pid":4121,
   "created":"2026-01-15T07:40:02Z","cwd":"/opt/app","last_seq":7,"primary":true,"alive":true,
   "last_active":"2026-01-15T07:48:19Z","running_seq":7,"running_for_s":12,
   "last_cmd":"make build","last_cmd_at":"2026-01-15T07:48:19Z"}]}
```

## Leases

Design: [ADR-0004](adr/0004-client-leases.md).

| Field | Where | Meaning |
|---|---|---|
| `client` | `lease` request | Who holds it, informational: `user@remotehost via <ssh client ip>` |
| `leases` | `lease` reply, `list` | Client leases currently held by the daemon. `0` (the key is then absent) = orphaned |
| `orphaned_since` | `list` | RFC3339. The later of "last lease dropped" and "last client activity" (below); absent while a lease is held. It is never earlier than the moment the daemon's socket was published, so a client has the whole grace to arrive. Reaping begins `orphan_grace_s` after it |
| `orphan_grace_s` | `lease` reply, `list` | The daemon's grace in seconds, 300 by default. Absent = reaping disabled |
| `machine_id` | `list` | The daemon host's identity (`/etc/machine-id`; on macOS the hardware UUID). It lets a client tell two daemons on one machine (two users) from two machines, so that a guest sweep visits a machine's guests once |
| `last_active` | every `sessions[]` row | RFC3339. Last `exec` or `input` on that session, or its creation time |

Session-targeted ops (`exec`, `input`, `spawn`, `read`, `poll`, `peek`,
`watch`, `wait`, `kill`, `push`, `pull`), and `guest-exec`, `guest-deploy`,
`guest-push` and an `inventory` with `nest_deploy`, count as client activity
for the orphan clock. `list`, `lease`, `health`, `capabilities`,
`guest-list`, `guest-pull` and an `inventory` without `nest_deploy` do not.
`guest-ssh-keys` counts for `add` and `remove`, and not for `get`.
Nor does a request the daemon refuses before it acts: an op it does not
know, a `sid` that names no session of its own, an `exec` or `wait` whose
`timeout_s` is out of range, or an `inventory` whose options are not valid.
A request a handler refuses later, for the state of the host (a busy
session, a guest that does not answer), has counted.

What the daemon does by itself is never client activity. A daemon started
with `hauntty daemon --resident-inventory` reads libvirt every
`--resident-interval` (60 s by default, 10 s at least) with no request in
flight ([the resident inventory](security-model.md#the-resident-inventory));
a pass holds no lease and does not move `orphaned_since`, so such a daemon
is reaped like any other.

## Exec, busy sessions and output masks

| Field | Where | Meaning |
|---|---|---|
| `if_busy` | `exec` request | `"fail"`: if an earlier command still runs on the session, reply `error` with `error_code: "session_busy"`, `queued_behind` (its seq) and `busy_for_s`, and consume no seq. Empty: queue in the shell behind it |
| `queued_behind`, `busy_for_s` | `ack` | Set when the command was queued behind a running one |
| `redact` | `exec` request | Mask credential-shaped text in the recorded stdout and stderr at completion |
| `no_redact_stdin` | `exec` request | Do not mask the `stdin` payload in the recorded output (masking is the default when `stdin` is set) |
| `redactions` | `done` | Occurrences masked. A masked command's output is not echoed into the PTY, and `read` answers `error` for its `stdout` and `stderr` until the masks are written (`cmdline` stays readable) |
| `timed_out` | `done` | The `-t` deadline ended the command and the rest of its command line; the line counts still cover what it wrote. `rc` is 143 (SIGTERM ended its processes), 137 (one had to be killed) or 130 (only the shell was running, and was interrupted). `-1` when the shell did not come back and was replaced (cwd and environment lost), and for a command still queued behind another at its deadline, which is withdrawn without touching the running command (`error` says it never started). A line with its own SIGINT trap in the session shell goes on after the deadline: `error` then contains `went on with the rest of the command line` (`protocol.DeadlineWentOn`), and `rc` is its last statement's |

The `error_code` values the daemon sends are listed under
[Response fields](#response-fields).

Shell death (`done` with `rc: -1` and no `timed_out`) is reported only when
the shell process has exited, as seen by the goroutine that waits on it. A
`/proc` sample that looks like death (`tpgid -1`, a failed stat read) on a
live shell is logged and ignored: a sample alone never restarts a shell.

Of a command that ended with `rc: -1` the daemon knows only in some cases that
nothing of it runs: the shell never ran it. The `error` then contains `never
started; nothing was interrupted`, `withdrawn and never ran` or `the command
did not run` (`protocol.SaysNeverRan`). In every other case a process of the
command that ignores the hangup, or left the session, can outlive the shell.

## Reading a long stream

One `data` response carries at most `MaxReadBytes` of lines:
the frame limit (32 MiB) less 64 KiB for the envelope. The lines are counted
as they weigh in the frame: the JSON encoding of each line plus its
separator. A control character, `<`, `>` or `&` weighs up to six bytes.

- When the cap ends a response before the range that was asked for, the
  response carries `next_offset`: the line offset of the first line it did
  not send. The same request with `offset` set to it (and `limit` reduced by
  the lines received, if a limit was given) returns the next part. It is
  absent when the limit was met or the stream ended.
- A response always carries at least one line while lines remain, so a
  client that follows `next_offset` always advances.
- A single line that weighs more than a whole response is cut to fit and
  ends with ` … [N more bytes of this line not shown: it is longer than one
  read response carries]`. Offsets are by line; there is no way to read
  further into such a line.
- To answer a `read`, the daemon reads the record as a stream and never
  holds more than one response of it.

Compatibility, both ways:

| Client | Daemon | What happens |
|---|---|---|
| without `next_offset` | with the cap | Whatever fitted in one frame before still comes back whole, in a response that is byte for byte what it was. A longer stream used to end as a dropped connection; it now returns its first part, and the client cannot see that more remains except by comparing with `stdout_lines` |
| with `next_offset` | without the cap | The field is never set, so the response is taken as the whole answer. A stream too long for one frame still ends as a dropped connection |

The `hauntty` client follows `next_offset` itself (`read`, the inlined output
of `exec`, `logs`), so a caller gets the range it asked for. It follows a
continuation only if it is exactly the line after the ones just received;
any other value from a daemon is an error, not a loop.

## File transfer: `push` and `pull`

Small operational files over the session's channel. Both ops refuse anything
above `MaxTransferBytes` (16 MiB), with a message naming scp and rsync. A
relative `path` resolves against the session's working directory.

| Field | Where | Meaning |
|---|---|---|
| `path` | `push`, `pull` request | The file on the host |
| `data` | `push` request, `pull` reply | The contents, base64 on the wire |
| `mode` | `push` request | Permission bits for the file; absent = `0644` |
| `preserve_mode` | `push` request | An existing regular destination keeps its own permission bits; `mode` then applies to a new file only. Sent by the client unless `--mode` was given |
| `sudo` | `pull` request | When the daemon's user may not read the file, read it through `sudo -n test -f` and `sudo -n cat` (still capped at 16 MiB), under a two-minute deadline. The request is answered shortly after that deadline even when `sudo`, which runs as root, cannot be stopped. The reply's `mode` is then `0600` |
| `file` | both replies | [FileInfo](#fileinfo) |

`push` writes `data` to a temporary file in the destination's directory, sets
its mode and renames it into place, so a reader never sees a partial file.
`pull` reads only a regular file: a directory, a FIFO, a device or a socket
is refused, and the decision is made on the opened descriptor.

A failed `pull` or `guest-pull` says in `error_code` which of two errnos it
met: `file_absent` (ENOENT) or `file_denied` (EACCES or EPERM). A failure
with neither code says nothing about whether the file is there. The guest
agent has no field for the errno: the daemon takes it from the agent's open
error, only when the message ends in its fixed form with this path. An older
daemon sends neither code; `ensure` then reads the same fixed forms from the
message (`protocol.HostPullErrno`, `protocol.AgentOpenErrno`).

### FileInfo

| Field | Type | Meaning |
|---|---|---|
| `path` | string | The absolute path that was written or read, after resolution |
| `size` | int | Bytes |
| `mode` | int | Permission bits as a number: `420` is `0644` (JSON has no octal) |
| `sha256` | string | Hex digest of the contents. The client compares it with its own bytes before reporting success |
| `attrs` | FileAttrs | Only on a pull with `no_follow`: a regular file is at the path, and this is its owner, group and mode |
| `link` | string | Only on a pull with `no_follow`: the path is a symlink, and this is its target. No `data` |
| `absent` | bool | Only on a pull with `no_follow`: nothing is at the path. No `data`, and no error |
| `no_keep` | string | Only on a `pull` with `no_follow`, beside `attrs`: why this daemon's account could not give a new file these attributes. Absent = it can |

### The path itself, and what a file is besides its bytes

`ensure` and `undo` rewrite files and put them back, so they ask what is at
the path itself. Nothing else sends these fields; without them the four ops
do what is described above.

| Request | With the field |
|---|---|
| `pull`, `guest-pull` with `no_follow` | A symlink is reported (`link`) and not read; a missing path is an answer (`absent`) and not an error; a regular file comes with `attrs`. Only the last part of the path is looked at: a symlinked directory on the way is followed |
| `push`, `guest-push` with `no_follow` | A destination that is a symlink is refused. The look comes just before the rename and is not one step with it |
| `push`, `guest-push` with `attrs` | The temporary file gets exactly this owner, group and mode before it is renamed into place, or nothing is written. `mode` and `preserve_mode` do not apply. `push` refuses a mode above `0777`, an owner that is not its account (unless it is root), and a group the account is not in; `guest-push` takes a mode up to `07777` |

FileAttrs is `uid`, `gid` and `mode` (numbers; `mode` is the whole mode,
`07777`), and in an answer `owner`, `user:group` by the machine's own names,
for reading only.

In a guest both need `guest-exec`. Where the agent refuses it, a `guest-pull`
returns the bytes without `attrs`, with the reason in `guest.note`, and a
`guest-push` with either field is refused: nothing is written in place.

A daemon that predates the fields drops them from a request. Its pull then
answers as to any pull: it reads through a symlink, and a missing path is an
error. So a pull that asked with `no_follow` and got none of `attrs`,
`link` and `absent` did not look at the path. The client takes that as not
read, never as a statement about the file, and sends no push there.

What `push --json` and `pull --json` print is shaped by the client:
[json-output.md](json-output.md#client-side---json-shapes).

## Host telemetry: `health` and `capabilities`

Neither op takes a field or touches a session. `health` answers
`op: "health"` with one `HealthInfo` in `health`; `capabilities` answers `op:
"capabilities"` with one `Capabilities` in `capabilities`. `hauntty health
--json` and `hauntty capabilities --json` print exactly those two objects.

Every metric is best-effort. One that could not be read is left out and, for
host metrics, named in `warnings`; the request itself does not fail.

GPU telemetry is NVIDIA-only and its source is chosen at run time: NVML
in-process (`libnvidia-ml.so`, loaded with `dlopen`), else the `nvidia-smi`
CLI (a reduced field set, run with a 4 s timeout), else none. A host without
an NVIDIA driver is healthy, not an error; `gpu_note` says why `gpus` is empty.

This is not the `--health` facet of `inventory`. That facet reports
[MachineHealth](census.md#machinehealth) and [GPUCard](census.md#gpucard):
cards listed from the PCI bus with their placement and flags, each embedding a
`GPUInfo` where the card can be read.

### HealthInfo

| Field | Type | Always? | Meaning |
|---|---|---|---|
| `hostname` | string | when readable | The daemon host's hostname |
| `uptime_s` | number | when readable | Seconds since boot |
| `num_cpu` | int | yes | Logical CPUs available to the daemon process. A client-side guest sweep reads it to size `--guest-parallel auto` |
| `loadavg` | number[3] | when readable | 1, 5 and 15 minute load averages |
| `pressure` | map of PSI | Linux with PSI | Keys `cpu`, `memory`, `io`. Absent when the kernel exposes no pressure stall information, and on darwin; `warnings` then says so |
| `memory` | MemInfo | when readable | Memory and swap |
| `gpus` | GPUInfo[] | when the source found any | One entry per device |
| `gpu_source` | string | when a source answered | `nvml` or `nvidia-smi` |
| `gpu_note` | string | when `gpus` is empty | Why: no NVIDIA driver, the source found no GPUs, or (darwin) GPU telemetry is NVIDIA-only |
| `warnings` | string[] | when any | Host metrics that could not be read, e.g. `pressure stall info unavailable (kernel lacks CONFIG_PSI?)`. On darwin, also a raised system memory-pressure level |

### PSI

Linux pressure stall information for one resource: the share of time, in
percent, that tasks stalled waiting for it.

| Field | Type | Meaning |
|---|---|---|
| `some_avg10`, `some_avg60`, `some_avg300` | number | At least one task was stalled; averaged over the last 10, 60 and 300 seconds |
| `full_avg10`, `full_avg60`, `full_avg300` | number | All non-idle tasks were stalled. Omitted when zero, which includes a resource the kernel reports no `full` line for |

### MemInfo

Kilobytes, as `/proc/meminfo` reports them. On darwin the same fields are
filled from the kernel's VM statistics.

| Field | Type | Meaning |
|---|---|---|
| `total_kb` | int | `MemTotal` |
| `available_kb` | int | `MemAvailable` |
| `free_kb` | int | `MemFree` |
| `cached_kb` | int | `Cached`; omitted when zero |
| `swap_total_kb`, `swap_free_kb` | int | `SwapTotal`, `SwapFree`; omitted when zero |

### GPUInfo

One GPU's telemetry. A metric the board, the driver or the source did not
report is never written as a reading:

- A metric whose true value can be 0 (utilization, memory, fan speed, BAR1
  used, PCIe throughput, NVLink links, ECC counts, a process's memory) is
  present, 0 included, exactly when it was read, and absent when it was
  not. Its 0 is a measurement.
- A metric whose true value is never 0 on a card that answers
  (temperature and its thresholds, power, clocks, link generation and
  width, BAR1 total, the driver's reserve) is omitted at 0, which there can
  only mean "not reported".
- Utilization and the process list say why they are absent: `util_note`
  and `processes_note`. The throttle mask says it was read with
  `throttle_mask_read`.

Only `index` and `name` are always present. Daemons before 0.11.4 always
wrote `util_gpu_pct`, `util_mem_pct`, `mem_used_mib` and `mem_total_mib`,
as 0 when the driver gave nothing (a card in MIG mode reported 0 %
utilization); omitted a measured 0 of the encoder, decoder, free memory,
BAR1 used, fan, PCIe throughput and NVLink fields; and wrote a process's
`used_mem_mib` and the ECC counts always.

The `nvidia-smi` source fills only `index`, `name`, `uuid`, `util_gpu_pct`,
`util_mem_pct`, `util_note`, `mem_used_mib`, `mem_free_mib`,
`mem_total_mib`, `temp_c`, `power_w`, `power_limit_w`, `clock_sm_mhz`,
`clock_mem_mhz`, `perf_state`, `pcie_gen` and `pcie_width`. It has no MIG
fields: the census's `nvidia-smi` query reads MIG mode and lists the
instances from `nvidia-smi -L`.

| Field | Type | Meaning |
|---|---|---|
| `index` | int | Device index in the source's enumeration. Always present |
| `name` | string | Product name. Always present |
| `uuid`, `serial` | string | The board's UUID and serial number |
| `pci_bus_id` | string | PCI address as the driver reports it, e.g. `0000:65:00.0` |
| `util_gpu_pct`, `util_mem_pct` | int | GPU and memory-controller utilization, percent, when the driver reports it. Absent when it does not, which is always the case for a card in MIG mode: the driver has no whole-card utilization then (`nvml.h`, `nvmlDeviceGetUtilizationRates`), and `nvidia-smi` prints `[N/A]`. Absent is unknown, not idle |
| `util_note` | string | Why `util_gpu_pct` or `util_mem_pct` is absent: `not supported in MIG mode`, `not supported by this card or driver`, `no permission`, `nvidia-smi printed [N/A]`, … Absent when both were read |
| `util_encoder_pct`, `util_decoder_pct` | int | Video encoder and decoder utilization, percent; absent when not reported (a card in MIG mode has neither) |
| `mem_used_mib`, `mem_total_mib` | int | Memory used and total, MiB; absent when memory could not be read. Used is what processes allocated (NVML's v2 memory call, as `nvidia-smi` reads it); a driver without that call reports allocation and its own reserve summed |
| `mem_free_mib` | int | Free memory, MiB; 0 is a full card |
| `mem_reserved_mib` | int | The driver's own reserve, MiB; reported by the v2 call only |
| `bar1_used_mib`, `bar1_total_mib` | int | BAR1 memory used and total, MiB. Used 0 is present when read |
| `temp_c` | int | GPU temperature, °C |
| `temp_slowdown_c`, `temp_shutdown_c` | int | The card's slowdown and shutdown temperature thresholds, °C |
| `fan_speed_pct` | int | Fan speed, percent. Absent when the card reports none (passively cooled); 0 is a fan the card reports stopped |
| `power_w` | number | Power draw, watts |
| `power_limit_w`, `power_default_limit_w` | number | The power limit in force and the card's default limit, watts |
| `power_min_limit_w`, `power_max_limit_w` | number | The range the limit can be set within, watts |
| `clock_graphics_mhz`, `clock_sm_mhz`, `clock_mem_mhz`, `clock_video_mhz` | int | Current graphics, SM, memory and video clocks, MHz |
| `clock_max_sm_mhz`, `clock_max_mem_mhz` | int | Maximum SM and memory clocks, MHz |
| `perf_state` | string | `P0` … `P15`; `P0` is maximum performance |
| `compute_mode` | string | `default`, `exclusive_thread`, `prohibited` or `exclusive_process` |
| `persistence_mode` | bool | Persistence mode is on |
| `mig_enabled` | bool | MIG mode is on |
| `mig` | [GPUInstance](#gpuinstance)[] | The MIG instances of a card in MIG mode |
| `throttle_reasons` | string[] | The active clock-throttle reasons that mean the card is being held back: `sw_power_cap`, `hw_slowdown`, `sw_thermal_slowdown`, `hw_thermal_slowdown`, `hw_power_brake`. Other reason bits (idle, application clocks, display clocks) are not named here; `throttle_mask` carries them |
| `throttle_mask` | int | The driver's reason bitmask as it reported it, every bit |
| `throttle_mask_read` | bool | The mask was read. With it, a mask of `0` is an answer ("no reason") and not a missing reading |
| `ecc` | ECCInfo | ECC state and error counts, on boards that support ECC |
| `remapped_rows` | RemappedRows | Row-remapping state, on boards that report it |
| `pcie_gen`, `pcie_width` | int | Current PCIe link generation and width |
| `pcie_max_gen`, `pcie_max_width` | int | The maximum the link supports |
| `pcie_tx_mbps`, `pcie_rx_mbps` | int | PCIe transmit and receive throughput, MB/s (NVML's KB/s counter divided by 1024); 0 is present when read |
| `nvlink_active_links` | int | NVLink links in the active state. Absent when no link's state could be read (a card without NVLink); 0 is a fabric whose links are all down |
| `processes` | [GPUProcess](#gpuprocess)[] | Compute processes resident on the device; at most 64 are listed. Absent with no `processes_note`: nothing computes on the card |
| `processes_note` | string | Why the process list could not be read (`no permission`, …). Absent when it was |

### ECCInfo

Present on a board that supports ECC. `enabled` is then always written; a
count is written when the driver gave it, and is absent when ECC is off
(the counts are not read then) or the call failed. Daemons before 0.11.4
wrote all four counts always, as 0 when they were not read.

| Field | Type | Meaning |
|---|---|---|
| `enabled` | bool | ECC is currently enabled. The counts are read only when it is |
| `volatile_corrected`, `volatile_uncorrected` | int | Errors since the driver was last loaded |
| `aggregate_corrected`, `aggregate_uncorrected` | int | Errors over the life of the board. A rising uncorrected count is an early sign of failing hardware |

### RemappedRows

Present on a board that reports row remapping; all four fields are then
always written.

| Field | Type | Meaning |
|---|---|---|
| `correctable`, `uncorrectable` | int | Rows remapped after correctable and after uncorrectable errors |
| `pending` | bool | A remap is pending |
| `failed` | bool | A remap failure occurred |

A pending remap, or any uncorrectable one, is a reason to schedule maintenance.

### GPUInstance

One MIG instance of a card in MIG mode. The same object is `mig[]` of a
census card ([census.md](census.md)).

| Field | Type | Meaning |
|---|---|---|
| `index` | int | The instance's place in the driver's list of MIG devices. Always present |
| `profile` | string | `1g.24gb`, `2g.48gb`, … |
| `mem_used_mib`, `mem_total_mib` | int | The instance's memory, MiB, when read; 0 used is an idle instance. Daemons before 0.11.4 omitted a used 0 |
| `gpu_instance_id`, `compute_instance_id` | int | The driver's GPU-instance and compute-instance ids (`nvidia-smi`'s GI and CI). Absent when the driver did not give them; the `nvidia-smi` source has neither |
| `uuid` | string | The MIG device's UUID, `MIG-…` |

### GPUProcess

| Field | Type | Meaning |
|---|---|---|
| `pid` | int | The process's PID on the host |
| `used_mem_mib` | int | GPU memory it holds, MiB. Absent when the driver reports the amount as not available |
| `gpu_instance_id`, `compute_instance_id` | int | On a card in MIG mode: the instance the process runs in, as the ids of one entry of the card's `mig[]`. Absent outside MIG mode |

### Capabilities

What telemetry a daemon can provide, so a client can branch before asking.

| Field | Type | Always? | Meaning |
|---|---|---|---|
| `host_telemetry` | bool | yes | Always `true`: load, pressure and memory are always attempted |
| `inventory` | bool | yes | This daemon answers the `inventory` op |
| `gpu_telemetry` | bool | yes | A GPU source is usable right now |
| `gpu_source` | string | when one is usable | `nvml` or `nvidia-smi`: the source `health` would use |
| `gpu_count` | int | `nvml` source | GPUs visible to NVML |
| `driver_version` | string | when a source is usable | NVIDIA driver version |
| `nvml_version`, `cuda_version` | string | `nvml` source | NVML library and CUDA driver versions |
| `gpu_metrics` | string[] | when a source is usable | The metrics the active source can fill. These are group names (`util_gpu`, `power_min_max`, `pcie_gen_width`, …), not `GPUInfo` field names |
| `note` | string | when there is one | Why GPU telemetry is off, or that the reduced `nvidia-smi` set is in use |
| `guest_reply` | string | from a daemon that compresses guest replies | `gzip`: a guest command's output is compressed in a guest that has gzip and unpacked by the daemon ([Compressed replies](#compressed-replies)). `plain`: switched off on this daemon (`daemon --guest-gzip=false` or `HAUNTTY_GUEST_GZIP=0`), for its own guest ops and for a staged census in its sessions alike. Absent: a daemon that predates the choice, always plain |

## Guest-agent operations

Design: [ADR-0003](adr/0003-guest-agent-transport.md).

The `guest-*` ops reach a libvirt guest through its qemu-guest-agent, which
is a virtio-serial device, not a network. They need no sshd in the guest, no
guest credentials and no guest routing: the daemon already running on the
hypervisor drives the agent through libvirt's read-write socket.

They are a reach, not a session. Each is one request and one response. The
command runs as root in the guest. Nothing persists between calls: no working
directory, no environment, no `seq` history, no `background_pids`. Captured
output is bounded inside the guest by `MaxGuestReply` before the agent
captures it ([Bounded replies](#bounded-replies)), and by
`MaxGuestExecUnpacked` once unpacked ([Compressed replies](#compressed-replies)).
Sessions remain SSH-only.

`sid` on a guest op names a session on the hypervisor. It selects which
daemon answers. The guest work never touches that session's shell, working
directory or environment.

| Op | Request fields beyond `op` and `sid` | Response `op` | Result carried in |
|---|---|---|---|
| `guest-list` | none required; optionally `vm_match`, `guest_parallel` | `guest-list` | `guests`, and `vm_match`, `vms_filtered`, `fanout` |
| `guest-exec` | `vm`, `cmd`, `timeout_s` | `guest-exec` | `guest` |
| `guest-deploy` | `vm` or `all_vms`, `dest`; optionally `guest_parallel`, and `vm_match` to narrow `all_vms` | `guest-deploy` | `guest_results`, and `fanout` |
| `guest-push` | `vm`, `path`, `data`, `mode`; optionally `no_follow`, `attrs` | `ok` | `guest` (and `file`) |
| `guest-pull` | `vm`, `path`; optionally `no_follow` | `ok` | `guest` (and `file`, `data`) |
| `guest-ssh-keys` | `vm`, `ssh_action`, `ssh_user`; `ssh_keys` for add and remove | `ok` | `guest` (its `ssh_keys`) |

Any failure answers `op: "error"` with `error`.

`guest-ssh-keys` reads `guest-info` first and uses the agent's ssh calls
only when it lists them enabled (`guest-ssh-get-authorized-keys`, and the
add or remove asked for); otherwise it is refused with `error_code:
"agent_ssh_disabled"`, and nothing is sent. `add` passes `reset: false`, so
the keys already there stay. Whatever the action, the user's keys are read
back after it, and `guest.ssh_keys` is what the guest has, not what was
asked. A user with no `authorized_keys` file has an empty list (the key is
then absent); a user the guest does not know is an error. The agent gives
both an untyped error, so the first is recognised by its whole message, and
from an agent that words it otherwise (a translated one) it stays an error.
A reply over 256 KiB is refused with `guest_reply_too_large` before it is
decoded, never cut: a key missing from a cut list would read as not there.
The agent's call has no argument that bounds it, so the reply has crossed
the agent channel by then
([security model](security-model.md#stated-changes-hauntty-ensure)). The
request is checked before libvirt is opened: `ssh_action` is `get`, `add`
or `remove`; `ssh_user` is a user name (`^[a-z_][a-z0-9_.-]{0,31}$`);
`ssh_keys` is empty for `get` and holds 1 to 64 public key lines otherwise
(a type, base64 and a comment; a private key is refused).

`guest-push` renames the file into place with `guest-exec`. In a guest whose
agent has file I/O but refuses `guest-exec`, the file is written in place,
not atomically, with the agent's default mode, and `guest.note` says so. A
request with `no_follow` or `attrs` is refused there instead.

### Request fields of the guest and census ops

| Field | Type | Used by | Meaning |
|---|---|---|---|
| `vm` | string | all `guest-*` | Target libvirt domain, by name or UUID |
| `all_vms` | bool | `guest-deploy` | Every running guest whose agent will accept the binary. Mutually exclusive with `vm` |
| `dest` | string | `guest-deploy` | Path inside the guest. Empty = `/tmp/hauntty-agent`. It is not `connect`'s `/tmp/hauntty`: a deploy writes as root, and a root-owned file in a sticky `/tmp` would block `connect`'s scp for that guest |
| `nest_agent` | bool | `inventory` | Also take the census of guests over their guest agents. Read-only unless `nest_deploy`. A trusted hauntty already in the guest answers; where there is none, a read-only script run over `guest-exec` does ([Guest tiers](census.md#guest-tiers)) |
| `nest_depth` | int | `inventory` | Levels of guests to descend; a guest that is itself a hypervisor takes the census of its own. `0` or less is treated as 1 when `nest_agent` is set |
| `no_sudo` | bool | `inventory` | Never escalate: report only what the running identity can see unaided. Recorded as `access.sudo: "disabled"` |
| `vm_match` | string[] | `guest-list`, `guest-deploy` (with `all_vms`), `inventory` | Only domains whose name matches one of these globs (`path.Match`). A client never relies on a daemon to apply it ([Guest scope and guest fan-out](census.md#guest-scope-and-guest-fan-out)) |
| `guest_parallel` | int | `guest-list`, `guest-deploy`, `inventory` | Guests in flight on this hypervisor, 1–128; `0` or absent = auto (the daemon host's CPU count clamped to 4–64). Out of range is refused |
| `nest_deploy` | bool | `inventory` (with `nest_agent`) | Place the daemon's (or the staged binary's) own build in each in-scope running guest that lacks it, then take that guest's census. The one write an inventory can make |
| `facet_kernel` | bool | `inventory` | Embed the kernel-error brief (`kernel`) |
| `facet_health` | bool | `inventory` | `--health`: the machine's health line (`health`) and the host-first GPU census (`gpus`), in every machine of the census. A daemon that does not know the field returns the census without them and the client says so (`--health: not collected — …`) |
| `facet_pkgs` | string[] | `inventory` | Report these packages (`packages`); exact names, `^[a-z0-9][a-z0-9+._:-]*$` |
| `facet_units` | string[] | `inventory` | Always report these system units, whatever their state |
| `ssh_action` | string | `guest-ssh-keys` | `get`, `add` or `remove` |
| `ssh_user` | string | `guest-ssh-keys` | The guest user whose authorized keys these are |
| `ssh_keys` | string[] | `guest-ssh-keys` (`add`, `remove`) | Public key lines, one key each |
| `nest_tiers` | string[] | `inventory` (with `nest_agent`) | The guest tiers the census may use: `guest-binary`, `shell-probe`, `agent-info`; empty = all, in that order. `nest_deploy` with `guest-binary` excluded is refused |

`cmd` and `timeout_s` keep their `exec` meanings on `guest-exec` (`timeout_s`
bounds the command inside the guest; `0` = 10 minutes). `path`, `data` and
`mode` keep their `push` and `pull` meanings on `guest-push` and
`guest-pull`, with one difference: a guest path must be absolute, because a
reach has no working directory to resolve one against.

### Response fields of the guest ops

| Field | Type | Present on | Meaning |
|---|---|---|---|
| `guests` | GuestInfo[] | `guest-list` | Every domain the daemon can see, in name order |
| `guest` | GuestResult | `guest-exec`, `guest-push`, `guest-pull`, `guest-ssh-keys` | The single operation's outcome |
| `guest_results` | GuestResult[] | `guest-deploy` | One entry per guest touched. The order is stable: the target as named, or domain-name order under `all_vms`. It is never scheduling order, although the guests are written concurrently |
| `vm_match` | string[] | `guest-list` | The globs the daemon applied, in canonical (sorted) form. This echo tells a client the list is already narrowed. Absent from a daemon that ignored the field |
| `vms_filtered` | int | `guest-list` | Domains the globs left out |
| `fanout` | GuestFanout | `guest-list`, `guest-deploy` | How the daemon's guest fan-out ran: `guest_parallel`, `guest_parallel_min`, `throttled`, `pressure_guard` ([Guest scope and guest fan-out](census.md#--guest-parallel-nauto)) |

### GuestInfo

One libvirt domain as the hypervisor's daemon sees it, plus the reachability
of its agent. "Native tiers" below means the domain was read over libvirt's
RPC socket, not through `virsh`.

| Field | Type | Always? | Meaning |
|---|---|---|---|
| `name` | string | yes | Domain name |
| `uuid` | string | native tiers | Domain UUID. Names collide across hosts, UUIDs do not |
| `state` | string | yes | `"running"`, `"shut off"`, `"paused"`, `"shutdown"`, `"pmsuspended"`, `"crashed"`, `"blocked"`, `"unknown"` |
| `vcpu` | int | native tiers | Virtual CPUs |
| `mem_mib` | int | native tiers | Maximum memory, MiB |
| `cur_mib` | int | native tiers | Current memory, MiB: the balloon's actual size (libvirt `virDomainInfo.memory`). `guest ls` prints `cur/max MiB` when it differs from `mem_mib` |
| `ips` | string[] | when known | IPv4 addresses, DHCP lease first. The agent is asked only when the lease is silent and the agent already answered, under the census deadline. Only values that parse as IPv4 addresses are kept, at most 64 |
| `agent` | GuestAgent | running guests | Agent reachability. Absent means the domain is not running. A running domain always carries the block, including over the read-only socket, where `present: false` and `detail` say that socket cannot issue agent commands |
| `hauntty` | GuestBin | when one was found | A hauntty binary inside the guest. Probed only when the agent answers and permits `guest-exec` |

### GuestAgent

Whether a domain's qemu-guest-agent answers, and which RPCs it will honour.
The per-RPC gate is read from `guest-info.supported_commands`, never assumed:
Debian and Ubuntu ship `guest-exec` enabled, while RHEL-family images block
`guest-exec` and `guest-file-*` by default in `/etc/sysconfig/qemu-ga`.

| Field | Type | Always? | Meaning |
|---|---|---|---|
| `present` | bool | yes | The agent answered `guest-ping` |
| `detail` | string | when not fully usable | Why not, in plain language. Pass it through; do not re-word it |
| `version` | string | when `guest-info` answered | qemu-ga version |
| `exec` | bool | yes | `guest-exec` and `guest-exec-status` are enabled |
| `file_io` | bool | yes | `guest-file-open`, `guest-file-write` and `guest-file-close` are enabled |
| `hostname` | string | when `exec` | The guest's own hostname |
| `arch` | string | when `exec` | `uname -m` inside the guest |
| `reply` | string | once a command ran there | How a command's output comes back from this guest: `gzip` or `plain` ([Compressed replies](#compressed-replies)). Absent when no shell command has run in the guest yet, as in a census of a guest whose agent refuses `guest-exec` |

`hostname` and `arch` come from one `hostname; uname -m` run inside the guest,
which also looks for gzip on the guest's `PATH` (`command -v`, which runs
nothing). A listing therefore executes a command in every guest whose agent
permits exec. The deploy architecture check reads the same answer.

### GuestBin

A hauntty binary found inside a guest.

| Field | Type | Always? | Meaning |
|---|---|---|---|
| `path` | string | yes | Where it was found |
| `trust` | string | yes | Whether it may run as root in the guest: `root`, `digest` or `untrusted` |
| `sha256` | string | when readable | Digest of the guest-side binary |
| `version` | string | when trusted and it runs | The first line of `hauntty version` in the guest, verbatim: `hauntty <version> (<commit>, <date>)` |
| `version_note` | string | when trusted and `version` could not be read | Why it was not: `version not read: ` and the agent's error, the exit code and first line of what `hauntty version` printed, or that it printed nothing. `guest ls` prints it in place of the version. An untrusted binary is never asked, so it has neither field |
| `current` | bool | yes | The digest matches the binary the asking daemon runs |

**Where it is looked for.** `/tmp/hauntty-agent`, `/tmp/hauntty`,
`/usr/local/bin/hauntty` and `command -v hauntty` are classified in one round
trip. A symlink is never a candidate. A trusted build that matches the asking
daemon wins, so a stale copy at one path never shadows a current one at
another. Otherwise the first trusted one wins. An untrusted one is reported
only when nothing else exists.

**`trust`.**

| Value | Meaning |
|---|---|
| `root` | A regular file owned by root, writable by neither group nor others. Every directory of its resolved path is root-owned and writable by root alone; the immediate parent may instead be root-owned and sticky |
| `digest` | The asking daemon's own build, by sha256 |
| `untrusted` | Anything else, for example a guest user's `/tmp/hauntty`. It is never executed, not even for `version`, and `--via-agent` names `guest deploy` instead |

Both trusted kinds run from a copy in a root-private `mktemp` file, removed
after the run. The copy is read through a file descriptor that must be a regular file, at most
64 MiB, within 30 s. It is digested again before it runs: against the
vouched-for digest, or for `root` against the digest the probe classified.

### GuestResult

The outcome of one guest-agent operation. `transport` is always
`"guest-agent"`, so a caller cannot mistake this for a session exec.

| Field | Type | Always? | Meaning |
|---|---|---|---|
| `vm` | string | yes | The domain the operation addressed |
| `transport` | string | yes | `"guest-agent"` |
| `rc` | int | yes | Exit code inside the guest, or `128+signal` when the command was signalled. On a `guest-deploy` row, `-1` means that guest failed before a digest was placed and `note` says why |
| `stdout` | string[] | when non-empty | Captured stdout, split into lines |
| `stderr` | string[] | when non-empty | Captured stderr, split into lines |
| `truncated` | bool | only if true | The output is not whole: it was cut in the guest at `MaxGuestReply` (`cut` says how much), or by the agent. Bound the command, or redirect in the guest and fetch with `guest-pull` |
| `cut` | GuestCut | `guest-exec`, only when cut in the guest | How much the command wrote and how much came back ([Bounded replies](#bounded-replies)). `rc` is still the command's |
| `reply` | string | `guest-exec` | `gzip` or `plain`: how this command's output came back ([Compressed replies](#compressed-replies)). `stdout`, `stderr` and `rc` are the same either way |
| `elapsed_s` | float | when timed | Wall-clock seconds for the whole operation |
| `file` | FileInfo | file ops | `guest-push`, `guest-pull`, `guest-deploy` |
| `deployed` | bool | only if true | `guest-deploy`: bytes were moved. False with `rc: 0` means already current, the idempotent success |
| `skipped` | bool | only if true | `guest-deploy` with `all_vms`: this guest cannot accept a binary, and that is not a failure of the run |
| `note` | string | when there is one | Plain-language detail, e.g. `"already current — no bytes moved"` |
| `ssh_keys` | string[] | `guest-ssh-keys` | The user's authorized keys as the agent reads them after the call |

[FileInfo](#fileinfo) is the object `push` and `pull` return. On `guest-push`
and `guest-pull` the daemon repeats it in the top-level `file` field, and the
client verifies the digest against its own bytes before reporting success.

### Bounded replies

A command run over the agent is captured in the guest and returned whole when
it ends, base64 inside one JSON reply that libvirt carries. Two libvirt
limits stand behind that reply. libvirtd hands it to its client as one RPC
string of at most 4 MiB; past that the call fails ("Unable to encode message
payload") and nothing else happens. And libvirtd reads the agent's reply
into a buffer of 10 MiB; a reply that does not fit puts the domain's agent
connection into an error state, and every later agent call to that domain
is refused ("QEMU guest agent is not available due to an error") until the
channel reconnects: a guest reboot, an agent restart inside the guest, or a
restart of libvirtd (or virtqemud) on the hypervisor. That second limit is
harm, not an error, and it is the reason for the bound.

So the daemon wraps every command whose output is the answer (`guest-exec`,
a census's read-only script or guest binary, and the collectors it runs over
the agent for an older guest binary) in a shell wrapper that bounds the
output inside the guest, before the agent captures a byte:

- **The bound.** `MaxGuestReply`, 3 MiB − 64 KiB (3,080,192 bytes), is the
  most that may reach the agent: stdout and stderr together, the wrapper's
  marks included, counted as the agent captures them (compressed where the
  guest has gzip, [below](#compressed-replies)). As base64 that is at most
  4,106,928 bytes, under libvirt's 4 MiB string with room for the JSON
  envelope, and under 40% of the 10 MiB buffer. Stderr's share is a
  quarter of it, 770,048 bytes, and stdout's the rest less 4 KiB for the
  marks, 2,306,048 bytes (`daemon.GuestReplyCaps`); a stream sent plain is
  cut a 64th earlier than its share (stdout after 2,270,016 bytes, stderr
  after 758,016), the most `gzip -1` adds to output that does not compress,
  so that output under the plain share is never cut in either mode. So a
  stdout of exactly three quarters of the bound is cut in both.
- **Cut, not lost.** Each stream passes through `head -c` at its share, and
  what is past it is read and dropped: the command never meets a closed
  pipe, and `rc` is the command's own. `tee` hands a copy of each stream to
  `wc -c`, and the wrapper's last line says how many bytes the command
  wrote, so a cut result carries `truncated: true` and a `cut` object:

  | Field | Type | Meaning |
  |---|---|---|
  | `bound` | int | `MaxGuestReply` |
  | `stdout_bytes`, `stderr_bytes` | int | What the command wrote to each stream; `-1` when the wrapper did not learn it |
  | `stdout_returned`, `stderr_returned` | int | What of it is in `stdout` and `stderr` |

- **Writes nothing.** The wrapper's redirections name descriptors and
  `/dev/null`, and `tee`'s second copy goes to `/dev/fd/8`, a pipe; a census
  stays read-only inside a guest.
- **Detected by artifact.** The wrapper needs `head`, `tee`, `wc`, `cat` and
  `/dev/fd`, looked up with `command -v`. A guest without one cannot be
  bounded: the command is not run there, and the error says so
  (`error_code: guest_no_bound`).
- **Not every command.** Short internal commands (hostname, a digest, a file
  mode, a version) print a few lines by construction and are never wrapped:
  starting the wrapper costs the guest a few milliseconds that such a
  command would pay for nothing.

The bound does not change with the libvirt version; a libvirt that carries
more still drops the channel past its agent buffer.

### Compressed replies

Where the guest has gzip, the same wrapper pipes each stream through
`gzip -1` in the guest before it is cut, and the daemon unpacks the streams
before anything else sees them.

- **Same answer.** `stdout`, `stderr`, their lines and `rc` are what they are
  without the wrapper. The exit status is the command's, never gzip's: it is
  carried out of the pipeline on a descriptor of its own (POSIX sh has no
  pipefail), and a command killed by signal N still reports `128+N`. A
  command that outlives its deadline is the same error.
- **Detected by artifact, remembered.** The wrapper looks for gzip itself
  (`command -v gzip`), so the first command to a guest needs no extra round
  trip, and marks the first line of stdout with which way the output
  follows. A guest without gzip is remembered for ten minutes, and commands
  to it ask for no compression meanwhile; they are bounded all the same.
- **Never garbage.** A reply without the mark or the wrapper's last line, a
  stream that does not unpack or fails its checksum, bytes after a stream,
  or a last line that claims fewer bytes than arrived are an error that says
  the command ran, with its exit code, and that its output is not returned
  (`error_code: guest_reply_lost`). The guest is then sent commands that ask
  for no compression.
- **Two bounds.** `MaxGuestReply` counts compressed bytes. What a reply may
  unpack to is bounded separately, `MaxGuestExecUnpacked`, stdout and stderr
  together. A guest is not trusted, and a few KiB of gzip can unpack to
  gigabytes: the daemon stops one byte past the bound and refuses the reply
  (`error_code: guest_unpack_bound`). So a command's text may be as large as
  `MaxGuestExecUnpacked` whenever it compresses under its share of
  `MaxGuestReply`, which ordinary command output does; output that does not
  compress is cut at its share as it is without gzip.
- **Off switch.** `hauntty daemon --guest-gzip=false`, or `HAUNTTY_GUEST_GZIP=0`
  (also `off`, `false`, `no`) in the environment of the daemon or of an
  in-process census (`inventory --self --via-agent`). The bound stays. The
  flag also sets `HAUNTTY_GUEST_GZIP=0` in the daemon's environment, which
  every session it starts inherits, so a narrowed census taken by a staged
  run in a session is plain as well, and `guest_reply` is true of every
  guest command made on the host (a session that changes the variable
  changes its own staged runs).
  `capabilities` reports `guest_reply`; [GuestAgent](#guestagent) and every
  `guest-exec` result report `reply`.

File transfer (`guest-push`, `guest-pull`, `guest-deploy`) is not compressed;
its chunk size is a safety limit.

Worked examples of `guest exec --json` and `guest ls --json`, and the shapes
the client gives `guest deploy`, `guest push` and `guest pull`:
[json-output.md](json-output.md#guest-verbs).

## Size limits and framing

A frame is one line of JSON. `MaxFrameBytes` is defined in
`internal/protocol/codec.go`, `MaxReadBytes` in
`internal/protocol/readcap.go`, the others in
`internal/protocol/messages.go`.

| Constant | Value | What it bounds |
|---|---|---|
| `MaxFrameBytes` | 32 MiB | The largest single line the decoder accepts. It must exceed the biggest legal frame: a 16 MiB body is about a third larger base64-encoded inside a JSON envelope. A frame over the limit does not produce a size error; the scanner refuses the token and the caller sees "broken pipe" |
| `MaxReadBytes` | 32 MiB − 64 KiB | The lines of one `data` response ([Reading a long stream](#reading-a-long-stream)), and of one `screen` reply ([Peek](#peek)) |
| `MaxTransferBytes` | 16 MiB | `push`, `pull`, `guest-push`, `guest-pull`. Refused with a message naming scp and rsync |
| `GuestFileChunk` | 64 KiB | The payload of one `guest-file-write` or `guest-file-read` RPC. A safety limit, not a tuning knob; see below |
| `MaxGuestReply` | 3 MiB − 64 KiB | What one `guest-exec` may leave for the agent to capture, stdout and stderr together, counted as captured (compressed bytes where the guest has gzip). Enforced inside the guest by the wrapper, which cuts the output and says how much ([Bounded replies](#bounded-replies)). A safety limit; see below |
| `MaxGuestExecUnpacked` | 4 MiB | What one compressed `guest-exec` reply may unpack to, stdout and stderr together. Past it the reply is refused, not cut. Four MiB is what fits in one frame even when every byte needs a six-byte JSON escape |
| `MaxTimeoutS` | 604800 s (seven days) | `timeout_s` on `exec` and `wait`. Above it, or below 0, the request is refused (`usage`), never cut to fit |

`GuestFileChunk` is fixed at half the largest chunk the agent was measured
to accept (128 KiB; 256 KiB left it unresponsive until it was restarted
inside the guest), and no flag raises it. Every agent RPC also carries a
bounded libvirt timeout, never `VIR_DOMAIN_AGENT_RESPONSE_TIMEOUT_BLOCK`, so
a wedged agent is reported as "Guest agent is not responding" and a census
reports that guest as a blind spot. And no command whose output is the
answer reaches the agent without `MaxGuestReply` enforced in the guest:
a reply past libvirt's 10 MiB agent buffer loses the domain its agent
channel until it reconnects. The measurements and the three rules are in
[ADR-0003](adr/0003-guest-agent-transport.md).

## Session addressing

Every session-targeted request carries a `sid` field that accepts either a
session ID (8 hex characters) or the session's name. A name is an
adjective-noun alias (`spectral-willow`) the daemon generates at session
creation, or one given explicitly through `spawn`'s `name` field or the
daemon's `--name` flag. Names are unique within a daemon. An explicit name is
1 to 32 characters of `[a-z0-9-]`, starts with a letter, and is refused when
it has the shape of a SID (8 hex characters), so the two namespaces cannot
collide. An empty `sid` targets the primary session, except on `kill`, which
requires a ref. `spawn` responds with both `sid` and `name`; each row of
`list` includes `name`.

The daemon resolves `sid` among its own sessions only. Which daemon a name
or a host refers to is decided by the client, from its own record of what
it bound, before it dials; a daemon's `list` is what the client checks the
bound session against, never what selects it
([architecture.md](architecture.md#addressing-a-session)).

## Process states

Command state is derived from the terminal's foreground process group
(`tpgid` in `/proc/<bash>/stat`): the processes bash is running in the
foreground. It is not derived from all of bash's children, so background
jobs and leftover children never alter the current command's state.

| State | Meaning | Detection |
|-------|---------|-----------|
| `running` | CPU or I/O active | The foreground group has a process in state `R` (or a CPU delta) |
| `waiting_input` | Blocked reading the terminal | A thread of a foreground process (or of bash, for a `read` builtin) is blocked in `read`, `readv` or `splice` with the controlling terminal as its input, as `/proc/<pid>/task/<tid>/syscall` and `/proc/<pid>/fd/<n>` show. Linux only |
| `io_wait` | Kernel disk I/O | The foreground group has a process in state `D` |
| `idle` | Sleeping, not reading the terminal | The foreground group sleeps and no process of it is blocked in a read of the terminal. A program that waits with `select` or `poll` before it reads (readline), or takes its input with another call (`sendfile`, `io_uring`), is here |
| `unknown` | Not known | A sleeping foreground process whose blocked system call the kernel does not show the daemon's account: another user's process (`sudo`, `su`), one that is not dumpable, or any process where the ptrace policy admits no reader. `state_reason` says which. Nothing is typed at it for `non_interactive` |
| `done` | Command completed | The rc file exists |
| `zombie` | The shell looks exited | `/proc/<bash>` state `Z` or `tpgid == -1`. This is only a classification: the session restarts its shell when the shell process has exited, never on this sample alone |

`running`, `waiting_input`, `io_wait`, `idle` and `done` are the `State…`
constants of `internal/protocol/messages.go`; `unknown` is sent as the
monitor's classification. `zombie` is internal to the
monitor: it is logged and never sent. The `state` field carries
these values, and a few more that belong to one reply each:

| Message | `state` |
|---|---|
| `status` during an `exec` | `running`, `waiting_input`, `io_wait`, `idle`, `unknown` (with `state_reason`). Between two stages of a pipeline one sample can read `done` (the shell holds the terminal and no exit code is written yet) |
| `prompt` | `waiting_input` |
| `status` reply to `poll` | `running` or `done` |
| `done` reply to `wait` | `exited` (`wait_pid`), `done` (`seq`), `exists` or `matched` (`wait_file`) |
| `status` reply to `wait` | `timeout` |

The `exec --json` result has its own `state` vocabulary (`done`, `started`,
`detached`, `error`); see
[json-output.md](json-output.md#exec---json-result-schema).

## Compatibility with an older daemon

A running daemon keeps the code it started with until it is restarted, and
a restart ends that host's sessions, so the client on the operator's machine
is often newer than the daemon it talks to. The protocol only grows: a field
is omitted when it is empty, a daemon ignores a request field it does not
know, and it answers an op it does not know with `error: "unknown op: …"`.
The client never relies on a daemon to apply something it may not know.

A published client can meet two kinds of older daemon. 0.2.0 reports no
`daemon_version` and has none of the fields and ops below. A daemon of a
release from 0.11.4 on that is older than the client has all of them, and a
later addition it lacks is handled by the same rules: an omitted field or an
unknown op.

Most rows are decided by what the daemon sends. Where nothing the daemon
sends can tell the client what it can do (a request field it silently
ignores), the client compares `daemon_version` with a threshold in the code
(*by version* below). A daemon that reports no version is below every
threshold, and every release from 0.11.4 on is above all of them.

| A daemon that | Decided | What this client does |
|---|---|---|
| reports no `daemon_version` | by what it sends | `upgrade` says the version is unknown; no staged run goes through it |
| reports no `running_seq` | by what it sends | `upgrade` restarts it as if no command were running |
| does not know `lease` | by what it sends | the forwarder keeps the link up with a heartbeat loop instead of a lease |
| sends no `next_offset` | by what it sends | `read` takes the single response as the whole range |
| ignores `if_busy` | by version | its session queues a second command instead of refusing it; no staged run goes through it (`daemon_too_old`): the census falls back to the daemon's own, and `kernel` reports that host unreachable |
| runs guest binaries without the [guest-binary rule](security-model.md#which-guest-binary-may-run-as-root) | by version | no `--via-agent` census is asked of it (its guests are a named blind spot unless the client's own build runs staged); `logs --vm` is refused (`daemon_lacks_guest_trust`); `guest ls` and `--guests` sweeps proceed with a warning (`warnings[]`, stderr) |
| sends no `machine_id` | by what it sends | two targets on that machine are never merged into one guest sweep |
| sends no `libvirt_absent` | by what it sends | a host without libvirt is recognised by the words "no libvirt socket found" |
| ignores `vm_match`, `guest_parallel` and the census facets | by version, and by the census's echo of `vm_match` | the client narrows guest lists itself, sends one request per guest for `guest deploy --vm-match`, and refuses a filtered census it cannot enforce (`vm_match_unenforceable`) or that comes back unfiltered (`vm_match_not_applied`); a `--health` census says the facet was not collected |
| does not know the `guest-*` ops | by what it sends | the op fails with `unknown op`; the daemon must be restarted onto a current build |
| does not know `no_follow` and `attrs` | by what it sends | `ensure` changes no file on that host or in its guests (`cannot apply`), and `undo` restores none there; both need a restart onto a current build |
| does not know `guest-ssh-keys` | by what it sends | `ensure`'s ssh-key recipe takes its shell form for that hypervisor's guests (`via=shell` in the plan); the agent route needs a restart onto a current build |

A census saved by an older build reads the same way: a census with no
`units` area reports units and Kubernetes as a blind spot, and `--diff`
against an older baseline skips the fields that baseline cannot have and
says so ([census.md, `--diff`](census.md#inventory---diff-file)).
A hauntty binary in a guest that is older than the census asks is asked only
what it knows, or bypassed for the read-only script
([census.md, guest tiers](census.md#guest-tiers)).
