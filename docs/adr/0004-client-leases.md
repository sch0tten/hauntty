# ADR-0004: Client leases on sessions

| | |
|---|---|
| Status | Implemented |
| Decided | 2026-10-20 |
| Amended | 2026-12-02: guest requests that run or write something in a guest count as activity (§2); the forward ends at the daemon's own socket, and the forwarder's fallback loop runs only for a remote binary that does not know `lease` ([Compatibility](#compatibility-across-versions)). |
| Verified | [validation.md](../validation.md#sessions-and-leases). The reaper's decisions are also tested with a fake clock (`internal/daemon/lease_test.go`, `lease_reaper_test.go`). |

Extends [ADR-0001](0001-the-operational-loop.md): a persistent session is
persistent while a client can reach it. Nothing in ADR-0001 asked for
shells that outlive their link by weeks.

## Context

Every client request is its own short unix-socket connection through an
`ssh -N -L` forward. Between requests nothing connected the daemon to the
client. The daemon could not learn that the tunnel had died, that `hauntty
clean` had removed it, or that the client's machine had rebooted. A session
lived until something killed it.

Observed on one host before this change: 16 of 16 sessions in use, which is
`MaxSessions`, 15 of them last used 4 to 11 days earlier. Each was reported
`[alive]` because its bash was alive. The next `spawn` on that host would
have been refused, with nothing named to free. The same host held 21
session directories left by daemons that had exited at reboots.

What was missing is a presence signal that spans the TCP link, so that the
link's own timeout becomes the session's.

## Decision

1. **The forwarder holds the lease.** `connect` no longer starts `ssh -N`.
   Its ssh forwarder runs `hauntty lease <sid>` as the remote command. That
   process opens one connection to the daemon, sends `{op: lease}`, writes
   one byte to its stdout every 20 s, and waits. When the TCP link ends,
   sshd closes the channel, the next write fails, the holder exits, and the
   daemon sees the connection close. When the daemon exits, the holder's
   read returns and it exits, and the ssh forwarder exits with it, so a dead
   daemon also takes its forward down.
2. **A daemon with no lease is orphaned and counts down.** The grace is
   5 minutes by default (`daemon --orphan-grace`; `0` disables reaping). It
   is measured from the later of "last lease dropped" and "last
   session-targeted request", so a client whose forwarder holds no lease
   keeps a daemon alive by using it. That covers an older client, and
   `connect --sid` against a daemon that predates leases. Requests that
   only observe (`list`, `health`, `capabilities`, `inventory`, the guest
   operations) do not count as activity. A daemon starts orphaned, so a
   bootstrap that never attaches its lease cannot leave a daemon behind.

   Amended 2026-12-02: `guest-exec`, `guest-deploy`, `guest-push` and a
   census with `--deploy` count as activity. Each runs or writes something
   in a guest as root, which is a client at work on the host, not an
   observation. Listing guests, reading a file from one and a census that
   writes nothing still do not count.
3. **Reaping is per session and waits for running work.** The reaper
   evaluates every 5 s. Once the grace has passed it ends each session that
   has no command being monitored. A session in the middle of a command is
   left for a later tick; the command is already bounded by its `-t`
   deadline (10 minutes by default). A build that outlives a dropped tunnel
   therefore finishes before its shell goes. When the last session is gone
   the daemon exits and removes its socket.
4. **The link's timeout is the session's timeout.** Each way a client can
   go away is detected within a bound:

   | How the client went away | Detected by | Lease dropped within |
   |---|---|---|
   | The ssh forwarder exited or was killed (`clean`, `kill`, a duplicate ended by a new `connect`) | sshd closes the channel | 20 s (the next heartbeat) |
   | The client's machine rebooted or shut down cleanly | the kernel sends FIN or RST | 20 s |
   | The client noticed the link loss (`ServerAliveInterval=60`, `ServerAliveCountMax=3`) | the client's ssh exits | 3 min + 20 s |
   | The client vanished without closing the connection (power loss) | sshd's `ClientAliveInterval` if set, else the kernel's TCP timers on the host | that timeout + 20 s |

   The grace follows. The first two cases end within six minutes and the
   third within nine. The last case was not measured. Its upper bound on a
   Linux host with default settings and no `ClientAliveInterval` is the TCP
   keepalive, about 2 h 11 min, which gives about 2 h 17 min in all. The
   heartbeat puts unacknowledged data on the connection every 20 s, so the
   kernel's retransmission limit (about 15 minutes with the Linux default
   `tcp_retries2`) is expected to end the connection first; that has not
   been verified.
5. **The state is visible.** `list` prints `idle=` for each session, from
   `last_active`, which is stamped on `exec` and `input`. For an orphaned
   daemon it prints `! no client lease held — this daemon reaps its sessions
   and exits at HH:MM:SS unless a client reconnects`. `list -v` prints each
   daemon's lease count and grace. The daemon logs every lease taken and
   dropped, and every reap with the idle time.

## Compatibility across versions

A client and a daemon of different ages still work together. A daemon
that predates leases answers `unknown op`, and the holder keeps the forward
up without a lease; nothing is torn down. A remote binary that does not
know `lease` gets the forwarder's fallback, `|| while echo; do sleep 20; done`,
which keeps the forward up (amended below). A client that predates
leases forwards with `ssh -N`: the daemon then stays alive on activity
alone, `list` shows the countdown, and reconnecting with a current client
leases it. The client's side of this is in
[protocol.md, compatibility](../protocol.md#compatibility-with-an-older-daemon).

Amended 2026-12-02: the fallback above also ran after a holder that knew
`lease` had exited because it refused the socket it found, which kept a
forward up to a socket that was not the account's. The client now runs the
heartbeat loop only when the remote binary's `lease --help` lacks
the verb's usage line, so a holder that refuses ends the forward. The
forward itself ends at the daemon's own socket,
`~/.hauntty/<sid>/hauntty.sock`, which the client checks before it
forwards, instead of `/tmp/hauntty-<sid>.sock`
([security model](../security-model.md#other-local-users-and-tmp)).

## Consequences

- Persistent now means reachable, plus five minutes. A caller that relied
  on a session surviving its machine's reboot for hours loses that.
  `connect` is idempotent, so re-establishing is one call. Work that must
  outlive every client belongs in `systemd-run`, as the agent guide already
  says.
- The change is in the daemon, so every daemon had to be restarted once to
  adopt it. After that each daemon is leased by the forwarder that
  `upgrade` re-establishes.
- Four defects found with the same observation were fixed in the same
  release:
  - Deploy copies the binary beside its destination and renames it into
    place. Copying onto the path of a running executable fails with
    `ETXTBSY`, so `connect`'s deploy against a running daemon had never
    worked.
  - `upgrade <host>`, for a host with no local forward, asks the host for
    its daemon's state and stops the daemon through the remote CLI. Before,
    it read such a host as having no daemon.
  - The forwarder is found by process name (`ssh`) and arguments. Before,
    a shell whose command line mentioned the socket path could be matched
    and interrupted.
  - `clean` ends duplicate forwarders for one socket and keeps the newest.
- Not done, on purpose: an idle limit for sessions that are leased. They
  are reachable, cost one bash each, and `idle=` makes them visible; they
  are killed on purpose.

## Open

- At the session limit, name the idle sessions or evict one; remove session
  directories left by exited daemons: [ROADMAP.md](../../ROADMAP.md),
  Sessions and connect.
