# ADR-0005: Staged binaries for older daemons

| | |
|---|---|
| Status | Implemented |
| Decided | 2026-11-30 |
| Amended | Before release: §2 never reuses `/tmp/hauntty`; §3 refuses symlinks and checks the cross binary's build stamp; §4 requires a session the daemon's own list confirms and a daemon that can carry a staged run, and its fallback never carries `--via-agent` to a daemon that predates the guest-binary trust rule; §6 runs a guest-side binary only under the guest-binary trust rule. |
| | By [ADR-0006](0006-scoped-guest-census.md): the staged run is where a guest filter is enforced, and a filtered census is refused when no staged run can happen and the daemon does not know the filter. |
| | By [ADR-0007](0007-census-without-a-guest-binary.md): a guest with no hauntty, or with one that cannot answer what was asked, is censused by a read-only script (§6). |
| Verified | [validation.md](../validation.md#guest-census-and-staged-runs). The guard's refusals (a symlink at the staged path, a changed digest, a stale cross binary) and the fallbacks of §4 are covered by tests only. |

Changes [ADR-0002](0002-footprint-inventory.md): a census may be taken by the client's build
running on the host, not only by the daemon's; and its "CRI: detection now, census later" is
replaced by the `containers/k8s` collector, which reaches older daemons this way. Changes
[ADR-0003](0003-guest-agent-transport.md): a hypervisor may run census collectors inside a guest
over the agent when the guest's own hauntty predates them (read-only, nothing shipped).

## Context

A running daemon keeps executing the code it started with. A restart is the only way to change
that, and a restart ends every session on the host. That rule is right for the daemon: sessions
are bash processes under its PTYs and cannot be handed to a new process.

The rule also covered capabilities that have nothing to do with sessions. A census (`inventory`)
and a kernel-log query do not need the daemon: `inventory --self` already takes the whole census
in-process with no socket (ADR-0003 built it so that a guest could be censused over the agent).
Tying "can this host report its Kubernetes pods" to "restart the daemon" made a new collector
unreachable on a shared host until every other caller was done.

The case that prompted the decision: in agent runs on two hypervisors and seven guests, two
daemons carried nine or more named sessions for four concurrent agents. The only way the
upgrade path then offered to get a new collector onto those hosts was `hauntty upgrade --yes`,
which ends every one of those sessions.

## Decision

1. **When the daemon is older than the client, the client runs its own build on the host.**
   `inventory` (and `kernel`, which has no daemon op) reads the session daemon's
   `daemon_version`. If it is older (not a rebuild of the same commit, not newer, and the client
   is not an unstamped development build), the client places a binary of its own build on the
   host and runs `<binary> inventory --self --json` (`kernel --self --json`) as an ordinary
   command in the caller's own session, in a subshell. The result says so:
   `via: "staged-binary"` and `staged {path, version, sha256, pushed, daemon_version}`. A daemon
   that is current answers with its own op (`via: "daemon"`).

2. **Where the binary goes.** `/tmp/hauntty-staged-<uid>-<version>-<sha8>`, written with the
   existing `push` op (temporary file and rename, sha256 returned and checked), mode 0755, owned
   by the session user. It never touches `/tmp/hauntty` (the binary `connect` deploys and the
   running daemon executes) or `/tmp/hauntty-agent` (the destination of `guest deploy`).
   `/tmp/hauntty` is never reused, even when it already is the client's build: another caller's
   `connect` can rename a different binary over it between the digest check and the run.

   The binary for the host's platform is the cross binary beside the client
   (`hauntty-<os>-<arch>`, built by `make build-all`). A missing one is an error that names the
   file. It must also be the client's build: the `-ldflags` stamp in its embedded build
   information (`main.version`, `main.commit`, `main.buildDate`) must equal the client's, else
   the call fails with `stale_cross_binary`. Without that check a stale file beside the client
   would be staged under the client's version label.

3. **Guarded and idempotent.** One probe command reads `uname -sm`, the uid and the digests of
   the session user's own staged files; a matching digest moves no bytes. The run command checks,
   in the same shell line that executes the binary, that the path is a regular file and not a
   symlink, that the session user owns it (`[ -O ]`), and that its sha256 is the expected one. It
   exits 97 if any check fails, and the client then stages again, once. The symlink check is
   needed because `-O` and `sha256sum` follow symlinks, so a symlink at the staged path could be
   swapped between check and execution. No invocation installs
   shell completions implicitly (that is `completion install`), so a staged run writes nothing on
   the host but its own file.

4. **Never through another caller's shell.** Staging executes commands, so it only happens in a
   session the caller named by SID or name. A host reference (`-s node02`) resolves to that
   daemon's primary session, which may be another caller's: `inventory` then falls back to the
   daemon's census and says why (`staged.note`); `kernel` refuses host references, like
   `exec --each`.

   "Named" means confirmed by the daemon's own `list`. When that round trip fails the reference
   counts as unconfirmed and nothing is staged.

   Only a daemon that honours `if_busy` and runs a subshell exec carries a staged run. Without
   `if_busy` the run would queue behind a busy shell; without a subshell, the guard's `exit 97`
   would end the session's shell
   ([compatibility](../protocol.md#compatibility-with-an-older-daemon)). Against such a daemon `inventory` falls back to the
   daemon's census with a note, and `kernel` reports the host as `daemon_too_old`.

   The fallback is a census by the daemon's code. With `--via-agent`, a daemon that predates the
   guest-binary trust rule would run guest-side binaries without it
   ([HSA-2026-001](../security-model.md#hsa-2026-001-guest-binaries-run-as-root-without-a-trust-check)).
   So whenever the staged run does not happen (any reason above, `--no-staged`, a development
   client, or a staged run that failed), such a daemon is asked for the host census only (`nest_agent: false`),
   and the census carries the blind spot `guests not censused over the agent: daemon <version>
   lacks the guest-binary trust rule (upgrade the daemon, or fix staging: <reason>)`.
   `logs --vm`, which needs that daemon census, refuses with `daemon_lacks_guest_trust`.

5. **The census says what it could not see.** A census taken by a binary that predates the
   units collector has no `units` source area. `BuildVisibility` turns that absence into the
   blind spot `units, kubernetes: not collected`, so a census of an old daemon that was not
   staged is `complete: false`, not a silent "no units, no pods".

6. **Guests stay read-only.** `--via-agent` runs a hauntty that is already in the guest
   (ADR-0003) and never ships one. When that binary predates the units and Kubernetes
   collectors, the census on the hypervisor (the staged binary, when the daemon is older) runs
   those two collectors inside the guest over the agent: the same Go code, with the agent's root
   shell as its command runner (`list-units`, `stat`, `crictl` and `kubectl` reads). The sources
   it adds carry the note "read over the guest agent". A guest that received the client's build
   (`guest push … /tmp/hauntty-agent`, or the `guest deploy` of a daemon of the client's build) is preferred
   automatically, because the search for a guest binary prefers the digest of the binary doing
   the census.

   A guest-side hauntty runs as root, and `/tmp` is writable by every guest user, so running the
   first executable found would be a privilege escalation inside the guest. A candidate runs only
   if its digest is vouched for (the daemon's own build; for `kernel --guests`, the client's
   Linux builds), in which case it is executed from a copy only root can write, or if it is
   owned by root and writable by no one else
   ([security model](../security-model.md#which-guest-binary-may-run-as-root)). Any other
   candidate is reported with `trust: "untrusted"` and never executed.

7. **Opting out.** `inventory --no-staged` takes the daemon's census as it is.

## Consequences

- **A new collector ships with the client.** Every host the caller holds a session to gets it on
  the next `inventory` call, with no restart. The daemon upgrade can wait until the host is
  quiet. `hauntty upgrade` remains the way to change what the daemon itself does.
- **A new write on hosts.** Staging puts a file of about 9 MB in `/tmp` per user and client
  build. It is written by the caller's own user through the session they already hold: the same
  reach as `push`, made automatic. [security model](../security-model.md#staged-binaries) records it.
- **The staged run is a command in the caller's session.** It appears in that session's history,
  occupies the session for its duration (a busy session is refused with `session_busy`), and
  runs with the session user's privileges (`sudo -n` where the daemon would have used it). It
  never runs in a session the caller did not name.
- **There is still one census implementation.** The staged binary runs exactly the collectors a
  current daemon would. The units and Kubernetes collectors also run unchanged over the guest
  agent; only the command runner is swapped.
- **`kernel` needed no daemon op.** It was built on this mechanism from the start and works
  against a daemon of any version that `connect` reaches. Later read-only queries should take the same shape
  (`<verb> --self --json` and a staged run) before they add wire ops.

## Alternatives rejected

- **Restart on demand (`connect --upgrade`).** It ends other callers' sessions, which is the
  problem being solved.
- **Hot-reload the daemon** (exec into the new binary, inheriting PTY file descriptors).
  Possible in principle, but it turns a read-only census into an in-place change to every
  session's process tree. Not worth it for capabilities that do not need the daemon.
- **Ship collectors as shell scripts.** A second census implementation would drift from the Go
  one, which ADR-0002 and ADR-0003 avoided. One shell query existed at this point: the kernel
  query for guests whose binary predates the verb (`daemon.KernelShellScript`), whose
  normalization rules are pinned to the Go ones by tests. ADR-0007 later added a read-only
  script for guests that hold no hauntty; it collects text, and the Go parsers stay the only
  parsers.
- **Write the staged binary over `/tmp/hauntty`.** That file is the daemon's binary, and
  `connect --no-deploy` promises to leave it alone. Two callers running different client builds
  would also overwrite each other's on every call. A path per build and per user has neither
  problem.

## Open

Both are entries in [ROADMAP.md](../../ROADMAP.md), under Guests.

- Staged files are not removed by hauntty. A reboot clears `/tmp`; a long-lived host accumulates
  one file per client build used against it.
- While a hypervisor's daemon is older than the client, `guest deploy` ships the daemon's build.
  The client's build reaches a guest through `inventory --deploy` in a staged run, or by
  `guest push`.
