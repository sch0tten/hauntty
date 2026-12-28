# Installing hauntty

hauntty is installed once, on the machine the operator or the agent runs on.
Nothing is installed on a remote host by hand: `connect` copies to each host
the binary that matches its platform, taken from beside the client, so the
binaries for the hosts' platforms are kept next to it. Remote hosts need SSH
access, bash, and Linux with glibc (amd64 or arm64) or macOS on Apple
Silicon.

## From a release

Releases are built only by the release workflow
([release.yml](../.github/workflows/release.yml)), from a tag: binaries for
Linux on amd64 and arm64 and for macOS on Apple Silicon, an SBOM per binary,
`SHA256SUMS`, a keyless Sigstore signature of that file, and a build
provenance attestation per binary. With `gh` logged in:

```bash
TAG=v0.11.7
mkdir -p ~/.local/bin
gh release download "$TAG" -R sch0tten/hauntty -D ~/.local/bin \
  -p 'hauntty-*64' -p SHA256SUMS
cd ~/.local/bin
shasum -a 256 --check --ignore-missing SHA256SUMS        # the binaries match the checksums (Linux: sha256sum)
for f in hauntty-*64; do gh attestation verify "$f" -R sch0tten/hauntty; done   # and were built by this repository's workflow
chmod +x hauntty-*64
ln -sf "hauntty-$(uname -s | tr A-Z a-z)-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')" hauntty
hauntty version                                          # hauntty v0.11.7 (…), with ~/.local/bin on PATH
```

The release page shows how to check the Sigstore signature of `SHA256SUMS`
with `cosign`.

All three binaries are replaced together on an update. A client beside an
older Linux binary starts daemons of the older version.

## From source

Go 1.27.5 or newer (fetched automatically by an older `go`); no C toolchain.

```bash
git clone https://github.com/sch0tten/hauntty && cd hauntty
make build-all                          # ./hauntty and the three cross binaries
cp hauntty hauntty-* ~/.local/bin/
```

Use a stamped build, not a bare `go install`: `connect` compares version
lines to decide whether a host needs redeploying.

## For an agent

Paste this into the agent's session, with the host filled in:

```text
Install hauntty and answer one read-only question about HOST.

1. Run `hauntty version`. If it is missing or older than v0.11.7, install it
   as docs/install.md of the hauntty repository says ("From a release"):
   download the release binaries and SHA256SUMS into ~/.local/bin, check the
   checksums and the attestations, link the binary for this machine as
   `hauntty`. Do not use sudo. Do not install anything on remote hosts
   yourself.
2. Run `hauntty guide` once and follow its rules for the rest of this session.
3. Run `hauntty ask --keys` to see which facts a question can name.
4. Ask, read-only, in one call:
   hauntty ask HOST --once 'unit state=failed' 'port origin!=unit by origin'
   If HOST is a libvirt hypervisor, ask about its guests instead:
   hauntty ask 'HOST/*' --once 'vm state!=running' 'unit state=failed'
5. Report the answer as printed, including the `[u…]` line of machines that
   were not read. A non-zero exit status with answers printed means some
   machine was not read or a question was refused: say which, as the output
   says.
Do not send any command with `--change`, do not run `ensure --yes`, `undo
--yes`, `upgrade`, `guest deploy` or `uninstall`, and stop and ask if
anything needs a password.
```

To make it standing practice, put this in the agent's context file:

```markdown
## hauntty (remote hosts)
Use `hauntty` for remote hosts instead of `ssh host "cmd"`; on this machine use your normal shell.
Run `hauntty guide` once per session and follow it: name the machines and the question (`hauntty ask`), then act on the machines an answer names (`hauntty run`).
Not a question about machines (one host and a shell that keeps its state, waiting on a job, a deadline): the rules are in `hauntty guide --contract` and each verb's `--help`.
A secret goes through `--stdin-file`, never in the command text.
```

`hauntty guide` prints the brief, about 3.5 KiB, embedded in the binary so
it matches the build that prints it; `hauntty guide --contract` has every
rule. A site can add its own rules in `~/.hauntty/guide.local.md`. An agent
harness can also hold the output rules itself, through the gate
`hauntty hook claude` ([agent guide, with a hook](agent-guide.md#with-a-hook)).
The full guide, with recovery procedures, is [agent-guide.md](agent-guide.md).

## What it leaves on a host

The binary at `/tmp/hauntty`; records under `~/.hauntty`; a socket link
`/tmp/hauntty-<sid>.sock`; copies of a client's build that `ask`,
`inventory`, `kernel` or `bmc` staged, `/tmp/hauntty-staged-<uid>-*`; and, if
a deploy was cut off, a `/tmp/hauntty-stage.*` directory. `hauntty uninstall
<host>` stops the account's daemon and removes all of these that belong to
the account. When the SSH connection has been gone for five minutes and
nothing is running, the daemon ends its sessions and exits by itself; the
files stay until `uninstall`.

On the operator's machine hauntty keeps its state under `~/.hauntty`: saved
censuses and answers, BMC reports, and the records of stated changes
(`~/.hauntty/changes/`), which hold the previous bytes of every file a
change wrote and are not removed by an undo.
