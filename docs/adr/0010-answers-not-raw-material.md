# ADR-0010: Answers instead of raw material (queries over the census, grouped views, a fan-out to the machines named, the front door)

| | |
|---|---|
| Status | Implemented. Enforced by tests that run on every build. |
| Decided | 2026-12-02 |
| Amended | Before release, after a second review and a live test: §10 and §14 are rewritten to the code. The front door resolves its targets to one explicit list of machines through the sessions that reach them before anything runs, and prints only what that list says; a handle is a record of what its output printed, bound to its caller; only a full census is saved; set labels, `{{ask: …}}` / `{{c1}}` / `{{d1}}` targets, `changed`'s by-you labelling, `[d1]` and `baseline --reset` are removed, and recorded as future work. |
| Amended again | v0.11.4: §16, the agent profile's answer text becomes `ask v2`; `ask v1` stays the text of the other profiles and of `--all`, and the JSON does not change. §7: the brief's budget is raised to 3,584 bytes for the rule set (each rule one line, in capitals, with its remedy), and the contract states each rule once in the same words with its reason. |
| Amends | ADR-0009 — the registry gains a field class (`derived`) and a field mark (`Drift`); the by-fact view folds the ports a container publishes and becomes `by-fact v2`; the contract document gains §8–§15. ADR-0008 — a `health` / `gpu` flag change is no longer a diff line by default. ADR-0006 — `--vm-match` also takes names folded as an answer prints them, and refuses an empty list. ADR-0005 — a staged run also carries a question narrowed to the parts it is about (§14), on a daemon of this client's own build. |
| Verified | [validation.md](../validation.md#census-answers): what ran against a live fleet, and what has not. |

- **No daemon or wire-protocol change.** Everything is computed in the client from the census it assembles
  and from the guest list every sweep already makes, so it works through older daemons and staged
  binaries. A census saved by an older release gains the derived facts when this build renders it. The one
  daemon-package addition, `CensusOpts.Areas`, is set only in-process (`inventory --self`); no request
  field carries it.
- **Source:** transcripts of agent runs on test fleets of several hundred guests: after the
  one-call census an agent made several more model calls, most of them local — grep, awk and Python over
  the saved file. The operations those calls perform are few and general: filter, join, count and
  threshold, absence, compare, group, and acting on exactly the machines a fact names. This release moves
  them into the tool, and then removes the route-finding the agent still did by hand: which sessions,
  which collection, which transport, and writing machine lists into a report.

## 1. Derived facts are flat lines, in the registry

Two facts an agent computed by hand are written by the flat writer (`internal/census/derive.go`), from one
machine's own lines:

- `port … ctr=<name> [owner=<user>]` when a RUNNING container of that machine publishes the port;
- `<path> count ctr= ctr.system= ctr.user= ctr.k8s= port.tcp= unit.failed= [kerr=] vm=` for every machine
  that was read.

They are in the registry with a new class, **`derived`**: a fact like any stable field in the by-fact view,
and **never compared by `--diff`** — the container that went away is the diff line, not the count that
followed it. That rule is also what makes the change additive in practice: a `.flat` file written by
an older build, which has neither, diffs clean against this build's rendering.

**A machine that was not read has no `count` line, and a part of the census that was not read on a machine
has no `count` field** (§15). A missing line or field is never a zero.

## 2. The by-fact view: what a container explains is folded, and a level states its sums

- A `port` fact that carries `ctr=` reads `<proto>/*` (rule `any-port`): the number is in that `ctr` line's
  `ports=`. `--all`, `--json` and the flat file keep every port.
- Each deduplicated level opens with `# <level> totals …`: the sums over its READ machines, and
  `not_read=<part>:<n>` for read machines a part of which could not be read.
- `count` facts are held to the lines that say something (departure 5).

## 3. `--ask`

`hauntty inventory … --ask '[not] <kind> [<positional>…] [<key><op><value>…] [by <key>]'`, repeatable, on
the census being taken or on a saved one (`--from FILE`). Grammar, answer format and JSON: contract §8,
generated from the registry (the keys of every kind are the registry's fields and positional names).

**The rule every answer keeps:** a machine that was not read is in no answer line, in either direction, and
every answer names it (`unread:`; `unread above:` for a machine above the level). Tests fail if an unread
machine appears in an answer, behind `except:`, or in a denominator; a property test checks every answer
against a brute-force evaluation of the flat text and that `Q`, `not Q` and the machines not read for the
query partition the machines read.

**A question implies what to collect.** On a live census each `--ask` adds the facets it needs (`pkg
<name>` → `--pkg`, `unit <name>` → `--unit`, `kerr` → `--kernel`, `health` / `gpu` → `--health`); `reach=`
records them as if the flags had been given. A package asked by a pattern is refused (the census reads
packages by exact name). With `--from`, nothing can be collected: a facet the census does not hold is
refused with the live call that collects it.

## 4. `--diff` on a fleet

Grouped from three machines. A machine whose readability changed is one line and none of its facts is
compared; a part of the census that one side could not read on a machine is one line per machine and part
(§15), never a list of "removed" lines. Facts that move by themselves are counted and left out
(`--volatile` reports them). An explicit baseline that collected other facets than this census: the lines
of a facet only one side collected are not compared, and the diff says so. Contract §9.

## 5. Acting on an answer

`--on`, `--on-ask`, `--guests-only`, `--dry-run` on `exec`, `kernel` and `wait --until`
(`internal/cli/fantargets.go`). Where a command runs is decided before anything runs, against the live guest
list of each hypervisor.

- `--on` takes machine paths as an answer prints them, and **a guest pattern per host** (`hv1/web-*`): the
  pattern is resolved against that host's own guest list, never pooled into a filter applied on every host.
- **Host names**: two full names are the same host only when they are equal; a short name matches a full
  one by its first label, and a short name that fits two hosts of the call is refused, naming both.
- `--vm-match` refuses a value that names no domain (`vm-{}`, a member left empty): a filter that names
  nothing is never "every guest". A scope that could not be read matches no guest.

## 6. The result of a fan-out

`exec by-output v1` (contract §10): one line per distinct result from three machines (two for an agent);
`groups[]` and `stdout_text` in `--json`. Unreachable machines are never folded into an rc. Outputs that
were only partly inlined are never folded together.

**Exit status of a fan-out:** 0 when the command ran everywhere and succeeded, 1 when it failed on a
machine it ran on, 3 when it succeeded wherever it ran but did not run everywhere (a target that could not
be reached, a running guest that was skipped). The by-output header states both counts.

## 7. The guide

`hauntty guide` (the brief) is held to **3,072 bytes as rendered** (amended in v0.11.4: 3,584, for the
rules; `briefLimit` in `internal/cli/guide_test.go` is the one place the number is kept): it is re-read on every turn of every
agent that carries it. It teaches one flow — `ask` and `run` with targets; `--once` for a single question;
a change on the machines an answer named, with `--change … --verify`; the report written by reference and
`hauntty fill <targets> <template>`; `hauntty changed` — then the question → query table and the rules in
capitals. Everything else (`connect`, `exec`, `--each`, `--on`, `--on-ask`, sessions, JSON) is in `guide
--contract`. A test parses every command, query and reference the brief shows, and checks that every rule
names a flag, a field, a line or a verb this build has.

## 8. The caller profile and the shape of outputs

**Who is calling** is decided once (`internal/cli/profile.go`) and commands ask it. Contract §11 states what
the agent profile guarantees; this is why it is built the way it is.

- **Detection is conservative.** `AI_AGENT` or `CLAUDECODE` in the environment makes the caller an agent;
  a terminal makes it a human; everything else is `script`, which is the behaviour before profiles
  existed, byte for byte — every pre-existing golden file passes untouched, and the test suite pins
  `script` because the suite itself is usually run by an agent harness. hauntty talking to hauntty (the
  daemon, a lease holder, a `--self` run whose JSON another hauntty parses) is `script` whatever the
  environment says.
- **An explicit format flag switches every agent default off** — no line outputs, no budget, no `next:`.
  A caller that asks for `--json` gets exactly the JSON it always got (plus `"profile"`), uncut.
- **The budget is enforced in one place**: stdout is captured for the length of the command and written
  at the end, bounded, with the cut line and the `next:` line (`internal/cli/agentout.go`). The price: an agent
  sees nothing of a command its harness kills half-way. Documents (`guide`, `--help`, `--contract`), `fill`
  (its stdout is the report) and interactive verbs are not captured. The cut line of an exec names `hauntty
  read … --offset <n>`: the rest, not the same lines again.
- **`"profile"` is not added to script envelopes.** Absent means script; `capabilities` reports it in every
  profile.
- **`--from last` is the newest census this USER saved** (`~/.hauntty/census/LAST`), with who took it. A
  question may read a census up to an hour old; a fan-out, which acts, fifteen minutes. `exec --on-ask`
  with no `--each` runs through the sessions of that census only when this caller took it.
- **Every `next:` keeps the scope of the call that printed it** (its `--vm-match`, the guests `--on` named,
  the census's own filter), and is one line whatever went into it. A one-shot (`--once`) is followed by no
  `next:`, the guide offer included.
- **`--connect` needs `--name`**, and that is its whole ownership rule: it creates or reuses sessions named
  `<name>-<host>`, bound on this client by connect, and no other.
- **Withdrawn after a live test: the summary for a redirected stdout.** The design took a regular file on
  stdout to mean "the caller redirected". In an agent harness's shell tool, stdout and stderr are the same
  regular file on every call — the harness captures output that way — so the summary fired on every call:
  each output appeared twice (a summary, a note, then the output) and the budget was bypassed. It is
  removed: whatever stdout is, the output is written to it once, bounded. The rule against redirecting
  stays in the guides; the reason is the same (the census is saved, answers are asked).

**Why not "just use the JSON and its schema"** (recorded because it will be asked again). The JSON outputs
and their schemas stay — `--json`, `inventory --schema census|by-fact|ask`, and `exec --schema` — and JSON
remains the right interface for a program. It does not remove a model's turn: the census of a fleet of
hundreds of guests is too large as JSON to enter the context, and querying it takes the same local `jq` or Python call the
agents wrote against the flat file. What removes the turn is the tool answering the question and printing
an answer that needs no parser. Lines under contract are the interface for a model.

## 9. Exceptions first, a set written once, a fan-out by line

- **The default by-fact text is `by-fact v2`.** ADR-0009: within a major version changes are additive, and
  "changing a meaning" is a new one. Two things change what a v1 reader would conclude from a line it can
  parse: a majority line with `count` < `of` and NO list (v1: "no list = every one of them"), and `[S3]`
  where a machine path is expected. So the header of the default text says v2; `--all` prints the v1
  grammar and says v1; the JSON (and its `by-fact-v1` schema), the flat file and `--ask` answers are
  untouched. Summary and `# common:` lines are comments and would have been additive alone.
- **Null facts and common facts are summarised only in a deduplicated level** (three machines or more). A
  census of one or two machines asked for by fact lists everything: there is nothing to put first.
- **Null facts are removed before the count rule** (departure 5): with no `count ctr=0` line to stand for
  them, the machines above zero keep their own line — otherwise the few machines at zero would be named
  nowhere.
- **The dropped `except:` list is decided on the printed lines**, structurally (same kind, same positional
  tokens, same fields but one value), and a test checks it against a brute force over the text.
- **Summary lines exist for** containers, failed units, kernel errors and health (when collected), every
  unit that was NAMED to the census, every package asked; each says how many machines have it, how many
  none, how many were read but not in that part (`not read (<part>)`), and how many were not read at all.
  `health flags=ok` is treated as a null fact.
- **By line: a machine's lines include its exit status** (`rc=<n>`), so two machines that print the same
  and exit differently are not one; stderr lines are tagged `err: `. `--by-line` compares what was INLINED
  (`--max-lines`); a machine that printed more is named in a closing comment. `by_line` is in the JSON only
  with `--by-line`.
- **By line: only what is volatile by its form is masked** before comparing — a timestamp, and the digits of
  a pid (`pid=`, `PID:`, `[<n>]`), a duration, a size or a counter with its unit. A bare number, a port, an
  address and a dotted version are never masked: they are exactly what tells two machines apart. A printed
  line that holds `on:`, `except:`, a set label or a control character is written quoted, so a machine
  cannot forge the machines a line names.

## 10. The agent writes references, the tool writes the names

Counted with a model's tokenizer (the counts are not published), a full machine path costs far more
than a folded suffix or a set label, and a mnemonic code costs no less than the English phrase it stands
for. Output costs more than
input, and a fleet report is mostly machine lists. Hence handles and `hauntty fill`, contract §13.

Decisions:

- **A handle is a record of what its output printed**: the answer's lines and machines, the machines not
  read (and why), when the census behind it was taken, and the target that reached each host. Nothing is
  evaluated again when it is used, so it names exactly what was printed — also when the collection behind
  it was a narrowed one that is not saved. (An earlier design stored the query and re-evaluated it against
  its census; once narrowed collections are not saved, there is nothing to evaluate it against.)
- **Numbers are allocated under a lock** (`handles.lock` beside `~/.hauntty/census/handles.json`): two calls
  never print the same handle. They are unique per user, and **a handle resolves only for the caller that
  made it** — another caller's is refused by name.
- **As a target, only `{{a<n>}}` of the caller's own, from a census younger than 15m**, is accepted; its
  machines are taken literally (a domain named `web*` is that domain) and reached through the targets that
  reached their hosts when it was printed.
- **An answer block opens with its handle alone** (`# [a2] <query> …`): a position beside a handle would be
  two numbers for one answer. A one-shot (`--once`) names nothing and prints `# ask <n>: …`. Sub-handles are
  printed in front of the line (`[a2.1] 19/58 ctr image=…`) when a block has several lines, and the
  `unread:` line carries `[a2.u]`.
- **`{{a1}}` of an answer with several lines is the union of their machines** (or the total line when the
  answer has one); `{{a1.u}}` is every machine the answer could not speak for: unread, unread above, and
  unread for the part asked.
- **Digest labels (`[S3]`) and class-table rows (`[r1]`) are a display device of one output**, never kept:
  kept, they were last-writer-wins across every caller of a user.
- **`.md` forms** (`{{a1.md}}`, `{{c1.md}}`): the count, the machines (folded above 12), the not-checked line;
  an answer with several lines is a table. A report is prose plus references; no list or table is written
  by hand.
- **`fill` is outside the agent profile's output budget**: its stdout is the report. `fill -o` writes
  through a temporary file and a rename.
- **`{{ask: …}}` is answered about the list when `fill` was given targets** (as `hauntty ask` answers), and
  otherwise on the caller's newest saved census at the query's default level; a query that needs a facet
  the census did not collect fails the fill, as it fails `--ask`.

### Rules for anything the tool prints to a model, and what exists checked against them

1. *A code is one capital letter and a number, never a mnemonic.* `[S3]`, the class codes `P0 C1…`. The
   handles `a1` / `c1` / `d1` / `r1` are lower-case. `error_code` values (`session_busy`) are not codes in
   this sense: they are a stable API, printed once per error.
2. *A code names a set or a long repeated value.* A label is given only to a list longer than 60 bytes that
   occurs on two lines or more; the class table writes ports and versions literally.
3. *A phrase is not re-coded.* Kernel error texts, unit states and reasons are printed as text, once per
   distinct value.
4. *A machine name is not written in full more than once per output.* Holds for the digest, the by-line
   view and the class table (folded; labelled when a set repeats). **Two known exceptions, kept on
   purpose**: an `--ask` block repeats its `unread:` list in every block, and an answer line lists its
   machines after `on:` even when another line of the same output lists the same set — an answer block is
   quoted on its own, and "an answer always names the machines that satisfy it" (departure 19a) was
   decided over size. Both are folded.
5. *The same input gives the same bytes.* Every view sorts by a total order (count, then text; machines by
   host then name); map iteration never reaches the output. The exceptions are in headers: `age=` and the
   `saved=` path.

## 11. One-shot calls: `--once`

- **Client-side only**: `list` and `kill`, the ops `hauntty kill` already uses. What the call opened is
  known from `connect`'s own outcome per host (`started` / `spawned` / `reused`).
- **`--once` without `--name` names its own sessions** (`once<6 hex>-<host>`): a random prefix means the
  call can never reuse — and so never has to decide about — another caller's session. With `--name x`, an
  existing `x-<host>` is reused and left open.
- **A daemon the call started is not stopped when another session lives on it by then**; the closing line
  names the session left open and why.
- **The cleanup touches only what the call closed**: the sockets and forwarders of those sessions. A socket
  that is merely slow to answer may hold another agent's lease, and is left alone.
- **Not advertised with `--once`**: connect's `HAUNTTY_SID=…` lines, `saved=` (printed as `-`), handles,
  `next:`. The census is saved under a label made of the HOSTS (`once-<host>`), so one-shots of the same
  hosts can still be compared with `--diff`.
- **Not done**: the ssh forwarder to a daemon that already existed is left to its lease (it cannot be told
  from one that was there before the call).

## 12. The class table

- **A value is written bare** unless it holds a space, a quote, or a rune that does not print (a line
  break, a no-break space): then it is Go-quoted, so a value a process chose cannot start a line of the
  table or pass for a row.
- **The `port` projection is the port number of every listener**, a published one included.
- **`vm` values are `<state>:<count>`** (a hypervisor's domains by state), not one value per domain.
- **A part not read on a read machine is the value `(not read)`** in its kind (§15): such a machine is never
  in the class `(none)`.
- **A kernel error text is cut only when it is more than 8 bytes over the limit.**
- **Ranges are written by this view only**; they are READ everywhere a folded name is (`ExpandMachines`,
  `--vm-match`, targets). A range never crosses a width (`{9,10-12}`).
- **Row handles are printed** (`[r1] 79  P0 C0 …`) when the census is saved.
- **`--agree`**: the values an agreement's allow rules match are left out of the definitions (what is
  normal is not a class); the header says how many lines, and which agreement (`allowed=<n> agreement=`).
- The fallback `rows=per-kind` is decided on bytes (the 24 KiB output budget), not on a row count.

## 13. Agreements

- **The verdict is judged at ONE level** (the deepest with three machines or more, as an answer), and the
  verdict line says which. "Not covered by any rule" is of that level only, folded as the digest folds it.
- **What "covered" means had to be decided**: a line a rule's query matches — and, for an `every` / `no`
  rule that names ONE subject (no pattern among its positional tokens), every line of that subject.
  A rule whose subject is a pattern (`no port tcp/* user=nobody`) covers only the lines it matches.
- **A judging rule about a facet the census did not collect is refused**, as the same `--ask` is. A rule is
  *not judged* on a read machine whose part of the census it is about was not read there: it never holds
  there, and those machines are named.
- **Totals and summary lines under an agreement are of the whole census.** Computed after leaving lines out
  they would say "0 machines have a failed unit" right under the rule that listed three.
- **A `not` query ignores `allow`**: with the allowed `port tcp/22` lines left out, `not port tcp/22` would
  answer with every machine.
- **`--agree-init` proposes, it does not decide**: one `allow` per line every read machine of the level
  has — port, unit and container lines only — each commented out, to a file that does not exist. None is in
  force until the operator uncomments it. Kernel errors, packages and failed units are never proposed.
- **`--all` is not changed by an agreement** (it is the v1 grammar, complete).
- **Not done**: an agreement on `--diff`.

## 14. The front door: `ask`, `run`, `fill`, `changed`

`ask`, `run`, `fill <targets>`, `changed`, `baseline` and `gc` (`internal/cli/front.go`,
`internal/cli/frontresolve.go`, `internal/cli/proof.go`, `internal/cli/fill.go`) parse the targets, resolve
them to one list, and use the census and fan-out code of `inventory` and `exec` over that list.

**One explicit list, before anything runs.** A first version cut a census to the targets by comparing host
names, and kept a guest target's host "to show its failure". A live test and a second review showed where
that goes: a target spelled as an alias or an address matched no census root (0/0, complete); the kept
host became a machine of the answer and of its handle, so a change on the handle ran on the hypervisor;
the cut matched patterns with a matcher that has no character classes; and a guest a pattern matched but
could not run in was dropped. So:

- Each host token is routed to the session this client bound for it (`@name`, or the caller's
  `auto-<8 hex>-<host>`, connected when it is not there). A host IS that session: the census is matched to
  it by the session that took each root (`Fleet.RootOf`), never by name. Two targets that reach one
  machine, or two machines that report one name, are refused.
- Each host's guest names and patterns are resolved against that host's own guest list, as `--vm-match`
  matches (`path.Match`): a pattern that matches nothing is an error naming the pattern and the host; a
  name the host does not list is an error.
- The result is an explicit list. A guest target is about that guest; a host is on the list only when it
  is itself a target. Everything printed — the census cut, counts, a change's target list, the handles,
  the proof — comes from the list. A machine on it that cannot be read or run in stays on it, with the
  reason, everywhere.

**`ask`**

- The caller's first look at a set of targets is a full census of them, saved: the caller's baseline, and
  the census that answers the same set again (in any order) while younger than `--max-age` (5m), when it
  holds the facets the questions need and no change of the caller's ran through those sessions since.
- Otherwise the questions' parts are collected (narrow collection: this build's collectors, staged
  `inventory --self --collect <parts>`, ADR-0005), and that collection answers the call and is **not
  saved**: saved, it read as "none" later for every part it never collected (in the digest, the count
  lines, a diff, a baseline). `--collect` is refused outside the staged `--self` run.
- A guest's census is taken by the guest's own tier, in full, and cut to the parts asked afterwards.
- The answer is over the list (`level=all` unless `--level`), and every machine of the list that was not
  read is on its `unread:` line with an `unread reason=…` line.

**`run`**

- One host: exec's own one-target path in the caller's session. Several: the list is the fan-out's plan
  (`execOptions.plan`), from the same guest lists it was resolved against; a machine that cannot be run in is a
  `not_runnable` row. `--dry-run` prints the list and runs nothing.
- **Change guard**: more than one target needs `--read-only` or `--change`; `--change` prints the machines
  it runs on, and the ones it cannot, first. The declaration is recorded with the command (`: 'hauntty run
  --change'` as its first line). After a change the caller's saved censuses through those sessions no
  longer answer.
- A busy session of the caller's is queued on, and the wait is stated (an upper bound by the daemon's
  status interval).

**A change proves itself: `run --change … --verify[='<query>']`**

- The query is collected on the list before and after the command (neither saved) and the transition is
  printed grouped. A machine where the command failed, timed out or did not run, or that was not read
  before or after for the part asked, is "not verified" with the reason; the exit codes are on the proof's
  first line. A run refused before anything ran has no proof. With targets from one answer a bare
  `--verify` takes its query; from several, the call says which.

**`changed <targets>`**

- A full census of the targets now, with the baseline's facets, diffed by `--diff`'s own code against the
  baseline (the caller's first full census of exactly these targets), each side cut to its own list. No
  baseline: an error that says to ask first. (Naming the caller's own changes, `[d1]` and `--reset` are
  removed: the labelling parsed printed text and attributed other callers' proofs.)

**`fill <targets> TEMPLATE`**

- The template's `{{ask: …}}` are the request, answered about the list as `ask` answers; the collection's
  header and `unread` lines are printed once (on stderr when the report goes to stdout).

**Not verified without a live host**: everything past the seams the tests drive — §*Not verified* below.

## 15. "Not read" is a third state, per machine and per kind

A census can read a machine and still not read a part of it: a blind line over its containers, ports,
units or domains, or a facet collected for the census and missing on that machine (no `kerr=` on its
machine line, no line for the package asked, no health line). Before, that part counted as "none". Now:

- **`--ask`** (`AskAreas`, `notReadFor` in `internal/census/ask.go`): such a machine is in an answer only
  when a line it DID report matches (that much is known); otherwise it is in neither side of the answer,
  out of the denominator, and named on `unread (<part>): <n> <machines>` (`not_read` in `--json`).
- **A hypervisor whose domain list could not be read** is named `unread above:` on every answer about
  guests: which guests it has is unknown.
- **The `count` line** leaves out a field whose part was not read.
- **Digest summaries** say `<n> not read (<part>)` beside "none"; the level's totals carry
  `not_read=<part>:<n>`, and `running_ctr` / `with_ctr` count the containers that were seen.
- **The class table** gives the machine the value `(not read)` in that kind.
- **`--diff`** does not compare that part on that machine: one readability line, never "removed".
- **Agreements**: a rule is not judged there (§13).

A property test checks that, for random fleets, the machines that match, the machines that do not and the
machines not read for the query partition the machines read.

## 16. The agent profile's answer text: `ask v2`

**Decision.** In the agent profile, `hauntty ask` and `inventory … --ask` print the answers in a second
text, `ask v2` (contract §8.2); the script and human profiles, and `--all` in every profile, keep `ask v1`;
`--json`, `--flat` and the saved census do not change. The rules: the machines not read once per call,
grouped by why, and referenced from each question line; no total line, the question line saying how many
machines match; range and first-word folding of machine lists; a line that states the thing's identity
and the keys the question names (a `by` question its value, or the set of values a machine has when that
is shorter); blind spots grouped by cause, a machine not read at all on the unread line only; `unread
(<part>)` only where the question reads the part; the rarest lines first, no line cap, and over the
output budget the commonest lines losing their lists first, each saying so.

**Why.** Candidate rules were compared one by one on synthetic fleets with numbered and with random
names, by reading the answer text with no model and no host: every machine read back from the text
alone, against a key computed from the census. That reader is in the tree as the property test
`TestAskV2TextIsTheAnswer`; the comparisons themselves are not. These rules each shortened the text
while every machine of every answer stayed recoverable and every machine not read stayed named (the
golden files under `internal/census/testdata/ask/v2/` hold each rule's text in `v1` and in `v2`).
The 30-line cap of `v1` lost machines on large `by` answers; a budget that drops the commonest lists
first does not lose the rare lines a question is usually asked for.

**Left out, on purpose.** A complement form (`except:` against a universe line printed once) was
tried and is not ported: no model has read it, and an answer that must be inverted is the mistake
an absence query exists to prevent (§3). No alias table for machine names, and no name without its
host. Images are written whole: a shortened image (`redis:7`) is in no line, so a query copied from it
would be refused.

**What a lean line hides, and how it comes back.** A container's scope, ports and owner, a listener's
unit, container, owner and origin, a unit's scope and description, which containers a blind spot did
not read: `--all` prints the `v1` lines, `--json` every field, and a question that names the key states
it on every line. A handle records the lines as printed (`{{a1.2}}` is the second line read).

**Not measured.** Whether a model reads `v2` as well as `v1`; the reader above is a parser.

## Where the implementation chose between readings

Each of these is a decision for an agent reading the output; where an example of the design and the
contract's existing grammar disagreed, the grammar won.

**Derived facts**

1. **The join checks the address, not only protocol and port.** A port published on every address is joined
   to a listener bound to every address (`0.0.0.0` or `[::]`); a port published on ONE address to a
   listener bound to that address. A process that merely shares the port number on another address is
   another thing, and naming a container for it would hide exactly the listener an operator is looking for.
   (Found by an existing fixture: a container published on `<ip>:8125` was "explaining" a metrics listener
   on `0.0.0.0:8125`.)
2. **`count` has a field `ctr.k8s`.** With it `ctr = ctr.system + ctr.user + ctr.k8s` on every machine;
   without it a Kubernetes node's `ctr` would not add up.
3. **A pod's port names the workload containers**, comma-joined, and the infra container only when it is
   all there is (podman lists a pod's ports on every container of the pod). `ctr` and `owner` are lists.
4. **The flat `# totals` line keeps its per-machine tail.** Dropping it would remove something a consumer
   may read — a breaking change by ADR-0009 — so the additive path was taken: the tail stays, its
   description says the `count` line is the per-machine source.

**The digest**

5. **`count` facts: of two lines that would name the same machines, one is printed.** `count ctr=0
   except: …` beside `count ctr>0   on: …` is the same list twice. With every field as "each value +
   `>0`", the count lines filled much of the digest of a large fleet. So: `>0` is left out when every
   machine above zero has the same value; `=0` is left out when most machines are at zero (then a machine
   no line of the field names is at zero — the contract says so); a scope's split (`ctr.system`,
   `ctr.user`, `ctr.k8s`) is "has any" only; `port.tcp` is not a fact (nearly every machine has its own
   number: the level's totals has the sum, `--ask 'count port.tcp>=N'` the machines); `kerr` is not
   repeated (the machine line's `kerr` is the fact).
6. **A transient scope's number is normalized in a folded port fact** (`unit=podman-<n>.scope`): otherwise
   one published port is as many one-guest lines as there are guests. Only for a port a container
   publishes, only in the default text.
7. **The level totals line is `# <level> totals running_ctr= failed_units= read= unread= with_ctr=
   by_scope= by_image= port_tcp= [kerr_machines=] [not_read=]`.** The fields are in the registry's order;
   `machines=` is `read=` plus `unread=` (a sum over "machines" that silently leaves some out is the mistake
   this release is about); `by_image` ends in `+<n>more` (a value holds no space); `port_tcp` is the sum of
   the machines' `count port.tcp`.

**`--ask`**

8. **Positional patterns match in order, and leading tokens may be left out**: `unit ssh.service` for
   `unit system ssh.service`, `ctr web` for `ctr podman/system web`.
9. **Keys include the positional tokens by name, and `name`** for the token that names the entity
   (`unit state=failed by name`; the registry calls that token `unit`).
10. **A `vm` query is about domains**: its machines are `host/domain` paths and its denominator the domains
    listed. Otherwise `vm state!=running` would answer `0` at the guests' level — the hypervisor holds the
    lines. **A `blind` query** counts every machine of the level, read or not.
11. **A split answer opens with the query as a whole**, then one line per fact.
12. **Answer lines are ordered most machines first.** More than 30 lines are cut, with the count.
    (Amended in 0.11.4: the cut keeps both ends, the 15 lines with the most machines and the 15 with
    the fewest, and the line between them counts the lines and machines left out; `--all` prints every
    line.)
13. **`by` echoes `<kind> <key>=<value> <what every line of the group shares> lines=<n>`**, and always
    prints `lines=`.
14. **`unread above:`** — an unread machine ABOVE the level (a hypervisor whose census failed, or whose
    domain list could not be read) is named too: its guests are unknown.
15. **Level: `all` when no level has three machines**, and `--level all` exists.
16. **A unit that was not asked with `--unit` is answered with a `# note:`**, not refused: the census lists
    running and failed units without it, so the answer is partly right — and the note says a missing line is
    not "inactive".
17. **rpm versions**: a side that names no release, or no epoch, does not decide on it. **`version=` and
    `version!=` compare by the package manager's rules**, never as numbers (1.1 is not 1.10). An ordering
    decided by plain version order says so whether or not the line matched.
18. **`--ask` beside another view**: `--by-fact` and `--diff` are printed after the answers. `--flat`,
    `--summary`, `--tree` and `--json` with a second view are refused with the offline call that gives the
    other one.
19. **An empty `--ask ''` clears the list** (it is the flag's default value) instead of failing.

19a. **An answer line never says `except:`.** An answer line always says `on:` with the machines that
    satisfy it, however many; no list only at count 0. The digest keeps its rule: there the majority is the
    background, here every line is the answer.
19b. **`0` always means none.** A bare port number is read as `*/<number>`, echoed that way, with a note.
    Any other token that matches no line of its kind while lines hold it as a whole part of a longer value or
    in another case (`unit ssh`, `image=redis`) is NOT answered: an `error:` in the answer's place with the
    corrected query, exit status 2. A value the census reported is written quoted in that refusal, so a
    guest's own text cannot start a line or a remedy. A condition whose value starts with an operator
    character (`user==root`), an empty value beside an ordering operator, and a token copied from the digest
    with its placeholders (`<n>`, `*(5)`) are refused before any probe, with the query to run instead.

**`--diff`**

20. **"Volatile" is wider than the registry's class.** What agents filtered out by hand was `health` flags
    that flapped, `cur_mib` and kernel-error counters — stable facts that move by themselves. They are
    marked `Drift` in the registry: counted, named and left out by default; `--volatile` reports them. This
    reverses ADR-0008's "a new flag IS a change" for the default diff.
21. **A machine that became READABLE is one line too**, and so is every guest under a hypervisor that was
    lost (one cause, named once per machine).
22. **Grouped lines are `<n> <+|-|~> <change>   on: <machines>`**, changes as `<kind> <identity> =>
    field: old → new`, the existing `~` grammar.
23. **The last line says in words** that unreadable machines were not compared and must not be reported as
    fixed or clean.

**Fan-out**

24. **`--on` implies the guest sweep** when it names a guest; `--guests` is not needed beside it.
25. **`--vm-match` beside `--on` is an intersection**, and what the globs left out is stated (`left out by
    --vm-match:`), not refused.
26. **`--on-ask` names what its census could not read** (`not checked:`): those machines are not targets.
    It answers at `--ask`'s default level.
27. **`guest deploy` has no `--on`**: it works on one hypervisor (`-s`), and `--vm-match 'vm-{008,024}'`
    names exactly those guests.
28. **`--vm-match` refuses a machine path** (`hv1/vm-008`) with the `--on` to use.
29. **by-output**: `skipped` guests are lines too; unreachable lines come first; output that was cut is
    followed by a comment naming `--per-machine`. `ref=` is printed only when one session holds the output.
    `stdout_text` is added to fan-out rows and groups, not to a single `exec --json`.
30. **`--guests-only` prints one header line** with the number of guests it runs on.

## Not verified

What has run against a live fleet, and what has not, is in
[validation.md](../validation.md#census-answers). Everything past the seams the tests drive is
listed there.
