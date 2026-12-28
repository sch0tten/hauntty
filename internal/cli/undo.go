package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/spf13/cobra"
)

// `hauntty undo '{{cN}}'` (or the change's id): a roll-out of `hauntty
// ensure` taken back from its change record (changes.go). Plan by default:
// what it would restore, where. With --yes, on each machine the record says
// may differ from what was found there: every file it wrote and the state
// its command changed are read first, and only when all of them are as the
// change left them is anything restored; then the files' previous bytes (a
// file that was absent is removed), the undo command with the state captured
// before the change on its stdin, validate before reload; and the machine is
// compared with what was found. Only a machine that is the same is undone.

type undoOptions struct {
	ens     *ensureOptions
	yes     bool
	again   bool
	maxFail int
	json    bool
}

func newUndoCmd(o *undoOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "undo ('{{cN}}' | <change id>)",
		Short: "Take a roll-out of hauntty ensure back, from its record: a plan by default, --yes does it (experimental)",
		Long: `Take back a change hauntty ensure rolled out, from its proof [cN] or the
change's id (ensure prints both): the previous bytes, owner, group and mode of
every file it wrote (a file that was absent is removed), the undo command with
the state captured before the change, validate before reload, and the
comparison with what was found: only a machine that is the same is reported
undone. Of an apply with no capture, the check is all there is to go by.

Experimental: run on one site's lab machines (docs/validation.md says what
ran); other systems may behave differently.

Everything is compared before anything is restored: on a machine where a file
or the captured state is no longer as the change left it, nothing is touched,
and it is reported with what changed. The exception is a machine where the
state the change left was not recorded (the apply failed or its end was not
seen, or an earlier undo failed): an edit of that state made since cannot be
detected and is overwritten. The plan names those machines, and so does the
result. A change's reload is always sent again after its files or its apply
were taken back: the service may have read the change since.

  hauntty undo '{{c2}}'          what it would do, where: nothing is changed
  hauntty undo '{{c2}}' --yes    do it; the result is a proof of its own
  hauntty undo 20260102-150405-a1b2c3 --yes   the same change, by its id

The record is in ~/.hauntty/changes/<change id>, written before each machine
was touched: any session of this account may undo, also after the client that
made the change died. The machines are the ones the record says may differ
from what was found there (changed, not verified, in progress when the client
ended, or failed and not put back). The first one goes alone, then waves; the
first failure stops the next wave (--max-fail N; here it counts every machine).

A machine that was unknown once and is undone is compared again by every undo,
by the plan too, because what was sent there may land late. One that differs
is reported and not touched: the late command may have landed, or somebody
changed it since (the same change, made again on purpose, looks the same).
--again takes such a machine back once more ("undone again").`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o.ens.fo.flags = cmd.Flags()
			return o.run(args[0])
		},
	}
	fs := cmd.Flags()
	fs.BoolVar(&o.yes, "yes", false, "Do it (without it, undo only says what it would do)")
	fs.BoolVar(&o.again, "again", false, "Also take back a machine that is undone, was unknown once, and differs now from what was found")
	fs.IntVar(&o.maxFail, "max-fail", 0, "With --yes: how many machines may fail before no further wave starts")
	fs.BoolVar(&o.json, "json", false, "One JSON object")
	fs.DurationVarP(&o.ens.timeout, "timeout", "t", 0, "Deadline of each step on each machine (default: the change spec's timeout, else 2m)")
	o.ens.fo.scope.bindParallel(fs)
	return cmd
}

var undoCmd = newUndoCmd(&undoOptions{ens: &ensureOptions{fo: &frontOptions{}}})

func init() {
	rootCmd.AddCommand(undoCmd)
}

// changeRef is a change as a command names it: {{cN}}, or its id.
func changeRef(name string) string {
	if changeIDRE.MatchString(name) {
		return name
	}
	return "{{" + name + "}}"
}

// changeOf is the id of the change an argument names. A proof's name is
// looked up in the handles, whoever's it is; when they do not have it (it
// expired, or they cannot be read), in the change records themselves.
func changeOf(arg string) (string, error) {
	usage := func(format string, a ...any) error {
		return &codedError{Code: "usage", Msg: fmt.Sprintf(format, a...)}
	}
	arg = strings.TrimSpace(arg)
	if changeIDRE.MatchString(arg) {
		return arg, nil
	}
	m := changeTargetRE.FindStringSubmatch(arg)
	if m == nil || m[2] != "" {
		return "", usage("%q: undo takes a proof of hauntty ensure, '{{cN}}', or a change id", arg)
	}
	h := m[1]
	if rec, ok := findHandle(h); ok {
		switch {
		case rec.Change == nil || rec.Change.Converge == nil:
			return "", usage("{{%s}} is not a roll-out of hauntty ensure: only a change ensure made has the record an undo needs (run --change has none)", h)
		case rec.Change.Converge.UndoOf != "":
			return "", usage("{{%s}} is itself an undo (of %s): roll the change out again with ensure instead", h, changeRef(rec.Change.Converge.UndoOf))
		case !changeIDRE.MatchString(rec.Change.Converge.Change):
			return "", &codedError{Code: "undo_missing", Msg: fmt.Sprintf("the proof {{%s}} names no change record: it cannot be taken back from one", h)}
		}
		return rec.Change.Converge.Change, nil
	}
	ids, err := changesNamed(h)
	switch {
	case err != nil:
		return "", &codedError{Code: "undo_missing", Msg: fmt.Sprintf("the change records cannot be read (%s): {{%s}} cannot be taken back from one", oneLineErr(err), h)}
	case len(ids) > 1:
		return "", usage("{{%s}} names %d changes (its numbering started again), and the handles do not say which: name the change by its id: %s", h, len(ids), strings.Join(ids, " "))
	case len(ids) == 1:
		return ids[0], nil
	}
	if _, err := readHandleStore(handleStorePath()); errors.As(err, new(*handlesCorruptError)) {
		return "", usage("undo {{%s}}: %v; and no change record has that name", h, err)
	}
	return "", usage("undo {{%s}}: no such handle (hauntty inventory --handles lists yours), and no change record has that name", h)
}

func (o *undoOptions) run(arg string) error {
	if err := o.ens.checkTimeout(); err != nil {
		return err
	}
	id, err := changeOf(arg)
	if err != nil {
		return err
	}
	cs, us, err := openChange(id)
	if err != nil {
		return err
	}
	defer cs.close()
	spec := cs.Change
	ref := changeRef(firstNonEmpty(cs.Handle, cs.ID))
	byMachine := map[string]*machineUndo{}
	machines := cs.undoable()
	for _, u := range us {
		byMachine[u.Machine] = u
	}
	switch {
	case len(us) == 0:
		return &codedError{Code: "no_targets", Msg: fmt.Sprintf("%s changed no machine: there is nothing to undo", ref)}
	case len(machines) == 0:
		return &codedError{Code: "no_targets", Msg: fmt.Sprintf("%s is undone on every machine it touched: there is nothing left to undo", ref)}
	}
	ens := o.ens
	conv := newConverger(spec, ens.timeout)
	conv.again, conv.change = o.again, cs.ID
	if !o.yes {
		seen := o.look(conv, cs, byMachine)
		o.printPlan(cs, ref, machines, byMachine, seen)
		for _, p := range seen {
			if p.Outcome == "unread" {
				return &ExitError{Code: 3, Silent: true}
			}
		}
		return nil
	}
	ens.maxFail, ens.json = o.maxFail, o.json
	rs, ms, gone, err := ens.resolveThere(undoSelection(cs, machines, byMachine), machines)
	if err != nil {
		return err
	}
	markChanged(rs.refs())
	conv.keep = cs.keep
	stop := newStopper(cs)
	defer stop.close()
	proofs := map[string]machineProof{}
	for _, x := range machines {
		proofs[x] = machineProof{Machine: x, Outcome: "unread", Why: firstNonEmpty(gone[x], rs.why(x), "not reached")}
	}
	wave := ens.window()
	w := &waveRun{alone: 1, size: wave, maxFail: o.maxFail, stop: stop, proofs: proofs,
		// One that cannot be reached now, or was undone before and differs, does
		// not keep the others changed.
		good: func(p machineProof) bool {
			return p.Outcome == undone || p.Outcome == "already" || p.Outcome == "unread" || p.Outcome == "unverified"
		}}
	w.do = func(batch []*ensureMachine) {
		rr := eachMachine(batch, wave, func(mm *ensureMachine) machineProof {
			p := machineProof{Machine: mm.Path, Started: stamp(time.Now()), Route: conv.route(mm)}
			if why := stop.stopped(); why != "" {
				return machineProof{Machine: mm.Path, Outcome: "not-started", Why: why}
			}
			if why := unreachable(rs, spec, mm); why != "" {
				p.Outcome, p.Why = "unread", why
				return p
			}
			conv.undoLater(mm, &p, byMachine[mm.Path])
			p.Ended = stamp(time.Now())
			return p
		})
		for k, mm := range batch {
			proofs[mm.Path] = rr[k]
		}
	}
	w.run(ms)
	var all []machineProof
	for _, x := range machines {
		all = append(all, proofs[x])
	}
	of := firstNonEmpty(cs.Handle, cs.ID)
	ncr := &convergeRecord{Change: cs.ID, Spec: cs.Spec, Targets: cs.Targets, Name: spec.Name, UndoOf: of, NotShown: spec.NotShown, Machines: all}
	head := fmt.Sprintf("# proof: undo of [%s] ensure %s spec=%s   on %d machine(s)", of, spec.Name, shortDigest(cs.Spec), len(machines))
	return ens.finishProof(rs, spec, ncr, head, w, cs)
}

// undoSelection names a change's machines for resolveMachines, by the targets
// that reached their hosts.
func undoSelection(cs *changeStore, machines []string, byMachine map[string]*machineUndo) handleRecord {
	sel := handleRecord{Hosts: cs.Hosts, Plan: &ensurePlan{Machines: map[string]planMachine{}}}
	for _, x := range machines {
		sel.Plan.Machines[x] = planMachine{Native: byMachine[x].Native}
	}
	return sel
}

// unreachable is why nothing can be read or run on a machine ("" = it can).
func unreachable(rs *resolved, spec *ensureSpec, m *ensureMachine) string {
	why := rs.why(m.Path)
	if strings.Contains(why, "guest-exec is disabled") && !spec.needsCommands(m.native) {
		return ""
	}
	return why
}

// look reads, for the plan, the machines that are undone and were unknown
// once: how each compares with what was found there. With none, nothing is
// contacted.
func (o *undoOptions) look(conv *converger, cs *changeStore, byMachine map[string]*machineUndo) map[string]machineProof {
	late := cs.landLater()
	if len(late) == 0 {
		return nil
	}
	seen := map[string]machineProof{}
	rs, ms, gone, err := o.ens.resolveThere(undoSelection(cs, late, byMachine), late)
	for _, x := range late {
		why := gone[x]
		if err != nil {
			why = oneLine(oneLineErr(err), 240)
		} else if why == "" {
			why = rs.why(x)
		}
		seen[x] = machineProof{Machine: x, Outcome: "unread", Why: firstNonEmpty(why, "not reached")}
	}
	for _, p := range eachMachine(ms, o.ens.window(), func(m *ensureMachine) machineProof {
		p := machineProof{Machine: m.Path}
		if why := unreachable(rs, cs.Change, m); why != "" {
			p.Outcome, p.Why = "unread", why
			return p
		}
		if conv.lookAgain(m, &p, byMachine[m.Path]) && conv.again {
			p.Undo = differsAgain + "; it would be taken back again"
		}
		return p
	}) {
		seen[p.Machine] = p
	}
	return seen
}

// printPlan says what the undo would do, and where. seen is what look found.
func (o *undoOptions) printPlan(cs *changeStore, ref string, machines []string, byMachine map[string]*machineUndo, seen map[string]machineProof) {
	spec := cs.Change
	// The machines something would be restored on.
	var due []string
	for _, x := range machines {
		if p, ok := seen[x]; !ok || o.again && p.Outcome == "unverified" {
			due = append(due, x)
		}
	}
	fmt.Printf("# hauntty undo %s: %s spec=%s on %d machine(s): %s — nothing was changed\n", ref, spec.Name, shortDigest(cs.Spec), len(machines), strings.Join(census.CompressMachines(machines), " "))
	if cs.Kind == kindRehearsal {
		fmt.Println("# it was a rehearsal")
	}
	// The ones that did not end changed and verified, by how they stand.
	stand := map[string][]string{}
	var order []string
	for _, x := range machines {
		st := byMachine[x].Status
		if st == machineChanged {
			continue
		}
		if stand[st] == nil {
			order = append(order, st)
		}
		stand[st] = append(stand[st], x)
	}
	slices.Sort(order)
	for _, st := range order {
		fmt.Printf("# %s: %s\n", statusText(st), strings.Join(census.CompressMachines(stand[st]), " "))
	}
	// How the ones that are undone compare now.
	found := map[string][]string{}
	order = nil
	for _, x := range machines {
		p, ok := seen[x]
		if !ok {
			continue
		}
		text := outcomeText(p)
		if p.Why != "" {
			text += " reason=" + census.FlatQuote(census.FlatNote(p.Why))
		}
		if found[text] == nil {
			order = append(order, text)
		}
		found[text] = append(found[text], x)
	}
	for _, text := range order {
		fmt.Printf("# %s: %s\n", text, strings.Join(census.CompressMachines(found[text]), " "))
	}
	if len(due) == 0 {
		fmt.Println("nothing would be restored on any machine")
		return
	}
	var unseen []string
	for _, x := range due {
		if spec.uncompared(byMachine[x]) {
			unseen = append(unseen, x)
		}
	}
	if len(unseen) > 0 {
		fmt.Printf("# the state the change left was not recorded, so an edit made since cannot be detected and would be overwritten: %s\n", strings.Join(census.CompressMachines(unseen), " "))
	}
	for _, f := range spec.Files {
		fmt.Printf("would restore %s to its previous bytes, owner, group and mode (removed where it was absent), when everything the change wrote is still as it left it\n", f.Path)
	}
	switch {
	case spec.SSHKey != nil:
		fmt.Printf("would remove the key %s from %s's authorized_keys\n", keyLabel(spec.SSHKey.Key), spec.SSHKey.User)
	case spec.Undo != "" && spec.Capture != "":
		fmt.Printf("would run the undo with the state captured before the change on its stdin: %s\n", oneLine(spec.Undo, 160))
	case spec.Undo != "":
		fmt.Printf("would run the undo: %s\n", oneLine(spec.Undo, 160))
	}
	if spec.Validate != "" {
		fmt.Printf("then validate (%s) before reload (%s)\n", oneLine(spec.Validate, 80), oneLine(firstNonEmpty(spec.Reload, "none"), 80))
	}
	fmt.Println("then the comparison with what was found there: only a machine that is the same is undone")
	nextHint = "hauntty undo " + shellQuote(ref) + map[bool]string{true: " --again"}[o.again] + " --yes"
}

// statusText is a machine's status in an undo's plan.
func statusText(status string) string {
	switch status {
	case machineTouching:
		return "in progress when the call that changed them ended"
	case machineUnverified:
		return "changed, not verified"
	case machineUnknown:
		return "unknown: see first that it has ended; what was sent may still be running there"
	case machineUndone:
		return "undone, and once unknown: compared again now with what was found; one that differs is taken back only with --again"
	}
	return status
}

// resolveThere resolves the machines, each on its own when all at once is
// refused: a guest that is gone is named (gone) and does not keep the others
// as they are.
func (o *ensureOptions) resolveThere(sel handleRecord, machines []string) (rs *resolved, ms []*ensureMachine, gone map[string]string, err error) {
	rs, ms, err = o.resolveMachines(sel, machines)
	if err == nil {
		return rs, ms, nil, nil
	}
	gone = map[string]string{}
	var there []string
	for _, x := range machines {
		if _, _, xerr := o.resolveMachines(sel, []string{x}); xerr != nil {
			gone[x] = oneLine(oneLineErr(xerr), 240)
		} else {
			there = append(there, x)
		}
	}
	if len(there) == 0 {
		return nil, nil, nil, err
	}
	rs, ms, err = o.resolveMachines(sel, there)
	return rs, ms, gone, err
}
