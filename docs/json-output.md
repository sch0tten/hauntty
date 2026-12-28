# CLI JSON output

What the `hauntty` client prints on stdout when a verb is given `--json`.
These objects are shaped by the client (`internal/cli/`). They are built from
the replies of the [wire protocol](protocol.md), and some of them are a wire
type printed as it arrived.

- [protocol.md](protocol.md): the wire protocol between client and daemon.
- [census.md](census.md): everything `hauntty inventory` prints, including
  `inventory --json`.

What the client does with a daemon older than itself is in
[protocol.md, compatibility](protocol.md#compatibility-with-an-older-daemon).

## Contents

- [Rules common to every `--json`](#rules-common-to-every---json)
  - [Error codes](#error-codes)
- [`exec --json` result schema](#exec---json-result-schema)
  - [`--lean`](#--lean)
- [`exec --each` result schema](#exec---each-result-schema)
  - [Transport retries](#transport-retries)
  - [Selection, groups and the by-output view](#selection-groups-and-the-by-output-view)
- [The caller profile](#the-caller-profile)
- [`health --json` and `capabilities --json`](#health---json-and-capabilities---json)
- [Guest verbs](#guest-verbs)
  - [Worked example — `guest exec --json`](#worked-example--guest-exec---json)
  - [Worked example — `guest ls --json`](#worked-example--guest-ls---json)
  - [Client-side `--json` shapes](#client-side---json-shapes)
- [Staged runs](#staged-runs)
- [`kernel --json` result schema](#kernel---json-result-schema)
- [`bmc --json` result schema](#bmc---json-result-schema)
- [`upgrade --json` schema](#upgrade---json-schema)
- [`wait --until` result schema](#wait---until-result-schema)
- [`ensure --json` and `undo --json`](#ensure---json-and-undo---json)

## Rules common to every `--json`

**One object, on stdout.** A verb with `--json` prints one JSON value and
nothing else on stdout. Progress and diagnostics go to stderr, and so do
the session lines of a connect made in the same call (`ask` and `run` on
hosts, `--connect`: `HAUNTTY_NAME=… HAUNTTY_SID=… status=…`,
`# sessions: …`) and a one-shot's `# once: …` line.

**Compact when piped.** When stdout is not a terminal (a pipe, a file, an
agent's tool capture) the value is printed on one line. On a terminal it is
indented. `HAUNTTY_JSON_PRETTY=1` forces indentation, `=0` forces one line.
The field set is the same either way. HTML characters are never escaped:
`&&` and `<x>` stay as typed.

**Failures are JSON too.** A failure, from session resolution to a bad flag,
prints one object of this shape and exits 1:

```json
{"state": "error", "error_code": "session_busy", "error": "session build is busy: seq 6 has been running for 4m12s — …", "hint": "hauntty spawn -s build --name <new> …", "sid": "11aa22bb", "seq": 6}
```

`state`, `error_code` and `error` are always present; `hint`, `sid` and `seq`
when they apply.

### Error codes

`error_code` is the field to branch on. The daemon sends some of these
([protocol.md](protocol.md#response-fields)); the client sets the rest.

| Code | Where it appears | Meaning |
|---|---|---|
| `session_not_found`, `no_sessions`, `session_unreachable`, `ambiguous_ref`, `no_session_ref` | every verb that takes `-s` | The session ref could not be resolved to one live session. `session_unreachable` also covers a ref bound to a daemon that does not answer to it now; nothing is sent to another daemon that reports it |
| `unbound_ref` | every verb that takes `-s` | A daemon reports a session under that ref, but this client never bound it there (a session created from another machine, or bound by an older client). Nothing was sent; the hint names `hauntty connect <target> --name <name>` |
| `client_state_rejected` | every verb that takes `-s` | The client's record, `~/.hauntty/targets.json`, is not a regular file of the calling account that only it can write, or is larger than 1 MiB. Only a forwarded socket's own SID resolves until it is fixed |
| `session_not_bound` | `connect`, `spawn` | The session exists but could not be bound on this client: the host reports a session ID recorded here for another target (`connect` forwards nothing then), or the record could not be written |
| `host_ref_rejected` | `--each` | A host was given where a SID or a session name is required |
| `session_busy` | `exec`, sweeps | Sent by the daemon: an earlier command still runs on the session |
| `seq_used` | `exec` | Sent by the daemon: the request named a sequence number that is not above every number the session has used. The `hauntty` client never sends one |
| `primary_has_sessions` | `kill` | Sent by the daemon: the kill would end its primary while other sessions are alive, and did not carry `stop_daemon` (`kill --daemon`) |
| `usage` | every verb | A flag or a combination of flags is invalid. The daemon also sends it for a `timeout_s` outside 0 to 604800 (`-t` above seven days) and for an `inventory` request field that fails validation |
| `exec_failed` | `exec`, `exec --each`, `wait --until` | The command could not be sent or acknowledged |
| `transport_lost`, `client_timeout` | `exec`, `exec --each` | The connection dropped, or the client's read deadline expired, after the command was acknowledged. The command may still be running |
| `timeout` | `inventory`, staged runs | The call's deadline was spent before the work could run or finish |
| `no_such_seq` | `wait --seq` | Sent by the daemon: the session has not issued that command number |
| `libvirt_absent` | guest verbs, sweeps | Sent by the daemon: the host has no libvirt |
| `guest_deadline` | `guest exec`, guest rows of sweeps and `run` | Sent by the daemon (a guest row: also when this client stopped waiting for the daemon): the command did not finish within `-t`. The daemon stopped waiting and sent nothing to stop it, so it may still be running in the guest |
| `guest_unpack_bound` | `guest exec` | Sent by the daemon: the command ran, and its compressed output unpacks past 4 MiB |
| `guest_reply_too_large` | `guest exec`; daemon, `guest-ssh-keys` | Sent by the daemon: libvirt refused to carry the reply (its message limit). For `guest-ssh-keys`: the user's key list is over 256 KiB, and none of it is returned |
| `file_absent`, `file_denied` | daemon, `pull` and `guest-pull` | Sent by the daemon: nothing is at the path; the account may not read the file. A pull that asks for the path itself, as `ensure` does, gets an absent file as an answer and not as this error, where the daemon can look ([protocol](protocol.md#the-path-itself-and-what-a-file-is-besides-its-bytes)) |
| `guest_channel_broken` | `guest exec` | Sent by the daemon: libvirt holds the guest's agent channel in an error state, on the hypervisor's side; every agent call is refused until it reconnects (restart libvirtd or virtqemud, reboot the guest, or restart its agent) |
| `guest_agent_unavailable` | `guest exec` | Sent by the daemon: no agent answers, the domain has no agent channel, or the image disables `guest-exec` |
| `guest_no_bound` | `guest exec` | Sent by the daemon: the guest lacks the tools that bound a command's output there, so the command was not run |
| `guest_reply_lost` | `guest exec` | Sent by the daemon: the command ran, and its output did not arrive as the wrapper sent it; none of it is returned |
| `guest_exec_failed` | `guest exec`, guest rows of sweeps | Any other guest exec failure, and every failure from a daemon that gives none of the codes above |
| `guest_exec_failed`, `guest_list_failed` | sweeps with `--guests` | A guest command failed over the agent; a hypervisor's guest list failed |
| `daemon_too_old`, `stale_cross_binary` | staged runs | See [Staged runs](#staged-runs) |
| `daemon_lacks_guest_trust` | `logs --vm` | The hypervisor daemon predates the guest-binary trust rule ([compatibility](protocol.md#compatibility-with-an-older-daemon)) |
| `logs_unsupported` | `logs` | The container is a Kubernetes one, or its census row names a runtime or scope `logs` has no command for (it tails docker and podman containers of scope `system` or `user`) |
| `vm_match_unenforceable`, `vm_match_not_applied`, `vm_match_no_match` | verbs with `--vm-match` | See [census.md](census.md#--vm-match) |
| `census_failed`, `census_unreadable` | `inventory` | A target's census failed; a saved census could not be read |
| `kernel_query_failed`, `kernel_log_unreadable` | `kernel` | The query failed; the kernel log could not be read |
| `session_running`, `upgrade_failed` | `upgrade` | A session runs a command and `--force` was not given; the restart failed |
| `spec_invalid` | `ensure` | The change spec (or the flags, or a recipe's parameters) is not valid: the message names the file and the line. Nothing was contacted |
| `spec_missing`, `spec_mismatch` | `ensure --rehearse`, `--yes` | The change spec a plan names is no longer kept, or does not read back as itself (plan again); the change given is not the plan's |
| `no_undo`, `not_rehearsed` | `ensure --rehearse`, `--yes` | The change has an apply and no undo, so it cannot be rehearsed; a cohort of the plan has no standing rehearsal of the same spec (the hint is the `--rehearse=<machine>` call) |
| `undo_missing` | `undo` | The proof names no change record, or the record cannot be used: a part of it is missing, does not read back, is a symlink, or belongs to or can be written by another account. Nothing was touched |
| `change_in_progress` | `undo` | Another call is at work on that change (its roll-out, or an undo of it). Nothing was touched |
| `state_unwritable` | `ensure` | A plan, a spec, a rehearsal or the change record could not be written in the account's state directory. Without its change record a roll-out or a rehearsal does not start; a rehearsal that held and could not be recorded does not count |
| `agent_ssh_disabled` | daemon, `guest-ssh-keys` | Sent by the daemon: the guest's agent does not have its ssh calls enabled. `ensure`'s ssh-key recipe takes its shell form |

## `exec --json` result schema

`hauntty exec --json` prints one object when the command finishes, or
immediately with `state: "started"` under `-w=false`. Illustrative, as a
terminal shows it:

```json
{
  "sid": "11aa22bb",
  "session_name": "build",
  "resolved_via": "name",
  "seq": 7,
  "state": "done",
  "rc": 0,
  "stdout_lines": 4327,
  "stderr_lines": 1,
  "cwd": "/opt/app",
  "background_pids": [12345],
  "elapsed_s": 12.4,
  "duration_ms": 12431,
  "prompts": ["process waiting for terminal input (detected via /proc)"],
  "stdout_ref": "hauntty read -s build --seq 7 --stream stdout",
  "stderr": ["warning: deprecated flag"],
  "stdin_bytes": 64,
  "redactions": 1
}
```

A command whose connection dropped and could not be re-attached prints this
same shape with `state: "detached"`, `error_code` `transport_lost` or
`client_timeout`, and a `hint` naming the `wait` and `read` that collect it.

| Field | Type | Always? | Meaning |
|---|---|---|---|
| `sid` | string | yes | Session the command ran in |
| `session_name` | string | when known | Its name |
| `resolved_via` | string | when known | `sid`, `name` or `host`. `host` means the ref was a host and the command ran in that host's primary session, which may be another caller's |
| `seq` | int | yes | Command number within that session: the handle for `read`, `wait` and `poll` |
| `state` | string | yes | `"done"`, `"started"` for `-w=false`, `"detached"` when the verdict could not be collected (see above) |
| `rc` | int | when done | Exit code. With `timed_out`: `143` = stopped at the `-t` deadline (SIGTERM ended its processes), `137` = one had to be killed, `130` = only the shell was running (a builtin) and was interrupted; the rest of the command line was not run. `-1` = ended without an exit code: the shell exited (an `--inline` script's `exit` or `set -e`), a deadline had to replace it (`timed_out`), the shell never ran it, or it was withdrawn while queued. The command's output still exists; read it by `seq` |
| `stdout_lines` | int | yes | A count, not content. It tells the caller how much there is before it reads any |
| `stderr_lines` | int | yes | The same, for stderr |
| `cwd` | string | when done | Working directory after the command |
| `background_pids` | int[] | only if any | `&` jobs still running; gate on them with `wait --pid` |
| `elapsed_s` | float | yes | Wall-clock seconds (one decimal); `0` while `started` |
| `duration_ms` | int | yes | Wall-clock milliseconds; `0` while `started` |
| `queued_behind` | int | only with `--queue` | The seq this command waited behind |
| `prompts` | string[] | only if any | Interactive prompts detected while running |
| `stdout` | string[] | only if 1 to `--max-lines` lines (default 100) | The content, inlined to save a round trip. Always an array of lines, never a string |
| `stdout_offset` | int | `--tail` only | Index of the first inlined line: `stdout` then holds the last lines of a longer output |
| `stdout_ref` | string | when stdout exists but is not inlined | The `hauntty read …` command that fetches it |
| `stderr`, `stderr_ref` | string[], string | as for stdout | stderr, same rules |
| `redactions` | int | only if any | Credential occurrences masked in the record (stdin payload, `--redact`) |
| `timed_out` | bool | only if true | The `-t` deadline ended the command and the rest of its command line (`error` says otherwise when the line went on: its own SIGINT trap in the session shell) |
| `reattached` | bool | only if true | The connection dropped mid-command and the client re-attached by seq |
| `stdin_bytes` | int | only if used | Size of a `--stdin-file` payload. The payload itself is never recorded |
| `error` | string | only on failure | Human-readable failure (timeout, shell death, a command the shell never ran). A command that reached its deadline while its state was `unknown` says here what could not be inspected |
| `error_code`, `hint` | string | `detached` only | Why the verdict is missing, and how to collect it |

`stdout_lines` is a count and `stdout` is the body. A result with
`stdout_lines: 4327` and no `stdout` key is normal: the output was too large
to inline, not missing.

### `--lean`

`exec --json --lean` (or `HAUNTTY_LEAN=1`) prints the same object without the
fields a caller does not need. Dropped:

| Field | When |
|---|---|
| `elapsed_s` | always; `duration_ms` carries the same wall time |
| `sid` | when `session_name` is present (either addresses the session) |
| `resolved_via` | unless it is `"host"`. That value is kept: it says the command ran in a host's primary session, possibly another caller's shell |
| any field at its zero value | `0`, `""`, `false`, `null`, `[]`, `{}`, e.g. `stderr_lines: 0` |

Never dropped, at any value: `rc`, `state`, `seq`, `stdout_lines`, `error`,
`error_code`, `hint` and, in `--each` rows, `target` and `via`. Key order is
preserved. `echo hi` with `--json --lean`, piped:

```json
{"session_name":"build","seq":8,"state":"done","rc":0,"stdout_lines":1,"cwd":"/opt/app","duration_ms":62,"stdout":["hi"]}
```

## `exec --each` result schema

`hauntty exec --each <ref>[,<ref>...] [--guests] --json "cmd"` runs one command
(or `--script`) concurrently in each named session, and with `--guests` in
every running guest of those sessions' hypervisors whose agent permits exec.
It is client-side only: N ordinary `exec` and `guest-exec` requests. It prints one object. Illustrative:

```json
{"results":[
  {"target":"node02","via":"session","sid":"11aa22bb","session_name":"x-node02","seq":12,"rc":0,"stdout_lines":3,"stderr_lines":0,"stdout":["…","…","…"],"duration_ms":81},
  {"target":"node03","via":"session","sid":"22bb33cc","session_name":"x-node03","stdout_lines":0,"stderr_lines":0,"error_code":"session_busy","error":"…","hint":"hauntty wait -s x-node03 --seq 4; or re-run with --queue"},
  {"target":"node02/gw01","via":"guest-agent","rc":0,"stdout_lines":240,"stderr_lines":0,"stdout_truncated":240,"duration_ms":412,"hint":"a guest has no seq to read back: …"}],
 "skipped":[{"target":"node02/db01","reason":"guest-exec is disabled in the guest"}],
 "summary":{"targets":3,"ok":1,"failed":2,"skipped":1,
   "coverage":[{"hypervisor":"node02","domains":8,"running":2,"ran":1,"skipped":1}],
   "all_running_guests":false}}
```

**Top level.**

| Field | Meaning |
|---|---|
| `results[]` | One row per target: session rows in the order given, then guest rows sorted by hypervisor, then domain |
| `skipped[]` | Every running guest the sweep did not run in, with the `reason` (no agent, guest-exec disabled). Stopped domains are neither run nor listed. Omitted when empty |
| `summary` | Counts and, with `--guests`, coverage |
| `warnings[]` | One line per hypervisor daemon that predates the guest-binary trust rule (see below). Omitted when empty |

**Row fields.**

| Field | Meaning |
|---|---|
| `target` | The session's host, or `<hypervisor>/<domain>` |
| `via` | `session` or `guest-agent` |
| `sid`, `session_name`, `seq` | Session rows only |
| `rc` | Absent when the target never ran |
| `stdout_lines`, `stderr_lines` | Counts |
| `stdout`, `stderr` | Inlined lines: at most `--max-lines` (default 100). `--tail N` inlines the last N of a longer stdout, with `stdout_offset` |
| `stdout_truncated`, `stderr_truncated` | Lines not inlined |
| `stdout_ref`, `stderr_ref` | Session rows: the `hauntty read` command for the rest. A guest has no seq, so its rows carry a `hint` instead |
| `duration_ms`, `timed_out` | As in `exec --json` |
| `agent_truncated` | Guest rows: the output was cut inside the guest at the guest reply bound (3 MiB − 64 KiB, [bounded replies](protocol.md#bounded-replies)) |
| `error_code`, `error`, `hint` | Why the row failed, and what to do |
| `attempts` | See [Transport retries](#transport-retries) |

`--lean` applies per row.

**`summary`.**

| Field | Meaning |
|---|---|
| `targets`, `ok`, `failed` | `ok` counts rows with no error and `rc` 0; every other row is `failed` |
| `skipped` | Length of `skipped[]`; omitted when 0 |
| `retried` | Rows that took more than one try; omitted when 0 |
| `coverage[]` | `--guests` only. Per hypervisor: `domains` (any state), `running`, `ran` (running guests the command ran in), `skipped`, and `list_failed` when the guest list itself failed |
| `all_running_guests` | `--guests` only. True only when every running guest on every hypervisor was run in |
| `vm_match`, `vms_filtered`, `guest_parallel`, `guest_parallel_min`, `throttled`, `pressure_guard` | With `--guests`: scope and fan-out, also on each `coverage` row ([census.md](census.md#guest-scope-and-guest-fan-out)). With a filter, `coverage[].domains` and `running` count the matching domains and `all_running_guests` means every matching running guest |

**Refs are exact SIDs or session names.** A host ref (`node02`,
`ops@node02`) is refused for the whole call before anything runs
(`error_code: host_ref_rejected`, exit 1): it would resolve to that daemon's
primary session, which may be another caller's shell. A ref matching nothing,
or a name on several daemons, becomes that target's own row
(`session_not_found`, `ambiguous_ref`); the others still run.

**Per-target failure.** A busy session fails alone (`session_busy`) unless
`--queue` is given. A lost transport is `transport_lost` or `client_timeout`,
with the `wait` and `read` hint. A guest that failed is `guest_exec_failed`.
A guest whose command did not finish within the deadline is
`guest_deadline` (the code `guest exec` gives it) with `timed_out: true`
and no `rc`: the daemon stopped waiting and sent nothing to stop the
command, so it may still be running in the guest. It counts in
`summary.failed`, the text counts it in `failed=` (not `unreachable=`) and
writes it `timeout=1 error=guest_deadline`, and the exit status is 1, as for
a host past its deadline. Every row that
timed out, on a host or in a guest, carries a `hint` that names the deadline
and the call that waits longer.
A hypervisor whose guests could not be listed (libvirt present but failing)
is one row `<host>/*` with `guest_list_failed`.

**A host without libvirt is not a failed hypervisor.** Its coverage row is
`{"hypervisor":"node01","domains":0,"running":0,"ran":0,"skipped":0,"note":"no libvirt on this host"}`
and it produces no result row. The client recognises it by the daemon's
`error_code: "libvirt_absent"`. The daemon says "absent" only when no socket
path exists and no qemu process or
`machine-qemu*` scope runs. A socket it cannot stat (EACCES), or a missing
socket beside running qemu guests, is a failed guest list
(`guest_list_failed`).

**One sweep per machine.** Two sessions on the same daemon socket sweep its
guests once. So do two daemons that report the same `machine_id` and the
same hostname (case-insensitive, trailing dot ignored).
Either fact alone is not enough: a cloned hypervisor keeps one or the other.
A target merged onto another daemon gets its own coverage row,
`{"hypervisor":"node02","session":"y-node02","covered_by":"x-node02"}`:
`session` is the merged session, `covered_by` the session whose daemon swept
the machine. Such a row never makes `all_running_guests` false. Daemons
without a `machine_id` are never merged.

**`warnings[]`.** A hypervisor daemon that predates the guest-binary trust
rule answers a guest list by running guest-side hauntty binaries as root,
including a `/tmp/hauntty` that any guest user can plant. The sweep proceeds
and says so, one line per such daemon: `"daemon <ver> on node02 probes guest
binaries without the guest-binary trust rule; upgrade it (ends its
sessions)"`.
Text mode prints the lines to stderr. The same field is in the `kernel --guests` and
`wait --until --guests` objects.

**Guests.** A guest runs the command as root under `/bin/sh -c`, with no
state. A script that needs bash must say so (`bash -c '…'`). `--stdin-file`
cannot be combined with `--guests`: a guest exec carries no stdin.
`--vm-match` and `--guest-parallel` are specified in
[census.md](census.md#guest-scope-and-guest-fan-out).

**Exit status.** 1 when `failed > 0`, or, with `--guests`, when
`all_running_guests` is false (a skipped running guest, a failed guest list).
0 only when everything named ran and every running guest was reached.

Without `--json`, each target prints `== <target> rc=<rc> lines=<n>`
(sessions add `[<name>]`, and ` (N attempts)` when the row was retried), then
its bounded output, and a final `-- N target(s): N ok, N failed` line
(`, N retried after a transport failure` when any was).

### Transport retries

Applies to `exec --each`, `kernel -s/--each`,
`wait --until`, their `--guests` sweeps, and every staged run (`inventory`
included).

A target whose request failed in transport is tried up to 2 more times, after
a pause of 250–500 ms and then 500–1000 ms (jittered). Transport failures
are: EOF or unexpected EOF, connection reset, broken pipe, not connected,
connection refused, an i/o timeout while dialing. Under load a local ssh
forward can accept a connection and close it with nothing behind it.

Retries never extend the call's `-t`. Every try gets only what is left of
that one deadline, and no try starts with less than 1 s of it left. Each path
is retried in one place only: for an `inventory` target, the staged run or
the daemon's census op, never both nested.

| Case | Retried? |
|---|---|
| Anything the daemon answered: an `error` response, `session_busy`, a non-zero `rc` | never |
| A read deadline that expired while waiting for a verdict (`client_timeout`) | never |
| An idempotent request: guest-list, the kernel query on hosts and guests, `wait --until`'s gate, a staged `inventory` or `kernel` run | on any transport failure |
| A session query whose verdict was lost after the ack | not re-run. The client waits for that seq (`wait --seq`) and reads its output on a fresh connection. Only when that cannot be collected either is the query re-sent, after the seq finished and within the same deadline |
| `exec --each`, before the `exec` request is written | yes. The client first makes one `list` round trip on the same connection; a failure while dialing or during that probe is retried, because nothing was sent |
| `exec --each`, once the `exec` request is written | never, not even before the `ack`: the daemon starts the command before it writes the ack |
| `exec --each --guests`, once a `guest-exec` is sent | never: a `guest-exec` has no ack |

An `exec --each` row that failed after its request was written is
`exec_failed` when no ack arrived ("may have started; not re-sent", with a
`list --last-cmd` and `peek` hint), or `transport_lost` after the ack (with
the `wait` and `read` hint).

Fields: a row (`exec --each`, a `kernel` machine) carries `attempts` (int)
only when it took more than one try. `summary.retried` counts those rows. A
`coverage[]` row carries `list_attempts` when its guest list was retried. In
`wait --until` rows the key is `transport_attempts`, because `attempts` there
already counts the condition's tries.

### Selection, groups and the by-output view

All of it is computed in the client: no wire field.

```json
{"selection":{"mode":"on-ask","targets":2,"query":"unit x.service state=active",
              "from":"…/20261201T090000.000Z.json","taken":"2026-12-01T09:00:00Z","level":"guests",
              "not_checked":["hv1/vm-004"]},
 "results":[{"target":"hv1/vm-002","via":"guest-agent","rc":0,"stdout_lines":2,"stderr_lines":0,
             "stdout":["inactive","disabled"],"stdout_text":"inactive\ndisabled"}, …],
 "groups":[{"rc":0,"stdout":["inactive","disabled"],"stdout_text":"inactive\ndisabled","stdout_lines":2,
            "count":2,"machines":["hv1/vm-002","hv1/vm-005"]}],
 "summary":{…}}
```

- **`results[].stdout` is an ARRAY of lines; `results[].stdout_text` is the
  same lines as ONE string** (joined with `\n`; absent when there is no
  output). Each row is keyed `target`.
- **`groups[]`**: the same results, one entry per distinct outcome — grouped
  by (`rc`, the whole stdout, the first line of stderr) — with `count` and
  `machines`. A group with no `rc` is machines that could not be reached
  (`error_code`, `error`); they are never folded into an rc. A row whose
  output was only partly inlined (`stdout_truncated`) is a group of its own:
  what was not compared may differ. Unreachable groups first, then failures,
  then successes, most machines first.
- **`queued_behind`, `waited_ms`** on a row: the command waited behind that
  seq on a busy session (`--queue`; `hauntty run` always queues on the
  caller's own session), for that long — measured to the first status or
  verdict the daemon sent for it, so an upper bound by a few seconds.
- **`selection`** is present when `--on`, `--on-ask` or `--guests-only`
  chose the targets: `mode` (`on` | `on-ask` | `guests-only`), `targets`,
  and for `--on-ask` the `query`, the census `from` / `taken`, the `level` it
  answered at and `not_checked[]` — machines that census could not read,
  which are NOT targets. `left_out[]`: machines named that `--vm-match`
  excluded. `kernel --json` and `wait --until --json` carry the same
  `selection`.
- `--dry-run --json` prints `{"selection":{…,"dry_run":true,"machines":[…]},
  "skipped":[…]}` and runs nothing.
- `--by-line --json` adds `by_line`: `{"lines":[{"line","count","of",
  "machines"}],"common":n,"masked":["n","t"],"partial":[…]}`.
- Exit status: 0 when the command ran everywhere and succeeded; 1 when it
  failed (rc ≠ 0, or a timeout) on a machine it ran on; 3 when it succeeded
  wherever it ran but a target could not be reached or a running guest was
  skipped.
- Without `--json` (and with no format flag), a fan-out over three or more
  machines — two in the agent profile — prints the by-output view
  (`# hauntty exec by-output v1 …`), and in the agent profile the by-line
  view when whole outputs give more than eight groups; one machine, in the
  agent profile, prints the one-target form. The text grammar is §10 of the
  [census data contract](census-contract.md).
- Refusals before anything runs: `target_not_runnable` (a machine named is
  not a running, exec-capable guest or a host of these sessions — each named
  with why, and the `--on` list that can be run; a host name that fits two
  sessions of the call is refused the same way), `census_stale` (`--on-ask`:
  older than `--max-age`), `census_missing`, `no_targets`; exit status 2 for
  an `--on-ask` query that cannot be read or was not answered.
- `hauntty run --json` is the same object over the front door's list: a
  machine of the list that cannot be run in is a row of its own with
  `error_code: "not_runnable"` and the reason in `error` (it counts as
  failed, and the exit status is 3 when everything else succeeded). Its
  refusals: `no_match` (a pattern or a guest name that names no domain of
  its host), `ambiguous_host` (two machines that call themselves the same),
  `target_not_runnable` (nothing on the list can be run in).

`hauntty exec --schema` prints the JSON Schema of one result and of the
`--each` object ([docs/schema/exec-v1.schema.json](schema/exec-v1.schema.json)).

## The caller profile

Client-side presentation, no wire field. `agent` | `human` |
`script`, resolved once per invocation: `--profile`, `HAUNTTY_PROFILE`, an
agent harness (`AI_AGENT` or `CLAUDECODE` set), a terminal = human, else
script. The authoritative text is §11 of the
[census data contract](census-contract.md).

- **`--json` envelopes** carry `"profile":"agent"|"human"` as their last
  property; in the script profile they are byte for byte what they were (no
  such property). `capabilities --json` carries it in every profile.
- **Agent profile, no format flag** — text, not JSON: `exec` prints `rc=<n>
  lines=<n> [stderr=<n>] [timeout=1] [bg=<pids>] [cwd=<dir>] [ref=<read
  command>] [queued_behind=<seq> waited=<d>]` and then the command's stdout;
  a fan-out prints by-output from two targets; `connect` / `spawn` / `kill` /
  `wait` print one key=value line per session or target; an error is one
  stderr line `error: <code>: <what> — next: <command>`. Stdout is bounded
  (`HAUNTTY_OUTPUT_BUDGET`, default 24576 bytes; a `# cut: <n> more … — <how
  to get the rest>` line closes a cut output) and written once whatever it
  is — a terminal, a pipe or a regular file. It ends with `next: <the
  following step>`, which keeps the scope of the call (`--no-hints`; none
  after `--once`).
- **`--from last`** (`inventory`, and `exec --on-ask`): the newest census
  this user saved, recorded in `~/.hauntty/census/LAST` (`{"flat","json",
  "label","sessions":[…],"guests","taken","reach","caller"}`). `exec
  --on-ask` with no `--each` runs through its `sessions` only when this
  caller took it. Errors: `census_missing`, `census_stale`.

## `health --json` and `capabilities --json`

These two print a wire type as it arrived:
[HealthInfo](protocol.md#healthinfo) and
[Capabilities](protocol.md#capabilities).

A GPU reading the driver did not give is absent, never 0: a card in MIG
mode has no `util_gpu_pct` or `util_mem_pct`, and `util_note` says why
([GPUInfo](protocol.md#gpuinfo)). The client prints the object through its
own types, so a client before 0.11.4 prints such a card with
`"util_gpu_pct": 0` and without `util_note`, whatever the daemon sent.

## Guest verbs

`guest exec --json` prints the [GuestResult](protocol.md#guestresult) of the
reply. `guest ls --json` prints the array of
[GuestInfo](protocol.md#guestinfo). The other guest verbs print shapes the
client builds.

### Worked example — `guest exec --json`

```bash
hauntty guest exec -s node02 --vm app01 --json "systemctl is-system-running; df -h / | tail -1"
```

Illustrative:

```json
{
  "vm": "app01",
  "transport": "guest-agent",
  "rc": 0,
  "stdout": [
    "running",
    "/dev/vda2        39G  7.4G   30G  20% /"
  ],
  "reply": "gzip",
  "elapsed_s": 0.11
}
```

The object has no `sid`, `seq`, `cwd` or `background_pids`, by design: the
next `guest exec` starts from nothing again. `reply` says whether the output
came back compressed (`gzip`) or as written (`plain`); the lines and `rc` are
the same either way ([compressed replies](protocol.md#compressed-replies)).

**Exit status.** 0 when the command ran in the guest, whatever its `rc`
(read `rc`), as for a plain `exec`; 1 when it could not be run or its reply
was lost (with `--json`, one error object with its `error_code`).

A failure is one JSON object on stdout too ([the shape above](#rules-common-to-every---json)),
with the `error_code` the daemon gave it (`guest_deadline`,
`guest_unpack_bound`, `guest_reply_too_large`, `guest_channel_broken`,
`guest_agent_unavailable`, `guest_no_bound`, `guest_reply_lost`), a session
error, `usage`, or `guest_exec_failed` from a daemon that gives none:

```json
{"state": "error", "error_code": "guest_deadline", "error": "guest-exec: command did not finish within 3s; hauntty stopped waiting and sent nothing to stop it, so it may still be running in the guest"}
```

Output past the guest reply bound (3 MiB − 64 KiB: stderr a quarter of
it, 770,048 bytes, stdout the rest less 4 KiB, 2,306,048 bytes, counted
compressed; sent plain, each a 64th less, 2,270,016 and 758,016) is cut
inside the guest. The result then carries
`"truncated": true` and a `cut` object, and `rc` is still the command's
([bounded replies](protocol.md#bounded-replies)):

```json
"truncated": true,
"cut": {"bound": 3080192, "stdout_bytes": 8388608, "stdout_returned": 2306048, "stderr_bytes": 0, "stderr_returned": 0}
```

### Worked example — `guest ls --json`

```bash
hauntty guest ls -s node02 --json
```

Illustrative:

```json
[
  {
    "name": "gw01",
    "uuid": "4a1f2b90-6c7d-4e21-9f38-b5d0c1a27e64",
    "state": "running",
    "vcpu": 2,
    "mem_mib": 4096,
    "ips": ["198.51.100.32"],
    "agent": {
      "present": true,
      "version": "8.2.2",
      "exec": true,
      "file_io": true,
      "hostname": "gw01",
      "arch": "x86_64",
      "reply": "gzip"
    },
    "hauntty": {
      "path": "/tmp/hauntty-agent",
      "sha256": "3f7c2a9d1e5b8046a2c9f3d17b4e0c85d6a1f92b3c4e5d6a7b8c9d0e1f2a3b4c",
      "version": "hauntty v0.11.4 (…)",
      "current": true,
      "trust": "digest"
    }
  },
  {
    "name": "db01",
    "uuid": "b0e4d182-3a55-4c07-8ad9-71f6c2e5093b",
    "state": "shut off"
  }
]
```

`guest ls --json` always prints an array, `[]` when the host has no domains,
so "no guests" and "the field is missing" cannot look the same. A domain that
is not running carries no `agent` block. A running domain read over the
read-only libvirt socket carries `agent: {present: false, detail: "read-only
libvirt socket …"}`, which means "cannot ask", not "no agent".

Against a daemon that predates the guest-binary trust rule the array is
unchanged and the client prints the same warning to stderr, in both modes
([compatibility](protocol.md#compatibility-with-an-older-daemon)).

With `--vm-match` or `--guest-parallel`, `guest ls --json` and
`guest deploy --json` keep their shapes; the scope and fan-out lines go to
stderr.

### Client-side `--json` shapes

- **`push --json`, `pull --json`** print one flat object: `op` (`"pushed"` or
  `"pulled"`), `path`, `size`, `mode` (a 4-digit octal string, e.g.
  `"0644"`), `sha256`, and `local` (the local file).
- **`guest push --json`, `guest pull --json`** print the same object with
  `vm` and `transport` added. They do not print the `GuestResult` envelope.
- **`guest deploy --json`** prints one object for `--vm` and an array for
  `--all`. Branch on the flag that was passed, not on the value received.
- **`logs --json`** prints one object: `vm` (only with `--vm`), `node`,
  `runtime`, `scope`, `id`, `name`, `tail`, `rc`, `lines[]`. `lines` is always
  an array, `[]` when the container logged nothing. `logs --vm` needs the
  daemon's own census over the agent, so against a daemon that predates the
  guest-binary trust rule it is refused with
  `error_code: daemon_lacks_guest_trust`.

## Staged runs

Design: [ADR-0005](adr/0005-staged-binaries.md).

A staged run executes the client's own build through a session whose daemon
is older. It needs no wire change: it is `exec`, `push` and `read`. `inventory` stages when the session daemon's
`daemon_version` is older than the client (not a rebuild of the same commit,
not newer, never for a development client). `kernel` always runs
`kernel --self` this way on hosts, because the daemon has no op for it.

Preconditions. Each is refused with a reason, not worked around:

- The session was named by SID or name, as confirmed by the daemon's own
  `list`. A host ref or an unconfirmed match never stages; the census says so
  in `staged.note`.
- The daemon honours `if_busy` and runs a subshell exec
  ([compatibility](protocol.md#compatibility-with-an-older-daemon)).
  Otherwise `error_code: daemon_too_old`: the census falls back to the
  daemon's own, and `kernel` reports that host unreachable.
- The cross binary beside the client (`hauntty-<os>-<arch>`) is the client's
  own build: the `-ldflags` stamp in its embedded build info (`main.version`,
  `main.commit`, `main.buildDate`) equals the client's. Otherwise
  `error_code: stale_cross_binary`, naming both builds.

Then:

1. One probe `exec` (subshell, `if_busy: "fail"`): `uname -sm`, `id -u`, and
   the sha256 of the `/tmp/hauntty-staged-<uid>-*` files that are regular,
   executable, not symlinks, and owned by the session user. `/tmp/hauntty` is
   never a candidate, even when it is this build: another `connect` can
   `mv -f` over it.
2. If none has the digest of the client's binary for that platform, one
   `push` to `/tmp/hauntty-staged-<uid>-<version>-<sha8>`, mode 0755, digest
   verified.
3. One `exec` of `p=…; [ ! -L "$p" ] && [ -f "$p" ] && [ -O "$p" ] && sha256
   check || exit 97; "$p" inventory --self --json …` (exit 97 re-stages
   once), then a `read` of its stdout. A staged run writes its own staged
   file and nothing else.

`--via-agent` is never delegated to a daemon that predates the guest-binary
trust rule. When the staged census is not taken (`--no-staged`, a host ref,
an unconfirmed session, a daemon too old to stage through, a development
client, a staged run that failed), the daemon answers, and such a daemon's
own `--via-agent` census would run guest-side binaries without the rule. It is asked for the
host census only (`nest_agent: false`). The census then carries, in
`warnings`, the blind spot `guests not censused over the agent: daemon <ver>
lacks the guest-binary trust rule (upgrade the daemon, or fix staging:
<reason>)`, so `visibility.complete` is false.

## `kernel --json` result schema

`hauntty kernel -s REF | --each REFS [--guests] [--json]` prints one object:
`machines[]`, `summary`, and with `--guests` also `skipped[]` and
`warnings[]`. Each entry of `machines` is one `KernelReport`
(`internal/protocol/messages.go`); `kernel --self --json` prints exactly one
of those. Illustrative:

```json
{"machines":[
  {"machine":"node03","via":"staged-binary","binary":"/tmp/hauntty-staged-1000-v0.11.4-ab12cd34 v0.11.4","source":"journal",
   "priority":"err","since":"boot","ring_wrapped":true,
   "ring":{"journal_lines":82079,"dmesg_lines":2904,"dmesg_first_s":9866.1,"dmesg_readable":true},
   "total":6151,"groups":[{"pattern":"NVRM: GPU <pci> is already bound to vfio-pci.","count":6144,"priority":"err","facility":"kern",
     "first":"2026-01-14T22:30:30Z","last":"2026-01-15T01:25:10Z","sample":"NVRM: GPU 0000:c1:00.0 is already bound to vfio-pci."}],
   "notes":["ring buffer wrapped: dmesg holds 2904 line(s) from 9866s after boot, the journal 82079 — counts here come from the journal and are complete"]},
  {"machine":"node03/app01","via":"guest-shell","source":"journal-shell","priority":"err","since":"boot","ring_wrapped":false,
   "total":3,"injected":2,"groups":[
     {"pattern":"NVRM: Xid (PCI:<n>:<n>:<n>): <n>, pid=<n>, name=python<n>, GPU has fallen off the bus.","count":1,"priority":"err",
      "facility":"user","userspace_injected":true,"first":"…","last":"…","sample":"NVRM: Xid (PCI:0000:06:00): 79, …"}]}],
 "summary":{"machines":9,"with_errors":4,"clean":5,"unreachable":0,"ring_wrapped":2,"all_running_guests":true,"coverage":[…]}}
```

| Field | Meaning |
|---|---|
| `machine` | The machine the report is about: the host, or `<hypervisor>/<domain>` for a guest |
| `binary` | The hauntty that produced the report, path and version, when one did (`staged-binary`, `guest-binary`) |
| `via` | How the report was obtained; see the table below. Absent on a host that could not be reached |
| `source` | `journal` or `sudo-journal` (`journalctl -k -b`), `dmesg` or `sudo-dmesg` (`dmesg -r`; no journal), each with a `-shell` suffix from the shell query; `none` |
| `priority`, `since` | The threshold (that level and more severe; default `err`) and the window (`boot`, or an RFC3339 instant from `--since 6h`) |
| `ring_wrapped`, `ring` | The ring buffer lost this boot's beginning: its oldest record is more than 1 s after boot, or dmesg holds less than half the journal's kernel lines. `ring` carries the evidence: `journal_lines` and `dmesg_lines` (kernel lines the journal holds for this boot, and those the ring buffer still has), `dmesg_first_s` (seconds since boot of the oldest record the ring kept; `0` = the boot's start is still there), `dmesg_readable` (`false`: dmesg could not be read, so the ring's state is unknown) and an optional `note`. With a journal the counts are complete; without one they are a lower bound |
| `total`, `injected` | Matching lines; of those, lines with a syslog facility other than `kern` |
| `groups[]` | Largest first, at most 40 (`groups_truncated` counts the rest). `pattern` is the message with PCI addresses replaced by `<pci>`, `0x…` by `<hex>`, digits by `<n>`. A group never mixes facilities; `priority` is the worst in the group. Each group also carries `count`, `facility` (`kern`, `user`, `daemon`, …, `unknown`), `first` and `last` (RFC3339, the group's time span) and `sample` (one original line) |
| `userspace_injected` | On a group: its lines were written to `/dev/kmsg` by a process (facility other than `kern`). They look like kernel messages in dmesg and `journalctl -k`, and are not |
| `notes` | Plain-language remarks on the report, e.g. that the ring buffer wrapped and the counts come from the journal |
| `error_code`, `error` | The machine could not be asked or its log could not be read (`session_busy`, `session_not_found`, `daemon_too_old`, `stale_cross_binary`, `kernel_query_failed`, `kernel_log_unreadable`, …) |
| `attempts` | Tries the machine's query took when a transport failure was retried; omitted = one. See [Transport retries](#transport-retries) |
| `summary` | `with_errors` (at least one line that is not userspace-injected) + `clean` + `unreachable` = `machines`. `injected_only` is a subset of `clean`. `retried` counts machines with `attempts`. `coverage` and `all_running_guests` are as in `exec --each --guests`: a host without libvirt adds no machine, and a merged target is a `covered_by` row |
| `warnings` | Top level, `--guests` only, omitted when empty: hypervisor daemons that predate the guest-binary trust rule, as in `exec --each --guests` |

`via`:

| Value | Meaning |
|---|---|
| `staged-binary` | A host, through the caller's session ([Staged runs](#staged-runs)) |
| `guest-binary` | The guest's own hauntty. It runs only under the guest-binary trust rule ([GuestBin](protocol.md#guestbin)): its digest is one of the client's linux builds, or it is root-owned and writable by no one else; either way from a root-private copy |
| `guest-shell` | A POSIX sh and awk query, for a guest with no such binary or one that predates the verb |
| `self` | `kernel --self` |
| `guest-agent` | A guest whose query failed over the agent before either form answered; the row carries `error_code` |

The shell query prints `T <total> <injected>` only on success and
`F <reason>` when the journal export, the dmesg read or awk failed. No `T`
line, or any `F`, is `kernel_query_failed`, never a clean machine. A journal
export record without `PRIORITY` (a fragment of a binary `MESSAGE`) is not
counted as a line.

**Exit status.** 1 when `unreachable > 0`, or with `--guests` when
`all_running_guests` is false; else 0. A machine with kernel errors is a
finding, not a failure. `-t` is per machine and defaults to 4 minutes, which
is above the worst case of `kernel --self` (three reads of up to 30 s, each
retried once: 180 s). `-s` defaults to `$HAUNTTY_SID`.

## `bmc --json` result schema

`hauntty bmc <address>… --json` prints `{bmcs: [report…], summary}`; `bmc
--self --json`, the form a staged run executes, prints one report. A report
is `redfish.Report` (`internal/redfish/report.go`); `schema` is `bmc/v1`,
and within `v1` fields are only added. Illustrative, cut:

```json
{"bmcs":[{"schema":"bmc/v1","bmc":"192.0.2.16","via":"client","read_at":"2026-01-15T02:33:27Z","duration_ms":14003,"requests":460,
  "tls":{"mode":"pinned","fingerprint":"sha256:3f1c…9a07"},"auth":"basic",
  "service":{"vendor":"Example","product":"Example Redfish Server","redfish_version":"1.11.0","uuid":"…"},
  "counts":[{"kind":"system","n":1},{"kind":"memory","n":8},{"kind":"pcie_device","n":37}],
  "parts":[
   {"kind":"system","path":"/redfish/v1/Systems/node03","name":"System","state":"Enabled","health":"OK",
    "blank":["manufacturer","model","serial"],"facts":{"uuid":"22bb33cc-…","bios_version":"V2.04","power_state":"On","memory_gib":"96"}},
   {"kind":"memory","path":"/redfish/v1/Systems/node03/Memory/DIMM0","name":"P0_CHA_DIM1","manufacturer":"Example RAM",
    "serial":"SN-0001","part_number":"EX-16G","state":"Enabled","health":"OK","facts":{"capacity_mib":"16384","operating_mhz":"4800","type":"DDR5"}},
   {"kind":"memory","path":"/redfish/v1/Systems/node03/Memory/DIMM2","name":"P0_CHD_DIM0","state":"Absent"},
   {"kind":"pcie_device","path":"/redfish/v1/Chassis/node03/PCIeDevices/00_41_00","name":"00_41_00","state":"Enabled",
    "facts":{"ids":"10de:2bb4 sub 10de:204c,10de:22e8 sub 10de:0000","link":"Gen5 x16","functions":"2","class":"DisplayController"}},
   {"kind":"fan","path":"/redfish/v1/Chassis/node03/Thermal#/Fans/1","name":"SYS_FAN_1","state":"Absent"}],
  "firmware":[{"component":"BMC","version":"2.01.00","source":"firmware_inventory","path":"/redfish/v1/UpdateService/FirmwareInventory/BMC","updateable":true}],
  "bios":[{"path":"/redfish/v1/Systems/node03/Bios","registry":"…","attributes":{"…":"…"},"pending":{"FanFloor":30}}],
  "logs":[{"path":"/redfish/v1/Managers/bmc/LogServices/SEL","name":"IPMI SEL","type":"SEL","entries":202,"max_records":4096}],
  "sources":{"read":457,"blind_spots":[{"path":"/redfish/v1/Oem/Example/InventoryData","status":"denied","oem":true,"http":403,"error":"…"}]},
  "complete":true,"notes":["…"],"warnings":["the BIOS or the BMC vendor has fields this account cannot read: …"]}],
 "summary":{"bmcs":1,"complete":1,"incomplete":0,"failed":0}}
```

| Field | Meaning |
|---|---|
| `bmc`, `via`, `vantage` | The address as dialled; `client` (read in the client's process) or `staged-binary` (read on the session host named by `vantage`) |
| `read_at`, `duration_ms`, `requests` | When the read started (the reader's clock), how long it took, and the GETs attempted (one the transport refused counts too) |
| `tls` | `mode`: `verified` (chains to the system's or `--ca-file` roots and names the address), `pinned` (`--pin`), `unverified` (`--insecure`, with a warning); `fingerprint`: SHA-256 of the certificate the BMC presented |
| `auth` | `basic` (an account was given) or `none` |
| `service` | The service root: vendor, product, Redfish version, service UUID |
| `counts` | Parts per kind, in the order of `parts` |
| `parts[]` | One per thing the BMC reports. `kind` is one of `system`, `chassis`, `manager`, `cpu`, `gpu`, `accelerator` (any other processor type: FPGA, DSP, …; `facts.type` says which), `memory`, `storage_controller`, `drive`, `volume`, `pcie_slot`, `pcie_device`, `pcie_function`, `network_adapter`, `network_port`, `network_function`, `host_nic`, `bmc_nic`, `host_interface`, `usb_controller`, `usb_port`, `graphics_controller`, `power_supply`, `power`, `voltage`, `fan`, `temperature`, `sensor`, `secure_boot`, `certificate`, `account`, `protocols`, `other` (any other resource that names a manufacturer, model, serial or part number). `path` is the resource, with `#/<array>/<n>` for a member of an array inside one. `manufacturer`, `model`, `serial`, `part_number`, `sku`, `firmware` are omitted when not served; `blank` names those the BMC served as spaces or a placeholder (`N/A`, `Unknown`). `state` and `health` are Redfish `Status`. An `Absent` part keeps only its name and location. `facts` are the kind's own values as strings (a system's `uuid`, lowercased; a DIMM's `capacity_mib`; a device's `ids` as `vendor:device sub subvendor:subdevice`; a fan's `reading` and `units`; a certificate's `not_after` and `expired`) |
| `firmware[]` | Every version the BMC reports: the firmware inventory (`source: firmware_inventory`, with `updateable` and `release_date` when served) first, then versions carried by a part (`source` is its kind: `system` for the BIOS, `manager`, `storage_controller`, `drive`, `pcie_device`, `cpu` for microcode) |
| `bios[]` | Per system: the attribute registry, the current attributes, and `pending`: staged settings that differ from the current ones (what the next boot would apply) |
| `logs[]` | Log services: `entries` (the count of the entries collection), `max_records`, `overwrite`, `enabled`. The entries themselves are in `resources` with `--all` |
| `sources` | `read`: resources answered. `blind_spots[]`: `path`, `status` (`denied` 401/403, `absent` 404, `refused` 405, `truncated` past 8 MiB, `error`), `oem` (`true` for a vendor resource, under an `/Oem/` path), `http`, `error`. `unvisited` and `budget` (`resources` or `time`) when a budget ran out |
| `complete` | `false` when any blind spot other than `absent` or a `denied` vendor (`oem`) resource, or a budget, left something unread. A denied vendor resource adds a warning instead: some BMCs keep resources that only the BIOS's own account may read |
| `notes`, `warnings` | Plain-language remarks (a blank FRU, the BMC's clock, a slot label served twice, credential bootstrapping on the host interface); warnings also go to stderr |
| `resources` | With `--all`: every body read, by path |
| `error_code`, `error`, `hint` | The BMC could not be read at all: `bmc_tls_unverified` (the hint is the `--pin` to give), `bmc_unreachable`, `bmc_auth_failed`, `bmc_not_redfish`, `bmc_bad_address`, `bmc_bad_option` (a `--pin` or `--ca-file` that cannot be used), `bmc_timeout`, `bmc_staged_failed`, or a session error of the staged run (`session_busy`, …) |
| `summary` | `complete` + `incomplete` + `failed` = `bmcs` |

Every report that was read (one with no `error_code`) is also saved, with
or without `--json`, as `~/.hauntty/bmc/<address>/<UTC>.json`: the same
report object, one per file, without `resources`. The client saves it, a
read from a session host included; a `--self` run never does. The newest 20
of each BMC are kept; `--no-save` skips it. `hauntty ask` reads the newest
of each BMC to answer `bmc`, `hw` and `fw` questions
([census.md](census.md#bmc-reports-in-answers)). A file there that is not a
`bmc/v1` report is skipped, and a note says so.

## `upgrade --json` schema

`hauntty upgrade [targets…] --json` prints the plan; with `--yes`, the
result. It is client-side only: the plan is each daemon's `list`, the restart
is `kill` and a bootstrap, and the re-creation is `spawn` (with the old name)
and one `exec` of `cd -- '<cwd>'` per session. Illustrative:

```json
{"client_version":"hauntty v0.11.4 (5d6e7f8, …)","executed":true,
 "hosts":[{"target":"node03","status":"upgraded","daemon_version":"hauntty v0.11.4 (1a2b3c4, …)",
   "now_running":"hauntty v0.11.4 (5d6e7f8, …)","reached_via":"forward",
   "sessions":[{"name":"build","sid":"11aa22bb","primary":true,"cwd":"/home/ops"},
               {"name":"deploy","sid":"22bb33cc","cwd":"/srv/gone"}],
   "sessions_restored":[{"name":"build","sid":"33cc44dd","old_sid":"11aa22bb","primary":true,"cwd":"/home/ops","cwd_restored":true},
                        {"name":"deploy","sid":"44dd55ee","old_sid":"22bb33cc","cwd":"/srv/gone","cwd_restored":false,
                         "note":"cwd /srv/gone not restored (…No such file or directory); the session starts in its home directory"}]}],
 "not_preserved":"each session is re-created under its name in its working directory; environment variables, …",
 "summary":{"hosts":1,"up_to_date":0,"stale":1,"unreachable":0,"upgraded":1,"sessions_restored":2,"cwd_not_restored":1}}
```

| Field | Meaning |
|---|---|
| `client_version`, `executed`, `force` | The client's version; whether `--yes` was given; whether `--force` was (omitted when not) |
| `status` | `up_to_date`, `stale` (plan), `no_daemon` (connect will start one), `unreachable`, and after `--yes`: `upgraded`, `refused` (a session runs a command; `error_code: session_running`, exit 1), `failed` (`error_code: upgrade_failed`) |
| `daemon_version`, `now_running` | What the daemon ran before, and after the restart |
| `reached_via` | `forward` (a local forward reaches the daemon) or `remote-cli` (the host was probed over ssh) |
| `target_guessed` | Only if true: no ssh target is recorded on this client for this daemon, and `target` is the user and host name the daemon reports. Such a row is `unreachable` with `error_code: "target_not_recorded"` and is never upgraded: a reported name is not connected to. Name the target (`hauntty upgrade <user@host>`), or connect once to record it |
| `sessions[]` | Every session the restart ends, primary first: `name`, `sid` (the current one; a restart never keeps it), `primary`, `cwd`, and `running_seq` and `running_for_s` when a command runs now |
| `running_commands`, `would_refuse` | Plan: sessions running a command; `would_refuse` = `--yes` will refuse this host because `--force` was not given |
| `sessions_restored[]` | Re-created sessions: `name`, the new `sid`, `old_sid`, `primary`, the `cwd` it had, `cwd_restored`, and a `note` when the cwd could not be restored (the session is then in its home directory) |
| `sessions_not_restored[]` | `{name, old_sid, reason}`: a session with no name (a daemon that predates names), or a spawn that failed |
| `resident_inventory`, `flags_carried[]` | Result, only when true or non-empty: the restarted daemon was started with `--resident-inventory`; `flags_carried` names the flags it got from the daemon it replaced (`["resident-inventory"]`) rather than from this command |
| `not_preserved` | What no restart carries over: environment variables, shell variables, functions and aliases, background jobs, history, SIDs, seq numbers |
| `summary` | `hosts`, `up_to_date`, `stale` (includes `no_daemon`), `unreachable`, and when non-zero `upgraded`, `refused`, `failed`, `sessions_restored`, `cwd_not_restored`, `sessions_not_restored` |

The running-command check is repeated right before each restart, so a
command started after the plan still refuses. A host reached with no local
forward (`reached_via: "remote-cli"`) is snapshotted from the remote `list`
text, re-run over ssh right before the stop, under the same refusal rule.

**Exit status.** 0 for a plan; with `--yes`, 1 when any host failed or was
refused. `connect <host> --upgrade [--force]` uses the same code path.

## `wait --until` result schema

`wait -s REF --until 'CMD' [--every 1s] [-t 60s] --json` prints one row:

```
{"target","via","met","attempts","elapsed_ms","last_rc","last_output"}
```

With `--each` or `--guests` it prints:

```
{"results":[…],"skipped":[…],
 "summary":{"targets","met","not_met","failed","skipped","retried","coverage","all_running_guests"},
 "warnings":[…]}
```

`coverage` and `warnings` are as in `exec --each --guests`.

- The loop is one remote `exec` (sessions: subshell, `if_busy: "fail"`) or
  one `guest-exec` (guests).
- `last_output` is the last attempt's combined output: its last 20 lines, at
  most 300 characters each.
- A row the client had to send again after a transport failure carries
  `transport_attempts` (2 or more). `attempts` is the condition's own count.
  `summary.retried` counts such rows.
- A running guest that `--guests` could not run in is a target whose gate was
  not met. `summary.skipped` counts these, and they are included in `not_met`
  and `targets`, so `met + not_met + failed = targets`.

**Exit status.** 0 only when every target met and, with `--guests`,
`all_running_guests` is true; else 1. `-s` defaults to `$HAUNTTY_SID` and
takes a SID or a name only.

## `ensure --json` and `undo --json`

**Experimental**: run on one site's lab machines; other systems may behave differently
([validation](validation.md#stated-changes-ensure-undo)).

`ensure` prints one of three objects, all in
[`schema/ensure-v1.schema.json`](schema/ensure-v1.schema.json)
(`hauntty ensure --schema`). `undo --yes --json` prints the third.

**A plan** (`ensure <targets> <change> --json`):

```
{"handle":"a3","name":"syslog-remote","spec":"sha256:4ec721614549","intent":"…","for":"pkg rsyslog version=*",
 "lines":[{"fact":"would change os=debian-13 for=\"…\"","count":3,"of":4,"machines":[…]},
          {"fact":"not for this change reason=\"…\"","count":1,"of":4,"machines":[…]}],
 "unread":[{"area":"the domain is shut off","machines":["hv1/web-9"]}],
 "machines":{"hv1/app-1":{"verdict":"would-change","cohort":"os=debian-13 for=\"…\""},…},
 "no_undo":false}
```

`verdict` is `would-change`, `already`, `cannot` (the change cannot be made
there, or could not be taken back; `why` says which), `cannot-check`,
`not-for` or `unread`; `native` is set where the ssh-key recipe goes through
the agent's own calls. A cohort of hosts carries `kind=host`.

**A rehearsal** (`--rehearse --json`): `{"change","record","name","spec",
"machine","cohort","held","failed_at","why","until","proof"}`. `held` is
true when the machine was changed, found already on a second pass, undone
and left as found; `until` is when the rehearsal stops standing for its
cohort.

**A roll-out** (`--yes --json`, `undo --yes --json`): `{"handle","change",
"record","name","spec","plan","undo_of","rehearsed","canaries","waves",
"stopped","proof","not_shown","machines"}`. `canaries` names the first
machine of each cohort; `waves` lists the machines of each wave, each canary
a wave of its own before the others; `proof` is the lines `{{cN.proof}}`
writes. In both objects `change` is the change id `hauntty undo` takes and
`record` the directory of its undo data
([security model](security-model.md#stated-changes-hauntty-ensure)). Each of
`machines`, and a rehearsal's `proof`, is one machine's proof:

| Field | Meaning |
|---|---|
| `machine` | The census path |
| `outcome` | `changed` (and verified), `already` (in an undo: as it was found, nothing to do), `failed`, `unknown` (a step may still be running there, and the machine was not put back), `cannot`, `unread`, `not-started`, `unverified` (changed; a census `verify` query could not read it; in an undo: undone before, unknown once, and different now, and not touched), `undone` (an undo), `rehearsed` (a rehearsal that held) |
| `failed_at`, `why` | The step that failed and why: `check`, `capture`, `record` (the machine's part of the change record could not be written), `write <path>`, `apply`, `validate`, `reload`, `verify`, `persist`, `check after`, `capture after`, `again` (a rehearsal's second pass), `undo` |
| `undo` | For a machine touched and failed: `undone` (read again, and as it was found), `undo failed at <step>: …`, `undo failed: <what differs>`, `not undone: …` with why nothing was restored (something changed since this change wrote it, or what was sent may still be running), or `not shown to be as before: …` (every step of the undo went through, but the change has no `capture`, and its check command was not seen to pass with the apply in and to fail after the undo). In the proof of an `undo` the same words are in `why`, with `failed_at` `undo`; there this field is `undone`, `undone again` (taken back once more, with `--again`), `as it was found` (outcome `already`), or `differs from what was found, after an undo: …` (outcome `unverified`; `why` says how it differs) |
| `not_compared` | In the proof of an `undo`: `true` where the state the change left was not recorded, so it was not compared before restoring, and an edit made since would have been overwritten |
| `route` | `agent-ssh` or `shell` (ssh-key) |
| `check_before`, `check_after` | The check command's exit code |
| `state_before`, `state_after` | sha256 of what the capture printed (agent route: of the user's keys) |
| `files[]` | `{"path","before","after","before_attrs","after_attrs"}`: sha256 of the previous and the written bytes, or `absent`; and the owner, group and mode before and after, as `uid=0 gid=0 mode=0644`. An attribute field is left out where the file was or is absent, and `after_attrs` also where the owner was not read after the write, because the change did not get that far. A file that was put back has a second entry, from what the undo found to what it restored |
| `steps[]` | Every step: `{"step","at","rc","timed_out","out","error","ms","may_run","skipped"}`; `out` is the last 20 lines, and for a capture its sha256 and size; `may_run` says that what was sent may still be running; `skipped` says why a step was not run, as the reload of an undo in the same run where neither an apply nor the reload was sent. `rc` is left out where the step gave no exit code |
| `started`, `ended` | RFC 3339, UTC |

**Exit status.** A plan: 0, or 3 when a machine was not read or could not
be checked. A rehearsal: 0 when it held, 1 when it did not. A roll-out and
an undo: 1 when a machine is `failed`, `unknown`, `cannot` or `not-started`;
else 3 when one is `unread` or `unverified`; else 0. The plan of an undo: 0,
or 3 when a machine it compares again was not read. A second interrupt
leaves at once with 128 plus the signal's number.
