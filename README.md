# hauntty

**Hand a KVM fleet to an AI agent, through the SSH you already run.**

hauntty lets an operator, or an AI agent working for one, ask a whole KVM
fleet a question (hosts, VMs, containers, units, ports, packages, GPUs) and
act on exactly the machines the answer names. A machine it could not read is
named with the reason, never counted as clean. It works through the SSH you
already run: no new port, no new credential, nothing installed in any guest.
One Go binary, Apache-2.0.

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

![Two panels of horizontal bars, the same model on the same 400-VM audit, 3 runs per arm. Model cost per run: plain SSH $2.04 (runs $1.69, $2.35, $2.09), hauntty $1.25 (runs $1.36, $1.14, $1.25), 39% lower. Elapsed time per run: plain SSH 623 s (runs 530, 834, 506 s), hauntty 374 s (runs 351, 361, 410 s), 40% lower.](docs/assets/audit-400.svg)

**The same model, the same 400-VM audit:** through hauntty the agent's
model cost was **$1.25 per run against $2.04** with plain SSH (39% lower)
and the audit took **374 s against 623 s** (40% less elapsed time), with
86, 86 and 86 of 86 items correct against 85, 86 and 85. Limits: a
lab-controlled fleet and one task, measured with the 0.11.4 release
candidate, which was tuned on that task; three runs per arm, where
p = 0.10 is the floor of the exact test; one of the two hypervisors ran an
older daemon. Conditions, every run and the earlier studies:
[docs/results.md](docs/results.md).

## Updates in this release (v0.11.7)

**A change stated as the state wanted, with a way back (experimental).**
Until this release a change was one command sent to the machines an answer
named. `hauntty ensure` takes the state wanted: it plans, rehearses the
change on one machine of each kind and leaves it as found, rolls out in
waves that stop at the first machine not proven, and keeps what
`hauntty undo` needs before a machine is touched. "Undone" is reported only
after the machine was read again and is as it was found
([tour](docs/tour.md#changing-machines-a-stated-change)).

**The rules, held by a gate.** The rules for reading hauntty's output were
text an agent had to remember, and in every measured run one was still
broken. `hauntty hook claude` runs in the agent's harness before each
command: it refuses a hauntty call whose output is cut, filtered or
redirected, with the rule and the call to run instead. It never rewrites a
command and it fails open
([agent guide](docs/agent-guide.md#with-a-hook)).

**Hardware and firmware from the BMC (experimental).** `hauntty bmc` reads a
server's inventory over Redfish, GET only, and
`hauntty ask node03 'fw BIOS version<2.05'` answers from the saved report,
joined to the host by its hardware, never by its name
([tour](docs/tour.md#server-hardware-from-the-bmc)).

**Security.** Built with Go 1.27.5: four standard-library advisories affect
the 0.11.4 binaries. Upgrade.

How each design was chosen, what was measured and what was not:
[release notes](https://github.com/sch0tten/hauntty/releases/tag/v0.11.7) ·
[CHANGELOG.md](CHANGELOG.md).

## Try it: one question, offline

The sample census ships with the source, at
`internal/census/testdata/contract/fleet.json`. With only the binary, fetch
the sample of this version:

```bash
curl -fsSLO https://raw.githubusercontent.com/sch0tten/hauntty/v0.11.7/internal/census/testdata/contract/fleet.json
```

```console
$ hauntty --profile agent inventory --from fleet.json --ask 'unit state=failed'
# hauntty census ask v2 taken=2026-12-01T18:00:00Z machines=13 complete=false saved=- reach=nest+agent+match=lab-*+health+kernel+pkg=ghost,openssl+unit=ghost.service,metrics-agent.service vms_filtered=7 guest_parallel=32 guest_parallel_min=8 throttled=12.5 deployed=1 asks=1 lines=4 bytes=574
[u1] unread 3, not checked (say so) — agent=absent: node02/dark node03/lab-dark; agent=no-exec: node02/rhel9; and unread above 1, not read, so the machines under it are unknown: x-gone
# [a1] unit state=failed   1 of 7 read [u1]
1 data.mount state=failed   on: node02/qa-n02-003
next: hauntty guide   (the rules of this build; read it once)
$ echo $?
1
```

The sample is a synthetic fleet with invented names; nothing is contacted.
Of the 7 guests read, one has a failed `data.mount` unit. The `[u1]` line
names the machines that could not be read, with the reason. None of them is
counted as clean, and the exit status is 1 because the answer is not a
clean verdict.

## Then ask a fleet, read-only

One call, from the machine `ssh` is run on, against a host that already
accepts the login:

```bash
hauntty ask ops@node01 --once 'unit state=failed' 'port origin!=unit by origin'
hauntty ask 'node02/*' --once 'vm state!=running' 'unit state=failed'   # a hypervisor's guests, through their agent
```

A question changes nothing on the machines it reads. hauntty connects over
SSH, copies its own binary to `/tmp` on the host, collects what the
questions need and prints the answer; `--once` closes the sessions the call
opened and saves nothing. `hauntty uninstall ops@node01` removes what it
left on that host.

## Install

```bash
TAG=v0.11.7
gh release download "$TAG" -R sch0tten/hauntty -D ~/.local/bin -p 'hauntty-*64' -p SHA256SUMS
```

Then check the checksums and the build attestations and link the binary for
the machine: [docs/install.md](docs/install.md) has the commands, the build
from source, a prompt that has an agent install it and ask one read-only
question, and what hauntty leaves on a host. Remote hosts need SSH access,
bash, and Linux with glibc (amd64 or arm64) or macOS on Apple Silicon.

## What it is for

- **The audit after an incident, the check before a rollout.** One call
  asks many questions of many machines, guests included, and every answer
  names the machines it could not read.
- **Acting on exactly the machines an answer named.** `{{a2}}` is the
  machines answer `a2` named: `run '{{a2}}' --change '…' --verify` changes
  them and proves the result, `ensure` states a change and keeps its undo,
  `changed` shows what moved since the first look, and `fill` writes a
  report whose machine lists come from the answers, not from typing.
- **Guests that accept no login.** A libvirt guest is read through its
  qemu-guest-agent: no sshd, no guest network, no credential in the guest.
- **GPU hosts.** Cards are census facts, on the host, split into MIG
  instances or passed whole to a guest.
- **A shell that keeps its state**, for the work that is one host at a
  time: each session keeps its directory and environment between commands,
  and every command is recorded.

Each of these, with its commands and output, the comparison with ssh, tmux
and Ansible, the scale it has run at and how it is tested:
[docs/tour.md](docs/tour.md).

## Security model: no new way in

hauntty opens no port and adds no credential. The operator has already
decided who may reach a host and how: an account, its keys, the SSH server's
policy. hauntty uses that decision and adds none of its own: **no listening
port, no credential of its own, no cryptography of its own.** The daemon's
only endpoint is a Unix socket reached through the SSH connection, and what
the account cannot do over SSH, hauntty cannot do.

- **The account the daemon runs as is the whole trust boundary.** Any process
  of that account on the host can drive every session there. hauntty cannot
  tell two callers of one account apart.
- **On a hypervisor, the guest verbs run as root in guests.** A daemon whose
  account can open libvirt's read-write socket can execute in every guest
  that runs a qemu-guest-agent. That is not new privilege, but it is one
  command away.
- **A client treats a daemon as untrusted input**, and a session name or a
  host resolves only where the client bound it. A compromised host can
  still lie about itself.

| Where | Use it? |
|---|---|
| Hosts where the SSH account is already fully trusted: single-tenant servers, a fleet of one's own | Yes. This is what it is built and tested for. |
| Hosts where other people or services share the daemon's account | No. |
| As a privilege or tenant boundary | No. It is not one. |

How to report a vulnerability, the known gaps and the advisories are in
[SECURITY.md](SECURITY.md); each privileged operation, what a client trusts
from a daemon and the limits of output masking are in
[docs/security-model.md](docs/security-model.md).

## Limits

- The remote needs `bash`, and Linux with glibc (amd64, arm64) or macOS on
  Apple Silicon. No musl hosts (Alpine), no Windows.
- No caller authentication: the account is the boundary (see above).
- `ensure` and `undo` are experimental: run on one site's lab machines, and
  their limits are stated where they are used
  ([validation](docs/validation.md#stated-changes-ensure-undo)).
  `hauntty bmc` is experimental: validated against one server's BMC.
- 16 sessions per host; file transfer up to 16 MiB (`scp` or `rsync` beyond
  that). Waiting-for-input detection is Linux only. `--yes` on `exec`
  answers any prompt it detects, including a destructive one.
- Run with up to 300 guests on one hypervisor and 400 on two
  ([scale](docs/tour.md#scale)). Thousands of short-lived microVMs on one
  host (no libvirt, no guest agent) are not its case.
- What it adds is on questions the census answers. A question outside its
  facts (what a proxy's configuration points at, the software version
  inside a container) is a `run` of one's own command, and there hauntty is
  a transport that names every machine it reached and did not.
- A guest's reply comes back whole when its command ends, bounded inside
  the guest at 3 MiB − 64 KiB of output (stdout and stderr together, as
  `guest exec --help` states). Nothing streams out of a guest yet.
- Pre-1.0: the wire protocol and the `--json` output are documented, and may
  still change between minor versions.

## What comes next

`ensure` and `undo` lose the word experimental when they have run on more
than one site's machines; `bmc` when more vendors' BMCs have been read.
Also on the roadmap: workload identity for callers and
daemons with SPIFFE, issued by SPIRE, as the strong form of socket
authentication; a gateway for agents of several users and tenants; a
scale-out tier toward thousands of hosts; change detection from the
hypervisor's own counters with nothing run in the guest. Each item, with
its status: [ROADMAP.md](ROADMAP.md).

## Write-ups

- [One AI Agent, Two Ways to Audit 400 VMs](https://ure.us/articles/hauntty-400-vm-audit/): the audit result, in two minutes.
- [When a Fleet Audit Changes the Fleet](https://ure.us/articles/harness-for-fleet-agents-hauntty-measured/): how the read path was tested, a defect where the census started the service it was checking, and what is not shipping yet.

## Status

Pre-1.0. The development between 0.2.0 and 0.11.4 is not in this
repository's git history: [CHANGELOG.md](CHANGELOG.md) and the advisories
in [SECURITY.md](SECURITY.md) are its record. All documentation, by
reader: [docs/](docs/README.md). Contributions:
[CONTRIBUTING.md](CONTRIBUTING.md), and [AGENTS.md](AGENTS.md) for a coding
agent working in this repository. Vulnerabilities: [SECURITY.md](SECURITY.md),
privately.

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
