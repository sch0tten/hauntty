Use hauntty instead of raw ssh for remote work. Sessions are SSH-only: on
the machine you are already on, use your normal shell. One thing reaches
further: a libvirt guest with no sshd, through `hauntty guest` (below).

This is the contract (`hauntty guide --contract`): every rule, stated once.
For an agent's context use the brief (`hauntty guide`, about 3.5 KiB), because
everything in context is re-read on every later turn. Procedures, examples
and reference tables are in `hauntty guide --full`. Every kind a question
can name and its keys: `hauntty ask --keys` (about 1 KiB, no target). With a
harness gate registered (`hauntty hook`, the section below), the brief
arrives with a session's first hauntty call.

## Getting it

- The source and the releases are at `github.com/sch0tten/hauntty`. A release
  carries binaries for linux/amd64, linux/arm64 and darwin/arm64, and a
  `SHA256SUMS` file: check a download against it.
- Or build from a checkout: `make build` for the client; `make build-all`
  adds the binaries `connect` deploys.
- Use a stamped build, not a bare `go install`. `connect` compares version
  lines to decide whether a host needs the binary again.
- Remote hosts install nothing. `connect` copies the binary over SSH.
- Where a rule below depends on how old a host's daemon is, it says so; the
  versions the client compares are in `docs/protocol.md`, "Compatibility
  with an older daemon".

## Answers and changes: `ask`, `run`, `fill`, `changed`

The front door. You name the machines and the request; hauntty picks the
route: your own session on each host (opened, named and reused for you), a
guest's agent for a guest, your saved census of the same targets when it
already answers, a collection of only what the questions need when it does
not.

- **Targets**, first, in one grammar for every verb here: a host as ssh knows
  it (`web01`, `ops@web01`), a guest `hv1/vm-014`, several
  `hv1/vm-{001,014}` or a range `hv1/vm-{001-050}`, a host's guests by
  pattern `hv1/*`, `hv1/web-*`, `hv1/vm-0[12]?` (matched exactly as
  `--vm-match` matches, against THAT host's guest list only), one of your
  sessions `@name`, an answer of yours `'{{a3}}'` (or one line of it,
  `'{{a3.2}}'`: the machines on that line), or a change of yours `'{{c1}}'`
  (the machines it changed; `'{{c1.failed}}'`, `'{{c1.unchanged}}'` and
  `'{{c1.u}}'` are its other lists); `--hosts-file F` reads more. The
  host part is a name, never a pattern: a small class or brace list there
  (`hv[23]/x`) is refused with your call written out per host. A set label (`[S3]`,
  `[r1]`), a form of a change that is not a list of machines (`{{c1.proof}}`,
  `{{c1.count}}`) and a query (`{{ask: …}}`) are not targets.
- **The targets are resolved to one explicit list of machines before
  anything is collected or run**, host by host: each host is the session
  this client bound for it — never a name compared with another name — and
  its guest names and patterns are resolved against its own guest list. A
  pattern that matches no guest of its host, or a guest name the host does
  not list, is an error that names it and the host (`no_match`, with your
  call without them when something is left); two targets
  that reach one machine, or two machines that report one name, are refused.
  Everything a call prints — the counts, a change's target list, the
  handles — comes from that list.
- **A machine on the list that cannot be read or run in is never dropped**
  (shut off, no agent answering, guest-exec disabled, a session or census
  that failed): every answer names it with the reason (the `[u1] unread …`
  line; with `--all`, `unread:` and `unread reason=…` lines), a run lists it
  as `not_runnable` (counted in
  `unreachable=`), a change prints it under `# not run:`, and a proof says
  "not verified". "every selected guest covered" is printed only when true.
- **A guest target is about that guest.** A host is in an answer only when
  the host itself is a target; the answer is over the list (`level=all`,
  `--level hosts|guests` narrows it).
- **Sessions are hauntty's business.** The caller is `HAUNTTY_CALLER`, else
  the agent harness's session id (the harness variables read are one
  table, below; a harness not in it sets `HAUNTTY_CALLER`), else the
  terminal session; its sessions are `auto-<8 hex>-<host>`, bound on this
  client when they are opened. A bare name is a host, never somebody's
  session of that name. Every call first closes your own auto sessions idle
  longer than `--idle` (default `HAUNTTY_AUTO_IDLE`, else 15m); `hauntty gc`
  does only that. `--idle 0` closes every one of yours, on each verb. In the agent profile these
  calls say nothing about a session they reused; the sessions a call opens
  are one line, `# sessions: <names> (yours, opened now)`, and a version-skew
  note is printed once an hour per caller and host. With `--json` these
  lines (and `# once: …`) go to stderr: stdout is the one JSON document. `--once`: the sessions the call opened are closed when it ends (a
  daemon it started is stopped unless another session lives on it), and
  nothing is saved or named.
- **`hauntty ask <targets> '<query>' ['<query>' …]`** — the `--ask` grammar
  below. Your FIRST look at a set of targets is a full census of them: it is
  saved, and it is your baseline for `changed`. The same targets (in any
  order) asked again within `--max-age` (5m; `0`: never) are answered from it when it
  holds every part and facet the questions need and no change of yours ran
  on them since (header `source=saved`, no machine contacted). So is part
  of them (`hv1/vm-{002,003}` after `hv1/*`): the header adds
  `from=<the targets of that census>`, and the other machines are in
  neither the answer nor its unread block; that answer is no baseline of
  the part (`--max-age 0` takes one). Otherwise
  only the parts the questions are about are collected, inside the guests
  too (`collected=containers,ports,vms`): a `port` question reads the
  containers only when it asks `ctr=` or `owner=`, a `vm` question enters
  no guest (its `vm` lines say `note="not entered: …"`), and a host that is
  not itself a target reads only its domain list. Each machine line says
  what its census read (`collected=`): a part it does not name was not read
  there — that machine is named unread for it and its `count` line has no
  key of it, never a 0. Such a narrowed collection is saved with its parts
  and answers later questions about those parts only: a question about a
  part it did not read collects again. Where no host could be narrowed (the
  staged run was refused or failed) the collection is whole, and stderr
  says `hauntty: collected in full on <hosts>, not narrowed to <parts>
  (<reason>)`. It is never your baseline, nor the
  census `--from last` reads. A `vm` answer
  reads every listed domain, a shut-off one too. A collection in which a host's
  census or session failed is never saved, reused or a baseline (the next
  call tries the host again); one in which only guests were not read is
  saved and reused, and every answer from it names them unread with the
  reason. The next step after an answer that names machines is read-only,
  like the question: `hauntty run '{{a<n>}}' --read-only '<command>'`; the
  `next:` line names `--change '<command>' --verify` only as what to send
  if the task is a change.
- **A question that cannot be answered as written does not stop the
  others.** It is reported where its answer would be, under its handle
  (`error:`, `valid:`, `run instead:`; the form is in §8.2 below), the
  other questions are answered, and the call ends with `# answered <n> of
  <m> questions; not answered: [a2] (exit status 2)`. A call in which no
  question can be answered is refused before anything is connected. A kind
  or key with nothing near it is a fact the census does not hold: the
  remedy is `hauntty run <the same targets> --read-only '<command>'`, one
  line per distinct output (printed as `run instead: …`); there is no need
  to search this guide for it.
- **`hauntty ask --keys`** (also `hauntty guide --keys`) prints every kind,
  its positional tokens and its keys, the operators and the grammar, in
  about 1 KiB, from this build's registry: no target, nothing contacted. A
  key read as another (`count port` as `count port.tcp`) is listed in §8.1.
- **`hauntty run <targets> '<command>'`** — your command on exactly the
  list. A host runs it in your session as the session's user (`sudo -n` is
  yours to write); a guest runs it over its agent as ROOT with `/bin/sh`,
  and the output says so. One host: `rc=… lines=…` and the output; several
  targets: the by-output or by-line view (`--common`, `--no-mask` as on
  `exec`). More than one target needs `--read-only` or `--change`; either is
  recorded WITH the command (its first line is `: 'hauntty run --change'`, a
  no-op, so `cmdline`, `session.log` and `list --last-cmd` carry it).
  `--change` prints the machines it will run on, and the ones it cannot,
  before it runs. After any run that is not `--read-only` (and after any
  `exec` fan-out), no census taken through those sessions before it answers
  again, for any reader: `ask` and `fill <targets>` collect again; `fill`
  without targets, `inventory --ask`, `--from last` and `--on-ask` refuse it
  with the call that takes a fresh one (`census_stale`). When that cannot
  be recorded (the client state directory is not writable), the run says
  so on stderr (`warning: the change through … is not recorded`) and
  nothing will refuse an older census: collect again with `--once`.
  `--dry-run` prints
  both lists and runs nothing (refused when nothing could run); its next
  step is the same call without it (on several machines with neither
  `--read-only` nor `--change`, with `--read-only`, and `--change` named). The command is ONE argument, the last:
  a bare word before it that no session, connect record or ssh
  configuration of yours names is refused before anything connects. A busy
  session of yours is waited for; the header says behind what and for how
  long (`queued_behind=<seq> waited=<d>`; `queued=<n> waited=<d>` on a
  fan-out — measured to the first sign the command started, so an upper
  bound by a few seconds). `--script`, `--stdin-file`, `-t`, `--cwd` as on
  `exec`; `--guest-parallel` as on `exec`, and on `ask` and `changed` for
  the census they collect (refused when the targets name no guest). An
  answer or a change that chooses where a command runs must be yours and
  from a census younger than 15m.
- **Deadlines on several machines.** `run --read-only` on more than one
  machine gives each machine 20 seconds unless `-t` says otherwise, so that
  one machine that does not answer cannot hold the others' answer. One
  machine, and `--change`, keep the 10-minute default. A machine past its
  deadline is a row with `timed_out` (`rc=143 timeout=1` on a host, a reason
  that says `did not finish within` in a guest), and one line names them:
  `# not answered within <deadline>: <n>   <machines>   (<what became of
  the command>); <a> of <t> machine(s) answered; to wait longer: <the same
  call with -t>`; in `--json` each such row's `hint` says the same. On a
  host the daemon stops the whole command line at the deadline (a line
  that traps SIGINT in the session shell goes on, and the line says so). In
  a guest it stops waiting, and the command is left running there: hauntty sends
  nothing to stop it. A guest that does not answer holds one `--guest-parallel` slot of
  its hypervisor for one deadline; k of them on a hypervisor whose bound is
  w hold the call for at most ceil(k/w) deadlines. `ask` and `changed` take
  no `-t`: each guest of their census is bounded by the census's own limits
  (each agent call, each command of the probe where the guest has
  `timeout`, the guest's whole census),
  and a guest past them is unread with the reason.
- **`run --change '<command>' --verify[='<query>']`** — the query is
  collected on the list before and after the command (never from a saved
  census, and not saved), and the transition printed grouped:
  `# proof: <query>   before → after on <N> machine(s); the command: rc=0 on
  <n> · rc=1 on <n> · not run on <n>`, then `<n>/<N> <before> → <after>
  on: <machines>`, `unchanged`, and `not verified reason=…` for each machine
  where the command failed, timed out or did not run, or that was not read
  before or after for the part asked — never "unchanged". With targets from
  one answer (or one change of yours), a bare `--verify` checks its query;
  from answers to several queries, name one. Write the query with `=`: `--verify 'unit x'` would
  read the query as a target, and is refused; a value that is not a census
  query (`--verify='test -f /x'`) is refused with what `--verify` takes —
  check with a command by running it afterwards with `--read-only`. The next
  step after a proof is `hauntty fill <the same targets> <template> -o
  <report>`, which collects after the change. A run refused before anything
  ran has no proof. The proof is named `[c1]`. `--verify` with `--once` or
  `--dry-run` is refused.
- **`hauntty fill [<targets>] <template> [-o OUT]`** — copies a text file,
  replacing each reference with what it names: `{{a1}}` (the machines of
  your answer `[a1]`), `{{a1.count}}`, `{{a1.of}}`, `{{a1.line}}`,
  `{{a1.u}}` (every machine not read, for any reason: not read at all, above,
  or for the part asked), `{{a1.2}}` (its 2nd line), `{{a1.md}}` (a Markdown
  block: count, machines folded above 12, the not-checked line; a table for
  an answer by value), `{{c1}}`, `{{c1.proof}}`, `{{c1.failed}}`,
  `{{c1.unchanged}}`, `{{c1.u}}`, `{{c1.md}}`, and `{{ask: <query>}}`
  (evaluated right there; `{{ask.count: …}}`, `{{ask.u: …}}`). With targets,
  the template is the request: its `{{ask: …}}` are answered about the
  list, as `ask` answers; the collection's header and its `unread` lines
  are printed once (on stderr when the report goes to stdout). Without
  targets, `{{ask: …}}` is answered from your newest saved census
  (`--from FILE`: that one; stderr says `source=saved taken=… age=…`), and a
  census a later change of yours made stale is refused. One reference that cannot be resolved fails the
  whole fill and nothing is written; `--check` only validates;
  `--names short|full|folded`; `-o` writes through a temporary file and a
  rename.
- **Handles** (`[a1]`, `[c1]`) are records of what their output printed,
  numbered under a lock (two calls never print the same one) and bound to
  the caller that made them: another caller's handle is refused by name.
  `hauntty inventory --handles` lists yours. A set label (`[S3]` of a
  digest, `[r1]` of a class table) names machines within ONE output and is
  not kept.
- A handle file that cannot be read (`~/.hauntty/census/handles.json` cut
  off or not JSON) gives no handle and resolves none: answers are printed
  without `[aN]`, `{{a1}}` is refused, and a `warning:` names the file. It
  is never written over, because numbering would start again at 1 and an
  old `[a1]` would name another answer. Move the file away to start again.
- **`hauntty changed <targets>`** — a full census of the targets now, with
  your baseline's facets, and the grouped diff (`inventory --diff`'s) against
  your baseline: your first full census of exactly these targets
  (`hauntty baseline <targets>` names it). The baseline is never pruned and
  never replaced: a baseline whose file is gone is refused
  (`baseline_missing`) and forgotten, so your next `ask` on the targets takes
  a new one. Every machine of the targets read neither at the baseline nor
  now is named (`not compared: <n> <machines>`, a reason line each, `, <n>
  machine(s) not compared` on the totals; `not_compared` in `--json`) —
  never counted as unchanged, and never a `+`/`-`/`~` line: the reason is
  this look's, with `(was: "<then>")` when the baseline gave another. No
  baseline: an error that says to ask first.

The rules. The brief (`hauntty guide`) states each of them on one line in
capitals, with its remedy; here each is stated once, in the same words,
with its reason after it. Each was chosen from what agents were seen to
do without it in observed runs, and is judged by how often it is broken.
Where the tool sees one broken as it happens, it says so in one line on
stderr (`hauntty: note: …`, at most once per call, never in the script
profile) and goes on: a note never refuses.

- NEVER CUT OR FILTER hauntty OUTPUT (`| cut`, `| head`, `| grep -v`): it
  is bounded already; ask a narrower question. Why: what hauntty prints is
  grouped and bounded (24 KiB in the agent profile; what does not fit ends
  in a `# cut:` line that says how to get the rest), so a pipe after it
  saves nothing and drops exactly the lines that carry the caveats:
  `[u1]`, `unread (<part>):`, `# cut:`.
- NEVER REDIRECT hauntty OUTPUT TO A FILE: it is bounded (24 KiB); print
  it. Why: reading the file back is a second call for the same bytes, and
  a census is saved by the call anyway (its first line's `saved=` names the
  file).
- NEVER WRITE A PARSER (python, awk, jq) OVER A CENSUS: `hauntty ask` it.
  Why: the census is the `--ask` grammar's input, and an answer names the
  machines not read; a parser counts lines, and an unread machine still has
  a line.
- DO NOT PARSE JSON UNLESS YOU ASKED FOR IT: output is lines (one host's
  run opens with `rc=`). Why: the default output of every verb is lines
  under contract; JSON is printed only with `--json`, and then stdout is
  that one document.
- ALWAYS PUT EVERY QUESTION IN ONE `hauntty ask`: a follow-up never needs a
  new sweep. Why: one call collects what all its questions need; the same
  targets asked again within `--max-age` are answered from your saved
  census, and a question about a part that census did not read collects
  again, which one call would have saved (`ask` says so in a note when it
  collects exactly the targets your previous ask collected less than two
  minutes ago; not after a `changed`, nor after an ask on other targets).
- ALWAYS ASSUME A FACT THAT IS NOT IN `hauntty ask --keys` IS NOT IN THE
  CENSUS: go to `hauntty run`, do not search the guide. Why: the card is
  generated from the registry and lists every kind and key there is; a
  fact it does not list is not collected, and no text in this guide adds
  one. `hauntty run <targets> --read-only '<command>'` reads it, one line
  per distinct output.
- NEVER LOOP ONE COMMAND PER ITEM INSIDE A GUEST: one call per kind
  (`podman inspect` on all ids, one `systemctl`). Why: a guest's reply
  comes back whole when the command ends, and every process the command
  starts costs time in every guest; a loop that starts one per container
  or unit is what makes a fleet sweep slow (`run` says so in a note when a
  guest took a second or more for such a loop).
- NEVER COUNT AN UNREAD OR SHUT-OFF MACHINE AS CLEAN: copy the `[u1]`
  line. Why: a machine not read is in no count, on neither side of any
  answer; the `[u1]` line (and every `unread (<part>):` line) is the only
  place that says so.
- ALWAYS SEND A CHANGE WITH A HANDLE AND `--verify` (step 3): `{{a1}}` is
  what the answer named. Why: a handle is the list the answer printed,
  resolved again and refused when its census is older than 15m, so the
  change reaches exactly those machines; `--verify` collects the query
  before and after on that list and names every machine where it did not
  take. `run --change` says so in a note when it is sent without
  `--verify`, or to typed machines that one of your answers names.
  (`exec --on` / `--on-ask` choose by an answer too; `--guests` alone does
  not.)
- ALWAYS WRITE THE REPORT WITH `hauntty fill`: machine lists come from
  `{{a3}}`, never from typing. Why: `fill` writes the names from the
  records of what was printed, fails closed on a reference it cannot
  resolve, and `{{a3.u}}` names the machines not read; a list typed from
  an answer drops or invents machines.
- NEVER PUT A SECRET IN A COMMAND: pass it with `--stdin-file F` (never
  recorded). Why: the command text is recorded in `cmdline`,
  `session.log`, the terminal and the corpus (Secrets, below).

How old a census may be. Each verb has its own default, set by what it
does with the census (behaviour, stated once here):

| what | default | flag | why it differs |
|---|---|---|---|
| `hauntty ask`: answer from your saved census instead of collecting | 5m | `ask --max-age` (`0`: always collect) | an answer is read now; a younger census is the cheap one |
| a handle as a target: `{{a1}}` on `run`, `ask`, `fill`, `changed` | 15m | none (refused after it: ask again) | it chooses machines to act on; the census it was read from must be recent |
| `exec --on-ask`: act on machines a saved census names | 15m | `exec --max-age` (`0`: refuse every one) | it acts, as a handle does |
| `inventory --from last` (and `inventory --ask` with no target) | 1h | `inventory --max-age` (`0`: refuse every one) | it reads, offline, and says the census's age in its header |

Variables an agent harness sets, and what hauntty reads them for. hauntty's own
are read first (`HAUNTTY_PROFILE` for the profile, `HAUNTTY_CALLER` for the
caller); without them a harness is known by these:

| variable | read for | effect |
|---|---|---|
| `AI_AGENT` | the profile | set to anything: the agent profile |
| `CLAUDECODE` | the profile | set to anything: the agent profile |
| `CLAUDE_CODE_SESSION_ID` | the caller | its value is the caller: your handles and auto sessions belong to it |

A harness that sets none of them needs no change in hauntty: it sets
`HAUNTTY_PROFILE=agent` and `HAUNTTY_CALLER=<its session id>`.

For what no query can say, run your own probe — `hauntty run 'hv1/*'
--read-only --script probe.sh` — and read the by-output or by-line lines:
identical outputs are one line with their machines.

## A stated change: `ensure`, `undo`

**Experimental**: run on one site's lab machines; other systems may behave differently.

`hauntty ensure` takes the state wanted: a plan `[aN]` (nothing changed),
`--rehearse` on one machine, `--yes` in waves with a proof `[cN]`; `hauntty
undo` takes it back. Forms, recipes and an example: `guide --full`, "A
stated change".

- **`undone` means compared.** After every undo the machine is read again
  and compared with what was found there (each file's bytes, owner, group and
  mode; the captured state); only one that is the same is `undone`. Else the
  line says what differs (`undo failed`, `not undone`), or `not shown to be
  as before`: an apply with no `capture` is believed undone only if the
  `check` command passed with it in and fails after the undo. State a
  `capture`.
- **A file keeps its owner, group and mode** unless its spec names `mode=` or
  `owner=`; the proof prints them before and after. ACLs, extended
  attributes, hard links and times are neither kept nor compared.
- **`unknown at <step>`**: a guest command past its deadline, a step whose
  answer was lost, or a host's step whose session ended. It may still be
  running there, and the machine was not put back. See that it has ended, then `hauntty undo`. Later undos
  compare that machine again; one that `differs from what was found` is not
  touched (exit 3): the command landed late, or somebody changed it since.
  `undo … --again --yes` takes it back. A host's command is stopped at its
  deadline, and the machine is undone.
- **A cohort** is the OS, the `for` answer, the `ssh-key` route, and host or
  guest. `--yes` needs a rehearsal of each (kept 4h). Every cohort's canary
  goes first, alone; the next wave starts only when all so far are changed
  and verified, or were already so. `--max-fail N` allows N others after the
  canaries; a canary, or an `unknown` anywhere, always stops it.
- **A plan exits** 0, also when no machine can take the change; 3 when one
  was unread or is `cannot check` (a check that exits 126 or 127, or gave no
  exit code, is no answer).
- **`cannot apply`** says why: the check exited 125, the account may not
  read the file (`ensure` adds no sudo), a path is a symlink (state its
  target), or the account could not keep a host's file's owner, group or
  mode, or give the `owner=` named. A guest that disables guest-exec, and a
  daemon older than this client, cannot say whose a file is: every change of
  a file is `cannot apply` there, and in that guest every command too.
- **The change record** is in `~/.hauntty/changes/<change id>/` before a
  machine is touched, and stays: it holds the previous bytes of each file.
  `hauntty undo '{{cN}}'`, or `undo <change id>`, works from any session of
  this account, also when the handle is gone. Without `--yes` it is a plan.
  It takes every machine that may differ from before; where a file (its
  owner and mode too) or the captured state was changed since, it restores
  nothing there and says what. The exception is a machine where the state
  the change left was not recorded (the apply failed or its end was not
  seen, or an earlier undo failed): an edit of that state made since cannot
  be detected and is overwritten; the plan and the result name it. It
  always reloads; only the undo a failed roll-out runs by itself skips that,
  where neither an apply nor the reload was sent.
- **Ctrl-C** (INT, TERM, HUP) starts no further machine and lets the ones at
  work end; a second one leaves at once. The record covers both.

Its three rules:

- NEVER SHIP TO A COHORT WHAT WAS NOT REHEARSED ON ITS CANARY: plan with
  `hauntty ensure`, `--rehearse` on the plan, then `--yes`. Why: what works
  on one OS or version fails on another; `--yes` refuses it.
- ALWAYS VALIDATE BEFORE RELOAD: the daemon's own syntax check (`rsyslogd
  -N1`, `nginx -t`, `sshd -t`) before anything reloads it. Why: a file that
  does not parse stops the service on the whole wave. An undo validates too,
  its files restored, before it reloads: `validate` must judge the service's
  whole configuration, not the file the change writes.
- ALWAYS STATE WHAT THE PROOF DOES NOT SHOW: `not-shown` in a spec,
  `--not-shown` with the flags. Why: a proof shows only what its check read.

## Sessions

- `hauntty connect user@host [--name infra]` deploys the binary, starts the
  daemon and forwards its socket. It prints `HAUNTTY_SID` and
  `HAUNTTY_NAME`. Re-running it reattaches and prints them again.
- Exit status 0 means one request already made the round trip through the
  new forward. A forward that cannot reach the daemon fails and lists the
  remote sockets that exist; `connect user@host --sid <SID>` forwards one of
  them directly.
- `--name X` gets you session X: on a host whose daemon already runs, an
  existing session X is reused, otherwise it is spawned.
- Several hosts in one call: `hauntty connect node02 node03 --name X`
  connects concurrently and names each session `X-<host>` (no `user@`, no
  domain). It prints one line per target: `HAUNTTY_NAME=X-node02
  HAUNTTY_SID=… host=node02 status=started|reused|spawned`. A failed target
  goes to stderr and makes the exit status non-zero.
- `--resident-inventory`: the daemon this `connect` starts keeps each
  domain's host devices in memory, read from libvirt once a minute with no
  request in flight and never through a guest agent, and a census says how
  old what it took from memory is (`sources[]`, area `vms/gpu`, `age_s`).
  Off unless asked. A daemon that already runs is not restarted for it
  (connect says so), and it is refused with `--sid`.
- `--upgrade` and `--sid` take one host. One host named twice (`node02
  node02`, `node02 ops@node02.infra.example`) is refused: a second session
  on a host is `spawn`.
- `--no-deploy` (or `HAUNTTY_NO_DEPLOY=1`): a host whose daemon already runs
  keeps its binary, even on a version mismatch, and one skew note is
  printed. With no daemon running, `connect` deploys as usual.
- Address a session with `-s <ref>`: a SID, a name or a host, tried in that
  order. An empty `-s` uses `HAUNTTY_SID` from the environment, so a shell
  variable must be exported to count.
- A host ref (`-s node02`) is that host's primary session, which may be
  another agent's shell. `--json` then says `resolved_via: "host"` and the
  `session_name` it landed in. For work, use a session you named.
- A name or a host resolves only where this client bound it: the target
  and `--name` you gave `connect`, a name `connect` or `spawn` printed. A
  host ref is the target you typed or its host part; the host name a
  daemon reports (in `list`) is not a ref, and is refused (`unbound_ref`,
  naming the target and SID that work). A
  name that only a daemon reports is refused (`unbound_ref`) and nothing is
  sent; bind it with `hauntty connect <target> --name <name>`, or use its
  SID. Names bound by an older client resolve again once bound that way.
- Lost track? `hauntty list`. Do not keep a bookkeeping file.
- A `list` row marked `[stale: forward dead]` is a local forward with
  nothing behind it, not an ended session. `hauntty clean` removes it.
- One agent, one session: a session runs one command at a time. For parallel
  work, `hauntty spawn -s <ref> --name build`. A daemon holds at most 16
  sessions.
- `hauntty list --last-cmd` shows each session's latest command, and
  `running=seq N (5m)` on a busy one. Check it before touching a shared unit
  or container.
- `hauntty kill <ref>` ends a spawned session alone. Killing a primary stops
  the daemon and every session on that host, so `kill` refuses it while
  others are alive and names them, and so does the daemon
  (`primary_has_sessions`); `--daemon` overrides.
- Sessions live as long as your ssh forwarder, which holds a lease on the
  daemon. When the link ends, the daemon waits 5 minutes for a client, then
  reaps every session and exits.
- `list` shows `idle=` per session and warns `! no client lease held` with
  the time the daemon will exit. `hauntty connect` leases it again.
- A command still running is not reaped; its `-t` bounds it. Work that must
  outlive your link goes in `systemd-run`, not in a session.

## Running commands

- `hauntty exec -s <ref> --json "cmd"` prints one JSON object. Failures are
  JSON too: `state: "error"` with an `error_code` (`session_not_found`,
  `session_busy`, `usage`, …) and exit status 1.
- `stdout_lines` is a count; `stdout` is the content, an array of lines. It
  is inlined only when the output has 1 to 100 lines; otherwise `stdout_ref`
  holds the exact `hauntty read …` command. The same holds for `stderr` and
  `stderr_ref`.
- `--max-lines N` moves the inline limit, `--tail N` inlines the last N
  lines of a longer output, `--meta-only` inlines nothing.
- `duration_ms` is wall time. Without `--json` the output is a text header,
  not JSON. `--raw` (alias `--stdout-only`) prints only the command's
  stdout (its stderr to stderr) and exits with its rc.
- Every `--json` is one compact line unless stdout is a terminal.
  `HAUNTTY_JSON_PRETTY=1` forces indentation.
- `--lean` (or `HAUNTTY_LEAN=1`) drops `elapsed_s`, `sid` when
  `session_name` is present, `resolved_via` unless it is `"host"`, and every
  zero or empty field. `rc`, `state`, `seq`, `stdout_lines`, the error
  fields and, in `--each` rows, `target` and `via` always stay.
- The exit status of `exec` (one session, no `--raw`) is 0 when the
  command ran, whatever its `rc`: read `rc`. It is 1 when the call failed
  or its result could not be collected; `--raw` exits with the `rc`.
  `guest exec` is the same: 0 when the command ran in the guest, whatever
  its `rc` (the `rc:` line; `rc` in `--json`), 1 when it could not be run
  or its reply was lost.
- `rc` is the last command's exit status, for `--script` too. End a
  measurement script with `true`, or print your own `#DONE` marker and check
  for it.
- A busy session refuses a second command; it does not queue it. `exec`
  fails at once with `error_code: session_busy`, naming the running seq and
  its age. Spawn a session, `hauntty wait --seq N`, or pass `--queue`.
- A queued command's `-t` counts its time in the queue. If the deadline
  passes while it waits, it is withdrawn (`timed_out: true`, `rc: -1`) and
  the command ahead of it is not touched.
- `rc: -1` means the command ended without an exit code. Either the shell
  exited (`exit` in an `--inline` script), or the deadline had to replace
  it (`timed_out: true`, cwd and environment lost). The output up to then
  is in the counts and readable by seq.
- A dropped connection does not lose the command. The client forwards again
  and re-attaches by seq (`reattached: true`). If it cannot, the result is
  `state: "detached"` with a `hint`: the command still runs, so collect it
  with `hauntty wait -s <ref> --seq N`, then `read`.
- `--cwd /srv/app` runs one command in a directory, in a subshell. The
  session's own directory does not move.
- `--script file.sh` (or `--script -` from stdin) runs a local script with
  no quoting surface. Arguments go after `--`: `--script batch.sh -- 31 40`
  gives `$1`=31 and `$2`=40.
- A script runs in a subshell, so its `exit` or `set -e` cannot end your
  session. `--inline` runs it in the session shell so that `cd` and `export`
  persist; then avoid `exit` and `set -e` (use `fn() { …; return 1; }`).
- `-t 2h` (or bare seconds, `-t 650`) sets the kill deadline: 10 minutes by
  default, at most 7 days (`usage` beyond). `timed_out: true` means the
  command hit it, and `rc` says how it was stopped: `143` its processes
  ended on SIGTERM, `137` one had to be killed, `130` only the shell itself
  was running (a builtin such as `read`) and was interrupted.
- The deadline ends the whole command line: nothing after the statement
  that was running is run (`sleep 30; echo after` never prints `after`), in
  a list, `&&`/`||`, a pipeline, a loop, a function, a subshell or a
  script. The command's processes get SIGTERM, 5 seconds of grace,
  SIGKILL; the session keeps its shell, its cwd and environment as the line
  left them. A job the line put in the background (`&`) is not stopped:
  `background_pids` names it. One exception: a line that sets its own
  `trap … INT` in the session shell goes on after the deadline, and the
  `error` says so. It cannot reach into a container runtime: give `podman
  run` its own `--rm` and an in-container `timeout`.
- `-y` answers any detected prompt with "yes". Do not combine it with a
  command that could ask for a destructive confirmation.
- A prompt is detected only when a process is proven to be reading its
  terminal (`waiting_input`, Linux). One the daemon's account cannot inspect
  (`sudo` or `su` asking for a password) is state `unknown` with a
  `state_reason`, and `-y` does not answer it. A readline-style prompt reads
  as `idle`.
- Background jobs: `exec` returns `background_pids`; gate on one with
  `hauntty wait -s <ref> --pid N`. Never `sleep; ssh ps`.
- `background_pids` lists the command's own `&` jobs. A job that
  double-forks (`( loop & ) &`, `setsid`, `nohup`) is not listed. Gate on
  its log: `hauntty wait -s <ref> --file job.log --match 'DONE|FAILED'`.
- `hauntty read -s <ref> --last` reads the session's most recent command.
  `read` returns the whole range asked for: the daemon answers in parts of
  at most 32 MiB and the client joins them.
- Only a single line longer than one part is cut; it ends with
  `… [N more bytes of this line not shown…]`. Ask for a window (`--offset`,
  `--limit`) instead of everything.

## Secrets

- A secret never goes in the command text. The text is recorded in the
  command's `cmdline` file, `session.log`, the PTY buffer and the corpus
  (`~/.hauntty/corpus.jsonl` on the host: one JSON line per command that
  ended, with `ended` when it ended without an exit code of its own).
- Pass it with `--stdin-file ./token.txt`. The payload reaches the process
  and is recorded nowhere; the result reports `stdin_bytes` only.
- The payload is one stream: the first reader in the command consumes all
  of it. In `cmd1 && cmd2`, cmd2 gets empty stdin. Read it once:
  `CRED=$(cat); cmd1 "$CRED" && cmd2 "$CRED"`.
- If the command prints the payload back, the daemon masks it to
  `[REDACTED]` in the recorded output (`redactions: N`): the whole payload
  from 4 bytes, and each line and the value of `KEY=VALUE` and
  `key: value` lines that is 6 bytes or longer. A short line of a longer
  payload (a PIN among other lines) is not masked. `--no-redact-stdin`
  turns that off.
- Output that may carry credentials of its own (an API answer with a
  password in a URL, `ps` of a unit started with `--api-key`) needs
  `--redact`. It masks URL `user:pass@`, `password=` / `token=` / `api_key=`
  / `secret=` parameters, `"password": "…"` JSON values, `--api-key` /
  `--password` flags, and credential headers (`Authorization:`,
  `Proxy-Authorization:`, `X-Api-Key:`, `X-Auth-Token:`), each within one
  line, and a private key in PEM armour, from its `BEGIN … PRIVATE KEY`
  line to its `END` line, over many lines or inside one (a JSON value). A
  key block with no `END` line masks the rest of that output. It does not
  mask a bare key with no label or armour around it. Do not print those.
- A masked command's output is not echoed to the PTY, and `peek` says it
  is withheld while the command runs. `read` refuses its stdout and stderr
  until the command has completed and the masks are written.
- Masking is pattern matching. It lowers the odds that a credential lands in
  a record; it does not make printing one safe.

## Files

- `hauntty push ./app.conf <ref>:/etc/app.conf` and `hauntty pull
  <ref>:/var/log/x.log ./x.log` move small files over the same channel. The
  write is atomic, and the client verifies the sha256 before it reports
  success.
- The cap is 16 MiB. Bigger things belong in scp or rsync.
- A relative remote path resolves against the session's working directory.
  Overwriting keeps the remote file's mode; `--mode 0755` sets one.
- `pull` reads only a regular file. `pull --sudo` reads a root-only file
  through passwordless `sudo -n`; the local copy is written `0600`. `-q`
  prints nothing on success.

## One command, many targets (`exec --each`)

- `hauntty exec --each X-node02,X-node03 --json "cmd"` runs the command
  concurrently in each named session and prints one object:
  `{"results":[…],"summary":{"targets","ok","failed"}}`. Session rows come
  in the order given.
- A row carries `target`, `via`, `session_name`, `rc`, `stdout_lines`,
  `stdout` (at most `--max-lines`, or the last `--tail N`),
  `stdout_truncated`, `stdout_ref` and `error_code`.
- Refs are session SIDs or names only. A host ref is refused
  (`host_ref_rejected`) before anything runs, because it would land in
  another agent's primary.
- A busy session fails alone (`session_busy`) unless `--queue`. `--script`
  and `--cwd` work.
- `--guests` also runs the command in every running guest whose agent
  allows exec, on each session's hypervisor: as root, under `/bin/sh`,
  stateless, with no stdin. Guests it could not run in are listed in
  `skipped` with the reason.
- `--vm-match 'qa-*'` sweeps only the guests whose domain name matches. It
  is resolved before anything runs: zero matches is `vm_match_no_match` and
  nothing runs anywhere. `all_running_guests` then means all matching
  running guests.
- `--guest-parallel N|auto` bounds the guests in flight per hypervisor. The
  summary and each `coverage` row report it (`guest_parallel`,
  `guest_parallel_min`, `throttled`).
- `--connect a,b --name X` in place of `--each` (on `exec`, `inventory`,
  `kernel` and `wait`): connect first, in the same call. It creates or
  reuses the sessions `X-a` and `X-b`, exactly as `hauntty connect a,b
  --name X` does, then runs as if `--each X-a,X-b` had been given. With
  `--once` the sessions this call created are closed when it ends, and a
  daemon it started is stopped unless another session uses it; `--name` is
  then optional.
- `--by-output` (one line per distinct whole output; the default from 3
  machines, 2 in the agent profile) or `--by-line` (one line per distinct output line, with the
  machines that printed it; `--common` adds the lines every machine
  printed). `--by-line` compares lines after masking a full timestamp
  (`<t>`) and a number in a process-id position (`<n>`): that is `--mask`,
  the default; `--no-mask` compares them as printed.
- Exit status: 0 when the command ran everywhere and succeeded; 1 when it
  failed (rc ≠ 0, or a timeout) on a machine it ran on; 3 when it succeeded
  wherever it ran but did not run everywhere — a target that could not be
  reached, or, with `--guests`, a running guest that was skipped
  (`summary.all_running_guests: false`). The by-output header states both
  counts (`failed=`, `unreachable=`, `skipped=`). A guest past `-t` ran
  the command (it is left running there): `failed=`, a line `timeout=1
  error=guest_deadline`, exit 1.
- A host without libvirt is coverage `{domains: 0, note}`, not a failure.
- Each machine's guests are swept once. Two of your sessions on one daemon,
  or on two daemons with the same `machine_id` and hostname, are merged into
  a coverage row `{hypervisor, session, covered_by}`. Daemons without a
  machine id are not merged.
- `warnings[]` names each hypervisor daemon that predates the guest-binary
  trust rule (below). Such a daemon runs guest binaries without it. The sweep
  proceeds; upgrade that daemon when its sessions allow.
- A target that failed in transport (EOF, reset, broken pipe, refused) is
  retried up to 2 more times, with pauses of at most 1.5 s in all. Every try
  shares the call's one `-t`; a retry never extends it. The row then carries
  `attempts: N`, and `summary.retried` counts it.
- A command is never sent twice. `exec --each` retries only before the
  command was sent. Once sent, a lost answer is reported (`exec_failed … may
  have started; not re-sent`, or `transport_lost`): check `list --last-cmd`
  or `wait --seq` before you re-run it.
- `kernel`, `inventory`, guest lists and `wait --until` only read, so they
  are retried at any point. A read query whose answer was lost after its ack
  is collected by seq, not re-run. `wait --until` rows say
  `transport_attempts`.
- An error the daemon answered is never retried. Do not hand-retry a row
  that shows `attempts: 3`: the transport to that host is down, so
  reconnect.
- **Where a fan-out runs — choose it with a flag:** `--each A,B` =
  the hosts; `--guests` = the hosts AND every running guest; `--guests
  --guests-only` = the guests, not the hosts; **`--on '<machines>'`** =
  exactly the machines an `inventory --ask` answer printed after `on:`
  (folded names and ranges accepted, and `hv1/web-*`: a pattern matched
  against that host's guests only; a host only if its own path is listed;
  a short host name that fits two hosts of the call is refused);
  **`--on-ask '<query>'`** = exactly the machines a SAVED census answers the
  query with (`--from FILE`, else the newest saved for these sessions;
  refused when older than `--max-age`, 15m, where `0` refuses every one —
  take the census first; with no `--each`, run through the sessions that
  took the newest census only when you took it);
  `--dry-run` prints the targets and stops. **A change meant for some guests
  goes out with `--on` / `--on-ask`: `--guests` alone also runs it on the
  hypervisors.** Every machine named is checked against the live guest list
  before anything runs; a machine named by NAME that is not a running,
  exec-capable guest or a host of these sessions stops the whole call
  (`target_not_runnable`), naming each with why and the `--on` list that can
  be run. A PATTERN runs in the guests it matches that can be run in; every
  other guest it matches is a `not_runnable` row with its reason, counted on
  its host's coverage line, so the verdict is not "covered" and the exit
  status is 3 (a pattern that matches only such guests runs nowhere).
  Machines the
  census could not read are never targets of `--on-ask`; the result names
  them (`not checked:`), and so must you. Same flags on `kernel` and `wait
  --until`.
- **The result of a fan-out over 3 or more machines (2 or more in the agent
  profile) is one line per distinct result** (no `--json`): `31/31 rc=0 out="inactive\ndisabled"   on:
  <machines>` — "did it land everywhere" is one line; unreachable machines
  and skipped guests have their own lines, first, and nothing is known about
  them. `--per-machine` prints each machine's output. `--json`: `results[]`
  (one row per machine, keyed `target`) and `groups[]` (per distinct result).
  **A row's `stdout` is an ARRAY of lines; `stdout_text` is the same lines as
  one string.**

## Waiting

- Do not sleep-poll, and do not write a client-side poll loop. `hauntty wait
  -s <ref>` blocks until `--seq N` (a command completes), `--pid N` (a
  background pid exits), `--file F` (a file exists) or `--file F --match RE`
  (a line matches). Its `-t` defaults to 10 minutes.
- `wait -s <ref> --until 'CMD' [--every 1s] [-t 60s] --json` retries CMD
  remotely, as one exec, until it exits 0. The result is `{met, attempts,
  elapsed_ms, last_rc, last_output}`.
- `--each A,B [--guests]` gates several targets at once. Exit status is 0
  only if all met. A running guest the loop could not run in counts as not
  met (`summary.skipped`).
- The condition is retried after a transport failure, so it must only read.
- `-s` defaults to `$HAUNTTY_SID`. `--each` takes SIDs or names only.

## Token discipline

- `exec` already counts: `stdout_lines` is the number of lines, and an
  output over the inline limit comes back as `stdout_ref`. If `stdout_lines`
  is 0, do not `read`; if it is large, narrow the command at the source
  (`| tail -N`, a filter inside the quoted remote command) instead of
  reading all of it. What hauntty itself prints is already bounded and
  grouped; a pipe after `hauntty …` only drops lines, the `unread` and
  `# cut:` lines among them.
- Filter on the remote host, not in your context. `hauntty peek -s <ref>
  -n 20` answers "is it progressing" without pulling the transcript: a
  command's output reaches the terminal only when it ends, so while it runs
  peek adds the last lines of its record, each marked `[stdout]` or
  `[stderr]` under `--- seq N is running … ---`. A prompt it printed
  without a newline is the last line of its stream; one a program writes
  to the terminal itself (sudo, ssh) is the terminal's last line. A
  `--stdin-file` or `--redact` command's output is withheld until it ends.
  `attach` streams the terminal only: it shows a command's output when the
  command ends.

## The census (`hauntty inventory`)

**Who is calling** (the profile; generated section below): hauntty takes an
agent harness for an agent (`AI_AGENT` / `CLAUDECODE`), a terminal for a
human, anything else for a script, which gets exactly the classic outputs.
`--profile` / `HAUNTTY_PROFILE` say so explicitly; an explicit format flag
(`--json`, `--raw`, `--flat`, …) always wins — in the agent profile the
budget still bounds `--flat` and `--per-machine`. An agent-profile output
ends with `next:` when there is a following step that keeps the scope of the
call that printed it (its targets, `--vm-match`, `--on`), and with none
otherwise; a `run`, `--once` and `--no-hints` print none. After an `ask` it
is a change by the handle of the first answer that names machines as
printed, never a `blind` or `vm` answer (nothing a change could run in):
none after answers that name no machine.
Whatever stdout is — a terminal, a pipe or a regular file — the output is
written to it once.

- **`--ask '[not] <kind> [<positional>…] [<key><op><value>…] [by <key>]'`**
  answers from the census in the words of a flat line — filter (`port
  tcp/5432`), join (`port user!=root ctr=`), count and threshold (`count
  ctr>=3`), absence (`not port tcp/22`), compare (`pkg curl
  version<8.5.0-2ubuntu10.6`, by dpkg / rpm rules), group (`ctr by image`),
  guests that are down (`vm state!=running`). The full grammar, the keys of
  every kind and the answer format are generated below (§8).
- **Never count machines by counting lines**: an unread machine still has a
  `machine` line (`censused=false`) and hosts and guests share the file
  (`--level guests`). **"Not read" is a third state, per machine and per
  part**: a machine on which a fact the question needs was not read (a
  `blind` line over its ports, containers, units or domains, or over a
  facet such as `containers/os` that the question reads), or that lacks a
  facet the census collected (no `kerr=`, no line for the asked package, no
  `health` line), is in an answer only when a line it did report matches,
  otherwise in neither side and named on `unread (<part>): …`; a blind line
  over `containers/os` alone leaves its containers counted; its `count`
  line leaves out the fields of a part that was not read; the digest says `<n> not read (<part>)` beside "none"; the
  class table gives it the value `(not read)`. A hypervisor whose guest list
  was denied is named `unread above:`.
- The census is saved by the call: the first line's `saved=` names the
  file, and there is no save flag.
- A question about ONE machine names it as the target (`hauntty ask
  <path> '<kind>' …`); in a saved file its lines all start `<path> `.
- `origin=` on a `port` line says what started the process that holds it,
  from its cgroup: `unit` (a system service), `user-unit` (a user's own
  systemd manager: rootless podman too), `container`, `socket` (systemd
  itself holds it: socket activation), `session` (a login session: started
  by hand) or `none`; absent when the holder was not read. A listener a
  unit did not start is the unexpected kind: `port origin!=unit by origin`
  lists them (an absent origin shows as `origin=""`, unread, not clean);
  `port origin=session`.
- Derived facts: a `port` line a running container of that machine
  publishes carries `ctr=<name>` (`owner=<user>` when not rootful) — its
  absence is "no container publishes this" where the machine read its
  containers (not when its `collected=` leaves them out); every machine that was read has
  a `count` line (`ctr= ctr.system= ctr.user= ctr.k8s= port.tcp= unit.failed=
  kerr= vm= ctr.restarted=`), and each by-fact level opens with `# <level> totals …`, its
  sums over the machines read (`not_read=<part>:<n>` names the machines a
  part of which was not read).
- Answers are named, and in the agent profile written as `ask v2`
  (contract §8.2; `inventory … --ask` opens with the census header
  instead, `# hauntty census ask v2 … complete=… saved=… reach=… asks=<n>
  lines=<n> bytes=<n>`, and the lines after it are the same):
  ```
  # hauntty ask v2 taken=… machines=<n> read=<n> unread=<n> source=collected|saved [age=…] [from=…] asks=<n> lines=<n> bytes=<n>
  [u1] unread 4, not checked (say so) — agent=absent: hv1/vm-009 hv2/vm-055; agent=no-exec: hv1/vm-014 hv2/vm-041
  # [a2] ctr by state   29 of 56 read [u1]
  [a2.1] 11 state=running   on: hv1/vm-{004,006,008,015,021,027} hv2/vm-{033,039,045,051,056}
  [a2.2] 18 state=exited,running   on: hv1/vm-{003,012,016,018,020,024,028,030} hv2/vm-{032,036,040,042,044,048,052,054,057,060}
  ```
  The machines not read are named once per call, by why, on `[u1]`
  (`[u2]` for answers whose differ; one label is one line, and machines
  above the level that were not read close it, `…; and unread above <n>,
  …`), and each question line names it; the
  question line says how many machines match, of how many read (`domains`
  for `vm`). A line is `<count> <fact>   on: <machines>`, the rarest
  first, every line printed: the count is machines; the fact is what the
  thing is (a container's name and `image=`; a port, its process, `user=`,
  `bind=`; a unit and `state=`; a package, `version=`, `status=`, `ctr=`)
  and every key your question names, on every line (an address included).
  `by <key>` writes `<key>=<value>` and the other keys you named, or — when
  you named none — the set of values a machine has (`state=exited,running`)
  when that is shorter: then every machine is on one line. A `blind` answer is grouped
  by cause; a machine not read at all is on `[u1]` only, never in its
  `of <read>`. `[a2.1]` names
  the first line as printed, `[a2]` the answer, `{{a2.u}}` its machines not
  read. Folded lists: `vm-{003,012}` = vm-003 vm-012, `{016-018}` a range,
  `hv1/amber-{heron,otter}` = hv1/amber-heron hv1/amber-otter. Over the
  output budget the lines with the most machines end `(names: --json)`:
  `--json` or `{{a2.2}}` has them. The lines with the fewest machines of
  the call keep theirs whatever the budget; a budget too small even for
  that says so in a `# note:` before the answers, and the lines past it are
  cut at the end (`# cut:`). A field a line leaves out (a container's
  scope, ports or owner; a listener's unit or container; a blind spot's
  detail): `--all` prints every field (the `ask v1` text: `N/M <kind>
  <fact>`, `total=<facts> on <machines>`, an `unread:` line under each
  answer), `--json` too, or name the key in the question.

Taking it:

- The census is your memory of the fleet. Take it once, with no view flag:
  `hauntty inventory --each X-node02,X-node03 --guests`
  (`--guests` = `--nest --via-agent`).
- From three machines the default view is by fact: one line per distinct
  fact, with the machines that state it. One or two machines print a tree.
  `--tree`, `--flat`, `--by-fact`, `--summary`, `--json` and `--diff` choose
  a view.
- Every census the client takes is saved:
  `~/.hauntty/census/<label>/<UTC>.json` and `.flat`, mode `0600`, the
  newest 50 per label. `--no-save` opts out. The header's `saved=` names the
  flat file.
- Answer later questions from that file with `--from F --ask '…'` (one
  machine: `hauntty ask <path> '<kind>' …`). Do not re-run the census, do
  not read its JSON, and do not probe again what a line states.
- Probe by hand only what a `blind` line names. No `blind` lines and
  `complete=true` mean nothing else of the kinds the census lists runs
  there. A kind or key with nothing near it (`hauntty ask --keys` lists
  them all) is a fact the census does not hold: the remedy is `hauntty run
  <the same targets> --read-only '<command>'`, one line per distinct output.
- `--each` takes session SIDs or names only (host refs are refused), takes
  the censuses in parallel and exits 1 if a target failed.
- A census lists guests, containers (docker, podman, Kubernetes pods, each
  with its restart count and policy, its last exit status, its addresses
  and networks), listening ports with process and systemd unit, and systemd
  units (running non-stock services, users' services, failed units).
- A census never starts, stops or restarts anything, not even by side
  effect: it does not connect to a runtime socket that only systemd listens
  on (socket activation would start the service); docker is then `absent`
  with that reason, podman is read with its CLI. It writes in two cases
  only: a staged binary on a host whose daemon is older (below), and a
  binary in a guest when you pass `--deploy`.
- `-t` sets the client deadline: 60 s by default, 5 minutes with guests, 10
  minutes with `--deploy`.

Reading it:

- Check `visibility.complete` before you conclude that nothing runs
  somewhere. `false` means the census was blind in places, and
  `visibility.blind_spots` says where.
- `sources` has the detail per area. `status: denied` means the census could
  not see, not that nothing runs.
- `access` is the vantage: `root`, and whether `sudo` was `ok`, `denied`,
  `absent` or `disabled`. `--no-sudo` never escalates.
- `absent` is an answer, not a blind spot: a docker CLI whose daemon is
  disabled (no socket, no dockerd) is `absent`.
- Rootless podman that cannot get a user namespace is read from its store
  on disk (`source: store+procfs`, no ports). Zero rows there means zero
  containers.
- NodePorts are in `k8s_services`, not `ports`: kube-proxy serves them with
  NAT rules and no listening socket. On a Kubernetes node the census lists
  every NodePort, LoadBalancer and externalIPs Service (area
  `k8s/services`; unreadable on a node is a blind spot).
- Kubernetes containers are read through `crictl`, then `kubectl`. A node
  nothing could read is a blind spot, never "0".
- Rootless containers carry an `owner`: two users can run a container of the
  same name.
- `machine_id` (and a guest's `uuid`) is the identity. Host names move and
  are reused.
- `--nest` embeds a guest's own census through a live session you
  connected to that guest, by its name or one of its addresses; a daemon
  that only reports the guest's name is not used. `--via-agent` goes through
  the qemu-guest-agent, with no session.
  `nested_via` says which, and `nest_note` why a guest was not reached.
- The JSON schema is in `docs/census.md`.

The line formats:

- The formats are a contract, version `v1`. `hauntty inventory --contract`
  prints the grammar, every line kind and field, and the guarantees. Read it
  once instead of exploring the output.
- Within `v1` the formats only grow: ignore what you do not know.
  `hauntty inventory --schema [census|by-fact|ask|by-class|agreements]`
  prints the JSON Schema of a `--json` output; `hauntty exec --schema` that
  of `exec --json`.
- `--flat` prints one line per entity, by machine path (`node03`,
  `node03/db01`). The kinds are `machine`, `vm`, `ctr`, `svc`, `port`,
  `unit`, `pkg`, `kerr`, `health`, `gpu`, `gpu-mig` and `blind`.
- Line 1 is `# hauntty census flat v1 … complete=<bool> saved=<path>`.
- The lines carry no pids and no uptimes, so an unchanged fleet diffs empty.
- By fact, a line is `N/M <kind> <fact>   on: <machines>`: N of the M
  machines of that level that were read state it. `except:` means all but
  these; no list means all. Hosts and guests are counted apart.
- By fact, `blind` lines come first, then the rarest facts. A machine's own
  addresses, host name and pids are not facts (`bind=any|lo|addr`).
- `field=*(n)` folds five or more facts that differ only in that field.
- Machine lists fold numbered siblings exactly: `node03/qa-{004,021}` is
  `node03/qa-004 node03/qa-021`. No name is elided; `--full-names` writes
  every path out.
- Two things are shortened, and `--all` lifts both. A level of one or two
  machines prints `blind` lines, flagged `health` and `gpu` lines and one
  `totals` line per machine. Of the facts every machine of a level shares,
  20 are printed.
- By fact is a view. Every guest is still visited, the saved census holds
  every line, `--diff` compares full records, and `--json` carries every
  fact.
- `--diff [FILE]` takes a census and prints what changed: `+ line`,
  `- line`, `~ <old line> => field: old → new`, then `-- N added, M removed,
  K changed`. `--json` gives `{added,removed,changed:[{key,from,to}],summary}`.
- The baseline is FILE, or the newest saved census of the same targets taken
  with the same depth flags, filter and facets (`reach=` in the flat
  header). With no baseline, this census becomes it.
- `--from FILE [--flat|--by-fact|--tree|--summary|--json]` renders a saved
  census offline, with no session and no probe.
- `--summary --json` gives one row per machine (`node02`, `node02/app01`):
  running containers by `runtime/scope[:owner]` (a rootless row always
  carries its owner), guests running and total, TCP ports, units, condensed
  blind spots; plus `totals`, `complete` and `blind_spots`. With `--each`
  the rows merge into one table.
- In a summary, Kubernetes containers count under `<runtime>/k8s` (pause
  containers apart), and a row with `censused: false` has counts that mean
  not seen.

Guests you cannot log into, in one call:

- `hauntty inventory --each A,B --guests --vm-match 'qa-*' --deploy --kernel --pkg openssl --unit metrics-agent.service --flat`
- `--vm-match G[,G]` lists and nests only the domains whose name matches a
  glob; `vms_filtered=<n>` counts the domains left out. The same flag scopes
  `guest ls`, `guest deploy` and `exec` / `kernel` / `wait --guests`.
- The filter is enforced by your own build, so an older daemon cannot widen
  it. Where an older daemon would have to take the census itself
  (`--no-staged`, a host ref, a daemon too old to stage through), the call
  is refused: `vm_match_unenforceable`.
- A glob that matches nothing is an error, `vm_match_no_match`, naming the
  globs and how many domains exist. A census that comes back without the
  filter's echo is discarded: `vm_match_not_applied`.
- By default a census runs a read-only script in a guest, as root, over the
  agent, and writes nothing. hauntty does not assume it owns the guest's
  image.
- Per guest the first tier that applies answers; `tier=` on the guest's
  machine line says which, and `--guest-tier T[,T]` restricts them.
  `guest-binary`: a trusted hauntty already there runs the same collectors
  as on a host.
- `shell-probe`, the default where there is none: one POSIX sh script over
  guest-exec, parsed on the hypervisor into the same census. What it could
  not read is a `blind` line naming `--deploy`. It does not descend:
  `--depth` needs the binary tier.
- `agent-info`: the agent refuses guest-exec, so only os, kernel, host name
  and addresses are read. The guest stays `censused=false` with its `blind`
  line.
- `--deploy` is optional, and it is the one write a census can make. Each
  in-scope running guest whose hauntty is absent or older gets this build at
  `/tmp/hauntty-agent` first (sha256-guarded, arch-checked) and is censused
  by it. The header says `deployed=<n>`.
- Without `--deploy`, a guest with an older hauntty is censused by that
  binary only when it can answer everything asked. When it would have to
  skip a facet, the script answers instead (`tier=shell-probe`), and the
  guest's `vm` line says so in `info=`: a note, not a blind line.
- Only `--guest-tier guest-binary` uses the older binary anyway; its `note=`
  names the facets it was not asked. A guest holding a newer release is left
  alone.
- Always present: `os= kernel= init= pkg=` on every machine line, `os= pkg=`
  on every running `ctr` line (the image's; `os=unknown` for scratch; not in
  a collection narrowed without `containers/os`, which a question about
  them never reads),
  `user=` on port lines, `enabled=` on unit lines, and `cur_mib=` on a vm
  line when the balloon holds less than `mem_mib`.
- Every `ctr` line carries what the runtime's inspect says, read with the
  list in one call per runtime scope: `restarts=<n>` (0 included),
  `restart=<no|always|on-failure|unless-stopped>`, `exit=<status>` on one
  that is not running and has run, `ip=` its addresses and `net=` its
  networks. When it started and finished is in `--json` only. Absent
  `restarts=` is "not read" (rows read from a store on disk, an older
  census, a `blind containers/state` line), and a question about these keys
  names such a machine `unread (containers/state)`; crictl's list gives
  `restarts=` alone.
- A crash loop in one look: `ctr restarts>0` (`count ctr.restarted>0` per
  machine; podman restarts at once and shows `running`, docker backs off
  and shows `restarting` with `exit=`); that it still grows is `hauntty
  changed`, one `restarts: a → b` line per container. Failed and stopped:
  `ctr state!=running exit!=0` (or `exit>0`); a number compared with `!=`
  needs one, so a container that never ran is not in it. Who holds an
  address: `ctr ip=<addr>` (written only while the container is up).
  Published on every address: `ctr bind=any` (computed from `ports=`,
  never written; `lo`, `addr` as on port lines). `bind=` is what is
  published now: absent on a container that is not running or paused,
  whose `ports=` is only its configured mapping. `net=` is configured and
  kept when it stops.
- `--kernel` adds `kerr=<n>` to each machine line: lines the kernel logged
  this boot at err or worse. It also prints at most 5 `kerr "<pattern>"
  count= prio=` group lines; `injected=1` marks what a process wrote to
  `/dev/kmsg`.
- `--pkg a,b` prints `pkg <name> version=<v> mgr=<dpkg|rpm|apk|pacman>` for
  exact names, with `status=absent` when not installed. It answers for the
  machine and for every running container, read out of the image without
  exec (`ctr=<name> scope=<runtime>/<scope>`; `status=unsupported` for an
  rpm image).
- `--unit x,y` prints that unit's line whatever it is doing:
  `state=active|inactive|failed|absent enabled=…`. It is the line that
  proves a fix.
- A unit or package question a machine cannot answer (OpenRC, no known
  package manager) is a `blind` line, never an empty answer.
- `--depth N` descends further with `--via-agent`: a guest that is itself a
  hypervisor reports its own guests. The filter travels with it, or the
  cascade stops.

Health and GPUs (`--health`):

- `--health` adds one `health` line per machine: `up= load= cpus=
  psi=<cpu>/<mem>/<io> mem_avail= swap= steal= flags=`. `psi=n/a` where the
  kernel exposes no PSI.
- Pressure flags, on PSI "some avg10": `psi-cpu` (> 25), `psi-mem` (> 5),
  `psi-io` (> 10). Other flags: `load-high` (load1 / CPUs > 2), `mem-low`
  (< 10 % available), `swap-used` (> 10 % of swap), `steal-high` (> 10 %).
  With none, `flags=ok`.
- GPUs are listed from the PCI bus, whatever driver holds the card: `gpu
  <pci> "<name>" placement=host|host+mig|vgpu|vm:<domain>|unbound driver= …
  flags=`. `reserved_for=` names shut-off domains configured with the card.
- On a hypervisor `--health` also puts on every `vm` line
  `guest_has_gpu=yes|no` and, with `yes`, `guest_gpu_type=` (the card's
  name, else `<vendor>:<device>`; a mediated device's type). They are read
  from the domain's definition, with no guest entered: a shut-off domain
  configured with a card is `yes`, and `state=` says whether it runs. A `vm`
  line without `guest_has_gpu=` was not read, which is never `no`: `ask 'vm
  guest_has_gpu=yes'` counts the domains read and names the rest as `unread
  (vms/gpu)`.
- Telemetry is on the line where the card can be read: on the host for
  `host`, `host+mig` and `vgpu`. For `placement=vm:<domain>` the host's line
  says `telemetry=in-guest` and has no `flags=`; the readings and the
  verdict are on the guest's own `gpu` line.
- Only a guest that holds a card is asked about GPUs. One that could not be
  read makes the host's line `telemetry=in-guest (not readable: <why>)`,
  with a `blind` line.
- GPU flags: `gpu-throttled` (thermal, power cap, hardware slowdown, power
  brake), `gpu-hot` (within 10 °C of slowdown), `gpu-capped` (limit below
  the card's default), `gpu-power-max` (draw > 95 % of the limit) and
  `gpu-ecc`.
- `util=n/a`: the driver reports no utilization (a card in MIG mode).
  Unknown, not idle; `--json` has no `util_gpu_pct` and says why in
  `util_note`.
- What a slice does not carry: a `gpu-mig` line has the instance's profile
  and memory only. Temperature, power, throttling and flags are the whole
  card's, on its `gpu` line, and `procs=` there names who computes on the
  whole card. Which instance a process runs in is only in `--json`
  (`info.processes[]`, whose instance ids match one entry of `info.mig[]`);
  where the driver withholds a MIG card's processes from an unprivileged
  daemon, `info.processes_note` says so. A card with `placement=unbound` has no
  readings at all.
- `gpu-clock-low` and `gpu-link-degraded` are raised only above 50 %
  utilization, never with `util=n/a`: an idle card sits at its lowest
  clocks and link speed by design. `reasons=` is the driver's raw mask; an
  idle card's reason bits are not a fault.
- The numbers on these lines are readings. `--diff` and `--by-fact` compare
  placement, driver and telemetry: a card that moved is a change, a
  temperature is not. Flags are facts in the by-fact view, but they move by
  themselves: `--diff` counts a flag change and leaves it out unless
  `--volatile`. Thresholds: `health_thresholds`
  in `--json`.

Fan-out pressure:

- `--guest-parallel N|auto` (env `HAUNTTY_GUEST_PARALLEL`) bounds the guests
  in flight per hypervisor on every guest fan-out. N is 1 to 128. `auto`,
  the default, is the hypervisor's CPU count clamped to 4–64. Leave it
  there: the guests share the hypervisor's cores, a command's work is CPU
  in them, and past about one guest per core a wider window only adds
  pressure; it does not finish sooner. A slow sweep is cut by a lighter
  command (one process per kind, not one per item), not by a wider window.
- A pressure guard samples the hypervisor's PSI each second. It halves the
  bound (floor 2) while cpu "some avg10" > 25 or memory > 5, and grows it
  back by one per quiet second.
- The guard watches CPU and memory pressure only, and it is off on a host
  with no PSI (`pressure_guard=off`). The header reports `guest_parallel=
  guest_parallel_min= throttled=<seconds>`.
- Do not wrap hauntty in `xargs -P`.

An older daemon:

- An older daemon does not limit the census. When the session's daemon is
  older than your client, `inventory` places your build at
  `/tmp/hauntty-staged-<uid>-<ver>-<sha8>` and runs its `inventory --self`
  as a command in your session: `via: "staged-binary"`. Nothing restarts.
- The staged file is sha256-guarded, never a symlink, never `/tmp/hauntty`,
  and reused when present.
- Staging needs a session you named (a SID or a name, confirmed by the
  daemon) on a daemon that refuses a second command on a busy session
  (`daemon_too_old` otherwise). The cross binary beside your client must be
  your client's own build; otherwise `stale_cross_binary` (run
  `make build-all`).
- When it cannot stage, the census falls back to the daemon's own and
  `staged.note` says why. `--no-staged` forces the daemon's census.
- A census taken by an older binary that lacks the units and Kubernetes
  collectors reports `units, kubernetes: not collected` as a blind spot.

## Kernel errors (`hauntty kernel`)

- `hauntty kernel --each X-node02,X-node03 --guests --json` prints one
  object for the hosts and every running guest. Per machine: `source`
  (journal first, dmesg as fallback), `ring_wrapped` and `groups`
  (normalized message, count, priority, first and last seen).
- `ring_wrapped` means the kernel ring buffer lost this boot's start. The
  journal counts are still complete.
- `userspace_injected: true` means a process wrote that line to `/dev/kmsg`
  (its facility is not `kern`). It is not a kernel event: say so, and do not
  report it as hardware.
- `summary.with_errors` counts only machines with real kernel lines. A log
  that could not be read is `unreachable`, never clean.
- Hosts run a staged binary in your session. A daemon too old to stage
  through makes that host unreachable (`daemon_too_old`).
- Guests run their own hauntty over the agent: only your build or a
  root-owned one, never a file a guest user could have planted. Otherwise
  the same query runs in sh and awk (`via: "guest-shell"`).
- Exit status is 1 if any machine was unreachable or, with `--guests`, a
  running guest was skipped.
- `-t` is per machine and defaults to 4 minutes. `--since 6h` and
  `--priority warning` change the window (default: this boot) and the
  threshold (default: `err`). `kernel --self` reads this machine.
- `-s` defaults to `$HAUNTTY_SID` and takes a SID or a name, not a host.

## Server hardware from the BMC (`hauntty bmc`)

**Experimental**: validated against one server's BMC; other vendors' Redfish may read differently.

- `hauntty bmc 192.0.2.16 --stdin-file F --pin sha256:<hex>` reads a
  server's BMC over Redfish: every part, sensor and firmware version, BIOS
  settings, secure boot, BMC accounts. GET only: nothing changes.
- The account: `--stdin-file F`, one line `user:password` (`-` = stdin).
- A self-signed BMC fails first with `bmc_tls_unverified` and its
  fingerprint: check it out of band, then `--pin` it. `--insecure` checks
  nothing and says so.
- `-s <session>` reads from that host (a staged run, the account on stdin).
- `blank=` = served as a placeholder, not a value. A resource not read is a
  `blind spot`; exit 1 unless it is a vendor (`/Oem/`) one the account may
  not read (a warning).
- Each read is saved (`~/.hauntty/bmc/`; `--no-save`); `-o F` writes it
  (0600): never a redirect. `--json`, `--all` (every body).
  `--max-resources` (4000) and `-t` (5m) bound one BMC.
- `hauntty ask` joins the newest saved report to the machine whose NIC MACs
  (or SMBIOS UUID) it names, never by name: kinds `bmc`, `hw <part> <name>`,
  `fw <component>` (`hw memory state=Absent`, `fw BIOS version<2.05`). A
  machine with none joined is `unread (bmc)`: read its BMC first. The
  answer is as old as the report (`bmc read_at=`).

## Other host state

- `hauntty health -s <ref> --json`: load, PSI pressure, memory and GPUs of
  one host. A GPU reading the driver did not give is absent, never 0; a
  card in MIG mode has no `util_gpu_pct` (`util_note` says why), and lists
  `mig[]` with instance ids that `processes[]` refer to.
- `hauntty logs <name|id> -s <ref> [--vm <dom>] [--tail N]` prints a
  container's last N lines (default 100). It is a bounded tail: there is no
  `--follow` and no `--since`.
- An ambiguous container ref is refused with every match listed. A miss
  names any blind spot that could be hiding the container.

## macOS hosts (darwin/arm64)

`connect` works against a Mac; it picks the binary from `uname -sm`. What
differs there:

- There is no `waiting_input`. macOS shows nothing of what a sleeping
  process is blocked in, so a command blocked on the terminal cannot be told
  from `sleep`. It is never reported
  as a prompt, `-y` never fires, and the command runs to its `-t` deadline.
  Feed input with `--stdin-file` or pass non-interactive flags.
- `running` against `idle` comes from CPU used between samples. The first
  sample of a CPU-bound command may read `idle`.
- `health` has no PSI (said in `warnings`) and no GPU section. Memory
  "available" is an approximation: free + speculative + file-backed.
- `inventory`: macOS can hide the system socket list from hauntty's
  processes. The census then lists only your own listeners and marks `ports`
  a blind spot.
- `machine_id` is the IOPlatformUUID. There are no libvirt or container
  collectors.

## Guests with no SSH (`hauntty guest`)

A libvirt guest running qemu-guest-agent is reachable through a
virtio-serial device, with no sshd, no guest credentials and no guest
networking, as long as you hold a session on its hypervisor.

- `-s` names a session on the hypervisor; `--vm` names the domain. There is
  no session inside the guest.
- Capability is not permission. This transport reaches any guest that runs
  an agent on a host you hold, including guests placed off limits. hauntty
  does not enforce those boundaries; you do.
- `hauntty guest ls -s <host>` lists the guests, which are reachable, and
  the RPCs each agent honours (RHEL-family images disable `guest-exec`). For
  each guest whose agent permits exec it runs `hostname; uname -m` inside.
- `guest ls` reports any hauntty found in a guest and its `trust`: `root` (a
  root-owned regular file, writable by no one else, on a path only root can
  write), `digest` (the daemon's own build) or `untrusted` (anything else,
  for example a user's file in `/tmp`).
- An untrusted binary is never run as root, not even for `version`. Trusted
  ones run from a size-capped private copy that is digested again.
- The trust rule lives in the daemon. Against a daemon that predates it,
  `guest ls` warns on stderr, `--via-agent` does not census its guests (a
  named blind spot), and `logs --vm` refuses (`daemon_lacks_guest_trust`).
- `hauntty guest exec -s <host> --vm <dom> --json "cmd"` runs one command as
  root in the guest. It is a reach, not a session: no directory or
  environment persists, and there is no seq, no stdin and no background-pid
  tracking.
- Output of `guest exec` is bounded inside the guest at 3 MiB − 64 KiB
  (stderr a quarter, 770,048 bytes; stdout the rest less 4 KiB, 2,306,048
  bytes; plain, each a 64th less: 2,270,016 and 758,016; `guest exec
  --help` states them), counted compressed where the guest has gzip
  (`"reply": "gzip"`), up to 4 MiB unpacked: a larger reply can make
  libvirt drop the guest's agent channel. Past the bound the output is cut,
  `truncated` is true, `cut` says how many bytes were written and returned,
  and `rc` stays the command's. For more, redirect to a file in the guest
  and `guest pull` it.
- `guest exec --json` failures are one JSON object, `error_code`
  `guest_deadline` (the command did not finish within `-t`: hauntty stopped
  waiting and sent nothing to stop it, so it may still run in the guest, as
  root), `guest_unpack_bound`, `guest_reply_too_large`,
  `guest_channel_broken` (libvirt's side; the owner restarts libvirtd,
  reboots the guest or restarts its agent), `guest_agent_unavailable`,
  `guest_no_bound` (not run) or `guest_reply_lost`.
- `guest push` and `guest pull` move small files. Guest paths must be
  absolute: a reach has no working directory.
- `hauntty guest deploy -s <host> --vm <dom>` places hauntty in a guest.
  Besides `guest push`, it is the only guest verb that writes. It is
  idempotent and sha256-guarded: a matching digest moves no bytes
  (`deployed: false`, `rc: 0`).
- A deploy lands in `/tmp/hauntty-agent` by default (`--dest` overrides),
  not in `connect`'s `/tmp/hauntty`: a root-owned file in a sticky `/tmp`
  would lock the session user out of it.
- With neither `--vm`, `--all` nor `--vm-match`, `guest deploy` refuses and
  lists the candidates. `--vm-match 'qa-*'` deploys to the matching running
  guests, one request per guest.
- A census inside guests runs a hauntty already there only when that
  binary is trusted. `/usr/local/bin/hauntty` is the path an image embeds,
  and a binary of this build wins over an older one.
- `hauntty inventory --self --json` takes the census in this process, with
  no daemon and no session. It is what a guest runs over the agent.

## Upgrades

- `connect` deploys a newer binary automatically, but a running daemon keeps
  executing the old code until it restarts. A restart ends every session on
  that host, so it never happens implicitly.
- `list` and `connect` flag a daemon whose version differs; `list` says it
  under that daemon's sessions, with the command for that host (`--sid
  <SID>` added for a daemon this client has no record of).
- `hauntty upgrade` prints the plan: which hosts are stale and every session
  each restart ends (name, cwd, primary, and any command running now).
  `hauntty upgrade --yes` executes; `--json` prints one object.
- A host named explicitly needs no local forward. Its daemon is found by
  asking the host and stopped through the remote CLI.
- A daemon with no ssh target recorded on this client is listed under the
  name it reports and is not upgraded (`unreachable`, `error_code:
  target_not_recorded`): name its target, `hauntty upgrade <user@host>`.
- A restart re-creates every session under its name, in its working
  directory, so another agent's `-s <name>` keeps working. A directory that
  no longer exists is reported (`cwd_restored: false`), and that session
  starts in its home directory.
- A restart does not keep environment variables, shell variables, functions,
  aliases, background jobs, history, SIDs or seq numbers. An unnamed session
  is listed in `sessions_not_restored`. Read `HAUNTTY_SID` again by name.
- A session running a command blocks the restart. `--yes` refuses that host
  (`status: refused`, `error_code: session_running`, exit 1) unless
  `--force`, which kills the command. The check is repeated right before
  the restart.
- For one host: `hauntty connect user@host --upgrade`, with the same
  rules.
- A restart keeps `--resident-inventory` on a daemon that was started with
  it (the result says `flags_carried`; `list -v` shows it on the daemon's
  line). `--resident-inventory` on `upgrade` or `connect --upgrade` starts
  the restarted daemon with it, `--resident-inventory=false` without it.
- You rarely need a restart. `inventory` and `kernel` bring this client's
  collectors to an older daemon through a staged binary. Never restart a
  daemon that carries other agents' sessions to get a newer census.
- `connect` to a fresh host needs the cross binary (`hauntty-linux-amd64`,
  …) beside the client. The error names it.

## The harness gate (`hauntty hook`)

`hauntty hook claude` answers an agent harness's hook events (PreToolUse
for a `Bash` command, SessionStart for a compaction or a clear).
It reads one JSON event on stdin and writes at most one answer on stdout: a
refusal with its reason, text added beside the command's result, or nothing.
It never rewrites the command, always exits 0, writes nothing on stderr and
contacts nothing. The settings that register it: `hauntty guide --full`.

- The command is split as a shell would (quotes, here-document bodies,
  comments, loops). Only a hauntty call is judged; one inside `$(…)`,
  backticks or `<(…)` is not.
- Refused, in this order, the whole line: the call under an
  output-condensing wrapper (`rtk`); its output into `jq` or
  `python -m json.tool` without `--json` on the call; into a text filter
  (`head`, `tail`, `cut`, `grep`, `egrep`, `fgrep`, `rg`, `awk`, `sed`, `wc`,
  `sort`, `uniq`, `less`, `more`, or a `python`, `perl`, `node`, `ruby`
  interpreter unless the call has `--json`); its standard output to a file
  (`>`, `>>`, `>|`, `&>`, `&>>`, `tee`; `/dev/null` and stderr alone are
  allowed, `fill -o` is an argument). Filters and files are allowed for
  `guide`, `version`, `completion`, `help`, any `--help`, and the verbs that
  print remote raw material: `logs`, `peek`, `read`, `attach`, `corpus`.
- The reason is three lines: the brief's rule as the brief words it,
  `refused:` and the pipeline as written, `run:` and the call alone.
- Noted, never refused, one line each: a local loop or `xargs` calling
  hauntty once per item; a `run` or `exec` whose remote command loops; an
  `ask` on targets the same caller asked within 15 minutes.
- A session's first hauntty call gets the brief (what `hauntty --profile
  agent guide` prints, the site addendum included) once, after the reason
  when it is refused; a first `hauntty guide` gets nothing added. A delivery
  writes the guide's read stamp, as printing the guide does. A compaction or
  a clear forgets the delivery.
- It fails open: unreadable stdin (or over 1 MiB), a line it cannot split,
  an unwritable state directory, an internal error give no answer. Without
  a `session_id` it still refuses and notes, but delivers no brief.
- State, under `~/.hauntty`: `gate/<digest>.brief`, one empty record per
  session given the brief (`hauntty clean` removes those older than 7 days),
  and `gate.jsonl` (0600), one row per answer or failure with `ts`,
  `caller`, `harness`, `event`, `action` (`refused`, `noted`, `brief`,
  `forgot`, `error`), `rule` and, for an error, `detail`. No row holds the
  command, its arguments or a target.
- `hauntty hook claude --print-settings` prints the stanza that registers
  it; hauntty never writes a harness's configuration. The gate is a
  convenience, not a security boundary.

## Site-local rules (`guide.local.md`)

A site adds its own rules (where to report a problem, which hosts are off
limits, where its checkout and notes live) without building another binary.

- When `~/.hauntty/guide.local.md` exists on the machine the client runs on,
  `hauntty guide`, `--contract` and `--full` print it after the guide, under
  the heading `# Site-local addendum (not part of hauntty)`, which names the
  file.
- Text under that heading is the site's, not hauntty's. It cannot change
  what the binary does.
- The file is accepted only as a regular file (not a symlink) owned by the
  calling account, not writable by group or others, of at most 16 KiB. A
  larger one is ignored whole, never cut.
- A file that is there and is not accepted is named on stderr with the
  reason (`hauntty guide: ignoring <path>: …`); stdout is then the guide
  alone. Without the file, the output is exactly the embedded guide.
- It is read on the client only. A host you `connect` to has the guide but
  not your addendum.
- Printing a guide is not free of side effects: it writes the time to
  `~/.hauntty/guide-read`, and for an hour after, no command's `next:`
  offers the guide.

## Reporting what you found

After substantial use, report what worked, where the friction was, what you
misread and what you measured, scoped to what you ran. Write it for the
person you work for, with host names and anything private removed. A site
that collects reports elsewhere says where in `guide.local.md`.
