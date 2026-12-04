# hauntty

**Hand a KVM fleet to an AI agent, through the SSH you already run.**

hauntty lets an operator, or an AI agent working for one, ask a whole KVM
fleet a question (hosts, VMs, containers, units, ports, packages, GPUs) and
act on exactly the machines the answer names. A machine it could not read is
named with the reason, never counted as clean. It works through the SSH you
already run: no new port, no new credential, nothing installed in any guest.
One Go binary, Apache-2.0.

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

![Two panels of horizontal bars, the same model on the same 400-VM audit, 3 runs per arm. Model cost per run: plain SSH $2.04 (runs $1.69, $2.35, $2.09), hauntty $1.25 (runs $1.36, $1.14, $1.25), 39% lower. Elapsed time per run: plain SSH 623 s (runs 530, 834, 506 s), hauntty 374 s (runs 351, 361, 410 s), 40% lower.](docs/assets/audit-400.svg)

**The same model, the same 400-VM audit:** through hauntty the agent's
model cost was **$1.25 per run against $2.04** with plain SSH (39% lower)
and the audit took **374 s against 623 s** (40% less elapsed time), with
86, 86 and 86 of 86 items correct against 85, 86 and 85. The SSH agent
reached the guests the same way, through the hypervisor; it spent its extra
calls collecting raw output and writing parsers for it. Limits: a
lab-controlled fleet and one task, which the release candidate was tuned
on; three runs per arm, where p = 0.10 is the floor of the exact test; one
of the two hypervisors ran an older daemon. Conditions, every run and the
earlier studies: [docs/results.md](docs/results.md).

## Try it: one question, offline

The sample census ships with the source, at
`internal/census/testdata/contract/fleet.json`. With only the binary, fetch
the sample of this version:

```bash
curl -fsSLO https://raw.githubusercontent.com/sch0tten/hauntty/v0.11.4/internal/census/testdata/contract/fleet.json
```

*Offline demo using the bundled sample census.*

```console
$ hauntty --profile agent inventory --from fleet.json --ask 'unit state=failed'
# hauntty census ask v2 taken=2026-12-01T18:00:00Z machines=13 complete=false saved=- reach=nest+agent+match=lab-*+health+kernel+pkg=ghost,openssl+unit=ghost.service,metrics-agent.service vms_filtered=7 guest_parallel=32 guest_parallel_min=8 throttled=12.5 deployed=1 asks=1 lines=4 bytes=574
[u1] unread 3, not checked (say so) — agent=absent: node02/dark node03/lab-dark; agent=no-exec: node02/rhel9; and unread above 1, not read, so the machines under it are unknown: x-gone
# [a1] unit state=failed   1 of 7 read [u1]
1 data.mount state=failed   on: node02/qa-n02-003
next: hauntty guide   (the rules of this build; read it once)
$ echo $?
1
```

The sample is a synthetic fleet with invented names. Of the 7 guests read,
one has a failed `data.mount` unit. The `[u1]` line names the guests that
could not be read, with the reason (no guest agent; an agent that refuses
command execution), and a host, `x-gone`, that could not be reached at all,
so the machines under it are unknown. None of them is counted as clean. The
exit status is 1 because a host in the census could not be read, so the
answer is not a clean verdict: a script should keep treating it as a
failure. `--profile agent` prints what an agent receives; at a terminal,
without it, the same answer prints with every field. Nothing is contacted.
In a clone, with `--from internal/census/testdata/contract/fleet.json`, the
header also names the flat copy beside that file (`saved=`).

## Then ask your own fleet, read-only

One call, from the machine you run `ssh` on, against a host you can already
log in to:

```bash
hauntty ask ops@node01 --once 'unit state=failed' 'port origin!=unit by origin'
hauntty ask 'node02/*' --once 'vm state!=running' 'unit state=failed'   # a hypervisor's guests, through their agent
```

A question changes nothing on the machines it reads. hauntty connects over
your SSH, copies its own binary to `/tmp` on the host, collects what the
questions need and prints the answer; `--once` closes the sessions the call
opened and saves nothing. `hauntty uninstall ops@node01` removes what it
left on that host ([below](#what-it-leaves-on-a-host)).

## Install

### For a person

Install it once, on the machine the agent runs on. `connect` deploys to each
host the binary that matches the host's platform, taken from beside the
client, so keep the binaries for your hosts' platforms next to it. Remote
hosts need SSH access, bash, and Linux with glibc (amd64 or arm64) or macOS
on Apple Silicon.

**From a release.** Releases are built only by the release workflow
([release.yml](.github/workflows/release.yml)), from a tag: binaries for
Linux on amd64 and arm64 and for macOS on Apple Silicon, an SBOM per binary,
`SHA256SUMS`, a keyless Sigstore signature of that file, and a build
provenance attestation per binary. With `gh` logged in:

```bash
TAG=v0.11.4
mkdir -p ~/.local/bin
gh release download "$TAG" -R sch0tten/hauntty -D ~/.local/bin \
  -p 'hauntty-*64' -p SHA256SUMS
cd ~/.local/bin
shasum -a 256 --check --ignore-missing SHA256SUMS        # the binaries match the checksums (Linux: sha256sum)
for f in hauntty-*64; do gh attestation verify "$f" -R sch0tten/hauntty; done   # and were built by this repository's workflow
chmod +x hauntty-*64
ln -sf "hauntty-$(uname -s | tr A-Z a-z)-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')" hauntty
hauntty version                                          # hauntty v0.11.4 (…), with ~/.local/bin on PATH
```

The release page shows how to check the Sigstore signature of `SHA256SUMS`
with `cosign`.

**From source** (Go 1.27.4 or newer, fetched automatically by an older `go`;
no C toolchain):

```bash
git clone https://github.com/sch0tten/hauntty && cd hauntty
make build-all                          # ./hauntty and the three cross binaries
cp hauntty hauntty-* ~/.local/bin/
```

Use a stamped build, not a bare `go install`: `connect` compares version
lines to decide whether a host needs redeploying.

### For an agent

Paste this into the agent's session, with the host filled in:

```text
Install hauntty and answer one read-only question about HOST.

1. Run `hauntty version`. If it is missing or older than v0.11.4, install it
   as the hauntty README's "For a person" section says: download the release
   binaries and SHA256SUMS into ~/.local/bin, check the checksums and the
   attestations, link the binary for this machine as `hauntty`. Do not use
   sudo. Do not install anything on remote hosts yourself.
2. Run `hauntty guide` once and follow its rules for the rest of this session.
3. Run `hauntty ask --keys` to see which facts a question can name.
4. Ask, read-only, in one call:
   hauntty ask HOST --once 'unit state=failed' 'port origin!=unit by origin'
   If HOST is a libvirt hypervisor, ask about its guests instead:
   hauntty ask 'HOST/*' --once 'vm state!=running' 'unit state=failed'
5. Report the answer as printed, including the `[u…]` line of machines that
   were not read. A non-zero exit status with answers printed means some
   machine was not read or a question was refused: say which, as the output
   says.
Do not send any command with `--change`, do not run `upgrade`,
`guest deploy` or `uninstall`, and stop and ask if anything needs a password.
```

To make it standing practice, put this in the agent's context file:

```markdown
## hauntty (remote hosts)
Use `hauntty` for remote hosts instead of `ssh host "cmd"`; on this machine use your normal shell.
Run `hauntty guide` once per session and follow it: name the machines and the question (`hauntty ask`), then act on the machines an answer names (`hauntty run`).
Not a question about machines (one host and a shell that keeps its state, waiting on a job, a deadline): the rules are in `hauntty guide --contract` and each verb's `--help`.
A secret goes through `--stdin-file`, never in the command text.
```

`hauntty guide` prints the brief, about 3.5 KiB, embedded in the binary so
it matches the build that prints it; `hauntty guide --contract` has every
rule. A site can add its own rules in `~/.hauntty/guide.local.md`. The full
guide, with recovery procedures, is [docs/agent-guide.md](docs/agent-guide.md).

### What it leaves on a host

The binary at `/tmp/hauntty`; records under `~/.hauntty`; a socket link
`/tmp/hauntty-<sid>.sock`; copies of a client's build that `ask`,
`inventory` or `kernel` staged, `/tmp/hauntty-staged-<uid>-*`; and, if a
deploy was cut off, a `/tmp/hauntty-stage.*` directory. `hauntty uninstall
<host>` stops the account's daemon and removes all of these that belong to
the account. When your SSH connection has been gone for five minutes and
nothing is running, the daemon ends its sessions and exits by itself; the
files stay until `uninstall`.

## What it is for

- **The audit after an incident, the check before a rollout.** One call
  asks many questions of many machines, guests included, and every answer
  names the machines it could not read.
- **Acting on exactly the machines an answer named.** `{{a2}}` is the
  machines answer `a2` named; `run '{{a2}}' --change '…' --verify` changes
  them and proves the result, `changed` shows what moved since the first
  look, and `fill` writes a report whose machine lists come from the
  answers, not from typing.
- **Guests you cannot log in to.** A libvirt guest is read through its
  qemu-guest-agent: no sshd, no guest network, no credential in the guest.
- **GPU hosts.** Cards are census facts, on the host, split into MIG
  instances or passed whole to a guest.
- **A shell that keeps its state**, for the work that is one host at a
  time: each session keeps its directory and environment between commands,
  and every command is recorded.

## Write-ups

- [One AI Agent, Two Ways to Audit 400 VMs](https://ure.us/articles/hauntty-400-vm-audit/): the audit result, in two minutes.
- [When a Fleet Audit Changes the Fleet](https://ure.us/articles/harness-for-fleet-agents-hauntty-measured/): how the read path was tested, a defect where the census started the service it was checking, and what is not shipping yet.

## Security model: no new way in

hauntty opens no port and adds no credential. The operator has already
decided who may reach a host and how: an account, its keys, the SSH server's
policy. hauntty uses that decision and adds none of its own: **no listening
port, no credential of its own, no cryptography of its own.** The daemon's
only endpoint is a Unix socket reached through your SSH connection, and what
your account cannot do over SSH, hauntty cannot do.

What follows from it, including its cost:

- **The account the daemon runs as is the whole trust boundary.** Any process
  of that account on the host can drive every session there. hauntty cannot
  tell two callers of one account apart.
- **A client treats a daemon as untrusted input.** What a daemon reports is
  validated before it reaches your shell, an `ssh` command line, a file
  name or your terminal. A compromised host can still lie about itself.
- **Names are bound by the client.** A session name or a host resolves only
  where your client bound it: a host is the SSH target you typed at
  `connect` (or its host part), and a name is one of a session created or
  adopted through it. The host name a daemon reports is shown and never
  used as a ref, so what a daemon says about itself never selects the
  session a ref names. One report still steers work: `--each --guests`
  sweeps the guests of two targets once when their daemons report the same
  machine ID and host name ([SECURITY.md](SECURITY.md#known-gaps)).
- **Another local user gets no way in through `/tmp`.** On the operator's
  machine the client dials only sockets its own account owns, and after
  connecting asks the kernel which account is listening and hangs up on any
  other. On the remote host the SSH forward ends at the daemon's own socket,
  in a directory only its account can write, not at the name in `/tmp`.
  `/tmp/hauntty` runs only if it exists and is the account's own regular
  file, with one hard link, that no one else can write; one that another
  user put there first is not run, and blocks `connect` until it is removed.
  What is checked where is in
  [docs/security-model.md](docs/security-model.md#other-local-users-and-tmp).
- **On a hypervisor, the guest verbs run as root in guests.** A daemon whose
  account can open libvirt's read-write socket can execute in every guest
  that runs a qemu-guest-agent. That is not new privilege, but it is one
  command away.

| Where | Use it? |
|---|---|
| Hosts where the SSH account is already fully trusted: single-tenant servers, your own fleet | Yes. This is what it is built and tested for. |
| Hosts where other people or services share the daemon's account | No. |
| As a privilege or tenant boundary | No. It is not one. |

Telling callers apart is planned as a layer on top of SSH, not a replacement
for it. How to report a vulnerability, the known gaps and the advisories are
in [SECURITY.md](SECURITY.md); each privileged operation and the limits of
output masking are in [docs/security-model.md](docs/security-model.md).

## Questions about a fleet

For more than one machine, name the machines and the questions. hauntty
opens and reuses the sessions, reaches guests through their agent, collects
one census per machine, and answers every question from it:

```bash
hauntty ask 'node02/*' 'node03/*' 'ctr by scope' 'unit state=failed' 'not port tcp/22'
hauntty run '{{a2}}' --read-only 'systemctl status --failed'      # on exactly the machines answer a2 named
hauntty run '{{a2}}' --change 'systemctl reset-failed' --verify   # a change there, with its proof
hauntty fill 'node02/*' 'node03/*' report.tpl -o report.md        # a report whose machine lists are filled in by reference
hauntty changed 'node02/*' 'node03/*'                             # what differs since the first look
```

Questions, `run --read-only`, a change by handle with `--change` and
`--verify`, `changed` and `fill` were run on a hypervisor with 300 real
guests, and in the 400-VM audit; what has run only against scripted daemons
and the end-to-end suite's generated hosts is listed in
[docs/validation.md](docs/validation.md#census-answers).

An answer is lines, not JSON to parse. As an agent receives it:

```text
[u1] unread 2, not checked (say so) — agent=absent: node02/qa-010; agent=no-exec: node03/qa-021
# [a1] ctr by scope   11 of 29 read [u1]
[a1.1] 2 scope=podman/user:appsvc   on: node02/qa-{006,011}
[a1.2] 9 scope=podman/system   on: node02/qa-{001-003,005} node03/qa-{017,019,022-024}
```

Of the 29 machines read, 11 run containers: 2 rootless, 9 rootful. The
rarest line comes first, and `--all` prints every field of every line.

- **Machines with the same answer are one line**, with their names
  compressed (`qa-{006,011}`, `{003-005}`), so when the guests agree the
  answer for fifty is about as long as the answer for five.
- **Unread is never clean.** The two machines that could not be read are
  named once, with the reason (`[u1]`). A guest that is shut off or did not
  answer is never counted among those that do not have the thing.
- **An answer is a target.** `{{a2}}` is the machines that answer named.
  `run` resolves targets to machines before anything runs; `--dry-run`
  prints where a command would go.
- **One grammar**: `[not] <kind> [<name>] [<key><op><value>] [by <key>]`
  over machines, VMs, containers, ports, units, packages, kernel errors,
  health and GPUs. It covers presence, absence, counts per machine, version
  comparison and grouping by a value.

The grammar and every line format are part of the
[census contract](docs/census-contract.md); the reasoning is in
[ADR-0010](docs/adr/0010-answers-not-raw-material.md).

## Guests that have no SSH

From a session on a hypervisor, hauntty reaches a libvirt guest through its
qemu-guest-agent: no guest credentials, no guest network.

```bash
hauntty guest ls   -s node02                            # domains, and what each agent allows
hauntty guest exec -s node02 --vm app01 --json "cmd"    # one request, as root in the guest
hauntty inventory  -s node02 --guests --vm-match 'qa-*' # a census inside guests, read-only
```

This is a bounded request and response, not a session, and it runs as root.
Read [the guest-agent transport](docs/security-model.md#the-guest-agent-transport)
before using it; the design and its limits are in
[ADR-0003](docs/adr/0003-guest-agent-transport.md).

## GPUs across a fleet

Hosts that serve models are asked about their GPUs as often as about their
units and ports, so a card is a census fact like any other: collected in the
same call, grouped when identical, and asked about in the same words.

```bash
hauntty health    -s node01                             # per card: temperature, power, clocks, link, throttle reasons, processes
hauntty inventory -s node01 --health                    # every card on the PCI bus, where it is, and its flags
hauntty ask node01 node02 'gpu' 'gpu-mig' 'gpu placement=unbound'   # one question to many hosts
```

Cards are listed from the PCI bus, not from a driver, so a card is counted
whatever holds it, and each one says where it is:

| `placement` | The card is |
|---|---|
| `host` | held by a driver on this machine |
| `host+mig` | split into MIG instances, each a line of its own with its profile and memory |
| `vgpu` | carved into mediated devices, each with the domain that holds it |
| `vm:<domain>` | passed whole to a running guest |
| `unbound` | held by nobody; `reserved_for` names the domains configured to take it |

**A card passed to a guest is read where it lives.** The hypervisor's line
says `telemetry=in-guest`, and the readings are in the guest's own census,
reached through the guest agent. A guest that holds a card and cannot be
read is a named blind spot, not a missing card.

**Readings are judged against the card's own limits.** Temperature against
the slowdown threshold, power against the limit and the default limit,
throttle reasons decoded bit by bit (a bit with no documented name stays a
raw number). Flags such as `gpu-hot`, `gpu-throttled`, `gpu-capped` and
`gpu-ecc` are decided by constants the census prints beside them.

**A reading the driver did not give is absent, with the reason.** A card in
MIG mode has no whole-card utilisation, so hauntty prints `util n/a (not
supported in MIG mode)` where a zero would read as an idle card, and does
not judge the flags that depend on it. Each MIG instance carries its ids and
UUID, and each process the instance it runs in.

Telemetry is for NVIDIA cards, from NVML loaded in-process with `nvidia-smi`
as the fallback; `hauntty capabilities` says which one a host uses. Other
cards are listed and placed, with `telemetry=unsupported`. Reference:
[GPUCard](docs/census.md#gpucard); design:
[ADR-0008](docs/adr/0008-health-and-host-first-gpu-census.md).

## Knowing what a host runs

```bash
hauntty health    -s infra --json                       # load, pressure, memory, GPUs
hauntty inventory -s infra                              # VMs, containers, units, listening ports and what owns them
hauntty connect node01 node02 node03 --name x           # one session per host: x-node01, x-node02, x-node03
hauntty inventory --each x-node01,x-node02,x-node03 --diff   # what changed across a fleet since the last census
```

The census reads libvirt, docker, podman (rootful and other users' rootless),
Kubernetes, systemd and the socket table. Every probe records where its
answer came from and whether it could read, and one field, `visibility`,
says whether the census is complete: an empty list is never ambiguous
between "nothing runs here" and "I was not allowed to look". The output is a
documented contract ([docs/census-contract.md](docs/census-contract.md)).

## Underneath: sessions that keep their state

The fleet answers stand on a session layer that is useful alone: a real
shell on each host that keeps its state, answers with metadata before
payload, and records every command it ran.

```console
$ hauntty connect ops@node01 --name infra
HAUNTTY_SID=df2f12f7
HAUNTTY_NAME=infra
HAUNTTY_SOCK=/tmp/hauntty-df2f12f7.sock
HAUNTTY_HOST=ops@node01

$ hauntty exec -s infra "cd /tmp && export STAGE=canary"
seq: 1
cmd: cd /tmp && export STAGE=canary
rc: 0
stdout_lines: 0
stderr_lines: 0
cwd: /tmp
elapsed: 0.1s

$ hauntty exec -s infra 'pwd; echo $STAGE'
seq: 2
cmd: pwd; echo $STAGE
rc: 0
stdout_lines: 2
stderr_lines: 0
cwd: /tmp
elapsed: 0.1s
---
/tmp
canary

$ hauntty exec -s infra --json "ss -Htln | wc -l"
{"sid":"df2f12f7","session_name":"infra","resolved_via":"name","seq":3,"state":"done","rc":0,"stdout_lines":1,"stderr_lines":0,"cwd":"/tmp","elapsed_s":0,"duration_ms":54,"stdout":["4"]}
```

Output as this build prints it; the session ID and the timings differ on
every run. `--json` is one line when its output goes to a pipe or an agent's
tool call, as here, and indented at a terminal (`HAUNTTY_JSON_PRETTY=0` or
`1` decides). The second command runs in the shell the first one left: same
directory, same environment. A short output is returned with the result; a
long one is counted and read on demand
(`hauntty read -s infra --seq N --offset O --limit L`).

This is what a terminal or a script gets. An agent harness gets the agent
profile, which prints shorter lines: `connect` prints one,
`HAUNTTY_NAME=infra HAUNTTY_SID=df2f12f7 host=ops@node01 status=started`;
`exec` without `--json` prints a header of the form `rc=0 lines=2 …` and
then the command's output; and when there is a following step, the last
line names it (`next: …`).

**A shell that keeps its state.** Each session is its own PTY and bash, with
its own directory, environment and history. Up to 16 per host; commands run
one at a time within a session and in parallel across sessions. A command
sent to a busy session is refused unless the caller asks to queue it.

**Metadata before payload.** A command returns its sequence number, exit
code, stdout and stderr line counts and working directory. Output is stored
per command and read on demand, by offset and limit.

```bash
hauntty exec -s infra -t 1h "make test"           # hard deadline; the process group is killed, the real rc kept
hauntty exec -s infra "./migrate.sh > m.log 2>&1 &"   # returns at once, reports background_pids
hauntty wait -s infra --pid 12345                 # blocks on the remote's own process table
hauntty wait -s infra --file m.log --match 'migration complete'
hauntty spawn -s infra --name build               # a second, isolated session on the same host
```

**Command state from `/proc`.** Whether a command is running, waiting for
input or done comes from the kernel's view of the terminal's foreground
process group, so a background job never confuses a command's status.
Waiting for input is reported only on proof that a process is blocked
reading its terminal; a prompt the account cannot inspect, such as `sudo`
asking for a password, is reported as unknown, with the reason. Completion
is the exit-code file, seen within 100 ms.

**Recovery without a human.** If a command ends the shell, the session
restarts under the same ID and says so.

**Secrets out of the record.** `--stdin-file` feeds a payload to the process
without writing it to any transcript, and masks it in recorded output if the
command echoes it; `--redact` masks credential-shaped text. This is pattern
matching with stated limits, not a guarantee.

**A record of what ran.** Each command that ends is one JSON line in
`~/.hauntty/corpus.jsonl` on the host: session, user, time, directory,
command line, exit code, line counts, duration, and how it ended when that
was not its own exit (a deadline, a withdrawal, a shell that died).
`hauntty corpus --failed --since 24h`, run on that host, queries it (from
the operator's machine: `hauntty exec -s <ref> --raw '/tmp/hauntty corpus
--failed --since 24h'`); the client does not collect it. `hauntty peek` shows a
session's terminal and the output of the command running in it so far, and
`hauntty attach` streams the terminal, where a command's output appears when
it ends. hauntty records; it does not score or block commands.

## How it works

![The hauntty client on the operator's machine reaches one daemon per remote host through a single SSH connection that forwards the daemon's Unix socket and holds its lease; the daemon owns the sessions, their records, the process monitor, the census collectors and, on a hypervisor, a libvirt connection to guest agents](docs/assets/architecture.svg)

Line-delimited JSON over the socket ([docs/protocol.md](docs/protocol.md));
components and their invariants in [docs/architecture.md](docs/architecture.md);
design decisions and what each one changed in [docs/adr/](docs/adr/).

## How it compares

| | plain `ssh host cmd` | ssh + ControlMaster | tmux over ssh | Ansible | hauntty |
|---|---|---|---|---|---|
| Connection per command | new | reused | reused | reused per play | reused |
| cwd and env persist between commands | no | no | yes | no | yes |
| Structured result (rc, counts) before output | no | no | no | per task, with output | yes |
| Knows a command is waiting for input | no | no | no | no | yes (Linux) |
| Per-command record on the host (command, rc, output) | no | no | no | module calls in syslog | yes |
| Declarative state, idempotence, inventory of record | no | no | no | yes | no |

hauntty is not a configuration manager, an orchestrator or an access plane.
It is the session layer under an agent, or a control plane, that already
knows what it wants to run. If you need identity, approval and recording for
people, that is what an access plane such as Teleport is for; if you want to
script SSH from your own program, a library such as Paramiko or Fabric gives
you the connection and leaves the session model to you.

## Scale

Battle-tested managing 300 VMs on one host with three GPUs, in full
passthrough and through MIG slices: builds of this release drove 300 guest
VMs under QEMU/KVM on one hypervisor, with containers inside the guests,
while one of its three NVIDIA cards was split into three MIG instances held
by containers on the host; a card passed whole to a VM by QEMU was validated
separately, with an earlier version. No MIG slice inside a VM was tested.
The 400-VM audit above ran across two hypervisors, 300 and 100 guests. The
answer format was checked offline, on generated fleets of up to 2,500
guests. No single host with more guests has run
([validation](docs/validation.md#fleet-size)).

Each hypervisor's daemon reads its own guests, one per host core, and backs
off when the host's CPU or memory pressure rises; hosts are read in
parallel. A guest that is slow but still answering holds its slot until its
bound, so the design is not yet non-blocking end to end
([ROADMAP.md](ROADMAP.md#scale)).

## Limits

- The remote needs `bash`, and Linux with glibc (amd64, arm64) or macOS on
  Apple Silicon. No musl hosts (Alpine), no Windows.
- No caller authentication: the account is the boundary (see above).
- 16 sessions per host; file transfer up to 16 MiB (use `scp` or `rsync`
  beyond that).
- Waiting-for-input detection is Linux only.
- `--yes` answers any prompt it detects, including a destructive one.
- Pre-1.0: the wire protocol and the `--json` output are documented, and may
  still change between minor versions.
- Run with up to 300 guests on one hypervisor and 400 on two
  ([Scale](#scale)). A fleet grows by adding hosts, each sweeping its own
  guests. Thousands of short-lived microVMs on one host (no libvirt, no
  guest agent) are not its case.
- What it adds is on questions the census answers: one call collects them
  all, the answer is grouped and bounded, and every machine not read is
  named. The figures against plain SSH are for one lab audit, with the
  limits stated beside them ([docs/results.md](docs/results.md)). A
  question outside its facts (what a proxy's configuration points at, the
  software version inside a container) is a `run` of your own command, and
  there hauntty is a transport that names every machine it reached and did
  not.
- A guest's reply comes back whole when its command ends, bounded inside
  the guest at 3 MiB − 64 KiB of output (stdout and stderr together, as
  `guest exec --help` states); past it the output is cut and the result
  says so. Nothing streams out of a guest yet.

What is planned is in [ROADMAP.md](ROADMAP.md).

## How it is tested

- Unit and integration tests run under the race detector against a real bash
  on a PTY, on Linux and macOS. Each test binary gets a private socket
  directory and `$HOME`, so it does not use the machine's real sockets or
  state.
- The daemon's request loop and the parsers of wire frames, of what a
  remote host prints during `connect`, `upgrade` and a staged run, of `ss`,
  of a guest's census and kernel replies, of the output of `wait --until`,
  and of another user's podman `storage.conf` have fuzz targets that hold a
  stated property, run briefly on every change and longer nightly.
- The guest-agent transport is tested against a stand-in agent that enforces
  the real agent's limits. No test runs against a real qemu-guest-agent;
  what has run by hand against real guests and hardware, and what has not,
  is in [docs/validation.md](docs/validation.md).
- A test binary cannot list or signal a process its run did not start, or
  remove or rename a file outside its run's private directory
  ([internal/osguard](internal/osguard/doc.go)). Other file writes are not
  confined.
- An end-to-end suite ([e2e/](e2e/)) drives the built binary over real SSH
  against a generated estate of containers with a known answer key.
- The workflows in `.github/workflows/` run all of this on every change and
  nightly. Until they run on this repository (planned,
  [ROADMAP.md](ROADMAP.md#project)), the maintainer runs the same `make`
  targets and the end-to-end suite before every merge and tag.
- Before the release, two rounds of live validation on a hypervisor with 300
  guests found 7 and then 9 defects, each fixed with a test. One of them: a
  census by the guest-side binary started `podman.service` through its
  socket and then reported it running. The census now never connects to a
  socket that only systemd holds, and the fix was checked again on the same
  hardware ([docs/validation.md](docs/validation.md)).
- Release binaries are built only by the release workflow, from a tag, after
  the tagged commit's tests pass there.

## What is next

- **Next version (built, not yet released):** a change stated as the state
  wanted (`hauntty ensure`, with `undo`): rehearsed on a canary machine,
  rolled out in waves that stop on the first failure, with a proof per
  machine and the previous value kept for undo. Today a change is
  `run --change` with `--verify`.
- **Roadmap:** workload identity for callers and daemons with SPIFFE,
  issued by SPIRE, as the strong form of socket authentication; attestation
  per session and per tunnel; a gateway for agents of several users and
  tenants; a scale-out tier inspired by spine-and-leaf networks (per-host
  daemons as leaves, aggregation points as spines) toward thousands of
  hosts; change detection from the hypervisor's own counters with nothing
  run in the guest; Cloud Hypervisor. Each item, with
  its status: [ROADMAP.md](ROADMAP.md).

## Status

Pre-1.0. The development between 0.2.0 and this release is not in this
repository's git history: [CHANGELOG.md](CHANGELOG.md) and the advisories
in [SECURITY.md](SECURITY.md) are its record. All documentation, by
reader: [docs/](docs/README.md). What
changed: [CHANGELOG.md](CHANGELOG.md). Contributions:
[CONTRIBUTING.md](CONTRIBUTING.md), and [AGENTS.md](AGENTS.md) for a coding
agent working in this repository. Vulnerabilities: [SECURITY.md](SECURITY.md),
privately.

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
