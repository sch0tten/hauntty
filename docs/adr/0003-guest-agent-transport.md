# ADR-0003: Guest-agent transport for guests without SSH

| | |
|---|---|
| Status | Implemented |
| Decided | 2026-08-07 |
| Amended | By [ADR-0005](0005-staged-binaries.md): a hauntty found in a guest runs only under the guest-binary trust rule, and when it predates a census collector the hypervisor runs that collector in the guest over the agent, read-only (§3, §4). |
| | By [ADR-0006](0006-scoped-guest-census.md): a census writes into guests when `--deploy` is given (§3); the fan-out across guests is bounded by `--guest-parallel` over several libvirt connections (§5). |
| | By [ADR-0007](0007-census-without-a-guest-binary.md): a guest with no hauntty is censused by a read-only shell script over the agent (§3, §4). |
| | 2026-12-01: guest addresses are asked of the agent under the census deadline (§5). |
| | 2026-12-02: a command's deadline ends the daemon's wait for `guest-exec-status`, not the guest process: nothing is sent to stop it, it keeps running as root, and the caller is told so ([security model](../security-model.md#the-guest-agent-transport)). |
| | v0.11.4: where the guest has gzip, the output of `guest exec` and of a census tier is compressed in the guest and unpacked by the daemon; the ceiling of §1 counts compressed bytes, and what a reply unpacks to is bounded by `MaxGuestExecUnpacked` (§1; [protocol.md, compressed replies](../protocol.md#compressed-replies)). |
| | v0.11.4: a third safety rule (§5): the output of every command whose output is the answer is bounded inside the guest, before the agent captures it, at `MaxGuestReply` (3 MiB − 64 KiB, stdout and stderr together), because a reply past libvirt's 10 MiB agent buffer makes libvirt drop the domain's agent channel until it reconnects. Output past the bound is cut and said to be cut, with the command's own exit code; the ceiling of §1 is that bound ([protocol.md, bounded replies](../protocol.md#bounded-replies)). |
| Verified | [validation.md](../validation.md#guests): what ran against a real agent, what has not, and the stand-in agent the tests use instead. |

Extends [ADR-0002](0002-footprint-inventory.md): it amends that record's
"call the CLI, do not link" rule for libvirt, and its rule that only the
client reaches into guests.

## Context

`hauntty inventory --nest` sees inside a guest only when the caller holds an
SSH session to it. A guest without sshd, without a route from the client or
without credentials stays invisible. The first census of a real hypervisor
reported one such guest only as having no live session: a stated gap, but a
gap.

A running guest with `qemu-guest-agent` installed exposes `guest-exec` and
`guest-file-*` calls over a virtio-serial channel. The hypervisor can drive
them through libvirt with no guest credentials, no sshd and no guest
networking. The channel is a device, not a network.

hauntty's daemon already runs on the hypervisor. It needs no new
connectivity and no new credential, only the libvirt socket that the
account it runs as can already open.

The design started from a prototype that drove the guest agent through
libvirt. Where the measurements below contradicted the prototype's
assumptions, the design follows the measurements.

## Decision

### 1. The guest agent is a reach, not a session

`guest-exec` is request and response: no input stream, no terminal, an
output ceiling of about 1 MiB, and no process to attach to. It cannot carry
a hauntty session. Sessions remain SSH-only.

*Amended in v0.11.4 (bound):* the ceiling is `MaxGuestReply`, enforced in
the guest (§5, rule 3), not a size libvirt happens to refuse.

*Amended in v0.11.4:* the ceiling counts the bytes on the wire. Where the
guest has gzip, a command whose output is the answer is wrapped so that its
stdout and stderr are compressed in the guest, and the daemon unpacks them
up to `MaxGuestExecUnpacked` (both streams together); a reply that would
unpack past it is refused. The exit status and the bytes are the
command's. File transfer is not compressed.

The transport carries three bounded operations: one command, a file in or
out, and the census. They have their own verb group, `hauntty guest …`, so
that a command line shows which contract applies. `-s` still names a
session, here the session on the hypervisor.

Rejected: `-s host/domain`. It would make a stateless, bounded, root-in-guest
command look like a session command, which has a persistent working
directory and environment, a sequence history, background pids and unbounded
output. None of those exist here. It would also take the `host/container`
form that container addressing may use
([ADR-0001](0001-the-operational-loop.md) §1).

Rejected for now: streaming over `AF_VSOCK`. It is the right mechanism for
`logs --follow` and live statistics, but it needs a `<vsock>` device on the
domain. Adding one is provisioning, which is a decision for whoever owns
the infrastructure.

### 2. The libvirt wire protocol in Go, tiered, before `virsh`

ADR-0002 called the CLI and did not link libvirt. That objection was to
linking `libvirt-dev` through cgo: a C toolchain, a second build flavour and
a package required on every host. `github.com/digitalocean/go-libvirt`
implements the libvirt wire protocol in Go, with no cgo, no `libvirt-dev`
and no `virsh` binary. The objection does not apply to it, so ADR-0002 is
amended, not contradicted.

The cost was measured twice, because the first measurement misled. A
minimal Go program with the calls hauntty needs is 3.64 MiB against
1.21 MiB without them, which suggests +2.4 MiB. In hauntty the cost is
+452 KiB stripped (7.66 MiB to 8.12 MiB): hauntty already linked most of
what go-libvirt pulls in (`encoding/json`, `net`, reflection).

The CLI has no usable equivalent for the file calls. Shipping 7.3 MiB
through `virsh qemu-agent-command` would take about 117 process starts, each
with 87 KB of base64 on its command line and a shell-quoting surface.

Guest discovery is tiered like every other collector, and the tier that
answered is recorded in `sources`:

| Tier | Mechanism | Source | Gives |
|---|---|---|---|
| 1 | go-libvirt over the read-write socket (`libvirt-sock`, `virtqemud-sock`) | `libvirt` | domains, UUID, vcpus, memory, addresses, and the guest-agent calls |
| 2 | go-libvirt over the read-only socket (`libvirt-sock-ro`, `virtqemud-sock-ro`) | `libvirt-ro` | domains only; agent calls are unavailable and the census says so |
| 3 | `virsh` | `cli` | as in ADR-0002 |
| 4 | `sudo -n virsh` | `sudo-cli` | as in ADR-0002 |

Tier 2 matters because on both hypervisors measured the read-only socket
had mode `0666`. A daemon whose account is not in the `libvirt` group can
still list domains there, and has to say that it cannot reach their agents.

### 3. A census never writes; deployment is a separate verb

ADR-0002's probe invariant says that a census must not change what it
measures. Shipping a 7 MiB binary into every guest as a side effect of
`inventory` would break it, however fast the transfer is. Therefore:

- **`hauntty guest deploy -s <host> [--vm <dom> | --all]`** is the only
  operation that writes into a guest. It is idempotent: a matching sha256
  moves no bytes. With neither `--vm` nor `--all` it refuses and lists the
  candidates. It refuses a guest of another CPU architecture, and reports
  each guest with the digest it placed.
- **`hauntty inventory --nest --via-agent`** uses the agent read-only. It
  runs a hauntty that is already in the guest. Where there is none, the
  guest's entry says so in `nest_note` and names `guest deploy`.
- The default destination is **`/tmp/hauntty-agent`**, not
  `/usr/local/bin`: placing a binary in a system path is an install, and an
  install is the infrastructure owner's decision. `--dest` overrides it. It
  is not `/tmp/hauntty` either, the path `connect` copies to: a deploy runs
  as root, and a root-owned file in a sticky `/tmp` could not be replaced by
  the session user afterwards.

Amended:

- By [ADR-0005](0005-staged-binaries.md). A hauntty found in a
  guest runs as root, and `/tmp` is writable by every guest user. It now
  runs only if its sha256 is one the asking side vouches for, or if it is
  root-owned and nobody else can replace it; in both cases from a private
  copy (`internal/daemon/guest_trust.go`). Earlier builds ran the first
  executable found
  ([HSA-2026-001](../security-model.md#hsa-2026-001-guest-binaries-run-as-root-without-a-trust-check)).
- By [ADR-0006](0006-scoped-guest-census.md). "A census never
  writes" becomes "a census never writes unless `--deploy` is given":
  `inventory --guests --deploy` places the build in the guests in scope
  before it reads them. Without that flag the rule stands.
- By [ADR-0007](0007-census-without-a-guest-binary.md). A guest
  with no hauntty is no longer a gap: by default it is censused by one
  read-only shell script run over `guest-exec`, which writes nothing in the
  guest.

### 4. One collector, not two

A census of a guest could be taken by a small POSIX shell probe that prints
typed lines, as the prototype did. hauntty declined that at first, because
it can ship itself and run its own collectors.

The same Go code that censuses the host runs inside the guest and returns
the same `InventoryInfo`: docker and podman read through their API sockets
(with labels), ports attributed to systemd units through
`/proc/<pid>/cgroup`, CRI detection, and the guest's own guests. It recurses
without a new mechanism: a guest that is itself a hypervisor nests its
guests the same way, to the depth `--depth` allows.

Against a shell probe this means no shell quoting, no second parser, no
second set of source and status values that can disagree with the first, no
per-distribution `awk` and `su` differences, and more detail: labels and
unit attribution are not available to a `ps` one-liner.

The enabling change is **`hauntty inventory --self --json`**: one process
that runs the collectors and prints JSON, with no daemon, no socket and no
terminal. It is what `guest-exec` runs, and it is useful by itself under
cron, a systemd timer or in a container.

Amended:

- By [ADR-0005](0005-staged-binaries.md). When the guest's
  hauntty predates the unit and Kubernetes collectors, the census on the
  hypervisor runs those collectors in the guest over the agent, read-only.
- By [ADR-0007](0007-census-without-a-guest-binary.md). The
  premise changed: hauntty cannot assume that it owns the guest image. A
  shell probe now exists as the tier used when the guest holds no trusted
  hauntty (`internal/daemon/guest_probe.go`). It is parsed on the hypervisor
  into the same `InventoryInfo`, with every source marked `shell`. The cost
  this section named, a second parser, was accepted there.

### 5. Three invariants that protect the guest agent

Breaking any of them can leave a guest out of reach until someone acts on
the guest or the hypervisor. (Rule 3 was added in v0.11.4.)

1. **`guest-file-write` goes in chunks of 64 KiB**
   (`protocol.GuestFileChunk`), half the measured 128 KiB ceiling. No flag
   raises it. The failure is not a slow transfer or an error: it is an agent
   that stops answering until someone logs into the guest, which is the
   access this transport exists to avoid needing.
2. **No call uses libvirt's blocking agent timeout**
   (`VIR_DOMAIN_AGENT_RESPONSE_TIMEOUT_BLOCK`, -2). Every agent call carries
   a deadline: 15 s for a verb (`agentTimeoutS`), 5 s during a census
   (`censusAgentTimeoutS`, both in `internal/daemon/guest.go`). With the
   blocking timeout, an unresponsive agent hangs the caller. With a
   deadline, the call fails, hauntty reports that the agent is not
   answering, and a census continues with a stated blind spot. The
   prototype used the blocking timeout; hauntty does not.
3. **No reply reaches the agent unbounded** (`protocol.MaxGuestReply`,
   3 MiB − 64 KiB). libvirtd reads an agent's reply into a buffer of
   10 MiB; a reply that does not fit puts that domain's agent connection
   into an error state, and every later agent call to it is refused until
   the channel reconnects (a guest reboot, an agent restart inside the
   guest, or a libvirtd restart). Every command whose output is the answer
   (`guest exec`, a census tier, the collectors run over the agent) runs in
   a wrapper that cuts each stream inside the guest, before the agent
   captures it, and says how much it cut (`daemon/guest_reply.go`). The
   bound also keeps the reply under libvirt's 4 MiB RPC string, so a
   bounded reply is never refused either. A guest without the tools the
   wrapper needs is not sent the command. Commands of the daemon's own that
   print a few lines by construction are not wrapped.

Amended (the last line of the status block): one call had escaped rule 2. When a DHCP lease gave no
address, a guest's addresses were read with `virDomainInterfaceAddresses`
and the agent as source, which takes no timeout. Earlier builds made that
call. The daemon now sends `guest-network-get-interfaces` itself, under
the census deadline, and keeps only values that parse as IPv4 addresses.

Kept from the prototype: the adaptive poll of `guest-exec-status` (25 ms,
backing off to 150 ms) and concurrent probing of several domains on one
libvirt connection (go-libvirt is safe for concurrent use: atomic serials,
a response channel per request, a mutex on socket writes). Results are
written into a pre-sized slice by index, so the output order does not
depend on scheduling.

Amended by [ADR-0006](0006-scoped-guest-census.md): the number of
guests in flight is bounded by `--guest-parallel`, and one libvirt
connection carries at most 5 of them; more connections are opened as needed
(`internal/daemon/guest_scope.go`).

### 6. Fields that say what a census could not see

Four were adopted from the prototype, one declined:

- **`visibility {complete, blind_spots[]}`**: a derived list, in plain
  words, of everything the census could not see, nested guests included.
  One boolean to check before concluding that nothing runs somewhere.
  Adopted.
- **`access {root, sudo}`**: the privilege the census ran with is the limit
  of what it could see. Adopted.
- **`machine_id` and a guest's `uuid`**: identity that does not depend on
  names, which collide across a fleet. Adopted.
- **`inventory --no-sudo`**: what this account can see with no escalation
  is a question an auditor asks. Adopted.
- **`status: partial`**: declined. The prototype needed it because one row
  covered both podman scopes. hauntty reports `podman-system` and
  `podman-user` as separate areas with separate statuses, which says the
  same thing more precisely.

### 7. `hauntty logs`: accepted for containers only

[ADR-0001](0001-the-operational-loop.md) §2 deferred `logs` until a file
backend has tail and offset semantics. The container backend needs none:
`docker logs --tail N` and `podman logs --tail N` are bounded by
construction. It ships as `hauntty logs <ref> -s <host> [--vm <dom>]
[--tail N]`, over a session or over the guest agent, with no `--follow` and
no `--since`; those stay deferred. An ambiguous ref is refused with every
match listed.

### 8. Trust boundary

A write into guests is not a different kind of operation from what the
daemon's account could already do, but the boundary has to be visible:

> A daemon that can open the libvirt read-write socket can execute as root
> in every guest that runs a qemu-guest-agent, with no guest credential, and
> without a trace in the guest's sshd, PAM or `auth.log`. The guest's
> `auditd` still records the `execve`.

This is not new privilege. An operator who holds that session on the
hypervisor could run `virsh qemu-agent-command` by hand. hauntty makes it
one command, which is why it is stated in the
[security model](../security-model.md#the-guest-agent-transport) and in the
guide embedded in the binary. `guest deploy` also writes into guests. At
first neither was reachable
from a plain `exec` or `inventory`; §3 records how that changed for
`inventory`.

What an agent allows is read, never assumed. Debian and Ubuntu images
enable `guest-exec`. RHEL-family images disable `guest-exec` and
`guest-file-*` by default in `/etc/sysconfig/qemu-ga`. `guest ls` reads
`guest-info.supported_commands[].enabled` and shows which calls the agent
will honour.

### 9. Governance is unchanged

This is transport, not provisioning. It creates no guest, no network and no
service. Adding a `<vsock>` device, installing `qemu-guest-agent` into an
image, and granting membership of the `libvirt` group remain decisions for
whoever owns the infrastructure.

## Surface

As first shipped:

```
hauntty guest ls     -s <host> [--json]                     # domains, agent state, allowed calls, hauntty found inside
hauntty guest exec   -s <host> --vm <dom> [--json] "cmd"    # one command, root in the guest, bounded output
hauntty guest deploy -s <host> [--vm <dom>|--all] [--dest]  # the write: idempotent, guarded by sha256
hauntty guest push   -s <host> --vm <dom> ./f /path         # file in (64 KiB chunks, sha256 verified)
hauntty guest pull   -s <host> --vm <dom> /path ./f         # file out
hauntty inventory    -s <host> --nest --via-agent [--depth N]  # census inside guests, no session needed
hauntty inventory    --self --json                          # one process, no daemon (what guest-exec runs)
hauntty logs <ref>   -s <host> [--vm <dom>] [--tail N]      # bounded container logs over either transport
```

## Consequences

- A guest with no session, no sshd or no route can be listed, read and
  operated. The census of a hypervisor no longer has that gap.
- hauntty gains one direct dependency, go-libvirt, and 452 KiB.
- `virsh` is no longer needed for guest discovery on a host whose libvirt
  socket is readable.
- The daemon's account on a hypervisor now reaches root in its guests in
  one command (§8).
- Out of scope, as before: streaming from a guest (it needs vsock), terminal
  sessions in containers, `logs --follow` and `--since`.

## Measurements

Measured on 2026-08-07 against running guests: qemu-ga 8.2.2 in Ubuntu
24.04 ([validation.md](../validation.md#guests)).

| Operation | Result |
|---|---|
| `guest-ping`, `guest-exec` (`true`, status poll included), `guest-file-write` in 64 KiB chunks | each worked |
| Ship the 7.3 MiB hauntty binary and verify its sha256 | digest matched |
| `hauntty version` in the guest over `guest-exec` | answered |
| Largest `guest-file-write` chunk | 128 KiB raw (170 KiB of base64) accepted; 256 KiB left the agent unresponsive |
| Largest captured `guest-exec` output | 1 MiB accepted; 4 MiB failed with `Unable to encode message payload` (amended in v0.11.4: see below) |
| Size of go-libvirt in the stripped binary | +452 KiB (7.66 MiB to 8.12 MiB); measured once, not re-measured since |

Two results changed the design:

1. **Shipping the binary is cheap.** The prototype assumed that
   virtio-serial is slow, and concluded that an agent must be installed
   once and never shipped again. Measured, shipping the whole binary took a
   small fraction of the time the prototype assumed. Shipping hauntty into
   a guest is therefore an ordinary operation, not a special mode.
2. **An oversized `guest-file-write` disables the guest agent.** A 256 KiB
   chunk (341 KiB of base64 JSON) left `qemu-ga` unresponsive: every later
   call to that domain timed out, from `virsh` as well. A neighbouring
   domain stayed healthy, so the failure is per agent, not per host.
   Recovery needed `systemctl restart qemu-guest-agent` inside the guest.
   This was observed once, on this agent version, and not tested on others.
   §5 is the response.

*Amended in v0.11.4:* the output row bracketed libvirt's 4 MiB RPC string,
which carries the output as base64, so the limit it found is about 3 MiB of
output and not 1 MiB. It did not reach the larger limit: libvirt's 10 MiB
buffer for one agent reply, past which libvirt drops the domain's agent
channel. A reply that large was later produced in the field, and §5 rule 3
is the response; the numbers it rests on are libvirt's own constants
(`VIR_NET_MESSAGE_STRING_MAX`, `QEMU_AGENT_MAX_RESPONSE_LEN`).

## Open

- Streaming out of a guest: [ROADMAP.md](../../ROADMAP.md), Guests.
- The three paths named under Verified that have not run against a real
  guest agent: [ROADMAP.md](../../ROADMAP.md), Guests.
- `logs --follow` and `--since`: [ROADMAP.md](../../ROADMAP.md), Logs.
