# ADR-0002: Host census with a recorded source for every probe

| | |
|---|---|
| Status | Implemented |
| Decided | 2026-08-06 |
| Amended | 2026-08-07: probe invariants and CRI detection added. |
| | By [ADR-0003](0003-guest-agent-transport.md): guests are read through the libvirt wire protocol before `virsh`; the hypervisor's daemon may census a guest over its guest agent; the result gains `visibility`, `access`, `machine_id`, a guest `uuid` and `--no-sudo`. |
| | By [ADR-0005](0005-staged-binaries.md): the census may be taken by the client's build staged on the host; the CRI section is superseded by the `containers/k8s` collector; systemd units join the census. |
| | 2026-12-01: docker with no socket and no daemon is `absent` by artifact; rootless docker is its own target; rootless podman that cannot create a user namespace is read from its store; Kubernetes Services join the census. |
| | By [ADR-0006](0006-scoped-guest-census.md): the census gains machine facts and facets that are collected only when asked for, and the source status `unsupported`. |
| | By [ADR-0007](0007-census-without-a-guest-binary.md): source areas `containers/os` and `packages/containers`, and the source name `shell` for what a script in a guest read. |
| | v0.11.4: a runtime's socket is used only when the service behind it already runs. A socket that only systemd holds is socket activation, and a connection to it (the API tier's, the docker CLI's, crictl's) would start the service; such a target is `absent` with the reason, or falls to the next tier (rule 2 below, "the socket tier"). |
| | By [ADR-0008](0008-health-and-host-first-gpu-census.md): source areas `health` and `gpus`, and the source name `sysfs`. |
| | By [ADR-0009](0009-census-data-contract.md): the line formats of the census are described by a document generated from the code, [census-contract.md](../census-contract.md). |
| | 2026-12-02: each listed container's restart count and policy, exit status and addresses are read with the list, by one `container inspect` per runtime scope over every id (one request per id on the API tier), never a process per container; what could not be inspected is the source area `containers/state`, a facet that leaves the containers listed. |
| Verified | [validation.md](../validation.md#host-census) |

Refines [ADR-0001](0001-the-operational-loop.md) §1 with the three changes
recorded there. The census of other users' rootless podman and of macOS
hosts was added without a decision record; both follow the rules below.

## Context

ADR-0001 asked for one command that reports what a host runs. An inventory
can be wrong in three ways that look like a correct answer: it reports
nothing where it was not allowed to look, it reports what was true when it
was cached, and it reports a list without saying when it was taken. This
record fixes one rule against each.

## Decision

One operation, `hauntty inventory -s <ref> [--json] [--nest]`, takes a live
census of a host: libvirt guests, containers (docker and podman, rootful and
rootless) and listening ports with the process and systemd unit that own
them. The command has the aliases `inv` and `footprint`.

1. **Every probe reports how it read and whether it could.** The result
   carries a `sources` array: `area`, `source` and `status`. At first the
   sources were `api`, `cli`, `sudo-cli`, `procfs` and `procfs+ss`, and the
   statuses `ok`, `absent`, `denied` and `error`. Later records added values;
   the current list is the `SourceInfo` table of the census reference,
   linked from [docs/README.md](../README.md). Without this, "no containers"
   is ambiguous: a missing runtime, a refused permission and an empty host
   look the same, and a comparison against a declared inventory raises
   false "service vanished" alarms.
2. **Read live, never cache. Observe, never govern.** Every call is a fresh
   read. This operation has no start, stop or restart, and starts nothing
   by side effect either: a socket-activated runtime socket is not
   connected to (below). Governing belongs to
   the system that owns the infrastructure
   ([ADR-0001](0001-the-operational-loop.md), Alternatives considered).
3. **A census carries its timestamp.** `taken_at` is always present.

### Container reading: socket first, CLI second, `sudo` third

Each target is a (runtime, scope) pair with its own entry in `sources`. The
tiers, in order:

| Tier | Mechanism | Why |
|---|---|---|
| 1 | The runtime's unix-socket API, `GET /containers/json?all=true` | No CLI dependency and no output parsing. Podman's socket serves the Docker-compatible endpoint, so one parser covers both runtimes. It is plain HTTP over a unix socket from the standard library. |
| 2 | The CLI with one shared Go template (tab-separated fields) | The same across docker and podman versions, unlike their `--format json` shapes. |
| 3 | The CLI under `sudo -n` | The rootful scope when its socket is not enabled. `-n` means it never prompts and never hangs. |

Not every target uses every tier (`containerTargets` and `gatherContainers`
in `internal/daemon/inv_containers.go`):

| Target | Socket | After the socket |
|---|---|---|
| `docker-system` | `/var/run/docker.sock`, else `/run/docker.sock` | the CLI under `sudo -n` when passwordless sudo exists, else the plain CLI |
| `podman-system` | `/run/podman/podman.sock` | the CLI under `sudo -n` only |
| `podman-user` | `/run/user/<uid>/podman/podman.sock` | the plain CLI |

**The socket tier starts nothing** (amended in v0.11.4). podman.socket,
docker.socket and cri-docker.socket are socket activation: systemd listens
on the path and starts the service on the first connection, so a census
that connected would start podman.service in the machine it reads and then
report the unit it started. A socket is used only when the service behind
it already runs, and that is decided from `/proc`, never by connecting
(`socketServed`, `internal/daemon/inv_sockact.go`): the listening inode of
the path in `/proc/net/unix`, and the processes whose descriptors hold it.
A holder other than systemd means the service runs; only systemd (PID 1 or
a user's manager) means it does not. Where the holders cannot be read, the
runtime's own daemon in the process table decides. With systemd not PID 1,
nothing activates on connection and the socket is used. Podman then falls
to its CLI, which needs no service; docker's CLI and crictl connect to the
socket too, so docker is `absent` ("only systemd listens on …") and crictl
is not run. The shell probe makes the same decision in the guest.

**The rootful podman trap.** Plain `podman ps`, run by the daemon's user,
answers for the rootless store without an error. Reported as the rootful
scope, that is a false census. The CLI tier of `podman-system` is therefore
`sudo -n` only; without sudo the area reads `denied`. The same trap exists
in reverse: as root, `podman ps` for the user scope returns the rootful
store, so a census that runs as root reports `podman-user` as `absent` with
a note.

Labels are included when the API tier answered, because the compatible JSON
carries them. The CLI template does not ask for them.

Amended 2026-12-01:

- **Docker is decided by artifact before any tier.** No socket at either
  path and no root `dockerd` process means `absent` ("docker CLI installed,
  daemon not running"). The CLI could only answer "cannot connect", and that
  had been reported as a blind spot over a host that runs nothing.
- **A fourth target, `docker-user`**, at `/run/user/<uid>/docker.sock`,
  joins only when that socket exists or the user runs a `dockerd`. The CLI
  is pointed at the socket with `--host`.
- **A store tier for `podman-user`.** When the podman CLI fails because it
  cannot create a user namespace (for example with Ubuntu's
  `apparmor_restrict_unprivileged_userns=1`), the census reads the store:
  `<graphroot>/<driver>-containers/containers.json` for one driver (the one
  `storage.conf` names, else the first present of overlay, vfs, btrfs, zfs).
  The files are opened read-only and refused unless they are regular files
  owned by that user. One store is read up to 16 MiB and 5,000 records; past
  either limit it yields no rows and the area is a blind spot. Running state
  comes from the user's `conmon` processes (`-c <id>`). The source is
  `store+procfs` (`internal/daemon/inv_store.go`).

### Guests: `virsh`, tiered the same way

`virsh list --all`, plain and then under `sudo -n`. For each running guest,
`domifaddr --source lease` and then `--source agent` give IPv4 addresses on
a best-effort basis: a failure for one guest is not reported. The CLI is
called and libvirt is not linked, for the reason given in
[ADR-0001](0001-the-operational-loop.md) §1.

Amended 2026-08-07 by [ADR-0003](0003-guest-agent-transport.md) §2. The
objection was to linking the C library through cgo: a C toolchain, a second
build flavour, and a package required on every host.
`github.com/digitalocean/go-libvirt` implements the libvirt wire protocol in
Go, with no cgo, no `libvirt-dev` and no `virsh` binary, so the objection
does not apply to it. The tiers are now: the read-write libvirt socket, the
read-only socket (enumeration only; the census says that guest agents
cannot be reached through it), `virsh`, `sudo -n virsh`. The wire protocol
supplies two things the CLI cannot: domain UUIDs, because names collide
across hosts, and the guest-agent calls. The rest of this section stands.

### Ports: `/proc` for the list, `sudo` for attribution

- The list comes from `/proc/net/{tcp,tcp6,udp,udp6}` through the `procfs`
  library: protocol, address, port, uid. It needs no privilege.
- The owning process is found in two steps: the daemon's own processes
  through the socket inodes under `/proc/<pid>/fd`; all others through
  `sudo -n ss -Htlnp` and `-Hulnp` when passwordless sudo exists.
- Once a pid is known, its name (`/proc/<pid>/comm`) and its systemd unit
  (`/proc/<pid>/cgroup`) are world-readable. Saying that `:8080/tcp` belongs
  to `api.service` costs nothing beyond the pid.

A separate listing of running units was considered and rejected at the
time: it would repeat `systemctl list-units`, and the relation between a
port and its unit is what a comparison needs. [ADR-0005](0005-staged-binaries.md)
reversed this: the census lists the running services that are
not part of a stock install, and every failed unit
(`internal/daemon/inv_units.go`).

On a macOS host the list comes from `netstat -anv`, and from `lsof` (the
caller's own listeners, reported as a blind spot) when macOS withholds the
socket table. There are no systemd units there.

### Nesting: the client composes

`--nest` embeds a running guest's own census under its entry. The client
matches its live sessions against the guest (the session's host equals the
guest's name, or the session's host or address is among the guest's
addresses) and asks each matching session's daemon for its census. Every
match is tried until one answers, so a session to an older daemon cannot
hide a newer one. A guest with no session produces a warning that names it.

The daemon on a host reports what it can see. Reach into guests is composed
from channels the operator already opened and authenticated. A nested
census carries its own `vms`, so nesting recurses without a new protocol.

Amended 2026-08-07 by [ADR-0003](0003-guest-agent-transport.md): `--nest`
is unchanged. A second path, `--via-agent`, lets the hypervisor's daemon
census a guest over its qemu-guest-agent, for guests with no session, no
sshd and no route. Each guest records which channel answered in
`nested_via` (`session` or `guest-agent`), and a guest that was not
censused says why in `nest_note`. What that path may run or write inside a
guest is decided in ADR-0003 §3 and its amendments.

### Probe invariants

Added 2026-08-07. A census must not change what it measures.

1. **Detect by artifact, never by invocation.** Look for a daemon's socket
   or a binary's path. Do not run a container CLI to see what happens. On
   stock Ubuntu, `lxc` is the `lxd-installer` shim, and running it installs
   LXD from a snap. A probe that ran a bare `lxc` installed LXD in a guest,
   and the census took many times longer than usual. hauntty's discovery stats the socket,
   looks the binary up with `exec.LookPath`, and runs a CLI only after its
   runtime is known to exist.
2. **An area that could not be read is reported, not left out.** This is
   rule 1 of the Decision, restated for every later collector.

### CRI (Kubernetes): detection now, census later

Superseded by [ADR-0005](0005-staged-binaries.md); the original
decision follows, then what replaced it.

A Kubernetes node runs its workload under CRI, where `docker ps` and
`podman ps` are both empty. Without a CRI entry the census of a busy node
would look idle. The census therefore looked for the CRI-O and
cri-dockerd sockets and for `crictl`, and reported `containers/cri` with
status `detected` and a note that the containers were not listed.
`/run/containerd/containerd.sock` was left out on purpose: plain Docker
hosts have it too, so it is no evidence of CRI workloads.

Reading CRI natively was rejected. CRI is gRPC, so a native client means
grpc-go and the CRI API types, in a binary that had four direct
dependencies. The census was to be CLI-only (`sudo -n crictl ps -a -o
json`, the pod name from the `io.kubernetes.pod.name` label) and to wait
until a real CRI host was available to check it against.

What replaced it (`internal/daemon/inv_k8s.go`): area
`containers/k8s`, with the tiers `sudo -n crictl ps -a -o json`, then
`kubectl get pods -A -o json` (the user's kubeconfig, else
`/etc/kubernetes/admin.conf` under `sudo -n`; pods of this node only), then
a blind spot. The containerd socket counts as CRI evidence only on a node
with a kubelet artifact or with `crictl` installed. That keeps the concern
about plain Docker hosts and closes the gap: a node whose pods could not be
read is `complete: false`.

Amended 2026-12-01: NodePorts have no listening socket (kube-proxy
implements them with NAT rules), so the port census cannot show them. Area
`k8s/services` lists a node's NodePort, LoadBalancer and externalIPs
Services from `kubectl get svc -A -o json`, through the same kubectl tiers,
only on a machine that is a node by the rule above. Unreadable on a node is
a blind spot.

### Privilege

The census uses passwordless sudo where it already exists, with `sudo -n`
only, so it never prompts. It adds no privilege: on a host without
passwordless sudo the affected areas read `denied` and the census
continues. The consequence, a daemon that can list rootful containers and
all listeners, is stated in the [security model](../security-model.md#passwordless-sudo-in-the-census). The trust
boundary is still the account the daemon runs as.

## Consequences

- A consumer that compares a declared registry with the hosts reads the
  hosts through the channel the operator already uses. hauntty knows
  nothing about the registry.
- A caller checks `sources` (and, since ADR-0003, `visibility.complete`)
  before it concludes that nothing runs on a host.
- Every later collector has to follow the two probe invariants and report
  under its own source area.
- Left for their own decisions by ADR-0001: `logs`, `push` and `pull`,
  container addressing, `connect --via`.

## Open

The census items that are open today are in [ROADMAP.md](../../ROADMAP.md),
Census: among them ports and exit state for rootless podman read from its
store, and attribution of UDP and kernel-owned sockets.
