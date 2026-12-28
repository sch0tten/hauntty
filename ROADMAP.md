# Roadmap

What hauntty does not do yet, grouped by theme. It is a list of known gaps
and intended work, not a schedule: there are no dates here because none could
be kept honestly. What has shipped is in [CHANGELOG.md](CHANGELOG.md).

Status words:

| Status | Meaning |
|---|---|
| **designed** | The shape is decided and written down (an ADR, or the entry itself). Not built. |
| **planned** | Will be built. The design is still open. |
| **running** | In place and in use; the entry says what is still open about it. |
| **not started** | A known gap. Nothing is decided. |
| **experimental** | In a release, and checked against less than the rest of it; the entry says what. |
| **to verify** | Built, but not yet checked against the real thing (hardware, a distribution, a failure that was seen once). |
| **undecided** | A proposal. It may not be built. |
| **not planned** | Considered and declined, with the reason, so it is not proposed again. |

Contents: [Scale](#scale) ·
[Trust and authentication](#trust-and-authentication) ·
[Commands and results](#commands-and-results) ·
[Sessions and connect](#sessions-and-connect) ·
[Waiting](#waiting) ·
[Guests](#guests) ·
[Census](#census) ·
[Health and GPUs](#health-and-gpus) ·
[Logs](#logs) ·
[macOS hosts](#macos-hosts) ·
[Proposals](#proposals) ·
[Project](#project)

## Scale

**What has run.** Builds made before the 0.11.4 tag were driven against
300 guest VMs under QEMU/KVM on one hypervisor (the first level, host → VM),
with containers inside the guests (the second level), in two rounds of live
validation and in measured audits that ended in a change sent with its
proof. That hypervisor has three NVIDIA GPUs: one was sliced with MIG into
three instances, two of them held by containers on the hypervisor while the
300 VMs ran, and an earlier version reported a card passed whole through to
a VM by QEMU. The answer format was also checked offline, on generated
fleets of up to 2,500 guests. No single host with more guests has run, and
none of it was a production fleet. The full record, with what ran on which part, is in
[validation.md](docs/validation.md#fleet-size).

**How a fleet is read today.** The design rule is non-blocking scale-out:
a larger fleet adds hosts that work side by side, and no machine holds the
answer for the others. Part of that rule is built:

- Each hypervisor runs its own daemon, which reads only its own guests, in a
  window sized to that host: one guest per host core (4 to 64), halved
  while the host's CPU or memory pressure is high
  ([census.md](docs/census.md#--guest-parallel-nauto)).
- Hosts are independent. A call on several hosts reads them in parallel,
  and their answers merge into the same grouped lines, one line per fact.
- A read-only `run` on several machines gives each a deadline (20 s unless
  `-t` is given) and names the late ones instead of holding the answer.
- A guest whose agent does not answer is bounded by a deadline of hauntty's
  own and named unread; a census bounds each guest by its own limits.

Part is not built:

- A guest that is slow but not dead holds its slot in the window until its
  bound; a collection has no overall deadline; a result that arrives late is
  not kept anywhere. All three are the row "An answer that never waits for
  the slowest guest" under [Guests](#guests).
- A daemon keeps no index of its machines between calls: the row "An index
  of a host's VMs and containers in the daemon's memory" under
  [Guests](#guests).
- The daemon socket has no caller authentication of its own: the first row
  of [Trust and authentication](#trust-and-authentication).

| Item | Status | Today |
|---|---|---|
| **A scale-out tier modelled on spine-and-leaf networks**, for thousands of hosts and tens of thousands of VMs and containers. Leaves are the per-host daemons, each reading only its own guests. Spines are aggregation points that fan out to the leaves, merge and de-duplicate their answers and hold the fleet's index, so the client talks to a few spines whatever the size of the fleet. No leaf waits on another; any spine can serve any leaf, so there is no single point to wait on; a slow leaf is named late, as a slow guest is | planned | The client is the only aggregation point: it reaches every host itself and merges what they answer. What a spine would rest on exists: independent per-host daemons, grouped answers that merge by fact, a deadline per machine. What it needs does not: the fleet's index, a place where late results are kept, and authentication between the tiers beyond the operator's SSH (the workload-identity row under [Trust and authentication](#trust-and-authentication)). Nothing of the tier is built or tested. |

## Trust and authentication

The security consequences of these gaps are in [SECURITY.md](SECURITY.md#known-gaps)
and [docs/security-model.md](docs/security-model.md).

| Item | Status | Today |
|---|---|---|
| **Caller authentication on the daemon socket** (a nonce or token handshake) | planned | The socket is `0600`; any process of the daemon's account can drive every session. The account is the whole trust boundary. |
| **Workload identity for callers and daemons** (SPIFFE identities, issued by SPIRE): each client and each daemon holds an identity issued after node and workload attestation, and the daemon's socket handshake authenticates the caller by that identity instead of by the socket's file permissions. It is the strong form of the caller-authentication row above | planned | The operator's SSH connection carries every call, and the daemon's socket can be opened only by the daemon's account (`0600`). hauntty issues and checks no identity of its own ([security design](docs/security-model.md#the-security-design-of-this-version-stated-plainly)). |
| **Attestation per session and per tunnel**: every session carries an attested record of who asked (the caller's identity), which build ran (the binary's digest) and on which machine (node attestation; hardware and GPU attestation where the host offers it), with credentials that live only as long as the session; the proof of a change carries that record. Builds on the workload-identity row | planned | The session log records every command and how it ended, the build stamp names the binary's commit, and a staged binary's digest is checked before it runs, as a guest-side binary's is under the trust rule. None of it is signed or attested to anyone else ([security design](docs/security-model.md#the-security-design-of-this-version-stated-plainly)). |
| **A gateway for agents, for several users and several tenants**: a point between agents and daemons that authenticates each agent, authorises it per tenant and scope (which hosts and guests, which verbs, read-only or change), limits its rate and keeps the audit record, so that several users and tenants can share one fleet with separation. It is the natural role of a spine in the scale-out tier ([Scale](#scale)), and the place where a per-guest allow-list (the undecided row below) would be enforced | planned | One daemon per account, reached by whoever holds that account's SSH access; sessions have no owner column; there is no allow-list per guest. hauntty is not a tenant boundary ([SECURITY.md](SECURITY.md#known-gaps), [security design](docs/security-model.md#the-security-design-of-this-version-stated-plainly)). |
| Names a daemon still chooses | not started | A ref resolves only where the client bound it, and a host ref is only the typed target or its host part. A daemon still names a session the operator creates on it without `--name`, and `--each --guests` merges two targets whose daemons report the same machine ID and host name ([security model](docs/security-model.md#what-a-client-trusts-from-a-daemon)). |
| **A prompt allow-list for `--yes`**, or handing the prompt back to the caller | planned | `--yes` answers any prompt it detects, including a destructive confirmation. |
| **Move the remote binary out of `/tmp`** (to `~/.hauntty/bin/`) | planned; needs a design record | Every remote invocation checks that `/tmp/hauntty` exists and is the account's own regular file that no one else can write, so a file another local user planted there first blocks `connect` and is not run. Moving it removes that denial and the tmp-cleaner case. It changes where every deployed host keeps the binary, and what a hypervisor finds in a guest that was reached by `connect`. |
| Move the socket link out of `/tmp` on the operator's machine | not started | The client dials a `/tmp` link only if the link and its socket belong to the calling account, and keeps the connection only if the listener runs as that account. |
| Expire or bound recorded command output | not started | `cmd.N/stdout` and `stderr` stay on disk after the session ends, until `hauntty uninstall` or the operator removes `~/.hauntty`. Masking narrows what a record can hold; it does not expire it. |
| Run a trusted guest binary from a root-only directory on an exec-capable filesystem | planned | The private copy is made in the guest's `/tmp`; where `/tmp` is `noexec` the binary does not run and the script tier answers. |
| Open a guest candidate without following a path that was swapped after the check | planned | Between the regular-file check and the open, the file's owner can swap it for a symlink to a device. The bytes never run (the copy is re-digested), but opening some devices has side effects. |
| A per-guest allow-list for the guest verbs | undecided | hauntty does not encode which guests an operator may reach; that stays with whoever owns the infrastructure. |
| A deadline on reading another user's container store | planned | `O_NONBLOCK` covers a FIFO, not a FUSE mount whose server never answers; a census running as root can block there. |
| Resolve symlinked directories in the shell form of the container-image read | not started | The in-process form resolves the whole path inside the container's root. The shell form resolves only a final symlink ([security model](docs/security-model.md#reading-container-images)). |
| Check that the kubeconfig used for Services belongs to this node's cluster | not started | The pods read proves it (a pod on this node); the Services read uses the same kubeconfig without that proof. |

## Commands and results

| Item | Status | Today |
|---|---|---|
| Mask what a background job writes after its command ended | not started | Masks are applied once, when the command ends, by rewriting the record in place. A job that still holds the file open appends unmasked text after that. |
| A deadline on a line that traps SIGINT in the session shell | not started | A deadline ends the whole command line by interrupting the session shell. A line that set its own `trap … INT` there (inline) takes the interrupt over: bash runs the trap and goes on with the line after the deadline. The result says so instead of "stopped", and a shell that has not come back within 5 s is replaced, which ends the line but loses the session's directory and environment. A script in a subshell (`--script`) is not affected. |
| **A change stated as the state wanted**: the operator names the machines and the state; hauntty reads the current state, plans (already so, will change, cannot, unread), rehearses on a canary machine of each kind (check, apply, verify, apply again with no effect, undo, compare with what was found), rolls out in waves that stop at the first machine not verified, and keeps the previous state for an undo and a proof per machine | experimental; in this release | Built: `hauntty ensure` and `hauntty undo`, with five recipes (I/O scheduler, sysctl, unit enablement, a line in a file, an ssh key). Tested on stand-in machines and a stand-in guest agent, with one end-to-end flow on container hosts, and run on one site's lab machines: 8 guests of one hypervisor through a real guest agent, and one host. Not run: a second site, RPM-family guests, a roll-out to more than 8 machines ([validation.md](docs/validation.md#stated-changes-ensure-undo)). For a change those tests do not cover, `run --change --verify` stays the simpler tool: one command, proved by a question asked before and after. |
| `ensure`: remove old change records on request | not started | A change record holds the previous bytes of every file a change wrote (`~/.hauntty/changes/`, `0600`) and is never removed by hauntty, also after an undo ([security model](docs/security-model.md#stated-changes-hauntty-ensure)). |
| `ensure`: write a host's file the account cannot write | undecided | `ensure` adds no `sudo`: a file the account cannot read, or could not give its owner, group and mode back, is refused in the plan; a directory it cannot write in fails at the write. It needs an account that may write the file. |
| `ensure`: keep and compare ACLs, extended attributes, SELinux labels, `chattr` flags and hard links | not started | A file is replaced by a new one with the owner, group and mode of the old. The rest is neither kept nor compared, and every proof about a file says so. |
| `ensure`: restore parameters the kernel couples to the one set | not started | The undo of the `sysctl` recipe restores the parameter named. Setting `vm.dirty_bytes` makes the kernel zero `vm.dirty_ratio`, which stays so. |
| **`hauntty cancel`**: stop a running command from outside | planned | A caller that gives up leaves the command running and the session busy until its `-t` deadline. The workaround is a second session and `pkill`. |
| **Follow a running command's output** by sequence number | planned | While a command runs, `peek` shows the last lines of its stdout and stderr, and repeated `read` the rest; `attach` streams the terminal, where a command's output appears only when it ends. Following one stream as it grows needs the same offset semantics as `logs --follow`. |
| `poll` of a sequence number that was never issued says so | not started | It answers `status: running`, where `wait` answers `no_such_seq`. |
| Re-attach a fan-out row after a dropped connection | not started | A single `exec` re-attaches by sequence number. An `exec --each` row reports `transport_lost` and how to collect the result. |
| Read further into a single line longer than one `read` response | not started | Such a line (over about 32 MiB) is cut at that size and says how many bytes are missing; offsets are by line ([protocol](docs/protocol.md#reading-a-long-stream)). |
| A handle for guest output beyond the inline limit | not started | A guest row has no sequence number: what `--max-lines` or `--tail` leaves out is counted, not readable later. Guests run `/bin/sh`, not bash. |
| Check the session's working directory before a command; fall back with a warning when it is gone | not started | A deleted directory surfaces as the command's own, misleading, error. |
| `push` above 16 MiB hands over to `scp` and keeps the digest check; warn when the destination is tmpfs | not started | Refused, naming `scp` and `rsync`. |
| Confirm whether `wait --until` can run its condition a second time after a lost answer | to verify | The condition is treated as read-only and retried on a transport failure. Keep side effects out of it. |
| A gate for other agent harnesses; a gate note turned into a refusal | undecided | One adapter is built, `hauntty hook claude`: another harness's event names, answer shapes and settings stanza are not, and nothing is installed anywhere. Each note the gate gives is a note because the command text cannot tell a wrong line from a right one; whether one becomes a refusal is decided per rule from how often that rule is broken where the gate is registered, not by intuition. |

## Sessions and connect

| Item | Status | Today |
|---|---|---|
| Show sessions lost to a host reboot as gone, with the reason | planned | They disappear from `list`. |
| At the session limit (16), name the idle sessions or evict the longest-idle spawned one; remove session directories left by exited daemons | planned | `spawn` is refused. Leases already reap a daemon nobody can reach; a live daemon full of idle sessions is not covered. |
| A session owner in `list` | not started; needs a client identity | An agent on a shared host cannot tell its sessions from a peer's except by the names it chose. |
| `connect --fresh` / `probe`: open a new SSH connection, run `true`, report latency | not started | The lock-out check after a firewall or sshd change is done by hand. |
| `upgrade` without a local forward: read the remote session list as JSON | planned | It parses the remote `list` text. A problem marker in a working directory no longer hides its session, but a newline in one still breaks the split, a directory name containing `  created=` is cut there, and one containing `running=seq N` reads as a running command. |
| `upgrade` of a daemon too old to report a running command requires `--force` | planned | A daemon that does not report `running_seq` (0.2.0 does not) is restarted as if idle. |
| `upgrade` records the inode of each session's directory | planned | The directory is restored by path; a directory replaced since is entered without notice. |
| `connect --via`: derive a jump host from the census | undecided | Jump aliases are written by hand in the SSH configuration. |

## Waiting

| Item | Status | Today |
|---|---|---|
| `wait --port N` | not started | `wait --until 'ss -ltn \| grep -q :N'` does it. |
| `wait --unit` for a transient systemd unit | not started | A `systemd-run` job cannot be followed by pid or sequence number. |
| Wait on a process group, not one pid | not started | A background job that forks is followed by its first pid only. |
| Report completion from a file-system event instead of a 100 ms poll | not started | Completion is seen within 100 ms. |

## Guests

| Item | Status | Today |
|---|---|---|
| **Streaming out of a guest** (`logs --follow`, live statistics) | not started; needs an `AF_VSOCK` device on the domain | The guest agent is request and response only. Adding a vsock device is a provisioning decision for whoever owns the hypervisor, not something hauntty does. |
| Run the guest paths that have not met a real qemu-guest-agent against one | to verify | Listed in [validation.md](docs/validation.md#guests), with how they are tested instead. |
| Run `ensure` (plan, rehearsal, roll-out, undo) and the agent's ssh-key calls against real guests | to verify | Tested against the stand-in agent and the scripted fleet; the end-to-end suite has a case on hosts, and none on guests ([validation.md](docs/validation.md#stated-changes-ensure-undo)). |
| `ensure`: the hypervisor's pressure guard on its window | planned | Its window is `--guest-parallel` or 8, without the pressure guard of guest sweeps. |
| `ensure`: write in a guest without following a path that was swapped after the check | planned | A path that is a symlink is refused, in the plan and again before the write. A symlinked parent directory is followed, and one that a guest user puts in place after the last look is not seen. A symlink put at the path itself then is replaced by the write, and followed by a read ([security model](docs/security-model.md#stated-changes-hauntty-ensure)). |
| `ensure`: hand a captured state back to a guest's undo without its command line | not started | hauntty gives a guest's command no stdin, so the state is in the guest's process list while the undo runs, and is limited to about 120 KiB. A file in the guest that only root can read would carry it; that needs a request field, and a way to refuse a daemon that would drop the field and run the undo with no state. |
| `undo`: detect an edit of a state the change did not record | undecided | Where the apply failed or its end was not seen, or an earlier undo failed, there is no state to compare with: the undo restores, and its plan and result name the machine ([security model](docs/security-model.md#stated-changes-hauntty-ensure)). |
| `undo`: tell whether a guest's late command has ended | not started | A machine that was `unknown` stays in the undo's list, and each undo compares it again; one that differs is taken back only with `--again`. The guest-exec pid is not kept, so whether the command still runs is for the operator to see. |
| `ensure`: change a file in a guest that disables guest-exec | not planned | Its owner and mode, and whether the path is a symlink, cannot be read there, so every change of a file is `cannot apply`. A key for a user goes through the agent's own ssh calls. |
| `guest-ssh-keys`: bound the reply inside the guest | not started; the agent's call has no size argument | The daemon refuses a key list over 256 KiB, after it crossed the agent channel ([security model](docs/security-model.md#stated-changes-hauntty-ensure)). |
| Remove staged binaries (`clean --staged`, or keep the newest N) | planned | One file of about 9 MB per user and client build stays in `/tmp` until `uninstall` or a reboot removes it ([ADR-0005](docs/adr/0005-staged-binaries.md)). |
| Deploy the client's build into guests while the hypervisor daemon is older | undecided | `guest deploy` ships the daemon's binary. The client's build reaches a guest through `inventory --deploy` in a staged run, or by `guest push`. |
| `guest ls --json` and `guest deploy --json` as objects that carry scope, fan-out numbers and warnings | not started | They are arrays; those values go to stderr. |
| A session inside a guest over the agent | not planned | `guest-exec` has no input stream, so there is no terminal. Revisit only with vsock. |
| `guest deploy` to a system path | not planned | A persistent guest-side binary belongs in the image. |
| **An answer that never waits for the slowest guest**: a per-guest and an overall deadline, stragglers named unread with the reason, late results kept on the host for the next question, and a slow guest that stops holding a slot in the window | planned | A fan-out answers when its last machine does, within `-t`. `run --read-only` on several machines gives each 20 s unless `-t` is given; a machine past its deadline is a row of its own, named on a `# not answered within` line with the call that waits longer (a guest's command is left running). `ask` and `changed` bound each guest by the census's own limits. A guest that is slow but still answering holds its slot until that bound. There is no overall deadline, and nothing is kept on the host between calls. A first design of a separate lane for slow guests failed in simulation: it dropped guests that were healthy. |
| **An index of a host's VMs and containers in the daemon's memory**, versioned, carrying the attributes that change on an event (image, OS, kernel, sizes, GPU layout), so answers refer to it and "what changed" is computed on the host | planned; one attribute built | A daemon started with `--resident-inventory` keeps one attribute between calls: each domain's host devices, behind `guest_has_gpu` and `guest_gpu_type` on the `vm` lines, served with their age and only while the domain's live state matches. It is off unless asked, and has run against fixtures only. Nothing else is kept; there is no version, no event and no "what changed" on the host: the client saves each census, and an answer spells every machine name. |
| The hypervisor's own per-domain statistics (state, CPU time, memory and balloon, disk and interface counters) as a census tier that runs nothing in a guest; and their use to detect change against each guest's own baseline, so that only the guests that moved are read again | planned; the change detection designed | The domain list and states are read through libvirt; the statistics are not. The change detection is designed, not built. A first trigger, tried in simulation, was too imprecise: ordinary periodic jobs in the guests set it off. Counters recorded on a real hypervisor are kept to tune it. |
| A second hypervisor: Cloud Hypervisor, with the same census, answers and guest reach | planned | Every guest path assumes libvirt and qemu-guest-agent. The guest transport is behind an interface, which is where a second one fits. |

## Census

| Item | Status | Today |
|---|---|---|
| Facts the census does not carry: the version of the software inside a container, what a reverse proxy's configuration points at, who holds a GPU slice | not started | `hauntty run` with a command of your own, on the machines an answer named. A container's restart count and policy, exit status and addresses are census facts since 0.11.4 (`ctr restarts>0`, `ctr ip=<addr>`), so the container behind a proxy's upstream address is one question once the address is known. |
| A Kubernetes container's exit status, restart policy and address from crictl | not started | `kubectl`'s view carries them; crictl's list gives the restart count alone, and such rows are named not read for the other keys. |
| Keep a command's output as census lines that questions can filter and group, so a follow-up needs no new sweep | undecided | Every question outside the census is a new `run`. |
| A contract version inside the census `--json` | designed | The flat and by-fact headers say `v1`; the JSON has no marker. Adding `"contract": "v1"` is additive ([ADR-0009](docs/adr/0009-census-data-contract.md)). |
| List units that are enabled but not running | not started | Failed units are listed. A service that is merely inactive reads as healthy unless asked for by name (`--unit`). |
| Name the owning `.socket` unit of a socket-activated listener | not started | Reported as `unit=init.scope origin=socket`: socket activation is named, the `.socket` unit is not. |
| Ports and exit state for rootless podman read from its store | not started | Rows read from the store carry no ports and cannot tell exited from never started; both are in a database the reader does not open. |
| Attribute UDP and kernel-owned sockets | not started | A UDP socket a process holds is attributed (in a guest, through `ss` or the fd links alike). A socket the kernel holds (VXLAN, WireGuard, NFS) has no process: reported as `uid 0`, with no process and no `origin=`; `ss` does not change that. |
| Blind-spot text prefers a live session over the guest agent | not started | Without `--nest` it suggests `--via-agent` (root in the guest) even where the caller holds a session to that guest. |
| The script tier reads what it cannot today: a runtime socket with no CLI, a rootless store podman cannot enter, a nested hypervisor's guests | not started | Each is a blind spot naming `--deploy` ([ADR-0007](docs/adr/0007-census-without-a-guest-binary.md)). |
| Fixtures of the script tier's replies from real distributions | to verify | The script is tested under bash in POSIX mode and under dash against synthesized replies; no reply of a real guest is kept as a fixture. Where it has run is in [validation.md](docs/validation.md#guest-census-and-staged-runs). |
| A narrowed question answered by the daemon itself when it is the client's build | not started | Every narrowed question is collected by the client's build staged in your session, which costs a staging check and a second listing of the guests even when the daemon is the same build. |
| Per-container packages for rpm images | not started | `unsupported`, a blind spot. dpkg and apk images are read. |
| Unit census on OpenRC and sysvinit | not started | `unsupported`, a blind spot. |
| `--unit` for a user manager's unit | not started | System units only. |
| `--pkg`: rpm epochs, more package managers, name patterns | not started | Exact names; dpkg, rpm, apk, pacman. |
| File systems and logged-in users from the guest agent's own queries | not started | The agent-only tier reports OS, kernel, host name and addresses. |
| Fold numeric runs in by-fact machine lists; one fact per Kubernetes workload instead of per pod; print a pair of complementary facts once; by-fact over a diff | not started | Lists fold by common prefix. Five or more pods fold into one fact. Two facts that split the machines between them each print their list (`on:` for one, `except:` for the other). |
| `--diff` matches repeated identities by whole line first | planned | Two lines with the same identity that change places are reported as changed. |
| By-fact as the default for `inventory --self` on a hypervisor | not started | `--self` always prints the tree. |
| Stage the client's build inside a guest reached through a session whose daemon is older | not started; needs a session owner | That guest is censused by its own daemon and loses the newer facets (reported as its blind spot). Staging there would execute in a session the caller may not own. |
| A pressure-only request for the fan-out guard; I/O pressure; tunable thresholds | not started | The guard samples the full `health` op once a second (a fork per sample where only `nvidia-smi` is available). Thresholds are constants: cpu 25, memory 5, floor 2. |
| The guest kernel query in shell: non-UTF-8 messages, more than 40 groups | not started | Such messages read as "(binary message)"; the 40 largest groups come back. |

## Hardware from the BMC

`hauntty bmc` reads a server's inventory and firmware from its BMC over
Redfish, GET only. Experimental: validated against one server's BMC.

| Item | Status | Today |
|---|---|---|
| BMC facts in `hauntty ask`: kinds `bmc`, `hw` and `fw` (firmware below a version, empty DIMM slots, a fan with no reading), joined to the host by a NIC's MAC or the SMBIOS UUID | experimental (0.11.6) | Built: `hauntty bmc` saves each read, and `ask` joins the newest saved report of each BMC to the machine its hardware names. The MAC join has run against one server and its BMC; the UUID join, a BMC two hosts share and a host with two BMCs only in tests ([validation.md](docs/validation.md#bmc-inventory)). `fw … version` compares in plain version order, which is wrong for some vendor version strings: check a boundary by hand. |
| One call over many BMCs with an account each | proposed | One `--stdin-file` per call: several addresses share one account. |
| Credentials other than a password: a client certificate where the BMC accepts one, or the workload identity under [Trust and authentication](#trust-and-authentication); and BMC certificates kept current from a CA, renewed before they expire, so a BMC is verified instead of pinned | proposed | A password from `--stdin-file`, sent with every request; a self-signed BMC certificate is pinned by hand. Installing a certificate on a BMC is a write, which `hauntty bmc` never makes: it needs a decision of its own. |
| BMCs that refuse HTTP Basic authentication: a Redfish session, opened for the read and closed after it | planned | Such a BMC is reported `bmc_auth_failed`. A session is a POST that creates it and a DELETE that ends it, the only requests other than GET the verb would send. |
| Boards with IPMI and no Redfish | not started; a later decision | Not read. |
| Validation on other BMC firmware (OpenBMC, iDRAC, iLO) | to verify | Normalised by Redfish type, not by vendor paths; run against one vendor's BMC only ([validation.md](docs/validation.md#bmc-inventory)). |

## Health and GPUs

| Item | Status | Today |
|---|---|---|
| **System sensors** in `inventory --health`: hwmon temperatures against their critical thresholds, fans, CPU frequency caps, thermal-throttle counters, per-container CPU throttling | designed | Left out on purpose ([ADR-0008](docs/adr/0008-health-and-host-first-gpu-census.md)). The shape: a `sensor` line kind in the contract registry, readings volatile and flags stable, kernel files only, the same two tiers. Needs a survey of what real boards expose first. |
| GPU paths that have not run on hardware that has the feature | to verify | Built against fixtures and a fake driver; the list, and what has run on a real card, is in [validation.md](docs/validation.md#health-and-gpus). |
| Processes of a MIG card for a daemon without privileges | not started | `nvml.h`: in MIG mode the card's handle lists processes "only if the caller has appropriate privileges"; per instance, the MIG device handles list them. Today a refused list is absent with `processes_note`; reading it per instance is not built. |
| MIG in the `health` verb's `nvidia-smi` source | not started | That query reads no MIG mode and no instances; the census's `nvidia-smi` query does (`mig.mode.current`, `nvidia-smi -L`). |
| A boot identifier in `health --json` | not started | A mass restart of services cannot be told from a reboot without reading the journal. |

## Logs

| Item | Status | Today |
|---|---|---|
| `logs --follow` and `--since` | not started | A bounded tail (`--tail N`), once. Needs durable offset semantics ([ADR-0001](docs/adr/0001-the-operational-loop.md)). |
| Logs of plain files; `--grep`; several hosts in one call | not started | One container on one host or guest per call ([ADR-0001](docs/adr/0001-the-operational-loop.md)). |
| Resolve a systemd unit to its container | not started | The container is named by name or id prefix. With quadlets the unit name and the container name differ. |
| Logs of journald units | not started | Containers only. |
| Logs of Kubernetes containers | not started | The census lists them; `logs` refuses them (`logs_unsupported`) and names `kubectl logs` and `crictl logs`. |
| Resolve the container with the same census the caller sees | not started | `logs` uses the daemon's census; against an older daemon it does not see what a staged census sees. |

## macOS hosts

A Mac can be a remote host (Apple Silicon). What is missing there:

| Item | Status | Today |
|---|---|---|
| The full listening-socket table | not started | macOS can hide it from hauntty's processes; the census then lists the caller's own listeners and marks `ports` a blind spot. |
| Detect a command waiting for input | not started; only if it can be made deterministic | macOS shows nothing of what a sleeping process is blocked in. A false positive with `--yes` would type into the next reader. |
| Keep the binary and the socket link out of `/tmp` | planned, with the move out of `/tmp` above | macOS removes `/tmp` entries unused for three days. Not observed to bite yet. |
| Service attribution for ports (launchd labels) | not started | Ports carry the process, not a service. |
| A job that lost the race for its own process group | not started | Under heavy load bash 3.2 can leave a command's process in the shell's group and print `child setpgid … Operation not permitted` into its stderr record. It then reads `idle`, and at its deadline it is signalled as a member of the shell's group, one process at a time ([architecture.md](docs/architecture.md#records)). |
| Collectors for what Macs run (Virtualization.framework, Docker Desktop, `podman machine`) | not started | They read `absent`. |

## Proposals

| Item | Status | Note |
|---|---|---|
| Address a container directly (`exec -s host/container`) | undecided | If built, it composes the runtime's `exec` inside the host session. Terminal sessions inside containers are out of scope. |
| Forward one syslog record per completed command | undecided | The record on the host (`corpus.jsonl`) is the source today. |

## Project

| Item | Status | Today |
|---|---|---|
| A current, reproducible measurement | planned | No measurement is published. What has run against real systems is listed in [validation.md](docs/validation.md), without figures. |
| **Continuous integration on this repository** | running | The workflows in the tree run here, and only here (a fork runs none of them): unit and race tests on two platforms, the end-to-end suite, nightly fuzzing, code scanning, dependency review, the sign-off check, Scorecard, and the release build. They passed on the first release's commit, and the release workflow built, signed and attested the 0.11.4 binaries. Dependency review and the sign-off check run only on pull requests. Still open: making them required checks once contributions are accepted ([CONTRIBUTING.md](CONTRIBUTING.md)). |
| One unexplained failure of `go test -race ./internal/cli/` | to verify | Seen once, with no failing test named, while the daemon package's tests ran in parallel. Not reproduced in 18 later runs. |
| Unit tests for the `connect` command, the fleet printers, `attach`, and the command paths of the guest verbs | not started | The bootstrap, the daemon's request routing, leases, transfers, `clean`, `uninstall`, the client against a daemon that breaks the protocol, and the daemon's guest handlers against a stand-in agent are tested in-process. `connect` itself has no seam between the command and `sshx`; the end-to-end suite ([e2e/](e2e/README.md)) exercises `connect`, and of the client's command paths of the guest verbs only `guest deploy --vm-match` is tested, against a scripted daemon. |
| End-to-end coverage of guests, GPUs, units and container runtimes | not started | The hosts the suite generates have none; those paths are tested against fixtures. |

The project does not take proposals or reports through a public tracker
yet ([CONTRIBUTING.md](CONTRIBUTING.md)). To report a vulnerability, use the
private channel in [SECURITY.md](SECURITY.md#reporting-a-vulnerability).
