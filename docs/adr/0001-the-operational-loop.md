# ADR-0001: The operational loop (inventory, logs, file transfer)

| | |
|---|---|
| Status | Partly implemented. Decided item by item; the table under [Decision](#decision) is the status of each. |
| Decided | 2026-08-06 |
| Amended | 2026-08-06: `inventory` accepted with three changes, recorded in [ADR-0002](0002-footprint-inventory.md). 2026-08-07: `push`/`pull` shipped with a hard size limit. 2026-08-07: by [ADR-0003](0003-guest-agent-transport.md) §7, the container part of `logs` was accepted and shipped. |
| Verified | [validation.md](../validation.md#host-census) for the census. `push`, `pull`, `logs`, `clean` and `uninstall` are covered by the tests under `internal/`. |

## Context

hauntty answered one question: run this command and report what happened.
An operator, human or agent, walks a longer loop on a remote host:

```
discover what exists  ->  read what it is doing  ->  change it  ->  verify
   virsh, podman ps        journalctl, logs          scp + edit      exec
```

hauntty covered the last step. The other three were assembled by hand from
`virsh list`, `podman ps` or `docker ps` (which one a host uses had to be
found out), `journalctl -u X --since`, `podman exec -it X sh` and
`scp -o ProxyJump=…`: five tools, three quoting conventions, two
authentication paths.

The proposal was written from one day of use on 2026-08-06: about 40 remote
operations through hauntty by an LLM agent (a service
migration between hosts, a timed ingress outage, and a vTPM and secrets
build). Two costs from that day were measured:

1. A debug-level journal read returned about 37 KB in one call. It exceeded
   the caller's output budget, was written to a file, and had to be searched
   again.
2. Shipping one configuration file took five steps: write locally, `scp`
   through a jump host, substitute, `install`, restart. `exec --script`
   removed the quoting from the last step only. The transfer stayed
   outside hauntty.

## Decision

Three operations were proposed, each bounded so that it cannot grow into an
orchestrator. They were decided one by one:

| Item | Decision | State in the code |
|---|---|---|
| §1 `inventory` | Accepted with three changes ([ADR-0002](0002-footprint-inventory.md)) | Implemented (`internal/daemon/inventory.go`, `internal/cli/inventory.go`) |
| §1 container addressing (`exec -s host/container`) | Split out, not decided | Not implemented ([ROADMAP.md](../../ROADMAP.md), Proposals) |
| §2 `logs`, container backend | Accepted by [ADR-0003](0003-guest-agent-transport.md) §7 | Implemented as a bounded tail: `hauntty logs <ref> -s <host> [--vm <dom>] [--tail N]` (`internal/cli/logs.go`) |
| §2 `logs`, systemd-unit backend | Deferred | Not implemented ([ROADMAP.md](../../ROADMAP.md), Logs) |
| §2 `logs`, plain-file backend, `--grep`, several hosts in one call | Deferred | Not implemented |
| §2 `logs --since` and `--follow` | Deferred until a file backend has tail and offset semantics | Not implemented ([ROADMAP.md](../../ROADMAP.md), Logs) |
| §2 block until a log line matches | Accepted as a `wait` primitive, not as a `logs` flag | Implemented as `wait --file <path> --match <regex>` (`internal/cli/wait.go`) |
| §3 `push` and `pull` | Accepted with one change: the size limit is enforced | Implemented (`internal/daemon/transfer.go`, `internal/cli/transfer.go`) |
| `connect --via` (under Consequences) | Split out, not decided | Not implemented ([ROADMAP.md](../../ROADMAP.md), Sessions and connect) |
| Console access to a guest (`virsh console`) | Rejected | Not implemented |
| Appendix defect | Fix accepted | Fixed (`internal/cli/clean.go`, `internal/cli/uninstall.go`) |

The sections below are the proposal as it was decided. Each ends with what
changed between the proposal and the code.

### 1. `hauntty inventory -s <host> [--json]`

Report what the host runs: libvirt guests (name, state, addresses) and
containers (runtime, name, image, status, ports).

- **Shell out, do not link.** Call `virsh list`, `podman ps`, `docker ps`.
  The precedent was the GPU telemetry gate (NVML, then `nvidia-smi`, then
  none). Linking client libraries for libvirt and each container runtime
  makes a small tool large, and the list of runtimes only grows.
- **Read live, never cache.** An inventory is stale exactly when it matters:
  during a migration, containers appear and vanish by the minute.
- **JSON first.** The machine-readable object is the feature. Shell
  completion for people is a consequence of it.

The proposal also wanted a container to be an `exec` target
(`exec -s app01/postgres "psql …"`), so that a caller never writes
`sudo podman exec -it …` inside `ssh` inside `exec`.

As decided:

- The result carries how each area was read and whether it could be read
  (`sources`: area, source, status). Without that, "no containers" cannot be
  told apart from "not permitted to look", and a comparison against a
  declared inventory raises false alarms.
- A runtime's unix socket is read first, its CLI second, the CLI under
  `sudo -n` third. This replaces "call the CLI" as the first choice. For
  libvirt, [ADR-0003](0003-guest-agent-transport.md) §2 later replaced the
  `virsh` call with a pure-Go implementation of the libvirt wire protocol;
  the objection here was to linking C libraries, which that does not do.
- Containers inside guests (`--nest`) are composed by the client from the
  sessions it already holds. The daemon stays a single-host observer.
- Container addressing changes how commands are addressed and executed, not
  only what an inventory reports. It was split out and is undecided. If it
  is built, hauntty composes the runtime's `exec` inside the host session;
  it does not open terminal sessions inside containers.

### 2. `hauntty logs -s <host> [--unit U | --container C | --file F] --since T --grep RE [--json]`

One command over three backends (journald, `podman` or `docker logs`, a
plain file) with one result shape.

- **Counts first, always bounded.** Return `scanned` and `matched`, and the
  lines only when they are few or asked for. An unbounded default would
  contradict the rule the agent guide states for every other output: count
  before reading.
- **Do not parse log content.** Deliver filtered lines and counts.
  Interpretation is the caller's.
- **Do not normalise timestamps across backends.** Label the source and pass
  the text through.
- **`--follow --until-match RE`**: block until a pattern appears, then
  return. This is the log counterpart of `wait --pid`. A unit that
  crash-loops reads `active` between restarts, so a poll can miss the
  failure every time; blocking on the log line does not.
- **Several hosts in one call**: `-s gw01,app01,node02 --since 10m --grep
  error`, results tagged by host. Failures that span hosts are the normal
  case.

As decided:

- The rules (bounded, counts first, no parsing) are accepted.
- `--file` together with `--since` contradicts "no timestamp parsing": a
  file backend needs tail and offset semantics first. The command was
  deferred on that.
- A first version reads one host. Reading several hosts is composition by
  the client, as with `--nest`.
- Blocking on a pattern is a `wait` primitive:
  `wait --file <path> --match <regex>`.
- The container backend needs no offset semantics, because `logs --tail N`
  of a container runtime is bounded by construction.
  [ADR-0003](0003-guest-agent-transport.md) §7 accepted it, with `--tail`
  only.

### 3. `hauntty push <local> <host>:<path>` and `pull`

Small-file transfer over the channel that is already open and already
authenticated.

- **For operational files only**: configurations, scripts, dumps, from
  kilobytes to a few megabytes. Base64 inside line-delimited JSON costs
  about 33 % and needs buffering. A disk image or a large binary belongs in
  `scp` or `rsync`.
- **The result carries `path`, `size`, `mode` and `sha256`.** `scp` does not
  return these. Push, verify and install become one step without a second
  round trip.

As decided and shipped:

- The size limit is a refusal in the binary that names `scp` and `rsync`,
  not a note in the documentation. The limit is 16 MiB
  (`protocol.MaxTransferBytes`).
- The remote write is atomic: a temporary file in the destination directory,
  then a rename.
- The client compares the returned `sha256` with its own before it reports
  success.

### Rationale: the census as a drift oracle

A registry of declared services is a snapshot of what one operator saw
once. Drift is not carelessness. It appears because the declaration and the
host are read by different instruments at different times.

`hauntty inventory --json`, run across hosts, is the same census taken live
by a process that already runs on the host. Comparing it with what a
registry declares is a drift check that costs one call and no new
infrastructure. An operational tool that can enumerate what exists turns
every hand-written declaration into a claim that can be tested.

hauntty does not know what a registry is. It reports what exists, in a
shape a program can compare. The consumer builds the check.

## Consequences

- The loop runs over one channel with one authentication path and one result
  shape. The nesting that produces quoting errors (`exec`, then `ssh`, then
  `podman exec`, then `sh -c`) is not needed for the common cases.
- Any consumer that holds a declared inventory gains a live cross-check.
- There are three more surfaces to test.
- Privilege: on the hosts observed, every container command needed `sudo`
  (rootful podman). A daemon that can read rootful containers is more
  capable than one that only runs commands as its user. It adds no
  privilege where passwordless `sudo` already exists; it makes existing
  privilege convenient. The [security model](../security-model.md#passwordless-sudo-in-the-census) states this.
- Proposed order of work: `inventory --json`, then `logs` with bounded
  output, then `push` and `pull`. They shipped as `inventory`, then `push`
  and `pull`, then container `logs`.
- Console access to a guest is rejected: `virsh console` is an exclusive
  serial terminal that cannot be shared between users.
- A connection derived from the census (`hauntty connect --via node02
  app01`, replacing hand-written `ProxyJump` aliases) was judged more useful
  than console access and split out as its own decision.

## Alternatives considered

- **Compose existing tools.** This is what operators did before. It was
  rejected because the composition is where the errors are: five tools,
  three quoting conventions, and one more place to be wrong at every level
  of nesting.
- **Manage containers and guests (start, stop, restart).** Rejected. That is
  an orchestrator, and it moves from observing a host to governing it.
  Governing belongs to whatever system owns the infrastructure, with its own
  guardrails and audit trail. hauntty stays the instrument such a system
  reads through.
- **Parse logs into a schema.** Rejected: the scope has no bound and no
  answer is correct across backends.

## Open

- `logs --follow` and `--since`; logs of journald units: [ROADMAP.md](../../ROADMAP.md), Logs.
- Addressing a container directly: [ROADMAP.md](../../ROADMAP.md), Proposals.
- `connect --via`: [ROADMAP.md](../../ROADMAP.md), Sessions and connect.

## Appendix: the `uninstall` and `clean` defect

`uninstall` left its local SSH forwarder running, and `clean` counted the
forwarder's socket as a live session.

To reproduce on a build before the fix:

```bash
hauntty connect ops@node01      # session 11aa22bb
hauntty uninstall ops@node01    # prints "cleaning local sockets for ops@node01…"
hauntty list                    # 11aa22bb is still listed, with "write: broken pipe"
hauntty clean                   # "N active session(s), nothing to clean"
```

State on the client afterwards:

```
srw------- /tmp/hauntty-11aa22bb.sock       the socket file is still there
ssh -N -f … -L /tmp/hauntty-11aa22bb.sock:…  the forwarder still holds it
```

`uninstall` stopped the remote daemon but did not end the local forwarder it
had started. A forwarder with no daemon behind it still accepts
`connect(2)` and fails only on the first write, which is why `list` printed
`broken pipe` instead of "not found". `clean` tested whether a socket file
existed, not whether the socket answered, so it reported the dead entry as
active and did not remove it. An agent reading `list` saw a session that
looked recoverable, and the documented remedy said nothing was wrong.

The fix, as implemented: `clean` probes every local socket with a full
`list` request and its reply, removes a socket that does not answer, and
ends the forwarder that holds it (`reapSocketsTo` in `internal/cli/clean.go`,
`KillTunnel` in `internal/sshx/tunnel.go`). `uninstall` runs the same reap.
This also covers a tunnel that dies by itself (a suspended laptop, a
network drop), which is the more common way to reach this state.
