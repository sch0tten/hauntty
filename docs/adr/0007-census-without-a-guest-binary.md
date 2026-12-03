# ADR-0007: Guest census without a guest binary; the by-fact view; container images read out of band

| | |
|---|---|
| Status | Implemented |
| Decided | 2026-12-01 |
| Amended | Before release: the `guest-binary` tier applies only when the binary in the guest can answer everything asked; an older one is bypassed and the script answers (§1). |
| | By [ADR-0008](0008-health-and-host-first-gpu-census.md): the script gains a `health` section and, for a guest that holds a GPU, `gpu.*` sections. |
| | By [ADR-0009](0009-census-data-contract.md): the by-fact view (§2) is the default from three machines, its machine lists fold by prefix, and its header gained `complete=`. |
| | In 0.11.4: the script holds only the sections of the parts a census asks (a question of `hauntty ask`; the machine facts always), and none is sent for a question about `vm` lines alone; the ports section uses `ss` where the guest has it, `/proc` otherwise (the table below). |
| Verified | [validation.md](../validation.md#guest-census-and-staged-runs), which also lists what has not run: other shells and images, docker or rpm guests, Kubernetes guests, a reply near the agent's ceiling, the `os.Root` fallback. |

Changes [ADR-0006](0006-scoped-guest-census.md): `--deploy` is no longer the way to census a
guest that has no hauntty; it is an optimisation, and the tier list introduced there has three
entries (its §3). The per-container `os` left open in its §4 is §3 here. Changes
[ADR-0003](0003-guest-agent-transport.md): "a census runs a hauntty already present in the
guest" becomes "by default a census runs a read-only script in the guest, as root, over the
agent, and writes nothing". Changes [ADR-0002](0002-footprint-inventory.md): two new source
areas (`containers/os`, `packages/containers`) and the source name `shell`.

## Context

**hauntty cannot assume it owns the guest image.** A census must work with nothing of hauntty's
inside the guest. A binary in the guest, or `--deploy`, is an optimisation. That premise was set
after the first run of ADR-0006 on a fleet of guests of one image
([validation.md](../validation.md#guest-census-and-staged-runs)): the one-call census with
`--deploy` agreed with an independent reading on every question, and it needed a write into
every guest to do it. Most lines of its flat output repeated a fact already stated for another
guest.

## Decision

### 1. Tiered guest census

Per guest, the first tier that applies answers (`guestTiers` in `internal/daemon/inv_nest.go`),
and the result says which (`nested_tier`; flat `tier=` on the guest's machine line).

1. **`guest-binary`.** A trusted hauntty already in the guest runs `inventory --self`, as in
   ADR-0006: the trust rule, the flag gating for an older build, `/usr/local/bin/hauntty` as the
   path for a binary built into the image. It is the most precise tier: the same collectors as
   on a host. A guest with no hauntty is not a blind spot; the tier does not apply and says
   nothing.

   The tier applies only when that binary can answer everything asked: it is this build (found
   there, or just placed by `--deploy`), or an older one that is asked nothing beyond what it
   knows. An older binary that would have to leave a facet unasked is bypassed. The script tier
   answers instead, and the guest says so in `nest_info` (flat `info=` on its `vm` line). That is
   a note, not a blind spot: the census lacks nothing for it. The older binary stays the last
   resort when the script does not answer either; then it answers with what it knows, and the
   facets it predates are named as a blind spot. `--guest-tier guest-binary` leaves the script
   out, so the older binary answers and the blind spot stands; `--deploy` replaces the binary.
   (`censusByTiers` and `staleGuestBinary` in `internal/daemon/inv_nest.go`.)

2. **`shell-probe`**, the default when tier 1 has nothing. One read-only POSIX `sh` script is
   handed to `/bin/sh -c` over guest-exec (`GuestProbeScript` in
   `internal/daemon/guest_probe.go`). Nothing is written in the guest: no temporary file, no
   deploy, no redirection to a path. Its output is a bounded, framed line protocol that Go code
   on the hypervisor parses into the same `InventoryInfo`, with every source marked `shell` and
   its real status.

3. **`agent-info`.** The agent answers but refuses guest-exec (RHEL-family images block it in
   `/etc/sysconfig/qemu-ga`). The agent's own queries that `guest-info.supported_commands` lists
   as enabled (`guest-get-osinfo`, `guest-get-host-name`, `guest-network-get-interfaces`) fill
   the machine facts: OS, kernel, host name, addresses. The guest stays incomplete, with the blind spot it
   always had (`vm X: contents not censused — agent answers but guest-exec is disabled…`):
   knowing its OS is not having looked inside. It reads `censused=false` in the flat and summary
   views. `guest-get-fsinfo` and `guest-get-users` are not used; the census has no field for
   them, and adding fields for a tier that is incomplete by definition was not worth the schema.

`--deploy` is optional. It forces tier 1 everywhere (it places this build where the guest has no
current binary) and stays the only write. A `--deploy` that fails for a guest (`guest-file-*`
disabled) does not lose the guest: the script censuses it and the failed deploy is reported
beside that census.

`--guest-tier T[,T]` (request field `nest_tiers`) restricts the tiers a census may use. It
exists because "which tier answered" must be forceable to be checked (the script on a guest that
holds a binary), and because "never run a binary in a guest" is a policy an operator may want.
`--deploy` with the binary tier excluded is refused.

#### The script collects text; Go parses it

One rule keeps two tiers from disagreeing about one guest: the script only collects raw text,
and the hypervisor side parses it with the binary tier's own parsers.

| Area | What the script emits | Parsed by |
|---|---|---|
| machine facts | a fixed list of paths that exist, pid 1's comm, the link of `/sbin/init`, os-release lines, `uname -r` and `-m` | `detectOSFrom` over a fact source (the detector a host runs over its own file system) |
| ports | the listening rows of `/proc/net/{tcp,tcp6,udp,udp6}` (hex address, uid, inode), socket inode to pid pairs from one `ls -l /proc/[0-9]*/fd`, each pid's comm and cgroup. Amended in 0.11.4: where the guest has `ss`, one `ss -Htlnupe` gives the rows (address, uid, inode) and the candidate holders, each checked by one `ls -l` of its fd link, and only those pids' comm and cgroup are read; `/proc` stays the fallback | `parseProcNetAddr` (the kernel's byte order, as procfs decodes it), `parseSSListenRow` for the `ss` form, `unitFromCgroup`, `vmFromUnit`, `originFromCgroup`; the highest pid on a shared socket, like the binary tier's last-wins |
| units | `systemctl list-units` (running services, failed units) and one `systemctl show` of every listed and named unit; the same per running user manager | `collectUnits` itself, through a runner that answers its `systemctl` calls from the reply: same stock filter, same rows, same words for a failure |
| containers | which sockets, CLIs, dockerd or conmon processes and `/run/user/<uid>` podman state exist; `docker ps`, `podman ps` (as root, the rootful view), `su <user> -c 'podman ps'`, all with the census template | `parseCLIContainers`; `dockerNoSocket` for the absent case |
| Kubernetes | the artifact list of `guestK8sProbe` | `k8sEnvFromProbe`; the collectors then run over the agent only on a guest that is a node |
| `--pkg` | `dpkg-query -W`, `rpm -q`, the apk database filtered to the asked names, `pacman -Q`, whichever exist | `parseDpkgQuery`, `parseRpmQuery`, `parseApkInstalled`, `parsePacmanQuery`, chosen by the detected `os.pkg` |
| `--kernel` | the existing `KernelShellScript`, verbatim | `ParseKernelShell`, `BriefKernel` |
| container images | §3 | §3 |

#### Protocol

```
#HAUNTTY-PROBE 1        first line (#HAUNTTY-PROBE-FAILED <why> instead: a tool the script needs is missing)
#S <section> [arg]      a section opens
 <data line>            data, always behind one space
!<stderr line>          up to 3 lines of a failed command's stderr
#T <n>                  the section had n lines and was cut at its cap
#R <rc>                 the section command's exit status
#E <section>            the section closes
#END                    last line
```

Text the guest controls (unit descriptions, container names, host names) only ever sits behind
the one-space or `!` prefix, so it cannot forge a marker.

#### Invariants

- **Detect by artifact before invoking anything.** A CLI runs only when its binary is on `PATH`
  and, for docker, when a socket or a root dockerd exists (amended in 0.11.4: and never against a
  socket that only systemd listens on, which would start dockerd; nor crictl against such a CRI
  socket; [ADR-0002](0002-footprint-inventory.md), the socket tier). Never a CLI that may install itself
  (no bare `lxc`, no `snap`), and no package-manager verb other than a query.
- **Bounded.** Each command runs under `timeout 20` where the guest has `timeout`; the whole
  script runs under the guest-exec deadline; each section is capped by line count, and the reply
  by `MaxGuestReply`, enforced inside the guest (amended in 0.11.4: it was stated as 1 MiB, a size
  libvirt was thought to refuse; [ADR-0003](0003-guest-agent-transport.md) §5, rule 3).
- **A truncated reply is a blind spot, never a silent partial census.** A reply without its
  header or without `#END` (cut at the bound, a cut connection) is refused whole. A section
  cut at its cap is `error` for its area, with no rows.
- **Read-only**, checked by a test over the script's own text
  (`TestGuestProbeScriptIsReadOnly`): no redirection to a path other than `/dev/null`, and none
  of a list of writing or state-changing commands.

#### What the script cannot read

Whatever the script could not read is a blind spot of that guest. Where the cause is the same as
in the binary tier, the words are the same (`podman not installed, no socket`, the `systemctl`
error, `no systemctl (not a systemd machine)`). Where the tier itself is the limit, it says so:

- a runtime socket with no CLI in the guest (the script does not speak the runtime API);
- a rootless podman that cannot enter its user namespace, or podman state with no podman CLI
  (the script does not read the container store on disk);
- a guest that is itself a hypervisor: `vms: detected`. The script does not census nested
  guests, and `--depth` does not descend through this tier.

Each names `--deploy` as what does read it. Lower precision than tier 1 is accepted; a wrong
"nothing here" is not.

### 2. The by-fact view: `inventory --by-fact`

On a fleet of one image most flat lines repeat a fact seen on another guest. The view inverts
the census:
one line per distinct fact, with the machines that state it. The lines below are illustrative.

    242/248 port tcp/53 systemd-resolve unit=systemd-resolved.service user=systemd-resolve bind=lo
     19/248 port tcp/4444 nc unit=metrics-agent.service user=root bind=any   on: node02/qa-004 …
    203/248 pkg openssl version=3.0.13-0ubuntu3.11 mgr=dpkg   except: node02/qa-006 …
      6     blind contents not censused — agent not answering   on: node02/qa-010 …

- **A view over the flat entries** (`internal/census/fact.go`). It works live, with `--each`,
  and with `--from <saved census>`. The saved census stays complete, and `--diff` keeps comparing
  full records. The output is deduplicated, never the probing: every guest is still visited.
- **Denominator.** Machines of the same level that were read: hosts with hosts, guests with
  guests. Each level is its own section when there is more than one. Unread machines (not
  reached, or `agent-info` only) appear only in `blind` facts. A fact on all machines prints no
  list; on more than half, `except:` with the minority; otherwise `on:`.
- **Machine names are full paths** (`node02/qa-004`), sorted, never elided: a domain name is
  unique per hypervisor, not per fleet, and the path is what `grep` finds in the saved census.
- **Identity of a fact** is the entity line minus what belongs to one instance: the machine's
  own addresses (`ips`; a published port's own address becomes `<addr>`), a guest's own host
  name, pids and status text (which are never in a flat line). Listening addresses reduce to
  `bind=any|lo|addr`, written after the other fields: whether a listener is bound to every
  interface or to loopback is the one thing about its address that is a fact of the fleet.
- **Machine-line fields become one fact each** (`machine os=ubuntu-24.04`,
  `machine init=systemd`, `machine tier=shell-probe`, `machine kerr>0`). So do the fields of a
  hypervisor's `vm` line, as facts of that domain (`vm state=running`), counted over the domains
  listed; otherwise 250 guests are 250 unique `vm` lines. For the same reason a guest console's
  port on the hypervisor (`vm=` on a `port` line) is one fact,
  `port tcp/* qemu-system-x86 vm=* bind=lo`.
- **A blind fact drops the placeholder area `census`** (`blind contents not censused — …`) and
  keeps every real area (`blind containers/docker-system …`).
- **Wildcard rule.** When 5 or more facts are identical except for one field's value, they print
  as one line with that field as `*(<distinct values>)`: a `web` container whose published port
  differs per guest, a `kerr` group whose count does. Never the entity's name, the image, the
  unit or the package version, nor the container a package line belongs to.
- **Order.** Blind facts first, then by how few machines have the fact (rare first: the
  anomalies are what an operator reads), ties by text. The header states machines read and
  unread and the census file.

### 3. Per-container OS and packages

The libraries that need patching live in container images at least as often as on the machine.
A fleet that runs `python:3.12-slim` (Debian), `redis:7-alpine` and `nginx:alpine` (Alpine)
has an openssl in each image, and "which machines run openssl older than X" is incomplete without
them.

The image is read out of band, never by exec into the container, which is what makes it work
for distroless and scratch images that have no shell (`internal/daemon/inv_ctros.go`):

- **Container to pid.** Scan procfs for processes whose cgroup path names the container id; no
  runtime CLI call. The lowest pid in the container's cgroup is used. Path shapes: podman
  (rootful, rootless, cgroupfs), docker (systemd, cgroupfs, cgroup v1), cri-containerd, cri-o,
  kubelet cgroupfs. A path with a `conmon` segment names the container's monitor, a host
  process, and yields nothing.
- **`/proc/<pid>/root/etc/os-release`** (fallback `usr/lib/os-release`) gives `ContainerInfo.os`
  as `{id, version_id, pkg}`; flat `os=debian-12 pkg=dpkg` on the `ctr` line. With no os-release
  (scratch) the line says `os=unknown`; it is stated, not omitted.
- **`--pkg` also answers per container**, from the package database through the same root:
  `var/lib/dpkg/status` (and distroless' `var/lib/dpkg/status.d/<pkg>`) and
  `lib/apk/db/installed`, both plain-text parsers. An rpm database (sqlite or bdb) is
  `status: unsupported`, recorded as such, never as absent. Flat: a `pkg` line of the machine
  that names the container
  (`<machine> pkg openssl version=… mgr=apk ctr=<name> scope=<runtime>/<scope> owner=<user>`);
  in JSON it is under the container.
- **Two guards**, because the reader may be root and the container is not trusted. A process in
  the reader's own mount namespace is not in a container's root (a monitor, a host tool in the
  container's cgroup): it is never read, because its "os" would be the host's. And paths are
  resolved inside the container's root: in-process with `openat2(RESOLVE_IN_ROOT)` (`os.Root` on
  a kernel without it), so an absolute symlink in an image points into the image, not at this
  machine. Only a regular file is read, non-blocking, capped.
- **Access.** Root reads any container. A non-root census reads the ones it may (its own
  rootless containers) and runs the same read as `sh` under `sudo -n` for the rest, recording
  `denied` where that fails. Stopped containers have no pid: no OS, no claim.
- **Every tier.** In-process for the binary tier and for hosts; the same read as `sh`
  (`__cfacts`) from the script in guests. The `sh` form and the Go form are tested against the
  same fixture roots.
- **The `sh` form resolves a symlink only at the end of a path** inside the root; the in-process
  form resolves every component in the kernel. An image whose `/var` or `/etc` is itself an
  absolute symlink would make the `sh` form look at the reader's own path of that name. No
  common image does this. [security model](../security-model.md#reading-container-images) records it.
- **Sources.** `containers/os`: `ok`; `denied` (a root this identity may not read); `detected`
  (a running container no process was found for, which is a blind spot, not silence). With
  `--pkg`, `packages/containers`: `ok`; `unsupported` (rpm, or no database).
- `--by-fact` treats container `os` and container `pkg` lines as facts like any other.

## Consequences

- `inventory --guests` works on a fleet nobody has ever touched, and writes nothing.
- By default a script runs as root in every in-scope guest that has no trusted, current hauntty.
  [security model](../security-model.md#the-guest-agent-transport) says so at the top of the
  transport's section.
- The census of a guest costs one guest-exec in the script tier (plus the Kubernetes collectors'
  on a node), against three in the binary tier (find, version, census).
- Two forms of one read exist for container images (Go and `sh`). Tests over shared fixtures pin
  them to each other; a change to one must change the other.

## Measurements

- **By-fact, synthetic**: a fixture of two hypervisors with 124 guests each and every facet of
  the one-call census must render in at most 150 lines (`TestByFactFleetFitsTheBudget`).
- **What the unit tests use.** The probe replies in the tests are synthesized from the
  documented output of the tools, not recorded from guests. The two tiers parse the same text
  with the same code for units, containers, packages, machine facts and the kernel brief; for
  ports the expectation is derived by hand, because the binary tier's port reader is
  procfs-only.

To compare the tiers on a fleet (same guests, same facets; compare the two saved censuses):

    # script tier, even where a hauntty is deployed (writes nothing, runs no guest binary)
    hauntty inventory --each A,B --guests --vm-match 'qa-*' --guest-tier shell-probe \
        --kernel --pkg openssl --unit metrics-agent.service --flat --no-save > shell.flat
    # binary tier only (guests without a current binary are deployed to first)
    hauntty inventory --each A,B --guests --vm-match 'qa-*' --guest-tier guest-binary --deploy \
        --kernel --pkg openssl --unit metrics-agent.service --flat --no-save > binary.flat
    # binary tier only, no write: guests without a trusted binary become blind lines
    hauntty inventory --each A,B --guests --vm-match 'qa-*' --guest-tier guest-binary --flat
    # agent-info only (answers for guests whose agent refuses exec; the others are not censused)
    hauntty inventory --each A,B --guests --guest-tier agent-info --flat
    # the script itself, to read or to run by hand in one guest
    hauntty inventory --probe-script --kernel --pkg openssl --unit metrics-agent.service
    # expected differences: tier=, and nothing else on a guest whose runtimes the script can read
    diff <(grep -v '^#' shell.flat | sed 's/ tier=[a-z-]*//') <(grep -v '^#' binary.flat | sed 's/ tier=[a-z-]*//')

One known difference is not an error: where a runtime's API socket exists the binary tier reads
it and prints published ports from the API's fields, while the script tier prints the CLI's
`Ports` column. Compare the two on a guest with `podman.socket` or docker before calling a
`ports=` difference a bug.

## Open

Each is an entry in [ROADMAP.md](../../ROADMAP.md), under Census.

- What the script cannot read today (a runtime socket with no CLI, a rootless store podman cannot
  enter, a nested hypervisor's guests) is a blind spot naming `--deploy`.
- Fixtures of the script's replies recorded from real distributions: other shells and awks, the
  shape of `ls -l /proc/[0-9]*/fd` per `ls` implementation, `systemctl show` across systemd
  versions, `timeout` from coreutils and from busybox.
- On the fleet of [validation.md](../validation.md#guest-census-and-staged-runs) the binary tier
  listed `podman.service` as running where the script tier did not. If the binary tier's query of the podman socket starts that service, a census changes
  what it measures. Not yet confirmed.
- File systems and logged-in users from the guest agent's own queries, for the `agent-info` tier.
- Per-container packages for rpm images.
