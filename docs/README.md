# Documentation

Find the question; the row names the document that answers it. [Terms](#terms)
defines the words the documents share. The last section lists every document
in the repository.

The guides for agents are compiled into the binary, so `hauntty guide` prints
the guide of the build that is running. The copies in this repository are
those of the commit they are in.

The client and the daemon on a host can be different builds. What a client
does with a daemon older than itself is described once, in
[protocol.md, compatibility](protocol.md#compatibility-with-an-older-daemon).

## Using it

| Question | Document |
|---|---|
| What is hauntty, in two minutes? | [README](../README.md) |
| What does each part do, with its commands and output? How does it compare with plain ssh? | [tour.md](tour.md) |
| How is it installed and verified, by a person or by an agent, and what does it leave on a host? | [install.md](install.md) |
| Where is it safe to run, and where is it not? | [SECURITY.md, trust model](../SECURITY.md#trust-model) |
| What does a command, a flag or an error mean? | `hauntty <verb> --help`; the rule in `hauntty guide --contract`; the procedure in the [agent guide](agent-guide.md) |
| How is a host, or a fleet, upgraded without losing work? | [agent guide](agent-guide.md) |
| How to see what a fleet runs, guests included? | [agent guide](agent-guide.md); the formats are in [census.md](census.md) |
| What does it do on a hypervisor, inside guests? | [security model, the guest-agent transport](security-model.md#the-guest-agent-transport) |
| What does it leave on a host? | [architecture, records](architecture.md#records) |
| What did it measure against plain SSH, and under which conditions? | [results.md](results.md) |
| What changed in a release? | [CHANGELOG](../CHANGELOG.md) |
| What is missing? | [ROADMAP](../ROADMAP.md) |

## Driving it with an agent

| Question | Document |
|---|---|
| What goes into an agent's context? | `hauntty guide` (the brief contract, about 3.5 KiB). Source: `internal/cli/guide_brief.md` |
| What are all the rules, with their reasons? | `hauntty guide --contract`. Source: `internal/cli/guide_contract.md` |
| Which kinds and keys can a question name? | `hauntty ask --keys` (also `hauntty guide --keys`): about 1 KiB, generated from the registry, no target. Every key with its meaning: [census data contract, §8.1](census-contract.md#81-a-query) |
| How is a given task done, and what to do when it fails? | [agent guide](agent-guide.md) (`hauntty guide --full`) |
| What does a verb print with `--json`? | [json-output.md](json-output.md); JSON Schema of [`exec --json`](schema/exec-v1.schema.json) |
| What may a parser rely on in the census output? | [census data contract](census-contract.md) (`hauntty inventory --contract`); JSON Schemas for [the census](schema/census-v1.schema.json), [the by-fact view](schema/by-fact-v1.schema.json), [the answers](schema/ask-v1.schema.json), [the class table](schema/by-class-v1.schema.json) and [the agreements verdict](schema/agreements-v1.schema.json); the reference is [census.md](census.md) |
| How are secrets kept out of the record? | [agent guide](agent-guide.md); limits in [security model, output masking](security-model.md#output-masking) |

## Reviewing its security

| Question | Document |
|---|---|
| How is a vulnerability reported? | [SECURITY.md, reporting](../SECURITY.md#reporting-a-vulnerability) |
| What is the trust model, in one screen? | [SECURITY.md, trust model](../SECURITY.md#trust-model) |
| Who can drive a daemon, and what does a client trust from one? | [security model](security-model.md#who-may-drive-a-daemon) |
| What does each privileged operation read, write and execute? | [security model, what each privileged reach does](security-model.md#what-each-privileged-reach-does) |
| What has gone wrong before? | [SECURITY.md, advisories](../SECURITY.md#advisories); details in the [security model](security-model.md#advisory-details) |
| What is known to be open? | [SECURITY.md, known gaps](../SECURITY.md#known-gaps); [ROADMAP](../ROADMAP.md) |
| What has run against real hosts, guests and GPUs, and what has not? | [validation.md](validation.md) |
| What can a peer on the socket send, and how is it framed? | [protocol.md](protocol.md) |
| Why does the guest transport look the way it does, and what are its limits? | [ADR-0003](adr/0003-guest-agent-transport.md) |
| Why may a client place and run a binary on a host? | [ADR-0005](adr/0005-staged-binaries.md) |
| Why is a guest filter enforced in the client? What runs in a guest by default? | [ADR-0006](adr/0006-scoped-guest-census.md), [ADR-0007](adr/0007-census-without-a-guest-binary.md) |
| Why does the tool answer questions instead of printing a census to be parsed? | [ADR-0010](adr/0010-answers-not-raw-material.md) |
| When does a session end without its client? | [ADR-0004](adr/0004-client-leases.md) |
| What is tested end to end, and what is not? | [e2e/README](../e2e/README.md), [known failures](../e2e/KNOWN_FAILURES.md) |
| What is linked into the binary, under which licences? | [THIRD_PARTY_LICENSES](../THIRD_PARTY_LICENSES), [LICENSE](../LICENSE), [NOTICE](../NOTICE) |

## Changing it

| Question | Document |
|---|---|
| How is a change built, tested and submitted? How is the project developed? | [CONTRIBUTING](../CONTRIBUTING.md) |
| Where is everything, and which rules must not be broken? | [AGENTS.md](../AGENTS.md) (written for coding agents; also the shortest orientation for a person) |
| How do the parts fit? | [architecture](architecture.md) |
| Which file holds what, and which test pins which rule? | [components](components.md) |
| Why was it designed this way? | [decision records](adr/README.md) |
| What is the wire format a change must stay compatible with? | [protocol.md](protocol.md) |
| How is the census output changed without breaking a consumer? | [ADR-0009](adr/0009-census-data-contract.md); [AGENTS.md, how changes are made](../AGENTS.md#how-changes-are-made) |
| How is the end-to-end suite run? | [e2e/README](../e2e/README.md) |
| Which documents must change with the code? | [AGENTS.md, documents that move together](../AGENTS.md#documents-that-move-together) |
| What is wanted? | [ROADMAP](../ROADMAP.md) |
| What conduct is expected? | [Code of Conduct](../CODE_OF_CONDUCT.md) |

## Terms

| Term | Meaning |
|---|---|
| client | The `hauntty` process on the operator's machine. It runs `ssh`, and talks to a daemon through a forwarded unix socket. |
| daemon | The same binary running on a remote host as the account that connected. It owns that account's sessions on the host. |
| host | A machine reached over ssh. |
| hypervisor | A host that runs libvirt guests. |
| guest | A libvirt domain, seen from its hypervisor. Flags and JSON keys say `--vm` and `vms[]`; "domain" is libvirt's word for the same thing. |
| fleet | The set of hosts an operator names in one command. |
| session | A bash on a PTY, kept by a daemon. It has an 8-hex-digit ID (SID) and a name, and keeps its directory, environment and shell state between commands. |
| primary session | The first session of a daemon. Its SID names the daemon's socket, and ending it ends the daemon. |
| lease | The connection the ssh forwarder holds on a daemon. A daemon with no lease and no request for the orphan grace ([protocol.md, Leases](protocol.md#leases)) ends its sessions and exits, unless a command is still running. |
| record | The directory `~/.hauntty/<sid>/cmd.N/` on the remote host: the command text, its stdout and stderr, its working directory and its exit code. |
| corpus | `~/.hauntty/corpus.jsonl` on the remote host: one JSON line per command that ended, however it ended, across all sessions of that account on the host. |
| binding | What the client recorded about a session it created or adopted: the forwarded socket, the SSH target typed for it, and the session's name or ID. A name or a host is a ref only where it is bound (`~/.hauntty/targets.json` on the client). |
| reach | A bounded request into a guest through its qemu-guest-agent (`hauntty guest …`, a census with `--guests`). It runs as root in the guest and is never a session. |
| census | The data `hauntty inventory` returns: what a machine runs (containers, guests, listening ports, systemd units) and what could not be read. `inventory` is the command; the census is its result. |
| blind spot | Something a census could not read, with the reason. A census with blind spots says `complete=false`. |
| sweep | One operation run across the guests of a hypervisor. |
| tier | One of the ways a census can read a guest, tried in order: a hauntty binary in the guest, a read-only shell script, or the agent's own queries. |
| facet | An optional part of a census that is asked for by flag: `--kernel`, `--pkg`, `--unit`, `--health`. |
| staged binary | A copy of the client's build that the client places on a host and runs as a command in a session, when the daemon there is older than the client. |
| flat format, by-fact view | Two line formats of a census: one line per entity, and one line per distinct fact with the machines that state it. |

## Every document

| Path | What it is |
|---|---|
| [README.md](../README.md) | Overview in short: what it does, what is new in the release, the trust boundary, limits, install |
| [docs/tour.md](tour.md) | Each part with its commands and output: fleet questions, stated changes, guests, GPUs, the BMC, the census, sessions; comparison, scale, how it is tested |
| [docs/install.md](install.md) | Installing and verifying a release, building from source, the prompt for an agent, what is left on a host |
| [SECURITY.md](../SECURITY.md) | Reporting, supported versions, the trust model in short, known gaps, advisories |
| [ROADMAP.md](../ROADMAP.md) | What is not built, by theme, with status |
| [CHANGELOG.md](../CHANGELOG.md) | What changed, by release |
| [CONTRIBUTING.md](../CONTRIBUTING.md) | How the project is developed, build, test, what a change needs, sign-off |
| [AGENTS.md](../AGENTS.md) | Engineering guide for coding agents and contributors |
| [CODE_OF_CONDUCT.md](../CODE_OF_CONDUCT.md) | Conduct |
| [LICENSE](../LICENSE), [NOTICE](../NOTICE), [THIRD_PARTY_LICENSES](../THIRD_PARTY_LICENSES) | Apache-2.0, the notice, and the licences of linked modules |
| [docs/security-model.md](security-model.md) | What is checked where, each privileged operation, masking, records, advisory details |
| [docs/validation.md](validation.md) | What has run against real systems, and what has not |
| [docs/results.md](results.md) | The comparative figures: the 400-VM audit against plain SSH, its conditions and limits, every run, earlier studies |
| [docs/agent-guide.md](agent-guide.md) | Procedures and worked examples for agents that drive hauntty (`hauntty guide --full`) |
| [docs/protocol.md](protocol.md) | The wire protocol between client and daemon |
| [docs/json-output.md](json-output.md) | What each verb prints with `--json` |
| [docs/census.md](census.md) | The census: result schema, guest scope, line formats, saved censuses |
| [docs/census-contract.md](census-contract.md) | The census data contract, generated from the code (`hauntty inventory --contract`) |
| [docs/schema/](schema/census-v1.schema.json) | JSON Schemas of the `--json` outputs (`hauntty inventory --schema …`), generated and tested: [census](schema/census-v1.schema.json), [by-fact](schema/by-fact-v1.schema.json), [answers](schema/ask-v1.schema.json), [class table](schema/by-class-v1.schema.json), [agreements](schema/agreements-v1.schema.json), [exec](schema/exec-v1.schema.json), [ensure](schema/ensure-v1.schema.json) |
| [docs/architecture.md](architecture.md) | How the parts fit |
| [docs/components.md](components.md) | Which file holds what, for people changing the code |
| [docs/adr/](adr/README.md) | Decision records: [0001](adr/0001-the-operational-loop.md) operational loop, [0002](adr/0002-footprint-inventory.md) host census, [0003](adr/0003-guest-agent-transport.md) guest-agent transport, [0004](adr/0004-client-leases.md) leases, [0005](adr/0005-staged-binaries.md) staged binaries, [0006](adr/0006-scoped-guest-census.md) scoped guest census, [0007](adr/0007-census-without-a-guest-binary.md) census without a guest binary, [0008](adr/0008-health-and-host-first-gpu-census.md) health and GPUs, [0009](adr/0009-census-data-contract.md) census data contract, [0010](adr/0010-answers-not-raw-material.md) answers instead of raw material |
| [e2e/README.md](../e2e/README.md), [e2e/KNOWN_FAILURES.md](../e2e/KNOWN_FAILURES.md) | The end-to-end suite: what it proves, how to run it, cases known to fail |
| `internal/cli/guide_brief.md`, `internal/cli/guide_contract.md` | Sources of `hauntty guide` and `hauntty guide --contract` |
