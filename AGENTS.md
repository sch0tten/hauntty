# AGENTS.md: working in the hauntty repository

For a coding agent or a contributor who changes hauntty. It says what the
project is, where things are, how to build and test, which rules are safety
and not style, and which documents change together.

An agent that uses hauntty to reach remote hosts wants a different text: run
`hauntty guide` (the 3.5 KiB brief, the one to keep in context); `hauntty guide
--contract` has every rule, and [docs/agent-guide.md](docs/agent-guide.md)
the procedures. Every
document is listed in [docs/README.md](docs/README.md).

When you drive hauntty yourself while working here (the end-to-end estate,
a host of yours for [docs/validation.md](docs/validation.md)), the brief's
rules hold for you, in its words; the contract gives the reason for each:

- NEVER CUT OR FILTER hauntty OUTPUT (`| cut`, `| head`, `| grep -v`): it
  is bounded already; ask a narrower question.
- NEVER REDIRECT hauntty OUTPUT TO A FILE: it is bounded (24 KiB); print it.
- NEVER WRITE A PARSER (python, awk, jq) OVER A CENSUS: `hauntty ask` it.
- DO NOT PARSE JSON UNLESS YOU ASKED FOR IT: output is lines (one host's
  run opens with `rc=`).
- ALWAYS PUT EVERY QUESTION IN ONE `hauntty ask`: a follow-up never needs a
  new sweep.
- ALWAYS ASSUME A FACT THAT IS NOT IN `hauntty ask --keys` IS NOT IN THE
  CENSUS: go to `hauntty run`, do not search the guide.
- NEVER LOOP ONE COMMAND PER ITEM INSIDE A GUEST: one call per kind
  (`podman inspect` on all ids, one `systemctl`).
- NEVER COUNT AN UNREAD OR SHUT-OFF MACHINE AS CLEAN: copy the `[u1]` line.
- ALWAYS SEND A CHANGE WITH A HANDLE AND `--verify` (step 3): `{{a1}}` is
  what the answer named.
- ALWAYS WRITE THE REPORT WITH `hauntty fill`: machine lists come from
  `{{a3}}`, never from typing.
- NEVER PUT A SECRET IN A COMMAND: pass it with `--stdin-file F` (never
  recorded).

When you change machines with `hauntty ensure` (a stated change: a plan,
a rehearsal, a roll-out, an undo), three more rules hold; they are not in
the brief (its budget is spent on the measured rules), and the contract
gives the reason for each:

- NEVER SHIP TO A COHORT WHAT WAS NOT REHEARSED ON ITS CANARY: plan with
  `hauntty ensure`, `--rehearse` on the plan, then `--yes`.
- ALWAYS VALIDATE BEFORE RELOAD: the daemon's own syntax check
  (`rsyslogd -N1`, `nginx -t`, `sshd -t`) before anything reloads it.
- ALWAYS STATE WHAT THE PROOF DOES NOT SHOW: `not-shown` in a spec,
  `--not-shown` with the flags.

A rule is changed in the brief first (it is judged there, by how often
agents break it), then in the same words in the contract, the agent guide
and this list:
`TestTheBriefRulesAreTheSameWordsEverywhere` fails otherwise. The three
rules of a stated change are held the same way, from `changeRules` in
`internal/cli/guide_flow_test.go`.

## What hauntty is

Persistent, observable shell sessions on remote hosts, for AI agents. One Go
binary is the client on the operator's machine and the daemon on each remote
host. The client copies the binary to the host over SSH, starts the daemon
there and forwards its unix socket. The daemon keeps bash sessions on PTYs,
records every command and its output, and reports process state from `/proc`.

On a hypervisor the daemon can also reach libvirt guests through their
qemu-guest-agent, without ssh in the guest. That path carries bounded
requests, as root, and never a session.

hauntty has no authentication of its own. SSH carries the connection, and the
account the daemon runs as is the trust boundary ([SECURITY.md](SECURITY.md);
the reference is [docs/security-model.md](docs/security-model.md)).

The build is cgo-free. A remote host needs bash, and glibc on Linux (amd64 or
arm64). A macOS host on arm64 also works; there a command waiting for
terminal input is not detected (`internal/daemon/procmon_darwin.go`). GPU
telemetry is chosen at run time: NVML if the driver's library loads, else
`nvidia-smi`, else none.

## Where things are

| Path | What it is |
|---|---|
| `main.go` | Entry point. Receives the version stamp and embeds `docs/agent-guide.md` |
| `internal/cli/` | Every verb, session resolution, fan-out over sessions and guests, staged runs, saving and loading censuses, stated changes and their undo (`ensure`, `undo`; experimental). Also `guide_brief.md` and `guide_contract.md`, compiled into the binary |
| `internal/census/` | What is read from a census: the flat, by-fact, summary and class views, the diff, `--ask` answers, agreements, and the data-contract registry with the contract document and JSON Schemas generated from it. No flags, files or sockets, and nothing of package `daemon` |
| `internal/daemon/` | What runs on the remote host: sessions, command monitoring, `/proc` classification, leases, output masking, file transfer, the census collectors, the libvirt and guest-agent transport |
| `internal/protocol/` | Request and response types, the line-delimited JSON codec, size limits, the socket dial that checks the name's owner and the listener's account, and the census vocabulary the daemon and package `census` share (field values, request name rules, `BuildVisibility`), and `ShellQuote`, the one shell quoting rule |
| `internal/redfish/` | `hauntty bmc`: a server's BMC read over Redfish, GET only, and the inventory made of it. Nothing of sessions or daemons |
| `internal/sshx/` | Deploying the binary, starting the daemon and forwarding its socket, by running the system `ssh` and `scp` |
| `internal/osguard/` | The only place that signals a process the caller holds no handle for, lists processes to choose one, or removes or renames a file |
| `internal/testenv/` | Imported by tests only: the private root every test binary runs in, and its confinement through `osguard` |
| `internal/census/censustest/` | Imported by tests only: the census fixtures (synthetic fleets, the flat, facet and health fixtures), the golden-file comparison behind `-update` and the JSON Schema validator that the tests of `census` and `cli` share |
| `e2e/` | The end-to-end suite and the generator of the hosts it runs against ([e2e/README.md](e2e/README.md)) |
| `docs/` | [architecture.md](docs/architecture.md), [components.md](docs/components.md), [protocol.md](docs/protocol.md), [json-output.md](docs/json-output.md), [census.md](docs/census.md), the generated [census-contract.md](docs/census-contract.md) and `schema/`, decision records in [adr/](docs/adr/README.md) |
| `tools/` | `check-links.py` (Markdown links and anchors), `check-identifiers.go` (every code identifier the reference documents name exists), `third-party-licenses.sh`, `ci/` (scripts the workflows call) |

Everything is under `internal/`: hauntty has no Go API. Each package's
`doc.go` says what the package is for and what it must never do.

## Build and test

Go 1.27.5 or newer. `go.mod` states that version as the minimum (it has no
`toolchain` line): an older `go` with `GOTOOLCHAIN=auto`, the default,
fetches 1.27.5 into the user module cache, and a newer one builds with
itself. No C toolchain.

```bash
make build                       # ./hauntty, version-stamped
make build-all                   # + hauntty-linux-amd64, -linux-arm64, -darwin-arm64: what connect deploys
go build -o hauntty .            # unstamped "dev" build: connect treats it as a different version; it never stages
test -z "$(gofmt -l .)"
go vet ./...                     # CI vets with GOOS=linux and GOOS=darwin
golangci-lint run ./...          # .golangci.yml
go mod tidy -diff
go test -race -count=1 ./...     # drives a real bash on a PTY; Linux and macOS
e2e/run.sh                       # the built binary over real ssh, against generated hosts; needs podman or docker
make check-docs                  # every relative Markdown link and anchor resolves, every identifier a reference document names exists
```

The version stamp is the commit time, not the wall clock (`Makefile`), so
`connect`, which compares whole version lines, does not take a rebuild of the
running commit for a different version, and two builds of one commit with
the same Go version are meant to have the same bytes. CI checks that on a
Linux x86-64 runner and on a macOS arm64 runner: each builds twice, the
second time with an empty build cache (`make check-reproducible`), and the
digests of the two runners are then compared.

Narrower runs that are needed often:

```bash
go test ./internal/cli -run 'Guide|Contract|Budget|Brief'                  # the embedded guides: required content, the brief's byte budget (briefLimit)
go test ./internal/census ./internal/cli -run 'TestContract|TestSchemas|TestGolden' -update  # regenerate docs/census-contract.md, docs/schema/ and golden files; then review the diff
tools/ci/fuzz.sh FuzzDecodeRequest 1m                                      # one fuzz target by name (--list prints them)
tools/third-party-licenses.sh --check                                      # after adding or updating a dependency
```

The unit tests are safe on a machine that has live hauntty sessions. Each test
binary runs in a private root (`internal/testenv`) that holds its socket
directory and its `$HOME`, so `/tmp/hauntty-*` and `~/.hauntty` are neither
read nor written, and through `internal/osguard` the binary cannot list or
signal a process its own run did not start, or remove or rename a path
outside its root. Other file writes are not confined. A test that
spells out a socket path fails `TestSourceInvariants`. `e2e/run.sh` uses
nothing of the invoking user's: keys are generated in a container, every
`hauntty` command runs in the client container, and everything it creates
is named `hauntty-e2e-*`.

The end-to-end suite does not cover libvirt guests, GPUs, systemd units,
container censuses or macOS hosts ([e2e/README.md](e2e/README.md)). Those
paths are tested against fixtures and injected runners. The guest-agent
transport is tested against a stand-in hypervisor and agent that enforce
the real agent's limits (`internal/daemon/guest_agent_fake_test.go`); no
test runs against a real qemu-guest-agent. What has run against real
systems, and what has not, is in [docs/validation.md](docs/validation.md).

## Invariants that are safety, not style

A change that breaks one of these needs an ADR, not a refactor.

**Sessions and commands**

- **Shell death is the shell process exiting** (`Session.exited`, closed by a
  waiter goroutine per shell), never a `/proc` sample. A misread sample would
  restart a healthy shell.
- **Completion is the existence of `cmd.N/rc`.** The wrapper writes `cwd`
  first and renames `rc` into place, so a reader that sees an exit code also
  has a directory and a whole number. Nothing is inferred from terminal output.
- **A busy session refuses a second command** (`if_busy: "fail"`) unless the
  caller asked to queue. The check, the sequence number and the command's
  place in the session are one step under the session's lock
  (`Session.Admit`).
- **A daemon restart is never implicit.** It ends every session on the host.
  A new read-only query reaches an older daemon through a staged run instead
  ([ADR-0005](docs/adr/0005-staged-binaries.md)).
- **A command is never sent twice.** `exec --each` retries only while the
  command provably has not been delivered. After that a lost answer is
  reported, not re-run.
- **Secrets stay out of records.** The stdin payload is never written to a
  record. Masks are applied to `cmd.N/stdout` and `stderr` before `done` is
  sent, and a masked command's output does not reach the PTY buffer.
- **Every command that ends is recorded.** It gets a line in `session.log`
  and in `corpus.jsonl` that says how it ended, whether or not it wrote an
  exit code of its own. No record is loaded whole: masking and reading are
  streams.
- **The daemon guards its own sessions.** It refuses to end its primary
  while other sessions live unless the request sets `stop_daemon`, and an
  `exec` sequence number that could name an existing record (`seq_used`),
  whatever client sent the frame.
- **Nothing in package `daemon` exits the process.** The daemon ends by
  returning from `Start` (`exitFn` is `Shutdown`), so a daemon inside a test
  ends the way a real one does.

**Trust between the two sides**

- **A value from the other side is checked where it is used.** A daemon's
  report is input to the client, and a request is input to the daemon. A
  string that becomes a path, a shell word, an `ssh` argument or a line an
  operator evaluates is validated at that point, and text a daemon reports
  is escaped before it reaches a terminal
  ([security model](docs/security-model.md#what-a-client-trusts-from-a-daemon)).
- **A ref resolves only where this client bound it.** A session name, a
  host or a spawned session ID is looked up in the client's record
  (`internal/cli/bindings.go`, `~/.hauntty/targets.json`), and the daemon
  behind the recorded socket only confirms that the session is still there.
  A host ref is the ssh target typed at `connect` or its host part; the
  host name a daemon reports is shown and never matched, and `upgrade`
  never connects to it. What a daemon reports about itself never selects
  the session a ref names.
- **Only names the caller owns are dialled, signalled or executed in
  `/tmp`.** A socket name must belong to the calling account and lead to a
  socket that does, and after connecting the listener's account must be the
  caller's (`protocol.DialDaemon`). Only ssh processes of the calling account
  are treated as this client's forwarders. The remote binary and a staged
  binary must be regular files of the account, not symlinks. The remote
  binary must also exist when checked, have one hard link and not be
  writable by group or others, in a directory of root or the account that is
  sticky or not writable by others (`internal/sshx/guard.go`). A staged binary's digest is checked again in
  the shell line that runs it. The ssh forward ends at the daemon's own
  socket in `~/.hauntty/<sid>/`, never at a name in `/tmp`, because `sshd`
  makes no owner check (`internal/sshx/forward.go`).
- **Signals, process lists and removals go through `internal/osguard`.** In
  a test binary it refuses any process the run did not start and any path
  outside the run's private directory. `TestSourceInvariants` keeps direct
  calls out of the code.

**Guests**

- **`guest-file-write` goes in 64 KiB chunks** (`protocol.GuestFileChunk`),
  half the 128 KiB ceiling measured for ADR-0003. A 256 KiB chunk left
  qemu-guest-agent unresponsive until it was restarted inside the guest. Do
  not raise it.
- **Never libvirt's blocking agent timeout.** Every agent call carries a
  deadline of hauntty's own, so a stuck agent is a reported blind spot and
  not a hang.
- **No reply reaches the agent unbounded.** A command whose output is the
  answer runs in the wrapper of `internal/daemon/guest_reply.go`, which
  cuts its output inside the guest at `protocol.MaxGuestReply` (3 MiB −
  64 KiB, both streams). A reply past libvirt's 10 MiB agent buffer makes
  libvirt drop the domain's agent channel until it reconnects. Do not raise
  the bound, and do not send such a command through `agentSh`.
- **The guest-binary trust rule lives in the daemon**
  (`internal/daemon/guest_trust.go`). Everything over the agent runs as root,
  and `/tmp` in a guest is writable by any guest user. A guest-side binary
  runs only if its digest is vouched for or only root could have placed it,
  and then from a root-private copy whose digest is checked again. Anything
  else is reported `untrusted` and is not executed, not even for `version`.
- **A guest filter must not widen silently.** An older daemon drops request
  fields it does not know. `--vm-match` is therefore enforced where this
  build's code runs, and a filtered call that cannot be enforced is refused.
  Do not send a filter to a daemon and trust the answer.
- **A census writes nothing into a guest unless `--deploy` was typed.** The
  shell-probe script is read-only; `TestGuestProbeScriptIsReadOnly` holds its
  text to that.
- **What an agent permits is read** from `guest-info`, never assumed.

**Stated changes** (`ensure`, `undo`)

- **`undone` is a comparison, never an exit code.** A machine is reported
  undone only after it was read again and is as it was found
  (`leftAsFound`). Anything else says what differs, that it was not
  compared, or that nothing shows it.
- **A file is never written through a symlink at its path, and never loses
  its owner, group or mode silently.** What cannot be looked at or kept is
  `cannot`, before any write (`notWritable`). Every comparison of a file goes
  through `fileState.differs`.
- **What an undo needs is on disk before the machine is touched**
  (`internal/cli/changes.go`, `~/.hauntty/changes/`). A machine whose part of
  the record cannot be written is not touched.
- **No undo starts under a command that may still be running.** A guest's
  command cannot be stopped from outside: past its deadline, when an
  answer is lost, or when a host's shell went away under a step (no exit
  code, and the daemon does not say it never ran: `protocol.SaysNeverRan`),
  the machine is `unknown` and the roll-out stops, whatever `--max-fail` is.
  After it was undone every later `undo` compares it again, and takes it back
  again only with `--again`: the same change made again on purpose looks as
  the late command does.
- **A step with no exit code has no result.** It is never taken for a
  failure code, a proof or a state: a check that gave none (or 126 or 127)
  is unread, and a captured state is its exact bytes or an error.
- **An undo restores nothing over an edit** made since the change, in the
  run that made it too: a verify census may come between. The
  exception is a machine where the state the change left was not recorded
  (the apply failed or its end was not seen, or an earlier undo failed): an
  edit of that state made since cannot be detected and is overwritten. The
  plan and the result name it (`ensureSpec.uncompared`).
- **An undo skips the reload only in the run that made the change**, where
  that run sent neither an apply command nor the reload. A later undo always
  reloads: the service may have read the change since.
- **`ensure` adds no sudo**, not even to read.

**BMCs**

- **Only GET is sent to a BMC** (`internal/redfish`): the transport refuses
  any other method and any action target, and no Redfish session is
  created. An administrator's account must be safe to give `hauntty bmc`.
- **The BMC account goes only to the address typed, over TLS, and is never
  recorded**: not on a command line, not in output, and in a staged run only
  as the command's stdin. Nothing is sent before the certificate is verified
  or pinned, unless the caller typed `--insecure`.

**The census**

- **Detect by artifact** (a socket, a binary on `PATH`), never by running a
  CLI that might install itself. A bare `lxc` on Ubuntu installs LXD.
- **Every probe records its source and status.** What could not be read is a
  blind spot (`denied`, `error`, `unsupported`), never an empty list.
  `visibility.complete` is rebuilt after nesting, so a gap inside a guest is a
  gap in the whole census.
- **Only the resident inventory reads a host with no request in flight,
  and it never calls an agent.** It runs only in a daemon started with
  `--resident-inventory`. Its libvirt interface (`residentLibvirt`) has no
  agent and no write call, a pass is not client activity and never
  postpones the reaper, a failed read never replaces a held value, and a
  census takes a held value only while the domain's live id and state are
  the ones it was read under (`internal/daemon/resident.go`). Adding
  another unasked read, or a call to that interface, is a design decision.
- **The census does not start, stop or restart anything**, not even by
  connecting: a runtime socket that only systemd holds is socket
  activation, and nothing dials it or runs a CLI against it
  (`internal/daemon/inv_sockact.go`).
- **Text from a guest or a container is untrusted input.** It is parsed as
  framed lines and never evaluated. Files of another user's container store
  are opened `O_NOFOLLOW`, owner-checked and bounded.
- **The output formats are a contract.** Within `v1` the registry only grows.
  Renaming, removing or reordering a field is `v2`.

## What never to do

- Do not develop against a host that carries someone else's sessions. `kill`
  of a primary, `upgrade --yes`, `connect --upgrade` and a daemon restart end
  every session there. Use `e2e/run.sh`, or a host that is yours.
- Do not call a libvirt agent RPC without a deadline.
- Do not make a guest's GPU fact `no` for a definition that was not read:
  the field is left out, and the `vms/gpu` source says why.
- Do not return an empty result for something that could not be read.
- Do not move a trust decision about guest binaries into the client, or
  execute a guest-side file outside the rule.
- Do not add a daemon restart, or a wire op, to deliver a read-only query.
  Follow the staged shape: `<verb> --self --json` plus a staged run.
- Do not edit generated files by hand: `docs/census-contract.md`,
  `docs/schema/*.json`, the golden files under
  `internal/census/testdata/contract/`.
- Do not add a dependency that needs cgo. Every release binary is built with
  `CGO_ENABLED=0`.
- Do not put a real host name, address, user name, session ID or credential
  in a fixture, an example or a comment. Use hosts `node01` to `node03`,
  guests `app01`, `db01`, `gw01`, a fleet of identical guests `qa-001` and
  up, user `ops`, addresses from `192.0.2.0/24` and `198.51.100.0/24`
  (RFC 5737), and `infra.example`. New fixtures follow this; a few older
  test fixtures still use a guest name outside this set, such as `lab-old`.
- Do not describe behaviour in a guide that the code in the same commit does
  not have. The guides ship inside the binary.

## How changes are made

- **Reproduce before implementing a reported mechanism.** The mechanism in a
  bug report is a hypothesis until a test shows it.
- **A test that fails without the change.** New collectors take a command
  runner or a filesystem root, so they can be tested against fixtures.
- **Check it on a real host before release**, and record in
  [docs/validation.md](docs/validation.md) what ran and what did not.
- **A design decision gets an ADR** in `docs/adr/`
  ([index](docs/adr/README.md)). When an item ships, amend the status block.
  An ADR that changes an earlier one annotates the earlier one in place.
- **The census output starts in the registry.** A change to what `--flat`,
  `--by-fact` or `--json` print begins in `internal/census/contract.go` (or the
  marshalled type) and ends with the regenerated `docs/census-contract.md`,
  `docs/schema/*.json` and golden files reviewed in the same commit.
- **Shipped work is recorded in [CHANGELOG.md](CHANGELOG.md).** Planned work
  is in [ROADMAP.md](ROADMAP.md).
- Commit messages follow Conventional Commits and say why. Commits are signed
  off ([CONTRIBUTING.md](CONTRIBUTING.md)).

## Documents that move together

| When you change | Also change, in the same commit |
|---|---|
| A rule of the brief (its RULES block) | the same words in `internal/cli/guide_contract.md` (once, with its reason), [docs/agent-guide.md](docs/agent-guide.md) where it applies, and the list at the top of this file |
| Anything an agent can observe: a flag, an output field, an error code, a default | `internal/cli/guide_contract.md`; `internal/cli/guide_brief.md` if it is first-turn material (a test holds it to its byte budget, `briefLimit` in `guide_test.go`); [docs/agent-guide.md](docs/agent-guide.md). A verb or flag that no user-facing document names fails `TestEveryVerbAndFlagIsDocumented` |
| A wire op, a request or response field | [docs/protocol.md](docs/protocol.md) |
| What a verb prints with `--json` | [docs/json-output.md](docs/json-output.md) |
| What `--flat`, `--by-fact` or the census `--json` print | the registry, then the regenerated `docs/census-contract.md`, `docs/schema/` and golden files; [docs/census.md](docs/census.md) |
| What a daemon or a staged binary can reach, or what a client trusts from a daemon | [docs/security-model.md](docs/security-model.md); a new gap or advisory also [SECURITY.md](SECURITY.md) |
| How the parts fit, a package boundary | [docs/architecture.md](docs/architecture.md) |
| Which file or function holds a responsibility, a test seam | [docs/components.md](docs/components.md) and the package's `doc.go`; a renamed identifier also in the documents `make check-identifiers` reads |
| A design decision | a new ADR, or the status block of the one it amends, and [docs/adr/README.md](docs/adr/README.md) |
| Any user-visible change | [CHANGELOG.md](CHANGELOG.md) |
| A gap closed, or a new one found | [ROADMAP.md](ROADMAP.md); a security gap also in [SECURITY.md](SECURITY.md#known-gaps) |
| A document added, renamed or removed | [docs/README.md](docs/README.md) (`TestDocsIndexLinksEveryDocument` fails on a document it does not link); run `tools/check-links.py` |

## Where the rest is

| Question | Where |
|---|---|
| What does each verb and flag do? | `hauntty <verb> --help`; the rules in `hauntty guide --contract`, the procedures in [docs/agent-guide.md](docs/agent-guide.md) |
| How does a command travel from the client to bash and back? What is left on a host? | [docs/architecture.md](docs/architecture.md) |
| Which file holds what, and which test pins which rule? | [docs/components.md](docs/components.md) |
| Why was it designed this way? | [docs/adr/](docs/adr/README.md) |
| What is not built? | [ROADMAP.md](ROADMAP.md); security gaps in [SECURITY.md](SECURITY.md#known-gaps) |

