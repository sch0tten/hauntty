# Security policy

## Reporting a vulnerability

Report a vulnerability privately, through GitHub's private vulnerability
reporting: open a
[private security advisory](https://github.com/sch0tten/hauntty/security/advisories/new)
(the repository's Security tab, "Report a vulnerability"). Only the
maintainer sees it, and the fix and the advisory are prepared there. The
repository has no public issue tracker, so this form is the only channel;
put nothing about a vulnerability anywhere public.

Include a description, the affected version and, if possible, the steps to
reproduce. Expect an acknowledgment within a few days. Please allow time for
a fix before any public disclosure.

## Supported versions

hauntty is pre-1.0. Security fixes are made on the latest release only.

| Version | Supported |
| ------- | --------- |
| 0.11.x, from 0.11.4 | yes |
| every version before 0.11.4: 0.2.0 and older, and the withdrawn v0.5.0 to v0.7.0 | no; treat it as affected by every [advisory](#advisories) |

Between 0.2.0 and 0.11.4 only the tags v0.5.0 to v0.7.0 were ever public,
for a short time, and they were withdrawn; every other version between was
an unpublished development build ([CHANGELOG.md](CHANGELOG.md)).

A fix in the daemon takes effect on a host only when that host's daemon is
restarted onto the fixed build (`hauntty upgrade`, or `connect --upgrade`).
Deploying a newer binary does not replace the code of a running daemon, and a
restart ends that host's sessions, so it is never done implicitly.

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
planned on the [roadmap](ROADMAP.md#trust-and-authentication), not in
this release.

## Trust model

**hauntty is built on the SSH trust the operator already has, and adds no
way in of its own.** It opens no network port: the daemon's only endpoint is
a Unix socket, reached through the operator's own SSH connection. It stores
no key, token or password, and runs the system `ssh` and `scp` with the
operator's configuration. It has no cryptography of its own:
confidentiality, integrity and host authentication are SSH's. What the
account cannot do over SSH, hauntty cannot do. Transport security and
identity are easy to get wrong, and an operator already has an answer to
both that they have reviewed and can audit.

The cost of that decision:

- **The account the daemon runs as is the whole trust boundary.** There is
  no authentication handshake on the socket. Any process of that account on
  the host can drive every session there, and hauntty cannot tell two
  callers of one account apart. Telling them apart is planned as a layer on
  top of SSH, not a replacement for it
  ([ROADMAP.md](ROADMAP.md#trust-and-authentication)).
- **A daemon's report is input, not truth.** The client checks every value a
  daemon reports before it becomes a path, an `ssh` argument, a line that is
  evaluated or text on the terminal, and only its own record decides where a
  command runs. A compromised host can still lie about itself.
- **On a hypervisor, the guest verbs run as root in guests.** A daemon whose
  account can open libvirt's read-write socket can execute in every guest
  that runs a qemu-guest-agent. That is not new privilege, but it is one
  command away.

- **A daemon reads a host only when asked, with one exception that is off
  by default.** A daemon started with `--resident-inventory` on a
  hypervisor reads libvirt once a minute with no request in flight (the
  domain list, and each domain's definition for its host devices), and
  holds a libvirt connection for as long as it lives. It calls no guest
  agent, enters no guest and writes nothing
  ([details](docs/security-model.md#the-resident-inventory)).

Use hauntty on hosts where the SSH account is already fully trusted:
single-tenant servers, dedicated infrastructure, your own fleet. Do not use
it where untrusted users or services share the daemon's account, and do not
rely on it as a privilege or tenant boundary.

What is checked where, how local state is kept from other accounts, what
each privileged operation reads, writes and executes, and the rules and
limits of output masking are in
[docs/security-model.md](docs/security-model.md). What has run against real
systems, and what has not, is in [docs/validation.md](docs/validation.md).

## Known gaps

Open, and tracked with their status in
[ROADMAP.md](ROADMAP.md#trust-and-authentication).

- **No socket authentication handshake** (nonce or token). Until it exists,
  the daemon's account is the whole trust boundary.
- **A daemon still chooses some things**: the name of a session created on
  it without `--name` (a ref for that session only), and which two targets
  `--each --guests` treats as one machine. The host name a daemon reports
  is not a ref
  ([details](docs/security-model.md#what-a-client-trusts-from-a-daemon)).
- **`--yes` confirms any detected prompt**, including a destructive
  confirmation. A prompt of a process the daemon's account cannot inspect
  (`sudo` or `su` asking for a password) is reported as `unknown` and is not
  answered.
- **The remote binary lives in `/tmp`.** A local user who creates
  `/tmp/hauntty` first denies that account `connect`; the file is refused,
  not run ([details](docs/security-model.md#other-local-users-and-tmp)).
- **The device-open race** in the guest-binary check
  ([HSA-2026-001](docs/security-model.md#hsa-2026-001-guest-binaries-run-as-root-without-a-trust-check)).
- **The shell form of the container-image read** does not resolve a
  symlinked directory inside the container's root
  ([details](docs/security-model.md#reading-container-images)).
- **No test runs against a real qemu-guest-agent**
  ([validation](docs/validation.md#guests)).
- **Records stay on disk** after the session ends, and masking is applied
  once: output a background job writes after its command ended is not
  masked ([details](docs/security-model.md#output-masking)).
- **A census running as root can block** on another user's container store
  if it sits on a file system whose server never answers.
- **`hauntty bmc` sends the BMC account with every request** (HTTP Basic,
  inside TLS), and with `--insecure` to whatever answers at the address.
  Pin the certificate instead
  ([details](docs/security-model.md#hauntty-bmc)).
- **`hauntty ensure` and `undo` are experimental**: they have run on one
  site's lab machines only ([validation](docs/validation.md#stated-changes-ensure-undo)).
  Their gaps ([details](docs/security-model.md#stated-changes-hauntty-ensure)):
  - **The previous bytes of every file a change writes stay** on the
    operator's machine (`~/.hauntty/changes/`, `0600`) and are never
    removed: a file that holds a secret leaves a copy there.
  - **A captured state is visible in a guest's process list** while the undo
    runs: hauntty gives a guest's command no stdin. A state that needs a
    command line over 120 KiB is refused. On a host it is in the session's
    record.
  - **Symlinks on the way to a file.** A path that is itself a symlink is
    refused, in the plan and again before the write. A symlinked parent
    directory is followed: a guest user who can write in a directory on the
    path could redirect what is written there as root. A symlink swapped in
    at the path itself after the last look is replaced by the write, not
    followed; a read of the path follows it. The owner and mode are set on
    the new file before it is put in place, never on the path.
  - **An edit made between the comparison and the write** is overwritten, by
    a change and by an undo.
  - **An edit an undo cannot detect.** Where the state the change left was
    not recorded (the apply failed or its end was not seen, or an earlier
    undo failed), an edit of that state made since is overwritten. The
    undo's plan and its result name those machines.
  - **Not everything a file carries is kept.** Its owner, group and mode
    are, and are compared. ACLs, extended attributes, SELinux labels,
    `chattr` flags, hard links and times are neither kept nor compared.
  - **The agent's own ssh-key call has no size argument**: a guest user with
    a key file over about 10 MiB could make libvirt drop that guest's agent
    channel.

## Advisories

Found and fixed in development builds before 0.11.4, the first public
release since 0.2.0; listed because the fixes define the current trust
model. No earlier version was examined again against them: treat every
version before 0.11.4, including 0.2.0 and the withdrawn v0.5.0 to v0.7.0,
as affected by all three. The remedy is to upgrade to 0.11.4 or later, and
to restart each host's daemon onto it. The full record of each (who could do
what, the effect, whether the fix is in the client or the daemon) is in
[docs/security-model.md](docs/security-model.md#advisory-details).

| Identifier | Summary |
|---|---|
| [HSA-2026-001](docs/security-model.md#hsa-2026-001-guest-binaries-run-as-root-without-a-trust-check) | A guest user could get root in their guest through a hypervisor daemon's probe of `/tmp/hauntty`. |
| [HSA-2026-002](docs/security-model.md#hsa-2026-002-daemon-crash-and-client-side-trust-issues) | A `read` request could crash the daemon or name a file outside the record; values a daemon reported reached the operator's shell, `ssh` and local paths unchecked; another local user could plant the socket or the binary in `/tmp`, or read records. |
| [HSA-2026-003](docs/security-model.md#hsa-2026-003-input-from-a-remote-host-a-guest-or-another-local-account-trusted-without-a-check) | A remote host could make `connect` copy a file of the operator's to it, take over another host's forward, or write to the operator's terminal through `list`; a guest could end a hypervisor's daemon; another local user could receive what a forward sent, or have a file of their choosing run as the connecting account. |
