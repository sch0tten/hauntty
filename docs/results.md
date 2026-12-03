# Measured results

The comparative figures this repository gives, how they were measured and
where they stop. There is one current result, a 400-VM audit measured on the
0.11.4 release candidate. Earlier studies are listed after it, each with what
made it different; none is pooled with it. What has run against real
systems, without figures, is in [validation.md](validation.md).

## The 400-VM audit

The question measured: does the same AI agent, with the same model, audit a
fleet of virtual machines at a lower cost and in less time through hauntty
than with plain SSH, and does it answer as well?

![Two panels of horizontal bars, the same model on the same 400-VM audit, 3 runs per arm. Model cost per run: plain SSH $2.04 (runs $1.69, $2.35, $2.09), hauntty $1.25 (runs $1.36, $1.14, $1.25), 39% lower. Elapsed time per run: plain SSH 623 s (runs 530, 834, 506 s), hauntty 374 s (runs 351, 361, 410 s), 40% lower.](assets/audit-400.svg)

### Conditions

- **Fleet.** Lab-controlled: 400 guest VMs under QEMU/KVM on two libvirt
  hypervisors, 300 on one and 100 on the other, every guest Ubuntu 24.04 with
  qemu-guest-agent and podman, and no SSH key or password of any kind in any
  guest. Some guests ran stacks of containers (web servers, proxies, caches,
  databases, queues, workers) with findings planted for the audit to find:
  services published on every address, outdated images, exited and
  crash-looping containers, a proxy whose backend did not exist. On purpose,
  a few guests were shut off, a few had command execution blocked in their
  agent and a few had the agent stopped. One hypervisor's GPU was split into
  MIG instances held by containers on that host.
- **Task.** One audit: six read-only questions about the guests' containers
  and the hypervisor's GPU, one bounded change on the guests that needed it,
  with proof, a report of what changed, and a list of what could not be
  checked. 86 scored items.
- **Arms.** The same model drove both, in the same minimal agent session
  (the same fixed context and the same built-in tools). One arm had plain
  SSH to the two hypervisors, from which it reached the guests the same way
  hauntty does: through libvirt and each guest's agent. The other had
  hauntty. Three runs per arm, the arms alternating. Before every run the
  planted states were restored and the fleet was checked against its
  baseline; the answer key was not on the hosts.
- **Build.** The client was the 0.11.4 release candidate. One hypervisor ran
  its daemon; the other ran an older daemon, through which the client staged
  its own build for each question ([ADR-0005](adr/0005-staged-binaries.md)).
  The tagged 0.11.4 differs from the candidate by fixes to text that agents
  read.
- **Scoring.** Automatic, against the fleet's state read before and after
  each run, then audited by hand by the maintainer: not blind. One hauntty
  answer that was right in words the scorer did not know was given its
  point on audit; the scorer now applies that rule itself.
- **Measures.** Cost is the model spend of the whole agent session. Elapsed
  time is the whole session, the model's thinking included, not tool
  latency. Tokens processed is the input of every model call, summed over
  the session; tokens written is the model's output.

### Result

Mean of three runs per arm:

| Per run | plain SSH | hauntty | Difference |
|---|---|---|---|
| Model cost | $2.04 | $1.25 | −39% |
| Elapsed time | 623 s | 374 s | −40% |
| Tool calls | 40.3 | 21.7 | −46% |
| Tokens processed | 2.53M | 1.11M | −56% |
| Tokens written | 37.9k | 23.6k | −38% |
| Items correct, of 86 | 85, 86, 85 | 86, 86, 86 | comparable |

Every run, in the order they ran:

| Run | Items correct | Cost | Elapsed | Tool calls | Tokens processed | Tokens written |
|---|---|---|---|---|---|---|
| plain SSH, 1 | 85 | $1.69 | 530 s | 41 | 2.18M | 31.6k |
| hauntty, 1 | 86 | $1.36 | 351 s | 22 | 1.28M | 23.4k |
| plain SSH, 2 | 86 | $2.35 | 834 s | 45 | 2.99M | 45.2k |
| hauntty, 2 | 86 | $1.14 | 361 s | 21 | 0.98M | 21.7k |
| plain SSH, 3 | 85 | $2.09 | 506 s | 35 | 2.41M | 36.9k |
| hauntty, 3 | 86 | $1.25 | 410 s | 22 | 1.07M | 25.5k |

On these five measures (cost, elapsed time, tool calls, tokens processed,
tokens written) every hauntty run was below every SSH run, and on no others:
on the amount of tool output read and on the peak context the arms overlap.
With three runs per arm the exact permutation test cannot give less than
p = 0.10, and each of the five gives that floor: the direction held in every
run, and the size of the difference is not pinned down.

The two points the SSH arm lost were real: one run missed the proxy whose
backend did not exist, another named a readable guest as unreadable. Every
hauntty run named each guest it could not read, with the reason.

### Where the difference came from

Both arms reached the fleet about as often. The SSH agents spent their other
calls on local work: they collected raw output into files, then wrote and
ran their own parsers over it, again after the change. The hauntty agents
asked for answers: grouped lines, each machine named once, the unread ones
named with the reason. The saving is the collecting and parsing the agent
did not have to write, read back and correct.

### Limits

- **Lab-controlled, one task, one model, three runs per arm.** A fleet of
  throwaway guests with planted findings, one Linux distribution, one
  container runtime, idle guests.
- **Tuned on this task.** The changes in the release candidate were chosen
  from what agents did on this same task the day before (next section).
  This is a result on the task the build was tuned on.
- **One of the two hypervisors ran an older daemon**, so the result is for
  that mixed fleet.
- **The SSH arm moved between days**: $1.64 per run the day before, $2.04 on
  the day. Part of the gap is that variation.
- **What was not measured on this build**: other models, cheaper models,
  other tasks, configuration-management tools, a fleet other than this one.
- **One run's elapsed time** (plain SSH, 2) was recorded wrongly by the
  runner and was taken from the first and last timestamps of its session
  record; its cost, tokens and calls were not affected.
- **What the census did not answer**, so every hauntty run scripted it with
  `run`: what a reverse proxy's configuration points at, the software
  version inside a container, and which container holds which GPU slice.

### The day before: a tie, and what changed

The same task, with the same model on the same fleet, ran the day before
against the previous development build. hauntty did not lead: $1.67 per run
against $1.64 over plain SSH. That series was stopped before it finished and
is context, not a result. What the agents did in it became the work list
for the release candidate. One example of the loop, behaviour to change to
measurement:

- **Seen.** In every hauntty run the agent opened the long contract
  (`hauntty guide --contract`) to look for a fact that the census does not
  hold.
- **Changed.** `hauntty ask --keys` prints, in about 1 KiB, every kind and
  key a question can name; a refused key names the nearest one, or says the
  fact is not in the census and to use `run`; the brief tells the agent to
  read the card.
- **Measured again.** On the day of the result above the long contract was
  opened in 0 of 3 runs and the keys card read in 3 of 3.

Not everything moved. In every run of the day, the agent still ran one
command per item inside a guest and asked more than one fresh `ask`; a rule
an agent ignores is not yet a mechanism.

## Earlier studies

Different builds, fleets and tasks. Each is listed for what it is and is not
combined with the 400-VM audit.

| When | What | Result against plain SSH, same model | Why it is not comparable |
|---|---|---|---|
| Before 0.11.4 | 250 guests, uniform fleet, three tasks, an earlier development build | cost −58%, tool calls −42%, tokens processed −60% | another build, fleet and task family; on the harder, mixed 400-VM task that build tied (above) |

## Not published

The task's wording, the prompts, the scoring rules, the runner and the
sessions' records are not part of this repository: they describe the lab,
and they are what a build could be tuned against. Everything a reader needs
to judge the figures above, the conditions and the limits, is here.
