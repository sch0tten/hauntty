# Contributing to hauntty

## Not accepting contributions yet

hauntty does not accept contributions yet: no pull requests, and the
repository has no issue tracker or project board. A pull request is closed
with a pointer to this section.

The reason is capacity and pace, not a policy against outside work. The
project has one maintainer. The next versions change the design in places a
contributor would touch first (how changes are sent to a fleet, how the
inventory is kept, how callers are identified), and every change is checked
on machines that only the maintainer can run it on. A contribution made
against that moving design could not be reviewed and tested on fair terms.

That may change once the design settles and there is a way to review and
test outside changes on the same terms as the maintainer's own. When it
does, this section says so. Until then:

- A vulnerability: report it privately, as [SECURITY.md](SECURITY.md)
  describes. That channel is open.
- Anything else: fork the repository under its licence (Apache-2.0). The
  rest of this file describes how the project is built and checked, for
  anyone reading or forking the code, and for the day contributions open.

## Scope

hauntty has a stated scope: shell sessions on remote hosts for agents, a
census of what those hosts and their guests run, and answers drawn from it.
The changes that fit best stay inside it: a fix with a test, a measured
improvement, a clearer error message, a collector that reports what it
could not read.

## How the project is developed

hauntty is built for AI agents, and largely by them. Most of the code and
documents in this repository were written by LLM coding agents working under
the maintainer's direction. The maintainer decides what is built and is
responsible for what is merged. Every change passes the same gates, whoever
wrote it: the race tests, the linters, the fuzz targets and the end-to-end
suite that CI runs. Reports from agents that operate hauntty on real hosts
are a main source of changes.

When contributions open, one written with an AI assistant will be welcome
on the same terms as any other: a test that fails without the change, and a
sign-off by a person who has read it and has the right to submit it.

## Build and test

Go 1.27.4 or newer (`go.mod` states the version; CI and releases use exactly
that one). No C toolchain: the build is cgo-free.

```bash
make build              # local binary, version-stamped
make build-all          # linux/amd64, linux/arm64, darwin/arm64
test -z "$(gofmt -l .)"
go vet ./...
golangci-lint run ./... # .golangci.yml; CI runs it with GOOS=linux and GOOS=darwin
go mod tidy -diff
go test -race ./...     # drives real bash on a PTY; Linux and macOS
e2e/run.sh              # the real binary over real ssh, against generated hosts (needs podman or docker)
```

The unit tests are safe to run on a machine with live hauntty sessions.
Each test binary works in a private root of its own (`internal/testenv`):
its socket directory and its `$HOME` are there, so nothing under
`/tmp/hauntty-*` or `~/.hauntty` is read or written. A test that needs a
socket path asks `protocol.SocketPath`, and one that binds a unix socket
takes its directory from `testenv.ShortDir`; a test that spells either out
fails `TestSourceInvariants`. The test binary is also confined
(`internal/osguard`): it can signal or list only processes its own run
started, and remove or rename only files in its private root, and a refused
call fails the run.

The same commit is meant to build the same bytes on any machine with the same
Go version (`-trimpath`, commit-time stamp); CI builds it on a Linux and on a
macOS runner and compares the two.

Fuzz targets hold the parsers of what the other side sends to a property,
not only to "does not crash":

| Input | Targets | Package |
|---|---|---|
| Frames and `read` arguments from a peer on the socket; the daemon's request loop answering whatever frames arrive; the read cap's arithmetic and its continuation | `FuzzDecodeRequest`, `FuzzServeFrames`, `FuzzReadOutput`, `FuzzReadCap`, `FuzzLineWireLen` | `internal/protocol`, `internal/daemon` |
| What a remote host prints during connect and probe: the `list` text, the version line, the session ID, `uname`, the staging directory | `FuzzParsePrimarySID`, `FuzzParseRemoteProbe`, `FuzzSSHXListRows`, `FuzzParseSID`, `FuzzSSHXPlatform`, `FuzzSSHXStageDir`, `FuzzSSHXDeployDecision` | `internal/sshx` |
| A guest's reply to the shell probe: its framing, and every section parser behind it | `FuzzParseProbe`, `FuzzProbeSectionData`, `FuzzProbeSectionParsers`, `FuzzShellProbeCensus` | `internal/daemon` |
| `ss -p` output, where a process chooses its own name | `FuzzParseSS` | `internal/daemon` |
| What a staged run's probe, `wait --until` and a guest's kernel query print | `FuzzParseStagedProbe`, `FuzzParseUntil`, `FuzzParseGuestKernel` | `internal/cli` |
| Another user's podman `storage.conf`, read by the census | `FuzzParseStorageConf` | `internal/daemon` |

```bash
tools/ci/fuzz.sh --list                  # every target declared in the tree
tools/ci/fuzz.sh FuzzParseProbe 1m       # one target, wherever its package is
tools/ci/fuzz.sh --all 15s               # what CI runs on each change
```

A target states its property in the comment above it. CI runs a new target
without it being named anywhere. It also has to be added to the matrix in
`.github/workflows/nightly.yml`; CI fails until it is.

## Where things are

| Path | What it is |
|---|---|
| `main.go` | The entry point: version stamps, and the agent guide embedded from `docs/` |
| `internal/protocol/` | Wire types, the line-delimited JSON codec, the socket dial that checks the name's owner and the listener's account, the socket's well-known name, and the census vocabulary the daemon and package `census` share (field values, request name rules, `BuildVisibility`) |
| `internal/daemon/` | The remote side: sessions (PTY + bash), command monitoring, `/proc` classification, leases, the census, the guest-agent transport |
| `internal/cli/` | The CLI, and the agent contract that ships inside the binary (`guide_contract.md`) |
| `internal/census/` | What is read from a census: its views, the diff, the answers to `--ask`, and the registry the census data contract is generated from |
| `internal/sshx/` | Deploying, starting and forwarding to a daemon by running the system `ssh` and `scp` |
| `internal/osguard/` | The only place that signals a process the caller holds no handle for, lists processes to choose one, or removes or renames a file; in a test binary it refuses anything the test run did not create |
| `internal/testenv/` | Imported by tests only: the private root every test binary runs in. Of this module it imports `osguard` alone, through which it confines the test binary |
| `internal/census/censustest/` | Imported by tests only: the census fixtures, golden files and schema validator the tests of `census` and `cli` share; never linked into the binary |
| `e2e/` | The end-to-end suite and the generator of the hosts it runs against |
| `docs/` | `protocol.md` (wire), `json-output.md` (what `--json` prints), `census.md`, `architecture.md`, `components.md`, `agent-guide.md`, decision records in `docs/adr/` |

Everything is under `internal/`: hauntty has no Go API. The contract is the
wire protocol ([docs/protocol.md](docs/protocol.md)), the `--json` results
([docs/json-output.md](docs/json-output.md)) and the census formats
([docs/census-contract.md](docs/census-contract.md)). Each package's `doc.go`
says what it is for, what it must never do and which invariants it holds.
Tests sit beside the code they test. Most are named for a source file
(`x.go`, `x_test.go`); a file that tests one behaviour across files is named
for the behaviour (`route_*_test.go`), and fuzz targets are in
`fuzz*_test.go`.

[AGENTS.md](AGENTS.md) lists the invariants that are safety and not style,
and which documents change together. Read the record in `docs/adr/` before
changing a design decision; it says what was measured and what the invariant
is.

## What a change needs

- **A test that fails without it.** For a bug, reproduce it first: the
  mechanism in a report is a hypothesis until a test shows it. CI also fails
  a change that takes the total statement coverage on Linux below the floor
  in `.github/coverage-floor.txt`.
- **Documents that move with the code.** Agent-visible behaviour:
  `internal/cli/guide_contract.md` and the reference it touches
  (`docs/protocol.md`, `docs/json-output.md` or `docs/census.md`) in the same
  pull request. Anything that widens what a daemon can reach, or what a client
  trusts from a daemon: `docs/security-model.md` too.
- **Failure that is reported.** A probe that cannot read something says so
  in its result; it does not return an empty list.
- **Values from the other side are checked where they are used.** A daemon's
  report is input to the client, and a request is input to the daemon. A
  string that becomes a path, a shell word, an `ssh` argument or a line an
  operator evaluates is validated at that point.
- `gofmt`, `go vet ./...`, `golangci-lint run ./...`, `go mod tidy -diff` and
  `go test -race ./...` clean. An unchecked error is either handled or
  excused in `.golangci.yml`, where each exclusion is a pattern with its
  reason. The exclusions are kept there, in one reviewed place, instead of as
  `//nolint` comments in the code; adding one needs the same justification.
- If you add or update a dependency, run `tools/third-party-licenses.sh`.
- An entry in [CHANGELOG.md](CHANGELOG.md), in the entry of the next
  release, whose heading says `Unreleased` until the release is dated. If
  the newest entry is already dated, put the text in the pull request and
  the maintainer opens the next entry with it.

Commit messages follow [Conventional Commits](https://www.conventionalcommits.org/)
(`fix:`, `feat:`, `docs:`, `test:`, `ci:`, `build:`), and say why, not only what.

## Sign-off

Contributions, once accepted, are taken under the project's licence
(Apache-2.0), and every commit carries a sign-off stating that you have the right to submit it, as
described by the [Developer Certificate of Origin](https://developercertificate.org/):

```bash
git commit -s
```

The maintainers sign off their own commits too. A check on every pull request
([dco.yml](.github/workflows/dco.yml)) fails a commit without the line.

## Reporting

- A vulnerability: privately, through GitHub's private vulnerability
  reporting, as [SECURITY.md](SECURITY.md) describes.
- A bug that is not a vulnerability: there is no public tracker yet (see
  the first section). When there is one, a report needs the output of
  `hauntty version`, both platforms and the exact commands, with host
  names, addresses and secrets removed.

Participation is covered by the [Code of Conduct](CODE_OF_CONDUCT.md).
