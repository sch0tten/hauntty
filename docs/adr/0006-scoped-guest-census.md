# ADR-0006: Scoped, bounded guest census in one call

| | |
|---|---|
| Status | Implemented |
| Decided | 2026-12-01 |
| Amended | By [ADR-0007](0007-census-without-a-guest-binary.md): a guest with no hauntty is censused by a read-only script and is no longer a blind spot, so `--deploy` is an optimisation (§3); the per-container `os` left open in §4 is built. |
| | By [ADR-0008](0008-health-and-host-first-gpu-census.md): `--health` is one more facet that travels to guests, gated differently from the others (§5). |
| Verified | [validation.md](../validation.md#guest-census-and-staged-runs). Unit tests cover the rest against fakes: a fake libvirt-connection opener, injected PSI readings, and fake daemons that ignore the new fields as an older daemon does. |

Changes [ADR-0002](0002-footprint-inventory.md): the census gains machine facts, asked-for facets
and a new source status, `unsupported`. Changes [ADR-0003](0003-guest-agent-transport.md): "a
census never writes" becomes "a census never writes unless `--deploy` is given", and the guest
fan-out is no longer five guests on one connection. Changes
[ADR-0005](0005-staged-binaries.md): the staged run is where a guest filter is enforced, and the
reason a filtered census is refused when no staged run can happen.

## Context

An LLM agent driving an earlier build answered questions about a fleet of guests on two
hypervisors ([validation.md](../validation.md)), with no credentials for any guest. It answered
them, but it worked around hauntty more than through it. Four gaps caused that:

- a guest fan-out could not be scoped to a set of domains, so the agent looped per guest;
- the nested census returned nothing until hauntty had been deployed into each guest by hand;
- the census lacked the listener's user, a unit's enabled state, package versions and kernel
  errors, so the agent wrote its own per-guest probe;
- memory showed the configured maximum, not the balloon's current size.

## Decision

Every question of those runs is answerable from one call:

    hauntty inventory --each A,B --guests --vm-match 'qa-*' --deploy \
        --kernel --pkg openssl --unit metrics-agent.service --flat

Every earlier invariant holds: detect by artifact and never invoke a CLI that might install
itself; every probe records its source and status; guest files move in 64 KiB chunks; no libvirt
call uses the blocking timeout; a guest binary runs only under the trust rule
(`internal/daemon/guest_trust.go`).

### 1. Guest scope: `--vm-match <glob>[,<glob>…]`

Globs (`path.Match`) on the libvirt domain name. A domain is in scope when any glob matches.

| Verb | Effect |
|---|---|
| `guest ls` | lists only matching domains |
| `guest deploy` | `--vm-match` selects the targets (alone, or narrowing `--all`); `--vm` is unchanged |
| `exec`, `kernel`, `wait --until` with `--each … --guests` | sweep only matching guests |
| `inventory` with `--via-agent` or `--guests` | only matching domains are `vm` rows, probed and nested |

**A filter must never widen silently.** The design is built around this rule. An older daemon
ignores request fields it does not know. A filter sent to one would come back as "every
guest", and for a write (`guest deploy`, `inventory --deploy`) that is a write into guests nobody
named. So the filter is enforced where this build's code runs, never by trusting the answering
daemon:

- **Sweeps and `guest ls`.** The client narrows the daemon's guest list itself
  (`filterGuests` in `internal/cli/guestscope.go`), always. `vm_match` is also sent, so a daemon
  that knows it probes only the guests in scope. That is an optimisation, not the enforcement.
- **`guest deploy`.** The client resolves the set from `guest-list` and sends one explicit
  `guest-deploy {vm}` per guest. `all_vms` beside `vm_match` is never sent. A daemon that knows the
  filter and does receive both narrows `all_vms`, so a current daemon cannot be the one that
  widens, but no client relies on it.
- **The census.** It is filtered in-process by the staged or `--self` run (ADR-0005), which is
  this client's build. The domain list is narrowed in `gatherVMs` before any agent call, and the
  nesting loop checks the scope again because it is the loop that reaches into guests. When the
  census can only be taken by a daemon's own `inventory` op (`--no-staged`, `-s <host>`, a
  session the daemon's list did not confirm, a daemon too old to stage through, a staged run that
  failed), it is asked of that daemon only if the daemon knows the filter, or is the client's own
  build (`daemonHasScopedCensus`). Otherwise the call is refused before the op is sent
  (`vm_match_unenforceable`).
- **A second check.** A filtered census must echo exactly the globs asked for (`vm_match` in the
  result). With no echo the census is discarded (`vm_match_not_applied`). Whatever a version
  string claimed, code that does not know the filter cannot produce the echo.
- **Down a cascade** (`--depth` above 1). The filter travels to a guest binary that knows
  `--vm-match`. Through a guest binary that does not, the cascade does not happen (an older
  binary would nest every guest of its own) and the guest's note says so.

**A filtered census says that it is filtered.** JSON carries `vm_match` and `vms_filtered`
(domains left out). The flat header and the hypervisor's machine line carry `vms_filtered=` (the
header sums a fleet). The saved census's `reach=` carries `+match=<globs>`, so `--diff` only
compares like with like. Sweep coverage counts the matching domains; `all_running_guests` means
all matching running guests.

**Zero matches is an error** (`vm_match_no_match`) that names the globs and how many domains
exist per hypervisor. For a sweep the guests are resolved before the verb runs anything, so a
mistyped glob stops `exec --each … --guests` everywhere instead of running on the hosts only. For
a census the error is raised after the census, when no host had a matching domain: the staged run
on each host cannot know what the other hosts matched. Nothing was written (no match, no deploy)
and nothing is saved. With `--each`, one hypervisor with a match is enough, and the others say
`vms_filtered=<all>`.

`guest ls --json` and `guest deploy --json` keep their array shape; scope and fan-out numbers go
to stderr. Wrapping the arrays would break every existing consumer.

### 2. Guest parallelism: `--guest-parallel N|auto`

Before this decision the bounds were constants: 5 guests at a time in the daemon (`guest ls`,
`guest deploy --all`, the nested census) and 4 in client sweeps. Callers who wanted more wrapped
hauntty in `xargs -P 16` to `-P 24`. An earlier draft of this decision had a fixed default of 8,
capped at 32, on one libvirt connection; the sweep below replaced it before release.

A sweep of one `hauntty guest exec` per guest, on one hypervisor with guest-exec in every
guest, was run at several bounds. Up to about the host's core
count, more guests in flight finished the sweep sooner; beyond it, they only raised the host's
CPU pressure. The memory the sweep took from the host was the same at every bound (the guests
it touched hold ballooned and KSM-shared pages): the memory risk is the per-guest footprint
times the guest count, not the concurrency. libvirtd on that host ran its defaults:
`max_client_requests = 5` per connection, `max_workers = 20`.

Decisions:

- **One knob on every guest fan-out.** `--guest-parallel N|auto`, default `auto`, environment
  variable `HAUNTTY_GUEST_PARALLEL`. It means guests in flight per hypervisor per call. An
  explicit N is 1 to 128; a value outside that range is refused, never clamped.
- **`auto`** is the hypervisor's CPU count clamped to 4–64. In-process (a staged or `--self`
  census, daemon ops) that is `runtime.NumCPU()`. A client-side sweep asks the hypervisor once
  (`num_cpu` of the `health` op, in the round trip that takes the first pressure reading) and
  falls back to 16 when it cannot tell.
- **Connections.** libvirtd serves at most 5 requests per client connection by default, so N in
  flight on one connection is a fiction; that is also why the old constant 5 was a ceiling.
  Wherever one connection was shared (nested census, `guest-list`, `guest-deploy`) the fan-out
  runs over a pool of ⌈N/5⌉ connections on the same socket, never more than 5 guests on one
  (`virtPool` in `internal/daemon/guest_scope.go`). The pool is sized for the smaller of N and
  the guests to visit. A connection that cannot be opened narrows the pool, and the reported
  limit is what the pool carried.
- **A pressure guard that is always on.** During a fan-out the hypervisor's PSI is sampled about
  once a second (`/proc/pressure/cpu` and `/proc/pressure/memory`, `some avg10`; in-process where
  the code runs on the hypervisor, through the `health` op for client sweeps). The first sample
  is taken before any guest starts. When CPU pressure is above 25 or memory pressure above 5, the
  in-flight limit is halved (floor 2). Each quiet second raises it by one, back to the limit. A
  fan-out must not be able to push a hypervisor into pressure for its other tenants. On a host
  without PSI the guard is off, and the result says so (`pressure_guard=off`).
  `GuestLimiter.Tick` is the whole guard, separate from the clock, so tests drive it with
  injected readings.
- **Older daemons keep their constant.** Requests that a daemon without `guest_parallel` serves
  itself still run 5 at a time; that cannot be changed from the client. A current daemon asked by
  an older client (no `guest_parallel` field) uses `auto`.
- **Reported.** `--json` and the flat header carry `guest_parallel` (the limit used),
  `guest_parallel_min` (the lowest the guard took it to) and `throttled` (seconds below the
  limit), so a slow census explains itself. Over a fleet the flat header states the worst case
  (lowest limit, lowest minimum, longest throttle); per-hypervisor numbers are in `--json`.

### 3. A guest census in one call

- `inventory --guests` is `--nest --via-agent` (the word `exec`, `kernel` and `wait` use).
- **`--deploy`** (only with `--via-agent` or `--guests`): for each in-scope running guest with
  guest-exec and `guest-file-*` whose hauntty is absent, untrusted or older, deploy this build to
  `/tmp/hauntty-agent` first, with the existing `guest deploy` mechanics, then take its census.
  It is opt-in because it is the one write. From a staged run the source is the staged binary
  itself. A guest holding a newer release is never downgraded. The binary is read once per
  census, not once per guest in flight.
- **Which guests were written to is reported**: `vms[].deployed` in JSON and `deployed=<n>` in
  the flat header. It is not a field of the `vm` line: it is true once and gone at the next
  census, and in a line that `--diff` compares it would report a change that is not one.
- **`-t` defaults to 10 minutes with `--deploy`** (5 with `--via-agent`): a first deploy moves
  about 9 MiB into every guest in scope.
- **Without `--deploy`**, as decided here: a guest with no hauntty kept a `nest_note` naming
  `--deploy`, and a guest whose hauntty is an older build was censused with the flags that build
  knows, with a `nest_note` naming the facets that were not asked for (a blind spot on that
  guest, `vm X: census incomplete — …`). ADR-0007 changed both cases: a read-only script answers
  instead.
- **A flag is never passed to a guest binary that predates it** (`guestKnowsScopedCensus`: this
  build by digest, or a release that knows the flags; an unreadable version is not assumed new).
- `/usr/local/bin/hauntty` is the path for a binary built into the image. It is searched after
  the two `/tmp` destinations and trusted when owned by root (the trust rule, unchanged). A
  binary whose digest is current wins over an older one wherever it is.
- **Tiers.** A hypervisor does not own its guests' images, so "a hauntty is in the guest" is one
  way to census a guest, not a precondition. The nested census is a list of tiers tried in order
  per guest (`guestTiers` in `internal/daemon/inv_nest.go`); the first that answers is named on
  the guest (`nested_tier`, flat `tier=` on the guest's machine line). The first tier is
  `guest-binary`. ADR-0007 adds the others, with no change to the fan-out, the scope or the
  visibility rollup. `--deploy` stays the only step that writes.

### 4. Machine facts

`InventoryInfo.os` is `{id, version_id, pretty, kernel, arch, init, pkg}`, all read from
artifacts.

- `init`: `systemd`, `openrc`, `sysvinit`, `busybox` or `unknown`, from `/run/systemd/system`,
  `/proc/1/comm`, `/sbin/openrc`, the link target of `/sbin/init` and `/etc/inittab`. Nothing is
  invoked. macOS reports `launchd`.
- `pkg`: `dpkg`, `rpm`, `apk`, `pacman` or empty. It is the manager of the os-release family
  when its database is on disk, else the first database found, else the first known binary on
  `PATH`. The manager is never run to detect it.
- Flat, on the machine line: `os=ubuntu-24.04 kernel=6.8.0-88-generic init=systemd pkg=dpkg`.
- **Collectors dispatch on these facts** and record `unsupported`, a new source status, where a
  flavour has no collector: units on a machine run by OpenRC, sysvinit or busybox init, and
  packages on a machine with no known manager. `unsupported` is a blind spot. Such a machine
  used to read `absent` ("not a systemd machine") with a complete census, although it runs
  services the census cannot list. An `unknown` init with no `systemctl` stays `absent` (a
  container whose pid 1 is the workload runs no services to miss), unless `--unit` asked.
- Per-container `os` (from `/proc/<pid>/root/etc/os-release`) was left optional here.
  ADR-0007 §3 builds it, with per-container packages.

### 5. Census facets

- **Ports**: `user`, the login name of `uid` from the machine's passwd file, else the number.
- **Units**: `enabled` (systemd's `UnitFileState`) on every listed unit, read with one
  `systemctl show` per manager. `--unit <name>[,…]` always reports those system units, whatever
  they are doing: `state=active|inactive|failed|absent` and `enabled=…`. A named row carries
  systemd's ActiveState where the default rows say `running` or `failed`; JSON marks it
  `named: true` and adds `sub`. A named unit is listed once, as that row.
- **Packages**: `--pkg <name>[,…]` gives `packages[]` of `{name, version, manager, status}`.
  Names are exact and match `^[a-z0-9][a-z0-9+._:-]*$`. The query is `dpkg-query`, `rpm -q`, the
  apk database file or `pacman -Q`, chosen by `os.pkg`. A package that is not installed has
  `status=absent` on its flat line.
- **Kernel**: `--kernel` embeds a brief of the kernel report (`KernelSelf`: this boot, priority
  err and worse): `kernel{errors, ring_wrapped, groups[≤5]{msg,count,prio,userspace_injected}}`.
  Flat: `kerr=N` on the machine line (with `kring=wrapped` when the ring buffer wrapped) and one
  `kerr` line per group.
  - `kernel.errors` counts what the kernel logged (`total − injected` of the kernel report),
    with `injected` beside it. A count that included lines a process wrote to `/dev/kmsg` would
    put `kerr=1` on a machine whose only "kernel error" was written by a process.
  - `kernel.groups[].msg` is the normalized pattern, not a sample line. It is the identity of the
    `kerr` line, and a sample carries numbers that change between censuses.
- Facet flags travel down the nest only to guest binaries that know them (§3).
- The `reach=` of a saved census names the facets and the filter.
- `--flat` stays format v1 and round-trips through `ParseFlat`. Files saved by older builds
  still load.
- **The first `--diff` after an upgrade does not report the new fields.** Against a baseline
  machine line with no `os=`, the first appearance of `os`, `kernel`, `init`, `pkg`, `tier`,
  `user`, `enabled` or `cur_mib` is not a change, and the diff says what it did not compare.
  Otherwise every port and unit line of an unchanged fleet would be marked changed, once.
- **A census taken by an older daemon's own op** (no staged run possible) and asked for facets
  or `--deploy` is returned with a blind spot naming what that daemon did not collect. A filter
  is different: it is refused (§1).

### 6. Current memory

`cur_mib` is the balloon's actual size (libvirt `virDomainInfo.memory`). It stands beside
`mem_mib` on `guest ls` and on census `vm` rows. The flat line prints `cur_mib=` only when it
differs from `mem_mib`.

## Consequences

- The census questions of those runs take one call. Nothing is left that `xargs -P` around
  hauntty would do better.
- [security model](../security-model.md) changes: a census can write `/tmp/hauntty-agent` into guests
  when asked, and `--vm-match` is a scope control whose enforcement is described there.
- Under `auto` a hypervisor census opens up to 13 libvirt connections for the duration of a
  fan-out (64 in flight at most), and 26 at an explicit 128.
- Client-side sweeps poll the daemon's `health` op once a second for PSI. That op also gathers
  GPU telemetry. In-process NVML makes it cheap; a host that only has `nvidia-smi` pays a fork
  per sample (samples never overlap).
- Against an older daemon a filtered sweep is correct but not faster to list: that daemon's
  `guest-list` still probes every guest, 5 at a time. The staged census has no such
  cost.

## Open

Each is an entry in [ROADMAP.md](../../ROADMAP.md), under Guests or Census.

- A pressure-only request for the fan-out guard, so that sampling does not gather GPU telemetry.
- `guest ls --json` and `guest deploy --json` as objects that carry scope and fan-out numbers.
