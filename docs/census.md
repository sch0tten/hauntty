# The census

A census is the data `hauntty inventory` returns: what a host runs (guests,
containers, listening ports, units) and, for each area, how it was read and
whether it could be. This document specifies the result object, how a census
is scoped to guests and fanned out over them, and the views the client
renders from it.

- [protocol.md](protocol.md): the wire protocol. The `inventory` op and its
  request fields are specified there.
- [json-output.md](json-output.md): the `--json` output of the other verbs.
- [census-contract.md](census-contract.md): the generated contract of the
  line formats (`--flat`, `--by-fact`). Where this document and the contract
  describe the same thing, the contract is authoritative.

What the client does with a daemon older than itself, and how a census saved
by an older build reads, is in
[protocol.md, compatibility](protocol.md#compatibility-with-an-older-daemon).

## Contents

- [Inventory result schema](#inventory-result-schema)
  - [AccessInfo](#accessinfo)
  - [Visibility](#visibility)
  - [SourceInfo](#sourceinfo)
  - [VMInfo](#vminfo)
  - [ContainerInfo](#containerinfo)
  - [Per-container OS and packages](#per-container-os-and-packages)
  - [K8sService](#k8sservice)
  - [UnitInfo](#unitinfo)
  - [PortInfo](#portinfo)
  - [`inventory --summary`](#inventory---summary)
  - [OSInfo](#osinfo)
  - [PackageInfo](#packageinfo)
  - [KernelBrief](#kernelbrief)
  - [MachineHealth](#machinehealth)
  - [GPUCard](#gpucard)
  - [Guest GPU facts and the resident inventory](#guest-gpu-facts-and-the-resident-inventory)
  - [HealthThresholds](#healththresholds)
- [Guest scope and guest fan-out](#guest-scope-and-guest-fan-out)
  - [`--vm-match`](#--vm-match)
  - [`--guest-parallel N|auto`](#--guest-parallel-nauto)
  - [`inventory --guests` and `--deploy`](#inventory---guests-and---deploy)
  - [Guest tiers](#guest-tiers)
- [The census by fact: `inventory --by-fact`](#the-census-by-fact-inventory---by-fact)
- [Answers: the class table, agreements, `--ask`](#answers-the-class-table-agreements---ask)
  - [Derived facts and "not read"](#derived-facts-and-not-read)
  - [BMC reports in answers](#bmc-reports-in-answers)
  - [JSON of `--ask`](#json-of---ask)
  - [A narrowed collection](#a-narrowed-collection)
  - [The grouped diff](#the-grouped-diff)
  - [The class table and agreements](#the-class-table-and-agreements)
- [The census data contract](#the-census-data-contract)
- [The census as lines: `--flat`, saved censuses, `--diff`, `--from`, `--each`](#the-census-as-lines---flat-saved-censuses---diff---from---each)
  - [`inventory --flat` — format v1](#inventory---flat--format-v1)
  - [Saved censuses](#saved-censuses)
  - [`inventory --diff [FILE]`](#inventory---diff-file)
  - [`inventory --from FILE`](#inventory---from-file)
  - [`inventory --each A,B` — fleet census](#inventory---each-ab--fleet-census)

## Inventory result schema

The `inventory` op answers with one `InventoryInfo`, and `inventory --json`
prints it. The same object is produced by `hauntty inventory --self`, which
takes the census in-process with no daemon and no socket. `--self` is what a
hypervisor runs inside a guest over the agent, so there is one census
implementation. The JSON Schema is
[schema/census-v1.schema.json](schema/census-v1.schema.json)
(`hauntty inventory --schema census`).

| Field | Type | Present | Meaning |
|---|---|---|---|
| `hostname` | string | always | The hostname of the machine the census describes |
| `machine_id` | string | when readable | `/etc/machine-id` (on macOS the hardware UUID). Hostnames collide across hosts and get reused; this does not |
| `nic_macs` | string[] | when any | The MAC addresses of the machine's physical NICs: interfaces under `/sys/class/net` with a `device` link (a bridge, veth, tunnel or bond has none), lowercase, sorted; an all-zero address, or one that is not a six-byte MAC (InfiniBand), is left out. What `hauntty ask` joins a saved BMC report by ([BMC reports in answers](#bmc-reports-in-answers)). JSON only: no flat line. Absent on a machine with no `/sys` (macOS) |
| `hw_uuid` | string | when readable | The SMBIOS system UUID, lowercase (`/sys/class/dmi/id/product_uuid`). That file is root-only on most Linux hosts, so only a census run as root carries it; the MACs are the usual key. JSON only |
| `taken_at` | string | always | RFC3339 UTC |
| `access` | AccessInfo | every census that read the machine | The privilege the census ran with, which is the ceiling on what it could see. Absent in an `agent-info` census ([Guest tiers](#guest-tiers)) |
| `vms` | VMInfo[] | when any | Libvirt domains |
| `containers` | ContainerInfo[] | when any | docker and podman, rootful and rootless; Kubernetes pod containers |
| `ports` | PortInfo[] | when any | Listening sockets with process and unit attribution |
| `units` | UnitInfo[] | when any | Running non-stock services (system, and every running user manager) and every failed unit. |
| `units_stock` | int | when > 0 | Running system services left out as stock OS plumbing: counted, not listed |
| `k8s_services` | K8sService[] | when any | Kubernetes Services this node exposes outside the cluster: type `NodePort` or `LoadBalancer`, or any Service with `externalIPs`. kube-proxy serves them with NAT rules, not a listening socket, so `ports` never shows a NodePort. Sorted by namespace, then name. |
| `sources` | SourceInfo[] | always | Every probe attempted, with its status per area. `null` in an `agent-info` census, which probes nothing |
| `visibility` | Visibility | every census this build produces | The rollup of every blind spot. The JSON Schema does not require it: a census from an older build may lack it |
| `warnings` | string[] | when any | Non-fatal problems while gathering |
| `via` | string | set by the client | Which code took the census: `"daemon"` (the session daemon's `inventory` op) or `"staged-binary"` (this client's build, run through the session because the daemon is older; [ADR-0005](adr/0005-staged-binaries.md)). Absent in a `--self` census |
| `staged` | StagedInfo | set by the client | The staged binary used (`path`, `version`, `sha256`, `pushed` = bytes moved on this call, `daemon_version`). With `via: "daemon"` it carries only a `note` that says why no staged run happened: a host ref, a ref the daemon's list did not confirm, a daemon too old to stage through, `--no-staged`, a stale cross binary, a failure |
| `os` | OSInfo | every census this build produces | What kind of machine this is. A census from an older build may lack it |
| `packages` | PackageInfo[] | with `--pkg` | One row per package asked for |
| `kernel` | KernelBrief | with `--kernel` | This boot's kernel errors, in brief |
| `vm_match` | string[] | when filtered | The `--vm-match` globs that were applied to `vms` (canonical, sorted). A census with no echo was not filtered |
| `vms_filtered` | int | when > 0 | Domains the globs left out of `vms` |
| `guest_parallel` | int | when the census fanned out over guests | The in-flight limit used on this hypervisor |
| `guest_parallel_min` | int | same | The lowest the pressure guard took it to (= `guest_parallel` when never throttled) |
| `throttled` | number | same | Seconds spent below the limit (`0` when never throttled) |
| `pressure_guard` | string | when off | `"off: …"`: this hypervisor's PSI could not be read, so the guard did nothing |
| `health` | MachineHealth | with `--health` | This machine's health line. On a machine with no Linux `/proc` it is absent and the `health` source is `unsupported` |
| `gpus` | GPUCard[] | with `--health`, when the PCI bus lists a display-class device | The GPU census, host first. A guest carries it only when it holds a card |
| `health_thresholds` | HealthThresholds | with `--health` | The constants every health and GPU flag was decided by |
| `collected` | string[] | when narrowed | The parts this census of this machine was narrowed to (`containers`, `containers/os`, `ports`, `units`, `vms`; sorted), by a question of `hauntty ask` ([A narrowed collection](#a-narrowed-collection)). A part not listed was not read: its lines are absent because nobody looked, which is neither "none" nor a blind spot. Absent = every part |

A census with sources but no `units` area, and not narrowed without them
(`collected`), was taken by an older build.
`visibility` reports it as the blind spot `units, kubernetes: not
collected — …`, not as "no units, no pods".

### AccessInfo

| Field | Type | Meaning |
|---|---|---|
| `root` | bool | The census ran as uid 0 |
| `sudo` | string | `"ok"` (passwordless sudo works, or the census runs as root), `"denied"`, `"absent"` (no sudo binary), `"disabled"` (`no_sudo` was requested) |

An empty result cannot be judged without this. "No rootful containers" from
an unprivileged probe means something different than from a root one.

### Visibility

| Field | Type | Meaning |
|---|---|---|
| `complete` | bool | Every area the census tried was readable, including inside nested guests |
| `blind_spots` | string[] | Plain-language descriptions of what could not be seen. Always an array, empty when complete. A nested guest's blind spots are prefixed with `vm <name> › ` |

Check `complete` before concluding that nothing runs on a machine. It is
derived from `sources`, `warnings` and every nested guest, so it is the one
field that answers that question.

With jq, do not write `.visibility.complete // true`. jq's `//` treats `false`
as empty, so that expression reports a blind census as complete. Use
`.visibility.complete == true`.

### SourceInfo

| Field | Type | Meaning |
|---|---|---|
| `area` | string | What was probed; see the first table below |
| `source` | string | How it was read; see the second table. Omitted when `status` is `"absent"`: nothing was read, so there is no "how" |
| `status` | string | `"ok"`, `"absent"`, `"denied"`, `"error"`, `"detected"`, `"unsupported"` |
| `note` | string | Why, when the status alone is not enough |
| `age_s` | int | Only on a source of which something was served from the daemon's memory: the age, in seconds, of the oldest value served. Absent when everything was read for this census. Today only `vms/gpu` can carry it ([Guest GPU facts](#guest-gpu-facts-and-the-resident-inventory)) |

With jq, a naive interpolation of an omitted `source` renders the literal
`null`. Use `(.source // "-")`.

`area`:

| Area | Notes |
|---|---|
| `vms`, `ports` | |
| `containers/docker-system`, `containers/podman-system` | Rootful |
| `containers/docker-user` | Rootless docker. Only when this user has a `/run/user/<uid>/docker.sock` or a dockerd running |
| `containers/podman-user` | The daemon user's own rootless podman |
| `containers/podman-user-<login-or-uid>` | Another user's rootless podman |
| `containers/k8s` | Kubernetes pods |
| `k8s/services` | Kubernetes Services |
| `units`, `units/user-<login>` | One `units/user-…` area per running user manager |
| `packages` | With `--pkg` |
| `kernel` | With `--kernel` |
| `health`, `gpus` | With `--health` |
| `vms/gpu` | With `--health`, on a machine whose census lists domains: each domain's host devices, read from its definition ([Guest GPU facts](#guest-gpu-facts-and-the-resident-inventory)). `error` when some definition could not be read: those domains have no `guest_has_gpu` |
| `containers/os` | When a container runs: whether the images' roots were readable |
| `containers/state` | Only when containers were listed and some could not be inspected (restart count, policy, exit status, addresses): [Restarts, exit status and addresses](#restarts-exit-status-and-addresses) |
| `packages/containers` | With `--pkg` and a running container |

`source`:

| Source | Used for |
|---|---|
| `api`, `cli`, `sudo-cli` | Containers: the runtime's socket API, its CLI, its CLI under `sudo -n`. A socket is used only when the service behind it runs: one only systemd listens on would start it, so docker is then `absent` ("only systemd listens on …"), podman is read with its CLI and crictl is not run |
| `su`, `sudo-su` | Another user's rootless podman, as that user |
| `store+procfs` | Rootless podman read from its storage files and conmon processes. |
| `crictl`, `sudo-crictl`, `kubectl`, `kubectl-admin`, `sudo-kubectl-admin` | Kubernetes pods and Services |
| `libvirt`, `libvirt-ro` | Guests: libvirt's RPC over the read-write socket, or the read-only socket (enumeration only). Also the source of `vms/gpu` |
| `procfs`, `procfs+ss` | Ports on Linux; `procfs` also for the health line |
| `netstat`, `lsof` | Ports on darwin |
| `systemctl`, `sudo-systemctl` | Units |
| `dpkg-query`, `rpm`, `apk-db`, `pacman` | Packages |
| `journal`, `sudo-journal`, `dmesg`, `sudo-dmesg` | The kernel brief |
| `procfs`, `procfs+sudo` | Per-container OS and packages |
| `sysfs` | GPUs |
| `shell` | Every area of a census taken by the shell-probe tier. `note` then starts with `via <what ran>` where a tool was involved; the ports say `via ss` (one `ss -Htlnupe`, where the guest has `ss` and its listing is usable) or `via procfs` (`/proc/net` and every process's fd links), with a note when `ss` was there and its listing was not used. |

`status`:

| Status | Meaning | Blind spot? |
|---|---|---|
| `ok` | Read | no |
| `absent` | The thing is not on this machine | no |
| `denied` | Present, and this identity may not read it | yes |
| `error` | The probe failed | yes |
| `detected` | Present but not read, e.g. a Kubernetes node with neither crictl nor a readable kubeconfig | yes |
| `unsupported` | This kind of machine has no collector for the area: units under OpenRC, sysvinit or busybox init; packages with no known manager. | yes |

### VMInfo

One libvirt domain. "Native tiers" means the domain was read over libvirt's
RPC socket; the `virsh` tiers cannot supply those fields.

| Field | Type | Present | Meaning |
|---|---|---|---|
| `name` | string | always | Domain name |
| `uuid` | string | native tiers | Domain UUID |
| `state` | string | always | Same vocabulary as [GuestInfo](protocol.md#guestinfo) `state` |
| `vcpu` | int | native tiers | Virtual CPUs |
| `mem_mib` | int | native tiers | Maximum memory, MiB |
| `cur_mib` | int | native tiers | Current memory, MiB (the balloon's actual size). |
| `ips` | string[] | when known | IPv4 addresses |
| `guest_has_gpu` | string | with `--health`, when the domain's definition was read | `"yes"` or `"no"`: whether the definition gives the domain a GPU of this host. Absent = not read, never `no` ([Guest GPU facts](#guest-gpu-facts-and-the-resident-inventory)) |
| `guest_gpu_type` | string[] | with `guest_has_gpu` `"yes"` | One entry per device, sorted: the card's name, else `<vendor>:<device>`; for a mediated device its type |
| `agent` | [GuestAgent](protocol.md#guestagent) | native read-write tier | qemu-guest-agent reachability |
| `hauntty` | [GuestBin](protocol.md#guestbin) | when one was found | The guest-side binary a nested census would run |
| `nested` | InventoryInfo | when the guest was reached | The guest's own census, recursively |
| `nested_via` | string | when `nested` is set | `"session"` (composed by the client through a live SSH session it connected to the guest, by the guest's name or one of its addresses; a daemon that merely reports that name is not used) or `"guest-agent"` (taken by the daemon over the agent) |
| `nested_tier` | string | when `nested_via` is `guest-agent` | What answered inside the guest: `"guest-binary"`, `"shell-probe"` or `"agent-info"` ([Guest tiers](#guest-tiers)). |
| `deployed` | bool | only if true | This census wrote its build into the guest (`--deploy`). Absent when the guest already held it. |
| `nest_note` | string | see below | Why the guest's census is missing or incomplete, in words that name the fix |
| `nest_info` | string | when there is something to say | A remark on how the guest was censused that is not a gap. |

`nest_note` is set when `nested` is absent. It can also sit
beside a `nested` census that could not answer everything: what the shell
probe's reply lacked, that the guest's older hauntty predates `--kernel` or
`--pkg` so those were not asked of it, that a `--deploy` failed. Beside
`nested` it is a blind spot, `vm <name>: census incomplete — …`. For tier
`agent-info` the blind spot reads `vm <name>: contents not censused — …`,
the words a guest that was not reached gets.

`nest_info` is never a blind spot. Today it has one use: an older hauntty in
the guest was bypassed because the shell-probe tier answers what it could
not, for example `a hauntty is in this guest (v0.11.4 at /tmp/hauntty-agent)
and predates --health: bypassed — the read-only script answered instead
(--deploy places this build)`. In the flat view it is `info=` on the `vm`
line.

### ContainerInfo

| Field | Type | Present | Meaning |
|---|---|---|---|
| `runtime` | string | always | `"docker"` or `"podman"`; on Kubernetes rows `"containerd"`, `"cri-o"` or `"docker"` (cri-dockerd) |
| `scope` | string | always | `"system"` (rootful), `"user"` (rootless) or `"k8s"` (a Kubernetes pod's container) |
| `owner` | string | rootless only | The login whose podman owns it. Two users can run a container with the same name, so the owner is part of its identity. A census running as root reads other users' rootless podman and sees several |
| `id` | string | always | Short id |
| `name` | string | always | Container name |
| `image` | string | always | Image reference |
| `state` | string | always | `"running"`, `"exited"`, …. `"stopped"` comes from the `store+procfs` tier: no conmon runs the container, so it exited or was never started, and the store cannot say which |
| `status` | string | always | Human string, e.g. `"Up 3 days"` |
| `ports` | string[] | when any | Display strings, e.g. `"0.0.0.0:443->443/tcp"`, as the runtime reports them |
| `labels` | map | API tier only | The CLI tiers do not ask for them |
| `namespace`, `pod` | string | Kubernetes rows | The namespace and pod. |
| `os` | ContainerOS | running containers | What the container's image is; see [Per-container OS and packages](#per-container-os-and-packages) |
| `packages` | PackageInfo[] | with `--pkg` | The packages asked for, as this container has them; same section |
| `restarts` | int | when read | The runtime's restart count (a pod's container: the kubelet's). `0` is a read zero; absent = not read. See [Restarts, exit status and addresses](#restarts-exit-status-and-addresses) |
| `restart_policy` | string | when read | `no`, `always`, `on-failure`, `unless-stopped` (a pod's: `Always`/`OnFailure`/`Never` read `always`/`on-failure`/`no`) |
| `exit_code` | int | not running, has run | The last run's exit status; same section |
| `started_at`, `finished_at` | string | when read and set | RFC 3339, UTC, to the second. Never on a flat line: they move on every restart |
| `networks` | ContainerNet[] | when read | `{name, ip, ipv6}` per network it is attached to; `name` is absent for a pod's network, an address where it holds none |

**Kubernetes rows**.

- When the area applies: a CRI-O or cri-dockerd socket; a kubelet artifact
  (`/var/lib/kubelet/config.yaml`, `/etc/kubernetes/kubelet.conf`, a
  `kubepods` cgroup); or the containerd socket together with crictl. A plain
  Docker host's containerd socket alone is `absent` ("not a Kubernetes
  node").
- First tier: `crictl ps -a -o json`, as root, else under `sudo -n`. The
  endpoint is the one a root kubelet (real and effective uid 0) or a
  root-owned kubelet config file names, if it is a root-owned socket; else
  the first well-known CRI socket. `--runtime-endpoint` is passed when there
  is no `/etc/crictl.yaml`.
- Second tier: `kubectl get pods -A -o json` with the running user's
  kubeconfig (`$KUBECONFIG`, `~/.kube/config`), else
  `/etc/kubernetes/admin.conf` under `sudo -n`. Pods are filtered to the node
  whose name matches this hostname. A cluster that lists pods but none on
  this node is an `error`, not zero rows.
- Pod sandbox (pause) containers and init containers are not listed.
- Present but unreadable is `detected`, `denied` or `error`, so `complete`
  is false.

**Docker with no socket is `absent`, by artifact.** When neither
`/var/run/docker.sock` nor `/run/docker.sock` exists and no root-owned
`dockerd` runs, `containers/docker-system` is `absent`, and the CLI is never
asked. The note reads `"docker CLI installed, daemon not running (no socket
at …)"` when the CLI is on PATH. A socket that exists but refuses or denies
stays `error` or `denied`. A `dockerd` running without the default socket is
still asked through the CLI tiers. The same rule governs
`containers/docker-user`, which is read from the user's socket (API, else
`docker --host unix://…`), never from the CLI's current context.

**Rootless podman without a user namespace.** When the
daemon user's `podman ps` fails because it cannot create its user namespace
(`cannot clone: Permission denied`, `newuidmap`, …; for example under
Ubuntu's `kernel.apparmor_restrict_unprivileged_userns=1`), the area is read
from the store on disk, read-only.

| Aspect | Rule |
|---|---|
| Files | `<graphroot>/<driver>-containers/containers.json` and `<runroot>/<driver>-containers/volatile-containers.json`, for one driver |
| Driver | The `driver` the user's or the system `storage.conf` names; else the first of `overlay`, `vfs`, `btrfs`, `zfs` that has a `-containers` directory. A stale directory of another driver is never read |
| Graphroot | Resolved as containers/storage does: `$XDG_DATA_HOME/containers/storage`, else the system `storage.conf`'s `rootless_storage_path`, else the user's own `storage.conf` `graphroot` |
| Name, image | From the record. The image name comes from podman's metadata, else `<driver>-images/images.json`, else the image id |
| State | `running` when a conmon owned by that user names the full id (`-c` or `--cid`), else `stopped` |
| Ports | None. They are in libpod's sqlite database, not in the store |
| Result | Source `store+procfs`, status `ok`; the note names the cause and the store path. An empty or never-created store is `ok` with zero rows |
| Unreadable store | The original blind spot stays, with why the fallback failed appended to its note |
| Bounds | 16 MiB across all of the store's files together, 5,000 containers, 5,000 images (past that, rows show the image id). Past either of the first two the store yields no rows and the area stays a blind spot whose note says `store larger than the census reads` |

A census running as root uses the same fallback for another user's rootless
podman, when their CLI under `su` fails the same way or there is no podman
CLI at all. It reads their store from the home directory in `/etc/passwd`.
Files there are opened with `O_NOFOLLOW` and must be regular and owned by
that user.

### Restarts, exit status and addresses

What the runtime records of each container's runs — the `containers/state`
facet — is read with the containers, by the same tier, in ONE call per
runtime scope: after the list, `<cli> container inspect --format <template>`
over every id it listed (`docker`, rootful `podman`, another user's podman
as that user through `su`; the shell probe runs the same template), or, on
the API tier, `GET /containers/<id>/json` on the socket the list came from
(the Docker API has no bulk inspect: one request per container, no process).
The template prints only the id, the restart count and policy, the status,
the exit code, the start and finish times and each network's addresses: an
inspect also holds the container's environment, which the template keeps out
of every pipe.

| Field | Read from | Rule |
|---|---|---|
| `restarts` | `RestartCount`; a pod's `restartCount` (kubectl), `metadata.attempt` (crictl) | On every row the inspect answered, `0` included |
| `restart_policy` | `HostConfig.RestartPolicy.Name`; the pod's `spec.restartPolicy` | `""` reads `no`. crictl's list does not carry it |
| `exit_code` | `State.ExitCode`; a pod's `state.terminated`, else `lastState.terminated` | Only where the list's state and the inspect's both say the container is not running (`exited`, `dead`, `stopped`, `restarting`, a pod's `waiting`): between the two calls it may have started again. Never on one that never ran (`created`) |
| `started_at`, `finished_at` | `State.StartedAt`, `State.FinishedAt` (docker's RFC 3339, podman's Go time) | The zero time is absent |
| `networks` | `NetworkSettings.Networks` (`IPAddress`, `GlobalIPv6Address`); a pod's `podIPs` | A pod's network has no name. An address is absent on an exited container or the host network |

Podman restarts a container at once; docker backs off between restarts. So
a crash loop under podman is seen `running` (or `exited`) with a count that
is large and grows, under docker as `restarting` with the last exit status.
One census shows the count; `hauntty changed` (or `--diff`) shows that it
grew, one changed line per container.

What is not read, and how it shows:

| Case | What the rows carry | Blind |
|---|---|---|
| The inspect failed, or some listed ids were not in its answer | Nothing of the facet on those rows | `containers/state` (`error`, `denied`), one source per machine; its note names each scope and how many of how many were not inspected |
| Rows read from a store on disk (`store+procfs`) | Nothing of the facet: it is in libpod's database | none; an absent `restarts` is "not read" to every reader |
| crictl's list | `restarts` only | none; an absent `restart_policy` beside `restarts` is "not read" |
| A census taken before this facet | Nothing of it | none; the same rule |

### Per-container OS and packages

Two fields on a running container's row. They are read from its root
filesystem through `/proc/<pid>/root`, never by exec into the container, so
distroless and scratch images answer too.

| Field | Type | Meaning |
|---|---|---|
| `os` | ContainerOS | `{id, version_id, pkg}` from the image's `etc/os-release` (fallback `usr/lib/os-release`). `id: "unknown"` when the image has none: stated, not omitted. `pkg` is the package database found in the image (`dpkg`, `apk`, `rpm`, `pacman`; absent = none) |
| `packages` | PackageInfo[] | With `--pkg`: each name asked for, as this image has it, from `var/lib/dpkg/status` (and distroless' `var/lib/dpkg/status.d/<pkg>`) or `lib/apk/db/installed`. An rpm image, or one with no database: `status: "unsupported"` |

The container's process is found without a runtime CLI: the lowest pid whose
`/proc/<pid>/cgroup` path names the container id (`libpod-<id>.scope`,
a quadlet's `<unit>.service/libpod-payload-<id>`, `docker-<id>.scope`, `/docker/<id>`, `cri-containerd-<id>.scope`,
`crio-<id>.scope`, `/kubepods/…/<id>`). A `conmon` path is the container's
monitor and never counts. A process in the reader's own mount namespace is
never read.

On a host and in the binary tier, paths are resolved inside the container's
root by the kernel (`openat2` with `RESOLVE_IN_ROOT`; `os.Root` on a kernel
without it). The shell-probe tier, and a non-root census under `sudo -n`,
run the same read as sh. A stopped container has no process, so it gets no
`os`.

Sources: `containers/os` is `ok`, `denied` (a root this identity may not
read) or `detected` (a running container no process was found for). With
`--pkg`, `packages/containers` is `ok` or `unsupported`.

### K8sService

| Field | Type | Meaning |
|---|---|---|
| `namespace`, `name` | string | The Service |
| `type` | string | `"NodePort"`, `"LoadBalancer"`, or `"ClusterIP"` (listed only because it has external IPs) |
| `cluster_ip` | string | The cluster IP (omitted for headless) |
| `external_ips` | string[] | `spec.externalIPs`, then the load balancer's ingress IPs and hostnames (kubectl's `EXTERNAL-IP`), deduplicated |
| `ports` | K8sServicePort[] | One per Service port: `protocol` (`TCP`, `UDP`, `SCTP`), `port`, `node_port` (omitted when none is allocated), `target_port` (number or named port, as declared) |

Area `k8s/services`. It is read with the same kubectl tiers as the pods
(`kubectl get svc -A -o json --request-timeout=5s` with the user's
kubeconfig, else `/etc/kubernetes/admin.conf` as root or under `sudo -n`).
At most 500 Services are listed; the note says when more were cut. The note
counts what was kept: `"2 of 6 service(s) exposed outside the cluster (…)"`.

Only a machine that is a Kubernetes node by the `containers/k8s` rule is
asked. Elsewhere the area is `absent` ("not a Kubernetes node"), so a
workstation whose kubeconfig points at a remote cluster never reports that
cluster's Services as its own. A node with no kubectl or no readable
kubeconfig is `detected`, and a kubectl that fails is `error` or `denied`.
Both are blind spots, because a NodePort answers on every node and the port
census cannot see it. A NodePort is reachable at
`<any node IP>:<node_port>`.

### UnitInfo

| Field | Type | Meaning |
|---|---|---|
| `unit` | string | e.g. `"mariadb.service"` |
| `scope` | string | `"system"` or `"user"` |
| `owner` | string | User scope: whose manager (`systemctl --user -M <owner>@`) |
| `state` | string | `"running"` or `"failed"`. A unit asked for with `--unit` (`named: true`) carries systemd's ActiveState instead (`active`, `inactive`, `failed`, `activating`, `deactivating`), or `absent` (not loaded: no such unit), or `unknown` (the manager did not answer for it) |
| `desc` | string | The unit's description, at most 60 characters |
| `enabled` | string | systemd's UnitFileState (`enabled`, `disabled`, `static`, `masked`, `indirect`, `generated`, …) on every listed unit. Empty when it could not be read; the area's source note says so |
| `named` | bool | Reported because `--unit` asked for it |
| `sub` | string | Named units: systemd's SubState (`running`, `exited`, `dead`, …) |

**What is reported.** Running services that are not stock OS plumbing, in
the system manager and in every user manager that is running
(`user@<uid>.service`: the lingering users and the logged-in ones), plus
every failed unit of any type, stock or not. Another user's manager is read
with `sudo -n` when the census is not root; without it the area is `denied`,
a blind spot.

**The stock filter** is one function, `stockUnit` in
`internal/daemon/inv_units.go`. It drops base-install services: systemd's
own, getty, dbus, cron, sshd, rsyslog, polkit, NetworkManager, snapd,
chrony, qemu-guest-agent, cloud-init and the like; in user managers, desktop
plumbing (pipewire, gvfs, xdg-*, gnome-*, the gpg and ssh agents). Services
that come from an installed package (libvirtd, kubelet, containerd, mariadb,
smbd, rpcbind…) are listed. The source file is the complete list.

**`enabled` and `--unit`.** After listing, each manager is asked once
(`systemctl show -p Id -p LoadState -p ActiveState -p SubState -p
UnitFileState -p Description -- <units…>`) for the enabled state of every
listed unit and for the units named with `--unit` (system units; a bare name
gets `.service`). A named unit appears exactly once, as its `named` row: a
named unit that is running and stock is a row, not a `units_stock` count.
`--summary` counts a named unit as running when `sub` is `running`.

**Other init systems.** The unit census reads systemd. On a machine run by
another init (`os.init` = `openrc`, `sysvinit`, `busybox`) the `units`
source is `unsupported`, a blind spot, because that machine does run
services this census cannot list. With no systemctl and an `unknown` init (a
container whose pid 1 is the workload; darwin) it is `absent`, unless
`--unit` asked for something: then it is `unsupported` too.

In a guest whose hauntty predates the unit collector, the hypervisor runs
the collector over the guest agent
([ADR-0005](adr/0005-staged-binaries.md)); those sources carry the note
"read over the guest agent".

### PortInfo

| Field | Type | Present | Meaning |
|---|---|---|---|
| `proto` | string | always | `"tcp"`, `"tcp6"`, `"udp"`, `"udp6"` |
| `addr` | string | always | Listening address |
| `port` | int | always | Port |
| `uid` | int | always | Socket owner |
| `user` | string | yes | Login name of `uid` from the machine's `/etc/passwd` (then the system lookup), else the number as a string. On darwin, only on rows whose uid was read |
| `pid` | int | when attributed | Own processes always; every process when `sudo -n ss -p` is available. On a shared socket, the highest pid. In a guest read by the shell probe: every process the agent's root can read, from `ss`'s holders (each checked against that fd's link) or from every process's fd links |
| `comm` | string | when `pid` is known | `/proc/<pid>/comm` |
| `unit` | string | when `pid` is known | The systemd unit, from `/proc/<pid>/cgroup` |
| `vm` | string | qemu scopes | The libvirt domain, when the unit is a `machine-qemu…scope` (e.g. a VNC console port) |
| `origin` | string | when `pid` and its cgroup are read | What started the process, from its cgroup (systemd's hierarchy: the v1 `name=systemd` line, else the v2 line). The first rule that matches: a container's cgroup (`libpod-*`, `docker-*.scope`, `crio-*`, `cri-containerd-*`, `kubepods*`, `lxc.payload*`, `docker/<id>`, `lxc/<name>`) `container`; last segment `init.scope` (the system manager, or a user's) `socket`; a `session-*.scope` `session`; under `user@<uid>.service` `user-unit`; any `.service` or `.scope` `unit` (a VM's `machine-qemu…scope` included); else `none`. Absent on darwin |

### `inventory --summary`

Computed by the client from the census above (it works with `--nest`,
`--via-agent`, `--self`): one row per machine, the host and every running or
censused guest, by path (`node02`, `node02/app01`, `node02/app01/inner`).
With `--json` it is one object. Illustrative:

```json
{"machines":[
  {"machine":"node02","kind":"host","censused":true,"containers":3,"containers_total":4,"by_scope":{"docker/system":1,"podman/system":1,"podman/user:svc":1},"vms_running":3,"vms_total":4,"tcp_ports":24},
  {"machine":"node02/app01","kind":"vm","state":"running","censused":true,"via":"session","containers":0,"containers_total":0,"vms_running":0,"vms_total":0,"tcp_ports":3,"blind_spots":["kubernetes/CRI: not enumerated (2 ports)"]},
  {"machine":"node02/db01","kind":"vm","state":"running","censused":false,"containers":0,"containers_total":0,"vms_running":0,"vms_total":0,"tcp_ports":0,"blind_spots":["contents not censused"]}],
 "totals":{"machines":3,"containers":3,"by_scope":{"docker/system":1,"podman/system":1,"podman/user:svc":1},"vms_running":3,"vms_total":4,"tcp_ports":27,"blind_spots":2},
 "complete":false,
 "blind_spots":["node02/app01: kubernetes/CRI: containers present (seen via 2 listening ports), not enumerated by this census — use kubectl or crictl",
                "node02/db01: contents not censused — no session; its guest agent is ready, so 'inventory --via-agent' can reach it"]}
```

| Field | Meaning |
|---|---|
| `machine` | Path: the host's `hostname`, then `/<domain>` per guest level |
| `kind`, `state` | `host` or `vm`; a vm row's libvirt state |
| `censused`, `via` | Whether the machine's contents were read, and how: host rows `daemon` or `staged-binary`, vm rows `session` or `guest-agent`. The zero counts of an uncensused row mean "not seen", not "none" |
| `containers`, `containers_total` | Running containers; all containers |
| `infra` | Running pod infra (pause) containers, excluded from `containers` and `by_scope`. They are recognised by the pause image or podman's `<podid12>-infra` name; the census itself has no flag for them. Omitted when 0; also in `totals` |
| `by_scope` | Running containers keyed `runtime/scope[:owner]`: `podman/system` (rootful), `podman/user:<owner>` (rootless), `docker/system`, `containerd/k8s`, … The session user's own rootless rows are keyed with that user's name: the client fills in the `owner` the collectors leave blank for their own identity |
| `vms_running`, `vms_total` | Libvirt domains on that machine. A stopped guest is counted here and gets no row |
| `tcp_ports` | Distinct listening TCP port numbers (tcp and tcp6 on one port count once) |
| `units`, `units_failed` | Running non-stock services (system and user managers); failed units. Also in `totals`. |
| `blind_spots` (row) | Condensed: the "what", before ` — `. The full sentences are in the top-level list |
| `complete` | `false` when any blind spot exists anywhere |
| `blind_spots` (top) | `<machine>: <full sentence>`, always an array |

**Censuses without the Kubernetes collector.** When a machine has listening
ports whose unit or scope contains `cri-containerd-` or `kubepods`, and its
census has no `containers/k8s` source, the summary adds the blind spot
`kubernetes/CRI: containers present (seen via N listening ports), not
enumerated by this census — use kubectl or crictl`, and `complete` is
`false`.

### OSInfo

Read from artifacts (files, directories, `/proc`), never by executing
anything. A package manager is not run to learn that it exists.

| Field | Type | Meaning |
|---|---|---|
| `id` | string | os-release `ID` (`/etc/os-release`, else `/usr/lib/os-release`), lower-cased: `ubuntu`, `debian`, `rhel`, `rocky`, `alpine`, … (`macos` on darwin) |
| `version_id` | string | os-release `VERSION_ID` |
| `pretty` | string | os-release `PRETTY_NAME` |
| `kernel` | string | `uname -r` |
| `arch` | string | `uname -m` |
| `init` | string | `systemd` (`/run/systemd/system` exists, or pid 1 is systemd), `openrc` (pid 1 `openrc-init`, or an `init` or `busybox` pid 1 beside `/sbin/openrc`), `busybox`, `sysvinit` (pid 1 `init` with `/etc/inittab` or `/etc/init.d`), `unknown`, `launchd` (darwin). Always present |
| `pkg` | string | `dpkg`, `rpm`, `apk`, `pacman` or `""`. The manager of the os-release family when its database is here (`/var/lib/dpkg/status`, `/var/lib/rpm` or `/usr/lib/sysimage/rpm`, `/lib/apk/db/installed`, `/var/lib/pacman/local`), else the first database found, else the first of `dpkg-query`, `rpm`, `apk`, `pacman` on PATH. Always present |

### PackageInfo

Requested with `--pkg` (`facet_pkgs`).

| Field | Type | Meaning |
|---|---|---|
| `name` | string | As asked (exact names only; no patterns) |
| `version` | string | Installed version; several installed instances (rpm kernels) comma-joined. Absent when not installed |
| `manager` | string | `dpkg`, `rpm`, `apk`, `pacman` |
| `status` | string | `installed`, `absent`, or `unsupported` (per-container rows only: the image's package database is not plain text, as with rpm, or it has none) |

How each manager named by `os.pkg` is read:

| Manager | Read with |
|---|---|
| dpkg | `dpkg-query -W -f '${Package}\t${binary:Package}\t${Version}\t${db:Status-Abbrev}\n'`. Installed = the second letter of the status is `i`; a package in state `rc` is absent |
| rpm | `rpm -q --qf '%{NAME}\t%{VERSION}-%{RELEASE}\n'` |
| apk | The database file itself, `/lib/apk/db/installed` (source `apk-db`); nothing is run |
| pacman | `pacman -Q` |

Source area `packages`: `ok`; `error` (the manager's tool failed: no rows,
never "all absent"); or `unsupported` (no known manager: no rows, a blind
spot).

### KernelBrief

Requested with `--kernel` (`facet_kernel`).

The short form of the
[`kernel` report](json-output.md#kernel---json-result-schema) for this
machine: this boot, priority `err` and worse.

| Field | Type | Meaning |
|---|---|---|
| `errors` | int | Matching lines the kernel logged (`total − injected` of the kernel report) |
| `injected` | int | Of the matching lines, those a process wrote to `/dev/kmsg` (omitted when 0) |
| `ring_wrapped` | bool | The kernel ring buffer no longer holds this boot's start |
| `groups` | object[] | The largest groups, at most 5: `msg` (the normalized pattern, with `<pci>`, `<hex>`, `<n>`; stable across censuses), `count`, `prio`, `userspace_injected` |
| `groups_truncated` | int | Groups not listed |

Source area `kernel` (`journal`, `sudo-journal`, `dmesg`, `sudo-dmesg`). A
log that could not be read is `status: error` and no `kernel` object: a
blind spot, never `errors: 0`.

### MachineHealth

Requested with `--health` (`facet_health`). Design:
[ADR-0008](adr/0008-health-and-host-first-gpu-census.md).

Read from `/proc` with no extra round trip: in-process on a host and in the
binary tier (source `procfs`), and by a few `/proc` reads at the end of the
shell probe's one script in the shell tier (source `shell`). Both go through
one parser.

| Field | Type | Meaning |
|---|---|---|
| `uptime_s` | number | `/proc/uptime` |
| `load` | number[3] | 1, 5 and 15 minute load averages |
| `cpus` | int | Online CPUs (the `cpuN` lines of `/proc/stat`) |
| `psi` | object | `{cpu, mem, io}`: PSI `some avg10`, percent. Absent when the kernel exposes no PSI: the flat line then says `psi=n/a` and no pressure flag can be raised |
| `mem_avail_kb`, `mem_total_kb` | int | `MemAvailable`, `MemTotal` |
| `swap_used_kb`, `swap_total_kb` | int | Omitted when no swap is configured |
| `steal_pct` | number | CPU time stolen between two `/proc/stat` samples at least a second apart: the first as the census (or the probe script) starts, the second as it ends. Absent when it could not be sampled |
| `flags` | string[] | Always present; empty = `ok`. `psi-cpu` (> 25), `psi-mem` (> 5), `psi-io` (> 10), `load-high` (`load[0]/cpus` > 2), `mem-low` (available < 10 % of total), `swap-used` (> 10 % of swap), `steal-high` (> 10 %) |

### GPUCard

Requested with `--health` (`facet_health`). Design:
[ADR-0008](adr/0008-health-and-host-first-gpu-census.md).

The GPU census starts from the host. Step 1 lists the cards from sysfs
(`/sys/bus/pci/devices/*` with class `0x03xxxx`), so a card is listed
whatever driver holds it. Step 2 places it. Step 3 reads telemetry where the
card can be read from this machine. Nothing is invoked to discover anything;
`nvidia-smi` is only the fallback for telemetry and runs only when its
binary exists.

| Field | Type | Meaning |
|---|---|---|
| `pci` | string | PCI address on this machine, `0000:01:00.0` |
| `vendor`, `device` | string | PCI ids, hex (`10de` = NVIDIA) |
| `name` | string | The driver's name for the card. It is read from the driver, or, for a card no driver on this machine holds, taken from a card with the same PCI vendor:device id that one does hold. Absent when neither |
| `driver` | string | The bound kernel driver (`nvidia`, `vfio-pci`, `nouveau`, …) or `none` |
| `iommu_group` | string | When the IOMMU is on |
| `placement` | string | See the table below. Always present; empty for a card with no driver on a machine that is not a hypervisor (a guest), where nothing places it |
| `reserved_for` | string[] | Shut-off domains whose configuration names this card |
| `telemetry` | string | Why `info` is absent; see the table below. Empty when `info` was read |
| `source` | string | `nvml` or `nvidia-smi`, when `info` was read |
| `info` | [GPUInfo](protocol.md#gpuinfo) | The object the `health` op reports for a GPU (`throttle_mask`, `throttle_mask_read` and `mig[]` included). A reading the driver did not give is absent, never 0; utilization of a card in MIG mode is absent with `info.util_note` |
| `reasons` | string[] | `info.throttle_mask` decoded against the bits nvml.h defines (`gpu-idle`, `app-clocks`, `sw-power-cap`, `hw-slowdown`, `sync-boost`, `sw-thermal`, `hw-thermal`, `hw-power-brake`, `display-clocks`). Every other bit stays raw (`0x400`); it is never named by guess |
| `mig` | [GPUInstance](protocol.md#gpuinstance)[] | `{index, profile, mem_used_mib, mem_total_mib, gpu_instance_id, compute_instance_id, uuid}` per MIG instance; the ids and the UUID when the source gives them |
| `vgpus` | GPUMdev[] | `{uuid, type, domain}` per mediated device; `domain` is empty when no domain holds it |
| `procs` | string[] | Who computes on the card, each process mapped through its cgroup: container name, `vm:<domain>`, unit, else process name |
| `flags` | string[] | Always present; empty = `ok`. See the table below |

`placement`:

| Value | Meaning |
|---|---|
| `host` | A host driver holds the card |
| `host+mig` | MIG mode is on (`mig[]`) |
| `vgpu` | Mediated devices are carved from it (`vgpus[]`) |
| `vm:<domain>` | A running domain's `<hostdev>` names this address |
| `unbound` | No host driver and no running domain |

`telemetry`:

| Value | Meaning |
|---|---|
| `in-guest` | The reading is under the guest's path |
| `in-guest (not readable: <why>)` | It should be there and is not. Also a blind spot: `gpu <pci>: held by vm:<domain> — telemetry (not readable: …)` |
| `in-guest (not asked: outside --vm-match)` | The guest that holds the card is out of scope |
| `unavailable` | No driver on this machine answers for the card |
| `unsupported` | Not an NVIDIA card |

`flags`:

| Flag | Raised when |
|---|---|
| `gpu-throttled` | The throttle mask intersects `gpu_throttle_mask`: software power cap, hardware slowdown, software or hardware thermal slowdown, power brake. Idle, application clocks, sync boost and display clocks are named in `reasons` and never raise a flag; neither does a bit with no name |
| `gpu-hot` | Temperature within 10 °C of the slowdown threshold |
| `gpu-capped` | Power limit below the default limit |
| `gpu-power-max` | Draw above 95 % of the limit |
| `gpu-clock-low` | SM clock below 80 % of its maximum, only when utilization is above 50 %. Never when utilization is not reported (`util=n/a`, a card in MIG mode): unknown is not judged |
| `gpu-link-degraded` | PCIe generation or width below the maximum, only when utilization is above 50 %. Never when utilization is not reported |
| `gpu-ecc` | Uncorrected ECC errors, or a row remap pending or failed |

**Placement** reads libvirt's own domain XML over the RPC socket: every
domain's `<hostdev>`, whole PCI devices and mediated devices. It reads
configuration only; no guest is touched. It covers every domain whatever
`--vm-match` says, because where a card is, is a fact of the host.

**Guests.** Only a running guest that holds a card, whole or as a vGPU, is
asked about GPUs, and only if it is in scope. The binary tier gets
`--health` (other guests get `--health --no-gpu`). The shell tier's script
gets a `gpu.pci` section (the guest's own sysfs) and, only when the guest
has `nvidia-smi`, a `gpu.smi` section. `--health` is passed to a guest's
hauntty only when it is the asking build itself, checked by digest, not by
version number. A guest holding any other build is censused by the
shell-probe tier, which answers `--health` ([Guest tiers](#guest-tiers)).

**Source area `gpus`** (`sysfs`, or `shell` in the shell tier). `absent`: no
display-class device. `error`: the NVIDIA driver holds a card and neither
NVML nor nvidia-smi answered, or libvirt is there and could not be asked
which domains hold a card (placement incomplete). Both `error` cases are
blind spots.

Verification: [ADR-0008](adr/0008-health-and-host-first-gpu-census.md) says
which of these paths have run against real hardware.

### Guest GPU facts and the resident inventory

With `--health`, on a hypervisor, every `vm` line says whether the domain
has a GPU and which, without a guest being entered and without joining the
`gpu` lines by hand:

```
node01 vm app01 state=running vcpu=8 mem_mib=32768 … guest_has_gpu=yes guest_gpu_type=nvidia-558
node01 vm db01 state=running vcpu=2 mem_mib=4096 … guest_has_gpu=no
node01 vm gw01 state="shut off" vcpu=2 mem_mib=2048 … guest_has_gpu=yes guest_gpu_type="NVIDIA RTX PRO 6000"
```

They are facts of the domain's **definition**, read from libvirt (the
`<hostdev>` elements of its XML) and matched against the display-class
devices of the host:

| Field | Value |
|---|---|
| `guest_has_gpu` | `yes`: the definition passes a display-class card of this host whole (`<hostdev type='pci'>`), or a mediated device that a card of this host lists (`<hostdev type='mdev'>`). `no`: the definition was read and names neither. A passed-through device that is not a display card (a NIC) is `no`. **Absent: not read**, see below |
| `guest_gpu_type` | Only with `yes`. One entry per device, sorted, repeated when the domain holds two of a kind. A whole card: the name its driver gives it, or the name a card of this host with the same vendor:device id has; otherwise `<vendor>:<device>` (`10de:2bb5`). A different id is never lent a name. A mediated device: the type the host reports for it (`nvidia-558`) |

A shut-off domain whose definition names a card is `yes`: `state=` says
whether it runs, and the card's own line shows it under `reserved_for=`.
The facts say what the definition gives the domain, not what the guest's
driver made of it; for that, the guest's own `gpu` lines.

**Not read is never `no`.** The field is absent, and the domain is in
neither side of an answer, when: the census was taken without `--health`
or by a tier that does not read definitions;
libvirt would not give the domain's definition; the definition names more
than 64 host devices; or it names a mediated device that no card of this
host lists (it may be a GPU's or another device's: the domain is `yes` only
if another of its devices settles it). When some definition could not be
read, the source `vms/gpu` is `error` with a note that counts them, which
makes it a blind spot. `ask 'vm guest_has_gpu=yes'` and `ask 'vm
guest_has_gpu=no'` count over the domains that were read and name the
others (`unread (vms/gpu): …`); `--by-fact` counts `vm guest_has_gpu=no`
over the same domains, so an unread domain is not in its `except:` list.
Asked only to group (`vm by guest_has_gpu`), the unread domains are a group
of their own, `guest_has_gpu=""`.

**The resident inventory.** A daemon started with `--resident-inventory`
(off unless asked; [what it reads unasked](security-model.md#the-resident-inventory))
keeps each domain's host devices in memory, read from libvirt once per
interval. A census on that daemon then takes a domain's devices from memory
instead of reading its definition, when the held value is younger than one
hour **and** the domain's libvirt id and state, which every census reads
live, are the ones the value was read under. Otherwise the census reads the
definition itself, as a daemon without the inventory always does. The facts
are computed the same way from either, against the host's devices as this
census lists them, so a value from memory is the value a live read gives
unless the definition changed in between without the domain's id or state
changing (a device attached to the persistent definition of a running
domain shows when the inventory next reads that domain: every ten minutes
while its passes succeed, and never later than the hour).
What came from memory is stated:

```json
{"area":"vms/gpu","source":"libvirt-ro","status":"ok","age_s":42,
 "note":"7 of 9 domain definitions served from the resident inventory"}
```

`age_s` is the age of the oldest value served; without it, everything was
read for this census. The domain list, each domain's state and the host's
cards are read live on every call, with or without the inventory. The
memory holds at most 500 domains; the ones past that are read by each
census, and answered like the others.

### HealthThresholds

Present in every `--health` census, so a reader does not need
this document to interpret a flag. The values are constants in
`internal/daemon/inv_health.go`.

| Key | Value |
|---|---|
| `psi_cpu`, `psi_mem`, `psi_io` | 25, 5, 10 |
| `load_per_cpu` | 2 |
| `mem_avail_pct`, `swap_used_pct`, `steal_pct` | 10, 10, 10 |
| `gpu_hot_margin_c` | 10 |
| `gpu_power_max_pct` | 95 |
| `gpu_busy_util_pct` | 50 |
| `gpu_clock_low_pct` | 80 |
| `gpu_throttle_mask` | `"0xec"` |
| `gpu_throttle_informational` | `"0x113"` |

## Guest scope and guest fan-out

Design: [ADR-0006](adr/0006-scoped-guest-census.md).

Every verb that works over the guests of a hypervisor takes two flags:
`--vm-match <glob>[,<glob>…]` (which guests) and `--guest-parallel N|auto`
(how many at once).

### `--vm-match`

Globs are `path.Match` patterns on the libvirt domain name (the whole name;
`*`, `?`, `[a-z]`). A domain is in scope when any glob matches. Whitespace
and control characters are refused. The canonical form is sorted and
deduplicated.

| Verb | Effect | Where the filter is enforced |
|---|---|---|
| `guest ls` | Only matching domains are listed | Client: it narrows the daemon's list. `vm_match` is also sent, so a daemon that knows it probes only those |
| `guest deploy` | The matching running guests (alone, or narrowing `--all`); `--vm` is unchanged | Client: it resolves the set from `guest-list`, then sends one `guest-deploy {vm}` per guest. `all_vms` beside `vm_match` is never sent |
| `exec`, `kernel`, `wait --until` with `--each … --guests` | Only matching guests are swept | Client: it narrows each hypervisor's guest list before anything runs |
| `inventory` (`--via-agent`, `--guests`, or alone) | Only matching domains are `vm` rows, probed and nested, and, with `--deploy`, written to | In-process: the staged or `--self` run of this build filters the domain list before any agent RPC |

**A filter never widens.** A daemon older than the client may ignore request
fields it does not know, so:

- Everything above is enforced by the client's own code. The `vm_match`
  request field only lets a daemon that knows it skip work.
- A filtered census that could only be taken by a daemon's own `inventory`
  op is asked of that daemon only if it knows the filter
  ([compatibility](protocol.md#compatibility-with-an-older-daemon)), or is
  the client's own build. Otherwise the call is refused before the op is sent, with
  `error_code: "vm_match_unenforceable"`. The cases: `--no-staged`,
  `-s <host>`, a session the daemon's list did not confirm, a daemon too old
  to stage through, a staged run that failed.
- Every filtered census is checked on the way back. It must echo exactly the
  globs asked for in `vm_match`; otherwise the census is discarded with
  `error_code: "vm_match_not_applied"`.

**What is reported.** In the census JSON: `vm_match` and `vms_filtered`. In
the flat view: `vms_filtered=` in the header (summed over hosts) and on each
filtered hypervisor's machine line. The saved census's `reach=` carries
`+match=<globs>`, so `--diff` never compares a scoped census with an
unscoped one. Sweeps carry `vm_match` and `vms_filtered` in `summary`, and
`vms_filtered` per `coverage` row. A hypervisor where nothing matched has
`coverage[].note: "no domain matches <globs> (<n> domain(s) exist)"`.

**Zero matches** is `error_code: "vm_match_no_match"`. The message names the
globs and, per hypervisor, how many domains exist (or `no libvirt on this
host`). A sweep raises it before any session or guest runs the command. A
census raises it after the read-only census came back with no matching
domain on any host; nothing is saved. Under `--each`, one hypervisor with a
match is enough.

### `--guest-parallel N|auto`

Guests in flight per hypervisor, per call. The default is `auto`; the
environment variable `HAUNTTY_GUEST_PARALLEL` sets the default when the flag
is absent. `N` is 1–128. Any other value is refused (`usage`), never
clamped.

**auto** is the hypervisor's CPU count clamped to 4–64. Where the fan-out
runs on the hypervisor (the staged or `--self` census; the daemon's
`guest-list`, `guest-deploy` and `inventory`) it is `runtime.NumCPU()`. A
client-side sweep asks the hypervisor once (`health.num_cpu`) and falls back
to 16 when it cannot tell.

**Connections.** libvirtd serves 5 requests at a time per client connection
(`max_client_requests`). A fan-out that shares a libvirt connection (nested
census, `guest-list`, `guest-deploy`) therefore opens a pool of ⌈N/5⌉
connections on the same socket and never puts more than 5 guests on one. A
connection that cannot be opened narrows the pool; `guest_parallel` then
reports what the pool carried. A client-side sweep sends one daemon request
per guest, each on its own libvirt connection in the daemon.

**Pressure guard.** It is always on. During a fan-out the hypervisor's PSI
is sampled about once a second (`/proc/pressure/cpu` and
`/proc/pressure/memory`, `some avg10`), the first sample before any guest
starts. It is read in-process on the hypervisor, or through the `health` op
for a client-side sweep. When cpu is above 25 or memory above 5, the
in-flight limit is halved (floor 2, never above the limit asked for). Each
quiet second grows it by one, back to the limit. Guests in flight are never
interrupted. The guard does not watch I/O pressure. On a host with no PSI
the guard is off and says so.

**Older daemons.** A daemon that does not know `guest_parallel` runs a
constant 5 guests in flight when it serves `guest-list`, `guest-deploy` with
`all_vms`, or its own `inventory`.

The fan-out is reported wherever one ran: in the census (`InventoryInfo`,
per hypervisor), in `summary` and each `coverage` row of `exec`, `kernel`
and `wait` with `--each --guests`, and in `fanout` on `guest-list` and
`guest-deploy` responses.

| Field | Meaning |
|---|---|
| `guest_parallel` | The in-flight limit used |
| `guest_parallel_min` | The lowest the guard took it to (= `guest_parallel` when never throttled) |
| `throttled` | Seconds spent below the limit. Present, `0` included, whenever `guest_parallel` is |
| `pressure_guard` | `"off: …"` when the hypervisor's PSI could not be read; absent = on |

A `summary`, and the flat header, roll several hypervisors up as the worst
case: the lowest limit, the lowest minimum, the longest throttle.

### `inventory --guests` and `--deploy`

`--guests` is `--nest --via-agent`.

**`--deploy`** (only with `--guests` or `--via-agent`). For each in-scope
running guest whose agent has exec and file I/O, and whose hauntty is
absent, untrusted or an older build, the census first places its own build
at `/tmp/hauntty-agent`, then takes the guest's census. The mechanics are
those of `guest-deploy`: 64 KiB chunks, temp-then-rename, sha256-guarded,
arch-checked. From a staged run the bytes are the staged binary itself. A
guest holding a newer release is left alone. `vms[].deployed: true` marks
each guest written to, and the flat header counts them (`deployed=<n>`).

**Without `--deploy`:**

- A guest with no hauntty is censused by the `shell-probe` tier
  ([Guest tiers](#guest-tiers)). Nothing is written.
- A guest whose hauntty is older than this build is censused by that binary
  only when it can answer everything asked.
- An older binary that would have to leave a facet unasked (`--health`,
  `--kernel`, `--pkg`, `--unit`) is bypassed: the `shell-probe` tier
  answers, and `nest_info` says so. That is not a blind spot.
- Where the script is not allowed (`--guest-tier guest-binary`) or does not
  answer, the older binary is used with the flags it knows, never one it
  does not. `nest_note` names the facets not asked, which is a blind spot
  on that guest.

With `--depth` above 1, a filter travels down the cascade to a guest binary
that knows `--vm-match`. Through one that does not, the cascade does not
happen.

Search order inside a guest: `/tmp/hauntty-agent` (deploy's), `/tmp/hauntty`
(`connect`'s), `/usr/local/bin/hauntty` (a path an image can embed), then
`command -v hauntty`. A candidate of the asking build wins wherever it is,
then the first trusted one ([GuestBin](protocol.md#guestbin)).

`-t` defaults to 60 s, to 5 minutes with `--via-agent`, and to 10 minutes
with `--deploy`.

### Guest tiers

Design: [ADR-0007](adr/0007-census-without-a-guest-binary.md).

How a guest's census is taken over its agent. Per guest the first tier that
applies answers, and `vms[].nested_tier` (flat `tier=`) says which.

| Tier | Applies when | What runs in the guest | Writes |
|---|---|---|---|
| `guest-binary` | The agent honours guest-exec, and a trusted hauntty is in the guest (or `--deploy` placed one) that can answer everything asked: this build, or an older one asked no facet beyond what it knows | That hauntty: `inventory --self --json`, under the guest-binary trust rule | A root-private temporary copy of the binary, which is what runs and is removed afterwards. With `--deploy`, the binary itself |
| `shell-probe` | Guest-exec, and no trusted hauntty that can answer everything asked. The default for a guest without hauntty | One read-only POSIX sh script, `/bin/sh -c`, as root | Nothing: no temp file, no redirection to a path |
| `agent-info` | The agent answers but refuses guest-exec | Nothing. The agent's own `guest-get-osinfo`, `guest-get-host-name` and `guest-network-get-interfaces`, each only if `guest-info` lists it as enabled | Nothing |

An older guest binary that would have to skip a facet is bypassed
(`nest_info`) when `shell-probe` is allowed, and is the last resort if the
script does not answer. `--guest-tier T[,T]` (`nest_tiers` on the wire)
restricts the list.

**`shell-probe`.** `hauntty inventory --probe-script [--kernel --pkg …
--unit …]` prints the script. It collects text and nothing else. The
hypervisor side parses that text with the binary tier's own parsers into the
same `InventoryInfo`, with every source `shell`. The script reads `/proc`
and `/etc`, and runs the following, each only where its binary is on PATH:

- `ss -Htlnupe`, for the listening sockets;
- `systemctl list-units` and `systemctl show`;
- `docker ps` (only when a socket or a root dockerd exists);
- `podman ps` (another user's rootless podman: as that user, through `su`);
- after each list that names containers, one `container inspect` of the
  same runtime over every id it listed, with the census template (sections
  `ctr.docker.state`, `ctr.podman.state`, `ctr.rootless.state <uid>`);
- `dpkg-query -W`, `rpm -q` or `pacman -Q` (apk: its database file is read);
- the kernel query's shell form.

Each command runs under `timeout 20` where the guest has `timeout`. The
reply is framed:

```
#HAUNTTY-PROBE 1      first line (#HAUNTTY-PROBE-FAILED <why>: a tool the script needs is missing)
#S <section> [arg]    …   #E <section>
 <data line>          always behind one space, so guest text cannot forge a marker
!<stderr line>        up to 3 lines of a failed command's stderr
#R <rc>               the section command's exit status
#T <n>                the section had n lines and was cut at its cap
#END                  last line
```

A census narrowed by a question sends only the sections of the parts asked
(the machine facts always; [A narrowed collection](#a-narrowed-collection)).

The `ports` section has two forms, and the source says which ran
(`note="via ss"` or `"via procfs"`):

```
Q <a line of ss -Htlnupe>   ss on PATH, and its listing usable: every line carries exactly one ino:, and some a pid=
N <proto> <hexaddr:port> <uid> <inode>   otherwise: a listening row of /proc/net/{tcp,tcp6,udp,udp6}
W ss                        ss was on PATH and its listing was not used (no -H, no process, a line it did not write)
S <inode> <pid>             a process that holds the socket: for Q, each pid,fd ss names, kept only when that fd's link IS the socket; for N, from every process's fd links
P <pid> <comm>              its command name
G <pid> <cgroup line>       its cgroup: unit= and origin=
```

Text a process chose (its name, its cgroup path) stands on an `ss` line,
so nothing on it is believed alone: a holder counts only when its fd link
is the socket, the socket's inode is the line's one `ino:` token, its uid
the token right before. Both forms end in the same rows and the same
holders, and give the same listeners.

A reply without its first or last line (cut at the guest reply bound,
3 MiB − 64 KiB, or not a reply at all) is refused whole. The guest is then a blind
spot, `vm X: contents not censused — shell probe: …`, never a partial
census. A section cut at its cap, or a command that failed or timed out, is
`error` for its area, with no rows.

Where the tier itself is the limit, the census says so and names `--deploy`:

- a runtime socket with no CLI in the guest (the script does not speak the
  runtime API);
- a rootless podman store that only reading the store on disk would answer;
- a guest that is itself a hypervisor (`vms: detected`; `--depth` does not
  descend through this tier).

**`agent-info`.** `nested` then holds `hostname` and
`os{id, version_id, pretty, kernel, arch}` only, with no sources.
`vms[].ips` is filled when it was empty. The guest stays incomplete, with
the blind spot `vm X: contents not censused — <the agent's detail>; machine
facts only, from the agent's own queries (…)`. In the flat view:
`<path> machine censused=false complete=false via=guest-agent
tier=agent-info os=… kernel=…`.

## The census by fact: `inventory --by-fact`

A view over the [flat entries](#inventory---flat--format-v1), live, with
`--each`, or `--from <saved census>`: one line per distinct fact, with the
machines that have it. A fact is a flat line without its machine and without
what only that machine has. The probing and the saved census are unchanged:
every guest is visited, the `.json` and `.flat` files hold every line, and
`--diff` still compares full records.

It is the default view of a census of three or more machines that is given
no view flag. `--tree`, `--flat`, `--summary`, `--json` and `--diff` choose
explicitly; a census of one or two machines defaults to the tree.

```
# hauntty census by-fact v1 taken=<RFC3339> machines=<N> complete=<bool> read=<R> unread=<U> facts=<lines> saved=<path|-> reach=<r> [the flat header's scope and fan-out fields]
# <level>: read=<n> unread=<n> [domains=<n>]            only when the census has more than one level
<n>/<of> <fact>                                          on every machine of the level
<n>/<of> <fact>   on: <machine> <machine> …             on half of them or fewer
<n>/<of> <fact>   except: <machine> …                   on more than half: the minority
<n>      blind [<area>] <note>   on: <machine> …        a blind spot: no denominator
```

The grammar is specified in [census-contract.md](census-contract.md), §2.2:
levels, how a flat line becomes a fact (the by-fact column of §3 and §4),
the `*(n)` fold of five or more facts that differ in one field, the order of
lines, and the three rules that keep the text short (folded machine lists, a
per-machine summary for a level of fewer than three machines, a cap of 20 on
the facts every machine shares). `--all` turns the last two off;
`--full-names` writes every machine path out. None of the three applies to
`--json`.

`--by-fact --json` prints full machine names and every fact:

```
{taken, saved, reach, machines, complete, read, unread, facts,
 levels:[{depth, level, read, unread, domains,
          facts:[{count, of, fact, blind, on[], except[]}]}]}
```

Schema: [schema/by-fact-v1.schema.json](schema/by-fact-v1.schema.json)
(`hauntty inventory --schema by-fact`).

## Answers: the class table, agreements, `--ask`

All client-side, computed from the census as assembled: no
daemon or wire change, and a census saved by an older release gains the
derived facts when this build renders it. The authoritative text is the
generated [census data contract](census-contract.md) (`hauntty inventory
--contract`): §4 for the kinds, §8 onwards for what follows.

### Derived facts and "not read"

```
<path> count ctr=<n> ctr.system=<n> ctr.user=<n> ctr.k8s=<n> port.tcp=<n> unit.failed=<n> [kerr=<n>] vm=<n> [ctr.restarted=<n>]
<path> port <tcp|udp>/<port> <process> addrs=… unit=… user=… ctr=<name[,name]> [owner=<user>] [origin=<unit|user-unit|container|socket|session|none>]
```

`count` is written for every machine that was READ (never for
`censused=false`), after its `machine` line; a field whose part of the census
could not be read on that machine (a `blind` line over its containers, ports,
units or domains), or that its census was not asked to collect (its machine
line's `collected=` does not name it), is left out, never written as 0.
`ctr=` names the container(s) of the same machine that are up (running or
paused) and publish the port — protocol, host port (a range covers every port in it) and address
must agree; absent = no container publishes it, on a machine whose census
read the containers (a `collected=` without `containers` says nothing about
it). `ctr.restarted` counts the containers, in any state and pod infra
excluded, whose restart count is above zero or that are `restarting` now: what
one census can show of a crash loop (whether it still grows is the next
census, through `hauntty changed`). It is left out where any container of the
machine has no `restarts=`, or a `blind` line covers `containers/state`.

A `ctr` line's `bind=` is computed from its `ports=` the way a port line's is
from its `addrs=`: the class of each host address a port is published on
(`any` for `0.0.0.0`, `::` and none; `lo`; `addr`). It is never written on a
line; it is asked: `ctr bind=any`, `ctr image=*redis* bind=any`. It describes
what is published now, so it is absent on a container that is not up
(running or paused): podman prints the configured mapping in `ports=` for an
exited or created container too, and nothing listens behind it. The same
rule decides a port line's `ctr=`, so `ctr image=*redis* bind=any` and `port
tcp/6379 bind=any` name the same machines. For the same reason `ip=` is
written only while a container is up (a runtime may keep a stopped one's
last address), while `net=` is the configured attachment, which a stopped
container keeps (`ctr state=running net=<name>` for the networks in use now).

"Not read" is a third state, per machine and per part of the census. A
machine on which a fact a query needs was not read (a `blind` line over that
part, a part its `collected=` does not name, or a facet the census collected and this machine lacks: no `kerr=` on
its machine line, no line for the asked package, no `health` line) is in an
answer only when a line it did report matches; otherwise it is in neither
side of the answer, out of its denominator, and named (`not_read` below; the
text says `unread (<part>): <n> <machines>`). A hypervisor whose domain list
was denied is in `unread_above` of every answer about guests.

A query needs only the parts its kind and keys read. A `blind` line over a
part covers what is read through it, and a `blind` line over a facet of a
part leaves the part's own lines read:

| part | read by |
|---|---|
| `containers` | `ctr`, `count ctr=`, `port … ctr=` / `owner=` |
| `containers/os` | `ctr os=` / `pkg=` (also unread where `containers` is) |
| `vms/gpu` | `vm guest_has_gpu=` / `guest_gpu_type=`, per domain: unread on a domain whose `vm` line has no `guest_has_gpu=` |
| `containers/state` | `ctr restarts=` / `restart=` / `exit=` / `ip=` / `net=`, `count ctr.restarted=` (also unread where `containers` is, and on a machine with a `ctr` line that has no `restarts=` — for the other keys no `restart=`: a census older than these fields, rows read from a store, crictl's list) |
| `packages` | `pkg` lines of the machine itself (every `pkg` query but one that names a container: `ctr=*`, `ctr=<name>`, `scope=…`) |
| `packages/containers` | `pkg` lines of its containers (every `pkg` query but one with `ctr=`; also unread where `containers/os` is) |
| `bmc` | `bmc`, `hw`, `fw`: unread on every machine with no saved BMC report joined to it ([BMC reports in answers](#bmc-reports-in-answers)) |

So a machine whose containers' OS was not read (`blind containers/os`) is
counted by `count ctr>=3` and `ctr by image`, and is `unread
(packages/containers)` for `pkg openssl version<3` when no line of it
matches.

### BMC reports in answers

**Experimental**: validated against one server's BMC; other vendors' Redfish may read differently.

`hauntty bmc` keeps each read it makes (`~/.hauntty/bmc/<address>/<UTC>.json`,
the newest 20 of each BMC; `--no-save` skips it). `hauntty ask` joins the
newest report of every BMC to a machine of the census, and the report's
facts become three kinds on that machine's path:

| kind | one line per | keys |
|---|---|---|
| `bmc <address>` | joined report | `read_at`, `complete`, `join` (`mac` or `uuid`), `redfish`, `secure_boot`, `cred_bootstrap`, `oem_unreadable`, `blind`, `clock_skew_s` |
| `hw <part> <name>` | part the BMC reports (a CPU, a memory slot, a drive, a fan, a sensor, an account…) | `state`, `health`, `mfr`, `model`, `serial`, `pn`, `fw`, `reading`, `units`, `blank` |
| `fw <component>` | firmware version the BMC reports | `version`, `source`, `updateable` |

The [census data contract](census-contract.md) §4 has every key and value.

- **The join is by the hardware, never by a name.** A report goes to the
  root machine whose `hw_uuid` is the system UUID the BMC reports, or whose
  `nic_macs` include a MAC the BMC reports for the host's NICs (a host NIC's
  `mac` or `permanent_mac`, a network port's or network function's `mac`).
  A report that matches two machines, or a machine that two reports match,
  is joined to none, and a note says so. A root machine whose census carries
  neither `nic_macs` nor `hw_uuid` is named in a note: no report can be
  joined to it.
- **It is made at answer time, in the client.** Nothing is added to the
  saved census, no BMC is read during `ask`, and no BMC account is needed.
  The notes go to stderr as `hauntty: note: …` lines.
- **Root machines only.** A guest has no BMC of its own and carries no
  `bmc`, `hw` or `fw` line.
- **No report joined is not "none".** A machine with no report joined is
  `unread (bmc)` on every `bmc`, `hw` and `fw` answer: out of the
  denominator and named. Read its BMC with `hauntty bmc`, then ask again.
- **An answer is as old as the report** (`bmc read_at=`): `hw … reading=` is
  the reading when the BMC was read, not now.
- **A census without the identity is collected again.** A saved census
  taken by a build that did not record `nic_macs` or `hw_uuid` does not
  answer a `bmc`, `hw` or `fw` question; the census is taken again.
- `fw … version` compares in plain version order (digits as numbers), and
  the answer's note says so: check a boundary case by hand.
- Text from a report is what a BMC served: untrusted, quoted on flat lines
  and escaped in answers like any census value.

### The text of `--ask`: v1 and v2

The script and human profiles, and `--all` in every profile, print `ask
v1`: each answer's header with `total=<facts> on <machines>`, a total line
above the lines of a split answer, `<count>/<of> <kind> <the whole fact>`
lines, the most machines first (capped at 30 lines: the 15 commonest and
the 15 rarest), and an `unread:` block under each answer.

The agent profile prints `ask v2` (contract §8.2), the same answers:

```
# hauntty census ask v2 taken=… machines=62 complete=false saved=… reach=… asks=2 lines=… bytes=…
[u1] unread 4, not checked (say so) — agent=absent: hv1/vm-009 hv2/vm-055; agent=no-exec: hv1/vm-014 hv2/vm-041
# [a1] ctr state!=running   18 of 56 read [u1]
[a1.1] 1 worker-2 image=registry.test/worker:1.0.3 state=exited   on: hv2/vm-060
[a1.2] 17 migrate image=registry.test/migrate:3 state=exited   on: hv1/vm-{003,012,016,018,020,024,028,030} hv2/vm-{032,036,040,042,044,048,052,054,057}
# [a2] ctr by state   29 of 56 read [u1]
[a2.1] 11 state=running   on: hv1/vm-{004,006,008,015,021,027} hv2/vm-{033,039,045,051,056}
[a2.2] 18 state=exited,running   on: hv1/vm-{003,012,016,018,020,024,028,030} hv2/vm-{032,036,040,042,044,048,052,054,057,060}
```

- the machines not read are named once per call, grouped by why (the front
  door's reason, or the domain's `agent=` on its hypervisor), and every
  question line names that block;
- the question line says how many machines match, of how many; there is no
  total line and no `total=`;
- a line states the thing's identity and the keys the question names
  (`askLeanKeys` in `internal/census/askv2.go`), without the kind word,
  `/<of>` or `facts=`; every key the question names is on every line, an
  address the by-fact view leaves out included; `by <key>` writes
  `<key>=<value>` and the other keys named, or the set of values a machine
  has when no other key is named and that is shorter;
- a `blind` answer is grouped by cause, and a machine not read at all is on
  the `[u]` line only: it is in neither its lines nor its denominator (`<n>
  of <read> read`), whatever the area asked and whether a line matched
  (`--json` keeps the v1 count, in which such a machine is blind);
- lists fold runs of numbers into ranges and names without a number by their
  first word;
- the rarest lines come first, every line is printed, and over the output
  budget the commonest lines lose their lists first, each saying `(names:
  --json)`; the lines with the fewest machines of the call never lose
  theirs. A budget too small for the lines even then (only an artificial
  `HAUNTTY_OUTPUT_BUDGET` gets there) is said in a `# note:` before the
  answers, and the output's own bound cuts the lines past it at the end.

What a lean line leaves out (a container's scope, ports and owner; a
listener's unit, container and origin; which containers a blind spot did not
read) is in `--all` and `--json`, or in an answer to a question that names
the key. A handle records the lines as printed, so `{{a1.2}}` is the second
line of the text the caller read.

### JSON of `--ask`

Schema: `hauntty inventory --schema ask`
([docs/schema/ask-v1.schema.json](schema/ask-v1.schema.json)).

```json
{"taken":"2026-12-01T09:00:00Z","saved":"…/20261201T090000.000Z.flat","reach":"nest+agent+kernel",
 "machines":63,"complete":false,
 "asks":[
  {"handle":"a1","query":"not port tcp/22","level":"guests","read":58,"unread":["hv1/vm-009","hv2/vm-055"],
   "unread_above":["hv9"],
   "not_read":[{"area":"ports","machines":["hv1/vm-014"]}],
   "answers":[{"fact":"not port tcp/22","count":2,"of":57,"machines":["hv1/vm-008","hv2/vm-046"]}]},
  {"handle":"a2","query":"ctr by image","level":"guests","read":58,"unread":[…],
   "answers":[{"fact":"ctr image=registry.test/front:2.1 scope=podman/system name=front state=running lines=19",
               "count":19,"of":58,"lines":19,"machines":[…]}]},
  {"query":"port 4444","read_as":"port */4444","level":"guests","read":58,"unread":[…],"answers":[…],
   "notes":["\"4444\" was read as \"*/4444\": …"]},
  {"query":"unit ssh","level":"guests","read":58,"unread":[…],"answers":[],
   "error":"\"ssh\" is in no unit line as written, …","try":"unit ssh.service"}]}
```

- `machines` of an answer is ALWAYS the machines that state it — never "all
  but" — with full names; the text view likewise always prints `on:`.
- `handle` names the answer (on a saved census): `hauntty fill` writes
  `{{a1}}` out. Handles are unique among a user's censuses, and each
  resolves against the census that printed it (an index,
  `~/.hauntty/census/handles.json`, says which); the sidecar
  `<census>.handles` records each handle's query, level, and the cut it was
  printed with (the targets of an `ask`, an agreement's allowed lines).
- `unread` are the machines of the level that were not read: in no answer,
  in either direction. `unread_above`: unread machines above the level (what
  is under them is unknown). `not_read`: read machines whose part of the
  census this query is about was not read. `domains` replaces the read count
  for a `vm` query.
- `total` (when the answer is split into several facts) is the query as a
  whole with all its machines. `lines` (with `by`) is the matching lines.
- `error` + `try`: the query was NOT answered because a token is not written
  the way the census writes it; exit status 2, the other queries answered.
- A query that cannot be read — an unknown kind or key, a value that starts
  with an operator character (`user==root`), an ordering operator with no
  value, a placeholder copied from the digest (`<n>`, `*(5)`) — or that asks
  about a facet or a part the census does not hold is answered by its
  refusal, in its place: `error`, and as they apply `valid`, `try`, `run`
  (the whole command to run instead) and `see` (`hauntty ask --keys`), with
  `level` empty. The other queries are answered; exit status 2. When every
  query of the call is refused, exit status 2 before any probe; with
  `--json` one object `{"state":"error","error_code":"ask_invalid","error","hint"}`.
- Every field an answer line prints is a key of its kind: `bind=` (computed
  from `addrs`) can be asked (`port bind=any`, `port by bind`), and so can a
  `ctr` line's `bind=`, computed from its `ports=` (`ctr bind=any`) and
  absent on a container that is not up (running or paused): what is
  published now, not what is configured.
- A number field compared with `!=` and a number needs a value: where it is
  absent (not read, or a status a container does not have) `ctr exit!=0` and
  `count ctr.restarted!=0` do not match. `key=` asks for the absence.
  `hauntty ask --keys` prints every kind and its keys.
- `version=` compares by the package manager's rules (dpkg and rpm in Go;
  anything else in plain version order, and the answer says so).

### A narrowed collection

`hauntty ask <targets> '<query>' …` takes a full census of the targets the
first time a caller asks about them (saved: it answers the same targets,
or part of them, again while fresh, and is the caller's baseline for
`hauntty changed`; an answer about part of it says `from=<its targets>` in
the header and names nothing outside the part), and
otherwise collects (`source=collected`) only the parts the questions are
about: `containers`, `containers/os` (each running container's OS and the
asked packages in it, read with the containers), `ports`, `units`, `vms`,
and the facets (`--pkg`, `--unit`, `--kernel`, `--health`) the questions
imply. The daemon's census op has no selector and none is added: a narrowed
collection runs this build's own collectors in the caller's session —
`inventory --self --collect <parts>`, the staged run of
[ADR-0005](adr/0005-staged-binaries.md). A daemon of this very build, or a
rebuild of its commit, carries that run whatever its version string looks
like (a build stamped from a tree with no tag is a bare commit). Where no
host could be narrowed (the staged run refused or failed: an unstamped dev
client, a daemon too old to carry it), the census is taken in full and
says `collected=full`, as a first look does, and one line on stderr says
why: `hauntty: collected in full on <hosts>, not narrowed to <parts>
(<reason>)`.

The guests are narrowed too. The shell-probe script holds only the sections
of the parts asked (the machine facts always); a guest-side hauntty that is
this very build is passed `--collect`, and any other takes the whole census,
which is then cut to the parts asked. A question about `vm` lines alone
needs only the hypervisor's domain list: no guest is entered, and each
running guest's `vm` line says why (`note="not entered: …"`). A `vm` answer
reads every listed domain, a shut-off one too.

A host that is not itself a target (only its guests are) reads only its
domain list, which reaching the guests needs anyway, and with `--health`
its GPUs, which say which guest holds a card: the staged run is told so
with `--host-list-only`, and the host's machine line says `collected=vms`.
With the host among the targets it reads the parts asked.

| A question about | Collects |
|---|---|
| `port` | `ports`, `vms` with guests; `containers` too only with `ctr=` or `owner=` (without them the port lines carry no `ctr=`, and the machine's `collected=` says the containers were not read) |
| `ctr` | `containers` (its restart counts, policies, exit statuses, addresses and networks with it: `containers/state` is no part of its own); `containers/os` too with `os=` or `pkg=` |
| `pkg` | the packages facet; `containers` and `containers/os` when it can match a container's line (anything but `ctr=`) |
| `unit` | `units`, and `--unit` for a unit named exactly |
| `kerr`, `health`, `gpu` | only the facet (`--kernel`, `--health`) |
| `vm` | `vms`: no guest is entered |
| `bmc`, `hw`, `fw` | only the machines' hardware identity, which every census records: the smallest part (`vms`) stands for it; the answer comes from the saved BMC reports |
| `count <key>` | the part of each key |
| `machine`, `blind`, `svc`, `count` with no key | everything (the census is full) |

Every machine of such a census records the parts in `collected` (the flat
machine line's `collected=`), the header says `collected=<parts>` (or
`full`), and `reach=` says `+collect=<parts>`. A part a machine's census
did not collect is not read there: an answer about it names that machine
unread for that part (never in either side of the answer), its `count` line
has no key of it, and a totals line sums no part that no machine read —
never a 0 for what nobody looked at.
The collection is saved and recorded as the caller's: it answers a later
question about the same targets only when it holds every part that question
needs — a question about another part collects again, never answers 0 from
a census that did not read it — and it is never a baseline, nor the newest
census `--from last` and `fill` without targets read. `--diff` never takes
it as a baseline (its `reach=` differs). The collections of `run --change
--verify` are not saved. `--collect` is refused anywhere but the staged
`--self` run.

### The grouped diff

`inventory --diff` — additions to the object of
[`inventory --diff [FILE]`](#inventory---diff-file): `readability[]`
(`{"machine","now":"unreadable"|"readable","why","facts"}` — machines one of
the two censuses did not read, and parts of a machine one side could not
read: their lines are in none of `added` / `removed` / `changed`),
`groups[]` (`{"sign":"+"|"-"|"~","change","count","machines"}` — the same
changes, one entry per distinct change) and `summary.unreadable`,
`summary.readable`, `summary.volatile_skipped` (changes of fields that move
by themselves — `health` / `gpu` `flags`, `vm cur_mib`, `kerr count`,
`machine kerr` — left out unless `--volatile`). An explicit baseline that
collected other facets than this census is compared without the lines of a
facet only one of them holds, and the diff says so. The text of a census of
three or more machines is grouped; `--flat` beside `--diff` prints one line
per machine and change.

### The class table and agreements

`inventory --by-class` (schema `--schema by-class`) writes every machine once:
per kind, the distinct value sets that occur, each defined once with a code,
then one row per combination with its machines. A part not read on a machine
is the value `(not read)`. `--agree FILE` (default
`~/.hauntty/agreements/default`) holds rules in the `--ask` grammar — `allow`,
`every`, `no` — judged at one level; the digest opens with the verdict, and
the class table leaves allowed values out of its definitions (`allowed=<n>
agreement=<name>` in its header). A judging rule about a facet the census
did not collect is refused; a rule is "not judged" on a machine whose part
it is about was not read. `--agree-init` writes a starting file of
commented-out proposals; none is in force until the operator uncomments it.

## The census data contract

The flat format, the by-fact format and the two `--json`
outputs are a contract: versioned (`v1` in the header), generated from one
registry (`internal/census/contract.go`) and tested. The definition is
[census-contract.md](census-contract.md), which `hauntty inventory
--contract` prints from the running build; the JSON Schemas are
[schema/census-v1.schema.json](schema/census-v1.schema.json) and
[schema/by-fact-v1.schema.json](schema/by-fact-v1.schema.json). How the
registry, the generated document and the tests that hold them together were
built is [ADR-0009](adr/0009-census-data-contract.md) §3.

## The census as lines: `--flat`, saved censuses, `--diff`, `--from`, `--each`

These are all computed by the client from the census above (through a
staged run where the daemon is older; [ADR-0005](adr/0005-staged-binaries.md)).

### `inventory --flat` — format v1

One line per entity for the whole tree: the host, then each running or
censused guest, depth first by domain name.

```
# hauntty census flat v1 taken=<RFC3339> machines=<N> complete=<bool> saved=<path|-> reach=<r> […]
<path> <kind> <positional…> key=value…
```

[census-contract.md](census-contract.md) specifies the format: the grammar
and quoting (§2.1), the header and totals (§2.3), and every kind with its
fields (§4): `machine`, `health`, `gpu`, `gpu-mig`, `vm`, `ctr`, `svc`,
`port`, `unit`, `pkg`, `kerr`, `blind`. The view carries no pids, no status
strings such as "Up 3 hours", and no per-row timestamps. Two censuses of an
unchanged fleet differ only in the fields the contract marks volatile, and
`--diff` never compares those.

What the contract does not say:

- **`reach`** is omitted when unknown (a `--from` of a file without it). The
  `--each` JSON carries it as `reach`.
- **A `port` line** folds duplicate sockets (`SO_REUSEPORT`) into one line.
  Find a listener with `grep ' port tcp/6379 '`.
- **A `ctr` line** under cri-dockerd: a pod container listed by both Docker
  and the CRI appears once, as k8s.
- **A `gpu` line** that moves from the host into a guest is one `~` line in
  a diff (`placement: host → vm:app01; driver: nvidia → vfio-pci; …`),
  because the card's identity is its PCI address, not its name.
- **A repeated identity** (two listeners on one address) is numbered in line
  order.
- **Under `--each`**, a target whose census failed is listed under its host
  label.

**Compatibility within v1.** Format v1 only grows: a later build adds kinds
and fields, never renames or removes one. A file written by an older build
still parses, with the kinds and fields it predates absent. The parser skips
a line of a kind the build does not know and keeps a field it does not
know.

### Saved censuses

Every census the client takes (`-s` or `--each`; not `--self`, not `--from`)
is written to:

```
~/.hauntty/census/<label>/<UTC yyyymmddThhmmss.mmmZ>.json   # the census: InventoryInfo (-s) or the --each object
~/.hauntty/census/<label>/<same>.flat                        # its flat view; the header's saved= is this path
```

- `label` is the `-s` ref (or `$HAUNTTY_SID`), or the `--each` refs sorted
  and joined with `+`. It is lower-cased and reduced to `[a-z0-9._+-]`:
  anything else becomes `-`, and leading dots are dropped.
- Directories are `0700`, files `0600`, written temp-then-rename.
- The newest 50 per label are kept. Pruning touches only files named like a
  census.
- `--no-save` opts out.
- Where the census went is the flat header's `saved=`. In the other views it
  is a `# census saved: <path>.flat …` line: first on stdout for the text
  tree, on stderr with `--json` and `--summary`, so stdout stays parseable.

### `inventory --diff [FILE]`

Takes a fresh census, then compares its flat view with FILE (a census
`.json` or a `.flat`).

**Default baseline.** The newest saved census of the same label and the same
`reach`, chosen before the fresh one is saved. The filter and the facets are
part of `reach`: a `--nest --via-agent` census compared with a host-only one
would report every guest's contents as added, and one scoped with
`--vm-match` compared with an unscoped one would report every other guest as
removed. When only censuses of another reach exist, the call names the
newest one and how deep it looked, to pass as FILE.

A `.json` baseline is re-rendered by the running build, so a change in the
renderer never reads as a change in the fleet. `--flat` beside `--diff` is
accepted and changes nothing.

```
# hauntty census diff v1 baseline=<file> baseline_taken=<t> taken=<t> saved=<new .flat>
- <removed line>
+ <added line>
~ <old line> => <field>: <old> → <new>; <field>: <old> → <new>     ("-" = absent)
-- N added, M removed, K changed
```

Lines are matched by identity: `<path> <kind>` plus the tokens and fields
the contract classes as identity (§3 and §4 of
[census-contract.md](census-contract.md)). A listener that moves to another
unit is therefore a `-` and a `+`, not a `~`. A `blind` line is identity in
full.

With `--json` (illustrative):

```json
{"baseline":"…/20260115T074834.187Z.json","baseline_taken":"2026-01-15T07:48:31Z","taken":"2026-01-15T07:52:10Z",
 "saved":"…/20260115T075212.004Z.flat",
 "added":["node03 port tcp/8080 caddy addrs=0.0.0.0 unit=caddy.service"],
 "removed":[],
 "changed":[{"key":"node03 ctr podman/system redis","from":{"state":"running"},"to":{"state":"exited"}}],
 "summary":{"added":1,"removed":0,"changed":1}}
```

`from` and `to` hold only the changed fields (`""` = absent).

**A baseline without the machine facts.** On a machine whose baseline line
names no `os=`, the first appearance of `os`, `kernel`, `init`, `pkg`, `tier`,
`user`, `enabled` and `cur_mib` is not reported as a change: the census
gained fields, the machine did not change. The diff says so (`# the baseline
was saved without machine facts on N machine(s): …`; `note` in JSON). Between two censuses
that both have the fields, they are compared like any other.

**A container's state read on one side only.** A `ctr` line whose
`restarts=` is on one side and not the other (a baseline older than the
field, a row read from a store, a scope that could not be inspected) has
its `restarts`, `restart`, `exit`, `ip` and `net` left out of the
comparison; one whose `restart=` is on one side only (crictl's list against
kubectl's) has all of them but `restarts` left out. Between two censuses
that read them, a restart count that grew is one `~` line per container
(`=> restarts: 673 → 802`). `ip` moves by itself (a restarted container may
get another address): it is reported only with `--volatile`.

**The guest GPU fields read on one side only.** A `vm` line whose
`guest_has_gpu=` is on one side and not the other (one census taken without
`--health`, a definition libvirt would not give) has `guest_has_gpu` and
`guest_gpu_type` left out of the comparison. Between two censuses that read
them, a domain that gained or lost a GPU is one `~` line.

**No baseline.** The call says so (`# no saved census for "<label>" …`;
in JSON, empty lists and a `note`) and the fresh census becomes the
baseline.

`--from NEW --diff OLD` compares two files offline.

### `inventory --from FILE`

Renders a saved census (a `.json` of either shape, or a `.flat` through its
sibling `.json`) in any view (tree, `--json`, `--summary`, `--flat`,
`--by-fact`) with no session and no probe. A file that cannot be read or
parsed as a census is `error_code: "census_unreadable"`; so is an unreadable
`--diff` baseline.

### `inventory --each A,B` — fleet census

Refs are session SIDs or names, resolved like `exec --each`:
`host_ref_rejected` for a host ref, before anything runs; an unknown or
ambiguous ref is its own error row.

Hosts are censused in parallel, each exactly as `-s` would: a staged binary
on an older daemon, and `--nest`, `--via-agent`, `--guests`, `--vm-match`,
`--deploy` and the facets per host. A target whose census failed is an
`errors[]` row with `error_code: "census_failed"`, unless a more specific
code applies. A second session on a machine already censused (same socket,
or same machine-id and hostname) is not censused twice: it is listed under
`covered`.

`--flat` is one header and every machine's lines. `--summary` merges the
per-host rows and totals. `--json` is (illustrative):

```json
{"taken_at":"2026-01-15T07:48:31Z",
 "reach":"host",
 "machines":[{…InventoryInfo of node02, guests nested…},{…node03…}],
 "errors":[{"target":"node01","error_code":"session_unreachable","error":"…","hint":"…"}],
 "covered":[{"hypervisor":"node02","session":"y-node02","covered_by":"x-node02"}],
 "summary":{"targets":3,"censused":2,"failed":1,"machines":9,"blind_spots":2,"complete":false}}
```

`summary.machines` and `summary.blind_spots` count what `--flat` lists
(hosts and guests; `blind` lines). `complete` is true only with no blind
spot and no failed target. The exit status is 1 when a target could not be
censused.
