# A tour of hauntty

What each part does, with the commands and the output as this build prints
them. The [README](../README.md) is the two-minute version; the rules an agent
follows are in `hauntty guide`, and the procedures in the
[agent guide](agent-guide.md).

- [Questions about a fleet](#questions-about-a-fleet)
- [Changing machines: a stated change](#changing-machines-a-stated-change)
- [Guests that have no SSH](#guests-that-have-no-ssh)
- [GPUs across a fleet](#gpus-across-a-fleet)
- [Server hardware from the BMC](#server-hardware-from-the-bmc)
- [Knowing what a host runs](#knowing-what-a-host-runs)
- [Underneath: sessions that keep their state](#underneath-sessions-that-keep-their-state)
- [How it compares](#how-it-compares)
- [Scale](#scale)
- [How it is tested](#how-it-is-tested)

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
[validation.md](validation.md#census-answers).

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
  health, GPUs and BMC reports. It covers presence, absence, counts per
  machine, version comparison and grouping by a value.

The grammar and every line format are part of the
[census contract](census-contract.md); the reasoning is in
[ADR-0010](adr/0010-answers-not-raw-material.md).

## Changing machines: a stated change

Experimental. `hauntty ensure` takes the state wanted, not a command to run
everywhere. It plans, rehearses on one machine, rolls out in waves and keeps
what an undo needs:

```bash
hauntty ensure 'node02/*' 'sysctl vm.swappiness=10'     # a plan: the check on every machine, nothing changed
hauntty ensure '{{a3}}' 'sysctl vm.swappiness=10' --rehearse   # on one machine: change, again, undo, as found
hauntty ensure '{{a3}}' 'sysctl vm.swappiness=10' --yes        # every cohort's canary alone, then waves
hauntty undo '{{c2}}' --yes                             # take it back, by the proof or by the change's id
```

- **A roll-out needs a rehearsal.** A cohort (machines of one OS; hosts
  apart from guests) that no rehearsal of the same change covered is refused.
- **The next wave starts only on proof.** A machine that failed, was not
  read or was not verified stops the roll-out. `--max-fail` tolerates some
  after the canaries, never a canary or an "unknown" machine.
- **What an undo needs is on disk before a machine is touched**, on the
  operator's machine. It survives a client that dies mid-wave, and any
  session of the account can undo from it.
- **"Undone" is a comparison.** A machine is reported undone only after it
  was read again and is as it was found: each file's bytes, owner, group and
  mode, and the captured state. A machine someone edited since the change is
  left alone and named. Where the state the change left was not recorded, an
  edit of it cannot be detected; the undo's plan and result name those
  machines.
- **What could not be put back is not changed.** A symlink, a file whose
  owner the account could not keep, or a file in a guest that disables
  guest-exec is "cannot apply" in the plan, with the reason.
- **A guest command that outlives its deadline is "unknown"**, not failed:
  hauntty cannot stop a command inside a guest, so it starts no undo under
  it and no further wave.

Five recipes ship (`sched`, `ssh-key`, `sysctl`, `unit`, `line`); a change of
one's own is a spec file or `--check`, `--apply` and `--undo`. The
procedure, a worked example and every outcome are in the
[agent guide](agent-guide.md#a-stated-change-ensure); what ran on real
machines is in [validation.md](validation.md#stated-changes-ensure-undo).

## Guests that have no SSH

From a session on a hypervisor, hauntty reaches a libvirt guest through its
qemu-guest-agent: no guest credentials, no guest network.

```bash
hauntty guest ls   -s node02                            # domains, and what each agent allows
hauntty guest exec -s node02 --vm app01 --json "cmd"    # one request, as root in the guest
hauntty inventory  -s node02 --guests --vm-match 'qa-*' # a census inside guests, read-only
```

This is a bounded request and response, not a session, and it runs as root.
Read [the guest-agent transport](security-model.md#the-guest-agent-transport)
before using it; the design and its limits are in
[ADR-0003](adr/0003-guest-agent-transport.md).

A guest's reply comes back whole when its command ends, bounded inside the
guest at 3 MiB − 64 KiB of output (stdout and stderr together, as
`guest exec --help` states); past it the output is cut and the result says
so. Nothing streams out of a guest yet.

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
[GPUCard](census.md#gpucard); design:
[ADR-0008](adr/0008-health-and-host-first-gpu-census.md).

## Server hardware from the BMC

Experimental: validated against one server's BMC. `hauntty bmc <address>`
reads a server's hardware and firmware from its baseboard management
controller over Redfish, and `hauntty ask` answers from the saved report:

```bash
hauntty bmc 192.0.2.16 --stdin-file bmc.account --pin sha256:<hex>
hauntty ask node03 'hw memory state=Absent' 'fw BIOS version<2.05' 'bmc by cred_bootstrap'
```

Only GET is sent, no Redfish session is created, and the account comes from
stdin and is never recorded. A report is joined to its host by hardware (a
NIC's MAC or the SMBIOS UUID), never by name; a machine with no report is
`unread (bmc)`, never "none". The procedure is in the
[agent guide](agent-guide.md#server-hardware-from-the-bmc-bmc).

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
documented contract ([census-contract.md](census-contract.md)).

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
knows what it wants to run. `ensure` states one change and proves it per
machine; it keeps no inventory of record and converges nothing by itself.
Identity, approval and recording for people are what an access plane such as
Teleport is for; scripting SSH from a program is what a library such as
Paramiko or Fabric is for, and it leaves the session model to the program.

## Scale

Battle-tested managing 300 VMs on one host with three GPUs, in full
passthrough and through MIG slices: builds of the 0.11.4 release drove 300
guest VMs under QEMU/KVM on one hypervisor, with containers inside the
guests, while one of its three NVIDIA cards was split into three MIG
instances held by containers on the host; a card passed whole to a VM by
QEMU was validated separately, with an earlier version. No MIG slice inside
a VM was tested. The 400-VM audit ran across two hypervisors, 300 and 100
guests. The answer format was checked offline, on generated fleets of up to
2,500 guests. No single host with more guests has run
([validation](validation.md#fleet-size)).

Each hypervisor's daemon reads its own guests, one per host core, and backs
off when the host's CPU or memory pressure rises; hosts are read in
parallel. A guest that is slow but still answering holds its slot until its
bound, so the design is not yet non-blocking end to end
([ROADMAP.md](../ROADMAP.md#scale)).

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
  is in [validation.md](validation.md).
- A test binary cannot list or signal a process its run did not start, or
  remove or rename a file outside its run's private directory
  ([internal/osguard](../internal/osguard/doc.go)). Other file writes are not
  confined.
- An end-to-end suite ([e2e/](../e2e/)) drives the built binary over real SSH
  against a generated estate of containers with a known answer key.
- The workflows in `.github/workflows/` run all of this on every change and
  nightly.
- Before the 0.11.4 release, two rounds of live validation on a hypervisor
  with 300 guests found 7 and then 9 defects, each fixed with a test. One of
  them: a census by the guest-side binary started `podman.service` through
  its socket and then reported it running. The census now never connects to
  a socket that only systemd holds, and the fix was checked again on the
  same hardware ([validation.md](validation.md)).
- Release binaries are built only by the release workflow, from a tag, after
  the tagged commit's tests pass there.
