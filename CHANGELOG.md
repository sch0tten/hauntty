# Changelog

All notable changes to hauntty are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.11.7] - 2026-12-28

The first release since 0.11.4. This entry describes what changed from
0.11.4: versions 0.11.5 and 0.11.6 were development builds and were not
published.

### Security

- **Built with Go 1.27.5.** Go 1.27.4 carries four standard-library
  advisories that hauntty's code reaches: GO-2026-7052 (net/http2),
  GO-2026-7051 and GO-2026-7049 (net/http) and GO-2026-7038
  (encoding/json). The 0.11.4 binaries were built with it and are
  affected. Go 1.27.5 or newer is needed to build (`go.mod`'s minimum).

### Added

- **Stated changes: `hauntty ensure` and `hauntty undo` (experimental).**
  A fleet-wide change given as the state wanted, with a rehearsal, a staged
  roll-out, a proof and an undo. The change is a recipe, a spec file
  (`--spec F`; strict, refused with a line number before anything connects)
  or the flags `--check` and `--apply` with `--verify`, `--undo` and
  `--not-shown`. Without `--rehearse` or `--yes` it only plans: the check
  runs on every machine and the answer, `[aN]`, groups the machines that
  would change by cohort (OS, the answer to the change's `for` query, host or
  guest), then `already`, `cannot apply`, `cannot check`, `not for this
  change` and the machines not read. `--rehearse` runs the change on one
  machine of the plan, runs it a second time (which must find nothing to
  do), undoes it and compares the machine with what was found. `--yes`
  rolls out only to what the plan said would change, and only to cohorts a
  standing rehearsal of the same spec covered: every cohort's canary first,
  each alone, then waves (`--wave`). A machine that is not changed and
  verified, or already so, stops the next wave. `ensure` adds no sudo. Both
  verbs need daemons of this version: beside an older daemon every change
  of a file is `cannot apply`. What ran on real machines is in
  [docs/validation.md](docs/validation.md#stated-changes-ensure-undo).
- **`undone` is a comparison.** A machine that fails at a step gets its
  files and its captured state back, validate before reload, and is read
  again. Only a machine that is as it was found is reported `undone`: every
  file's bytes, owner, group and mode, and the captured state, byte for
  byte. Where nothing can show it (an apply with no captured state whose
  check did not pass with the change in and fail after the undo), the
  machine is `not shown to be as before`. A command in a guest cannot be
  stopped from outside, so a guest step past its deadline, a step whose
  answer was lost, or a host's step whose session ended under it, makes the
  machine `unknown`: no undo is started under it and the roll-out stops.
- **`hauntty undo '{{cN}}'`**, or `hauntty undo <change id>`, takes a
  roll-out or a rehearsal back from its record (a plan unless `--yes`),
  from any session of the account. Every file and the captured state are
  first compared with what the change left, and a machine where one was
  edited since is not touched. Where the change did not end on a machine
  (it failed, is unknown, or the client died), no such state exists, and
  the undo says so before it restores anything there. A machine that was
  `unknown` once is compared again by every later undo; one that differs is
  reported and not touched, and `--again` takes it back.
- **Change records.** What an undo needs is in
  `~/.hauntty/changes/<change id>/` on the operator's machine (0700, files
  0600), each machine's part written before that machine is touched. A
  client that dies leaves a record an undo can use. Records hold the
  previous bytes of files and are never removed by hauntty.
- **A file keeps its owner, group and mode** through a change and its undo,
  unless a spec names `mode=` or `owner=`. A path that is a symlink is not
  written through and not replaced, and a file whose owner, group or mode
  the account could not keep is `cannot apply`, before any write. ACLs,
  extended attributes, SELinux labels, `chattr` flags, hard links and times
  are neither kept nor compared, and every proof about a file says so.
- **The proof**, `[cN]`: per machine, every step with its time, the check's
  exit before and after, the digest of the captured state, the sha256,
  owner, group and mode of each file before and after, the change's digest
  and the rehearsal it rests on. It ends with what it does not show.
  `{{cN.proof}}` writes it in a report; `ensure --json` and `undo --json`
  have a schema (`docs/schema/ensure-v1.schema.json`).
- **Recipes** (`hauntty ensure --recipes`): `sched=<name>` (a block
  device's I/O scheduler; `--persist` adds a udev rule), `ssh-key <user>`
  (the public key from `--stdin-file`), `sysctl <key>=<value>`
  (`--persist`), `unit <name> enabled|disabled|masked` and `line <path>
  present|absent <text>`. What each one cannot do is in
  [docs/agent-guide.md](docs/agent-guide.md#a-stated-change-ensure), with a
  worked example of a spec written by hand: remote syslog, validated with
  `rsyslogd -N1` before the restart.
- **Three rules of a stated change**, in the contract and the agent guide:
  never ship to a cohort what was not rehearsed on its canary; always
  validate before reload; always state what the proof does not show.
- **`hauntty bmc`: a server's hardware and firmware from its BMC
  (experimental).** `hauntty bmc <address>` reads a baseboard management
  controller over Redfish and reports its inventory: system, chassis and
  BMC identity, CPUs, every memory slot (populated or absent), storage,
  PCIe devices, network adapters, power supplies, fans, sensors, secure
  boot and its certificates, the BMC's accounts and network protocols, BIOS
  settings, log services and every firmware version the BMC reports. Only
  GET is sent (the transport refuses any other method and any action
  target) and no Redfish session is created. The account comes from
  `--stdin-file` and is never on a command line or in the output. TLS is
  verified, or pinned with `--pin sha256:<hex>`, or explicitly not
  (`--insecure`, reported). `-s <session>` reads from that session's host,
  for a BMC network only it reaches. What could not be read is a blind
  spot, and the exit status is 1. Validated against one server's BMC; other
  vendors' Redfish may read differently.
- **BMC facts in `hauntty ask` (experimental)**: kinds `bmc`, `hw` and
  `fw`, as in `hauntty ask node01 'hw memory state=Absent' 'fw BIOS
  version<2.05'`. The answer comes from the newest saved report
  (`~/.hauntty/bmc/`, mode 0600, never the account), joined to the machine
  whose SMBIOS UUID it reports or whose physical NICs carry a MAC it
  reports. Never by name: a report that matches two machines is joined to
  none. Nothing reads a BMC during `ask`. A machine with no report joined
  is `unread (bmc)`, never "none".
- **The harness gate, `hauntty hook claude`.** An agent harness can run it
  before it lets a shell command through. It reads one hook event on stdin
  and answers in the harness's own hook format, or not at all. It refuses
  what the brief forbids: hauntty output cut or searched by a text filter,
  sent to a file, read as JSON the call did not ask for, or run through an
  output-condensing wrapper. The reason is the brief's rule word for word,
  then the call to run instead. It adds one line beside the result for what
  it cannot decide (a loop that calls hauntty once per item, a loop over
  items inside a guest, a repeated `ask` on the same targets), and it
  delivers the brief on a session's first hauntty call, again after the
  session's context is compacted or cleared. It never rewrites a command,
  makes no network call, opens no session, and fails open: on any input or
  state it cannot handle it gives no answer. It leaves
  `~/.hauntty/gate.jsonl` (one row per answer, never the command) and one
  empty record per session. `--print-settings` prints the stanza that
  registers it; hauntty never writes a harness's configuration. It is a
  convenience for the agent, not a security boundary.
- **Guest GPU facts.** With `--health`, on a hypervisor, every `vm` line
  carries `guest_has_gpu` and `guest_gpu_type`: whether the domain's
  definition gives it a display-class card of the host, whole or as a
  mediated device, and which. They are read from libvirt; no guest is
  entered. A definition that was not read gives no field, never `no`, and
  `ask`, the by-fact view and `--diff` treat it as not read.
- **The resident inventory**, off by default
  (`daemon --resident-inventory`, given by `connect` and `upgrade`): the
  daemon on a hypervisor reads each domain's host devices from libvirt on an
  interval and keeps them in memory, so a census can serve them with their
  age. It makes no guest-agent call and lives and dies with the daemon; a
  restart by `upgrade` keeps the flag. [docs/security-model.md](docs/security-model.md)
  says what such a daemon reads and keeps.

### Fixed

- A handle file that cannot be read is refused, not read as empty, so a
  handle in an earlier transcript cannot come to name another answer.
- `exec --redact` masks credential headers (`Authorization`, `X-Api-Key`
  and similar) and private keys in PEM armour, also across the blocks a
  record is cut into.
- The time a daemon waits for its first client starts when its socket is
  published, not when the process starts. With a short `--orphan-grace` on
  a loaded host, a daemon could exit before a client could connect.

### Changed

- `hauntty guide --contract` opens with its contents and is held under
  132 KiB by a test.
- A failed `pull` says which error it met: `error_code` `file_absent` or
  `file_denied`. A failed pull from a guest also says when the agent's
  channel is why.
- The README is the short version. What each part does, with its commands
  and output, moved to [docs/tour.md](docs/tour.md), and installing and
  verifying to [docs/install.md](docs/install.md).

## [0.11.4] - 2026-12-03

The first release since 0.2.0. This entry describes what changed from 0.2.0.
The versions between were development builds and were not published, with
one exception: tags v0.5.0 to v0.7.0 were public for a short time and were
withdrawn, and those numbers will not be used again.

The development between 0.2.0 and this release is not in this repository's
git history. This changelog and the advisories in [SECURITY.md](SECURITY.md)
are its record.

### Added

- **Session names.** A session has a generated name (`spectral-willow`) or
  one given with `--name`, and `-s` takes a session ID, a name or a host. A
  name or a host resolves only where this client bound it, through the SSH
  target you typed (`~/.hauntty/targets.json`); a name that only a daemon
  reports is refused (`unbound_ref`) and nothing is sent.
- **`exec --json`**: one JSON object per command, with a documented schema;
  failures are JSON too. `--raw` prints only the command's stdout and exits
  with its code.
- **`exec` options**: `--script` runs a local script in a subshell
  (`--inline` in the session shell); `--cwd` sets the directory for one call;
  `--max-lines`, `--tail` and `--meta-only` bound what is returned; `--queue`
  waits behind a running command on purpose.
- **Secrets out of the record.** `--stdin-file` feeds a payload to the
  process without recording it, and recorded output that echoes it is
  masked; `--redact` masks credential-shaped text. Masked output is not
  readable until it is masked.
- **Long output in parts.** A `read` response carries at most a frame's
  worth of lines and says in `next_offset` where the rest starts; `hauntty
  read`, the inlined output of `exec` and `logs` follow it.
- **`wait --file --match`** and **`wait --until 'CMD'`**, beside `--pid` and
  `--seq`.
- **`push` and `pull`**: small files over the session's channel, atomic,
  sha256-verified, at most 16 MiB.
- **Leases.** A session lives while its client can reach it: the SSH
  forwarder holds a lease on the daemon, and a daemon with no lease and no
  activity for five minutes ends its sessions and exits, unless a command is
  running.
- **`--idle` and `--max-age`** each mean one thing: `--idle 0` closes every
  auto session of yours on `ask`, `run` and `gc`, and `--max-age 0` accepts
  no saved census on `ask`, `inventory` and `exec --on-ask`.
- **`hauntty corpus`** prints the command log of the machine it runs on;
  an entry over 1 MiB or a line that is not JSON is skipped and counted on
  stderr.
- **`hauntty upgrade`**: a plan of which hosts run an older daemon, carried
  out with `--yes`, which re-creates sessions by name; `connect --upgrade`
  for one host. Daemons report their version, and `list` and `connect` say
  when a running daemon is older than the deployed binary.
- **`hauntty guide`**: the operating rules for the running build, embedded
  in the binary: a brief by default, every rule with `--contract`, the full
  guide with `--full`. A site can append its own rules in
  `~/.hauntty/guide.local.md`. The brief's rules are one line each in
  capitals with the remedy (never cut, filter, redirect or parse hauntty's
  output; one call per kind inside a guest; every question in one `ask`; a
  fact the keys card does not list is not in the census; a change by handle
  with `--verify`; the report with `fill`; secrets on stdin), stated in the
  same words in the contract, the agent guide and `AGENTS.md`, and no
  shipped example or help text pipes hauntty's output into a filter (a test
  holds both); where the tool sees one broken as it happens, it says so in
  one line on stderr and goes on.
- **`hauntty health`** (load, pressure, memory, NVIDIA GPUs through NVML or
  `nvidia-smi`) and **`hauntty capabilities`**.
- **A guest's reply is bounded inside the guest** (3 MiB − 64 KiB, stdout
  and stderr together, compressed where the guest has gzip), so a large
  output no longer makes libvirt drop the domain's agent channel; a cut
  reply says how much was written and how much came back.
- **GPUs as census facts** (`inventory --health`, kinds `gpu` and `gpu-mig`
  in `ask`). Cards are listed from the PCI bus, so each one is counted
  whatever holds it, and says where it is: on the host, split into MIG
  instances, carved into mediated devices, passed whole to a running guest,
  or unbound. A card passed to a guest is read in that guest, through its
  agent. Temperature, power and throttle reasons are judged against the
  card's own limits and raise named flags. A reading the driver did not give
  is absent and says why (`util_note`), never a zero
  ([ADR-0008](docs/adr/0008-health-and-host-first-gpu-census.md)).
- **`hauntty inventory`**: a live census of virtual machines, containers
  (docker, podman rootful and rootless, Kubernetes), systemd units and
  listening ports attributed to what owns them. Every probe records its
  source and whether it could read, and `visibility` says whether the census
  is complete. Facets on request: `--unit`, `--pkg`, `--kernel`, `--health`
  (a health line per machine, and GPUs listed from the PCI bus with where
  each card is placed). Fleet views: `--each`, `--flat`, by fact (the
  default from three machines), `--diff` against a saved census.
- **The census output is a data contract**: `docs/census-contract.md` and
  JSON Schemas under `docs/schema/`, printed by `inventory --contract` and
  `inventory --schema` (`exec --schema` for the fan-out), and held by golden
  files. From three machines the default view is by fact, exceptions first,
  and `--diff` on a fleet groups identical changes.
- **`hauntty kernel`** (kernel errors from the journal or `dmesg`) and
  **`hauntty logs`** (a bounded tail of a container's log).
- **Guests without SSH.** From a session on a libvirt hypervisor, `hauntty
  guest ls | exec | push | pull | deploy` reach a guest through its
  qemu-guest-agent, with no guest credentials or network: one bounded
  request and response, as root in the guest, never a session. A census
  inside guests (`inventory --guests`) needs nothing of hauntty's there: by
  default it runs one read-only script over the agent. `--vm-match` bounds
  every guest fan-out and is enforced by the client; `--guest-parallel` sets
  the guests in flight and halves under the hypervisor's pressure.
- **Answers instead of raw material**
  ([ADR-0010](docs/adr/0010-answers-not-raw-material.md)). `hauntty ask
  <targets> '<query>'` answers questions about machines, `hauntty run
  <targets> '<command>'` runs a command on exactly the machines named
  (`--read-only` or `--change`, with `--verify` proving a change before and
  after), `hauntty fill` writes a report from references to answers, and
  `hauntty changed` diffs the targets against your first look. Targets are
  resolved to one explicit list of machines before anything runs, and a
  machine that cannot be read or run in stays on the list with its reason.
  Under them: a query grammar over the census (`inventory --ask`), a
  published port that names its container and per-machine `count` lines, a
  fan-out to the machines an answer names (`--on`, `--on-ask`,
  `--guests-only`, `--dry-run`), one line per distinct result of a fan-out
  (`--by-line`), the class table (`--by-class`), agreements the operator
  declares normal (`--agree`), outputs shaped for an agent (`--profile`), and
  `--connect`, `--once` and `--from last`. An answer names a machine unread
  only for a part of the census the question needs, and a long answer keeps
  its rarest lines. A `run --read-only` on more than one machine waits a
  short time for each machine unless `-t` is given, and names a machine that
  did not answer in time. A question that cannot be answered as written is
  reported in its place while the others of the call are answered, and
  `hauntty ask --keys` lists every kind and key. A question collects only
  what it needs, inside the guests too (a question about `vm` lines enters
  no guest), and each machine's census says what it read (`collected=`): a
  part it did not read is named unread, never counted as none. A listening
  port says what started its process (`origin=`: a unit, a user's unit, a
  container, systemd's socket activation, a login session, or none), and a
  guest's listeners are read with `ss` where it has one. A container's
  restart count and policy, exit status and addresses are census facts
  (`ctr restarts>0`, `ctr ip=<addr>`). In the agent profile an answer is
  written compactly (`ask v2`): the machines not read once per call, on one
  line with their reasons, then each answer's lines, the rarest first, each
  the thing and the keys asked; the census contract states every form of an
  answer's header and an ask's exit status. After a question, the next step
  offered is read-only. No daemon or wire change.
- **macOS on Apple Silicon as a remote host.**
- **A record of every command that ends**, in `session.log` and
  `~/.hauntty/corpus.jsonl`, also when it ended without an exit code of its
  own; the line says how (`ended`).
- **`hauntty completion install`** writes the shell completion script.

### Changed

- **A busy session refuses a second command** (`error_code: session_busy`);
  0.2.0 queued it. `--queue` queues on purpose.
- **`waiting_input` is reported only on proof** that a process is blocked
  reading its terminal (Linux). A process the daemon's account cannot
  inspect, such as `sudo` at its password prompt, is `unknown` with a
  `state_reason`, and `-y` does not answer it.
- **`kill`** ends a spawned session alone and refuses a primary while other
  sessions live, unless `--daemon`; the daemon enforces the same rule.
- **`--script` runs in a subshell** by default; it ran in the session shell
  in 0.2.0.
- **Shell completions are written only by `hauntty completion install`**,
  never as a side effect of the first command.
- **Builds are reproducible.** `-trimpath`, the commit time as the build
  date; CI builds every change on a Linux x86-64 and a macOS arm64 runner and
  requires the same bytes. Release binaries are built only by
  `.github/workflows/release.yml` from a tag, with an SBOM per binary,
  `SHA256SUMS`, a Sigstore signature of the checksums and a build provenance
  attestation per binary.
- The module's code moved under `internal/`; hauntty has no Go API.
- Go 1.27.4 or newer to build.

### Fixed

- An exit-code file caught mid-write was read as success. It is written
  beside its name and renamed.
- A queued command that reached its `-t` deadline interrupted the command
  running ahead of it. It is withdrawn without touching anything else.
- After a deadline on a shell builtin (`read`), the shell stayed redirected
  into that command's record. Each command now runs with redirections of
  its own.
- A command blocked on a network socket was reported as `waiting_input`, and
  `-y` typed `yes` at it.
- `exec` reported success when a daemon's reply carried no exit code.
- `exec` let a caller reuse a sequence number and overwrite that record; it
  is refused (`seq_used`).
- Records are opened with the same checked open as `pull`, so a FIFO
  planted in a record directory cannot block the daemon.
- `uninstall` failed on a host where another account had a socket name in
  `/tmp`. It now stops only the calling account's daemon and removes only
  what that account owns, staged binaries included.

### Security

hauntty adds no network listener, credential or cryptography of its own:
the account the daemon runs as is the trust boundary
([SECURITY.md](SECURITY.md)). Within that model, this release:

- **Treats what a daemon or a remote host reports as input.** Session IDs,
  names and platform answers are validated before they are printed for
  `eval`, offered as completions, passed to `ssh` or turned into a path, and
  `list` escapes what it prints. A session name or a host selects a daemon
  only through the client's own record, never through a daemon's report: a
  host ref is the target typed at `connect` or its host part, and the host
  name a daemon reports is shown, never matched.
- **Keeps other local accounts out of `/tmp`.** The client dials only
  sockets of its own account and checks the listener's account with the
  kernel after connecting (`SO_PEERCRED`, `LOCAL_PEERCRED`). On the remote
  host the forward ends at the daemon's own socket under `~/.hauntty`, and
  `/tmp/hauntty` runs only if it exists, has one hard link and is the
  account's own regular file that no one else can write.
- **Keeps records private**: `~/.hauntty` and every record are readable by
  their owner only.
- **Runs a guest-side binary as root only when it is trusted**: its digest is
  vouched for, or only root could have placed it, and it runs from a
  root-private copy whose digest is checked again.
- **Contains faults**: a malformed request or guest reply costs that
  connection or that guest, never the daemon's sessions. The parsers of
  input from the other side have fuzz targets that run on every change.

Three advisories record weaknesses found and fixed in the development
builds: HSA-2026-001, HSA-2026-002 and HSA-2026-003
([SECURITY.md](SECURITY.md#advisories)). Earlier versions were not examined
again against them: treat 0.2.0, the withdrawn v0.5.0 to v0.7.0 and every
other version before 0.11.4 as affected by all three, and upgrade.

### Known limits

- `run --change --verify`, `fill` with targets and `changed` around a real
  change are tested against scripted daemons and by the end-to-end suite on
  its generated hosts; they have not yet been run on real hosts
  ([docs/validation.md](docs/validation.md#census-answers)).
- `exec` and `guest exec` exit 0 when the command ran, whatever its exit
  code: read `rc` (`exec --raw` exits with it).
- `connect --upgrade` from a client that has no record of the running
  daemon replaces the remote binary and is then refused; the daemon keeps
  running the old build until `connect --sid <SID> --upgrade` restarts it.
- For one machine of a saved census there is no view of its own: ask about
  it by name (`hauntty ask <path> '<kind>'`), or read its lines in the saved
  file, which all start with its path.

## [0.2.0] - 2026-05-31

Durability hardening. This release reworks process monitoring, session
lifecycle, and concurrency so hauntty behaves predictably under real
multi-session load, and adds a deterministic completion gate so agents stop
polling with `sleep` + `ssh … ps aux | grep`.

The wire protocol changes are additive and backward compatible (new fields are
omitted when empty). A new-version client talking to an old daemon will get an
"unknown op" error only for the new `wait` operation.

### Added
- **`hauntty wait`** — block until a process exits (`--pid`) or a command
  completes (`--seq`). The daemon waits locally against `/proc` on the remote
  host, replacing the `sleep N; ssh host "ps aux | grep proc"` polling pattern
  with a single deterministic call.
- **Background-process surfacing** — when a command leaves `&` jobs running,
  their PIDs are reported as `background_pids` on the `done` message and in
  live status, so the caller gets a real handle instead of a premature "done".
- **Self-healing sessions** — if a session's shell dies (e.g. the command ran
  `exit`), the daemon rebuilds a fresh PTY + bash under the same SID and tells
  the caller the shell was reset (cwd/env lost) instead of silently failing.
- **Per-exec hard deadline** — `exec -t <dur>` is now plumbed through the wire
  protocol to the daemon (previously the CLI flag only bounded the client).
- Peek output now filters internal wrapper bookkeeping (`### CMD/END`, the
  `source` line); `attach` still streams raw PTY for full fidelity.

### Changed
- **Process monitoring tracks the terminal foreground process group** (`tpgid`)
  instead of enumerating all of bash's children. Classification, CPU%, I/O, and
  the reported PID now reflect the command actually running in the foreground —
  immune to background jobs and leftover children from prior commands.
- Runaway commands at the hard deadline are terminated by their **foreground
  process group** (SIGTERM → SIGKILL); the wrapper still records the real exit
  code (e.g. `143` for SIGTERM) rather than a synthetic `-1`.
- Wrapper injection is **verified** via a readiness nonce before the first
  command runs (replacing a fixed 100 ms sleep that raced on loaded hosts).
- The command's working directory is captured by the wrapper (written before
  the `rc` file) instead of by writing `pwd` to the PTY — no race, no peek
  pollution, no fixed sleep.
- Concurrent commands on the same session are monitored in order: a queued
  command's monitor waits until it is the oldest running command before
  sampling, so it never observes another command's foreground group.
- Spectator (`attach`) writes are non-blocking, so a slow/stalled spectator can
  no longer back-pressure and freeze the session's PTY.

### Fixed
- Background processes (`cmd &`) no longer cause a premature/incorrect "done"
  with the wrong child PID.
- `read -p` and other stdin-reading commands are now detected as prompts
  instead of hanging as `idle` until timeout (a lingering background child used
  to mask detection).
- A dead session (zombie shell after `exit`) is no longer reported `[alive]`
  while silently swallowing commands; liveness is read from `/proc` state.
- Shell recovery no longer sends a blind `exit` that could kill a healthy,
  non-nested session (the "recovery storm" under load).
- CPU% no longer overflows when the set of monitored processes changes between
  samples (now a sum of per-PID jiffy deltas instead of subtracting totals).
- The daemon removes its socket and `/tmp` symlink on shutdown.
- Spawn enforces the session cap atomically (no check-then-add race).

### Security
- The daemon socket and per-command (`cmd.N.pending`) files are created `0600`.
- Pending command files are removed immediately after the wrapper consumes
  them, shrinking the window in which command text (possibly containing
  secrets) is persisted on disk.
- Socket authentication (a nonce/token handshake) is still **not** implemented —
  see [SECURITY.md](SECURITY.md). Continue to treat the daemon's UID as trusted.

### Internal
- Added race-tested integration coverage driving real bash on a PTY: 21
  tests, all run under `go test -race`, in what are now
  `internal/daemon/{procmon,integration,wait}_test.go` (the paths have
  moved since this release; the file of concurrency tests it also named is
  gone). Added GitHub Actions CI (`go vet`, `go test -race`,
  cross-compile build).

## [0.1.1] - 2026-03-11

### Changed
- Documentation: restructured the README, added the sessions/SID concepts and a
  fleet-orchestration walkthrough.

## [0.1.0] - 2026-03-09

Initial public release.

### Added
- Self-deploying single static Go binary: `hauntty connect user@host` SCPs the
  binary, starts the daemon, and forwards the Unix socket over SSH.
- Persistent, observable shell sessions on remote hosts (PTY + bash) with their
  own CWD, environment, and `session.log`.
- Parallel sessions within one daemon (`spawn`), addressed by SID and `--target`
  (up to 16 per daemon).
- Deterministic command state via `/proc` (`stat`, `wchan`, `io`): `running`,
  `waiting_input`, `io_wait`, `idle`, `done`.
- Line-delimited JSON wire protocol over the Unix socket.
- Commands: `exec`, `read`, `peek`, `attach`, `poll`, `list`, `kill`, `spawn`,
  `clean`, `uninstall`, `corpus`, `version`.
- Centralized command corpus log (`corpus.jsonl`) with filtering.
- Shell-completion auto-install, SSH keepalive, version stamping.

[0.11.7]: https://github.com/sch0tten/hauntty/compare/v0.11.4...v0.11.7
[0.11.4]: https://github.com/sch0tten/hauntty/releases/tag/v0.11.4
[0.2.0]: https://github.com/sch0tten/hauntty/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/sch0tten/hauntty/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/sch0tten/hauntty/releases/tag/v0.1.0
