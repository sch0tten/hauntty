# ADR-0009: The census output as a data contract; by-fact as the default view

| | |
|---|---|
| Status | Implemented |
| Decided | 2026-12-01 |
| Amended | None. |
| Verified | The contract is enforced by tests that run on every build (§3) and needs no live host. The default view on a real fleet: [validation.md](../validation.md#guest-census-and-staged-runs). |

Changes [ADR-0007](0007-census-without-a-guest-binary.md) §2: `--by-fact` was an option beside
`--flat`; it is now the default view from three machines, its text is compacted, and its header
gained `complete=`. Changes [ADR-0002](0002-footprint-inventory.md): the description of the flat
format is generated from code ([census-contract.md](../census-contract.md)); prose elsewhere
explains the format, the generated document defines it.

## Context

Two decisions were taken together: the deduplicated (by-fact) view becomes the default, and the
census output becomes a data contract.

They came from an LLM agent driving a development build against the fleet of ADR-0006
([validation.md](../validation.md#guest-census-and-staged-runs)). The one-call census held every answer early in the run. The agent then spent
most of its turns running `grep` and `awk` over the flat file, one question at a time,
re-reading a large context on each turn. It never used `--by-fact`: the embedded guide's first
recipe ended in `--flat` and mentioned `--by-fact` as an aside. In earlier runs agents had spent
turns learning the shape of the output before using it.

## Decision

### 1. The default view

`chooseView` (`internal/cli/inventory.go`): an explicit view flag always wins. The flags are
`--diff`, `--flat`, `--by-fact`, `--summary`, `--json` and `--tree`. `--json` alone is the census
object; beside `--by-fact`, `--summary` or `--diff` it is that view's JSON. With no view flag, a
census of one or two machines prints the tree, and a census of three or more prints the by-fact
view. Machines are counted as the flat view counts them: every `machine` line, hosts and guests,
read or not. `--from FILE` follows the same rule. `inventory --self` does not: it is what a
guest runs, and what a person runs by hand on one machine.

`--tree` is new. The tree had no flag of its own while it was the only default.

The by-fact header names the saved flat file (`saved=`), which is where a reader drills down:
`grep '^node02/app01 ' <file>`.

An earlier draft set the threshold at 10 machines. Three is where there is something to
deduplicate: with two machines, "on: a" and "except: b" say nothing a tree does not.

### 2. A fleet in one tool result

The agent harness the view was built against cuts one tool result at about 30,000 characters. The
by-fact view of that fleet exceeded it. The target is 20 KB at most. Three
measures in `WriteFactView` (`internal/census/fact.go`) reach it. None drops a machine's name,
and none applies to `--json`: a script has no such limit and must not have to expand anything.

1. **Machine lists fold numbered siblings by prefix.** In `CompressMachines`, a path's stem is
   the path without its trailing digits (with none: up to its last `/`). Paths that share a stem
   become one token `stem{rest,rest,…}`, for example
   `node03/qa-{008,024,039} node02/qa-{014,028}`. The fold is exact and reversible
   (`ExpandMachines`), and the expansion rule is one sentence: a bare token ending in `}` is its
   prefix (the text before its first `{`) followed by each comma-separated member in turn. A
   path that holds a brace, a comma, or anything a bare token cannot carry is written in double
   quotes and never folded. Numbers are members, never ranges (`{1,10,2}`): a range would be a
   second rule, and it waits for evidence that it is needed. `--full-names` writes every path
   out.
2. **A level too small to deduplicate is summarised.** Hosts are counted with hosts and guests
   with guests. On two hypervisors over many guests the hosts' level used to print every fact of
   both hosts with `1/2 … on: node02`. A level of fewer than 3 machines prints, per machine, its
   `blind` lines, its `health` and `gpu` lines that carry a flag (as flat lines), and
   `<path> totals vms=… running_ctr=… ports=… units=… failed_units=… blind=…   rest: grep '^<path> ' <saved file>`.
   This applies only beside a level that is deduplicated. When no level has three machines,
   every level is listed fact by fact; otherwise `--by-fact` on one machine would print three
   lines of counts that answer nothing.
3. **Common facts are capped.** A uniform fleet shares a hundred facts (every unit of the base
   image). Of the facts that every read machine of a level states, the first 20 are printed,
   then `# … +N more common facts (--by-fact --all)`. Within one count, facts are ordered by
   kind in the contract's order (what a machine is: OS, kernel, init, tier; before what runs on
   it), so the cap keeps the lines that describe the fleet and cuts the long tail of units.

`--all` turns measures 2 and 3 off. The by-fact header also carries `complete=` and the flat
header's scope and fan-out fields: the default view must be able to say that it is incomplete
and that it was filtered.

### 3. The contract

**Scope.** Three outputs: flat (`# hauntty census flat v1`), by-fact
(`# hauntty census by-fact v1`) and `--json` (the census and the by-fact view). The tree and
`--summary` are for people and are outside it.

**One source of truth in code.** `kinds` (`internal/census/contract.go`) is a registry of
line kinds: `machine health gpu gpu-mig vm ctr svc port unit pkg kerr blind`, and the comment
lines `hauntty` (the header of both formats) and `totals` (the flat view's closing `# totals …`
and the per-machine `<path> totals …` line of a small by-fact level). Each kind has:

- its positional tokens (name, form, optional or not, class);
- its fields, in the order they are written: type (`string`, `int`, `bool`, `enum`, `list`,
  `flags`, `form`), unit, the values of an enum and whether the enum is open (values may be
  added within the major version) or closed, and a class:

  | Class | Meaning | `--diff` | `--by-fact` |
  |---|---|---|---|
  | identity | names the entity | part of the key | kept |
  | stable | a fact of the fleet | a different value is a change | kept, unless the field's by-fact rule says otherwise |
  | volatile | a reading that moves while the fleet does not | never compared | dropped |

- how `--by-fact` treats a stable field that says something about one machine and not about the
  fleet (`dropped`: its host name, a free-text note; `bind`: listening addresses reduce to
  `any|lo|addr`; `published`; `each`; `positive`; `any-vm`), and whether a field may be folded
  to `*(n)`.

**The machine's own addresses are stable, not volatile.** Addresses are written (`vm ips=`,
`port addrs=`, a container's published ports), and `--diff` must keep reporting them: a listener
that moves from `127.0.0.1` to `0.0.0.0` is the change an operator most wants to see. A by-fact
rule (`dropped`, `bind`, `published`) keeps them out of the facts. Volatile means exactly "never
compared and never a fact": the numbers of the `health` and `gpu` lines, and the header's
timestamp, saved path and fan-out readings.

Everything that used to carry its own copy of this knowledge reads the registry:

| Piece | What it takes from the registry |
|---|---|
| flat writer (`FlatEntry.String`, `headerLine`) | the order of fields |
| parser (`parseFlatLine`) | positional counts, optional tokens, free-text kinds; a kind it does not have is skipped |
| `--diff` (`identity`, `changedFieldsOpts`) | which tokens and fields are the key; which fields are readings |
| by-fact (`factsOf`, `wildcardFacts`) | what is kept, dropped, reduced; one fact per line or per field; what is never folded |
| validators (`validateEntry`, `ValidateCommentLine`) | everything |
| the document (`ContractDoc`) | everything |

Moving the writers onto the registry changed no byte of any flat line: every flat golden file
and assertion that existed before passed untouched. That is the evidence that the registry
describes what the writers already did.

**The document.** [docs/census-contract.md](../census-contract.md) is the output of
`ContractDoc()`, checked in; a test fails when it is stale (`TestContractDocIsCurrent`). `hauntty inventory --contract` prints
the same text, generated by the running build from the registry compiled into it, so there is no
second copy that could describe a different version. It holds the grammar of both formats
(quoting, the path form, the by-fact line, the folding rule, headers), the kinds, the
guarantees, the exit status and the compatibility rule.

**Guarantees** (section 5 of that document). Every machine in scope appears, read or blind.
`complete=false` and `blind` lines are the only way a gap is expressed. A kind that was not
asked for is absent, and `reach=` says what was asked, so absent is never ambiguous with none.
Names are never elided. Ordering is deterministic. Volatile fields are the only difference
between two censuses of an unchanged fleet. A census observes; it does not change what it reads.

**Compatibility.** Within a major version, changes are additive only: a new kind, a new field
after the existing ones, a new value of an open enum, a new header field, a new JSON property.
A consumer must ignore what it does not know, and hauntty's own consumer does: `ParseFlat` skips
a line of an unknown kind (it used to refuse the file) and keeps an unknown field. Renaming,
removing, reordering positional tokens, closing an open enum or changing a meaning is `v2` in
the header and a changelog entry.

**JSON Schema.** `docs/schema/census-v1.schema.json` and `docs/schema/by-fact-v1.schema.json`
are generated by reflection over the types that are marshalled (`internal/census/schema.go`), so a
schema cannot describe a property the output lacks. `required` is every property without
`omitempty`; objects allow additional properties, as the compatibility rule demands.
`hauntty inventory --schema [census|by-fact]` prints them.

**Enforcement** (`internal/census/contract_test.go`):

- **Golden files** (`internal/census/testdata/contract/`, `TestGoldenContractOutputs`). A fixture
  fleet is rendered to flat, by-fact (default, and `--all --full-names`) and both JSON outputs,
  and compared byte for byte. The fixture has two hypervisors and a target that could not be
  reached; guests in each tier, one that does not answer, one whose agent refuses exec, a
  stopped domain; containers of every scope with their OS and packages; a GPU in each placement;
  every facet. The test also fails if a kind, or a field of the registry, appears on no line of
  the fixture: the golden file must exercise the whole contract.
- **A validator** over every line this build emits, from six fixtures
  (`TestEveryEmittedLineMatchesTheRegistry`): known kind, positional count, fields known and in
  order, values of their declared type, and, strictly, enum values the registry lists even where
  the enum is open (an open enum admits a newer writer's value; this build's own writers must
  list theirs). The by-fact text is checked against its grammar. Every `--json` output is
  validated against its schema by a small validator of the subset the schemas use, which treats
  a property the schema does not describe as drift.
- **A compatibility test** (`TestCensusesWithoutMachineFactsStillLoad`). Censuses saved by an earlier build,
  written by that build's own code from its own synthetic fixture and checked in beside the
  golden files,
  must still load, validate against today's registry and schema, round-trip, and diff clean
  against themselves rendered by this build.
- **A staleness test** for the document and both schemas (`TestContractDocIsCurrent`,
  `TestSchemasAreCurrent`; `-update` rewrites them).

## Consequences

- A script that parsed the default text output of a fleet census now gets the by-fact view.
  `--flat` and `--tree` are the stable choices; the changelog says so.
- Adding a field is: the registry, the writer, `-update`, and a review of three diffs.
  Forgetting the registry fails the validator; forgetting `-update` fails the staleness tests.
- The `key` text in `--diff --json` changed for two kinds: a pod container is keyed by
  `ns=… pod=…` and a container's package by `ctr=… scope=… owner=…`, as the registry classes
  them (they were `ns/pod` and a fixed string). What matches what did not change.

## Measurements

The guarantees are tests over a synthetic census of 250 guests with every facet: two
hypervisors; some forty units, a dozen listeners and three containers per guest; packages,
health, kernel errors; anomalies whose lists run to a hundred machines (`bigFleet` in
`internal/census/fact_test.go`). `TestFleetCensusFitsOneToolResult` fails when the default view
is above 20,000 bytes. It also checks that every fact which is not on every machine is still in
the default view, with a list that expands to exactly the machines `--json` names.

A real fleet has shapes the fixture may lack: more facts unique to one guest than `*(n)` folds,
and a pair of complementary facts prints the same list twice (`on:` for one value, `except:` for
the other). To check another fleet:

    hauntty inventory --each A,B --guests --kernel --pkg openssl \
        --unit metrics-agent.service --health | wc -c

## Open

Each is an entry in [ROADMAP.md](../../ROADMAP.md), under Census.

- The census `--json` has no version marker of its own; the flat and by-fact headers say `v1`.
- Machine lists do not fold numeric runs (`qa-{001..048}`).
- `inventory --self` always prints the tree, also on a hypervisor with many guests.
