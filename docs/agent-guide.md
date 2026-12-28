# hauntty for agents

How an LLM agent drives remote hosts through hauntty: procedures, worked
examples and failure modes.

Three texts are compiled into the binary:

| Command | Size | Use |
|---|---|---|
| `hauntty guide` | 3.5 KiB | The brief. Put this one in an agent's context: whatever is in context is re-read on every later turn. |
| `hauntty guide --contract` | about 130 KiB | The contract: every rule, stated once ([source](../internal/cli/guide_contract.md)). |
| `hauntty guide --full` | this document | The manual. Read the section you need. |

Printing any of the three writes the time to `~/.hauntty/guide-read`; for
an hour after, no command ends by offering the guide again.

This document shows how to do things. Where a rule of the contract applies,
it names the contract's section ("the contract, Sessions") instead of
repeating it; `hauntty guide --contract` prints the contract. Because `connect` deploys the binary, the three
texts are on every host too, and each is the guide for the build that
prints it.

## Contents

- **Start here**: questions and changes about machines go through
  [the front door](#answers-and-changes-the-front-door) (`ask`, `run`,
  `fill`, `changed`), which is what the brief teaches; the rest of this
  guide is for one session's work and for what the front door is built on.
  [The model](#the-model-host-session-command),
  [getting it](#getting-and-updating-hauntty), [the lifecycle](#the-lifecycle),
  [`-s`](#addressing-a-session--s),
  [recovering sessions](#losing-and-recovering-sessions),
  [a site's own rules](#a-sites-own-rules-guidelocalmd),
  [with a hook](#with-a-hook)
- **Running commands**: [`exec`](#exec-and-its-result), [scripts](#scripts),
  [secrets](#secrets), [long-running work](#long-running-and-background-work),
  [`wait`](#waiting-wait), [`exec --each`](#one-command-many-targets-exec---each),
  [files](#files-push-and-pull), [a stated change: `ensure`](#a-stated-change-ensure)
- **What hosts run**: [health](#host-health-and-capabilities),
  [answers and changes](#answers-and-changes-the-front-door),
  [the census](#the-census-inventory),
  [a fleet census](#a-fleet-census-in-one-call),
  [containers: crash loops, addresses](#containers-crash-loops-exit-status-addresses-exposure),
  [`--health`](#health-and-gpus-in-the-census---health),
  [`kernel`](#kernel-errors-kernel), [`logs`](#container-logs-logs),
  [server hardware from the BMC](#server-hardware-from-the-bmc-bmc)
- **Guests without SSH**: [`hauntty guest`](#the-guest-transport-hauntty-guest)
- **Operations**: [upgrades](#upgrades), [failure modes](#failure-modes),
  [worked examples](#worked-examples),
  [command reference](#command-reference),
  [drop-in context block](#drop-in-context-block),
  [report what you found](#report-what-you-found)

Schemas are not repeated here. Every `--json` shape is in
[json-output.md](json-output.md), the census in [census.md](census.md), and
the wire protocol in [protocol.md](protocol.md). The census line formats are
in [census-contract.md](census-contract.md), which `hauntty inventory
--contract` prints. The trust model is in [SECURITY.md](../SECURITY.md).

---

## The model: host, session, command

- **Host**: a remote machine reached over ssh (`user@host`).
- **Session**: a persistent PTY and bash on that host. It has an 8-hex SID
  (`11aa22bb`) and a name, which the daemon generates (`spectral-willow`) or
  you choose (`--name build`). A host can hold up to 16 sessions; each has
  its own working directory, environment, shell state and log.
- **Command**: one `exec`. It has a seq number (1, 2, 3 …), unique and
  increasing within its session.

Sessions are SSH-only. For work on the machine you are already on, use your
normal shell: `connect user@localhost` fails on a machine without sshd.

One thing reaches further. A libvirt **guest** with no sshd, no route and no
credentials can be operated through its qemu-guest-agent, from a session on
its hypervisor ([the guest transport](#the-guest-transport-hauntty-guest)).
That is a bounded request and response, not a session, and a separate verb
group.

## Getting and updating hauntty

The source and the releases are at `github.com/sch0tten/hauntty`. Take the
release binary for your platform and check it against the release's
`SHA256SUMS`, or build from a checkout (contract, "Getting it").

Three things carry a version, and they update differently:

| Layer | What it is | How it updates |
|---|---|---|
| your client | `hauntty` on your `PATH` | a newer release binary, or `make build` in a checkout |
| a remote host's binary | whatever your client deployed | `connect`, automatically on a version mismatch |
| a remote host's running daemon | the process serving sessions | only a restart: `hauntty upgrade` or `connect --upgrade` ([upgrades](#upgrades)) |

```bash
# From a checkout: the client and the binaries connect deploys, side by side.
git pull && make build-all && cp hauntty hauntty-* <a directory on your PATH>/

hauntty version          # what you are running
hauntty list             # flags any host whose daemon runs another version
```

Remote hosts never download anything. `connect` copies the binary over the
SSH channel you already have, so the binary for the host's platform
(`hauntty-linux-amd64`, `hauntty-linux-arm64`, `hauntty-darwin-arm64`) must
sit beside your client. `connect --binary <path>` deploys that build
instead of your client's own (a host of another platform gets the binary for
it from beside `<path>`); `--no-deploy` never replaces the binary of a host
whose daemon already runs.

## The lifecycle

```bash
# 1. Connect: deploys the binary, starts the daemon, forwards the socket.
#    The script profile prints only HAUNTTY_*= words, so this works in bash
#    and zsh, from an agent harness too; once exported, -s is optional here.
eval "$(hauntty connect user@host --profile script)"
export HAUNTTY_SID

# 2. Run commands. --json gives one parseable object per command.
hauntty exec --json "uname -a"                 # uses $HAUNTTY_SID
hauntty exec -s build --json "uname -a"        # or address a session by name

# 3. Read output only when stdout_lines > 0 and it is worth the tokens
#    (--json already inlines stdout of 100 lines or fewer).
hauntty read -s "$HAUNTTY_SID" --seq 1 --stream stdout

# 4. Tear down. A spawned session ends alone; killing the primary stops the
#    daemon, and is refused while other sessions live (--daemon overrides).
hauntty kill "$HAUNTTY_SID"
```

`connect` prints `KEY=value` words on stdout; progress such as
`deploying…` goes to stderr. Outside the agent profile one host prints one
word per line:

```
HAUNTTY_SID=11aa22bb
HAUNTTY_NAME=spectral-willow
HAUNTTY_SOCK=/tmp/hauntty-11aa22bb.sock
HAUNTTY_HOST=user@host
```

In the agent profile it prints one line of the form shown below for
several hosts, and then a `next:` line. `host=` and `status=` on that line
are not for a shell: `status` is read-only in zsh, and in bash they would
overwrite `$host` and `$status`. That is why the recipe above asks for the
script profile, whose output for one host is only `HAUNTTY_*=` words. The
session ID and name come from the remote daemon, and are printed
only when they hold no character a shell interprets. An exported variable
lasts as long as the shell: a harness that starts a new shell for each
command loses it, and the next command passes `-s <name>` instead.

With `--name X` the SID and name printed are session X's. When the host's
daemon already had another primary, a `note:` on stderr says whether X was
reused or spawned in it.

Several hosts in one call print one line per target, in argument order, in
every profile. Those lines carry `host=` and `status=` and are not for
`eval`: address each session by its name (`-s x-node02`).

```
$ hauntty connect node02 node03 --name x
HAUNTTY_NAME=x-node02 HAUNTTY_SID=11aa22bb host=node02 status=reused
HAUNTTY_NAME=x-node03 HAUNTTY_SID=22bb33cc host=node03 status=started
```

`started` is a new daemon whose primary is your session, `reused` means
your `x-<host>` already existed, and `spawned` means it was created in a
daemon that was already running.

Two targets that are one host are refused before anything starts; user,
case, a trailing dot and a short name against its FQDN are ignored when
comparing. The other rules of `connect` are in the contract, "Sessions".

## Addressing a session: `-s`

| Ref | Example | Resolves to |
|-----|---------|-------------|
| SID | `-s 11aa22bb` | that session, primary or spawned |
| name | `-s build`, `-s spectral-willow` | the session this client bound that name to |
| host | `-s node02`, `-s ops@node02` | the primary session of the daemon this client connected to as that host, whoever uses it |

A ref resolves only where this client bound it, in the order SID, name,
host, through its record in `~/.hauntty/targets.json` (contract,
"Sessions"; [architecture.md](architecture.md#addressing-a-session)). An
empty `-s` uses `$HAUNTTY_SID`.

Name sessions after their purpose: `spawn -s node02 --name build`, then
`hauntty exec -s build …`. `--target <sid>` (on `exec`, `read`, `peek`,
`poll`, `wait`, `attach` and `kill`) picks a session within the daemon `-s`
resolved to, by its ID; a name given to `-s` does the same in one flag. Keep host refs for a read-only look
(`health -s node02`). A session created from another machine is bound with
`hauntty connect <user@host> --name <name>`; `list` names the sessions not
bound here.

## Losing and recovering sessions

Two commands recover everything, and both are idempotent:

```bash
hauntty list                    # every live session: SID, name, host, cwd
hauntty connect user@host       # reattaches to the running daemon, prints SID and name again
```

`connect` reuses a running daemon, so calling it again is how a dropped SSH
tunnel is re-established. It forwards the daemon's primary socket (spawned
sessions are reached through it) and proves the forward with one request
before it prints anything.

If you already know the remote daemon's SID (the primary row of a remote
`hauntty list`, or `HAUNTTY_SID=` in the remote `~/.hauntty/boot.out`),
`hauntty connect user@host --sid <SID>` forwards it directly, with no deploy
and no discovery.

### Leases

A session lives as long as the ssh link that holds its daemon's lease, plus
a grace (contract, "Sessions"; [ADR-0004](adr/0004-client-leases.md)). The
link ends when your machine reboots, `hauntty clean` reaps the forward, or
the network drops and ssh's keepalive gives up. `hauntty list` shows the
countdown (`! no client lease held — this daemon reaps its sessions and
exits at 14:32:10 unless a client reconnects: …`), and `list -v` adds each
daemon's lease count and grace.

## A site's own rules: `guide.local.md`

The embedded texts describe the build. Rules that belong to one site (where
problems are reported, which hosts are off limits, which session names a
team keeps, where its checkout lives) go in `~/.hauntty/guide.local.md` on
the machine the client runs on. When that file exists, each of the three
guide commands prints it after the guide, under the heading
`# Site-local addendum (not part of hauntty)`, which names the file:

```bash
cat > ~/.hauntty/guide.local.md <<'EOF'
- Report a hauntty problem in the ops channel, with `hauntty version` and the exact command.
- Never run `kill --daemon` or `upgrade --yes` on node03: other teams have sessions there.
EOF
chmod 600 ~/.hauntty/guide.local.md
hauntty guide            # the brief, then the addendum
```

The file is instructions to an agent, so it is as trustworthy as that file
on that machine. The contract ("Site-local rules") says when it is accepted;
a file that is not is reported on stderr with the fix, for example `it is
writable by group or others (mode 0664); run: chmod go-w guide.local.md`.
What a site adds is re-read every turn, like the brief, so keep it short.

---

## With a hook

`hauntty hook claude` is the gate an agent harness runs itself, on the
PreToolUse event for a `Bash` command and on the SessionStart event for a
compaction or a clear. It reads the command as text and answers in the
harness's own hook format: a refusal with the brief's rule, the pipeline it
refused and the call to run instead; a one-line note for what the text cannot
decide; or nothing. It does not rewrite the command, it fails open, and it
brings the brief to a session that has not seen it — once, and again after a
compaction. What it refuses, notes and delivers is the contract's, in "The
harness gate". Nothing it writes holds the command's text.

```bash
hauntty hook claude --print-settings
```

```json
{
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "hauntty hook claude"}]}
    ],
    "SessionStart": [
      {"matcher": "compact|clear", "hooks": [{"type": "command", "command": "hauntty hook claude"}]}
    ]
  }
}
```

`--print-settings` prints that stanza and reads nothing. hauntty never writes
a harness's configuration: where the stanza goes, and beside which other
hooks, the site decides. `hook claude` is the only adapter built.

---

## `exec` and its result

`hauntty exec -s <ref> --json "cmd"` prints one JSON object (illustrative):

```json
{
  "sid": "11aa22bb",
  "session_name": "build",
  "resolved_via": "name",
  "seq": 7,
  "state": "done",
  "rc": 0,
  "stdout_lines": 4327,
  "stderr_lines": 2,
  "cwd": "/home/ops",
  "background_pids": [12345],
  "elapsed_s": 2.1,
  "duration_ms": 2104,
  "stdout_ref": "hauntty read -s build --seq 7 --stream stdout",
  "stderr": ["warning: …", "…"]
}
```

How to read it:

- Decide from `stdout_lines` before reading anything: 4,327 lines is
  probably noise to filter at the source. Here `stdout_ref` carries the
  command that reads the output; with `--tail N`, `stdout_offset` says where
  the inlined lines start.
- `resolved_via` is `sid`, `name` or `host`. `background_pids` is present
  only if the command left `&` jobs running.
- A failure has the same shape: `{"state": "error", "error_code": "…",
  "error": "…", "hint": "…"}`, exit status 1.

Every `error_code` and what to do about it is in
[json-output.md, Error codes](json-output.md#error-codes); the common ones
are under [Failure modes](#failure-modes).

With `--lean`, `echo hi` comes back as:

```json
{"session_name":"build","seq":8,"state":"done","rc":0,"stdout_lines":1,"cwd":"/home/ops","duration_ms":62,"stdout":["hi"]}
```

Without `--json` the output is a text header with the same fields (`rc:`,
`stdout_lines:`, …). Progress ticks go to stderr and only on a live
terminal. A multi-line command is echoed as its first line plus
`… (+N more lines)`, so the command text is never interleaved with the
result.

The full field table is in
[json-output.md, `exec --json` result schema](json-output.md#exec---json-result-schema).
The rules (inline limits, busy sessions, `rc: -1`, deadlines) are in the
contract, "Running commands" and "Token discipline". One point behind them:
turns cost more than bytes, because every model call re-reads the whole
context. `connect h1 h2 --name x`, `exec --each … --guests` and `inventory
--each … --guests` each answer a fleet question in one turn.

## Scripts

```bash
hauntty exec -s build --script deploy.sh            # a local file, run remotely in a subshell
hauntty exec -s build --script batch.sh -- 31 40    # $1=31 $2=40, each single-quoted
hauntty exec -s build --script - < probe.sh         # the script from stdin
hauntty exec -s build --script setup.sh --inline    # in the session shell: cd and export persist
```

Choose the subshell (the default) unless the script's `cd` and `export` must
persist; what each form costs, and what `rc: -1` means, are in the contract,
"Running commands". After `rc: -1`, read the output by seq:
`hauntty read -s <ref> --seq N --stream stdout`. For a long script, end it
with a marker of your own (`echo '#DONE'`) and check for it.

## Secrets

```bash
hauntty exec -s build --stdin-file ./token.txt "bao write auth/x/token token=-"
#   stdin: 64 bytes from ./token.txt (redacted — not recorded)
```

NEVER PUT A SECRET IN A COMMAND: pass it with `--stdin-file F` (never
recorded). This protects the records, not the process: the remote command
still sees the secret, as it must. What the payload stays out of, what is masked and
the limits of masking are in the contract, "Secrets".

Recipes:

- Two readers of one secret: `CRED=$(cat); cmd1 "$CRED" && cmd2 "$CRED"`.
- A local script into a container, with no push, copy or cleanup:
  `exec --stdin-file x.py "sudo podman exec -i <container> python3 -"`.
- An API call whose answer may carry a credential:
  `exec --redact "curl -fsS …/api/status"`.

## Long-running and background work

```bash
# A) Foreground long job: set a deadline and let exec block.
hauntty exec -s build -t 2h "./train.sh"

# B) Background job: exec returns at once with background_pids; gate on it.
hauntty exec -s build "./serve.sh & echo started pid=\$!"
#   → background_pids: [424422]
hauntty wait -s build --pid 424422     # returns when that pid exits

# C) Started with -w=false; find out when it is done.
hauntty exec -s build -w=false "long-thing"   # → seq: 9
hauntty wait -s build --seq 9                 # also prints stdout_lines and stderr_lines

# D) Detached with nohup or setsid (the pid is not the session's child).
hauntty exec -s build "setsid nohup ./bench.sh > bench.log 2>&1 < /dev/null &"
hauntty wait -s build --file bench.log --match '^(DONE|FAILED)' -t 2h
```

How the deadline ends a command (the whole command line: nothing after the
statement that was running is run; the 5 s between SIGTERM and SIGKILL let
`sudo` relay the signal), and why it cannot end a container that `podman
run` started, is in the contract, "Running commands". For a container,
bound it inside: `podman run --rm … timeout 1h ./job`.

## Waiting: `wait`

```bash
hauntty wait -s build --seq N                    # until command N completes
hauntty wait -s build --pid N                    # until a background pid exits
hauntty wait -s build --file job.log --match 'DONE|FAILED' -t 2h   # until a log line matches (prints the line)
hauntty wait -s build --file /tmp/ready          # until a file exists
hauntty wait -s X-node02 --until 'curl -fsS localhost:8080/health' --every 2s -t 60s --json
#  → {"met":true,"attempts":4,"elapsed_ms":6120,"last_rc":0,"last_output":["ok"]}
hauntty wait --each X-node02,X-node03 --guests --until 'systemctl is-active app' --json
hauntty poll -s build --seq N                    # one status check, no block
```

`--until 'CMD'` is the health gate: the retry loop runs remotely as one
exec, so "is it healthy yet" costs one turn, not one per poll
([a worked example](#a-batched-change-behind-a-health-gate)).

Result schema:
[json-output.md, `wait --until` result schema](json-output.md#wait---until-result-schema).
Rules: the contract, "Waiting".

## One command, many targets: `exec --each`

```bash
hauntty exec --each X-node02,X-node03 --json --lean "journalctl -k -p err --since -1d | wc -l"
hauntty exec --each X-node02,X-node03 --guests --json --script probe.sh   # + every guest on both hypervisors
hauntty exec --each X-node02 --guests --vm-match 'qa-*' --json "cmd"
```

The result is one object (illustrative):

```json
{"results":[
  {"target":"node02","via":"session","session_name":"X-node02","rc":0,"stdout_lines":1,"stdout":["0"]},
  {"target":"node02/gw01","via":"guest-agent","rc":0,"stdout_lines":1,"stdout":["0"]}],
 "summary":{"targets":2,"ok":2,"failed":0}}
```

Filter in the command when guests are in the sweep: a session row carries
the `stdout_ref` that reads what was left out, a guest row has no seq. A
host whose libvirt socket is missing while qemu guests run is a failed guest
list, not "no guests".

Schema:
[json-output.md, `exec --each` result schema](json-output.md#exec---each-result-schema).
Rules (refs, `--guests`, coverage, exit status, transport retries): the
contract, "One command, many targets".

## Files: `push` and `pull`

```bash
hauntty push ./app.conf build:/etc/app.conf     # atomic write; the result carries size, mode, sha256
hauntty pull build:/var/log/app.log ./app.log   # a relative remote path resolves against the session's cwd
hauntty push ./run.sh build:bin/run.sh          # overwriting keeps the remote file's mode (+x survives)
hauntty push ./run.sh build:bin/run.sh --mode 0755
hauntty pull --sudo build:/etc/quadlet.container .   # a root-only file through passwordless sudo
hauntty push -q ./app.env build:/etc/app.env    # nothing printed on success
```

These move small operational files over the channel you already have; the
limits are in the contract, "Files". Archives, images and disks go by scp
or rsync. `pull` and `wait --file` open only regular files: a FIFO or a
device is refused, not opened.

---

## Host health and capabilities

`hauntty health -s <ref> [--json]` is a snapshot of the remote host:
load, memory, pressure (PSI) and NVIDIA GPUs. Every field is in
[protocol.md, host telemetry](protocol.md#host-telemetry-health-and-capabilities).

- Look at pressure before load: load can look fine while `some_avg10 > 0`
  on `io` or `memory` says tasks are stalling now.
- For GPU trouble, watch `throttle_reasons` (non-empty means the card is
  held back now) and rising `ecc.*_uncorrected` or
  `remapped_rows.pending`. An empty list comes with `gpu_note` saying why.
- A reading the driver did not give is absent, never 0. A card in MIG mode
  has no `util_gpu_pct`: `util_note` says why, and the text view prints
  `util n/a (…)`. Judge such a card by `mig[]` (per instance memory, with
  `gpu_instance_id`, `compute_instance_id` and the `MIG-…` uuid) and by
  `processes[]`, whose entries carry the ids of the instance they run in.

`hauntty capabilities -s <ref> --json` (alias `caps`) says whether a daemon
has `gpu_telemetry`, which `gpu_source` it will use, the driver, NVML and
CUDA versions, `gpu_count` and the `gpu_metrics` keys available, so you
branch on capability instead of parsing errors:

```bash
hauntty capabilities -s build          # one line per capability
hauntty capabilities -s build --json   # one object: read gpu_telemetry, gpu_source, gpu_count
```

For health across a fleet in one call, and for GPUs passed to guests, use
the census with `--health`
([below](#health-and-gpus-in-the-census---health)).

## Answers and changes: the front door

Four verbs take the machines first and the request after, and pick the
route themselves: which of your sessions carries it (opened, named and
reused for you), how a guest is reached, whether your saved census of the
same targets, or of more (`from=` in the header), already answers. They are the shortest way through a fleet
task, and the brief (`hauntty guide`) teaches nothing else.

```bash
# A question, or several, about machines.
hauntty ask 'hv1/*' 'hv2/*' 'unit x.service state=active' 'count ctr>=3'
#   # hauntty ask v2 taken=… machines=60 read=58 unread=2 source=collected asks=2 lines=6 bytes=…
#   [u1] unread 2, not checked (say so) — no qemu-guest-agent answering: hv1/vm-009; the domain is shut off: hv2/vm-055
#   # [a1] unit x.service state=active   31 of 58 read [u1]
#   31 x.service state=active   on: hv1/vm-{003,006,…} hv2/vm-{…}
#   # [a2] count ctr>=3   5 of 58 read [u1]
#   5 ctr=4   on: hv1/vm-{012,024} hv2/vm-{036,048,060}

# One question and nothing after it: --once leaves no session, census or handle behind.
hauntty ask web01 --once 'port tcp/*'

# Every kind and its keys, in about 1 KiB: no target, nothing contacted.
hauntty ask --keys

# Listeners nobody's unit started: by hand in a login session, or by nothing systemd knows.
hauntty ask 'hv1/*' 'port origin!=unit by origin'

# What no query can say: your command, on exactly the targets.
hauntty run 'hv1/web-*' --read-only 'ss -ltnp'
hauntty run 'hv1/web-*' --read-only --dry-run 'ss -ltnp'   # where it would run, and where it cannot

# A change on the machines an answer named, with its proof.
hauntty run '{{a1}}' --change 'systemctl disable --now x' --verify
#   # change on 31 machine(s): hv1/vm-{003,006,…} …
#   # proof: unit x.service state=active   before → after on 31 machine(s); the command: rc=0 on 30 · rc=1 on 1
#   30/31 unit system x.service state=active … → (none)   on: …
#   1/31 not verified reason="rc=1 Failed to stop x.service"   on: hv2/vm-040
#   # [c1] {{c1}} the machines it changed, {{c1.proof}} these lines, …

# The report, written by reference: the tool writes the names.
hauntty fill 'hv1/*' 'hv2/*' report.tpl -o report.md

# Later: what changed since your first look at these machines.
hauntty changed 'hv1/*' 'hv2/*'
```

A mistyped key costs the call only that question. It is reported where its
answer would be, with the query to run instead; the other questions are
answered:

```
$ hauntty ask 'hv1/*' 'hv2/*' 'count ctr>=3' 'ctr by imgae'
[u1] unread 2, not checked (say so) — no qemu-guest-agent answering: hv1/vm-009; the domain is shut off: hv2/vm-055
# [a1] count ctr>=3   5 of 58 read [u1]
5 ctr=4   on: hv1/vm-{012,024} hv2/vm-{036,048,060}
# [a2] ctr by imgae
error: "imgae" is not a key of a ctr line — not answered
  valid: scope name image state ports ns pod infra os pkg
  run instead: hauntty ask 'hv1/*' 'hv2/*' 'ctr by image'
  every kind and its keys: hauntty ask --keys
# answered 1 of 2 questions; not answered: [a2] (exit status 2)
```

The procedure, in the order the example follows. The lines in capitals
are the brief's rules, in its words, where each applies; the contract,
"Answers and changes", gives the reason for each.

1. Ask every question about the targets in one `ask`.
   - ALWAYS PUT EVERY QUESTION IN ONE `hauntty ask`: a follow-up never
     needs a new sweep.

   Read a question line's `N of M read` as N of the M machines read match;
   a line's count is machines, its rarest lines first; and copy the `[u1]`
   line: a machine not read is in no count. A line states what the thing
   is and what your question names; `--all` prints every field (and the
   `ask v1` text). After your first look a question collects only what it
   needs (a `vm` question enters no guest), and a question about something
   that collection did not read collects again.
   - NEVER COUNT AN UNREAD OR SHUT-OFF MACHINE AS CLEAN: copy the `[u1]`
     line.
   - NEVER CUT OR FILTER hauntty OUTPUT (`| cut`, `| head`, `| grep -v`):
     it is bounded already; ask a narrower question.
   - NEVER REDIRECT hauntty OUTPUT TO A FILE: it is bounded (24 KiB); print
     it.
   - NEVER WRITE A PARSER (python, awk, jq) OVER A CENSUS: `hauntty ask` it.
   - DO NOT PARSE JSON UNLESS YOU ASKED FOR IT: output is lines (one host's
     run opens with `rc=`).

   Which kinds and keys exist is `hauntty ask --keys`; a bad question costs
   only itself (above). A kind or key with nothing near it is a fact the
   census does not hold: the remedy is `hauntty run <the same targets>
   --read-only '<command>'`, one line per distinct output.
   - ALWAYS ASSUME A FACT THAT IS NOT IN `hauntty ask --keys` IS NOT IN THE
     CENSUS: go to `hauntty run`, do not search the guide.
2. For what no query can say, `run` your own command with `--read-only`.
   When the outputs almost agree, the by-line view groups them; only a
   timestamp, a process id and column padding are masked before lines are
   compared. On more than one machine it waits a short time for each
   (`hauntty run --help`, `-t`), and a machine that did not answer in time
   is named on a `# not answered within` line, with the call that waits
   longer; in the header it is `failed=`, and a guest's line says
   `timeout=1 error=guest_deadline` (its command is left running there). In a guest, every process the command starts costs time in
   every guest (a reach is not a session, below).
   - NEVER LOOP ONE COMMAND PER ITEM INSIDE A GUEST: one call per kind
     (`podman inspect` on all ids, one `systemctl`).
3. Change only the machines an answer named, after a `--dry-run` when the
   list is long. Read the `not verified` lines as failures. A change of
   yours is a target too: `run '{{c1.failed}}' --change …` tries again
   where it failed.
   - ALWAYS SEND A CHANGE WITH A HANDLE AND `--verify` (step 3): `{{a1}}`
     is what the answer named.
4. Write the report with references (`{{a1}}`, `{{a1.u}}`,
   `{{c1.proof}}`) and `fill` it: the tool writes the names.
   - ALWAYS WRITE THE REPORT WITH `hauntty fill`: machine lists come from
     `{{a3}}`, never from typing.
5. Later, `changed` the same targets against your first look.

Where the tool can see one of these rules broken as it happens, it says so
in one line on stderr and goes on (never in the script profile): a second
`ask` that collects the targets your previous one collected less than two
minutes ago; `run --change` without `--verify`, or on typed machines that
one of your answers names (the note names the handle); a command that loops
over items in guests, when a guest took a second or more.

The target grammar, where an answer comes from, what `run` guarantees, the
proof, the references and the baseline are rules, in the contract,
"Answers and changes".

## A stated change: `ensure`

**Experimental**: run on one site's lab machines; other systems may behave differently
([validation](validation.md#stated-changes-ensure-undo)).

`run --change` sends one command and proves it with a query. `ensure` takes
the state you want instead: a plan, a rehearsal on one machine, a roll-out
that starts with that machine, a proof per machine, and an undo. The
procedure comes first; [the reference](#the-reference-of-ensure-and-undo) has every form,
default and refusal.

The three rules of a stated change, in the contract's words:

- NEVER SHIP TO A COHORT WHAT WAS NOT REHEARSED ON ITS CANARY: plan with
  `hauntty ensure`, `--rehearse` on the plan, then `--yes`.
- ALWAYS VALIDATE BEFORE RELOAD: the daemon's own syntax check
  (`rsyslogd -N1`, `nginx -t`, `sshd -t`) before anything reloads it.
- ALWAYS STATE WHAT THE PROOF DOES NOT SHOW: `not-shown` in a spec,
  `--not-shown` with the flags.

### Reason on one machine, then write the change down

Work out the change by hand on one machine first (`hauntty run web01
--read-only '…'`): what tells you a machine is already right (the check),
what makes it right, what the daemon's own syntax check is, how to take it
back. Then state it, in one of three ways:

```bash
hauntty ensure --recipes                                       # the recipes, about 1 KiB, nothing contacted
hauntty ensure 'hv1/*' 'sched=none'                            # a recipe: block devices' I/O scheduler
hauntty ensure 'hv1/*' 'ssh-key ops' --stdin-file ops.pub      # a public key for a user
hauntty ensure 'hv1/*' 'sysctl vm.swappiness=10' --persist     # now, and after a reboot
hauntty ensure 'hv1/*' --spec syslog-remote.change             # a spec of your own (below)
hauntty ensure web01 --check 'test -f /etc/x.flag' --apply 'touch /etc/x.flag' \
  --undo 'rm -f /etc/x.flag' --not-shown 'that the service looks for the file'
```

A check exits 0 when the machine is already right, 125 when the change
cannot apply there (with the reason on its last line), 126 or 127 when it
could not be run, anything else when it would change. `sched=noop` on a current kernel is 125 with `no noop on
this kernel (current kernels call it none): ask for sched=none`: the offered
list is read from each device, and a name is never translated for you.

### The worked example: remote syslog, for good

The request: every machine of the fleet sends its syslog to the log server
192.0.2.4, and keeps doing it after a reboot. An ssh loop would write the
file and restart rsyslog everywhere; it would not check the syntax before
the restart, would not say which machines already had it, and would leave
no record of what each file was before. The change spec
(`internal/cli/testdata/ensure/syslog-remote.change` in the source):

```text
hauntty change 1
# Every syslog message of the fleet to the log server, over TCP, for good.
name      syslog-remote
intent    forward every syslog message to the log server 192.0.2.4 over TCP, and keep doing it after a reboot
for       pkg rsyslog version=*
file      /etc/rsyslog.d/90-hauntty-remote.conf mode=0644 owner=root:root <<END
# written by hauntty ensure syslog-remote: every message to the log server
*.* @@192.0.2.4:514
END
validate  rsyslogd -N1
reload    systemctl restart rsyslog
verify    systemctl is-active --quiet rsyslog && logger -t hauntty-ensure 'syslog-remote: verify'
persist   file /etc/rsyslog.d/90-hauntty-remote.conf
persist   unit rsyslog enabled
not-shown that 192.0.2.4 receives the messages (read its log for the tag hauntty-ensure), and that a queue fills when the server is down
timeout   1m
```

`for` is a census query: the machines the change is for (rsyslog installed,
any version); the others are `not for this change`, never failures. The
file is the check: its bytes, and the mode and owner this spec names, are
compared with what is there, so no `check` line is needed. The `validate`
line is rsyslog's own syntax check, and the change spec is refused without
one because it reloads. `persist` lines are checked after `verify`.

1. **Plan.** Nothing is changed. The answer is named like any other:

   ```text
   # hauntty ensure plan syslog-remote spec=sha256:4ec721614549 machines=5 read=4 unread=1 — nothing was changed
   # intent: forward every syslog message to the log server 192.0.2.4 over TCP, and keep doing it after a reboot
   [u1] unread 1, not checked (say so) — the domain is shut off: hv1/web-9
   # [a1] ensure syslog-remote   4 of 5 read [u1]
   [a1.1] 3 would change os=debian-13 for="pkg rsyslog version=8.2302.0-1 mgr=dpkg"   on: hv1/app-{1,2,3}
   [a1.2] 1 not for this change reason="pkg rsyslog version=*: none"   on: hv1/db-1
   ```

   A would-change line is a cohort: the OS the census read, the `for`
   answer, the route for `ssh-key`, and `kind=host` where the machine is a
   host and not a guest. Each cohort is rehearsed apart.

2. **Rehearse** on the canary: `hauntty ensure '{{a1}}' --rehearse` (the
   first machine of the first cohort; `--rehearse=<machine>` names
   another). The change, a second pass that must say already, the undo,
   and the machine as it was found:

   ```text
   # hauntty ensure rehearsal syslog-remote spec=sha256:4ec721614549 on hv1/app-1 (cohort os=debian-13 for="pkg rsyslog version=8.2302.0-1 mgr=dpkg")
   check /etc/rsyslog.d/90-hauntty-remote.conf: absent (would change)
   check owner /etc/rsyslog.d/90-hauntty-remote.conf: rc=0
   write /etc/rsyslog.d/90-hauntty-remote.conf: sha256:6bf6a79127d3
   validate: rc=0
   reload: rc=0
   verify: rc=0
   persist: rc=0
   check after /etc/rsyslog.d/90-hauntty-remote.conf: sha256:6bf6a79127d3 uid=0 gid=0 mode=0644 (as wanted)
   again: check /etc/rsyslog.d/90-hauntty-remote.conf: sha256:6bf6a79127d3 uid=0 gid=0 mode=0644 (as wanted)
   again: check after apply /etc/rsyslog.d/90-hauntty-remote.conf: sha256:6bf6a79127d3 uid=0 gid=0 mode=0644 (as wanted)
   undo read /etc/rsyslog.d/90-hauntty-remote.conf: rc=0
   undo remove: rc=0
   undo validate: rc=0
   undo reload: rc=0
   check after undo /etc/rsyslog.d/90-hauntty-remote.conf: absent (would change)
   file /etc/rsyslog.d/90-hauntty-remote.conf absent → sha256:6bf6a79127d3 -→uid=0 gid=0 mode=0644
   file /etc/rsyslog.d/90-hauntty-remote.conf sha256:6bf6a79127d3 → absent uid=0 gid=0 mode=0644→-
   # rehearsed: changed, already on a second pass, undone, left as found — it stands for cohort os=debian-13 for="pkg rsyslog version=8.2302.0-1 mgr=dpkg" until …
   ```

   Before it, `--yes` is refused (`not_rehearsed`) with the call that
   rehearses each cohort. A rehearsal that fails says the step and why,
   and does not count: fix the change spec, plan again. Its last line says
   what became of the machine: `undo: undone`, or why it may not be as it
   was found, with the `hauntty undo <change id>` that takes the change
   back.

3. **Roll out**: `hauntty ensure '{{a1}}' --yes`. The canary alone, then
   waves; a machine that is not changed and verified stops the next wave
   (`--max-fail N` allows N, but never a canary or an `unknown` machine).
   Before the first machine is touched, stderr says where the undo data is:

   ```text
   hauntty: change 20260102-150405-a1b2c3: what its undo needs is kept in /home/ops/.hauntty/changes/20260102-150405-a1b2c3 — hauntty undo 20260102-150405-a1b2c3 takes it back, also when this call is cut short
   # wave 1 (canary): hv1/app-1
   # wave 2: hv1/app-{2,3}
   # proof: ensure syslog-remote spec=sha256:4ec721614549 plan=[a1] rehearsed on hv1/app-1@…   on 3 machine(s)
   3/3 changed and verified   on: hv1/app-{1,2,3}
   detail: /etc/rsyslog.d/90-hauntty-remote.conf absent→sha256:6bf6a79127d3 -→uid=0 gid=0 mode=0644 · validate rc=0 · reload rc=0   on: hv1/app-{1,2}
   detail: /etc/rsyslog.d/90-hauntty-remote.conf sha256:1aa30181cde7→sha256:6bf6a79127d3 uid=0 gid=0 mode=0640→uid=0 gid=0 mode=0644 · validate rc=0 · reload rc=0   on: hv1/app-3
   not shown: that 192.0.2.4 receives the messages (read its log for the tag hauntty-ensure), and that a queue fills when the server is down; of a file, its bytes, owner, group and mode are compared, and nothing else (ACLs, extended attributes, hard links, times)
   # [c1] {{c1}} the machines it changed, {{c1.proof}} these lines, {{c1.failed}}, {{c1.unchanged}}, {{c1.u}}; hauntty undo '{{c1}}' takes it back
   # change 20260102-150405-a1b2c3: its undo data is in /home/ops/.hauntty/changes/20260102-150405-a1b2c3 (hauntty undo 20260102-150405-a1b2c3, from any session of this account)
   ```

   app-3 had a file of that name: its digest before is on its own
   `detail:` line, and its bytes are kept for the undo. After the digests
   come the owner, group and mode, before→after, as read on the machine:
   `-` where there was no file, and once, with `(kept)`, when they are the
   same. This spec names `mode=0644`, so app-3's 0640 changed. A machine that
   fails at a step is `failed at <step>, undone reason=…` when it is again
   as it was found; otherwise the line says what differs, or `not shown to
   be as before` when nothing can tell. In a guest, a
   step past its deadline is `unknown at <step>`: the command may still be
   running there, and nothing was put back. See that it has ended
   (`hauntty run hv1/app-2 --read-only '…'`), then ask for the undo.

4. **The report**, by reference: `{{c1.proof}}` writes these lines,
   `{{c1}}` the machines changed (`hauntty fill`). The `not shown:` line is
   part of the proof: put it in the report.

5. **What else moved.** `hauntty changed <the same targets>` diffs a full
   census against your first look: every census-visible difference since
   then. Read it as "this difference and no other": a line that is not the
   change's own (a unit that stopped, a port that opened) is something the
   change does not explain. The census does not read file contents: for
   the files, the proof's digests and attributes are the evidence.

6. **Undo**, from the record: `hauntty undo '{{c1}}'` (or `hauntty undo
   20260102-150405-a1b2c3`) says what it would restore; `--yes` does it. A
   machine whose file was edited since the change wrote it, or got another
   owner, group or mode, is reported and not touched (a failure, for
   `--max-fail`):

   ```text
   # wave 1: hv1/app-1
   # wave 2: hv1/app-{2,3}
   # proof: undo of [c1] ensure syslog-remote spec=sha256:4ec721614549   on 3 machine(s)
   3/3 undone   on: hv1/app-{1,2,3}
   detail: /etc/rsyslog.d/90-hauntty-remote.conf sha256:6bf6a79127d3→absent uid=0 gid=0 mode=0644→- · undo validate rc=0 · undo reload rc=0   on: hv1/app-{1,2}
   detail: /etc/rsyslog.d/90-hauntty-remote.conf sha256:6bf6a79127d3→sha256:1aa30181cde7 uid=0 gid=0 mode=0644→uid=0 gid=0 mode=0640 · undo validate rc=0 · undo reload rc=0   on: hv1/app-3
   ```

   app-3 has its own file back: its bytes, owner, group and mode were
   compared with those found before the change.

A change of a key for a user (`'ssh-key ops' --stdin-file ops.pub`) goes
through the guest agent's own ssh calls where the guest's agent has them
enabled: it reaches a guest whose image blocks guest-exec and file access.
Elsewhere it runs a shell form. The plan says which (`via=agent-ssh`,
`via=shell`), and each is a cohort of its own.

### The reference of `ensure` and `undo`

- **The change** is one of three, never two: a recipe as the last argument
  (`'sched=none'`, `'ssh-key <user>'` with `--stdin-file <key.pub>`,
  `'sysctl <key>=<value>'`, `'unit <name> enabled|disabled|masked'`,
  `'line <path> present|absent <text>'`; `--persist` for sched and sysctl;
  `hauntty ensure --recipes` prints the card, about 1 KiB, nothing
  contacted), a spec file (`--spec F`), or the flags `--check '<cmd>'
  --apply '<cmd>'` with `--verify '<cmd or query>'`, `--undo '<cmd>'` and
  `--not-shown '<text>'`. A check exits 0 when the machine is already in
  the wanted state, 125 when the change cannot apply there (its last line
  says why: `sched=noop` on a kernel that offers `none` says so, and is
  never translated), anything else when it would change. A check that exits
  126 or 127, or gave no exit code, never ran or was not heard: `cannot
  check`, and never taken as proof of an undo. Some shells answer 127 for
  `command -v <missing>`: write `command -v x || exit 1`. A `--verify` that
  reads as a census query must name the machine after the change; any other
  value is a command; without it, the check again.
- **What each recipe does, and where it stops.**
  - `sched=<name>`: every block device that offers a choice; loop, ram and
    zram devices and those with one scheduler are left alone. A device that
    does not offer the name makes the machine `cannot apply`. The undo tries
    every device and fails if one could not be set back.
  - `sysctl <key>=<value>`: one parameter with one value; a name that does
    not exist or prints several lines is `cannot apply`. The undo writes the
    previous value and reads it back. Only the named parameter is restored: setting
    `vm.dirty_bytes` makes the kernel zero `vm.dirty_ratio`, which stays so.
  - `unit <name> enabled|disabled|masked`: what starts at boot, not what runs
    now. A unit systemd reports as `linked`, `alias` or runtime-only is
    `cannot apply`; a `static`, `indirect` or `generated` one can only be
    masked. The undo restores the enablement, the links and the mask of the
    unit named, and compares them; units its `Also=` names change with it
    and are not compared.
  - `line <path> present|absent <text>`: one exact line. The text is all that
    follows the one space after `present` or `absent`: an indent and
    trailing blanks are part of it. No reload; for one, write a spec.
  - `ssh-key <user>`: the shell form puts the key on a line of its own and
    takes it off byte for byte, and leaves the file alone when it was edited
    since. A key file or `.ssh` that is a symlink, a file that cannot be read,
    is not regular or is over 256 KiB, and a user with no home are `cannot
    apply`. Through the agent's own calls, a `.ssh` or key file the agent
    created stays after an undo, and so does the mode 0600 it sets; an
    undo there compares the list of keys, not the file.
- **A spec** (`hauntty change 1` on its first line) is line-oriented and
  strict, read with a line number before anything connects
  (`spec_invalid`): `name`, `intent`, `for` (a census query: the machines
  this change is for), `check`, `capture` (state an undo needs, fed to
  `undo` on its stdin; its digest is in the proof), `apply`, `file <path>
  [mode=0644] [owner=user:group] [from=<local file>]` with its content in a
  block (`<<END` … `END`), `line <path> present|absent <text>`, `validate`,
  `reload`, `verify`, `undo`, `persist file <path>` / `persist unit <name>
  enabled` / `persist note <text>` (the first two are checked after
  `verify`), `not-shown` (required) and `timeout` (per step, whole seconds,
  1s to 30m). Any value may be a block. At most 8 files of 1 MiB each. A
  `reload` with no `validate` is refused, and so is an `apply` with neither
  a `check` nor a `capture`: nothing could show that it was undone.
  `validate` also runs in the undo, after the files are restored and before
  the reload, so it must judge the service's whole configuration, not the
  file the change writes, which may be gone by then.
- **A captured state** is what `capture` prints on stdout, byte for byte, a
  final newline or its absence included, or the step
  fails before the machine is touched: an output not seen to its end, over 256 KiB, not UTF-8 or with a
  NUL byte (print it encoded, as base64). On a host it reaches the undo on
  stdin. In a guest it travels inside the command line of the undo, so it
  is in the guest's process list while that runs, and the whole line is at
  most 120 KiB. A change with an `apply` and no `capture` can be rolled out,
  but that its apply was undone is then the word of the `check` command
  alone, and a proof with an undone machine says so. The command must pass
  with the apply in and fail after the undo; otherwise the machine is `not
  shown to be as before`. So is one where the command already passed before
  the change (only a file differed), or never passed because the apply
  failed. State a `capture` whenever the apply changes something that can be
  read.
- **Files** are written whole: a temporary file beside the old one, renamed
  into place. A file that exists keeps its owner, group and mode, unless its
  spec states `mode=` or `owner=`; a new one belongs to the account that
  writes it (root in a guest) and gets 0644. A file is checked by its bytes,
  and by the mode and owner its spec names; after the change it is read
  again, and one that did not keep its owner, group or mode is a failure at
  `check after`. The owner, group and mode are set on the temporary file,
  before the rename. The names in `owner=` are looked up on the machine, in
  the plan and at the first check (the step `check owner <path>`). With
  `owner=user` alone, a file that exists keeps its group. ACLs, extended attributes, SELinux
  labels, `chattr` flags, hard links and times are neither kept nor
  compared. The previous bytes are
  kept for the undo, so a file over 1 MiB is `cannot check`.
- **The plan** (`hauntty ensure <targets> <change>`, the default; nothing is
  changed): the targets resolve to machines; a census of them is taken
  (the `for` query and each machine's OS; never saved); the check runs on
  every machine the change is for, inside the fan-out window. It answers
  as an answer, named `[aN]`: `[aN.k] <n> would change os=<os>
  [for="<facts>"] [kind=host] [via=agent-ssh|shell]` (one line per cohort),
  `already`, `cannot apply reason=…`, `cannot check reason=…`, `not for this
  change`, and the `[u1] unread` line; `{{aN}}` is the machines that would
  change. Exit 3 when a machine was not read or could not be checked.
- **`cannot apply`** is a machine the change cannot be made on, or could not
  be taken back on. The reasons:
  - the check exited 125 (its last line is the reason);
  - the account may not read a file of the change: `ensure` adds no sudo, so
    connect as an account that may;
  - a path is a symlink, also one that leads nowhere: the reason names its
    target; state that instead. Only the path itself is looked at: a
    symlinked directory on the way is followed;
  - the account could not keep a host's file as it is: the file belongs to
    another account (unless the session is root's), its group is one the
    account is not in, or its mode has a setuid, setgid or sticky bit; a
    `mode=` with such a bit is refused on a host too. In a guest the writer
    is root and all of them are kept;
  - `owner=` names a user or group the machine does not have, or one the
    account cannot give a file to;
  - the guest disables guest-exec: any command of a spec, a `mode=` or
    `owner=` (also when the file is already right), and every change of a
    file, because its owner and mode, and whether the path is a symlink,
    cannot be read there. A key through the agent's own ssh calls still works;
  - the host's daemon is older than this client and does not say whose a
    file is: every change of a file, on the host and in its guests, until
    the daemon is upgraded.

  In the last two cases a file whose bytes are as wanted is still `already`
  when its spec names no `mode=` or `owner=` and nothing else has to change;
  it may have been read through a symlink.
- **`--rehearse[=<machine>]`** on a plan (`'{{aN}}'`; default: the first
  machine of the first cohort with no rehearsal): on that one machine the
  check, the change (files, apply, validate, reload, verify, persist, the
  check again), a `verify` that is a census query, the check once more (it
  must say already) and the apply run again (the check must still say
  already), the undo, and the comparison with what was found. A rehearsal
  that holds stands 4h for its cohort: the plan's OS, `for` answer and
  route, and host or guest, so a rehearsal in a guest never stands for a
  hypervisor of the same OS. One that fails says the step and why, and does
  not count; its machine is undone, or said to be otherwise. A change with
  an apply and no undo cannot be rehearsed (`no_undo`).
- **`--yes`** on a plan rolls out to the machines it said would change, and
  only those: a target that is not a plan of yours, or one typed by hand,
  is refused (`usage`), and so is a cohort with no standing rehearsal of
  the same spec (`not_rehearsed`, with the `--rehearse=<machine>` call for
  each), a change that is not the plan's (`spec_mismatch`) and a plan older
  than 15m (`census_stale`). The canary of every cohort (its rehearsed
  machine) goes first, each alone, before any wave; then waves of `--wave`
  machines (default `--guest-parallel`, else 8). The next wave starts only
  when every machine so far is changed and verified, or was already so.
  In the waves after the canaries every other outcome counts against
  `--max-fail N` (default 0), a machine that was not read or not verified
  included. A canary with another outcome, and any `unknown` machine, stop
  the roll-out whatever N is. On each machine:
  check (already: left), capture, the files, apply, validate, reload,
  verify, persist, the check again, the capture again.
- **A step that fails** ends the work on that machine, and the machine is
  undone: files back, the undo with the captured state, validate before
  reload, then the comparison with what was found (below). Each step has a
  deadline: `-t`, else the change spec's `timeout`, else 2m. On a host the command
  line is stopped there, and the machine is undone. In a guest it may go on,
  so the outcome is `unknown at <step>` and no undo is started: the command
  could finish after it. The same holds for any step whose answer was lost
  after it was sent, for a host's line that traps SIGINT, and for a host's
  step whose session was killed or whose shell exited under it: a process
  can outlive its shell. A step the shell never ran is a plain failure. Where the
  state after the change was already captured (the census of `verify` comes
  after it), this undo compares first, as `hauntty undo` does: a state
  edited since is left alone, and the line says `not undone`. It skips the
  reload, and says `undo reload: not needed: the change did not reload`,
  only where neither an apply nor the reload was sent; a later `hauntty
  undo` always reloads.
- **`undone`** is said only after the machine was read again: the check
  would change it again, every file is as it was (bytes, owner, group,
  mode; or absent), and the captured state is the same. An undo whose
  commands all exited 0 and left a difference is `undo failed: <what
  differs>`. A machine `not shown to be as before` stays in what
  `hauntty undo` offers.
- **The proof** is `[cN]`: `# proof: ensure <name> spec=sha256:<12>
  plan=[aN] rehearsed on <machine>@<time>   on <n> machine(s)`, then one line
  per outcome, `detail:` lines grouping machines on which the change did the
  same (the check's codes, the state's digest before→after, each file's
  sha256 before→after with its owner, group and mode, validate and reload),
  and `not shown: <the change spec's not-shown>`, to which hauntty adds what
  it does not compare of a file. The outcomes:

  | Line | The machine | In |
  |---|---|---|
  | `changed and verified` | is as wanted | `{{cN}}` |
  | `already` | was as wanted, and was not touched | `{{cN.unchanged}}` |
  | `failed at <step>, undone` | is as it was found | `{{cN.failed}}` |
  | `failed at <step>, undo failed…` or `…, not undone…` | may differ from before | `{{cN.failed}}` |
  | `failed at <step>, not shown to be as before…` | the undo went through, and nothing shows that the apply was taken back | `{{cN.failed}}` |
  | `unknown at <step>` | may differ, and a command may still be running | `{{cN.failed}}` |
  | `changed, not verified` | was changed; the census query of `verify` could not read it | `{{cN.u}}` |
  | `cannot apply` | was not touched | `{{cN.failed}}` |
  | `unread` | was not reached or not read, and not touched | `{{cN.u}}` |
  | `not started` | was not touched: the roll-out stopped first | `{{cN.failed}}` |

  Exit 1 when `{{cN.failed}}` names a machine, else 3 when `{{cN.u}}` does.
  `--json` has every step of every machine with its time
  (`docs/schema/ensure-v1.schema.json`, `ensure --schema`); `{{cN.proof}}`
  writes these lines in a report. What a change did to everything the census sees is
  `hauntty changed <targets>`: every difference since your baseline; a
  line that is not the change's own is a difference the change does not
  explain, and the census does not read file contents (the proof's digests
  and attributes are the evidence for files).
- **The change record** is what an undo works from:
  `~/.hauntty/changes/<change id>/` on this machine, never in a guest. Each
  machine's part (previous bytes, captured state) is on disk before that
  machine is touched, and a machine whose part cannot be written is not
  touched. Rehearsals have one too. Records are never removed by hauntty, also
  after an undo: they hold whatever the files held, so do not point `ensure`
  at a file with a secret in it. A record that cannot be read whole is
  refused (`undo_missing`).
- **An interrupt** (SIGINT, SIGTERM or SIGHUP) starts no further machine; the
  ones at work go on to their end, and the rest are `not started`. A second
  one leaves at once and names the machines changed or in progress. The
  record covers both, and a client that was killed.
- **`hauntty undo '{{cN}}'`**, or `hauntty undo <change id>`, says what it
  would restore, where; `--yes` does it, the first machine alone, then
  waves. Any session of the same account may ask; the handle may have
  expired or be another caller's. When two changes carry the same name `{{cN}}` and
  the handles do not say which, the undo is refused with their ids.
  - It takes every machine that may differ from before: changed, not
    verified, unknown, in progress when the client ended, or failed and not
    put back or not shown to be. For an unknown machine it cannot tell
    whether the late command has ended: the undo's plan says to see that
    first. A machine that was unknown once stays in the list after it was
    undone, because the command may land later still: another undo, and its
    plan, compare it again and say `already as it was found: nothing to do`,
    or `differs from what was found, after an undo: …`. Nothing is touched
    there: the late command may have landed, or somebody changed the machine
    since, and the same change made again on purpose looks the same. It is
    no failure: it stops no wave, counts for no `--max-fail`, is in
    `{{cN.u}}`, and the undo exits 3 when nothing failed. `--again --yes`
    takes it back once more, compared as below, and says `undone again`.
  - On each machine every file and the captured state are compared with what
    the change left before anything is restored: a file by its bytes, owner,
    group and mode, and whether the path is now a symlink. Where one changed
    since, nothing is touched there, and the line names what. The exception
    is a machine where the state the change left was not recorded (the apply
    failed or its end was not seen, or an earlier undo failed): an edit of
    that state made since cannot be detected and is overwritten. The plan
    names those machines, and their result line says `undone; the state the
    change left was not recorded, …`.
  - A machine that is gone or cannot be read does not stop the others;
    `--max-fail N` counts the failures, here of every machine, the first and
    an `unknown` one too.
  - The result is a proof of its own, with `undone` machines in `{{cN}}`. An
    undo is not undone; a second one takes what the first left, or answers
    `no_targets`. Two calls never work on one change
    (`change_in_progress`).
- **Routes.** A host's steps run in your session there, in a subshell, as
  the session's user, with no sudo added; its files through push and pull. A
  guest's run over its agent as root; its
  files through guest-file-*. The ssh-key recipe uses the agent's own
  guest-ssh-*-authorized-keys calls when the guest's agent has them
  enabled (read from guest-info; this reaches a guest whose image blocks
  guest-exec and guest-file-*; a user with no `authorized_keys` has no
  keys), else its shell form; the key is read from
  `--stdin-file`, must be one public key line, and a private key is
  refused.

## The census: `inventory`

`hauntty inventory -s <ref>` (alias `inv`) replaces `virsh list`, `podman
ps`, `docker ps`, `ss -tlnp` and `systemctl list-units`, and the quoting
needed to nest them through ssh. What it lists, and the rules for taking
and reading it, are in the contract, "The census"; the JSON is in
[census.md](census.md#inventory-result-schema). What follows is how to
apply them.

### Reading one host's census

The order to read it in (`visibility`, then `sources`, then `access`) is in
the contract, "The census". Nested guests' blind spots carry the guest's
name (`vm app01 › …`). Two more points:

- It is a drift oracle, not a registry. Diff the census against what your
  control plane declares, or against itself over time (`--diff`). hauntty
  reports what is there and takes no position on what should be.
- `taken_at` is the census timestamp. Staleness is your responsibility the
  moment you cache the output; the saved file's name and its flat header
  carry the time.

### Kubernetes

A plain Docker host's containerd socket is not a node. Under cri-dockerd a
pod container is listed by Docker and by the CRI; `--summary` counts it
once. Which credentials each Kubernetes read uses is in the
[security model](security-model.md#passwordless-sudo-in-the-census).

### An older daemon

Do nothing special: `inventory` and `kernel` bring your build to an older
daemon by themselves, without a restart (the contract, "An older daemon";
[ADR-0005](adr/0005-staged-binaries.md)). Check `via: "staged-binary"` and
`staged.version` in the result; when no staged run happened, `staged.note`
says why.

### `inventory --self`

`hauntty inventory --self [--json]` runs the collectors in this process, so
it works anywhere the binary can execute: cron, a systemd timer, inside a
container. It accepts `--via-agent`, `--depth` and `--no-sudo`.

## A fleet census in one call

```bash
hauntty inventory --each X-node02,X-node03 --guests        # --guests = --nest --via-agent
```

With no view flag and three or more machines, this prints one line per
distinct fact with the machines that state it. Every "which machines have X"
question is one line of that output. The header's `saved=` names the flat
file of the same census; `--from <file> --ask '…'` asks it again offline,
and a question about one machine names it as the target
(`hauntty ask node03/db01 'port' 'ctr'`).

Use the by-fact output to answer and `--ask` to drill down. Reading a long
flat file one question at a time costs a turn per question; the by-fact
output already holds the answers.

### The flat format and saved censuses

`--flat` prints one line per entity, across hosts and guests, by machine
path. The shape of the output (values are illustrative):

```bash
hauntty inventory --each X-node02,X-node03 --guests --flat
# hauntty census flat v1 taken=<RFC3339> machines=9 complete=false saved=~/.hauntty/census/x-node02+x-node03/<UTC>.flat
# node03 machine complete=false root=false sudo=ok via=staged-binary
# node03 vm db01 state=running vcpu=2 mem_mib=4096 ips=198.51.100.32 agent=ok nested=guest-agent
# node03 ctr containerd/k8s redis image=docker.io/library/redis:7-alpine state=running ns=cache pod=cache-…
# node03 port tcp/22 sshd addrs=0.0.0.0,[::] unit=ssh.service
# node03 blind containers/docker-system probe failed — …
# node03/db01 ctr podman/user:svc postgres …
# Every later question, in one call, offline, from the saved census:
hauntty inventory --from <the saved= path> \
  --ask 'ctr state=running by scope' \
  --ask 'port tcp/6379' \
  --ask 'svc' \
  --ask 'blind'
# running containers per scope · who listens on 6379 · k8s NodePorts and
# LoadBalancers · the only things to probe by hand. One machine's lines:
grep '^node03/db01 ' <the saved= path>
```

The answers name the machines and the ones not read; a parser of your own
over the file (`awk`, `jq`, python) would have to redo both.

Every line kind and field is in [census-contract.md](census-contract.md).
`infra=1` marks a pod sandbox, which the first `awk` above leaves out.

### Containers: crash loops, exit status, addresses, exposure

A `ctr` line carries what the runtime's inspect records, read with the list
in one call per runtime scope (no script of yours, no process per
container):

```bash
# node03/app01 ctr podman/system worker image=… state=running restarts=673 restart=always ip=198.51.100.11 net=podman
# node03/app01 ctr podman/system job image=… state=exited restarts=0 restart=no exit=1 net=podman
hauntty ask 'hv1/*' 'ctr restarts>0' 'ctr state!=running exit!=0' 'ctr ip=192.0.2.14' \
  'ctr image=*redis* bind=any' 'ctr image=*postgres* bind=any'
# restarted by their policy · not running and failed · who holds an address ·
# caches and databases published on every address now (bind= reads ports=
# of a running or paused container; a stopped one's ports= is configuration)
hauntty changed 'hv1/*'      # a second look: each container whose restarts= grew is one line
```

One census cannot say that a count still grows; `count ctr.restarted>0`
names the machines with a container restarted at least once, and `hauntty
changed` the ones where it grew since. Podman restarts a crashing container
at once (seen `running` with a large count), docker backs off (seen
`restarting` with `exit=`). A container that never ran has no `exit=`, and
`exit!=0` needs one. A machine whose rows carry no `restarts=` (read from a
store on disk, or by an older hauntty) is named `unread (containers/state)`,
never counted as none. When a container started and finished is only in
`--json` (`started_at`, `finished_at`): it changes on every restart.

The label of a saved census is the `-s` ref, or the sorted `--each` refs
joined by `+`. With `--json` or `--summary` the saved path goes to stderr
(`# census saved: …`), so stdout stays parseable.

### What changed: `--diff`

```bash
hauntty inventory --each X-node02,X-node03 --guests --unit app.service          # baseline
# … make the change …
hauntty inventory --each X-node02,X-node03 --guests --unit app.service --diff   # only what changed
#  ~ node03/db01 unit system app.service … => state: failed → active
#  -- 0 added, 0 removed, 1 changed
```

The two calls name the same targets, depth, filter and facets, so the second
finds the first as its baseline. `reach=` in the flat header records them,
for example `nest+agent+match=qa-*+kernel`.

### Counting: `--summary`

`hauntty inventory -s <ref> --summary --json [--guests]` gives one row per
machine (`node02`, `node02/app01`), computed client-side from the same
census. A rootless row carries its owner, yours too (`podman/user:<you>`).

### Guests you cannot log into

```bash
hauntty inventory --each X-node02,X-node03 --guests --vm-match 'qa-*' --deploy \
    --kernel --pkg openssl --unit metrics-agent.service --flat
# (the shape of the output; values are illustrative)
# hauntty census flat v1 taken=… machines=252 complete=true saved=… reach=… vms_filtered=41 guest_parallel=32 guest_parallel_min=32 throttled=0 deployed=250
# node02 machine complete=true root=false sudo=ok via=staged-binary os=ubuntu-24.04 kernel=6.8.0-88-generic init=systemd pkg=dpkg kerr=0 vms_filtered=17
# node02 vm qa-001 state=running vcpu=2 mem_mib=4096 cur_mib=2048 ips=198.51.100.32 agent=ok nested=guest-agent
# node02/qa-001 machine complete=true root=true sudo=ok via=guest-agent tier=guest-binary os=ubuntu-24.04 kernel=… init=systemd pkg=dpkg kerr=3
# node02/qa-001 port tcp/9100 metrics-agent addrs=0.0.0.0 unit=metrics-agent.service user=metrics origin=unit
# node02/qa-001 unit system metrics-agent.service state=active enabled=enabled desc="Metrics agent"
# node02/qa-001 pkg openssl version=3.0.13-0ubuntu3 mgr=dpkg
# node02/qa-001 kerr "EXT4-fs error (device vda<n>): …" count=3 prio=err
```

Do not loop per guest, deploy by hand, or write your own probe for what the
census lacks. All of it is flags; the contract ("Guests you cannot log
into") states what each does. Two of them need more explanation.

Read `tier=` on each guest's machine line to see what answered inside it
(the tiers are in the contract, "Guests you cannot log into"). A `blind`
line that names `--deploy` is what the read-only script could not read: a
runtime socket with no CLI in the guest, a rootless podman it cannot enter,
a guest that is itself a hypervisor. Pass `--deploy` only when you need
that, because it writes a binary into each guest; `inventory
--probe-script` prints the script that runs otherwise.

### Facets in practice

- "Which machines run openssl older than X": `grep ' pkg openssl ' F` lists
  hosts, guests and their containers together. A container's line reads
  `pkg openssl version=3.3.2-r0 mgr=apk ctr=redis scope=podman/system`.
- Container images are read through `/proc/<pid>/root`, without exec, so
  distroless and scratch images answer too. Their `ctr` lines say
  `os=debian-12 pkg=dpkg`, `os=alpine-3.20.3 pkg=apk` or `os=unknown`.
- "Did the fix land": `--unit app.service` prints that unit's line on every
  machine, whatever its state.

### `--guest-parallel` and the pressure guard

`auto` exists because the right bound depends on the hypervisor: past
about its core count, more guests in flight only add CPU pressure
([ADR-0006](adr/0006-scoped-guest-census.md) §2). The guard's rules are in
the contract, "The census"; on a host without PSI the bound you pass
is the only limit. The header reports what happened: `guest_parallel=32 guest_parallel_min=8
throttled=41` is a census that spent 41 s held back. That is why it was
slow; it is not a hang.

### Reading the by-fact view

On a fleet built from one image, most flat lines repeat a fact another guest
already stated. `--by-fact` prints each fact once, with the machines that
have it, anomalies first (the shape of the output; values are illustrative):

```bash
hauntty inventory --each X-node02,X-node03 --guests --kernel --pkg openssl --unit metrics-agent.service --by-fact
# hauntty census by-fact v1 taken=… machines=250 read=244 unread=6 facts=41 saved=…
# hosts: read=2 unread=0
# 2/2 port tcp/22 sshd unit=ssh.service user=root bind=any
# guests: read=242 unread=6 domains=250
#   6     blind contents not censused — agent not answering   on: node02/qa-010 node02/qa-051 …
#  14/242 pkg openssl version=3.0.13-0ubuntu3.4 mgr=dpkg   on: node02/qa-004 node02/qa-021 …
#  20/242 port tcp/4444 nc unit=metrics-agent.service user=root bind=any   on: node02/qa-006 …
# 228/242 pkg openssl version=3.0.13-0ubuntu3.11 mgr=dpkg   except: node02/qa-004 node02/qa-021 …
# 242/242 port tcp/53 systemd-resolve unit=systemd-resolved.service user=systemd-resolve bind=lo
# 242/242 ctr podman/system web image=docker.io/library/nginx:alpine state=running ports=*(242)
```

Read it top down: the `blind` lines first (machines or areas the census
could not see; they have no denominator), then the rare facts, which are the
anomalies. A level of one or two machines, such as the hosts above their
guests, prints one `totals` line per machine that ends in the `grep` for the
rest: `node02 totals vms=125/126 running_ctr=3 ports=140 units=41
failed_units=0 blind=0   rest: grep '^node02 ' <saved file>`. The grammar
and what is shortened are in the contract, "The line formats".

### The output is a contract

An agent asks (`--ask`, `hauntty ask`) instead of parsing. A program that
consumes the census reads `hauntty inventory --contract`
([census-contract.md](census-contract.md)) once: the grammar of both
formats, whether each field is identity, stable or volatile, and the
guarantees.

## Health and GPUs in the census: `--health`

The shape of the output (values are illustrative):

```bash
hauntty inventory --each X-node02,X-node03 --guests --health --flat
# node02 health up=17h49m load=0.49/0.98/1.17 cpus=32 psi=0.0/0.0/0.0 mem_avail=36G/93G swap=0 steal=0.0% flags=ok
# node02 gpu 0000:01:00.0 "<card name>" placement=host driver=nvidia util=0% mem=1/96G temp=35C slowdown=95C power=32/600W default=600W fan=n/a pstate=P8 link=1/5x16 reasons=0x0 flags=ok
# node02 gpu 0000:41:00.0 "<card name>" placement=host+mig driver=nvidia … power=32/300W default=600W … flags=gpu-capped
# node02 gpu-mig 0000:41:00.0/0 profile=1g.24gb mem=0/24G
# node02 gpu 0000:81:00.0 "<card name>" placement=vm:app01 driver=vfio-pci telemetry=in-guest
# node02 gpu 0000:c1:00.0 "<card name>" placement=unbound driver=vfio-pci reserved_for=db01,gw01 telemetry=unavailable flags=ok
# node02/app01 health up=5m load=0.00/0.01/0.00 cpus=4 psi=n/a mem_avail=140M/336M steal=12.5% flags=steal-high
# node02/app01 gpu 0000:07:00.0 vendor=10de device=2bb5 driver=none telemetry=unavailable flags=ok
```

The flags and their thresholds are in the contract ("Health and GPUs") and
in `--json` as `health_thresholds`. How to read the lines:

- `steal-high` compares two samples a second apart.
- A card is listed whatever holds it, because the list comes from the PCI
  bus:

  | `placement=` | Meaning |
  |---|---|
  | `host` | this machine's driver holds it |
  | `host+mig` | split into MIG instances; one `gpu-mig <pci>/<n> profile= mem=` line each |
  | `vgpu` | carved into mediated devices; `vgpu=` names the domain holding each |
  | `vm:<domain>` | a running domain has it whole |
  | `unbound` | nobody |

- For `vm:<domain>` the readings are on the guest's own `gpu` line, under the
  PCI address the guest sees.
- A guest with the card and no driver says `driver=none
  telemetry=unavailable` and no `placement=`: only a hypervisor places.
- Which guests have a GPU is on the `vm` lines of the hypervisor, with no
  join and no guest entered: `guest_has_gpu=yes|no` and, with `yes`,
  `guest_gpu_type=`. They come from each domain's definition, so a shut-off
  domain configured with a card is `yes`. Ask `hauntty ask node02 'vm
  guest_has_gpu=yes'`; a domain whose definition was not read has no
  `guest_has_gpu=`, is not counted as `no`, and is named `unread (vms/gpu)`.
- A card no driver holds is named when another card of the same PCI
  vendor:device id is held by one; otherwise `vendor=` and `device=`
  identify it.
- `util=n/a` is utilization the driver does not report (a card in MIG
  mode): unknown, not idle. `gpu-clock-low` and `gpu-link-degraded` are not
  judged on it.
- `--json` decodes the reason bits the driver's header defines
  (`gpus[].reasons`). A bit it does not define stays a number and is never
  a flag.
- Not included: system sensors (hwmon temperatures, fans, CPU frequency
  caps, thermal-throttle counters).

## Kernel errors: `kernel`

```bash
hauntty kernel --each X-node02,X-node03 --guests --json   # hosts and every running guest, one object
hauntty kernel -s X-node02 --since 6h --priority warning
hauntty kernel --self                                     # this machine, no daemon
```

Per machine it reads the journal's kernel log for this boot (`journalctl -k
-b`, through `sudo -n` when your user only sees its own journal), with dmesg
as fallback. It takes lines at `--priority` and worse and groups them by a
normalized message (a PCI address becomes `<pci>`, `0x…` becomes `<hex>`,
digits become `<n>`), with count, worst priority, and first and last seen.
A retry flood of thousands of lines is one row.

Use it where you would otherwise run `dmesg | grep`: once the ring buffer
has lost the start of the boot, dmesg under-counts and the journal does not
(`ring_wrapped`). Before you report a hardware fault, check
`userspace_injected`: an "Xid 79 … GPU has fallen off the bus" that a
process wrote to `/dev/kmsg` looks exactly like the real one. In the
summary, `clean` + `with_errors` + `unreachable` = `machines`.

Result schema:
[json-output.md, `kernel --json` result schema](json-output.md#kernel---json-result-schema).
Rules: the contract, "Kernel errors".

## Server hardware from the BMC: `bmc`

**Experimental**: validated against one server's BMC; other vendors' Redfish may read differently.

```bash
hauntty bmc 192.0.2.16 --stdin-file bmc.cred                 # first call: the BMC's certificate fingerprint
hauntty bmc 192.0.2.16 --stdin-file bmc.cred --pin sha256:<hex>
hauntty bmc 192.0.2.16 -s node02 --stdin-file bmc.cred --pin sha256:<hex>   # from node02's network
hauntty bmc 192.0.2.16 --stdin-file bmc.cred --pin sha256:<hex> --json --all -o node03-bmc.json
```

A server's baseboard management controller knows what its operating system
does not report or reports wrongly: the board and its serial numbers, the
BMC's own and the CPLD's firmware, empty DIMM slots, a fan header with
nothing on it, the power supplies, the event log the BMC kept while the host
was off. `bmc` reads all of it over Redfish (a BMC normally answers while
the server is off, too), and prints one line per part, the firmware versions, the BIOS settings (and
those staged for the next boot), the log services, notes and blind spots.

It sends only GET: nothing it can send powers, resets, flashes, clears a log
or changes a setting, so an administrator's account is safe to give it. The
account goes in a file, one line `user:password` (`--stdin-file -` reads it
from stdin); it is never on the command line and never in the output.

Most BMCs serve a self-signed certificate. The first call then fails with
`bmc_tls_unverified` and names the fingerprint the BMC presented: compare it
with what the BMC's own console shows, then pin it. `--insecure` skips the
check and says so; prefer the pin.

Read what the BMC says as its claim. A field it served as spaces or as a
placeholder is listed in `blank=` (a FRU that was never written), not
invented; an empty slot is `absent`; what it refused or did not serve is a
`blind spot` line, and the exit status is 1. One exception: a vendor
(`/Oem/`) resource the account may not read is a blind spot and a warning
("the BIOS or the BMC vendor has fields this account cannot read"), and the
read still counts as complete, since the standard inventory does not depend
on it.

Each read is saved for `hauntty ask`: `~/.hauntty/bmc/<address>/<UTC>.json`
(mode 0600 in a 0700 directory: it holds serial numbers, MAC addresses, the
BMC's account names and the BIOS settings; never the account you passed),
the newest 20 of each BMC, without the `--all` resource bodies. stderr says
`# bmc report saved: <path>`. `--no-save` skips it. To keep a report of your
own, use `-o F` (written mode 0600), not a redirect.

Then ask about the hardware the way you ask about anything else:

```bash
hauntty ask node01 'hw memory state=Absent' 'fw BIOS version<2.05'
hauntty ask node01 node02 'bmc by cred_bootstrap' 'hw by health'
```

`ask` joins the newest saved report of each BMC to the machine whose
physical NIC MACs (or SMBIOS UUID) the BMC names, never by name, and answers
from it: kinds `bmc <address>`, `hw <part> <name>`, `fw <component>`
(`hauntty ask --keys` lists their keys). Nothing reads a BMC during `ask`
and no account is needed, so the answer is as old as the report: `bmc
read_at=` says when. A machine with no report joined is `unread (bmc)` on
every one of these answers. That is "not checked", never "none": read its
BMC with `hauntty bmc`, then ask again. A note on stderr (`hauntty: note:
…`) names a report that matched two machines, or a machine two reports
matched (joined to neither), and a machine whose census carries no hardware
identity. `fw … version<…` compares in plain version order, and the answer
says so: check a vendor's version string by hand at the boundary.

Result schema:
[json-output.md, `bmc --json` result schema](json-output.md#bmc---json-result-schema).
Rules: the contract, "Server hardware from the BMC".

## Container logs: `logs`

```bash
hauntty logs web -s X-node02 --tail 200          # on the host
hauntty logs web -s X-node02 --vm app01          # inside a guest, through its agent
hauntty logs web -s X-node02 --json              # one object: node, runtime, scope, id, rc, lines
```

The container is named by name or id prefix and resolved against a live
census of the target, the same one `inventory` takes. You need no container
CLI on your side and no quoted `podman exec` nested through ssh.

A rootless container of another user needs nothing from you: the census
names the owner and the tail runs as that user. For a live view, run the
runtime's own `logs -f` in a session and `hauntty peek` it: while it runs,
peek shows the last lines it wrote, marked `[stdout]` and `[stderr]`. A Kubernetes
container is read on the node with `kubectl logs` or `crictl logs`. The
limits of `logs` are in the contract, "Other host state".

---

## The guest transport: `hauntty guest`

Some guests have no sshd, no route from where you are, or no credentials you
hold. `hauntty guest …` (alias `hauntty g`) reaches them through the
qemu-guest-agent, which is a virtio-serial device, not a network. The daemon
already running on the hypervisor drives it through libvirt.

```bash
hauntty guest ls -s X-node02                      # which guests can be reached, and with which RPCs
hauntty guest exec -s X-node02 --vm app01 --json "systemctl is-system-running"
hauntty guest deploy -s X-node02 --vm app01       # places hauntty in the guest
hauntty guest push -s X-node02 --vm app01 ./app.conf /etc/app.conf
hauntty guest pull -s X-node02 --vm app01 /var/log/syslog ./syslog
```

The rules are in the contract, "Guests with no SSH". Read "capability is not
permission" there before the first use.

### A reach is not a session

`guest exec` looks like `exec` and is not: it runs as root, keeps nothing
between calls and returns its whole answer at once (the contract, "Guests
with no SSH"). So bound the output in the command (`| tail -200`,
`| grep -c`), give every path in full, and gate a background job on a file
it writes, read back with another `guest exec`. `transport: "guest-agent"`
is on every result; `truncated: true` means the output was cut in the guest
at the reply bound, and `cut` says how many bytes the command wrote and how
many came back (`rc` is still the command's). `reply: "gzip"` means the
output came back compressed from a guest that has gzip, so text up to 4 MiB
fits when it compresses under the bound; the lines and `rc` are the same as
`reply: "plain"`.

The same holds wherever a command reaches a guest (`run`, `exec --each
--guests`, the shell probe of a census): the reply comes back whole when the
command ends and nothing streams; the output is cut inside the guest at
3 MiB − 64 KiB (stderr a quarter of it, 770,048 bytes, and stdout the rest
less 4 KiB, 2,306,048 bytes, counted compressed where the guest has gzip;
plain, each a 64th less: 2,270,016 and 758,016), because a larger reply can make libvirt drop the guest's
agent channel (for more, redirect to a file and `guest pull` it); and every
call pays
a fixed cost of its own (an agent round trip, a fresh `/bin/sh`, completion
polled from 25 ms up), so one call that reads several things is cheaper than
several calls. Inside the command, one process per kind (one `systemctl
show` for all units, one `podman inspect` for all containers) keeps a fleet
sweep short: starting a process per item is what makes it slow.

### `guest ls` first

An agent that answers is not an agent that will run things. Debian and
Ubuntu ship `guest-exec` enabled; RHEL-family images block `guest-exec` and
`guest-file-*` by default in `/etc/sysconfig/qemu-ga`. `guest ls` reads what
each agent declares (`exec`, `file_io`) instead of assuming.

- `mem` shows `cur/max MiB` when the balloon holds less (`cur_mib` in JSON).
- The `hostname; uname -m` it runs inside each exec-capable guest is how it
  reports the guest's identity, and how `deploy` checks the architecture
  before it ships a binary.
- Two "cannot reach" cases read alike and are different problems. Either
  `state` is not `running`, and there is nothing to talk to. Or the daemon
  opened the read-only libvirt socket (any daemon whose user is not in the
  `libvirt` group): it can list domains but cannot issue an agent command,
  and says so in `agent.detail`. The fix is group membership on the
  hypervisor, not a retry.

`guest ls` also shows any hauntty already inside a guest, with its `trust`
(the rule is in the contract, "Guests with no SSH") and `current`: whether
its digest matches the binary the hypervisor's daemon runs, which is not
your client's until that daemon is restarted.

### `guest deploy`

```bash
hauntty guest deploy -s X-node02 --vm app01      # one guest
hauntty guest deploy -s X-node02 --all           # every running guest whose agent will take it
hauntty guest deploy -s X-node02 --dest /opt/hauntty --vm app01
```

`deployed: false` with `rc: 0` is success, not something to retry, and
`skipped: true` under `--all` is a guest whose agent cannot take a binary,
not a failed run. Leave the destination alone unless the image owner asked
for another: a system path is an install, and installs are an
infrastructure decision.

### The census inside guests

A container seen inside a guest and one seen on bare metal are described by
the same collectors (`inventory --self`), so the two cannot disagree. That
also makes the reach recursive:

```bash
hauntty inventory -s X-node02 --guests --json            # containers inside guests
hauntty inventory -s X-node02 --via-agent --depth 2 --json   # and inside their guests
```

Each guest is asked for `inventory --self --json --via-agent --depth N-1`,
so the flags you passed travel down the tree.

---

## Upgrades

`connect` alone does not upgrade a host whose daemon already runs (the
contract, "Upgrades"). It prints a note, and `list` prints, under that
daemon's sessions,
`! daemon runs vX (client vY, …) — restart to adopt the client's build: hauntty connect <host> --upgrade`
(for a daemon this client has no record of: `hauntty connect <user@host> --sid <SID> --upgrade`).

```bash
hauntty upgrade                     # plan: every host with a live session, and its daemon version
hauntty upgrade --yes               # execute (restarts stale daemons; ends their sessions)
hauntty upgrade ops@node02 ops@node03 --yes      # only these hosts
hauntty upgrade --hosts-file fleet.txt --yes     # targets from a file, one per line
hauntty connect user@host --upgrade              # one host
```

The procedure:

1. Run `hauntty upgrade` without `--yes` to answer "is the fleet current?";
   it changes nothing. Hosts that already match your version are skipped,
   and `connect --upgrade` of a current host does nothing and says so.
2. For each session the plan marks as running a command (`running seq N`,
   JSON `would_refuse: true`), wait for it (`hauntty wait -s <name> --seq
   N`), or decide to pass `--force`.
3. Run it again with `--yes`. Re-read each `HAUNTTY_SID` by name afterwards;
   what a restart keeps and loses is in the contract, "Upgrades".

hauntty has no registry of hosts, on purpose. To drive it from an
infrastructure registry, generate the target list there and pass it with
`--hosts-file`. The `--json` shape is in
[json-output.md](json-output.md#upgrade---json-schema).

### A daemon that keeps a resident inventory

A daemon is started with the flags of the call that starts it. On a
hypervisor, `--resident-inventory` makes it keep each domain's host devices
in memory, read from libvirt once a minute with no request in flight and
never through a guest agent
([what that means for the host](security-model.md#the-resident-inventory)).
It is off unless you ask, and it ends with the daemon.

```bash
hauntty connect ops@node02 --resident-inventory      # a host with no daemon yet
hauntty upgrade ops@node02 --yes --resident-inventory # a stale daemon, restarted with it
hauntty list -v                                       # its daemon line ends in resident-inventory
```

- `connect --resident-inventory` to a host whose daemon already runs changes
  nothing and prints a note: a restart ends every session on the host, so it
  is never implicit. For a daemon of the current version, end it yourself
  (`hauntty kill <primary> --daemon`, when no one else's sessions are on it)
  and connect again with the flag.
- A restart keeps it: `upgrade` and `connect --upgrade` start the new daemon
  with the flag when the old one had it, and say so (`flags_carried` in
  `--json`). `--resident-inventory=false` drops it.
- A census does not need it: `inventory --health` reads the same facts
  itself where the daemon holds none. With it, the `vms/gpu` source of the
  census carries `age_s` when something came from memory.

## macOS hosts

`connect` works against a Mac on Apple Silicon. What differs there (no
prompt detection, no PSI, no GPU section, a ports census that may be blind,
no libvirt or container collectors) is listed in the contract, "macOS
hosts". On a heavily loaded Mac a command's stderr can also carry one line
of bash's own, `bash: child setpgid (N to N): Operation not permitted`; it
is noise from bash's job control, the command ran normally
([architecture.md](architecture.md#records)).

## Failure modes

| Symptom | Cause | Fix |
|---|---|---|
| `session X: not found in any active daemon` | the SID is wrong or dead, or the tunnel dropped | `hauntty connect user@host` (reuses the daemon, prints the SID again) |
| `session X: connection refused` | the tunnel or the daemon is down | `hauntty connect user@host` |
| `list` row `[stale: forward dead] … nothing answers at host:~/.hauntty/X/hauntty.sock` | the local forward is up but its remote socket is missing | `hauntty clean; hauntty connect user@host` |
| `connect`: `forwarded … but no daemon answered through it`, then `remote daemon sockets: …` | the SID forwarded has no socket on the remote | `hauntty connect user@host --sid <SID from the message>` |
| `list`: `! no client lease held — …` | nothing holds a lease on that daemon | `hauntty connect user@host`; if you meant to leave, do nothing |
| a session you used yesterday is gone | the link died and the orphan grace elapsed (the daemon's log on the host says when) | `hauntty connect user@host`; keep long jobs in `systemd-run` |
| a command seems hung | it is waiting for input (`waiting_input`) | `hauntty peek -s <ref> -n 20` shows the prompt: the last `[stdout]` or `[stderr]` line under `--- seq N is running … ---` when the command printed it, the terminal's last line when the program asked on the terminal itself; run it again with `-y`, `--stdin-file` or a non-interactive flag (`attach` shows the command's output only when it ends) |
| status `state: "unknown"` with a `state_reason` | a process the daemon's account cannot inspect, such as `sudo` or `su` asking for a password; `-y` does not answer it | do not type into it blind: `peek` it (sudo's prompt is the terminal's last line), then rerun with `--stdin-file` or a non-interactive flag |
| `hauntty: collected in full on <hosts>, not narrowed to <parts> (<reason>)` on stderr after an `ask` | the question could not be collected narrowed (the staged run was refused or failed, for the reason given), so the whole census was taken: the answer is right, it only cost more | nothing for this answer; the reason says what to change (an unstamped dev client never stages; an old daemon: `hauntty upgrade` when its sessions allow) |
| `timed_out: true` with `rc` 143, 137 or 130 | the command hit its `-t` deadline and was stopped there, with the rest of its command line (143: SIGTERM ended it, 137: it had to be killed, 130: a builtin held the shell) | raise `-t` if the run time is legitimate |
| `# not answered within <deadline>: <n>   <machines>   (…)` after a `run` on several machines | those machines did not finish within the deadline: `-t`, or 20s each for `run --read-only` on more than one machine; on a host the command was stopped, in a guest it is left running (hauntty sends nothing to stop it) | the call the line ends with (the same call with a longer `-t`), on the machines it names; in a guest, check first that the earlier command has ended |
| `error_code: session_busy` | an earlier command still runs | `hauntty spawn`, `hauntty wait -s <ref> --seq N`, or `--queue` |
| `state: "detached"` | the connection dropped and could not be re-attached | the command still runs: `hauntty wait -s <ref> --seq N`, then `read` |
| `kill`: `… is the primary session …` | killing a primary stops the daemon and the sessions it lists | kill the spawned one you meant, or pass `--daemon` |
| `session ref "x" is ambiguous` | the same name or host matches more than one bound session | use the SID from the message |
| `session x: not bound on this client` | a daemon reports that name, but this client did not create or adopt it there | `hauntty connect <user@host> --name x`, or the SID |
| `session x: not bound on this client` for a host | `x` is the host name a daemon reports, which is never a ref | the target you typed at `connect`, or the SID; both are in the message |
| `upgrade`: `target_not_recorded` | no ssh target is recorded for that daemon; the row shows the name it reports | `hauntty upgrade <user@host>` with the target you connect it with |
| `connect user@localhost` fails | no sshd; sessions are SSH-only | use your normal shell |
| `this daemon predates the guest-agent transport` | the host's running daemon is older than your client | `hauntty connect user@host --upgrade` (ends that host's sessions) |
| `connected to the read-only libvirt socket (…)` | the daemon's user is not in the hypervisor's `libvirt` group | group membership on the hypervisor; a retry does not help |
| `--vm is required — name a libvirt domain` | a guest verb with no domain | `hauntty guest ls -s <host>` |
| `guest path "x" must be absolute — a guest reach has no working directory` | a relative guest path | give the full path |
| `guest-agent reply exceeded libvirt's message limit` (`guest_reply_too_large`) | a command ran without hauntty's bound and its output could not come back | bound it, or redirect in the guest and `hauntty guest pull` |
| `truncated: cut in the guest at the …-byte reply bound` | the command wrote more than the bound; `rc` is its own | bound it, or redirect in the guest and `hauntty guest pull` |
| `libvirt holds this domain's guest-agent channel in an error state` (`guest_channel_broken`) | libvirt dropped the channel on the hypervisor's side (for one, after a reply past its 10 MiB agent buffer); the agent in the guest may be fine | the owner restarts libvirtd (or virtqemud) on the hypervisor, reboots the guest, or restarts qemu-guest-agent inside it |
| `guest-agent channel exists but the agent is not answering` (`guest_agent_unavailable`) | qemu-ga stopped or is wedged in that guest | `systemctl status qemu-guest-agent` inside the guest |
| `this guest lacks head, tee, wc, cat or /dev/fd` (`guest_no_bound`) | the guest cannot bound a command's output, so nothing was run | install coreutils or busybox in the guest |
| `vm X: contents not censused — <why>` | the census did not look inside that guest | follow the reason: `--via-agent` when the agent is ready, `--deploy` when the script tier could not read something |
| `guests not censused over the agent: daemon … lacks the guest-binary trust rule …` | the staged census did not run and the daemon predates the guest-binary trust rule | name your own session so the staged census runs, or upgrade that daemon |
| `daemon_lacks_guest_trust` (`logs --vm`) | the guest's census would run through a daemon that predates the guest-binary trust rule | upgrade that daemon, or read the logs from a session in the guest |
| `vm_match_unenforceable` | only an older daemon's own op could take the filtered census | name your own session (not a host ref) and drop `--no-staged` |
| `vm_match_no_match` | the glob matched no domain; nothing ran | check the names with `hauntty guest ls -s <host>` |
| `stale_cross_binary` | the `hauntty-<os>-<arch>` beside your client is another build | `make build-all` |
| `"x" matches N containers` | an ambiguous `logs` ref | narrow with `--vm` or a fuller id |
| `connect user@<name from list>` fails DNS | `list` shows the name the machine gives itself; `connect` needs the ssh alias, and they can differ (`node02.infra.example`, `node02`) | connect with the alias, then address the session by name |

## Worked examples

### A GPU check across two hosts, then a job on the idle one

```bash
hauntty connect node02 node03 --name x            # sessions x-node02, x-node03

# The same query on both; the result says at once which is busy.
hauntty exec --each x-node02,x-node03 --json --lean \
  "nvidia-smi --query-gpu=name,utilization.gpu,memory.used --format=csv,noheader"

# Start a job on the idle one without blocking; gate later.
hauntty exec -s x-node03 -w=false -t 4h "cd ~/run && ./bench.sh > bench.out 2>&1"   # → seq: 3
hauntty wait -s x-node03 --seq 3
hauntty read -s x-node03 --seq 3 --stream stdout --limit 40
```

### Placing work by free GPU memory

One question per thing to know, in one call: no loop over hosts, no `jq`.

```bash
hauntty ask node02 node03 'gpu by mem' 'gpu util<10'
#   # [a1] gpu by mem   2 of 2 read
#   [a1.1] 1 mem=1/96G   on: node03
#   [a1.2] 1 mem=71/96G   on: node02
#   # [a2] gpu util<10   1 of 2 read
#   1 0000:41:00.0 "Example GPU 96G" placement=host driver=nvidia flags=ok util=3%   on: node03
```

`mem=` is used of total. A card in MIG mode has no whole-card utilization:
its `util=n/a`, and `util<10` does not match it.

### A batched change behind a health gate

The batches are the lines of one answer, so each change and its health
gate go to machines an answer named, and each change carries its proof.

```bash
hauntty ask node02 node03 node04 'unit app.service by state'
#   # [a1] unit app.service by state   3 of 3 read
#   [a1.1] 1 state=failed   on: node04
#   [a1.2] 2 state=active   on: node{02,03}
hauntty run '{{a1.1}}' --change 'sudo -n systemctl restart app' --verify='unit app.service state=active'
hauntty run '{{a1.1}}' --read-only 'curl -fsS --retry 20 --retry-delay 3 --retry-connrefused localhost:8080/health'   # rc=0: healthy
# only if the gate passed: the next batch
hauntty run '{{a1.2}}' --change 'sudo -n systemctl restart app' --verify='unit app.service state=active'
hauntty run '{{a1.2}}' --read-only 'curl -fsS --retry 20 --retry-delay 3 --retry-connrefused localhost:8080/health'
```

The first proof shows `state=failed → state=active` where the restart
worked. A restart of a unit that was active leaves `state=active` as it
was, so the second proof says `unchanged` for those machines; a machine
where the command failed, or where the unit is not active afterwards, is
a `not verified` or a `→` line. The gate is one process with its own
retries, not a shell loop: one call that waits and answers once, inside
the deadline of the `run`.

## Command reference

`-s S` means any ref: a SID, a name or a host. A host is the ssh target
you typed at `connect`, or its host part; the host name a daemon reports
is not a ref. Omit `-s` to use `$HAUNTTY_SID`.

```bash
# --- answers and changes (start here: the brief teaches these) ---
hauntty ask <targets> '<query>' ['<query>' …] [--once] [--guest-parallel N|auto]   # every question in one call
hauntty ask --keys                             # every kind and its keys, about 1 KiB, no target
hauntty run <targets> --read-only 'cmd' [--dry-run] [-t 30s] [--guest-parallel N|auto]   # what no query says; on several machines -t defaults to 20s each
hauntty run '{{a1}}' --change 'cmd' --verify[='<query>']  # only the machines an answer (or a change, '{{c1}}') named, with the proof
hauntty ensure <targets> '<recipe>'|--spec F|--check C --apply A   # a stated change: the plan [aN], nothing changed
hauntty ensure '{{a1}}' --rehearse[=<machine>]  # change, again, undo, as found: on one machine of the plan
hauntty ensure '{{a1}}' --yes [--wave N] [--max-fail N]   # the canary, then waves; the proof [cN]
hauntty ensure --recipes                          # sched=, ssh-key, sysctl, unit, line (about 1 KiB)
hauntty undo '{{c1}}'|<change id> [--yes] [--again] [--max-fail N]   # take an ensure roll-out back, from its record
hauntty fill [<targets>] report.tpl -o report.md [--check]     # the report, by reference
hauntty changed <targets> [--guest-parallel N|auto]   # what changed since your first look
hauntty baseline [<targets>]                   # which census `changed` compares with
hauntty gc [--idle 0]                          # close your own idle auto sessions (0: all now)

# --- connect ---
hauntty connect user@host [--name infra]       # deploy, start, forward; prints HAUNTTY_SID and HAUNTTY_NAME
hauntty connect node02 node03 --name X         # several hosts: sessions X-node02, X-node03
hauntty connect user@host --sid <SID>          # forward a known remote daemon socket
hauntty connect user@host --no-deploy          # never replace a running host's binary
hauntty connect user@host --upgrade [--force]  # restart a stale daemon (ends that host's sessions)

# --- run ---
hauntty exec -s S --json [--lean] "command"    # one JSON result object
hauntty exec -s S "command"                    # text form: metadata, then stdout
hauntty exec -s S --raw "command"              # only the command's stdout; exit status = its rc
hauntty exec -s S --json --tail 20 | --max-lines 300 | --meta-only "…"   # what is inlined
hauntty exec -s S --script deploy.sh [--inline] [-- args]   # a local script (- reads stdin)
hauntty exec -s S --cwd /srv/app "make"        # run in a directory without moving the session
hauntty exec -s S -t 30m "command"             # hard deadline (default 10m; bare seconds work)
hauntty exec -s S -w=false "command"           # do not block; returns the seq at once
hauntty exec -s S --queue "command"            # session busy: wait in line
hauntty exec -s S --stdin-file ./token.txt [--no-redact-stdin] "cmd reading stdin"
hauntty exec -s S --redact "curl …/api/status" # mask credentials in the recorded output
hauntty exec -s S -y "command"                 # answer prompts with "yes"
hauntty exec --each X-node02,X-node03 [--guests] [--vm-match 'qa-*'] [--guest-parallel N|auto] --json "cmd"

# --- files, output, waiting ---
hauntty push ./f S:/path [--mode 0755] [-q] [--json]
hauntty pull [--sudo] S:/path ./f
hauntty read -s S --seq N --stream stdout|stderr [--offset 100 --limit 50]
hauntty read -s S --last                       # the session's most recent command
hauntty peek -s S -n 20                        # last 20 terminal lines; while a command runs, also the last 20 of each of its streams
hauntty corpus [--since 1h] [--failed]         # the corpus of the machine it runs on
hauntty wait -s S --seq N | --pid N | --file F [--match RE] | --until 'CMD' [--every 1s] [-t 60s] [--json]
hauntty wait --each X-node02,X-node03 [--guests] --until 'CMD' --json
hauntty poll -s S --seq N                      # one status check

# --- sessions ---
hauntty spawn -s S --name build                # a parallel session; then -s build
hauntty list [-v] [--last-cmd]                 # all sessions (* = primary)
hauntty attach S                               # stream the terminal (read-only, Ctrl-C to detach); a command's output appears when it ends
hauntty kill -s build                          # a spawned session ends alone
hauntty kill <primary> --daemon                # stop the daemon and every session on that host
hauntty clean                                  # drop stale local sockets and tunnels
hauntty uninstall <host>                       # remove hauntty from a remote host

# --- host state ---
hauntty health -s S [--json]                   # load, PSI pressure, memory, GPUs
hauntty capabilities -s S [--json]             # what this daemon can report (alias: caps)
hauntty inventory --each X-node02,X-node03 --guests [--flat|--by-fact|--tree|--summary|--json|--diff [FILE]]
hauntty inventory … --guests --vm-match 'qa-*' --deploy --kernel --pkg openssl --unit x.service --health
hauntty inventory … --by-fact [--all] [--full-names]
hauntty inventory … --guests --guest-tier shell-probe   # only the read-only script in guests
hauntty inventory --from <saved.json|.flat> [view]      # render a saved census offline
hauntty inventory --contract | --schema [census|by-fact|ask|by-class|agreements] | --probe-script
hauntty inventory -s S [--nest] [--via-agent --depth 2] [--no-sudo] [--no-staged] [--no-save] [-t 3m]
hauntty inventory --self --json                # this machine, in this process
hauntty kernel --each X-node02,X-node03 --guests --json
hauntty kernel -s S --since 6h --priority warning [--no-sudo]
hauntty kernel --self
hauntty bmc <address> --stdin-file F --pin sha256:<hex> [-s S] [--json [--all]] [-o F]   # a server's hardware from its BMC
hauntty logs <container> -s S [--vm dom] [--tail N] [--json]

# --- guests with no ssh (alias: hauntty g) ---
hauntty guest ls     -s S [--json] [--vm-match G]
hauntty guest exec   -s S --vm dom [--json] [-t 30m] "cmd"   # one command, as root, stateless
hauntty guest deploy -s S [--vm dom|--all|--vm-match G] [--dest P]
hauntty guest push   -s S --vm dom ./f /etc/f                # guest paths must be absolute
hauntty guest pull   -s S --vm dom /var/log/x.log ./x.log

# --- fleet upgrade ---
hauntty upgrade [hosts…] [--hosts-file F] [--yes] [--force] [--json]
```

## Drop-in context block

For an agent's context file (for example `AGENTS.md`); the README carries
the same block. It points the agent at the two texts and states one rule it
must not miss before reading them, that a secret goes on stdin. Questions
about machines go to the brief (`hauntty guide`, held to about 3.5 KiB by a test); a
single session (connecting, waiting on a job, a deadline) goes to the
contract. It carries no `exec` recipe on purpose: with one at hand, an agent
falls back to a command per machine where one `ask` answers for all of them.

```markdown
## hauntty (remote hosts)
Use `hauntty` for remote hosts instead of `ssh host "cmd"`; on this machine use your normal shell.
Run `hauntty guide` once per session, unless a registered gate delivers it, and follow it: name the machines and the question (`hauntty ask`), then act on the machines an answer names (`hauntty run`).
Not a question about machines (one host and a shell that keeps its state, waiting on a job, a deadline): the rules are in `hauntty guide --contract` and each verb's `--help`.
A secret goes through `--stdin-file`, never in the command text.
```

## Report what you found

Where to report is in the contract, "Reporting what you found". How:

- Make claims only about what you ran, and say what was and was not
  exercised. A misdiagnosis you caught is as useful as a bug: say what
  misled you.
- Put the cheapest suggestion first, and a measured number instead of an
  adjective. If an item is directly actionable, say so in one line a
  maintainer can turn into a change.
