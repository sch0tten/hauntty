# ADR-0008: Machine health and a host-first GPU census (`inventory --health`)

| | |
|---|---|
| Status | Implemented |
| Decided | 2026-12-01 |
| Amended | Before release: memory "used" is read with NVML's v2 call, which leaves out the driver's own reserve (§2, step 3). |
| Verified | [validation.md](../validation.md#health-and-gpus): what ran on real cards and in guests, and what has not. |

Changes [ADR-0002](0002-footprint-inventory.md): two source areas (`health`, `gpus`) and the
source name `sysfs`. Changes [ADR-0007](0007-census-without-a-guest-binary.md): the script gains
a `health` section and, for a guest that holds a card, `gpu.*` sections. Changes
[ADR-0006](0006-scoped-guest-census.md): one more facet travels down the nest (`--health`),
gated differently from the others (§1).

This record replaces an earlier design of the health, sensor and GPU lines, which was left out
whole rather than shipped half-wired. System sensors are deferred on purpose (see Open).

## Context

`hauntty health` already reported load, pressure, memory and GPUs for one host over a session.
A fleet census had none of it, and a guest reached only over its agent had no health reading at
all. The GPU half of `health` asked the NVIDIA driver which cards it has, which misses the cards
an operator is looking for: the one bound to `vfio-pci` for a guest that is not running, the one
a guest holds, the one with no driver.

## Decision

### 1. A `health` line per machine

```
node03 health up=17h49m load=0.49/0.98/1.17 cpus=32 psi=0.0/0.0/0.0 mem_avail=36G/93G swap=0 steal=0.0% flags=ok
```

It is opt-in (`--health`) and costs no extra round trip: it travels down the nest like
`--kernel`.

- **One parser, two feeders.** `healthFromProc` (`internal/daemon/inv_health.go`) is a pure
  function over the text of `/proc/uptime`, `/proc/loadavg`, `/proc/meminfo`,
  `/proc/pressure/{cpu,memory,io}` and two `/proc/stat` samples. A host and the binary tier feed
  it from file reads (source `procfs`). The script tier prints the same files in one framed
  `health` section, and the hypervisor feeds the parser from that (source `shell`). The two
  tiers cannot disagree about the same text. Health in the binary tier does not go through the
  collectors of the `health` verb (`gatherHostTelemetry`): parity between the tiers was worth
  more than reuse, and steal needs two samples that the verb never took.
- **Steal needs two samples.** The first is taken as the census (or the script) starts, the
  second as it ends, and a one-second floor is enforced once per machine:
  `healthSampler.finish` waits out what is left of the second; the script starts
  `( sleep 1 ) &` on its first line and waits for it before its last section. A census that
  takes longer than a second pays nothing for the sample. Counters that went backwards (a CPU
  went offline) are no reading: `steal=` is then absent.
- **Flags.** `psi-cpu` (`some avg10` above 25), `psi-mem` (above 5), `psi-io` (above 10),
  `load-high` (load1 per CPU above 2), `mem-low` (available below 10 % of total), `swap-used`
  (more than 10 % of swap in use), `steal-high` (above 10 %). The comparisons are strict: a
  machine at a threshold is not flagged.
- **Absent PSI is stated, not zeroed.** A kernel with no `/proc/pressure`, or with one of the
  three files missing, has no `psi` object (a triple is all or nothing). The flat line says
  `psi=n/a` and no pressure flag can be raised. `0.0/0.0/0.0` always means "read, and quiet".
- **`cpus=`** is the number of `cpuN` lines of `/proc/stat` (online CPUs), so a load flag is
  judged against what can run.
- **`swap=`** is absent with no swap configured, `0` when configured and unused, and
  `<used>/<total>` otherwise.
- **The thresholds are one table**, the constants at the top of `inv_health.go`. They travel
  with every `--health` census as `health_thresholds`, so a reader never has to know them and a
  later change is visible in the data.
- **`--health` is passed to a guest's hauntty only when that binary is this build**
  (`bin.Current`, by digest), not by its release number as for the other facets. The flag was
  added late in a development cycle, so a version number does not say whether a binary knows it, and a binary that does not would reject the flag and lose its whole census.
  A guest holding any other build is censused by the script tier, which answers `--health`; the
  older binary is bypassed (ADR-0007 §1).

### 2. The GPU census starts at the host

The census starts at the PCI bus and asks the driver last.

**Step 1: list.** `listPCIGPUs` walks `/sys/bus/pci/devices/*` and keeps class `0x03xxxx`
(display controllers: VGA, 3D, other). Per card: PCI address, vendor and device id, the bound
driver (the target of the `driver` link, `none` without one), the IOMMU group, and the mediated
devices that are its children. Another vendor's card is listed too, with
`telemetry=unsupported`. A card's audio function (class `0x0403`) is not a card.

**Step 2: place.** `placeGPUs` is a pure function of the cards, of what each libvirt domain's
configuration holds, and of the driver's telemetry:

| Placement | When |
|---|---|
| `vm:<domain>` | a running domain's `<hostdev type='pci'>` source address is this card. Checked first: the host cannot read such a card |
| `host` | a host driver holds it (anything but `vfio-pci` or `pci-stub`) |
| `host+mig` | a host driver holds it and reports MIG mode on; one `gpu-mig` line per instance |
| `vgpu` | a host driver holds it and the card has mediated-device children; each is mapped to the domain whose `<hostdev type='mdev'>` names its UUID |
| `unbound` | no host driver and no running domain, including a card on `vfio-pci` for a guest that is off |
| none | a card with no driver on a machine that is not a hypervisor (a guest). `unbound` is a hypervisor's word, "given to nobody"; where no libvirt exists nothing places a card, and `driver=none` says all there is |

`reserved_for=` lists the shut-off domains whose configuration names the card, whatever its
placement. It is why a card is on `vfio-pci` with nothing running, and it is what would collide
if two of those domains were started. `vgpu=<domain,…>` on the `gpu` line has one entry per
mediated device, `-` for one that no domain holds; `--json` has `{uuid, type, domain}`.

The domains' devices come from libvirt's own XML over the RPC socket (`DomainGetXMLDesc`, parsed
by `parseDomainHostdevs`; only `<hostdev>` is read). Every domain is read, whatever `--vm-match`
says: placement is a fact of the host. A libvirt that is present and cannot be asked makes the
`gpus` source `error` ("placement incomplete"), a blind spot, instead of calling every
passed-through card `unbound`.

**Step 3: read, where the card can be read.**

- **On this machine**, for cards under the `nvidia` driver: NVML in-process, else `nvidia-smi`,
  and only when its binary exists (`gpuTelemetry` is the one seam; a fake stands in for it in
  tests). The census asks `nvidia-smi` for a richer field list than the `health` verb does (PCI
  address to join with sysfs, default power limit, maximum link and clock, the throttle-reason
  mask, MIG mode) and falls back to a list every driver generation answers, because one unknown
  field fails the whole query. Telemetry is joined to sysfs by PCI address (`normPCI`: NVML
  prints an 8-digit domain).
- **Memory.** "Used" is what processes allocated: NVML's v2 memory call
  (`nvmlDeviceGetMemoryInfo_v2`), which is what `nvidia-smi` prints. The v1 call counts the
  driver's own reserve (several hundred MiB on a 96 GiB card) as used; the first run on real
  cards read `mem=1/96G` on idle cards for that reason. v1 remains the fallback for a driver
  without v2, where the two cannot be told apart. On the flat line `mem=` prints 0 for 0, and
  only a non-zero value rounds up.
- **In a guest, only one that holds a card.** `gpuHolders` reads the host's own census. A
  running guest that holds a card whole or as a vGPU is asked (`CensusOpts.NoGPUs` false); every
  other guest is asked for health only. In the binary tier that is `--health` against
  `--health --no-gpu`. In the script tier, the script of a guest with no card contains no PCI
  walk and no `nvidia-smi` (a test reads the script to be sure). A guest that holds the card and
  has no driver for it reports `driver=none telemetry=unavailable`.
- **A card whose guest could not be read is a blind spot on the host's line.**
  `markUnreadGuestGPUs` runs after the nest: `telemetry=in-guest` becomes
  `in-guest (not readable: <why>)` (the agent does not answer, guest-exec is refused, the
  guest's census has no GPU, or guests were not censused at all), and `BuildVisibility` counts
  it. A guest left out by `--vm-match` is `in-guest (not asked: outside --vm-match)` and is not
  a blind spot: the caller chose not to look.

**Step 4: flags.** `gpuFlags` is one table:

| Flag | Rule |
|---|---|
| `gpu-throttled` | the reason mask has a bit of `gpu_throttle_mask` (`0xec`): software power cap, hardware slowdown, software or hardware thermal slowdown, hardware power brake |
| `gpu-hot` | temperature within 10 °C of the card's own slowdown threshold |
| `gpu-capped` | power limit below the card's default limit |
| `gpu-power-max` | draw above 95 % of the limit |
| `gpu-clock-low` | SM clock below 80 % of its maximum, only above 50 % utilization |
| `gpu-link-degraded` | PCIe generation or width below the maximum, only above 50 % utilization |
| `gpu-ecc` | uncorrected ECC errors (volatile or aggregate), or a row remap pending or failed |

Two rules are tested as rules, not as cases:

1. **A flag that depends on load checks utilization first.** An idle card sits at P8, PCIe
   generation 1 and its lowest clocks by design. Flagging that would make every healthy idle
   fleet read as degraded.
2. **A throttle-reason bit that cannot be decoded from the driver's own definitions is printed
   raw, never mapped by guess.** `GPUInfo.throttle_mask` carries the driver's mask whole. An
   earlier form kept five named bits and dropped the rest, so an unknown bit could be neither
   shown nor told from "no reason". The flat line always prints `reasons=0x…`; `--json` decodes
   the nine bits `nvml.h` defines and leaves every other bit as a string such as `"0x400"`. The
   idle cards of the hypervisor in the status block report `0x400`: it is shown, it has no name
   here, and it raises nothing. `gpu-idle`, application clocks, sync boost and display clocks
   are named and informational.

`pci-stub` counts with `vfio-pci` as "not a host driver".

### 3. How these lines behave in the views

- **Flat.** `health`, `gpu` and `gpu-mig` lines sort right after the `machine` line. A `gpu`
  line carries the card's name as a second positional token when it is known, and `vendor=` and
  `device=` otherwise. The name comes from the driver, or, for a card no driver on this machine
  holds, from a card of the same PCI vendor and device id that one does hold (the id is the
  model; a different id is never lent a name). So a card passed to a guest reads
  `gpu 0000:01:00.0 "<card name>" placement=vm:app01 driver=vfio-pci telemetry=in-guest` on a
  host that still drives a sibling card, and `vendor=10de device=<id>` on one that drives none.
- **A host's line for a card a guest holds has no `flags=`** (`telemetry=in-guest…`). The host
  has no reading of it, so it has no verdict; the guest's own line carries the flags. Every
  other `gpu` line ends in `flags=`.
- **`--diff`.** A card is its PCI address; the name is not part of the key. A card that moves
  from the host into a guest is one `~` line
  (`placement: host → vm:app01; driver: nvidia → vfio-pci; …`), not a removal and an addition.
  Every number on these lines is volatile in the registry (ADR-0009) and is never compared. A
  new flag, or a different placement, driver or telemetry state, is a change.
- **`--by-fact`.** A `health` line is one fact per flag (`8/244 health flags=mem-low   on: …`).
  A `gpu` line keeps its address, name, placement, driver, telemetry state and flags. No reading
  is ever a fact.

## Consequences

- `--health` reads every libvirt domain's XML description on a hypervisor, `/sys/bus/pci` and
  `/proc`, and runs `nvidia-smi` in a guest that holds a card when that binary is there. Nothing
  is written. [security model](../security-model.md#census-facets-and-inventory---health) records it.
- A census with `--health` lasts at least one second on each machine it samples, for steal.
- The `health` verb reads GPU memory through the same NVML call, so its "used" changed with the
  amendment.

## Measurements

The cases run on real cards are in [validation.md](../validation.md#health-and-gpus). Everything
else is tested against fixture `/proc` text, fixture sysfs trees, synthesized script replies and
a fake driver.

## Open

Both are entries in [ROADMAP.md](../../ROADMAP.md), under Health and GPUs.

- **System sensors**: hwmon temperatures, fans, CPU frequency caps, thermal-throttle counters,
  per-container cgroup throttling. Left out on purpose; the roadmap entry has the shape.
- **Built against fixtures, waiting for hardware that has it:**
  - `nvidia-smi` as the source: the richer field list on a current driver, the fallback list on
    an old one, and `nvidia-smi -L` for MIG instances (index and profile only).
  - The mediated-device layout: children of the card named by UUID with an `mdev_type` link. On
    an SR-IOV vGPU host (newer NVIDIA drivers) the mediated devices hang off virtual functions,
    which are PCI devices of their own and would be listed as cards.
  - A MIG instance's profile is parsed out of its device name ("… MIG 1g.24gb"), and its memory
    is read with the ordinary memory call on the MIG handle. This ran with one profile only.
  - `DomainGetXMLDesc` is used with flags 0 over libvirt's read-only socket; an inactive
    domain's XML must list its `<hostdev>` for `reserved_for=`.
  - A guest that holds a card, in both tiers: its own sysfs PCI listing, `driver=none
    telemetry=unavailable` without a driver, `nvidia-smi` in the guest with one.
  - A card held by nouveau has no name: vendor and device ids only.
