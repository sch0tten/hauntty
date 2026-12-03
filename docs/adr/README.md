# Architecture decision records

An ADR is written when a decision changes what hauntty can reach, what it
writes, or a contract that callers rely on. Each record has the same parts: a
status block, the context, the decision, its consequences, what was measured,
and what is still open.

| ADR | Title | Status | Decision |
|---|---|---|---|
| [0001](0001-the-operational-loop.md) | The operational loop (inventory, logs, file transfer) | Partly implemented; decided item by item | Three operations so that an agent can see what a host runs, read logs and move small files without leaving the session channel. The record lists the state of each item in the code. |
| [0002](0002-footprint-inventory.md) | Host census with a recorded source for every probe | Implemented; amended by 0003, 0005, 0006, 0007, 0008, 0009 | One read-only census per host. Every probe records how it read and whether it could, and sources are detected by artifact, never by running a CLI that might install itself. |
| [0003](0003-guest-agent-transport.md) | Guest-agent transport for guests without SSH | Implemented; amended by 0005, 0006, 0007 | A daemon on a hypervisor drives each guest's qemu-guest-agent through libvirt: bounded requests, as root, never a session. Files go in 64 KiB chunks and every call has a deadline. |
| [0004](0004-client-leases.md) | Client leases on sessions | Implemented; amended | The SSH forwarder holds a lease on the daemon. With no lease and no client activity for five minutes, the daemon ends its sessions and exits, unless a command is running. |
| [0005](0005-staged-binaries.md) | Staged binaries for older daemons | Implemented; amended by 0006, 0007 | When a daemon is older than the client, read-only queries run the client's own build, staged and digest-checked, as a command in the caller's session. No daemon is restarted to gain a collector. |
| [0006](0006-scoped-guest-census.md) | Scoped, bounded guest census in one call | Implemented; amended by 0007, 0008 | `--vm-match` scopes every guest fan-out and is enforced by the client's own code, so an older daemon cannot widen it. `--guest-parallel` is bounded and backs off under pressure. A census writes into a guest only with `--deploy`. |
| [0007](0007-census-without-a-guest-binary.md) | Guest census without a guest binary; the by-fact view; container images read out of band | Implemented; amended by 0008, 0009 | By default a census runs one read-only script in a guest. The by-fact view prints each fact once with the machines that state it. Container images are read through `/proc/<pid>/root`, never by exec. |
| [0008](0008-health-and-host-first-gpu-census.md) | Machine health and a host-first GPU census (`inventory --health`) | Implemented; parts not yet run on real hardware | A health line per machine from `/proc`, and GPUs listed from the PCI bus whatever driver holds them, with where each is placed. Flags that depend on load check utilization first; an unknown driver bit is printed raw and is never a flag. |
| [0009](0009-census-data-contract.md) | The census output as a data contract; by-fact as the default view | Implemented | The flat, by-fact and JSON outputs are generated from one registry and only grow within `v1`. From three machines the default view is by fact, kept inside one tool result without eliding a name. |
| [0010](0010-answers-not-raw-material.md) | Answers instead of raw material: queries over the census, grouped views, a fan-out to the machines named, the front door | Implemented; amends 0006, 0008, 0009 | The operations a caller performed with grep, awk and Python after a census are done by the tool: a query grammar over the flat lines, answers that name the machines not read, a diff that groups, a fan-out to exactly the machines an answer names, outputs shaped for the caller, and `ask` / `run` / `fill` / `changed` as the front door. No daemon or wire change. |

## Reading these records

- **Versions.** Every record here was implemented before the first public
  release since 0.2.0, 0.11.4. A record names no development build; where a
  decision depends on how old a daemon is, it links to
  [protocol.md, compatibility](../protocol.md#compatibility-with-an-older-daemon).
- **Amendments.** A later ADR that changes an earlier one adds a line to the
  earlier record's status block (the later record carries the date) and a
  note at the section it changes. An amendment made by no other record is
  dated.
  The earlier decision stays readable as it was made.
- **Verified.** What ran against real machines, and what has not, is listed
  once, in [validation.md](../validation.md); a status block links to it.
- **Measurements.** A record gives the limits it depends on (a chunk
  ceiling, an output ceiling, an output size target) and how they can be
  repeated. It gives no timings and no figures from agent runs: where such a
  run prompted a decision, the record says in words what the run showed.
- **Names.** Host and guest names in examples and measurements are
  placeholders.
- **Open items.** Each record's "Open" section points at
  [ROADMAP.md](../../ROADMAP.md), which is where their state is kept.
