# hauntty census data contract — v1

<!-- generated from the registry in internal/census/contract.go. Do not edit: change the registry, then
     go test ./internal/census ./internal/cli -run 'TestContract|TestSchemas|TestGolden' -update -->

What the machine-readable outputs of `hauntty inventory` contain, so that an agent or a script can
rely on them without exploring first. This document ships in the binary: `hauntty inventory --contract`
prints the contract of the build you are running.

## 1. Scope

Three outputs are under contract:

| output | first line | asked with |
|---|---|---|
| flat | `# hauntty census flat v1 …` | `--flat` (and every saved `.flat` file) |
| by-fact | `# hauntty census by-fact v1 …` | `--by-fact`; the default view of a census of 3 or more machines |
| ask | `# hauntty census ask v1 …` | `--ask '<query>'` (§8): answers computed from the flat lines, in the by-fact grammar |
| JSON | an object | `--json` (the census), `--by-fact --json` (the by-fact view), `--ask … --json` (the answers) — schemas: `hauntty inventory --schema [census\|by-fact\|ask]` |

The tree (`--tree`, the default for one or two machines) and `--summary` are for people and are
outside the contract. `--diff` prints flat lines behind `+ `, `- ` and `~ ` (§9).

## 2. Grammar

### 2.1 A flat line

```
<machine-path> <kind> <positional…> key=value…
```

- **machine-path**: `host[/guest[/guest]]` — a host by the name the census knows it by, a guest by its
  libvirt domain name under its hypervisor. Every line starts with the machine it is about, so
  `grep '^node02/web01 '` is one machine and `grep ' ctr '` is one kind across the fleet.
- **kind**: one of the kinds of §4. Tokens are separated by single spaces.
- **positional**: the tokens that name the entity; how many is fixed per kind (§4).
- **key=value**: in the order of §4. A field whose value is empty is not written — absent means
  empty, false or not applicable, as §4 says per field. A list is comma-separated and sorted.
- **quoting**: a token is bare unless it is empty, starts with `#`, or holds a space, `=`, a quote, a
  backslash or a non-printable character; then it is a Go/JSON-style double-quoted string
  (`desc="OpenSSH server"`, `""` for empty). In `key=value` only the value is quoted.
- `blind` is the one kind that ends in free text: after its positional token the rest of the line is
  the reason, unquoted.
- A line that starts with `#` is a comment: the header (first line), the totals (last line).
- **order**: machines depth first — a host, then its guests by name; within a machine by kind in the
  order of §4, then by the entity's name. Two censuses of an unchanged estate differ only in volatile
  fields (§3).

### 2.2 A by-fact line

```
<count>/<of> <kind> <fact>[   on: <machines> |   except: <machines>]
<count>      blind <area> <reason>   on: <machines>
```

**Two versions.** `--by-fact --all` prints the grammar below as `by-fact v1`. The default text is
`by-fact v2` — the same lines, with three rules that put the exceptions first (and the
labels of §2.2.1). A v1 reader would misread a v2 line, which is why the header says so:

- **A null fact is never a line**: a count of zero, `kerr=0`, a unit or package that is `absent`, a
  `health` line with no flag. What they add up to is stated, per collected facet, right after the
  level's totals line — `# kerr: 41 of 388 machines have kernel errors (2 distinct, below); 347 none;
  8 unread`, `# unit x.service: 31 active, 357 absent; 8 unread`, `# pkg openssl: 3 version(s) on 388
  machines (below), 0 absent; 8 unread`, `# ctr: …`, `# unit failed: …`, `# health: …` — so that
  "clean" is stated, never implied, and an empty section cannot be taken for "not looked at".
- **A fact every read machine of the level shares is not listed**: `# common: <n> facts on all <m>
  (--common lists them)`.
- **A majority line may print NO list although `count` < `of`**: only when every machine it leaves
  out is on the `on:` list of another line of the level that differs from it in exactly one field's
  value (the minority values). Otherwise it keeps `except:`. So: no list and `count` = `of` is every
  machine; no list and `count` < `of` is "all but the machines the lines beside it name".

- **A machine set is written once** (§2.2.1 — labels): in the v2 text a machine list that occurs on
  two or more lines of a level, and is longer than 60 bytes folded, is written in full only the first
  time, with a label in front — `on: [S3] hv1/vm-{014,028} hv2/vm-{008,024}` — and every later line
  with exactly the same set writes the label alone: `on: [S3]`, or `except: [S3]` (all machines read
  but those). Labels are `S1`, `S2`, … in order of first appearance, per output, never reused, and
  mean nothing in another output. There is no legend: the definition is the first use, and the
  count in front of a line is unchanged, so a label can be checked against it. `--full-names` and
  `--all` write every list out; `--json`, the flat file and `--ask` answers never use labels (an
  answer is copied into a report, so it always carries its own names).

Unread machines are never hidden by any of this: `blind` lines are always listed. Names for the
normal side are one `--ask` away (the summary line's kind and field are the tokens to ask with). The
flat file and `--json` are unchanged.

- A **fact** is a flat line without its machine and without what only that machine has (§3, the
  by-fact column of §4). **count** machines state it, of the **of** machines read at that level
  (for a `vm` fact: of the domains listed).
- No list = every one of them. `except:` = all but these (when most have it). `on:` = only these.
  The list starts at the last `   on: ` or `   except: ` (three spaces) of the line.
- **machines** are space-separated paths, sorted, complete — never elided. Numbered siblings are
  folded: a bare token ending in `}` expands to its prefix (the text before its first `{`) followed by
  each comma-separated member in turn — `node03/qa-n03-{008,024}` is `node03/qa-n03-008 node03/qa-n03-024`.
  A path that itself holds a brace or a comma is written double-quoted and is never folded.
  `--full-names` writes every path out; `--json` always does.
- `field=*(n)`: 5 or more facts that differ only in that field's value, folded into one line — n
  distinct values. `field>0`: a count that is above zero. `bind=` is `any`, `lo` or `addr` (one of the
  machine's own addresses), comma-joined when a listener has several.
- **levels**: hosts are counted with hosts, guests with guests. With more than one level each starts
  with `# <hosts|guests|guests/<depth>>: read=<n> unread=<n> [domains=<n>]` (a level that is
  summarised instead of listed says so on that line, after ` — `).
- **order** within a level: blind facts, then by count ascending (the anomalies first), then by kind
  in the order of §4, then by text.
- A deduplicated level states its own sums once, right after its header:
  `# <level> totals running_ctr=… failed_units=… read=… unread=… with_ctr=… by_scope=… by_image=… port_tcp=… [kerr_machines=…]`
  (§2.3) — over the machines read; `unread=` machines are in no sum.
- Four things keep a fleet inside one tool result; `--all` turns the last three off, and `--json`
  applies none of them:
  1. folded machine lists (above);
  2. a level of fewer than 3 machines, beside a level that is deduplicated, prints per machine its
     `blind` lines and its flagged `health` / `gpu` lines AS flat lines, then
     `<path> totals …   rest: grep '^<path> ' <saved file>`;
  3. the facts every read machine of a level shares are counted, not listed (above; `--common`);
  4. a `port` fact whose listener a container of that machine publishes (`ctr=`) reads `<proto>/*`:
     the number is in that container's `ports=`. Every listener NO container explains keeps its
     number and stands on its own line.

### 2.3 Header and totals

**`hauntty`** — The header: the first line of a flat or by-fact view.

```
# hauntty census flat v1 taken=… machines=… complete=… saved=… reach=… […]
# hauntty census by-fact v1 taken=… machines=… complete=… read=… unread=… facts=… saved=… reach=… […]
# hauntty census ask v1 taken=… machines=… complete=… saved=… reach=… […] asks=…
# hauntty census ask v2 taken=… machines=… complete=… saved=… reach=… […] asks=… lines=… bytes=…
```

The `ask` header has five forms, by verb and profile: §8.2 lists each as printed.

| field | type | meaning |
|---|---|---|
| `taken` | `RFC 3339 \| -` | When the census was taken. |
| `machines` | int | Machine lines: every machine in scope, read or not. |
| `complete` | `true \| false` | false when there is a blind line anywhere. |
| `read` | int | by-fact: machines whose contents were read. |
| `unread` | int | by-fact: machines that were not (they appear in blind facts only). |
| `facts` | int | by-fact: distinct facts, all levels. |
| `saved` | `<path> \| -` | The saved flat file of this census: `--from <file> --ask '…'` asks it again, offline. |
| `reach` | string | What was asked: host \| nest \| agent[:depth], then +match=<globs> +health +kernel +pkg=<names> +unit=<names> +nosudo. A kind that was not asked for is absent — reach= tells that from "none". The header of an answer and of the by-fact view writes a list longer than 120 bytes short, as the names that fit then …(+<n>); the flat view and --json write it whole. |
| `vms_filtered` | int | --vm-match was applied: domains it left out, all hosts. |
| `guest_parallel` | int | Guests in flight per hypervisor. |
| `guest_parallel_min` | int | The lowest the pressure guard took it. |
| `throttled` | `<seconds>` | How long the guard held the fan-out back. |
| `pressure_guard` | `off` | The hypervisor exposes no PSI: the guard could not run. |
| `deployed` | int | Guests --deploy wrote this build into. |
| `asks` | int | ask: the queries answered below. |
| `age` | `<n>s \| <n>m \| <h>h<m>m` | --from last (also the default for --ask with no --each): how long ago this census was taken. |
| `source` | `saved \| collected` | hauntty ask: the answers come from the newest saved census (no machine was contacted) or from one taken by this call. |
| `collected` | string | hauntty ask, source=collected: the parts of the census this call collected, comma-separated (containers,ports,units,vms — what the questions are about; the census is saved as one of those parts, and its reach= says +collect=), or full when it is a whole one (a question about everything a machine reports, or a host whose daemon answered and cannot be narrowed). |
| `lines` | int | Agent profile: the lines of this view, this one included. |
| `bytes` | int | Agent profile: the bytes of this view. |

**`totals`** — Counts, so that "how many" is never counted by eye. flat: the last line, a comment for the whole census ("# totals …", then " | <path>=<n> <scope>:<n>,…" per machine with running containers; the count line is the per-machine source). by-fact: one line per machine of a level too small to deduplicate ("<path> totals …   rest: <how to see its lines>"), and one comment line per deduplicated level, right after its header ("# <level> totals …"): the sums of that level's read machines.

| field | type | meaning |
|---|---|---|
| `vms` | `<running>/<defined>` | by-fact: the machine's domains. |
| `running_ctr` | int | Running containers, pod infra excluded. |
| `ports` | int | by-fact: port lines. |
| `units` | int | by-fact: unit lines. |
| `failed_units` | int |  |
| `pkg` | int | by-fact: pkg lines. |
| `kerr` | int | by-fact: kernel error lines this boot. |
| `gpus` | int | by-fact: gpu lines. |
| `blind` | int | Blind lines. |
| `read` | int | by-fact level: the machines of the level that were read — every sum on the line is over these. |
| `unread` | int | by-fact level: the machines that were not read. They are in no sum: never count them as having none. |
| `with_ctr` | int | by-fact level: read machines with at least one running container. |
| `by_scope` | comma list | by-fact level: running containers per <runtime>/<scope>, as <scope>:<n>. |
| `by_image` | comma list | by-fact level: running containers per image, as <image>:<n> (the number follows the LAST colon), the 10 most frequent, then +<n>more. |
| `port_tcp` | int | by-fact level: the sum of the machines' count port.tcp. |
| `kerr_machines` | int | by-fact level, with --kernel: read machines whose kernel logged an error this boot. |
| `not_read` | comma list | by-fact level: read machines with a part of the census that could not be read (a blind line), as <part>:<n> — containers, ports, units. Their known lines are counted (running_ctr, with_ctr are what was seen); what could not be read is in no sum. |

## 3. Field classes

Every field and positional token of §4 has one class. `--diff` and `--by-fact` are driven by it.

| class | meaning | `--diff` | `--by-fact` |
|---|---|---|---|
| identity | names the entity | part of the key lines are matched by | kept |
| stable | a fact of the estate | a different value is a `~` change | kept, unless the by-fact column says otherwise |
| volatile | a reading that moves while the estate does not | never compared | dropped |
| derived | computed by the client from other lines of the same machine (a port's `ctr=`, the `count` line) | never compared: the lines it follows from are, so one change is one diff line | kept |

A few stable fields move while nobody changes the estate — a threshold flag that flaps (`health`
and `gpu` `flags`), a memory balloon (`vm cur_mib`), a counter that only grows (`kerr count`, the
machine's `kerr`). They are facts, and the by-fact view keeps them; `--diff` reports a change of one
only with `--volatile`, and its last lines say how many it left out (§4 marks each: *moves by
itself*).

The by-fact column of §4 names the exceptions for stable fields that say something about one machine
rather than about the estate:

| by-fact | treatment |
|---|---|
| `dropped` | not a fact: it names this machine (its addresses, its hostname) or is free text |
| `bind` | listening addresses reduce to `bind=<any\|lo\|addr>` |
| `published` | the machine's own address in a published port reads `<addr>` |
| `each` | one fact per value of the list |
| `positive` | a count above zero reads `<name>>0` |
| `any-vm` | a guest's console on its hypervisor: `vm=*`, and the port reads `<proto>/*` |
| `count` | the exact value is a fact (`count ctr=3`), and a value above zero is also `count ctr>0` — the machines that have any, whatever each one's number |
| `any-port` | a listener a container publishes: the port reads `<proto>/*` (its number is in that `ctr` line's `ports=`), and a transient scope in `unit=` reads `<n>` for its number — so a fleet's published ports are a few lines and a listener NO container explains stands on its own line. `--all` and `--json` keep the port and the unit as written |
| `never *(n)` | kept, and never folded to `*(n)`: it is what the thing IS |

A kind marked *one fact per field* (`machine`, `count`, `vm`, `health`) states each kept field as its own
fact, without the positional tokens — the entity IS the machine, so a fleet that differs in one
field differs in one line.

**`count` facts: of two lines that would name the same machines, one is printed.** `count ctr>0` is
left out when every machine above zero has the same value (`count ctr=3` names them). `count ctr=0`
is left out when most machines are at zero — it would only repeat, behind `except:`, the list the
line above zero prints: **a machine that no line of that field names is at zero** (a machine that
was not read is in no count fact at all, and is named in a `blind` line). When most machines are
above zero, `count ctr=0   on: …` names the few that are not and the `>0` line is left out.

## 4. Kinds

In the order they are written within a machine.

| kind | asked with | one line per |
|---|---|---|
| `machine` | always | One per machine in scope — a host, or a guest by path — read or not. |
| `count` | always (a machine that was read) | The machine's own numbers, one line, computed from its other lines — so "how many" and "at least N" are read, never counted. |
| `health` | --health | The machine's health, one line. |
| `gpu` | --health | One per display-class PCI device, whatever holds it. |
| `gpu-mig` | --health | One per MIG instance of a card with placement=host+mig. |
| `vm` | always | One per libvirt domain, on its hypervisor's path. |
| `ctr` | always | One per container. |
| `svc` | always (a Kubernetes node) | One per Kubernetes service. |
| `port` | always | One per listening (protocol, port, process, owner). |
| `unit` | always (running non-stock and failed units); --unit names more | One per reported systemd unit. |
| `pkg` | --pkg | One per asked package on the machine, and one per running container that could be read (ctr= names it). |
| `kerr` | --kernel | One per group of this boot's kernel errors, largest first, five at most. |
| `bmc` | hauntty ask, a bmc/hw/fw question: the newest saved report of `hauntty bmc` joined to this machine | The BMC that describes this machine, one line. |
| `hw` | with a bmc line | One per part the BMC reports: CPUs, memory slots, drives, controllers, PCIe devices and slots, NICs, power supplies, fans, temperatures, voltages, sensors, certificates, accounts. |
| `fw` | with a bmc line | One per firmware version the BMC reports: its firmware inventory, then versions a part carries (the BIOS, the BMC, a drive's, a controller's, microcode). |
| `blind` | always | Something the census could not see on this machine, and why. |

### `machine`

One per machine in scope — a host, or a guest by path — read or not. The first line of a machine.

```
<path> machine key=value…
```

By-fact: one fact per field.

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `censused` | `false` | stable | dropped | Present (false) when the machine's contents were not read; its blind lines say why. Absent = read. |
| `complete` | `true \| false` | stable | kept | false when this machine has a blind line. |
| `root` | `true \| false` | stable | kept | The census ran as root there. |
| `sudo` | `ok \| denied \| disabled \| absent` (open) | stable | kept | Passwordless sudo: ok, denied (needs a password), disabled (--no-sudo, or not tried), absent (no sudo binary). |
| `via` | `daemon \| staged-binary \| guest-agent \| session` (open) | stable | kept | What took this machine's census. Absent on a census taken in-process (--self). |
| `tier` | `guest-binary \| shell-probe \| agent-info` | stable | kept | A guest censused over its agent: which tier answered. |
| `hostname` | string | stable | dropped | The machine's own hostname, when it differs from the last element of its path. |
| `os` | string | stable | kept | <id>-<version_id> of os-release (ubuntu-24.04); the id alone when there is no version. |
| `kernel` | string | stable | kept | uname -r. |
| `init` | `systemd \| openrc \| sysvinit \| busybox \| launchd \| unknown` (open) | stable | kept |  |
| `pkg` | `dpkg \| rpm \| apk \| pacman \| unknown` (open) | stable | kept | The machine's package manager. |
| `kerr` | int — kernel error lines this boot | stable | positive | With --kernel. 0 = asked and none; absent = not asked. Moves by itself: `--diff` reports a change of it only with `--volatile`. |
| `kring` | `wrapped` | stable | kept | The kernel ring buffer wrapped: older errors may be gone. |
| `vms_filtered` | int — domains | stable | kept | On a hypervisor censused with --vm-match: the domains the filter left out. |
| `collected` | comma list | stable | dropped | The parts this machine's census was narrowed to (containers, containers/os, ports, units, vms), by a question of hauntty ask. A part not listed was not read here: it has no lines and no count field, which is neither none nor a blind spot. Absent = every part. |

### `count`

The machine's own numbers, one line, computed from its other lines — so "how many" and "at least N" are read, never counted. Written for every machine that was read, zeros included; a machine with censused=false has none, so a missing count line is never a zero. A field whose part of the census could not be read on that machine (a blind line over its containers, ports, units or domains), or was not collected there (its machine line's collected= does not name it), is left out, never written as 0. A blind line over a facet of the containers (containers/os: their OS was not read) leaves ctr= written: the containers were listed.
Derived: computed from the machine's other lines. `--diff` does not compare it.

```
<path> count key=value…
```

By-fact: one fact per field.

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `ctr` | int — running containers, every scope, pod infra excluded | derived | count |  |
| `ctr.system` | int — of them rootful (<runtime>/system) | derived | positive |  |
| `ctr.user` | int — of them rootless (<runtime>/user, any owner) | derived | positive |  |
| `ctr.k8s` | int — of them Kubernetes pod containers (<runtime>/k8s) | derived | positive |  |
| `port.tcp` | int — distinct listening TCP ports | derived | dropped | By-fact: not a fact (nearly every machine has its own number); the level's totals line has the sum, and --ask 'count port.tcp>=N' the machines. |
| `unit.failed` | int — units with state=failed | derived | count |  |
| `kerr` | int — kernel error lines this boot | derived | dropped | With --kernel (the machine line's kerr, repeated so one line holds every number); absent = not asked. By-fact: the machine line's kerr states it. |
| `vm` | int — running libvirt domains | derived | count |  |
| `ctr.restarted` | int — containers, any state, pod infra excluded, that their runtime has restarted (restarts>0) or is restarting now | derived | positive | What one census can show of a crash loop: a restart count above zero. Whether it still grows is a second look: hauntty changed reports each container whose restarts= grew. Left out where any container's restart count was not read (its ctr line has no restarts=, or a blind line covers containers/state). |

### `health`

The machine's health, one line. Every number is a reading; the flags are the facts.

```
<path> health key=value…
```

By-fact: one fact per field.

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `up` | `<d>d<h>h \| <h>h<m>m \| <m>m` | volatile | dropped | Uptime. |
| `load` | `<1m>/<5m>/<15m>` | volatile | dropped | Load averages. |
| `cpus` | int — online CPUs | volatile | dropped |  |
| `psi` | `<cpu>/<mem>/<io> \| n/a` — % (some avg10) | volatile | dropped | Pressure stall information. n/a = this kernel exposes none, and no pressure flag can be raised. |
| `mem_avail` | `<available>/<total>, each <n>G or <n>M` | volatile | dropped |  |
| `swap` | `0 \| <used>/<total>` | volatile | dropped | 0 = swap configured and unused. Absent = no swap configured. |
| `steal` | `<n.n>%` | volatile | dropped | CPU time stolen by the hypervisor between two samples at least a second apart. Absent = not sampled. |
| `flags` | comma list of `ok \| psi-cpu \| psi-mem \| psi-io \| load-high \| mem-low \| swap-used \| steal-high` (open) | stable | each, never *(n) | ok, or every threshold crossed (--json: health_thresholds). Moves by itself: `--diff` reports a change of it only with `--volatile`. |

### `gpu`

One per display-class PCI device, whatever holds it. Listed from the PCI bus, placed, then read where it can be read.

```
<path> gpu <pci> [<name>] key=value…
```

| positional | form | class | meaning |
|---|---|---|---|
| pci | `<dddd:bb:ss.f>` | identity | The card's PCI address on this machine. |
| name (optional) | `quoted` | stable | The driver's name for the card: read from the driver, or — for a card no driver here holds — the name of a card with the same PCI vendor:device id that one does hold. With neither, vendor= and device= identify it. |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `vendor` | `<4 hex>` | stable | kept | PCI vendor id (10de = NVIDIA). Present when there is no name. |
| `device` | `<4 hex>` | stable | kept | PCI device id. |
| `placement` | `host \| host+mig \| vgpu \| vm:<domain> \| unbound` | stable | kept, never *(n) | Who has the card: this machine's driver; this machine, split into MIG instances; this machine, carved into mediated devices; a running domain, whole; nobody. Absent for a card with no driver on a machine that is not a hypervisor (a guest): nothing places it there, and driver=none says it. |
| `driver` | string | stable | kept, never *(n) | The bound kernel driver (nvidia, vfio-pci, nouveau, …), or none. |
| `reserved_for` | comma list | stable | kept | Shut-off domains whose configuration names this card. |
| `vgpu` | comma list | stable | kept | placement=vgpu: the domain holding each mediated device, - for one no domain holds. |
| `telemetry` | `in-guest \| unavailable \| unsupported \| in-guest (<why not>)` | stable | kept | Present when this line carries NO readings: in-guest = read under the guest's path; in-guest (not readable: …) = it should have been and was not (a blind line says so); unavailable = no driver answers for it; unsupported = not a vendor hauntty reads. |
| `util` | `<n>% \| n/a` | volatile | dropped | GPU utilization. n/a = the driver does not report it (a card in MIG mode): unknown, not idle (--json: info.util_note says why). |
| `mem` | `<used>/<total>G` | volatile | dropped | Used rounds up: 0 = nothing allocated. |
| `temp` | `<n>C` | volatile | dropped |  |
| `slowdown` | `<n>C` | volatile | dropped | The temperature at which the card slows itself down. |
| `power` | `<draw>/<limit>W` | volatile | dropped |  |
| `default` | `<n>W` | volatile | dropped | The card's default power limit. |
| `fan` | `<n>% \| n/a` | volatile | dropped | n/a = the card reports no fan speed (passively cooled). 0% is a fan the card reports stopped. |
| `pstate` | string | volatile | dropped |  |
| `link` | `<gen>[/<max gen>]x<width>[/<max width>]` | volatile | dropped | PCIe link, current/maximum. |
| `reasons` | `0x<hex>` | volatile | dropped | The driver's clocks-throttle-reason mask, raw. A bit no driver header names stays a number (--json: reasons[]). |
| `procs` | comma list | volatile | dropped | Who computes on the card: container, vm:<domain>, unit, or process name. |
| `flags` | comma list of `ok \| gpu-throttled \| gpu-hot \| gpu-capped \| gpu-power-max \| gpu-clock-low \| gpu-link-degraded \| gpu-ecc` (open) | stable | kept, never *(n) | ok, or every rule that fired. gpu-clock-low and gpu-link-degraded are raised only above 50% utilization, and never with util=n/a: unknown utilization is not judged. Absent on a line with telemetry=in-guest: the card is judged on the guest's line. Moves by itself: `--diff` reports a change of it only with `--volatile`. |

### `gpu-mig`

One per MIG instance of a card with placement=host+mig.

```
<path> gpu-mig <instance> key=value…
```

| positional | form | class | meaning |
|---|---|---|---|
| instance | `<pci>/<n>` | identity |  |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `profile` | string | stable | kept | The instance's profile (1g.24gb). |
| `mem` | `<used>/<total>G` | volatile | dropped |  |

### `vm`

One per libvirt domain, on its hypervisor's path. A running guest that was nested also has its own machine line at <path>/<name>.

```
<path> vm <name> key=value…
```

By-fact: one fact per field.

| positional | form | class | meaning |
|---|---|---|---|
| name |  | identity | The domain's name. |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `state` | `running \| shut off \| paused \| shutdown \| pmsuspended \| crashed \| blocked \| unknown` (open) | stable | kept |  |
| `vcpu` | int | stable | kept |  |
| `mem_mib` | int — MiB | stable | kept | Maximum memory. |
| `cur_mib` | int — MiB | stable | kept | Current memory, when the balloon makes it differ from mem_mib. Moves by itself: `--diff` reports a change of it only with `--volatile`. |
| `ips` | comma list | stable | dropped |  |
| `agent` | `ok \| no-exec \| absent` | stable | kept | The qemu guest agent: answers and allows guest-exec; answers and refuses it; does not answer. |
| `nested` | `no \| guest-agent \| session` (open) | stable | kept | How the guest's own census was obtained; no = it was not. |
| `note` | string | stable | dropped | Why the guest was not censused, or what its census lacks. |
| `info` | string | stable | dropped | Something about how the guest was censused that is no gap: an older hauntty in the guest that was bypassed because the read-only script answers what it could not. Never a blind line. |
| `guest_has_gpu` | `yes \| no` | stable | kept | With --health, on a hypervisor: whether the domain's definition gives it a GPU, a display-class PCI card passed whole or a mediated device of one. Read from the definition on the hypervisor, never in the guest, and whether the domain runs or not (state= says which). Absent = not read (a census without --health, a definition libvirt would not give, a blind line over vms/gpu): never no. |
| `guest_gpu_type` | comma list | stable | each | With guest_has_gpu=yes: the distinct types of those devices. A card's name where a driver on the hypervisor names that vendor:device id, else <vendor>:<device>; for a mediated device its mdev type. |

### `ctr`

One per container.

```
<path> ctr <scope> <name> key=value…
```

| positional | form | class | meaning |
|---|---|---|---|
| scope | `<runtime>/<scope>[:<owner>]` | identity | docker/system, podman/rootless:alice, containerd/k8s, … |
| name |  | identity |  |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `image` | string | stable | kept, never *(n) |  |
| `state` | `running \| exited \| created \| paused \| restarting \| dead \| unknown` (open) | stable | kept |  |
| `ports` | comma list | stable | published | Published ports, as the runtime prints them. On a container that is not up (running or paused) this is the mapping it is configured with (podman prints it, docker prints none): nothing is published until it runs, and bind= is absent. |
| `ns` | string | identity | kept | Kubernetes namespace. |
| `pod` | string | identity | kept | Kubernetes pod. |
| `infra` | `1` | stable | kept | A pod's pause/infra container: not counted as a workload. |
| `os` | string | stable | kept | A running container's image, read out of its root without exec: <id>-<version_id>, or unknown (scratch). |
| `pkg` | `dpkg \| rpm \| apk \| pacman \| unknown` (open) | stable | kept | The image's package manager. |
| `restarts` | int — restarts by its restart policy (a pod's container: by the kubelet) | stable | positive | The runtime's restart count, read with every container (0 included) by one inspect per scope. Absent = not read: a row read from a container store on disk, a census older than this field, or a blind line over containers/state. --diff reports a count that grew. |
| `restart` | `no \| always \| on-failure \| unless-stopped` (open) | stable | kept | The restart policy (a pod's container: its pod's, Always/OnFailure/Never read always/on-failure/no). Absent beside restarts= = the source does not give it (a pod container listed by crictl). |
| `exit` | int — exit status | stable | kept | The last run's exit status, on a container that is not running and has run: exited, dead, stopped, restarting, or a pod's container waiting to run again (its last termination's). Absent on one that is running, never ran, or whose source does not give it (crictl). When it last started and finished is in --json only (started_at, finished_at): it moves on every restart. |
| `ip` | comma list | stable | dropped | Its addresses on its networks (a pod's container: the pod's), IPv6 included, held now: written only while it is up (running or paused). Absent = it holds none: not up, host network, or not read. Drift: a runtime may give a restarted container another address. Moves by itself: `--diff` reports a change of it only with `--volatile`. |
| `net` | comma list | stable | kept | The networks it is attached to, by name (host = the host's network): its configuration, which a container that is not running keeps, so ask with state=running for the networks in use now. --json pairs each with its address. |
| `bind` | comma list of `addr \| any \| lo` | derived | a question's key, computed from `ports`; never written | How exposed its published ports are now: the class of each host address in ports=, any (every address: 0.0.0.0, ::), lo (loopback) or addr (one of the machine's own), comma-joined when it has several. Only on a container that is up (running or paused): a stopped one publishes nothing, whatever ports= says it is configured with. Absent = nothing published now. |

### `svc`

One per Kubernetes service.

```
<path> svc <platform> <service> key=value…
```

| positional | form | class | meaning |
|---|---|---|---|
| platform | `k8s` | identity |  |
| service | `<namespace>/<name>` | identity |  |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `type` | `ClusterIP \| NodePort \| LoadBalancer \| ExternalName` (open) | stable | kept |  |
| `ports` | comma list | stable | kept | [<nodeport>->]<port>/<proto>. |
| `ext` | comma list | stable | kept | External IPs. |

### `port`

One per listening (protocol, port, process, owner). tcp6 folds into tcp; every address of the listener is in addrs.

```
<path> port <port> <process> key=value…
```

| positional | form | class | meaning |
|---|---|---|---|
| port | `<tcp\|udp>/<port>` | identity |  |
| process |  | identity | The listener's process name; ? when it could not be read. |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `addrs` | comma list | stable | bind | Listening addresses; IPv6 in [brackets]. |
| `unit` | string | identity | kept, never *(n) | The systemd unit (or container scope) that owns the listener. |
| `vm` | string | identity | any-vm | The libvirt domain whose qemu process listens (its console). Replaces unit. |
| `user` | comma list | stable | kept | Who runs the listener: login name, or uid. |
| `ctr` | comma list | derived | any-port | The container(s) of this machine that are up (running or paused) and publish this port: protocol and host port match a ctr line's ports= (a range covers every port in it), and the address agrees — published on every address and listening on every address, or the same one address. Absent = no container of this machine publishes it, on a machine whose census read the containers (a machine line whose collected= leaves them out says nothing about it). |
| `owner` | comma list | derived | kept | That container's owner, when it is not rootful. |
| `bind` | comma list of `addr \| any \| lo` | derived | written, computed from `addrs`; never on a flat line | How exposed the listener is: the class of each address in addrs, any (every address), lo (loopback) or addr (one of the machine's own), comma-joined when it has several. |
| `origin` | `unit \| user-unit \| container \| socket \| session \| none` | stable | kept | What started the listening process, from its cgroup: unit (a system service, or a scope a system service registered: a VM's qemu), user-unit (a unit of a user's own systemd manager: rootless podman's included), container (a container's scope or cgroup), socket (a systemd manager itself holds it: socket activation), session (a login session's scope: started by hand), none (a cgroup no systemd manager made). Absent when the process or its cgroup could not be read. |

### `unit`

One per reported systemd unit.

```
<path> unit <scope> <unit> key=value…
```

| positional | form | class | meaning |
|---|---|---|---|
| scope | `system \| user:<owner>` | identity |  |
| unit |  | identity |  |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `state` | `running \| failed \| active \| inactive \| absent \| unknown` (open) | stable | kept | running / failed for units the census found; a unit named with --unit is always listed: active, inactive, failed or absent. |
| `enabled` | `enabled \| disabled \| static \| masked \| generated \| indirect \| alias \| transient \| enabled-runtime \| linked` (open) | stable | kept |  |
| `desc` | string | stable | kept |  |

### `pkg`

One per asked package on the machine, and one per running container that could be read (ctr= names it).

```
<path> pkg <name> key=value…
```

| positional | form | class | meaning |
|---|---|---|---|
| name |  | identity |  |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `version` | string | stable | kept, never *(n) |  |
| `mgr` | `dpkg \| rpm \| apk \| pacman` (open) | stable | kept |  |
| `status` | `absent \| unsupported` | stable | kept | Absent field = installed. absent = not installed; unsupported = this manager's database cannot be read out of a container (rpm). |
| `ctr` | string | identity | kept, never *(n) | The container this line is about; absent = the machine itself. |
| `scope` | string | identity | kept | That container's <runtime>/<scope>. |
| `owner` | string | identity | kept | That container's owner (rootless). |
| `ns` | string | identity | kept |  |
| `pod` | string | identity | kept |  |

### `kerr`

One per group of this boot's kernel errors, largest first, five at most.

```
<path> kerr <message> key=value…
```

| positional | form | class | meaning |
|---|---|---|---|
| message | `quoted` | identity | The message with its numbers normalized to <n>. |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `count` | int — lines | stable | kept | Moves by itself: `--diff` reports a change of it only with `--volatile`. |
| `prio` | `emerg \| alert \| crit \| err \| warning` (open) | stable | kept |  |
| `injected` | `1` | stable | kept | Written to the kernel log from userspace (/dev/kmsg), not by the kernel. |

### `bmc`

The BMC that describes this machine, one line. Joined by the hardware, never by name: the system's SMBIOS UUID, or a MAC the BMC reports for the host's NICs among the machine's physical NICs. Its hw and fw lines are what that BMC reported when it was read (read_at), not a read of the machine now. A root machine only; a machine with no report joined is unread (bmc) for every bmc, hw and fw question.

```
<path> bmc <address> key=value…
```

By-fact: one fact per field.

| positional | form | class | meaning |
|---|---|---|---|
| address |  | identity | The BMC's address, as it was read. |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `read_at` | string | volatile | dropped | When the BMC was read (RFC3339). |
| `complete` | `yes \| no` | stable | kept | no = a resource of the standard inventory was not read (blind=); a vendor resource the account may not read (oem_unreadable=) leaves it yes. |
| `join` | `mac \| uuid` | stable | kept | What joined it: a MAC, or the system UUID. |
| `redfish` | string | stable | kept | The service's Redfish version. |
| `secure_boot` | `on \| off` | stable | kept | Absent = not served. |
| `cred_bootstrap` | `on \| off` | stable | kept | The host interface's credential bootstrapping: on = software on the host can obtain a BMC account without a password. Absent = not served. |
| `oem_unreadable` | int — vendor resources the account may not read | stable | positive |  |
| `blind` | int — resources of the standard inventory not read | stable | positive |  |
| `clock_skew_s` | int — seconds, the BMC's clock minus the reader's | volatile | dropped | Moves by itself: `--diff` reports a change of it only with `--volatile`. |

### `hw`

One per part the BMC reports: CPUs, memory slots, drives, controllers, PCIe devices and slots, NICs, power supplies, fans, temperatures, voltages, sensors, certificates, accounts.

```
<path> hw <part> <name> key=value…
```

| positional | form | class | meaning |
|---|---|---|---|
| part |  | identity | What it is: system, chassis, manager, cpu, gpu, accelerator, memory, drive, storage_controller, volume, pcie_device, pcie_function, pcie_slot, network_adapter, network_port, network_function, host_nic, bmc_nic, host_interface, usb_controller, usb_port, graphics_controller, power_supply, power, voltage, fan, temperature, sensor, secure_boot, certificate, account, protocols, other. |
| name |  | identity | Its name as the BMC serves it (a slot, a sensor, a DIMM locator). |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `state` | `Enabled \| Disabled \| Absent \| StandbyOffline \| StandbySpare \| InTest \| Starting \| Deferring \| Quiesced \| Updating \| UnavailableOffline` (open) | stable | kept | Redfish Status.State. Absent = an empty slot or a header with nothing on it. |
| `health` | `OK \| Warning \| Critical` | stable | kept | Redfish Status.Health. |
| `mfr` | string | stable | kept |  |
| `model` | string | stable | kept |  |
| `serial` | string | stable | kept, never *(n) |  |
| `pn` | string | stable | kept | Part number. |
| `fw` | string | stable | kept | The part's firmware, where it carries one. |
| `reading` | string | volatile | dropped | A fan's, temperature's, voltage's or sensor's reading when it was read; absent = none (a fan header with nothing on it). Moves by itself: `--diff` reports a change of it only with `--volatile`. |
| `units` | string | stable | kept | The reading's units (RPM, %, C, V). |
| `blank` | comma list | stable | kept | Fields the BMC served blank or as a placeholder (N/A, Unknown): a FRU never written, not a value. |

### `fw`

One per firmware version the BMC reports: its firmware inventory, then versions a part carries (the BIOS, the BMC, a drive's, a controller's, microcode).

```
<path> fw <component> key=value…
```

| positional | form | class | meaning |
|---|---|---|---|
| component |  | identity |  |

| field | type | class | by-fact | meaning |
|---|---|---|---|---|
| `version` | string | stable | kept, never *(n) | Compared in natural order: fw BIOS version<2.05. |
| `source` | `firmware_inventory \| system \| manager \| cpu \| drive \| storage_controller \| pcie_device \| network_adapter` (open) | stable | kept | Where it was read: the firmware inventory, or the kind of part that carries it. |
| `updateable` | `yes \| no` | stable | kept |  |

### `blind`

Something the census could not see on this machine, and why. The only way a gap is expressed.

```
<path> blind <area> <reason…>
```

| positional | form | class | meaning |
|---|---|---|---|
| area |  | identity | What was not seen (units, containers/docker, gpu, census, …); census = the machine as a whole. |
| reason | free text to the end of the line | identity | The reason, in plain language, to the end of the line. Not key=value. |

## 5. Guarantees

1. **Every machine in scope appears**, read or blind: a host that could not be censused, a running
   guest that could not be reached and a guest whose agent refuses exec each have a `machine` line
   (`censused=false`) and a `blind` line that says why.
2. **A gap is expressed in exactly one way**: `complete=false` (on the header for the whole census,
   on a `machine` line for that machine) together with `blind` lines. No `blind` line and
   `complete=true` means every probe that was asked answered.
3. **Absent is never ambiguous with none.** A kind that was not asked for (`pkg`, `kerr`, `health`,
   `gpu`) is absent, and the header's `reach=` says what was asked. Asked and empty is stated:
   `kerr=0` on the machine line, `status=absent` on a `pkg` line, `state=absent` on a named `unit`.
4. **Names are never elided.** Machine lists are complete; folding (§2.2) is exact and reversible.
   What is capped says so in a line that names the flag that lifts the cap.
5. **Ordering is deterministic** (§2.1, §2.2): the same census renders to the same bytes.
6. **Volatile fields are the only difference** between two censuses of an unchanged estate; `--diff`
   does not report them.
7. **A census observes.** It writes nothing on a machine it reads, except with `--deploy`, which the
   header then counts (`deployed=`).

### Exit status

| status | meaning |
|---|---|
| 0 | A census was printed — complete or not: read `complete=`. |
| 1 | No census (usage, unknown session, `--vm-match` matched no domain, an older daemon that cannot honour the ask) — one line on stderr, or with `--json` one object `{"error","error_code","hint"}` on stdout. Also 1 when a census was printed with a target that could not be censused: with `--each`, or read with `--from` from a saved census that has one; that target is in it, as a `machine censused=false` line and a `blind` line. An ask has its own table (§8.2). |

## 6. Compatibility

The version in the header (`v1`) is the major version of this contract. Within it, changes are
**additive only**:

- a new kind;
- a new `key=value` field on an existing kind, after the fields that existed;
- a new value of an enum marked *open* in §4;
- a new header field; a new property in the JSON.

**A consumer must ignore what it does not know**: a kind, a field, a JSON property, a value of an
open enum. (`hauntty inventory --diff` itself skips lines of a kind it does not know and compares
fields it does not know as stable.)

Renaming or removing a kind or a field, changing the number or the order of positional tokens,
closing an open enum, or changing what a value means is a new major version: the header says `v2`,
and the CHANGELOG has an entry. A census saved by an older release of the same major version
always loads (`--from`, `--diff`).

## 7. JSON

`--json` prints the census as collected — one object per host, guests nested under
`vms[].nested`; with `--each`, `{"taken_at","machines":[…],"errors":[…],"summary":{…}}`.
`--by-fact --json` prints the by-fact view with full machine names and every fact.
The schemas are generated from the types that are marshalled:

- `hauntty inventory --schema census` — `docs/schema/census-v1.schema.json`
- `hauntty inventory --schema by-fact` — `docs/schema/by-fact-v1.schema.json`
- `hauntty inventory --schema ask` — `docs/schema/ask-v1.schema.json`

The same compatibility rule holds: properties are added, never renamed or removed, and a consumer
ignores the ones it does not know. The thresholds behind the health and GPU flags are in the census
object as `health_thresholds`.

## 8. Asking: `--ask`

`hauntty inventory … --ask '<query>' [--ask '<query>' …]` answers questions from the
census instead of printing it — on the census the call takes (`--each … --guests …`), or on a saved
one (`--from <file>`: offline, no session, instant). Many `--ask` in one call are answered in order.
With any `--ask` the by-fact view is not printed unless `--by-fact` is given too. The answers are
computed from the flat lines of §4 and nothing else: no probe, no daemon involved.

### 8.1 A query

```
[not] <kind> [<positional>…] [<key><op><value>…] [by <key>]
```

The words are the flat line's: nothing new to learn.

- **kind**: one of `machine count health gpu gpu-mig vm ctr svc port unit pkg kerr bmc hw fw blind`.
- **positional**: patterns for the kind's positional tokens, in the flat line's order; leading tokens
  may be left out (`unit ssh.service` for `unit system ssh.service`, `ctr web` for
  `ctr podman/system web`). `*` is any run of characters, `?` is one: `port tcp/80*`, `ctr *redis*`.
- **key**: a field of the kind, or a positional token by its name (table below); `name` is the
  token that names the entity. A token is a condition only when it starts with a key of the kind.
  Every field an answer line prints is a key of its kind, a computed one (`bind`) included, compared
  on the value printed. A key the kind does not have that can only mean one of its keys is read as
  that key: the answer's header echoes the query as read (`read_as=`) and a `# note:` says why.
  The keys read so: `count port` → `count port.tcp`. `hauntty ask --keys` prints this table in about
  1 KiB, with no target; it names each key by its canonical form.
- **op**: `!= <= >= = < >`.
  - `=` / `!=` compare text, with the same globs; a comma-list field matches when one of its
    members does. **`key=` (nothing after it) means the field is absent; `key=*` means present.**
    So `port ctr=` is "a listener no container publishes". A number field compared with `!=` and
    a number needs a value: where it is absent — not read, or a status a container does not have —
    `ctr exit!=0` and `count ctr.restarted!=0` do not match (unknown is not different).
  - `<` `<=` `>` `>=` compare numbers as numbers. `version` is compared as a package version, by
    the rules of that line's `mgr`: `dpkg` (epoch, `~`, revision) and `rpm` are implemented;
    any other manager is compared in plain version order and the answer carries a `# note:` that
    says so. A field that is absent is never less or greater than anything.
- **A machine matches when at least one of its lines matches.** `not` turns the query into
  absence: the machines read that have no matching line. (`not port tcp/22`: where nothing
  listens on 22.)
- **`by <key>`**: group the matching lines by that key's value — one answer line per value.
- **level**: an answer is about one level — guests with guests, hosts with hosts — the deepest
  that has 3 or more machines, and its first line says which. `--level hosts|guests|guests/<n>|all`
  chooses; `all` is every machine together (also the default when no level has 3).
- A `vm` line is read on the hypervisor and is about a domain: a `vm` query answers with domain
  paths (`host/domain`), out of the domains listed — `vm state!=running` names the guests that are
  shut off, which no query about their contents can.

| kind | positional tokens | keys |
|---|---|---|
| `machine` |  | `censused complete root sudo via tier hostname os kernel init pkg kerr kring vms_filtered collected` |
| `count` |  | `ctr ctr.system ctr.user ctr.k8s port.tcp unit.failed kerr vm ctr.restarted` |
| `health` |  | `up load cpus psi mem_avail swap steal flags` |
| `gpu` | `<pci> <name>` | `pci name vendor device placement driver reserved_for vgpu telemetry util mem temp slowdown power default fan pstate link reasons procs flags` |
| `gpu-mig` | `<instance>` | `instance name profile mem` |
| `vm` | `<name>` | `name state vcpu mem_mib cur_mib ips agent nested note info guest_has_gpu guest_gpu_type` |
| `ctr` | `<scope> <name>` | `scope name image state ports ns pod infra os pkg restarts restart exit ip net bind` |
| `svc` | `<platform> <service>` | `platform service name type ports ext` |
| `port` | `<port> <process>` | `port process name addrs unit vm user ctr owner bind origin` |
| `unit` | `<scope> <unit>` | `scope unit name state enabled desc` |
| `pkg` | `<name>` | `name version mgr status ctr scope owner ns pod` |
| `kerr` | `<message>` | `message name count prio injected` |
| `bmc` | `<address>` | `address name read_at complete join redfish secure_boot cred_bootstrap oem_unreadable blind clock_skew_s` |
| `hw` | `<part> <name>` | `part name state health mfr model serial pn fw reading units blank` |
| `fw` | `<component>` | `component name version source updateable` |
| `blind` | `<area>` | `area name reason` |

| question | query |
|---|---|
| which machines state a fact (filter) | `port tcp/5432` · `unit state=failed` · `ctr image=*redis*` |
| two kinds of fact on one machine (join) | `port user!=root ctr=` — non-root listeners that no container publishes |
| a number per machine, and a threshold | `count ctr>=3` · `count unit.failed>0` |
| which machines do not state a fact (absence) | `not port tcp/22` · `not ctr` |
| a version below another (compare) | `pkg curl version<8.5.0-2ubuntu10.6` |
| how many per value (group) | `ctr by image` · `unit state=failed by name` · `machine by os` |
| guests that are not running | `vm state!=running` |

### 8.2 An answer

```
# hauntty census ask v1 taken=… machines=… complete=… saved=… reach=… asks=<n>
# [a1] not port tcp/22   level=guests read=388 unread=8   total=200 on 200
200/388 not port tcp/22   on: hv1/vm-{001,004,…} hv2/vm-{202,…}
[a1.u] unread: 8   hv1/vm-{009,023} hv2/vm-{217,244,333,378,466,511}   (not checked: say so)
```

This is the text of the script and human profiles, and of `--all` in every profile (`v1`). The agent
profile prints `v2` (below); `--json` is the same in every profile.

**The header**, as each verb prints it in each profile (a parser reads the first line; `[…]` is any of
the header fields of §2.3, `[age=…]` and `[from=…]` are printed when they apply; in the agent profile the
output ends its header with its own size, `lines=<n> bytes=<n>`):

| verb | profile | header |
|---|---|---|
| `hauntty ask` | agent | `# hauntty ask v2 taken=… machines=<n> read=<n> unread=<n> source=collected\|saved [age=…] [from=…] asks=<n> lines=<n> bytes=<n>` |
| `hauntty ask --all` | agent | `# hauntty ask v1 taken=… machines=<n> read=<n> unread=<n> source=collected\|saved [age=…] [from=…] asks=<n> lines=<n> bytes=<n>` |
| `inventory … --ask` | agent | `# hauntty census ask v2 taken=… machines=<n> complete=true\|false saved=… reach=… […] asks=<n> lines=<n> bytes=<n>` |
| `inventory … --ask --all` | agent | `# hauntty census ask v1 taken=… machines=<n> complete=true\|false saved=… reach=… […] asks=<n> lines=<n> bytes=<n>` |
| `hauntty ask`, `inventory … --ask` | script, human | `# hauntty census ask v1 taken=… machines=<n> complete=true\|false saved=… reach=… […] asks=<n>` |

- `# [a<k>] <the query as given>   level=<level> read=<n> unread=<n>   total=<facts> on <machines>` opens each
  answer: `[a<k>]` is its handle (§13); `total=` is how many facts (lines) of the census match the query, on how
  many machines — a machine can state several, so add nothing up by hand (with `not`, both are the machines
  that lack it);
  a one-shot (`--once`), which leaves nothing behind, prints `# ask <n>: <query> …` with its position instead.
  A query read differently from how it was written (a bare port number, a key read as another) has
  `read_as="<the query as read>"` first after the query.
  The `unread:` line carries the handle that writes it out (`[a<k>.u]`), a line of several its own (`[a<k>.2]`).
  (`level=<level> domains=<n>` for a `vm` query). An answer of the front door (`hauntty ask`) follows its
  `unread:` line with one `  unread reason="<why>": <n>   <machines>` line per known reason (a guest shut off,
  no agent answering, a census that failed); `--json` has them as `unread_why`.
- **An answer line is `<count>/<of> <fact>   on: <machines>`** — the by-fact line (§2.2), with one
  difference: **the list is always `on:` and always the machines that satisfy the line, however
  many. An answer never says `except:`.** An answer is copied into a report, and a list that must
  be inverted first is the mistake an absence query exists to prevent. No list only when the count
  is 0. Machine lists fold as in §2.2; `--full-names` writes them out. `of` is the machines read at
  the level (the domains, for `vm`; every machine of the level, for `blind`).
- The fact is what the matching lines state, as the by-fact view prints it — so "which process,
  which unit, which user" is in the answer. For a kind whose entity is the machine (`machine`,
  `count`, `vm`, `health`) it is the fields the query asked about, with their values.
- When the matching lines state different facts the answer is: the query itself with all the
  machines that match, a comment line, then one line per distinct fact, most machines first (a
  machine can be on several). Over 30 lines, the text prints the 15 with the most machines and the
  15 with the fewest, and between them `# … +<n> more lines on <m> machines, …: --all lists them,
  --json has them all`: the rarest values (an outdated image, a stray listener) are never the ones
  left out. `--all` prints every line, within the output budget; `--json` always has every line.
- With `by <key>`: one line per value, most machines first: `<kind> <key>=<value> <what every line
  of the group shares, positional tokens as name=value> facts=<n>` — `facts` is how many facts
  (lines, entities) matched, `count` how many machines they are on.
- **A line without `ctr=` is about the machine itself**: a grouped line keeps `ctr=`, `scope=` and
  `owner=` when its facts have them (`ctr=*(n)` when they differ), never groups facts inside a
  container with the machine's own, and `not pkg …` leaves out a machine whose container has the
  package (`not pkg … ctr=` asks about the machine's own).
- `not …` and a query nothing matches are one line: `<count>/<of> <the query>` (`0/388 …`).
- **A bare port number is read as `*/<number>`** (`port 4444` is `port */4444`: tcp and udp), the
  answer lines say `*/4444`, and a `# note:` says what was read as what.
- **`0` always means none.** When a query matches nothing because a token is not in the form this
  census writes it — `unit ssh` where the unit is `ssh.service`, `ctr image=redis` where the image
  is `docker.io/library/redis:7`, `os=Debian-13` for `debian-13` — the answer is not `0/388` but
  `error: … — not answered` and `  run instead: hauntty inventory --from <file> --ask '<corrected>'`,
  and the exit status is 2 (the other queries of the call are answered). A token is *not in the
  form* when no line of the kind has it, but some have it as a whole part of a longer value or in
  another case. A well-formed token nothing has (`port tcp/80` beside `tcp/8080`) is a plain `0`.
- **`unread: <n>   <machines>   (not checked: say so)` follows every answer when a machine of the
  level was not read.** Those machines are in NO answer line, in either direction: an absence
  answer never counts one as absent. `unread above: …` names an unread machine above the level (a
  hypervisor whose census failed): the machines under it are unknown.
- **`unread (<part>): <n>   <machines>` names read machines on which a fact the query needs was not
  read**: a blind line over that part, or a facet the census collected and the machine lacks. Such a
  machine is in an answer only when a line it did report matches; otherwise it is in neither side
  and out of `of`. The parts: `containers` (the container list: `ctr`, `count ctr=`, `port … ctr=`),
  `containers/os` (the OS and package manager of listed containers: `ctr os=`, `ctr pkg=`),
  `containers/state` (what the runtime's inspect states of listed containers: `ctr restarts=`,
  `restart=`, `exit=`, `ip=`, `net=`, `count ctr.restarted=`; not read on a machine with a blind
  line over it, or with a container whose line lacks `restarts=` — for the other keys `restart=`:
  a census older than these fields, rows read from a store on disk, crictl's list),
  `packages` (the machine's own `pkg` lines), `packages/containers` (the `pkg` lines of its
  containers, read through their OS: every `pkg` query but one with `ctr=`), `ports`, `units`,
  `vms`, `kernel`, `health`, `gpus`, `k8s`. A blind line over a part covers what is read through it;
  a blind line over `containers/os` leaves the container list read, so `count ctr>=3` and `ctr by
  image` count those machines.
- `# note: …` qualifies an answer the census can only partly give — a unit that was not asked with
  `--unit` is listed only while it runs or has failed, so its absence is not "inactive".

**The agent profile's text, `v2`.** The same answers, written so that each machine is named once
where it can be and every machine of every line is read back from the text alone. `hauntty ask` (the
front door) and `inventory … --ask` print it in the agent profile, unless `--all` is given; their
headers differ (the table above: `# hauntty ask v2 …` and `# hauntty census ask v2 …`), the lines
after them do not:

```
# hauntty ask v2 taken=… machines=<n> read=<n> unread=<n> source=collected|saved [age=…] [from=…] asks=<n> lines=<n> bytes=<n>
[u1] unread 4, not checked (say so) — agent=absent: hv1/vm-009 hv2/vm-055; agent=no-exec: hv1/vm-014 hv2/vm-041
# [a1] ctr state!=running   18 of 56 read [u1]
[a1.1] 1 worker-2 image=registry.test/worker:1.0.3 state=exited   on: hv2/vm-060
[a1.2] 17 migrate image=registry.test/migrate:3 state=exited   on: hv1/vm-{003,012,016,018,020,024,028,030} hv2/vm-{032,036,040,042,044,048,052,054,057}
# [a2] ctr by state   29 of 56 read [u1]
[a2.1] 11 state=running   on: hv1/vm-{004,006,008,015,021,027} hv2/vm-{033,039,045,051,056}
[a2.2] 18 state=exited,running   on: hv1/vm-{003,012,016,018,020,024,028,030} hv2/vm-{032,036,040,042,044,048,052,054,057,060}
```

What differs from `v1`, rule by rule:

- **The machines not read, once per call, grouped by why.** `[u<n>] unread <n>, not checked (say so) —
  <why>: <machines>; <why>: <machines>` is printed before the answers, once for every answer that has the
  same machines not read; each of those answers' question line ends `[u<n>]`. The why is the front
  door's (`no qemu-guest-agent answering`, `the domain is shut off`, …) or, from a census alone, the
  domain's line on its hypervisor (`agent=absent`, `agent=no-exec`); a why that holds `:` or `;` is
  quoted; with no why known the line is `[u<n>] unread <n>, not checked (say so): <machines>`.
  Machines above the level that were not read (a hypervisor whose census failed: the machines under
  it are unknown) close the same line, `…; and unread above <n>, not read, so the machines under it|them
  are unknown: <machines>`, or are the line, `[u<n>] unread above <n>, not read, so the machines under
  it|them are unknown (say so): <machines>`, when no machine below was missed. One label is one line
  and one set of machines. `{{a<k>.u}}` still writes each answer's own machines not read.
- **The question line says how many machines match, of how many**: `# [a<k>] <query>   <matched> of <n>
  read|domains [u<n>]` (`level=<level>` when it is neither guests nor all). No `total=`, and no total line above the
  answer lines: a machine of a filter question is on the lines that state its facts (on several when it
  states several), never also on a line that repeats them.
- **An answer line is `[a<k>.<n>] <count> <fact>   on: <machines>`**: no kind word, no `/<of>`, no
  `facts=`. The handle numbers the lines as printed; an answer of one line has none.
- **A line states what the thing is and what the question names.** A `ctr` line: its name, `image=`;
  a `port` line: the port, the process, `user=`, `bind=`; a `unit` line: the unit, `state=`; a `pkg` line:
  the name, `version=`, `status=`, `ctr=` (a package inside a container is never one line with the
  machine's own); a `kerr` line: the message; a `vm` line: `state=`; then every key the question names
  (`ctr state!=running` adds `state=`), read from the line itself: a field the by-fact view leaves out
  (an address) is written when the question names it. Positional tokens are written bare, the rest `key=value`. Left
  out unless asked: a container's scope, ports, namespace and pod; a listener's addresses, unit,
  container, owner and origin; a unit's scope, `enabled=` and description; a package's manager and the
  scope of its container. A kind not listed here states its whole fact; `machine`, `count` and
  `health` state the fields asked. `--all` prints every field (the `v1` text), `--json` too.
- **`by <key>` writes `<key>=<value>`**, then every other key the question names, with the line's
  value (`ctr restarts>0 by image`: `image=… restarts=3`) — or, when the question names no other key,
  some machine has several values and that is
  shorter (or leaves fewer lines without their machines, below), the set of values each machine has:
  `state=exited,running` is the machines that have exactly those two, and every machine is on one line.
- **A `blind` answer groups blind spots by cause**: the area and the reason up to ` — `
  (`containers/os present but not censused`). A machine not read at all is on the `[u]` line only, and
  the answer is out of the machines read. Which containers a blind spot left out is in `--all`.
- **Machine lists fold more**: three or more consecutive numbers are a range (`vm-{0001-0041,0043}`),
  and names that end in no number fold by their first word when two or more share it
  (`hv1/amber-{heron,otter}`), the others by their host (`hv1/{dusk,ember}`). `ExpandMachines` reads
  every list back exactly; `--full-names` writes them out.
- **`unread (<part>): …`** is printed only when the question reads that part (as in `v1`).
- **The rarest lines first, and no line cap.** Within the output budget every line is printed with its
  machines. Over it, the lines with the most machines lose their lists first, each ending `(names:
  --json)`, and one `# note:` says how to get them (`--json`, `{{a<k>.<n>}}` in `hauntty fill`, or a
  narrower question); the rarest lines are always named. `HAUNTTY_OUTPUT_BUDGET=0` writes every list.
- A handle records the lines as printed: `{{a<k>.<n>}}` is the n-th line of this text, rarest first.

A reader of `v1` migrates by: reading the unread machines from the `[u<n>]` line its question names
(not from an `unread:` line under the answer); taking the matched machines from the question line
(not from `total=`, nor from a total line); reading a count as machines, of the question line's `of`;
and asking with `--all` for a field a line leaves out.

**Exit status of an ask**, `hauntty ask` and `inventory … --ask` alike (the first row that applies):

| status | meaning |
|---|---|
| 2 | A query was refused (§8.1): its refusal is printed where its answer would be and the other queries are answered; or every query was refused and nothing was collected. |
| 1 | The answers are printed, and a target was not read: a host whose census failed (`hauntty ask`), a target of `--each` that could not be censused, or a saved census read with `--from` that has such a target (it is named on the answers' unread line). Read the answers and the `[u<n>]` line. Also 1 when nothing was printed (usage, an unknown or unbound target, no census), with one line on stderr, and from `inventory` when an agreement rule could not be judged on this census. |
| 0 | Every query was answered, and every target was read. Machines below a target that were not read (a guest with no agent, a domain shut off) are named on the unread line, not in the status: 0 is not "nothing was missed". |

**Refusals.** A query that cannot be read — an unknown kind or key, a stray token — is refused with
the offending token, the valid ones and a query that works. A query about a facet the census did not
collect (`pkg openssl` without `--pkg openssl`; `kerr` without `--kernel`; `health` / `gpu` without
`--health`) is refused the same way, naming the flag: an empty answer there would mean "not
collected", not "none". A refused query does not stop the others of the call: it is answered by
its refusal, in its place and under its handle,

```
# [a2] ctr by owner
error: "owner" is not a key of a ctr line: it is a key of port and pkg lines; on a ctr line it is part of scope (…) — not answered
  valid: scope name image state ports ns pod infra os pkg restarts restart exit ip net bind
  run instead: hauntty ask <the same targets> 'ctr by scope'
  every kind and its keys: hauntty ask --keys
```

and the others are answered. After the last answer, `# answered <n> of <m> questions; not answered:
[a2] … (exit status 2)`; the exit status is 2. A refused query asks for nothing to be collected; a
call in which every query is refused is refused as a whole, before any probe (exit status 2, one
error). The last line, `every kind and its keys: hauntty ask --keys`, closes the refusal of a kind or a key that does not exist.
A key that another kind has says so, with the key of this kind whose value holds it when there is one.
A kind or key with nothing near it is a fact the census does not hold: the remedy is
`hauntty run <the same targets> --read-only '<command>'`, one line per distinct output.

### 8.3 JSON

`--ask … --json` prints `{"taken","saved","reach","machines","complete","asks":[{"query","level","read",
"unread":[…],"facts","facts_on","answers":[{"fact","count","of","facts","machines":[…]}]}]}` — `machines` is always the
machines that state the fact, full names, every line; `total` is the query as a whole when the
answer is split; `unread_above`, `domains` and `notes` as in the text; `read_as` is the query as it
was read when that differs; a query that was not answered has `error` and `try` and no answers. A
refused query (§8.2) has `level` empty and, as they apply, `valid` (what is valid where it failed),
`try` (the query to run instead), `run` (the whole command to run instead, about the same targets in
`hauntty ask`) and `see` (`hauntty ask --keys`).

## 9. `--diff`

`hauntty inventory … --diff [<file>]` compares the census it takes with <file>, or with the newest
saved census of the same sessions that looked as deep (`reach=`). Lines are matched by identity
(§3); a line present on one side only is `-` or `+`, a line whose stable fields differ is `~`.

```
# hauntty census diff v1 baseline=<file> baseline_taken=<t> taken=<t> saved=<file>
- <path> unreadable now (<why>): <n> facts not compared
+ <path> readable now (<why>): <n> facts not compared
- <flat line>
+ <flat line>
~ <old flat line> => <field>: <old> → <new>[; <field>: <old> → <new>…]
# <what was left out, and the flag that shows it>
-- <n> added, <n> removed, <n> changed[, <n> machine(s) unreadable now (…)][, <n> machine(s) readable now]
```

- **A machine that stopped being readable is one line**, first, and none of its facts is listed as
  removed: a guest that shut off, an agent that stopped answering, a host that was lost (its
  guests are named under it). The why is the `vm` line's change on its hypervisor (`vm state:
  running → "shut off"`) or the `blind` line's reason. A machine that became readable is one
  line too. **Nothing is known about what changed on such a machine: it is never "fixed" and
  never "clean".**
- A machine read at neither census (unread at both, or unread at one and absent from the other) has
  no line: a change of the reason it could not be read is not a change of the machine, and the
  fields of its `vm` line that only say why (`agent`, `nested`, `note`, `info`) are not compared.
- **A fact that moves by itself is not a change**: `machine kerr`, `health flags`, `gpu flags`, `vm cur_mib`, `ctr ip`, `kerr count`, `bmc clock_skew_s`, `hw reading`, and every volatile field (§3).
  A `# <n> change(s) of fields that move by themselves are not shown (…)` line counts and names them;
  `--volatile` reports them, readings included.
- A derived fact (§3) is never compared: the line it follows from is.
- **From 3 machines the changes are grouped**: one line per distinct change with the machines it
  happened on, most machines first, machine lists folded as in §2.2 (`--full-names` writes them out):

  ```
  <n> - unreadable now (<why>): <facts> facts not compared   on: <machines>
  <n> ~ <kind> <identity> => <field>: <old> → <new>   on: <machines>
  <n> + <fact>   on: <machines>
  <n> - <fact>   on: <machines>
  ```

  `<n>` is the number of machines; a `+` / `-` line is the fact as the by-fact view states it (§3).
  So "what changed" on a fleet is a handful of lines, and "did it land everywhere" is one of
  them — beside the line that names the machines nobody could check. `--flat` beside `--diff`
  prints one line per machine and change, as a census of one or two machines always does.
- `--diff --json`: `{"baseline","added":[…],"removed":[…],"changed":[{"key","from","to"}],
  "readability":[{"machine","now","why","facts"}],"groups":[{"sign","change","count","machines"}],
  "summary":{"added","removed","changed","unreadable","readable","volatile_skipped"}}`.

## 10. The result of a fan-out: `exec by-output`

Not a census output, but the same grammar, and what an agent reads right after one.
`hauntty exec --each … "cmd"` over 3 or more machines prints, without `--json`, one line per
distinct result with the machines that gave it:

```
[targets=<n> [from=<census file> taken=<t>]]                       (--on / --on-ask / --guests-only)
# hauntty exec by-output v1 targets=<n> ok=<n> failed=<n> unreachable=<n> [skipped=<n>] [queued=<n> waited=<duration>]
<count>/<targets> unreachable error=<code> reason=<quoted>   on: <machines>
<count>/<targets> timeout=1 error=guest_deadline reason=<quoted>   on: <machines>
<count>/<targets> rc=<n> [timeout=1] out=<quoted> [err=<quoted>] [ref=<quoted>]   on: <machines>
<count>           skipped reason=<quoted>   on: <machines>
```

- Results are grouped by (`rc`, the whole stdout, the first line of stderr). `out` is the stdout,
  quoted like any token of a flat line (§2.1): lines are joined by `\n` inside the quotes, `out=""`
  is no output. `err` is the first line of stderr.
- More than 5 lines or 400 bytes of output are cut: `out="…the first lines……(+<n> lines)"`.
  `--per-machine` prints every machine's own output in full; `ref=` is the `hauntty read` command
  that reads it, when one session holds it.
- **A machine that could not be reached is never folded into an `rc`**: `unreachable` lines come
  first, with the error. A running guest the command could not run in (no agent, exec disabled) is a
  `skipped` line. Nothing is known about the command's effect on either.
- A guest whose command did not finish within the deadline has no `rc` (hauntty sends nothing to stop
  it: it is left running there) and is a failure where the command ran, as a host past it is
  (`rc=143 timeout=1`): `timeout=1 error=guest_deadline`, counted in `failed`, never `unreachable`.
- `queued=<n> waited=<duration>`: that many targets waited behind a command already running in
  their session (`--queue`; `hauntty run` always queues on your own session), the longest for that
  long. `--json` carries it per row: `queued_behind` (the seq waited for) and `waited_ms`.
- Then the groups that failed (`rc` not 0, or `timeout=1`), then the ones that succeeded; within
  each, most machines first. Machine lists are complete and folded as in §2.2.
- `ok` + `failed` + `unreachable` = `targets`; `--json`'s `summary.failed` is `failed` + `unreachable`.
- `--json` is one object: `{"selection","results":[…],"groups":[…],"skipped":[…],"summary":{…}}`.
  `results` has one row per machine, keyed `target`; a row's **`stdout` is an array of lines** and
  `stdout_text` the same lines as one string. `groups` is the text view as data: `{"rc","stdout":[…],
  "stdout_text","stdout_lines","stderr","count","machines":[…]}`, or `{"error_code","error",…}` with no
  `rc` for machines that could not be reached.
- Fewer than 3 machines, or `--per-machine`: one block per machine (`== <machine> rc=<n> lines=<n>`,
  then its output).

## 11. The caller profile — `agent profile v1`

hauntty decides once per invocation who is calling, and that changes defaults and
presentation only — never what a command does:

| profile | when (first that applies) | what it is |
|---|---|---|
| any | `--profile agent\|human\|script`, else `HAUNTTY_PROFILE` | the caller says so |
| `agent` | `AI_AGENT` or `CLAUDECODE` is set (an agent harness announces itself) | a model reads every byte: lines under contract, bounded, the next step named |
| `human` | stdout is a terminal | a person |
| `script` | otherwise | exactly the behaviour before profiles existed, byte for byte |

`hauntty capabilities` prints it in every profile; every `--json` envelope carries `"profile"`
outside the script profile; the first line of `hauntty guide` says which is active and why
(`profile=agent (AI_AGENT)`). hauntty talking to hauntty (the daemon, a `--self` run) is always `script`.

**An explicit format flag always wins**, in every profile: `--json`, `--raw`, `--flat`, `--tree`,
`--summary`, `--per-machine`, `--contract`, `--schema` give exactly the shape they always gave, with
none of what follows — except the budget (2), which in the agent profile still bounds `--flat` and
`--per-machine`. What the agent profile guarantees for every default output:

1. **Nothing to parse.** Lines in a grammar this document defines:
   - `exec` on one target: `rc=<n> lines=<n> [stderr=<n>] [timeout=1] [bg=<pid,…>] [cwd=<dir>]
     [ref=<the read command>]`, then the command's stdout exactly as it printed it (its stderr goes
     to stderr). `ref=` is there when the output is over the budget.
   - a fan-out: the by-output view of §10, from 2 targets.
   - `connect` / `spawn`: `[HAUNTTY_NAME=<name>] HAUNTTY_SID=<sid> [host=<host>] status=<started|reused|spawned>`,
     one line per session. `kill`: `killed=<name> sid=<sid> host=<user@host> kind=<primary|spawned>
     daemon=<stopped|running> …`. `wait`: `state=<s> [rc=<n>] [lines=<n> stderr=<n>] [line=<quoted>]
     [path=<p>] [note=<quoted>]`. `wait --until`: `target=<machine> met=<true|false|unknown> …` per target.
   - a failure: one line on stderr, `error: <code>: <what happened> — next: <the command that works>`;
     the exit status is what it always was. (`--json`: the same as `error_code`, `error`, `hint`.)
2. **Bounded output: never a reason to redirect.** No command prints more than the output budget to
   stdout — 24 KiB by default, `HAUNTTY_OUTPUT_BUDGET=<bytes>` (0 = unbounded). What does not fit is
   cut at a line boundary and the last line of the output says how to get the rest without re-running
   anything: `# cut: <n> more lines — hauntty read …` for an exec, `# cut: <n> more facts — add --ask
   '<query>' …` for a digest. The digest and `--ask` answers state their size in the header
   (`lines=<n> bytes=<n>`). `--flat` and `--per-machine` are bounded the same way; `--json` and `--raw`
   are never cut. Documents (`guide`, `--help`, `--contract`) are never cut.
3. **The census is the buffer.** `--from last` is the newest census this user saved, and it is the
   default for `inventory --ask …` with no `--each` / `-s` / `--from` and for `exec --on-ask …` with no
   `--each` (run through the sessions that took it) — in every profile. The header says which
   (`saved=`) and how old (`age=`). Refused, with the census call to make, when there is none, when
   it is older than `--max-age` (1h for a question, 15m for a fan-out), or when a command that may
   change something (a `run` that is not `--read-only`, an `exec` fan-out) went through one of its
   sessions after it was taken.
4. **Whatever stdout is, the output is written to it once**, bounded the same way: a terminal, a
   pipe, or a regular file — an agent harness captures a command's stdout and stderr into one file on
   every call. There is still never a reason to redirect: the census is saved, and an answer is asked.
5. **An output names the next step when there is one that keeps its scope.** The last line of
   `connect`, a census, an `--ask` answer and a diff is `next: <the following step, with this call's
   sessions or targets>` — or, once an hour for a caller that has not read it, `next: hauntty guide …`.
   A `run`, a `--once` answer and a step that would widen the call end without one. One line;
   `--no-hints` omits it.

**Why lines and not "the JSON and its schema".** The JSON outputs and their schemas stay (`--json`;
`hauntty inventory --schema census|by-fact|ask`, `hauntty exec --schema`): JSON is the right interface
for a program. But it does not remove a model's turn — the census of a fleet, as JSON, is more than a
context holds, and querying it takes the same local `jq` or Python call the flat file did. What
removes the turn is the tool answering the question (`--ask`) in lines that need no parser.

## 12. A fan-out's output line by line: `exec by-line`

The by-output view (§10) folds machines whose whole output is identical. Outputs that
are almost identical — the same services everywhere, a few that differ, pids and timestamps — shatter
it into one group per machine. `hauntty exec --each … --by-line "cmd"` applies to command output
what the census digest applies to facts:

```
# hauntty exec by-line v1 targets=<n> ok=<n> failed=<n> unreachable=<n> [skipped=<n>] [queued=<n> waited=<duration>] view=by-line order=not-preserved [masked=n,s,t] lines=<n>
<count>/<targets> unreachable error=<code> reason=<quoted>   on: <machines>
<count>/<targets> timeout=1 error=guest_deadline reason=<quoted>   on: <machines>
# common: <n> lines on all <m> (--common lists them)
<count>/<of> <line>[   on: <machines> |   except: <machines>]
<count>           skipped reason=<quoted>   on: <machines>
```

- Every distinct output line is one line, fewest machines first: `on:` names a minority, `except:`
  all but a minority, no list is every machine the command ran in (`of`). Such common lines are
  counted, not listed, unless `--common`. A machine set that repeats is written once and labelled
  (§2.2.1). `lines=` is the distinct lines, common ones included.
- A machine's lines are: its exit status as `rc=<n>` (` timeout=1` when it was killed at the
  deadline), each non-empty line of its stdout, and each line of its stderr behind `err: `.
- **Order within a machine is not kept** (`order=not-preserved`): the view is a set of lines per
  machine. `--per-machine` prints each machine's own output in order.
- **Masking** (`masked=n,s,t`, the default; `--no-mask` turns it off): before lines are compared a
  full timestamp (ISO 8601, or syslog `Dec  1 09:00:00`) reads `<t>`, a number in a process-id
  position (`pid=123`, `PID: 123`, `sshd[123]`) reads `<n>`, and a run of blanks (column padding)
  reads as one space. Nothing else is rewritten: a size, a
  duration, a count, a port or a version is never masked (`120M` and `9000M` are two lines). The
  unmasked output is `--per-machine`, `--json` (`results[]`), or `hauntty read`.
- Machines that could not be reached and guests that were skipped are lines of their own, as in
  §10: they printed nothing, and nothing is known about them.
- A machine that printed more than `--max-lines` is named in a closing comment: only the lines
  that were inlined are compared.
- **In the agent profile a fan-out picks its view and says which** (`view=` in the header): by
  output when that gives at most 8 groups, by line otherwise. `--by-output`, `--by-line` and
  `--per-machine` always win.
- `--by-line --json` adds `"by_line":{"lines":[{"line","count","of","machines":[…]}],"common":<n>,
  "masked":[…],"partial":[…]}` beside `results` — `lines` are the ones not every machine printed.

## 13. Handles and `hauntty fill`: a report written by reference

Machine names are most of what a fleet report is made of, and copying a list from a
tool result into an answer is where names are dropped. So an answer has a name, and the tool writes
the names out.

### 13.1 Handles

- **An answer**: `# [a<n>] <query>   level=…` (§8.2). When a block has several answer lines each is
  prefixed with its own, `[a<n>.<k>] <count>/<of> <fact>…`; the machines not read are `a<n>.u` (the
  `unread:`, `unread above:` and `unread (<part>):` lines). With a total line (§8.2) `a<n>` is the
  total, otherwise the union of its lines. Every answer printed is a new handle.
- **A proof**: `# [c<n>] …` after `hauntty run --change … --verify`.
- A handle is a record of what its output printed — the answer's lines and machines, the ones not
  read and why, when the census behind it was taken — kept in `~/.hauntty/census/handles.json` (the
  newest 300), numbered under a lock so that two calls never print the same one, and bound to the
  caller that made it: another caller's handle is refused by name. `hauntty inventory --handles`
  lists yours; `--ask --json` carries `"handle"` per answer.
- As a target of `ask`, `run`, `fill` or `changed`, a handle of your own from a census younger than
  15m is accepted when it names a list of machines: `{{a<n>}}`, a line of it `{{a<n>.<k>}}`, a proof
  `{{c<n>}}` (the machines it changed) and its other lists `{{c<n>.failed}}`, `{{c<n>.unchanged}}`,
  `{{c<n>.u}}`. Another form (`{{c<n>.proof}}`) is refused with the forms that are lists. Its machines
  are taken literally (a domain named `web*` is that domain) through the targets that reached their
  hosts; with a proof as the targets, a bare `--verify` checks the proof's query.
- A set label of the by-fact text (`[S<n>]`, §2.2.1) and a row of the class table (`[r<n>]`) name
  machines within one output. They are not handles: nothing records them, and no later call reads them.

### 13.2 `hauntty fill [<targets> | --from FILE|last] <template> [-o <out>]`

Copies a text file, replacing each `{{…}}`:

| Reference | Becomes |
|---|---|
| `{{a1}}` | the machines of that answer, `, `-separated |
| `{{a1.count}}` · `{{a1.of}}` | how many · of how many read |
| `{{a1.line}}` | the answer line as `--ask` prints it (`<count>/<of> <fact>   on: …`) |
| `{{a1.u}}` · `{{a1.u.count}}` | the machines not read, for any reason — at all, above, or for the part asked (never part of the answer) · how many |
| `{{a1.md}}` | a Markdown block: the count, the machines (folded above 12), the not-checked line; a table for an answer by value |
| `{{a1.2}}` · `{{a1.2.count}}` · `{{a1.2.line}}` | the same, for the 2nd line of the answer |
| `{{c1}}` · `{{c1.proof}}` · `{{c1.failed}}` · `{{c1.unchanged}}` · `{{c1.u}}` · `{{c1.md}}` | a proof: the machines it changed · its lines · not verified because the command failed or did not run · unchanged · not read |
| `{{ask: <query>}}` · `{{ask.count: <query>}}` · `{{ask.u: <query>}}` … | the query of §8 evaluated right there: with targets, about their list, as `hauntty ask` answers; without, on your newest saved census (or `--from <file>`) at its default level; every form above |

- `--names short` (default) drops the host part when every machine of the list shares it
  (`vm-008, vm-046`); `full` never does (`hv1/vm-008, hv2/vm-046`); `folded` is the tool's own form
  (`hv1/vm-{008,012}`, space-separated).
- **It fails closed.** An unknown handle or another caller's, a set label (`{{S3}}`, `{{r1}}`), a form that does not exist, a query that does not
  parse or asks for a facet the census did not collect: the whole fill fails (`error_code
  fill_failed`), every such reference is named with its line number, and nothing is written.
  `--check` validates and writes nothing.
- Text that is not a reference is copied byte for byte. The same template on the same census gives
  the same bytes.
- It prints one line, `filled <n> references, <bytes> bytes → <out>` (to stderr when the text goes to
  stdout), and no `next:` line: it is the last step.

## 14. The class table: `census by-class`

`hauntty inventory … --by-class` (live, `--from <file>`, `--from last`) is the census by
column: per kind the distinct value sets that occur — classes, each defined once behind a code — then
one row per distinct combination of classes with the machines that have it. Every machine read is in
exactly one row, so the table holds the whole per-machine picture and names each machine once. It is
an additional view: the by-fact digest stays the default.

```
# hauntty census by-class v1 taken=<t> machines=<n> read=<n> unread=<n> level=<level> kinds=<k,…> [values=<kind>:<projection>,…] [allowed=<n> agreement=<name>] rows=<n>|per-machine|per-kind saved=<file|->
# <kind>: <n> classes (<what a value is>)
<code> = <value> <value>… | (none)   [<machines in the class>]
# machines: <n> read in <n> classes, each machine once (most machines first)
[r<i>] <count>  <code> <code>…   <machines>
unread: <n>   <machines>   (not in any class: not read)
```

- **Kind letters are fixed** and do not change without a new version of the view:
  `P` port, `C` ctr, `U` unit, `K` pkg, `E` kerr, `V` vm, `H` health, `G` gpu.
  A code is the letter and a number, numbered by descending machine count within the kind (`P0` is
  the most common port set; ties by value).
  **Codes are valid only within the output that defines them.** A code names a set; a value inside a
  definition is always written literally.
- **Values** (the default projection first; `--values <kind>:<projection>`, or bare when one kind shown
  has it; an unknown one is refused with the valid ones; the header states a non-default one):
  - `port` — tcp listeners; a port one of the machine's containers publishes is written ctr:<name>: `port/process` | `port` | `port/process/user`
  - `ctr` — containers; (user:<owner>) marks a rootless one: `name` | `image`
  - `unit` — failed units, and each unit asked with --unit: `name=state` | `name`
  - `pkg` — each package asked with --pkg: `name=version`
  - `kerr` — kernel error texts, masked: `text`
  - `vm` — libvirt domains by state: `state`
  - `health` — health flags, never the readings: `flags`
  - `gpu` — gpu flags, never the readings: `flags`
  A port value is `<port>/<process>`, or `ctr:<name>` when one of the machine's containers publishes
  it (§4, the derived `ctr` field); TCP only. A rootless container is `<name>(user:<owner>)`. A
  package inside a container (`<name>=<version>@<ctr>`) is included only with `--all`. A vm value is
  `<state>:<count>`. `health` and `gpu` contribute their flags, never a reading: a number that
  differs on every machine is not a class — a reading is a distribution line (`# health load1: min …
  median … p95 … max … (<machine>)`). A kernel error text is cut to 60 bytes in a definition and
  given in full under `# kerr texts cut above, in full:`.
- `--kinds port[,ctr,…]` limits the columns (default: every kind that has a line at the level).
- **Rows**: most machines first, ties by code order. `[r<i>]` names the row within this output (§13.1:
  it is not kept). Machine lists are folded by prefix as in §2.2, plus ranges for three or more consecutive
  numbers of the same width: `hv1/vm-{004-009,012}` is vm-004 … vm-009 and vm-012. The range form is
  also read wherever folded names are (`--on`, `--vm-match`, `hauntty fill`). `--full-names` writes
  every name out.
- `--per-machine`: after the definitions, one line per read machine instead of rows — `<machine>
  <code> <code>…`, sorted, greppable (`rows=per-machine`).
- **Unread and shut-off machines are in no class.** They are listed once, last. A part of the census
  that could not be read on a read machine (a blind line, or a facet missing on it) is the value
  `(not read)` in its kind: such a machine is never in the class `(none)`.
- `--agree`: the values an agreement's `allow` rules match are left out of the definitions (what is
  normal is not a class); the header says how many lines, and which agreement (`allowed=<n>
  agreement=<name>`).
- The `port` projection is the port number of every listener, a published one included.
- When the rows would not fit the output budget (a fleet where nearly every machine is its own
  combination) the header says `rows=per-kind` and each class definition carries its machines
  instead: `<code> = <values>   [<n>]   <machines>` — a name once per kind, not once per fact.
- `--json`: `{"level","machines","read","order":[kind…],"kinds":{"port":[{"code","values":[…],"count"}]},
  "rows":[{"handle","classes":{"port":"P0",…},"machines":[…]}],"unread":[…]}` — full names, texts
  whole; schema `hauntty inventory --schema by-class`.
- A question about one kind across the fleet is still `--ask` (§8): never add up rows by hand.

## 15. Agreements: what the operator has declared normal (`agreements v1`)

An agreement is a file of rules, one per line, each a verb and a query of §8.1
(positive, without `by`); `#` starts a comment:

```
allow  <query>     matching lines are normal: not listed in the digest
every  <query>     normal when a machine has a matching line: the machines that do not are listed
no     <query>     normal when no line matches: the lines and machines that do are listed
```

- `--agree <file>` (repeatable); with none, `~/.hauntty/agreements/default` when it exists;
  `--no-agree` ignores them all. A rule that does not parse fails the call before any probe
  (`error_code agreement_invalid`) with the file, the line number and the corrected line.
- On a live census the `every` and `no` rules imply the facets they need, as a question does:
  the agreement is also the list of what to collect. On a saved census that did not collect what a
  rule is about (a unit not asked with `--unit`, a package, kernel errors), the rule is not judged —
  neither holding nor broken — `not judged: <verb> <query> — this census did not collect <what>`, and
  the call exits 1 (`not_judged` in the JSON verdict).
- **The default by-fact text then opens with the verdict**, right after its header:

```
# agreements: <name> (<n> rules) at level=<level> — <n> hold on all <m> read machines[; <n> broken (below)][; <n> unread not judged]
broken: <verb> <query>
 <count>/<of> <fact>   on: <machines>
not judged: <verb> <query> — this census did not collect <what>
unread: <n>   <machines>   (not judged by any rule: say so)
# not covered by any rule:
<the digest of §2.2, without the lines a rule covers>
```

  A broken `no` rule lists the matching lines with their machines; a broken `every` rule one line,
  `not <query>`, with the machines that have no matching line. A rule that holds is not printed.
- Rules are judged at one level — the deepest with three machines or more, as an answer (§8.2) — and
  **a machine that was not read is never judged**: it is in no verdict, and is named once.
- **Covered** (left out of what follows the verdict): a line a rule's query matches; and, for an
  `every` / `no` rule that names its subject (`every unit system x.service state=active`), every
  line of that subject. The totals and the `# <kind>:` summary lines are of the whole census.
- `--ask` with an agreement leaves the lines an `allow` rule matches out of an answer and says how
  many, by which rule (`# note: <n> matching line(s) left out: allowed by <file> line <n> (<rule>)`).
  A `not` query is always answered on the whole census.
- `--all`, `--flat`, `--by-class` and the census JSON are not changed by an agreement.
- `--by-fact --json` gains `"agreements":{"file","level","read","unread":[…],"rules":[{"verb","query",
  "holds","broken":[{"fact","count","of","machines"}],"allowed","not_judged"}],"uncovered":[…]}`; schema
  `hauntty inventory --schema agreements`.
- `--agree-init` writes a starting file from a census (to `--agree <file>`, else the default): one
  `allow` per port, unit or container line that every read machine has. It never replaces a file.
  **The tool never writes or widens an agreement on its own, and never treats "most machines do
  it" as one.**
