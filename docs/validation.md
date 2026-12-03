# Validation

What has been run against real systems, on what, and what has not.

The repository's own tests run anywhere: unit and integration tests under
the race detector against a real bash, fuzz targets, and an end-to-end suite
that drives the built binary over real SSH against generated hosts
([CONTRIBUTING.md](../CONTRIBUTING.md#build-and-test),
[e2e/README.md](../e2e/README.md)). They do not include libvirt guests, a
real qemu-guest-agent, GPUs or macOS hosts.

The runs below were made by hand, by the maintainer, on hosts he operates:
Linux hosts, two libvirt hypervisors carrying up to 400 guests, and NVIDIA
data-centre cards. The newest were made with builds of 0.11.4 before its
tag: two integration builds in two rounds of live validation, and the
release candidate in measured audits ([Fleet size](#fleet-size)). Older
runs, made with earlier versions, are kept where nothing newer replaces
them, and say so. No log of these runs is published yet. Until a log is
linked from its section, each section is a statement, not evidence. This
document says what ran, not how fast or at what cost: the comparative
figures (hauntty against plain SSH, with the same model) are in one place,
[results.md](results.md), with their conditions and limits.

| Area | Run against real systems | Section |
|---|---|---|
| Fleet size | 300 guests on one hypervisor, 400 on two, containers inside the guests | [Fleet size](#fleet-size) |
| Sessions, leases, deadlines | two Linux hosts; a hypervisor | [Sessions and leases](#sessions-and-leases) |
| Host census, container state | three hosts, then two; containers in the 300 guests | [Host census](#host-census) |
| Guest-agent transport | qemu-guest-agent 8.2.2 in Ubuntu 24.04 guests, through a daemon of a 0.11.4 build | [Guests](#guests) |
| Staged runs, guest census, fan-out | two hypervisors, 250 guests, then 400 | [Guest census and staged runs](#guest-census-and-staged-runs) |
| Health and GPUs | the hypervisor of the 300 guests, with three NVIDIA cards | [Health and GPUs](#health-and-gpus) |
| Census answers and changes (`ask`, `run`, `fill`, `changed`, `--ask`, `--on`) | 300 guests, read-only and with changes; 400 in the measured audits | [Census answers](#census-answers) |

## Fleet size

The largest fleet hauntty has run against: two libvirt hypervisors with
400 guest VMs under QEMU/KVM, 300 on one and 100 on the other, beside other
domains that were not addressed. Every guest ran Ubuntu 24.04 with
qemu-guest-agent and podman, and no guest held an SSH key or a password for
anyone. 150 of them ran stacks of one to six containers (web servers,
proxies, caches, databases, queues, application workers) from Alpine- and
Debian-based images, rootful and under other users' rootless podman, most
as quadlet units; most of the others ran a few rootful or rootless
containers. On purpose, a few guests were shut off, a few had command
execution disabled in their agent and a few had the agent stopped, so that
every answer had machines to name as unread. The hypervisor of the 300
guests carries three NVIDIA cards ([Health and GPUs](#health-and-gpus)).

What ran at that size:

- **Two rounds of live validation, on the 300-guest hypervisor**, each with
  an integration build of 0.11.4 running as the hypervisor's daemon and as
  the client: 38 checks in the first round and 33 in the second, on the
  guest-agent transport, the census and its answers, changes and their
  proofs, deadlines in a session and in guests. The first round found seven
  defects, the worst a reply that broke a guest's agent channel; the second
  confirmed the seven fixed on the real daemon and found nine more, which
  were fixed before the release. Those fixes ran in the repository's tests,
  not in a third round. What each round covered is in the sections below.
- **Measured audits on the 400 guests**, with the release candidate as the
  client: agents working from the brief and the keys card answered a set of
  read-only questions over both hypervisors, made one change on the guests that needed it with
  `run --change --verify`, and listed what they could not check. One
  hypervisor's daemon was an older version, so the client staged itself
  there for every question. Their figures, against plain SSH: [results.md](results.md).
- **The answer format offline**, on generated fleets of up to 2,500 guests:
  every machine of every line could be recovered from the answer. No live
  fleet of that size was run.

Not run: a fleet larger than 400 guests, more than two hypervisors in one
call, or a production fleet.

## Sessions and leases

Run on two Linux hosts ([ADR-0004](adr/0004-client-leases.md)): a lease
taken, a lease dropped when the forwarder was killed, a re-lease inside the
grace, the reap after the grace, the deferral of a session running a
command, and a daemon that was never leased. On the same hosts: `upgrade` of
a host with no local forward, and a deploy by rename over a running daemon.

Deadlines in a real session, on the 300-guest hypervisor (second round): a
command line past `-t` was stopped as a whole (`sleep 30; echo after` gave
143 and never printed `after`), a child that ignores SIGTERM gave 137 after
the grace, `read` gave 130, and a loop, `&&` and `||` stopped the same way,
also as the host target of `run`. A line that traps SIGINT went on, and the
result said so.

Not run: a client that disappears without closing its connection; any
macOS host. The reaper's decisions are tested with a fake clock
(`internal/daemon/lease_test.go`, `lease_reaper_test.go`), and leases are an
end-to-end case.

## Host census

Run on three hosts ([ADR-0002](adr/0002-footprint-inventory.md)): all three
container tiers in one census (docker through its API socket, rootful podman
through `sudo -n`, rootless podman through its CLI); a guest reached through
a session, whose containers and service ports matched an operator's
declared registry line for line, each port attributed to its unit; and a
hypervisor censused with `--nest`. Later, on two hosts: a single-node
kubeadm cluster through the kubectl tier, its Services, an absent docker,
and the rootless-podman store tier against `podman ps`.

Not run: the `crictl` tier, CRI-O and cri-dockerd nodes, the rootless docker
target. Those are tested against fixtures.

**Container state** (restart count and policy, exit status, addresses;
0.11.4) was first run in throwaway containers on the development machine:
podman 6.2.1 (rootful, and another user's rootless podman) and docker
29.10.1, each over the same set of containers — one restarted by `always`,
one that gave up under `on-failure`, one-shots that exited 0 and 1, one
never started, one on two networks, one on the host network. There the
binary's census (`inventory --self`) read them through the podman API
socket, through `sudo -n podman`, through `su` for the rootless user and
through the docker API socket, and the shell probe's script read them
through both CLIs and `su`; the captured outputs are the fixtures of
`internal/daemon/testdata/ctr-state`.

It then ran on the containers of the 300 guests (second round), against a
reading taken in each guest without hauntty: restart counts of crash-looping
containers, exit codes of exited ones, the count of restarted containers,
addresses and networks matched, and `changed` showed the restart counts
growing between two looks. A container's address answered which container a
proxy's configured upstream was. The same run found that a published-port
binding was reported for containers that had exited; that was fixed before
the release, and the fix ran only in the repository's tests.

Not run: the `docker` and plain `podman` CLI tiers as a non-root user, an
older docker or podman whose inspect template lacks a field, docker inside a
guest, and a Kubernetes node (both `kubectl`'s and `crictl`'s shapes are
written from their documented formats).

## Guests

Run against qemu-guest-agent 8.2.2 in Ubuntu 24.04 guests
([ADR-0003](adr/0003-guest-agent-transport.md)): the agent calls (ping,
exec, file write), the chunk ceiling that sets the 64 KiB rule, shipping
the binary into two guests at once and verifying its digest (through the
fixed temporary name used then), and a census of a hypervisor with its
guests nested, whose containers read through the agent matched a census
taken through a session to the same guest.

Through a daemon of a 0.11.4 integration build, on the 300-guest
hypervisor (both rounds):

- `guest exec` with outputs from a few bytes to 8 MiB, compressed and plain,
  checked against a digest taken in the guest; exit codes 0 to 255, 137 and
  143 kept; stdout and stderr kept apart; a deadline, after which the
  command was left running in the guest, as documented.
- The reply bound ([protocol.md](protocol.md#bounded-replies)). In the first
  round, before the bound existed, a plain 8 MiB output passed libvirt's
  10 MiB agent buffer and libvirt dropped that guest's agent channel until
  the guest was reset. In the second round, with the bound, every output up
  to 8 MiB, compressed and plain, compressible and random, was cut inside the
  guest: the cut was reported, the command's exit code kept, the bytes
  returned were an exact prefix, and the agent kept answering. The bound
  that libvirt's reply string sets was found at the same byte for hauntty's
  libvirt client and for `virsh`.
- Compressed replies against plain ones: the same bytes, exit codes and
  streams in every case, and the limit on what a compressed reply may unpack
  to, refused one byte past it; compression switched off by the daemon's
  flag and by the environment, for the daemon's own commands and for a
  staged census.
- `guest deploy` into a guest (the `mktemp` write), a census by that
  guest-side binary with `--collect`, and its removal; a census by it no
  longer starts a socket-activated runtime service (the first round found
  that it did).
- `guest exec --json` failures as JSON, each with its error code (a
  deadline, the unpack bound, an agent that is down, exec disabled, a
  shut-off or unknown domain).
- A paused guest, named without delay by `ask`, `run` and `guest exec`, and
  guests whose agent is down, named by a bounded probe.

Compressed replies were also run earlier, against the same agent and image
(`dash` as `/bin/sh`, GNU gzip), through a build run in-process on the
hypervisor (`inventory --self --via-agent`) over a fleet of identical
guests; and the wrapper against plain `sh -c` (status, signals, both
streams, background jobs, descriptors) in Debian (`dash`) and Alpine
(`busybox` sh and gzip) containers.

Not run against a real agent: `guest push`, the bounded first digest of a
guest candidate, guest addresses asked of the agent directly, a guest
without gzip, a corrupted reply, a guest whose agent stops answering in the
middle of a call (pausing the guest could not imitate it: libvirt refuses
calls to a paused domain at once), and RHEL-family or Alpine guests. Those
are tested against the stand-in agent.

No test in this repository runs against a real qemu-guest-agent. The code
reaches libvirt, and every guest through it, only through an interface, and
the tests put behind it a stand-in hypervisor and agent that speak the
agent's JSON commands and enforce the real agent's limits: a file write
above the measured ceiling wedges the stand-in for good, a reply past
libvirt's 10 MiB agent buffer breaks the domain's channel, replies past
libvirt's 4 MiB string are refused, and a call without a deadline of
hauntty's own fails the test. The
guest handlers, the `mktemp` write of `guest deploy` and `guest push` and
the nested census run against it. The trust rule, the `mktemp` write and the
census script are also run by a real `/bin/sh` (bash and dash) standing in
for the guest, and the parsers are tested against synthesized replies and,
for the addresses, a reply of qemu-guest-agent 8.2 kept as a fixture. The
stand-in shows that hauntty's side of the conversation is well formed and
stays inside those limits; it is not the agent.

## Guest census and staged runs

Run on the two hypervisors, first with 250 guests of one image and later
with the 400 of [Fleet size](#fleet-size)
([ADR-0005](adr/0005-staged-binaries.md),
[ADR-0006](adr/0006-scoped-guest-census.md),
[ADR-0007](adr/0007-census-without-a-guest-binary.md),
[ADR-0009](adr/0009-census-data-contract.md)):

- staged `inventory` and `kernel` through older daemons, in repeated runs
  with the staged file deleted between them; in the measured audits, every
  question to the hypervisor whose daemon was older;
- a narrowed question staged through the client's own build beside a daemon
  of the same build, collecting only the parts it needs (`collected=`), and
  a later question about another part collected again rather than answered
  from a census that lacked it;
- `--guests` sweeps, and `inventory --guests` with `--vm-match` and
  `--deploy`;
- a sweep of one `guest exec` per guest at several bounds of guests in
  flight, which set the `auto` default of `--guest-parallel`; and
  `--guest-parallel` on `run`, `ask` and `changed` at several values, by
  flag and by environment, refused without guest targets and out of range;
- the script tier and the binary tier each over the whole fleet, and the
  agent-only tier for guests whose agent refuses `guest-exec`;
- the guest-binary trust rule;
- the census compared with a reading taken without hauntty (`virsh` and the
  guest agent) on listeners and their users, failed units, package versions,
  kernel errors, containers (rootless included), the guests that cannot be
  read, and `cur_mib`;
- container OS and packages for Debian and Alpine images inside guests,
  including containers run as quadlet units, and for rootful containers on
  the hypervisors by a census running as a non-root user;
- the default by-fact view of a census with `--kernel`, `--pkg` and `--unit`
  over the 250-guest fleet, within its 20 KB target.

Not run: the pressure guard under load (no run was throttled); the
connection pool against a libvirtd with non-default limits; the `rpm`, apk
and `pacman` queries; OS, init and package-manager detection, and the
script, on any guest image, `/bin/sh` or awk other than Ubuntu 24.04's;
guests with docker, with an rpm or apk package database, or that are
Kubernetes nodes; the `os.Root` fallback on a kernel older than 5.6; a
staged run on a macOS host; the 20 KB target for a census with `--health`
or a fleet of mixed images. The staged run's refusals (a symlink at the
staged path, a changed digest, a stale cross binary) are tested only in the
repository.

## Health and GPUs

Run with an earlier version on one hypervisor with NVIDIA data-centre
cards, read through NVML
([ADR-0008](adr/0008-health-and-host-first-gpu-census.md)): an idle card, a
power cap, throttling under load with `procs=` naming the container, MIG
instances, a card passed whole through to a running guest with QEMU and
reported with that placement, and `reserved_for=`. Health lines were taken
from that host and from guests over the agent.

Not run: the `nvidia-smi` source (the census query, its fallback field
list, `nvidia-smi -L` for MIG instances); vGPU (mediated devices, and SR-IOV
virtual functions); a MIG instance given to a guest; a card read from
inside the guest that holds it; a card of another vendor, or under
nouveau; libvirt's domain XML over the read-only socket; the health values
of guests against an independent reading, and steal in a guest under
busybox ash. These are built against fixtures and a fake driver.

Of a card in MIG mode, the 0.11.4 census was run on real hardware beside the
driver's own tools: NVML, one card split into three instances of two
profiles, three compute processes, read with `inventory --self --health`
and no daemon. Utilization was absent with `util_note` where `nvidia-smi`
printed `[N/A]`, and a number on the cards not in MIG mode. The instances'
GPU-instance ids, compute-instance ids and UUIDs matched `nvidia-smi` and
`nvidia-smi -L`. Each process's pid, memory and instance ids matched the
driver's process table, which is what confirms the layout of the process
record (`nvmlProcessInfo_v2_t`) against a driver and not only against
`nvml.h`. Instance memory read 1 MiB under `nvidia-smi`'s figure on every
instance (rounding).

That hypervisor is the one that carried the 300 guests, with three NVIDIA
cards. During the measured audits one card was in MIG mode with three
instances (one `2g.48gb`, two `1g.24gb`), two held by containers on the
hypervisor and one idle, and the agents asked through hauntty which card was
sliced, each instance's profile, memory and holders, and which instance was
idle (`ask` with `gpu` and `gpu-mig`, and `run` of the driver's tools). The
passthrough case above was not run again with 0.11.4.

Not run on hardware in MIG mode: the text view of `health` with its MIG
lines, which needs a daemon of this build; the `nvidia-smi` source; a
process list refused for lack of permission.

## Census answers

Run read-only, first on a test fleet of 31 guests with a build before the
last review fixes of that version
([ADR-0010](adr/0010-answers-not-raw-material.md)): the census, five
`--ask` questions, the class table, the agreements verdict, a fan-out with
`--on`, and the diff matched an independent reading in every count and
machine list. That run found defects that were fixed before release.

On the 300-guest hypervisor, with integration builds of 0.11.4 (both
rounds):

- `ask` answers (`ask v2`) against `--json`: for nine kinds of question,
  every machine of every line expanded back to exactly the machines in the
  JSON; the `[u1]` line named the unread machines with the same reasons;
  `--all` agreed with `--json`. Questions about `vm` lines entered no guest.
- A call with one bad question answered the others and reported the bad one
  in place; the keys card; `--max-age 0`; reuse of a saved census within
  its age; the output budget at sizes below the default.
- Question-scoped collection, `origin=` and the two forms of the ports
  section, first by a client of this version staged beside older daemons on
  both hypervisors, then through the 0.11.4 build on the 300 guests:
  questions about `vm` lines (no guest entered, every domain read), ports,
  units and containers (each collecting only its parts), a later question
  about another part (collected again, not answered from the saved
  collection), `changed` against the first look, and `origin=` (`socket`
  for a socket-activated sshd, `user-unit` for rootless published ports,
  `unit` for a quadlet's conmon). Listeners held by `conmon` and
  `rootlessport` were answered as a script of `ss` in each guest answered
  them. The ports section was taken in both forms on every guest that could
  be read, the `/proc` one forced from the hypervisor side with `ss` still
  in the guests: both gave the same listeners on every guest. The section
  also ran in a local container (Debian 12, iproute2 6.1, `ss` on PATH and
  not), whose replies are the fixtures of `TestProbePortsBothFormsAgree`.
- Changes as targets: `run` on a handle with `--change` and `--verify`, the
  change's proof, the `{{c1}}` forms of `changed` (`.unchanged`, `.failed`,
  `.u`) and a refused form; a removal verified by a bare `--verify`; and the
  brief's whole flow with nothing but the brief and the keys card: one audit
  `ask`, a change by handle with `--verify`, `fill` with handles, a proof and
  an inline question, and a verified removal.
- Sessions opened by the call and found again by the next one, `--once`,
  `gc --idle 0`, a host name that a daemon reports refused as a ref, and the
  unread rows of guests that are shut off, have no agent or have guest-exec
  disabled.
- The teaching notes after a change without `--verify`, a change typed on
  machines an answer names, a per-item loop in guests, and a second `ask`
  that collects again; none in the script profile. The second round found
  two false triggers of the last note, fixed before the release in the
  repository only.
- `run --read-only` on several guests past their deadline: each named,
  "left running in the guest". The second round found their error code and
  their count in the text wrong; the fix ran only in the repository.

On the 400 guests of the measured audits, with the release candidate:
`ask` over both hypervisors, `run --read-only` on handles and on typed
machines, a change sent by handle with `--change` and `--verify` to guests
over their agent, `changed` over the whole fleet, and `fill <targets>
TEMPLATE` collecting.

Not run against a live fleet; tested through scripted daemons and the test
seams (`frontGuestsFn`, `frontCensusFn`, `guestRunFn`), and, where marked,
by the end-to-end suite on its generated hosts:

- a target typed as an address or an alias (`exec --on` still matches by
  name, exactly or by first label);
- `docker-proxy`'s listeners (no guest of the fleet runs docker), and
  `origin=session` (a listener started from a login session cannot be made
  through the guest agent: it lands in the agent's own unit);
- the trimming of a guest census taken in full, and `collected=` when one
  host of a call cannot be staged through;
- the idle sweep against a daemon's `last_active` with an idle time above
  zero, and `@name`;
- the failed rows of a change on guests over the agent;
- the queue wait against a real busy session;
- `--on-ask` end to end (census, query, guest list, sweep), and `kernel` and
  `wait --until` with `--on`;
- busybox's `ss`, an iproute2 that lacks `-H` or prints `-e` differently,
  and a guest without `ss`.
