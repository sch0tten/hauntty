# Security model

The reference behind [SECURITY.md](../SECURITY.md): who may drive a daemon,
what a client trusts from one, how local state is kept from other accounts,
what each privileged operation reads, writes and executes, and the details of
the advisories. The policy, the trust model in short and the list of known
gaps are in SECURITY.md. What has run against real systems, and what has not,
is in [validation.md](validation.md).

- [The security design of this version, stated plainly](#the-security-design-of-this-version-stated-plainly)
- [Who may drive a daemon](#who-may-drive-a-daemon)
- [What a client trusts from a daemon](#what-a-client-trusts-from-a-daemon)
- [Other local users and `/tmp`](#other-local-users-and-tmp)
- [Records on disk](#records-on-disk)
- [What each privileged reach does](#what-each-privileged-reach-does)
  - [Passwordless sudo in the census](#passwordless-sudo-in-the-census)
  - [The guest-agent transport](#the-guest-agent-transport)
  - [Scoped guest fan-out](#scoped-guest-fan-out)
  - [Input from guests](#input-from-guests)
  - [Reading container images](#reading-container-images)
  - [Census facets and `inventory --health`](#census-facets-and-inventory---health)
  - [The resident inventory](#the-resident-inventory)
  - [Output masking](#output-masking)
  - [`pull --sudo`](#pull---sudo)
  - [Staged binaries](#staged-binaries)
  - [`hauntty kernel`](#hauntty-kernel)
  - [Stated changes: `hauntty ensure`](#stated-changes-hauntty-ensure)
- [Advisory details](#advisory-details)

## The security design of this version, stated plainly

hauntty is built for fleet operators working inside a trust boundary that is
already established, and it deliberately adds no security machinery of its
own to it. Its only transport between the operator's machine and a host is
SSH; a guest is reached from its hypervisor's daemon, on that host, through
libvirt and the guest agent. Authenticating the operator and each host,
encrypting the channel and protecting its integrity, managing and rotating
keys, and deciding who may log in to which account are SSH's job and the
operator's (the maintainer's own fleet uses automated Ed25519 keys). hauntty
opens no listening port, stores no credential and implements no cryptography
of its own: the SHA-256 digests with which it checks binaries and
transferred files come from Go's standard library.

Inside that boundary there is one level of trust. Whoever can act as the
daemon's account on a host can drive every session of that daemon, with
that account's rights: its sudo, its libvirt access and, where it can open
libvirt's read-write socket, root in every guest whose agent permits
execution. Which agent uses which session is kept by the harness (session
names, the client's own record of what it bound, a busy session refusing a
second command), not by identity. hauntty does not authenticate callers on
its socket beyond file permissions, does not separate users or tenants who
share an account, and does not attest which client or daemon is at the
other end of a tunnel: the client checks only that the socket and the
process listening on it belong to the calling account.

Use this version where that constraint is acceptable: an operator, or a
team that already shares the account, inside boundaries SSH already
protects. Identity per caller (SPIFFE, issued by SPIRE), attestation per
session and a gateway for several tenants are the next design; they are
planned on the [roadmap](../ROADMAP.md#trust-and-authentication), not in
this release.

## Who may drive a daemon

The account the daemon runs as is the trust boundary
([SECURITY.md, trust model](../SECURITY.md#trust-model)). What that rests on,
and what the daemon still enforces against a caller of that account:

- **`BatchMode`.** The one-shot remote commands of `connect` and `upgrade`
  set `BatchMode=yes`, so a host that would ask for a password fails there.
  The copy (`scp`), the forwarder and `uninstall` do not set it.
- **The daemon socket is owner-only (`0600`).** It lives under
  `~/.hauntty/<sid>/`, with a symlink at `/tmp/hauntty-<sid>.sock`; the
  client's forward ends at the socket, never at the link. A daemon that
  cannot set that mode on its socket, or cannot create the link, does not
  serve: it removes the socket, ends the session and exits with the error,
  before printing the lines `connect` waits for.
- **The daemon guards its sessions and records itself.** It refuses to end
  its primary session, which ends every other session on the host, while
  other sessions are alive unless the request sets `stop_daemon`
  (`error_code: primary_has_sessions`). It refuses an `exec` sequence number
  that is not above every number the session has used, so a peer cannot
  replace an existing record `cmd.N` (`seq_used`). Both hold for a peer that
  writes frames itself, not only for the `hauntty` client. They do not make
  callers of one account distinct: such a peer can still run any command as
  the account.
- **Command files are owner-only.** `cmd.N.pending` holds the command text,
  is written `0600` and is removed when the command ends. A `--stdin-file`
  payload is written `0600` and opened as the command's standard input; its
  file is removed before the command starts, and the descriptor belongs to
  the command, not to the shell, so it does not outlive the command.

## What a client trusts from a daemon

A daemon runs on a host the operator may not control, or one that has been
compromised, so what it says is input to the client. Where each value is
checked:

- **Values a daemon reports are checked where they are used.** A session ID
  must be eight lowercase hex digits and a session name must fit the name
  alphabet before either is printed on the `HAUNTTY_SID=` / `HAUNTTY_NAME=`
  lines that `eval` consumes, offered as a shell completion, embedded in a
  remote command line or turned into a socket path. The host and user a
  daemon reports are never passed to `ssh` without a check, and every `ssh`
  and `scp` call ends its options with `--`. The client escapes
  text a daemon reports before it reaches the terminal, in `list` and in
  every other verb's status lines and errors: a byte that is not printable
  is written as `\xHH`. A command's own output is printed as it is.
- **`pull` names the local file from the path you asked for**, not from the
  path in the response, and keeps only the permission bits of the reported
  mode.
- **A host's answer to `uname` selects a binary, never a path.** `connect`
  asks a host for its platform before any daemon runs there and ships the
  build named after the answer. The answer must be two plain names before it
  is joined into a local file name.
- **A ref resolves only where this client bound it.** The client keeps a
  record, `~/.hauntty/targets.json`, of what it established itself: for each
  socket it forwarded, the SSH target the operator typed, and the names and
  spawned session IDs created or adopted through that socket. A session
  name, a host or a spawned session ID is looked up there, and the daemon
  behind the recorded socket is asked only whether the session is still
  there. A session that another daemon reports under the same name, ID or
  host is never selected, whether or not the bound one answers: the command
  is refused (`unbound_ref`, or `session_unreachable` naming where the ref
  is bound) and nothing is sent.
- **A session ID a host reports cannot take over another host's forward.**
  `connect` accepts the session ID a host reports when the client's own
  record binds that ID to this target, and refuses it when the record binds
  it to another. With no usable record (a first connection, a missing or
  unreadable file) it accepts the ID only while no live local socket of this
  account has it, so there is nothing for it to take over. Typing the ID
  (`connect --sid`) says the new target is meant.
- **Only a ref shaped like a session ID is ever matched as an ID**, and only
  such a ref is turned into a socket path.

What a client still takes on trust:

- **The content a daemon returns** (command output, the census, health). A
  hostile daemon can misreport its own host.
- **What a daemon still chooses about names.** A session the operator
  creates without `--name` takes the name its daemon generates, and that
  name becomes a ref for that session, through that daemon's socket, if no
  other target holds the name yet. With `--guests`, `--each` treats two
  targets whose daemons report the same machine ID and host name as one
  machine and sweeps its guests once; the result names both rows, but the
  reports decide it.

The host name a daemon reports is not among them. A host ref is the ssh
target the operator typed at `connect`, or its host part, and nothing
else: `-s db01` does not reach a daemon that was connected as
`ops@192.0.2.10` and reports `db01`, because the operator may mean another
machine of that name. The refusal (`unbound_ref`) names the typed target
and the socket's ID, which do reach that daemon. `upgrade` does not ssh to
a reported name either: a daemon with no target recorded on this client is
listed under the name it reports and not upgraded (`target_not_recorded`).
`inventory --nest` embeds a guest's census through a session only when the
operator connected by the guest's name or address, not when a daemon
reached through an alias reports that name.

Two local files are trusted as well, and neither is a daemon's to write.

The record of bindings, `~/.hauntty/targets.json`, decides where a command
runs. It is used only if it is a regular file (not a symlink; the open is
`O_NOFOLLOW` and the checks are made on the open descriptor), owned by the
calling account, not writable by group or others, and at most 1 MiB.
Otherwise every ref but a forwarded socket's own session ID is refused
(`client_state_rejected`), with the reason. Writers take an exclusive lock
and replace the file by rename, so a reader never sees half of it.

`hauntty guide` appends `~/.hauntty/guide.local.md` to the guide it prints
when that file exists, so that a site can give its agents rules of its own.
An agent follows what the guide says, which makes the file an instruction
channel: it is read only if it is a regular file (not a symlink; the open is
`O_NOFOLLOW` and the checks are made on the open descriptor), owned by the
calling account, not writable by group or others, and at most 16 KiB. Anything
else is left out, with the reason on stderr. The text is printed under a
heading that names the file, apart from the embedded guide. No hauntty command
writes that file, and no value a daemon reports is used in its name.

The harness gate (`hauntty hook claude`) is a convenience and not a security
boundary. It reads the command text one harness hands it and answers with a
refusal, a note or the brief; what that answer is changes nothing about what
the client will let that agent run. It sees only the command text: an agent
can run anything the gate does not see, and a command line it cannot read is
left alone. It fails open wherever it fails at all (input it cannot read or
that is oversized, a command it cannot split, state it cannot write), and it
writes no command text anywhere: `~/.hauntty/gate.jsonl` says which rule fired
for which session, never what was run.

## Other local users and `/tmp`

hauntty keeps four kinds of names in `/tmp`, a directory every account can
write to: a socket name (`/tmp/hauntty-<sid>.sock`) on both ends; on the
remote, the deployed binary (`/tmp/hauntty`), staged binaries
(`/tmp/hauntty-staged-<uid>-…`) and, while a deploy runs, its `mktemp`
directory (`/tmp/hauntty-stage.*`). What keeps another local user from
turning them into a way in:

- **Sockets on the operator's machine.** Before it connects, the client
  checks that the name in `/tmp`, and the socket it leads to, belong to the
  calling account; a name owned by anyone else is refused. That check cannot
  cover a name that does not exist yet, which any account could create
  between the check and the connect. So after connecting, and before it
  writes a byte, the client asks the kernel which account holds the other
  end (`SO_PEERCRED` on Linux, `LOCAL_PEERCRED` on macOS) and closes the
  connection unless it is its own. On a platform with neither, every dial is
  refused. Only a ref shaped like a session ID is ever turned into a socket
  path; a name or a host is resolved through the client's own record.
- **Forwarders on the operator's machine.** Only ssh processes of the
  calling account are treated as this client's forwarders.
- **The remote end of the forward is the daemon's own socket**,
  `~/.hauntty/<sid>/hauntty.sock`, never the name in `/tmp`: `sshd` connects
  a forward to whatever listens at the path it is given, with no owner
  check. Before it forwards, the client asks the host for that socket's
  physical path, and refuses the session ID unless the socket is the
  account's own and neither `~/.hauntty` nor `~/.hauntty/<sid>` can be
  written by group or others. `connect`, `connect --sid` and the re-forward
  `exec` makes when its forward has died all go through that check. The home
  directory above them is trusted, as `sshd`'s default `StrictModes` already
  requires for a key login. The forwarder's remote command, `hauntty lease
  <sid>`, dials the same socket with the owner and peer checks above; when it
  refuses, the forward ends with it. Its heartbeat loop, which keeps a
  forward up without a lease, runs only for a remote binary too old to know
  `lease`.
- **The daemon still publishes `/tmp/hauntty-<sid>.sock`** on the remote
  host, as a link to its socket: `hauntty list` and `kill`, run on the
  host, find the daemon by it. Every dial hauntty makes of that name checks
  its owner and its listener.
- **The remote binary.** Every remote invocation runs behind a shell check,
  in the same `/bin/sh` call as the run: `/tmp/hauntty` must exist and be a
  regular file with one hard link, not a symlink, owned by the connecting
  account and not writable by group or others, in a directory owned by root
  or by that account that is sticky or not writable by group or others.
  Otherwise it is not run and the error says why; a missing file returns 127
  and is never executed. Under those conditions only the account and root
  can replace or change the file after the check, so the file run is the
  file checked. The check says nothing about what the file contains. The
  staged copy of a deploy goes into a `mktemp` directory, never a
  predictable name, and the daemon's boot output is written under
  `~/.hauntty`, not `/tmp`.
- **What the daemon ships into guests.** A daemon re-reads its own binary
  when it deploys into a guest, where the binary runs as root. It refuses a
  file that is not a regular file of its own account, or that group or
  others can write.
- **Residual, by design for now.** A local user on the remote host who
  creates `/tmp/hauntty` first can stop that account from using `connect`
  (it is refused, not run) until the file is removed. Moving the binary under
  `~/.hauntty` would remove that; it changes where every deployed host keeps
  it and is tracked as a decision
  ([ROADMAP.md](../ROADMAP.md#trust-and-authentication)), not done silently.

`hauntty uninstall <host>` stops only the calling account's daemon, and
removes only what that account owns: `~/.hauntty`, `/tmp/hauntty`, its
`/tmp/hauntty-*.sock` names, its staged binaries
`/tmp/hauntty-staged-<uid>-*` and a left-over `/tmp/hauntty-stage.*`
directory.

## Records on disk

`~/.hauntty` and each session directory are `0700`. The daemon log, each
session's `session.log` and the corpus are `0600`. The corpus is
`~/.hauntty/corpus.jsonl`: one JSON line per command that ended, with its
text, exit code, working directory and line counts. Every command that ends
has a line there and in `session.log`, also one that ended without an exit
code of its own (its deadline, a withdrawal while queued, a shell that
exited, a command the shell never ran, a session that ended), and the line
says how it ended (`ended`). A base directory that an older build left
group-readable is restricted the next time a daemon starts. The session
shell creates `cmd.N/` and the files in it (`cmdline`, `stdout`, `stderr`,
`cwd`, `rc`) with the user's own umask, which hauntty does not change; they
are protected by the directories above them. Records are opened with the
same checked open as `pull`, so a FIFO planted in a record directory cannot
block the daemon.

What the records are not:

- **They do not expire.** A session's directory stays after the session
  ends. `hauntty uninstall <host>` removes `~/.hauntty`; nothing else does.
- **They are not tamper-evident.** They are files of the account; any process
  of that account can change them.

## What each privileged reach does

None of the operations below adds privilege: each uses access the daemon's
account already has. What they change is how close that access is. Read the
section for a feature before enabling it on a host where that matters.

### Passwordless sudo in the census

`hauntty inventory` uses `sudo -n` where passwordless sudo already exists, to
read rootful container lists (`podman ps`, `docker ps`, and one `container
inspect` of what they list, through a template that prints the restart
count, policy, exit status, times and addresses and never the container's
environment), libvirt guests
(`virsh`), and which process owns each listening port (`ss -p`). This adds no
privilege: on a host without passwordless sudo those areas report `denied`
and the census continues. It does make existing privilege convenient: a
daemon whose account has passwordless sudo can enumerate everything the host
runs. Deploy accordingly. `-n` is always used, so the daemon never waits on a
password prompt. The census has no start, stop or restart path, and it does
not start a service by connecting to it: a runtime socket that only systemd
listens on (podman.socket, docker.socket) is socket activation, and it is
not connected to ([ADR-0002](adr/0002-footprint-inventory.md), the socket
tier).

`hauntty inventory --no-sudo` refuses every escalation and reports what the
running identity alone can see. Use it when the question is what is exposed
to this account.

**Other users' rootless podman.** A census running as root, or with
passwordless sudo, reads other users' rootless podman through `su`, so those
containers appear with an `owner`. A user is probed only because their
runtime directory already holds rootless podman state, never because they
exist in `/etc/passwd`.

**Another user's container store, read as files.** When such a user's podman
cannot run (it cannot create its user namespace, or there is no podman CLI),
a census running as root reads that user's container store directly. It
never does this through sudo. The files are the user's `storage.conf` and,
for one graph driver, `containers.json`, `volatile-containers.json` and
`images.json`, located from the home directory in `/etc/passwd`. The driver
is the one `storage.conf` names, else the first of overlay, vfs, btrfs and
zfs that is present, so the number of files does not grow with the
directories the user creates.

The user controls every path in that tree. Each file is opened `O_NOFOLLOW`
and `O_NONBLOCK`, and must be a regular file owned by that user. The read is
bounded per store, not per file: 16 MiB across the store's files together,
and 5,000 records, decoded one at a time. Past either bound the store yields
no rows and stays a blind spot ("store larger than the census reads"). Only
container names, IDs and image names are taken from it. Nothing is written.
The census also reads conmon command lines from `/proc` to tell which of
those containers run.

**Kubernetes and systemd units.** The census reads Kubernetes containers
(`crictl ps`, under `sudo -n` when not root; else `kubectl get pods` with the
user's kubeconfig, or with `/etc/kubernetes/admin.conf` under `sudo -n`) and
systemd units (`systemctl list-units`; other users' managers through
`sudo -n systemctl --user -M <user>@`). On a Kubernetes node it also runs
`kubectl get svc -A` through the same kubeconfig tiers. All of these list
and none writes. Reading `admin.conf` through sudo uses cluster-admin
credentials for a `get`: the census only lists, but the credential is that
strong.

The CRI socket is taken from the kubelet's configuration only when that
comes from a kubelet running as root (real and effective uid 0), or from a
root-owned configuration file, and names a root-owned socket. Any user can
start a process named `kubelet`, and a census running as root must not be
steered by one.

### The guest-agent transport

Read this before deploying hauntty on a hypervisor. It is the widest reach in
the tool: root in every guest that runs a qemu-guest-agent, for a daemon
that can open libvirt's read-write socket
([SECURITY.md, trust model](../SECURITY.md#trust-model)), with no guest
credential, no guest sshd and no guest networking. The command does not pass
through the guest's sshd or PAM and leaves no trace in its `auth.log`; the
guest's `auditd`, if configured, still records the `execve`.

This is not new privilege. Any operator holding a session on that host could
run `virsh qemu-agent-command` by hand and get the same result. hauntty makes
it one command away, which is why it is stated here and not in a footnote.

What follows from that:

- **`hauntty guest exec` runs as root inside the guest.** The agent has no
  lesser identity to run as.
- **A guest command past its deadline keeps running, as root.** The agent
  starts a process and answers questions about its status; at the deadline
  (`-t`, or 20 s each for `run --read-only` on several machines) the daemon
  stops asking and reports that the command did not finish, and sends
  nothing to stop it. This holds for `guest exec`, `exec --each … --guests`
  and `run` on a guest. The row says `timed_out`, and the text says the
  command was left running in the guest. A command that must not outlive
  its caller carries its own bound inside the guest (`timeout 30 …`). The
  census wraps each command of its probe in `timeout` where the guest has
  it. A command whose reply is compressed
  ([protocol.md](protocol.md#compressed-replies)) is no different: its
  wrapper and its gzip processes are left running with it, and end when it
  does.
- **`hauntty guest deploy` writes a binary into a guest**, at
  `/tmp/hauntty-agent` by default. It is not a system path, because a system
  path is an install. It is not `/tmp/hauntty`, because a deploy runs as root
  and a root-owned file in a sticky `/tmp` would lock the session user out of
  `connect`'s own path. It is idempotent and sha256-guarded, and it names
  every guest it touched with the digest it placed.
- **`hauntty guest push` writes an arbitrary file** into a guest, as root.
  It and `guest deploy` are the only guest verbs that write.
- **Both write through a file that `mktemp` creates in the guest**, beside
  the destination, and rename it into place. The name is random and the file
  is created exclusively, by root, `0600`, so a guest user cannot have a
  symlink waiting under it. The name the guest reports is checked against
  the template before anything is written to it. Where the agent has
  `guest-exec` disabled there is no `mktemp` to run: `guest push` writes in
  place and says so, and `guest deploy` is refused.
- **`hauntty guest ls` is not zero-touch.** For each guest whose agent permits
  exec it runs `hostname; uname -m` inside, which is how it reports guest
  identity and how `deploy` checks architecture before shipping a binary.
  The same command looks for gzip with `command -v`, which runs nothing.
  Those `execve` calls are visible to guest `auditd` like any other.

#### What a census does in a guest

**By default a census runs a read-only script in guests, as root, over the
agent, and writes nothing.** hauntty does not assume it owns the guest image,
so `inventory --via-agent` and `--guests` need nothing of hauntty's inside a
guest. Where a guest holds a trusted hauntty, the census runs that (the rule
is under [Which guest binary may run as root](#which-guest-binary-may-run-as-root)).
Where it holds none, the census hands one POSIX `sh` script to `/bin/sh -c`
over `guest-exec` (the `shell-probe` tier) and parses the output on the
hypervisor. `hauntty inventory --probe-script` prints the script. The
script (or the guest's hauntty) runs inside a wrapper that bounds its
output in the guest and, where the guest has gzip, pipes it through
`gzip -1`; the wrapper redirects only to descriptors and `/dev/null`, and
its `tee` writes to a descriptor, so it writes nothing either
([protocol.md, bounded replies](protocol.md#bounded-replies)).

What the script reads in the guest, only for the parts a census asks
(a question of `hauntty ask` asks fewer; a `vm` question none):

- `/proc` and `/etc`: listening sockets, each listener's command name and
  cgroup, os-release, passwd names;
- `ss -Htlnupe`, where the guest has `ss`, for the listening sockets and
  their holders; each holder `ss` names is checked against that process's
  fd link before it is believed, so a process name or a cgroup path that
  imitates `ss`'s text adds only true facts, and a line that does not carry
  exactly one socket inode makes the script read `/proc` instead;
- `systemctl list-units` and `systemctl show`;
- `docker ps` and `podman ps` (another user's rootless podman as that user,
  through `su`), each followed by one `container inspect` of the ids it
  listed (checked to be hex first), through the census template: its
  output holds no environment;
- `dpkg-query -W`, `rpm -q`, `pacman -Q` and the apk database file;
- the kernel-log query that `hauntty kernel` uses as its shell fallback;
- for running containers, os-release and the dpkg or apk database through
  `/proc/<pid>/root`.

It never redirects to a path, creates a file, starts or stops anything, or
invokes a CLI that is not already installed; a test holds the script's text
to that. `--guest-tier guest-binary` keeps the script out of guests;
`--guest-tier shell-probe` keeps guest binaries from being run.

**A census writes only when asked with `--deploy`.** `inventory --guests
--deploy` is opt-in by name. For each in-scope running guest whose hauntty is
absent, untrusted or older, it does what `guest deploy` does
(`/tmp/hauntty-agent`, as root, temporary file then rename, sha256-guarded,
architecture-checked, 64 KiB chunks) before taking that guest's census. It
reports every guest it wrote to (`vms[].deployed`, flat header
`deployed=<n>`). From a staged run the bytes are the staged binary: the
client's build, digest-verified in the shell line that runs it. It never
downgrades a guest holding a newer release.
[Scoped guest fan-out](#scoped-guest-fan-out) says which guests are in scope.

**An older guest binary's missing collectors run from the hypervisor.** When
a guest's hauntty lacks a collector the census asks for, the
hypervisor-side census runs that read-only collector over the guest agent,
as root. Nothing is shipped into the guest for it.

#### Which guest binary may run as root

Everything run over the agent runs as root, and the places a guest-side
hauntty is looked for include `/tmp`, which any unprivileged guest user can
write. Running "the first executable found" would let any guest user plant
`/tmp/hauntty` and get root
([HSA-2026-001](#hsa-2026-001-guest-binaries-run-as-root-without-a-trust-check)).
A candidate runs only if one of two things holds:

- (a) its sha256 is a build the asker vouches for: the hypervisor daemon's
  own binary, and for `kernel --guests` also the client's Linux builds; or
- (b) it is a regular file (never a symlink) owned by root, writable by
  neither group nor others, and every directory of its resolved path is
  root-owned and writable by root alone. The immediate parent may instead be
  root-owned and sticky (`/tmp`), where no one but root can replace a
  root-owned file. Those are bytes only root could have placed, which is what
  `guest deploy` leaves.

Either way the candidate is never run in place. It is copied into a
root-private `mktemp` file through a descriptor that must be a regular file,
at most 64 MiB, within 30 s. A file swapped for a FIFO therefore cannot block
root for ever, and a device cannot fill `/tmp`. The copy is digested again,
against the vouched-for list or, for (b), against the digest the probe
classified, before it runs.

The digest that classifies a candidate in the first place is read with the
same three bounds, and so is the digest `guest deploy` takes of its
destination. A candidate that is not a regular file of at most 64 MiB, or
whose read does not finish in 30 s, has no digest and is `untrusted`; the
digest of part of a file is never reported. Anything else is reported
`trust: "untrusted"` and never executed, not even for `version`; `kernel`
uses its `sh` and `awk` query instead. The copy needs an executable `/tmp` in
the guest. Where `/tmp` is `noexec`, a guest binary does not run and the
fallback applies.

The rule runs in the daemon. What a client asks of a daemon that predates
the rule is in [protocol.md, compatibility](protocol.md#compatibility-with-an-older-daemon).

#### The read-only libvirt socket is a real boundary

It is `0666` on stock hosts, so a daemon whose user is not in the `libvirt`
group can enumerate domains but cannot issue a single agent command. hauntty
reports which socket it used (`sources[].source` is `libvirt` or
`libvirt-ro`, and the unreachable case is spelled out in `agent.detail`), so
"no agent" and "not allowed to ask" are not confused. Membership in the
`libvirt` group on a hypervisor is therefore the control that decides whether
this transport exists at all for a given daemon.

#### Capability is not permission

This transport can reach any guest on the host that runs an agent, including
guests an infrastructure owner has placed off limits, whose credentials were
never shared with the caller, or that belong to a different tenant. hauntty
does not know about those carve-outs and does not enforce them. Governance
lives in the system that owns the infrastructure, and it still binds.
Reaching a guest the caller was not authorized to reach is a policy
violation that the tool does not prevent.

#### Availability

An oversized `guest-file-write` can leave a guest's qemu-guest-agent
unresponsive until it is restarted from inside that guest. hauntty writes in
64 KiB chunks, half the largest size seen to work (128 KiB), and gives every
agent call a bounded timeout, never libvirt's blocking one, which would hang
the caller with no way back. The chunk size is not a tunable. The ceiling was
measured on one agent version ([validation.md](validation.md#guests)).

An oversized reply does harm on the hypervisor's side instead: libvirt reads
an agent's reply into a 10 MiB buffer, and a reply that does not fit makes
it drop the domain's agent channel, refusing every later agent call to that
guest until the channel reconnects (a guest reboot, an agent restart inside
it, or a libvirtd restart). A guest command can write any amount, so the
output of every command whose output is the answer is bounded inside the
guest, before the agent captures it, at `MaxGuestReply` (3 MiB − 64 KiB,
stdout and stderr together): what is past it is cut there and said to be
cut ([protocol.md, bounded replies](protocol.md#bounded-replies)). A guest
that lacks the tools to bound it is not sent the command. A hostile guest
can still write a large reply to its own agent channel by other means: that
costs it its own channel, not another guest's.

### Scoped guest fan-out

`--vm-match <glob>[,…]` narrows every verb that works over the guests of a
hypervisor to the domains whose name matches. It is a scope control. For the
verbs that write into guests (`guest deploy`, `inventory --deploy`) or run
commands in them as root (`exec --each … --guests`), it is the difference
between touching a few guests and touching all of them. So it is built to
fail closed:

- **It is enforced by the client's own code, never by trusting the daemon.**
  A daemon older than the client may ignore request fields it does not know.
  Sweeps and `guest ls` narrow the daemon's guest list client-side.
  `guest deploy --vm-match` resolves the set itself and sends one request per
  guest, by name; `all_vms` beside a filter is never sent. The census filters
  in the staged or `--self` run, which is the client's build.
- **Where it cannot be enforced, the call is refused.** A filtered census
  that could only be taken by an older daemon's own `inventory` op
  (`--no-staged`, a host ref, a session the daemon's list did not confirm, a
  daemon too old to stage through, a failed staged run) is not sent:
  `vm_match_unenforceable`. A census that comes back without echoing the
  filter is discarded: `vm_match_not_applied`.
- **Zero matches is an error**, raised for a sweep before the command runs
  anywhere.
- **It is not an authorization boundary.** It scopes what the caller asked
  for. It does not stop another caller, or the same caller without the flag,
  from reaching any guest on a hypervisor they hold a session on.
  [Capability is not permission](#capability-is-not-permission) is unchanged.
  A glob matches names: a guest renamed to match is in scope.
- **`--deploy` writes only inside the scope**, only to running guests whose
  agent has exec and file I/O. It never passes a flag to a guest binary older
  than the flag: a stale guest binary is asked only what it knows, and the
  census says what it was not asked.

`--guest-parallel` is bounded: it has a highest accepted value, each
libvirt connection carries a fixed number of guests, and a pressure guard
halves the in-flight limit, to a floor, while the hypervisor's PSI says its
other tenants are waiting ([census.md](census.md#--guest-parallel-nauto)
gives the values). The guard does not watch I/O pressure. It is off on a host without PSI, and the result
says so (`pressure_guard`).

### Input from guests

**The shell probe's reply is untrusted input.** It comes from inside a guest
and is parsed by a process on the hypervisor (the staged client build, or the
daemon). The parser never evaluates it: it is framed lines, split and
matched, bounded by the guest reply bound (`MaxGuestReply`) and by caps per
section. A reply without its header or its end marker is refused whole.
Guest-controlled text (unit descriptions, container names) sits behind a
one-character prefix and cannot forge a section marker. `ss`'s listing is
guest text too, where a process's name or cgroup path can imitate `ss`'s
own words: a holder it names is believed only when that process's fd link
in `/proc/<pid>/fd` is the socket (checked in the guest), the socket's inode
is the line's one `ino:` token, and a line with two or none sends the script
to `/proc` instead. A hostile guest can therefore misreport itself, as it
can to any tool that asks a guest about itself, and nothing more. Text views quote non-printable runes.

The parsers are fuzzed with that property, and a fault in one is contained: a
panic while a reply is parsed becomes that guest's blind spot and a logged
bug, not the end of the process that asked.

**A compressed reply is bounded by what it unpacks to, not by its size.**
Where the guest has gzip, a command's output comes back compressed
([protocol.md, compressed replies](protocol.md#compressed-replies)), and a few
KiB of gzip can unpack to gigabytes. The daemon unpacks at most
`MaxGuestExecUnpacked` (4 MiB, stdout and stderr together) and stops one byte
past it: such a reply is refused whole, at a cost of the bound, whatever the
guest sent. A reply without the wrapper's mark or its end line, a stream
that fails its checksum or ends early (other than at its cut), bytes after a
stream, or an end line that claims fewer bytes than arrived are refused as
well, and nothing of them is returned as output. A hostile guest can make the reply
unreadable, as it can make it false; it cannot make the daemon hold more
than the bound or take a guess for an answer. The unpacking is fuzzed
(`FuzzUnpackReply`) for the bound and for a round trip of any two streams.

### Reading container images

A census reads `etc/os-release` and the dpkg or apk package database of each
running container through `/proc/<pid>/root`, as root wherever it runs as
root. The container is not trusted. In-process, the path is resolved by the
kernel inside the container's root (`openat2` with `RESOLVE_IN_ROOT`;
`os.Root` on a kernel without it), only a regular file is opened,
non-blocking and capped, and a process that shares the reader's mount
namespace is never treated as a container. Nothing is executed inside a
container.

**Residual.** The `sh` form of the same read (the shell-probe tier in a
guest; `sudo -n sh -c …` for a non-root census on a host) resolves a symlink
at the end of the path inside the container's root, and checks that the
result is a regular file. It does not resolve a symlinked directory on the
way: in an image whose `/etc` or `/var` is itself an absolute symlink, it
would read the reader's own file of that name, parse it as an os-release or a
package list, and report what matched. No common image is known to be built
that way.

### Census facets and `inventory --health`

The facets a census can be asked for only read: `systemctl show`,
`dpkg-query -W`, `rpm -q`, `pacman -Q` (the apk database is read as a file),
and the kernel query described under [`hauntty kernel`](#hauntty-kernel).
Package and unit names are validated to an alphabet that is never an option,
a pattern or shell syntax, by the client and again by the daemon. Machine
facts (`os`) are read from files; no package manager is run to learn that it
exists.

`inventory --health` ([ADR-0008](adr/0008-health-and-host-first-gpu-census.md))
is opt-in and read-only, and widens what a census reads in four ways:

- **Every domain's XML description on a hypervisor**, over the libvirt socket
  the census already uses (the read-only socket is enough), to learn which
  domain's `<hostdev>` holds which card. It is read for every domain,
  whatever `--vm-match` says: where a card is placed is a fact of the host.
  Only the `<hostdev>` elements are parsed (PCI addresses and
  mediated-device UUIDs). Nothing else of the XML (disk paths, SPICE or VNC
  passwords on a read-write connection, network MACs) is kept, logged or
  returned. `--vm-match` still bounds which guests are entered: a guest
  outside the scope is not asked about its card, and the host's line says so
  (`telemetry=in-guest (not asked: outside --vm-match)`).
- **sysfs and `/proc`**: `/sys/bus/pci/devices/*/{class,vendor,device}` and
  the `driver` and `iommu_group` links, the mdev children of a card;
  `/proc/{uptime,loadavg,meminfo,stat,pressure/*}`; for a card's compute
  processes, `/proc/<pid>/{cgroup,comm}` to name who they belong to.
- **The NVIDIA driver, in-process (NVML) or through `nvidia-smi`.** The
  latter runs only when its binary exists: on a host as the fallback, and in
  a guest's shell-probe script (`nvidia-smi --query-gpu=… --format=csv`, a
  read-only query). Nothing is installed to learn that a driver is there:
  the PCI bus says a card exists, the `driver` link says who holds it.
- **In guests, only those that hold a card are asked about GPUs.** Every
  in-scope guest gets the health reads (a few `/proc` files, plus a
  one-second background `sleep` for the CPU-steal sample). The PCI walk and
  the `nvidia-smi` query are in the script of a card-holding guest only.

No setting is changed anywhere: a power cap, MIG mode or persistence mode is
read, never written. The readings of a GPU (`procs=` names containers and
units that compute on it) are as sensitive as the port census's attribution
and travel the same way. Which parts have run on hardware that has the
feature is in [validation.md](validation.md#health-and-gpus).

### The resident inventory

Everything above is done because a request asked for it. One thing is not,
and only where it was asked for when the daemon was started: a daemon
started with `--resident-inventory` (`connect --resident-inventory`,
`upgrade --resident-inventory`, or `hauntty daemon --resident-inventory`)
on a host that has a libvirt socket **reads libvirt periodically, with no
request in flight**. It is off unless that flag is given, and a daemon that
is already running is never restarted to get it.

- **What it reads.** Once per interval (60 seconds unless
  `--resident-interval` says otherwise, never under 10), the list of
  domains, each domain's state, and the XML description of a domain that is
  new, whose state or id changed, or whose last read is ten minutes old.
  These are the calls `inventory --health` makes on request. The XML is
  parsed for its `<hostdev>` elements (PCI addresses, mediated-device UUIDs)
  and dropped. On libvirt's read-write socket a domain's XML can hold a
  console password: it passes through the daemon's memory on a pass and is
  not kept, logged or returned.
- **What it never does.** It calls no guest agent: the poller is handed an
  interface that has the four libvirt calls it needs and no agent or write
  call (`residentLibvirt`), and a test fails if its source names one. It
  enters no guest, writes nothing, starts nothing, runs no CLI, and opens
  no port.
- **What it holds.** One libvirt connection of its own for the daemon's
  life, the read-only socket where that socket gives a domain's definition,
  otherwise the read-write one. A connection to the read-write socket
  carries the account's libvirt rights whether or not the poller uses them;
  the same account could open it at any time. In memory: per domain UUID,
  the name, the id and state at the read, the host devices its definition
  names, and the time of the read; at most 500 domains (the ones past that
  are read by each census for itself) and at most 64 devices per domain.
  Nothing is written to disk.
- **Who can read it.** Whoever can drive the daemon, through `inventory
  --health`, which reads the same facts itself when the memory has none.
  That is no wider than before: the account can read the XML itself.
- **How long it lives.** As long as the daemon. A pass is not client
  activity: it takes no lease and does not postpone the orphan grace, so a
  daemon nobody holds still reaps its sessions and exits, and the inventory
  goes with it. hauntty installs no service for it. A restart by `upgrade`
  or `connect --upgrade` starts the next daemon with it when the old one
  reports it was started so (`list`, `resident_inventory`), unless the call
  says `--resident-inventory=false`. That report is one boolean that turns
  fixed text on or off in the start line: a daemon can at most make the
  next daemon of its own host keep or drop the inventory.
- **What it costs the host.** Calls to libvirtd with no caller: one list
  and one state call per domain per pass, one in flight at a time, each
  with a deadline of five seconds and the pass with one of thirty. A call
  that never returns ends the pass, which keeps what it had. Its connection
  is given up, and it keeps the poller's one call slot until it returns:
  nothing more is sent to libvirtd while a call is still out.
  The daemon's log gets a line when the state of the inventory changes,
  not one per pass.

A census uses a held value only when it is younger than an hour and the
domain's id and state, read live for that census, are the ones the value
was read under; otherwise it reads the definition itself. What came from
memory is stated with its age (`sources[]`, area `vms/gpu`, `age_s`). The
resident inventory has not run against a real libvirt: see
[validation.md](validation.md#health-and-gpus).

### Output masking

A command's text is recorded, so a secret never belongs in it; `--stdin-file`
exists for that. A secret can still reach a record through the command's
output, in two ways the command line does not show. The command echoes its
own stdin payload: running a credentials file as a script with `bash -s`
prints `<password>: command not found` into `cmd.N/stderr`. Or it prints a
response that carries a credential, such as an API answer with a password in
a URL query string. So the daemon masks, in the recorded `cmd.N/stdout` and
`cmd.N/stderr`, before any client is told the command is done:

- the `--stdin-file` payload, by default: the whole payload when it is 4 bytes
  or longer, and each of its lines and the value side of its `KEY=VALUE` and
  `key: value` lines that is 6 bytes or longer, each with surrounding spaces
  and quotes trimmed. A line that is a private-key marker is not one of
  them: it is no secret, and masked it would hide where a key the command
  prints begins;
- with `exec --redact`, credential-shaped text: URL `user:password@`,
  `password=` / `token=` / `api_key=` / `secret=` style parameters,
  `"password": "…"` JSON, `--api-key` / `--password` style flags, and
  credential headers (`Authorization`, `Proxy-Authorization`, `X-Api-Key`,
  `X-Auth-Token`, `X-Amz-Security-Token`, `Private-Token`: the scheme word
  of `Bearer`, `Basic` and `Token` is kept, the value goes up to a quote or
  the end of the line), and private keys in PEM armour: everything between
  a `BEGIN … PRIVATE KEY` marker and its `END` marker becomes one
  `[REDACTED]`, over many lines or inside one line, and a block with no
  `END` marker is masked to the end of that output. A bare key with no
  label or armour around it (a hex string, an unarmoured base64 blob) is
  not masked.

A masked command's output is not echoed into the PTY, so `peek`, `attach` and
the in-memory ring buffer never see the unmasked text. While the command
runs, `read` refuses its stdout and stderr and `peek`, which shows the tail
of an unmasked running command's record, says its output is withheld: they
are served once the masks are written, and withheld if writing them failed.

Limits:

- This is pattern matching on the record, not a guarantee. A secret shorter
  than 6 bytes inside a longer payload (a PIN on a line of its own), one
  transformed before printing (base64, split across lines), or one in a format
  no pattern covers is recorded.
- A mask is replaced wherever its text occurs, also inside other words: a
  4-byte payload masks every occurrence of those four bytes in the output.
  A payload shorter than 4 bytes is not masked at all.
- A credential pattern is matched within one line. A very long line (more
  than 384 KiB with no newline, as a minified JSON answer can be) is masked
  in pieces. A cut between two pieces is moved out of any occurrence of the
  `--stdin-file` payload and out of any credential match that ends within
  128 KiB after the cut, so `"password": "…"` and `--password VALUE` are
  not split at their blank. A credential value longer than 128 KiB on such
  a line can be cut, and is then not masked.
- The masks are applied once, when the command ends. The record is read as
  a stream and rewritten in place, on the same file, so a background job the
  command left running keeps its descriptor and appends after the masked
  text: what it writes after the command has ended is not masked, and bytes
  it writes in the instant the record is rewritten can be lost.
- Until the masks are written the unmasked text is in the file. A process of
  the same account reading the files directly is not stopped by this.
- The command text itself is never masked.

### `pull --sudo`

It widens what a session can read. When the session user cannot open a file,
the daemon runs `sudo -n test -f <path>` and `sudo -n cat -- <path>` (never a
password prompt), under the same
[transfer limit](protocol.md#size-limits-and-framing). It adds no privilege
beyond the passwordless sudo the user already has, it is opt-in per request,
and it never writes; the client writes the local copy `0600`. The commands run
under a two-minute deadline, and the request is answered shortly after it
even when `sudo`, which runs as root, cannot be stopped; the `cat` is then
left to end on its own. A plain `pull` opens only a regular file.

### Staged binaries

This is a write on hosts that the caller did not type
([ADR-0005](adr/0005-staged-binaries.md)). When the session's daemon is
older than the client, `inventory` and `kernel` place the client's own build
at `/tmp/hauntty-staged-<uid>-<version>-<sha8>` (mode `0755`, about 9 MB,
through the existing `push` op) and execute it as a command in the caller's
session. It runs as the session user, with the same identity and the same
`sudo -n` the daemon's census would use, so it adds no privilege; it adds a
file and an execution. `inventory --no-staged` disables it per call.

A question that collects only the parts it is about (`hauntty ask`,
`hauntty fill` with targets, `run --verify`) runs this build's collectors
the same way also when the daemon is current: the daemon's census op cannot
be narrowed, and no request field was added to narrow it. The binary, the
path, the guards and the identity are the ones below; when staging is not
possible the call takes the daemon's whole census and says
`collected=full`.

Guards:

- Staging happens only in a session the caller named by ID or name, bound
  on this client ([What a client trusts from a daemon](#what-a-client-trusts-from-a-daemon))
  and confirmed by the daemon's own list. It never happens through a host
  ref, which could be another caller's shell, and never when the list round
  trip failed.
- Only through a daemon that refuses a command on a busy session and runs a
  command in a subshell; an older one would queue the run behind a busy
  shell, or end the session's shell at the guard's exit
  ([protocol.md, compatibility](protocol.md#compatibility-with-an-older-daemon)).
- Only a cross binary whose embedded build stamp is the client's own. A stale
  `hauntty-<os>-<arch>` beside the client is refused, never staged under the
  client's version.
- Before every run the same shell line checks that the path is not a symlink,
  is a regular file owned by the session user (`[ -O ]`) and has the expected
  sha256, and refuses (exit 97) otherwise; the probe skips symlinks too. In a
  sticky `/tmp` only the session user or root can then replace that file, so
  another local user cannot substitute a binary between check and run.
- `/tmp/hauntty` is never executed by a staged run, even when it is the same
  build: another caller's `connect` can `mv -f` a different binary over it at
  any time. Nothing is written over it or over `/tmp/hauntty-agent`.
- A staged run writes its own staged file and nothing else on the host.

Staged files stay in `/tmp` until `hauntty uninstall` removes them or `/tmp`
is cleaned (reboot, tmpfiles).

A staged run may carry a stdin payload. `bmc -s` sends the BMC account
that way: the request's `stdin`, which the daemon never writes to a record,
the rule of `exec --stdin-file`. The staged binary never prints it; the
daemon's masking of a stdin payload in recorded output applies on top, with
its limits ([Output masking](#output-masking): a part shorter than six
bytes alone is not masked).

### `hauntty kernel`

It reads `journalctl -k` and `dmesg` (through `sudo -n` when the user
cannot). In guests it runs either the guest's own hauntty, under the
[guest-binary rule](#which-guest-binary-may-run-as-root), or an inline `sh`
and `awk` query as root over the agent. Read-only.

### `hauntty bmc`

It is the one verb that talks to something other than a hauntty daemon: a
server's BMC, over HTTPS, from the client's process or from a staged run on
a session's host (`-s`). It carries the BMC account, which is often the
BMC's administrator. What holds:

- **Only GET reaches the BMC.** The transport of package `redfish` refuses
  any other method, and any path under `/Actions/`, before a byte is sent;
  no Redfish session is created (a POST, and state on the BMC); no `$expand`,
  no `If-Match`. A link's query is dropped, and a `nextLink` the BMC serves is
  followed only under the same rules and only when its query pages
  (`$skip`, `$top`). A test serves a fake BMC and fails on any other request,
  and a source test keeps the write methods out of the package. GET is
  read-only by the Redfish specification; a BMC that changed state on a GET
  would break it, and nothing here can prevent that. The BMC sees the reads
  in its own logs as the account's activity, if it logs reads at all.
- **The account goes only to the address typed, over TLS.** `http://` is
  refused, no proxy is used, and a redirect to another host or port is not
  followed. The certificate must chain to the system's roots (or
  `--ca-file`) and name the address, or match a `--pin`. Before a
  certificate is accepted, nothing is sent; the refusal names the
  fingerprint the BMC presented so that the operator can check it and pin
  it. `--insecure` sends the account to whatever answers at the address,
  and the report says `tls: unverified`.
- **The account is never recorded.** It comes from `--stdin-file`, never
  from the command line; it is not in an error, a warning or the report. In
  a staged run it is the command's stdin payload (above). It travels as an
  HTTP Basic header on every request, so every request carries it (inside
  TLS).
- **What a BMC serves is untrusted text.** The text form escapes every
  string of the report before it reaches a terminal (with `-s`, the whole
  report came from another host), like text from a daemon. Bodies are bounded (8 MiB each), the walk is bounded in resources
  and time, links are followed on the same BMC only, and a staged run's
  report is parsed as data.
- **A report is sensitive.** It holds serial numbers, MAC addresses, the
  BMC's account names and the BIOS settings. `-o` writes it mode `0600`.
- **Every read is kept, on the client.** Unless `--no-save` is typed, the
  client writes each report it read to `~/.hauntty/bmc/<address>/<UTC>.json`:
  mode `0600`, in directories of mode `0700` under `~/.hauntty`, the newest
  20 of each BMC, without the `--all` resource bodies. The store holds what
  a report holds (serials, MACs, account names, BIOS settings) and never the
  account, which no report carries. A `--self` run, on a session host, never
  writes it.
- **`hauntty ask` reads the store and never contacts a BMC.** It needs no
  account and sends nothing. Only regular files are read; one that is not a
  `bmc/v1` report is skipped and named. Text from a saved report is still
  what a BMC served: it is untrusted, quoted on flat lines and escaped in
  answers like any census value. Anyone who can write the store can make an
  answer say anything about a machine's hardware; the store is the
  account's, like the rest of `~/.hauntty`.
- **The census carries hardware identifiers.** To join a report to a
  machine, every census now records the MACs of the machine's physical NICs
  (`nic_macs`, readable by any account) and, where the account may read
  `/sys/class/dmi/id/product_uuid` (root on most Linux hosts), the SMBIOS
  UUID (`hw_uuid`). Both are in every saved census and its `--json`, not in
  the flat lines.

### Stated changes: `hauntty ensure`

**Experimental**: run on one site's lab machines; other systems may behave differently
([validation](validation.md#stated-changes-ensure-undo)).

`ensure` writes files and runs commands on many machines at once, and `undo`
does so to take a change back, so what they can and cannot be made to do is
stated here.

**It adds no reach.** Every step is an op the client already had: a command
in the caller's own session on a host (in a subshell, as that session's
user), `push` and `pull` on a host, `guest-exec`, `guest-push` and
`guest-pull` in a guest (as root, over the agent), and one new guest op,
`guest-ssh-keys`. `ensure` never adds `sudo`, not even to read: a host's
file the session's user may not read is `cannot apply` in the plan, and so
is one that user could not give its owner, group and mode back; a directory
that user cannot write in is a failure at the write step. Whoever can run
`ensure` can already run those ops: it is the operator of the client, with
the client's sessions ([who may drive a daemon](#who-may-drive-a-daemon)).

**What it can be made to do, and what not.**

- It writes the files and runs the commands of the change it was given,
  and nothing else. The change spec is read on the operator's machine and refused
  whole, with a line number, before anything connects: paths are absolute
  and clean, with no quote, `$`, backslash or newline; a file's owner is a
  user name; a `from=` file is a regular file of at most 1 MiB; a recipe's
  parameters are checked against narrow patterns (a scheduler name, a
  sysctl key and value, a unit name, a user name, one public key line) and
  are quoted for the shell.
- A roll-out changes only machines a plan of the same caller named, within
  15 minutes, for the same spec digest, and only cohorts a rehearsal of that
  spec covered; hosts and guests are cohorts apart. Another caller's plan is
  refused by name, as every handle is. These checks keep a caller from
  mistakes. They are not an authorization: whoever can write the account's
  state directory can satisfy them.
- An undo is not bound to the caller: any session of the account may ask for
  it, at any time, by the proof or the change id. The authority is the
  record. It is used only when its directory and files belong to the account
  and no other can write them, never through a symlink, and only when all of
  it reads back.
- A machine's own text never chooses what runs: a check is read for its exit
  code and its last lines, the captured state is fed back to the same
  machine's undo on stdin (in a guest inside a quoted `printf`; the client
  never evaluates it), and the keys `guest-ssh-keys` reads back are only
  compared.
- It says `undone` only of a machine that was read again and is as it was
  found: bytes, owner, group and mode of every file, and the captured state.
  With no captured state, that an apply was undone rests on the check
  command alone, which must pass with the apply in and fail after the undo;
  otherwise the machine is `not shown to be as before`.
- It does not change whose a file is, or its mode, unless the change spec
  says so. The daemon sets the owner, group and mode, kept or named by the
  change spec, on the temporary file before the rename, or nothing is written, and
  the file is read again after the change; no command changes the owner or
  mode of a path. A host's file the session's account could not keep so, or
  could not give the owner named, is `cannot apply`. ACLs, extended attributes, SELinux labels, `chattr` flags,
  hard links and times are neither kept nor compared: a file that depends on
  one of them can lose it, and the machine still reads as undone.
- It restores nothing over an edit: when a file or the captured state is no
  longer as the change left it, that machine is left as it is, by the undo
  a failed roll-out or rehearsal runs by itself too. The exception
  is a machine where the state the change left was not recorded (the apply
  failed or its end was not seen, or an earlier undo failed): an edit of
  that state made since cannot be detected and is overwritten. The undo's
  plan names those machines, and so does its result. The comparison comes
  before the write and is not one step with it: an edit made in between is
  overwritten.
- A machine that was `unknown` once and is undone is only read by a later
  undo. When it differs from what was found, the undo cannot tell a command
  that landed late from the same change made again on purpose: it says so,
  and takes the machine back only when `--again` was typed.
- It writes to no path that is a symlink: the plan refuses it and names the
  target, and the write looks again just before the rename. Two gaps stay.
  Only the last part of the path is looked at: a symlinked directory on the
  way is followed. And a look is not one step with what follows it: a
  symlink put in place after it is replaced by the rename (what it points at
  is not touched), and followed by a read. In a guest these run as root, so a guest user who can write in a directory on the
  path could redirect them; do not point a change at a path in a directory a
  user you do not trust can write. The ssh-key recipe's shell form writes in
  the user's own `~/.ssh`, and has this race.
- Where the path itself cannot be looked at (a guest that disables
  guest-exec, a daemon older than the client), no file is changed. A file
  there whose bytes are as wanted can be reported `already` although it was
  read through a symlink.
- A command in a guest cannot be stopped from outside. One past its deadline
  may go on as root, and the machine is then `unknown`, never `undone`. So is
  a host whose session shell went away under a step: the step can outlive it.
- The ssh-key recipe takes a public key from `--stdin-file`; a file that
  holds a private key is refused before anything is read into a command.
  The public key is part of the change spec, and so of its records.

**What is recorded, and where.** On the operator's machine, files `0600` in
`0700` directories:

- `~/.hauntty/changes/<change id>/`, one directory per roll-out and per
  rehearsal: the change spec, and for each machine the previous bytes of
  every file of the change and the state it captured, which is what an undo
  needs. It is written before the machine is touched. hauntty never removes
  these records, also after an undo;
- `~/.hauntty/census/ensure/`: each spec by its digest, and the caller's
  rehearsals (they stand for 4 hours).

They are records of the account, not tamper-evident, and contain whatever
the files held, so a change of a file that holds a secret keeps that secret
there: do not use `ensure` for such a file, or remove its change record when
no undo will be needed. The plan and the proof are handles
(`handles.json`).

No previous bytes of a file are kept on a machine. On a host each step is a
command of the caller's session and is recorded there like any other
(`cmdline`, `stdout`, `session.log`, the corpus), with a first line that
names the step (`: 'hauntty ensure: <step>'`): what a `capture` prints is in
that record, and what the undo gets on its stdin is not. In a guest nothing
is recorded, but hauntty gives a guest's command no stdin, so the captured
state is part of the undo's command line: while it runs, every user of the
guest who can list processes can read it. A state that would make that line
longer than 120 KiB is refused before the machine is touched. Do not capture
a secret.

**`guest-ssh-keys`.** The agent's `guest-ssh-get-authorized-keys`, `-add-`
and `-remove-` rewrite `~user/.ssh/authorized_keys` as root, creating
`~/.ssh` (0700) and the file (0600) owned by the user. The daemon uses them
only when `guest-info` lists them enabled, under the transport's deadline;
a request whose action, user or keys are malformed is refused before
libvirt is opened. A guest image that disables guest-exec and guest-file-*
but leaves these on is reachable for keys and nothing else. Three limits:

- The agent answers with the whole key file, and its call has no argument
  that bounds it. The daemon refuses a reply over 256 KiB before decoding
  it, but it has crossed the agent channel by then: a guest user whose key
  file makes a reply over libvirt's 10 MiB buffer could make libvirt drop
  that guest's agent channel until it reconnects.
- The agent replaces a key file that is a symlink, and hauntty cannot see
  through this route that it was one.
- An undo removes the key and compares the list of keys. A `~/.ssh` or a key
  file the agent created, and the mode 0600 it set, stay.

## Advisory details

The advisories are listed in [SECURITY.md](../SECURITY.md#advisories). All
three were found and fixed in development builds between 0.2.0 and 0.11.4;
of those builds only the tags v0.5.0 to v0.7.0 were ever public, and they
were withdrawn ([CHANGELOG.md](../CHANGELOG.md)). No earlier version was
examined again against the advisories: treat every version before 0.11.4,
including 0.2.0 and the withdrawn tags, as affected by all three. The remedy
is to upgrade. In each table, the last column says where the fix lives: a fix
in the client takes effect when the client is upgraded, a fix in the daemon
only when that host's daemon is restarted onto the fixed build.

### HSA-2026-001: guest binaries run as root without a trust check

| What | Who could do it | Effect | Fix in |
|---|---|---|---|
| A hypervisor daemon answering a guest list (`guest ls`, the `--guests` sweeps of `exec --each`, `kernel`, `wait --until`) or a census over the agent (`inventory --via-agent`, `logs --vm`) probed `/tmp/hauntty` and `/tmp/hauntty-agent` in each guest and ran the first executable it found (`version`, `inventory --self`) as root | an unprivileged user in a guest whose `/tmp` is world-writable | root in that guest | daemon |

Now: a guest-side binary runs only under the
[guest-binary rule](#which-guest-binary-may-run-as-root). A client limits
what it asks of a daemon that predates the rule
([protocol.md, compatibility](protocol.md#compatibility-with-an-older-daemon)).
Residual: between the regular-file check and root opening a guest candidate,
its owner can swap it for a symlink to a device. The bytes never run (the
copy is digested again), but opening some devices has side effects (a
watchdog, for example). It is open ([known gaps](../SECURITY.md#known-gaps)).

### HSA-2026-002: daemon crash and client-side trust issues

Found by an audit. None gives a remote party access they did not already
have: each needs either an account on a host involved or a daemon that is
hostile to its client.

| What | Who could do it | Effect | Fix in |
|---|---|---|---|
| A `read` request with a negative `offset` | anyone who can reach the daemon's socket (the daemon's own account) | the daemon panicked and every session on the host ended | daemon |
| A `read` request whose `stream` is a relative path | the same | returned files outside the session directory (readable by that account anyway; it defeats any future read-only role) | daemon |
| A session name containing shell syntax | a hostile or compromised remote host | ran a command in the operator's shell through the documented `eval "$(hauntty connect …)"` | client |
| Reported user, host, name or SID reaching `ssh`, a remote shell line or a local path during `upgrade` | the same | option or command injection on the operator's machine | client |
| A socket created at `/tmp/hauntty-<ref>.sock` | another local user on the client machine | received command text, `--stdin-file` payloads and `push` bodies meant for a daemon | client |
| A file created at `/tmp/hauntty` before the first `connect` | another local user on the remote host | their program ran as the connecting account | client |
| Group-readable records (`~/.hauntty` `0750`, logs `0644`) | another local user in the same group (on macOS, every account) | read command lines and captured output | daemon |
| The local name and mode of a pulled file taken from the response | a hostile remote host | chose which file in the current directory `pull` wrote | client |

The socket row is closed in two steps: a name that exists when the client
checks it is refused by owner, and one created after that check by the
listener's account ([Other local users and `/tmp`](#other-local-users-and-tmp)).
The remote host's side of the `/tmp` rows is in HSA-2026-003.

Fixed in the same round, as correctness or availability: an exit-code file
caught mid-write was read as success; a queued command reaching its deadline
interrupted the command running ahead of it; `pull --sudo` of a file over
the cap never returned; a census could block for ever behind a descendant of
`sudo`; masked output was readable before it was masked; a panic in one
request handler ended every session.

### HSA-2026-003: input from a remote host, a guest or another local account trusted without a check

Found by tests and fuzz targets on the parsers of text that comes from the
other side, and by reviews of what another local account can place in
`/tmp`. Each needs a host that is hostile or already compromised when the
operator connects to it, root in a guest, or a local account on a censused
or connected host.

| What | Who could do it | Effect | Fix in |
|---|---|---|---|
| The host's answer to `uname -sm` was joined into the path of the binary to deploy | a hostile or compromised remote host, at a `connect` that deploys to another platform | `connect` copied a file of the operator's to that host: any file whose path the host could guess and that has no space in it. This is the serious one: it reads from the operator's machine. | client |
| A blank line in a guest's reply to the census probe | root in a guest on a hypervisor whose daemon censuses it | the hypervisor's daemon panicked and every session on the hypervisor ended | daemon |
| A listening process named like `pid=1` | any local account on a host being censused | the port census attributed that account's listener to another process (for example pid 1) | daemon |
| A reply line cut short after `daemon runs ` | a hostile or compromised remote host | `upgrade` ended with a panic instead of an answer about that host | client |
| A working directory whose name contains a problem marker such as `(stale)` | the session's own user | `connect` did not see the live daemon and started a second one; an upgrade ended a session without saying | client |
| A `done` reply without an exit code; any non-error reply taken as the acknowledgement | a daemon that does not follow the protocol | `exec` reported success (`rc 0`) for a command with no recorded result | client |
| A socket created at `/tmp/hauntty-<sid>.sock` on the remote host after that account's daemon had stopped | another local user on the remote host | a later `connect --sid`, or the re-forward `exec` makes when its forward has died, sent command text, `--stdin-file` payloads and `push` bodies to that user's process: the forward ended at that name, which `sshd` connects to with no owner check | client |
| A `/tmp/hauntty` created between the guard's check and the run, one of the account's own that group or others can write, or a hard link to another file of the account | another local user on the remote host | their program, or a file of the account they chose, ran as the connecting account | client |
| A session ID reported by a host that names another host's live forward | a hostile or compromised remote host that knows that ID | `connect` replaced the other host's forward, so later commands for that ID went to the reporting host; the check was skipped when the client's record was missing or unreadable | client |
| Escape sequences or newlines in a session name, working directory or host a daemon reports | a hostile or compromised remote host | `list` printed them unescaped: they reached the operator's terminal, could forge a row, and chose the host in the `connect … --upgrade` line `list` suggests | client |
| An `ssh` process of another account whose command line names this client's socket | another local user on the operator's machine (Linux) | the client took it for one of its forwarders and ended its own new forwarder as a duplicate | client |
| `uninstall` run as root on a shared host | the operator | it stopped every account's hauntty daemon on the host | client |

What changed, row by row: a platform answer must be two plain names before
it is used in a path; the census's parsers of guest text ignore what is not
a data line, and a fault while parsing one guest's reply costs that guest,
not the daemon; a port is attributed to the last pid `ss` prints on its
line, never to text inside a process name; the client takes only what the
protocol defines as an acknowledgement and an exit code; the forward ends at
the daemon's own socket in the account's state directory, and a lease holder
that refuses ends the forward. The checks that close the last six rows are
described under [What a client trusts from a daemon](#what-a-client-trusts-from-a-daemon)
and [Other local users and `/tmp`](#other-local-users-and-tmp). The parsers
of the first five rows have fuzz targets that hold those properties, run on
every change; the client's handling of replies is tested against a daemon
that breaks the protocol; a planted socket and a planted `/tmp/hauntty` are
end-to-end cases ([e2e/README.md](../e2e/README.md)).
