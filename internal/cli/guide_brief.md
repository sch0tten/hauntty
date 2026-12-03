hauntty: answers about a fleet, and commands on it. Name the machines and
the request: hauntty finds the route, resolves the targets to machines
before anything runs, and names every machine it could not read, and why.
Targets: `web01` · `hv1/vm-014` · `hv1/vm-{001-050}` · `hv1/*` · `hv1/web-*` · `{{a3}}` · `{{a3.2}}` · `{{c1}}`.

THE FLOW
1. Ask, every question in one call:
   `hauntty ask 'hv1/*' 'hv2/*' 'unit x.service state=active' 'count ctr>=3'`
   One question, no follow-up: add `--once` (nothing saved, sessions closed).
2. What no query says, run it (many machines: one line per output, 20 s
   each unless `-t`): `hauntty run 'hv1/web-*' --read-only 'ss -ltnp'`
   (`--dry-run`: where, not run)
3. A change, on exactly the machines an answer named, with its proof:
   `hauntty run '{{a1}}' --change 'systemctl disable --now x' --verify`
   (after a run without `--read-only`, earlier censuses are not reused)
4. The report, by reference: a template with `{{a1}}`, `{{a1.md}}`,
   `{{a1.u}}`, `{{c1.proof}}`, `{{ask: not port tcp/22}}`, then
   `hauntty fill 'hv1/*' 'hv2/*' report.tpl -o report.md`
5. Later, what changed since your first look: `hauntty changed 'hv1/*' 'hv2/*'`

QUESTION → QUERY  `[not] <kind> [<name>…] [<key><op><value>…] [by <key>]`
- has X: `port tcp/5432` · `unit state=failed` · `ctr image=*redis* bind=any`
- X but not Y: `port user!=root ctr=` (`ctr=`: no container publishes it)
- N or more each: `count ctr>=3` · `count ctr.restarted>0`
- does not have X: `not port tcp/22`
- version below V: `pkg curl version<8.5.0-2ubuntu10.6`
- how many per value: `ctr by image` · `port origin!=unit by origin`
- VMs that are down: `vm state!=running`
Kinds and their keys: `hauntty ask --keys` (about 1 KiB, no target).
Ops: = != < <= > >=. Reading an answer:
  [u1] unread 2, not checked (say so) — agent=absent: hv1/vm-{004,009}
  # [a1] ctr by scope   11 of 29 read [u1]
  [a1.1] 2 scope=podman/user:appsvc   on: hv1/vm-{006,011}
= of the 29 machines read, 11 run containers, 2 rootless (rarest line
first); `[u1]` names the 2 not read, and why. `{{a1.1}}` is those 2 as a
target, `{{a1}}` all 11, for 15m (then ask again). `vm-{006,011}` =
vm-006 vm-011; `{003-005}` a range; `on: [S3]` = the machines of the line
that defines [S3].

RULES
- NEVER CUT OR FILTER hauntty OUTPUT (`| cut`, `| head`, `| grep -v`): it is bounded already; ask a narrower question.
- NEVER REDIRECT hauntty OUTPUT TO A FILE: it is bounded (24 KiB); print it.
- NEVER WRITE A PARSER (python, awk, jq) OVER A CENSUS: `hauntty ask` it.
- DO NOT PARSE JSON UNLESS YOU ASKED FOR IT: output is lines (one host's run opens with `rc=`).
- ALWAYS PUT EVERY QUESTION IN ONE `hauntty ask`: a follow-up never needs a new sweep.
- ALWAYS ASSUME A FACT THAT IS NOT IN `hauntty ask --keys` IS NOT IN THE CENSUS: go to `hauntty run`, do not search the guide.
- NEVER LOOP ONE COMMAND PER ITEM INSIDE A GUEST: one call per kind (`podman inspect` on all ids, one `systemctl`).
- NEVER COUNT AN UNREAD OR SHUT-OFF MACHINE AS CLEAN: copy the `[u1]` line.
- ALWAYS SEND A CHANGE WITH A HANDLE AND `--verify` (step 3): `{{a1}}` is what the answer named.
- ALWAYS WRITE THE REPORT WITH `hauntty fill`: machine lists come from `{{a3}}`, never from typing.
- NEVER PUT A SECRET IN A COMMAND: pass it with `--stdin-file F` (never recorded).

`next:`, when printed, is the following step on the same machines.
More: `hauntty guide --contract` (a rule's reason) · `hauntty <verb> --help`.
