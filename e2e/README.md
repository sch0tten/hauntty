# End-to-end suite

The unit and integration tests run hauntty's packages in-process. This suite
runs the built binary the way it is used: `hauntty connect` over real ssh to
hosts that have never seen it, then every verb against those hosts, with the
results checked against facts that were generated before the hosts existed.

## What it proves

- **The bootstrap works from nothing.** Nodes start with sshd and no hauntty.
  `connect` copies the binary, starts a daemon and forwards its socket.
- **Each verb does what the contract says**, case by case: `exec --json`
  (streams, rc, cwd, env, `--cwd`, `--raw`, `--script`, `--inline`, deadline,
  busy/queue, large output), self-healing after `exit`, re-attach after a
  dropped connection, `spawn`/`kill`, `wait --pid/--seq/--file`, `read` and
  its input validation, `--stdin-file` and `--redact`, `push`/`pull`,
  `health`, `inventory`, leases, version skew and both upgrade paths.
- **Deadlines end the right thing.** A deadline ends the whole command
  line: no statement after the stopped one runs, in a list or a loop, on
  `exec` and on a `run` row, and the same shell answers the next command. A
  builtin that blocks the shell itself (`read`) is ended by interrupting
  the shell (rc 130), in the same directory and environment; a command
  still queued at its deadline is withdrawn, never runs, and the command
  ahead of it finishes untouched.
- **Output longer than a frame is read in parts.** A 44 MB stream is asked
  of the daemon one raw request at a time: each response fits in a 32 MiB
  frame and carries `next_offset`, and the parts add up to the stream.
  `hauntty read` returns all of it, checked by digest against the record on
  the node.
- **A site's addendum to the guide is taken only as the operator's own
  file.** `guide`, `--contract` and `--full` append `~/.hauntty/guide.local.md`
  under its heading; a group- or world-writable file, a symlink and a file
  over 16 KiB are left out with the reason on stderr and the guide unchanged.
- **Another account's files in `/tmp` are never used.** On a node with sudo
  the suite plays a second account (`svc`) that runs a daemon of its own and
  puts sockets that answer as that daemon at the well-known names: under an
  ID it made up, and under the ID of this account's daemon after that daemon
  exited. `connect --sid` refuses each of them and leaves no forward, and a
  plain `connect` starts a daemon of this account's own. A `/tmp/hauntty`
  made group-writable is replaced, not run; one that `svc` put there is
  neither run nor replaced; one with a second hard link is replaced by a
  copy with one link, not run. A process of another account on the client
  that is named `ssh` and carries this account's socket path is not taken
  for a forwarder: `clean` ends nothing.
- **`uninstall` touches only the calling account.** Another account's daemon
  and its files at the `/tmp` names survive it, as does a process that only
  mentions the daemon's command line; this account's daemon, binary, socket
  names and staged binaries are gone.
- **Text a daemon reports reaches the terminal escaped.** A session whose
  name and working directory carry terminal control sequences is listed
  with no control byte in the client's output.
- **Exactly one of several simultaneous commands on one session runs**; the
  others are refused `session_busy` behind it and leave no record.
- **A secret is not readable while its masks are pending.** `read` of a
  masked command's output is refused while the command runs, although the
  record on the node holds the secret at that moment, and served masked
  once it completes.
- **hauntty leaves nothing it was not asked for, and nothing after
  `uninstall`.** No verb writes a completion script, on the client or on a
  node; `completion install` writes exactly the file it names. After
  `uninstall` plain ssh finds no process, binary, socket link or state
  directory on the node, the client has no forwarder or socket for it, and
  `connect` starts from nothing again.
- **Reports match an independent truth.** What `inventory` says about a node's
  listeners, owners, processes and what started each listener (`origin`) is
  compared with the answer key; what a command recorded, and the cgroup an
  origin is read from, are checked on the node over plain ssh, outside
  hauntty.
- **The front door does what an agent is told it does.** `ask --keys` is the
  whole question vocabulary in about 1 KiB and contacts nothing; a call with
  one bad question answers the others, reports the bad one in place with the
  query to run instead and exits 2, and a call with only bad questions
  contacts nothing; a node whose containers cannot be read is named unread
  for a container question, never counted; `origin=` answers as the key
  says; a question after the first look collects only its parts and each
  machine says which (`collected=`); with `--json`, stdout is one document
  while sessions are opened and closed; a read-only `run` on several machines names the machine that did
  not answer within the 20 s default, with the call that waits longer, and
  the command is stopped there; and the verified change runs as the brief
  teaches it: an answer's handle as the target, `run --change --verify`
  with its proof on every node, `changed` showing the change against the
  first look, and `fill` writing the report from the handles (a listener is
  started and stopped again).
- **A stated change is planned, rehearsed, rolled out, proved and undone.**
  `ensure` with a spec on every node: the plan writes nothing, `--yes` is
  refused until the cohort is rehearsed, the rehearsal leaves its canary as
  it found it, the roll-out writes the file whole on every node (its digest
  and mode checked over plain ssh), the proof goes into a report with
  `fill`, and `undo` puts every node back, a file that was there before to
  its previous bytes and mode. It is the only case of `ensure` and `undo`,
  which are experimental: no step fails in it, no deadline passes, and no
  recipe runs ([what holds the rest](../docs/validation.md#stated-changes-ensure-undo)).
- **The census is honest about its vantage.** Nodes differ in what `ops` can
  read (full sudo, no sudo, sudo without `CAP_SYS_PTRACE`; some carry a Docker
  socket `ops` cannot open). The expected `access`, `sources` and `visibility`
  for each are part of the key — a process the census cannot know must be
  absent from its row, and a runtime it cannot read must be a named blind spot.

It does not cover libvirt guests (`hauntty guest`, `--via-agent`), GPUs,
systemd units, container censuses or macOS hosts: the estate has none of them.
What only a guest or a container shows is therefore not exercised here: a
guest's `reply` (compressed or plain), a question that enters no guest, the
container keys' values (`restarts=`, `exit=`, `ip=`; the keys themselves are
asked), and origins other than `none`.

## Running it

    e2e/run.sh

Requirements: `go`, `bash`, and `podman` or `docker` able to pull
`debian:12-slim` and reach a Debian mirror once, to build the image. About
two minutes.

| Variable | Default | Meaning |
|---|---|---|
| `CONTAINER_ENGINE` | `docker` if installed, else `podman` | Which engine to use |
| `E2E_NODES` | `3` | Number of nodes. Three or more covers every node flavor |
| `E2E_SEED` | `1` | Estate seed |
| `E2E_KEEP` | `0` | `1` leaves the estate up; `e2e/run.sh down` removes it |
| `E2E_ONLY` | | Regexp: run only matching cases (the connect cases always run) |
| `E2E_WORKDIR` | fresh temp dir | Build output, answer key, logs. Must be outside the repository |
| `E2E_SUBNET_PREFIX` | `192.0.2` | First three octets of the estate's /24 |
| `E2E_TIMEOUT` | `15m` | Driver deadline |

The exit status is non-zero if any case failed. On failure the work directory
is kept: `logs/driver.log` has every command the driver ran with its output,
`logs/<node>-hauntty.log` is each daemon's log, `estate/estate.json` the key.

### What it touches

Everything the run creates is named `hauntty-e2e-*` (containers, one network,
one image) and teardown removes exactly those. No volumes are created. The
base image stays in the engine's cache. One estate per engine at a time: a new
run replaces a kept one.

Nothing of the invoking user's is used. The ssh key pair and the host key are
generated per run inside a container; files reach the containers with `cp`,
not bind mounts; every `hauntty` command runs in the client container, so the
sockets and state it creates (`/tmp/hauntty-*.sock`, `~/.hauntty`) are that
container's. The driver refuses to start anywhere else.

The network is created `--internal` on `192.0.2.0/24` (RFC 5737), with fixed
addresses: client `.10`, nodes from `.11`.

## Layout

    run.sh                  entry point: build, start the estate, run, tear down
    image/                  the one image (Debian slim + sshd, socat, sudo, tini)
    estate/estate.go        the generator: definition, provisioning, answer key
    estategen/              CLI that writes one generated estate to a directory
    harness_test.go         case runner, command runners, parsers
    e2e_test.go             TestE2E: the ordered list of cases
    cases_*_test.go         the cases
    KNOWN_FAILURES.md       cases that fail today, with reproductions

Every Go file carries `//go:build e2e`, so `go vet ./...` and `go test ./...`
at the repository root do not see this directory. To work on it:

    go vet -tags e2e ./e2e/...
    go test -tags e2e ./e2e/estate     # the generator's own tests

## How the answer key is generated

`estate.Generate(seed, nodes, subnetPrefix)` is the only source. From one
PRNG stream (splitmix64, so a seed means the same estate on any Go version)
it draws, per node: a machine id, three listening services and their owners,
bind addresses and ports, one service that crashes at start with a known exit
code and stderr line, four files with known content and modes (one root-only),
a log of 120–220 lines with or without one planted `ERROR` line, a sudo
flavor, and whether a root-only Docker socket is planted. Fleet-wide it places
one `e2e-beacon` service on exactly one node.

Every listener of a node is started by the image's entrypoint, in a
container `run.sh` creates with a cgroup namespace of its own and no
systemd, so the key gives every listener whose process the census can know
the origin `none` (`estate.ListenerOrigin`).

Three things are rendered from those values and nothing else:

- `nodes/<name>/provision.sh` — what the node runs before sshd starts;
- `Expect` on each node — the census a correct hauntty reports there;
- `Answers` — the fleet questions (which node runs the beacon, which nodes
  logged an error, which censuses are incomplete, which node owns each port).

`estategen` writes them as `estate.json` plus the scripts. The driver has the
generator compiled in: it reads `estate.json`, regenerates from the seed in
it, and refuses to run if the two differ. A key edited by hand, or written by
a different version of the generator, cannot be asserted against.

The key says what is true of the estate, not what hauntty printed last time.
Where a node's flavor limits what a census can know — a listener owned by
another user on a node without sudo — the key says the row must carry no
process, and the case fails if hauntty fills one in.

One thing is set aside when comparing ports: listeners on `127.0.0.11`, which
is Docker's embedded DNS server inside every container on a user-defined
network. They are real sockets the census is right to list; they belong to
the engine, not the estate.

## Adding a case

1. Write `func caseSomething(c *C)` in a `cases_*_test.go` file. Run hauntty
   with `c.h(...)` or `c.execJSON(...)`, look at the node independently with
   `c.ssh(node, script)`, assert with `c.eq`, `c.contains`, `c.truef`
   (`c.Fatalf` ends the case). Expected values come from `c.est`.
2. Add `s.run("area/what-it-proves", caseSomething)` to `TestE2E`, before the
   lease and skew cases (they restart daemons).
3. Leave the session as you found it: cases share the primary session on the
   first node (`c.S()`), including its working directory. A case that
   cannot (it interrupts or replaces the shell) works in a session of its
   own: `c.scratchSession(name)` spawns one and kills it when the case ends.
   Anything else to undo goes in `c.cleanups`.
4. If the estate lacks the fact you need, add it to `Generate` so the node
   and the key both get it. Do not hard-code a value in a case.
5. A case must have one outcome. If it depends on timing, derive the bound
   from a constant hauntty documents (see `lease/orphan-reap`) and gate on an
   observable state (see `startSlow`), not on a sleep.

If a case exposes a bug, keep the case, register it with
`s.runCase(name, pointer, …)` and describe the bug with a reproduction in
`KNOWN_FAILURES.md`.
