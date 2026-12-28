package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/spf13/cobra"
)

// `hauntty ensure`: a fleet-wide change stated as the state wanted.
//
//	hauntty ensure <targets> <change>          a plan: the check everywhere, nothing changed — an answer [aN]
//	hauntty ensure '{{aN}}' --rehearse[=<m>]   on one machine of the plan: change, again, undo, as found
//	hauntty ensure '{{aN}}' --yes              the roll-out: the canary, then waves; a proof [cN]
//	hauntty undo '{{cN}}' [--yes]              the change taken back, from its record
//
// <change> is a recipe ('sched=none'), a spec file (--spec F) or the flags
// --check/--apply [--verify] [--undo]. A roll-out goes only to machines a
// plan named, and only to a cohort (the plan's `for` answer and the OS the
// census read) that a rehearsal of the same spec covered.

// ensureOptions are ensure's flags.
type ensureOptions struct {
	fo        *frontOptions
	spec      string // --spec
	check     string // --check
	apply     string // --apply
	verify    string // --verify
	undo      string // --undo
	notShown  string // --not-shown
	persist   bool   // --persist
	stdinFile string // --stdin-file (ssh-key)
	rehearse  string // --rehearse[=<machine>]
	yes       bool   // --yes
	maxFail   int    // --max-fail
	wave      int    // --wave
	recipes   bool   // --recipes
	json      bool   // --json
	schema    bool   // --schema
	timeout   time.Duration
}

// rehearseFirst is --rehearse with no machine: the canary the plan offers.
const rehearseFirst = "@first"

// ensureWindowDefault is how many machines change at once when
// --guest-parallel does not say.
const ensureWindowDefault = 8

// rehearsalMaxAge is how long a rehearsal stands for its cohort.
const rehearsalMaxAge = 4 * time.Hour

const ensureLong = `Bring machines to a state you state: a plan first, a rehearsal on one machine,
then the roll-out, with a proof per machine and an undo.

Experimental: run on one site's lab machines (docs/validation.md says what
ran); other systems may behave differently.

  hauntty ensure 'hv1/*' 'sched=none'                     a plan: the check everywhere, nothing changed
  hauntty ensure 'hv1/*' --spec syslog-remote.change        a spec of your own
  hauntty ensure web01 --check 'test -f /x' --apply 'touch /x' --undo 'rm -f /x' --not-shown '…'
  hauntty ensure '{{a3}}' --rehearse                        on the plan's canary: change, again, undo, as found
  hauntty ensure '{{a3}}' --yes                             the roll-out, on what the plan said would change
  hauntty undo '{{c2}}'                                     what an undo of the roll-out would do (--yes does it)
  hauntty ensure --recipes                                  the recipes (about 1 KiB, nothing contacted)

The plan resolves the targets to machines, takes a census of them (the change spec's
for query and their OS) and runs the check on each: it answers with lines
would change (by cohort: OS and for), already, cannot apply, cannot check,
not for this change, and the unread block — named [aN], like any answer.

A check exits 0 when the machine is already in the wanted state, 125 when the
change cannot apply there (its last line says why), anything else when it
would change. One that could not be run (126, 127) or has no result is "cannot
check". Files a spec writes are checked with no command: their bytes, and
the mode and owner it names. A file that is there keeps its owner, group
and mode; one the account could not keep them of, and a path that is a
symlink, is "cannot".

--rehearse runs, on one machine of the plan that would change: check, the
change (files, apply, validate, reload, verify, persist, check), the check
again (it must say already) and the apply once more, the undo, and the check
that the machine is as it was found (the check would change again, every file
has its previous bytes, owner, group and mode, the captured state is the
same). An apply with no capture is judged by its check alone: it must pass
with the apply in and fail after the undo, else the machine is "not shown to
be as before". A rehearsal is kept 4h for its cohort.

--yes rolls out to the machines the plan said would change, and only those:
a target that is not a plan of yours is refused, and so is a cohort that no
rehearsal of the same spec covered. A canary of every cohort (its rehearsed
machine; hosts are a cohort apart from guests) goes first, each alone, then
waves of --wave machines. The next wave starts only when every machine so far
changed and verified, or was already so: one that failed, was not read or was
not verified stops it. --max-fail N lets N machines of the waves be so; it
never counts a canary, nor a machine that is unknown: either stops the
roll-out. A machine that fails at a
step is undone when its undo is known, and called undone only when it was read
again and is as it was found. The proof is named [cN]: {{cN}} the machines
changed, {{cN.proof}} its lines for hauntty fill, and hauntty undo '{{cN}}'
takes it back.

What an undo needs is on disk here before a machine is touched
(~/.hauntty/changes/<change id>), and stays when the call is cut short:
hauntty undo <change id> works from any session of this account. An interrupt
starts no further machine and lets the ones at work end.

Each step on each machine has a deadline (-t, default 2m or the change spec's
timeout). Nothing after a step past it runs. On a host the command is stopped,
and the machine is undone; in a guest it may go on, so the outcome is unknown,
the machine is not put back by itself, and no further wave starts.

ensure never adds sudo: a file the account cannot read is "cannot".`

// newEnsureCmd is `hauntty ensure`, its flags bound to o.
func newEnsureCmd(o *ensureOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ensure <targets> ('<recipe>' | --spec <file> | --check '<cmd>' --apply '<cmd>')",
		Short: "Bring machines to a stated state: a plan, a rehearsal on one machine, a roll-out with a proof per machine, and an undo (experimental)",
		Long:  ensureLong,
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.recipes {
				writeRecipeCard(os.Stdout)
				return nil
			}
			if o.schema {
				text, err := schemaText("ensure")
				if err != nil {
					return err
				}
				fmt.Print(text)
				return nil
			}
			o.fo.flags = cmd.Flags()
			return o.run(cmd, args)
		},
	}
	fs := cmd.Flags()
	fs.StringVar(&o.spec, "spec", "", "A change spec file (hauntty change 1: name, intent, for, check, file, validate, reload, verify, undo, persist, not-shown)")
	fs.StringVar(&o.check, "check", "", "The command that exits 0 when a machine is already in the wanted state (125: the change cannot apply there)")
	fs.StringVar(&o.apply, "apply", "", "The command that brings a machine to the wanted state")
	fs.StringVar(&o.verify, "verify", "", "What proves it after the change: a command, or a census query that must name the machine (default: the check again)")
	fs.StringVar(&o.undo, "undo", "", "The command that takes the apply back (needed to rehearse, and so to roll out)")
	fs.StringVar(&o.notShown, "not-shown", "", "What the proof does not show (needed to rehearse and to roll out)")
	fs.BoolVar(&o.persist, "persist", false, "With a recipe: also make the change survive a reboot (sched, sysctl)")
	fs.StringVar(&o.stdinFile, "stdin-file", "", "With the ssh-key recipe: the public key file")
	fs.StringVar(&o.rehearse, "rehearse", "", "Rehearse the plan's change on one machine that would change (default: the plan's canary) and leave it as it was found")
	fs.Lookup("rehearse").NoOptDefVal = rehearseFirst
	fs.BoolVar(&o.yes, "yes", false, "Roll the plan's change out: every cohort's canary first, then waves (without it, ensure only plans)")
	fs.IntVar(&o.maxFail, "max-fail", 0, "With --yes: how many machines of the waves after the canaries may fail, or not be read or verified, before no further wave starts (default 0: the first one stops it). A canary that is not changed and verified, or an unknown machine, always stops it")
	fs.IntVar(&o.wave, "wave", 0, fmt.Sprintf("With --yes: machines per wave after the canary (default: --guest-parallel when given, else %d)", ensureWindowDefault))
	fs.BoolVar(&o.recipes, "recipes", false, "Print the recipes and stop: nothing contacted")
	fs.BoolVar(&o.json, "json", false, "One JSON object")
	fs.BoolVar(&o.schema, "schema", false, "Print the JSON Schema of ensure --json (and undo --json) and stop")
	fs.DurationVarP(&o.timeout, "timeout", "t", 0, "Deadline of each step on each machine (default: the change spec's timeout, else 2m)")
	fs.StringVar(&o.fo.hostsFile, "hosts-file", "", "Read (more) targets from a file, one or several per line")
	fs.DurationVar(&o.fo.idle, "idle", 0, "First close your own auto sessions idle for longer than this (default HAUNTTY_AUTO_IDLE, else 15m)")
	o.fo.scope.bindParallel(fs)
	return cmd
}

var ensureCmd = newEnsureCmd(&ensureOptions{fo: &frontOptions{}})

func init() {
	rootCmd.AddCommand(ensureCmd)
}

// specSources is how many ways the call states a change.
func (o *ensureOptions) specFrom(recipeArg string) (*ensureSpec, error) {
	flags := o.check != "" || o.apply != "" || o.undo != "" || o.verify != ""
	n := 0
	for _, b := range []bool{o.spec != "", recipeArg != "", flags} {
		if b {
			n++
		}
	}
	switch {
	case n > 1:
		return nil, &codedError{Code: "usage", Msg: "a change is a recipe, a --spec file or the flags --check/--apply: one of them"}
	case n == 0:
		return nil, nil
	case o.persist && recipeArg == "":
		return nil, &codedError{Code: "usage", Msg: "--persist belongs to a recipe (sched, sysctl); a spec says what persists with persist lines"}
	case o.stdinFile != "" && recipeArg == "":
		return nil, &codedError{Code: "usage", Msg: "--stdin-file feeds the ssh-key recipe its key"}
	}
	var s *ensureSpec
	var err error
	switch {
	case o.spec != "":
		s, err = readSpecFile(o.spec)
	case recipeArg != "":
		s, err = buildRecipe(recipeArg, o.stdinFile, o.persist)
	default:
		if o.check == "" || o.apply == "" {
			return nil, &codedError{Code: "usage", Msg: "a change with flags is at least --check '<command>' and --apply '<command>'",
				Hint: "hauntty ensure <targets> --check '<exits 0 when already so>' --apply '<command>' --undo '<command>' --not-shown '<text>'"}
		}
		s, err = flagSpec(o.check, o.apply, o.verify, o.undo, o.notShown)
	}
	if err != nil {
		return nil, err
	}
	if o.notShown != "" && (o.spec != "" || recipeArg != "") {
		return nil, &codedError{Code: "usage", Msg: "--not-shown is for a change made with the flags: a spec says it with not-shown, a recipe has its own"}
	}
	return s, nil
}

// run reads the call and does the one thing it asks.
func (o *ensureOptions) run(cmd *cobra.Command, args []string) error {
	var targets []string
	recipeArg := ""
	for i, a := range args {
		if _, _, ok := recipeOf(a); ok && !strings.Contains(a, "{{") {
			if i != len(args)-1 {
				return &codedError{Code: "usage", Msg: "ensure takes the machines first, then one recipe (quoted) as the last argument"}
			}
			recipeArg = a
			break
		}
		targets = append(targets, a)
	}
	if o.yes && o.rehearse != "" {
		return &codedError{Code: "usage", Msg: "--rehearse and --yes: rehearse first, then roll out — two calls"}
	}
	if (o.maxFail != 0 || o.wave != 0) && !o.yes {
		return &codedError{Code: "usage", Msg: "--max-fail and --wave shape a roll-out: they go with --yes"}
	}
	if o.maxFail < 0 || o.wave < 0 {
		return &codedError{Code: "usage", Msg: "--max-fail and --wave are 0 or more"}
	}
	if err := o.checkTimeout(); err != nil {
		return err
	}
	spec, err := o.specFrom(recipeArg)
	if err != nil {
		return err
	}
	if len(targets) == 0 && len(o.fo.hostsFile) == 0 {
		return &codedError{Code: "usage", Msg: "no target: name the machines first", Hint: "hauntty ensure 'hv1/*' 'sched=none'   ·   hauntty ensure --recipes"}
	}
	if o.yes || o.rehearse != "" {
		return o.onPlan(targets, spec)
	}
	if spec == nil {
		return &codedError{Code: "usage", Msg: "no change: a recipe ('sched=none'), --spec <file>, or --check '<cmd>' --apply '<cmd>'", Hint: "hauntty ensure --recipes"}
	}
	frontRetry = func(ts []string) string { return "hauntty ensure " + quoteAll(ts) + " …" }
	ft, err := o.fo.frontBegin(targets, fanMaxAgeDefault)
	if err != nil {
		return err
	}
	if err := o.fo.checkScope(ft); err != nil {
		return err
	}
	return o.plan(ft, spec)
}

// checkTimeout holds -t to what a step can be given, when it was given.
func (o *ensureOptions) checkTimeout() error {
	if o.fo.flags.Changed("timeout") && !wholeSeconds(o.timeout) {
		return &codedError{Code: "usage", Msg: fmt.Sprintf("-t %s: a step's deadline is a whole number of seconds, 1s or more", o.timeout)}
	}
	return nil
}

// window is how many machines are worked on at once.
func (o *ensureOptions) window() int {
	if sc, err := o.fo.scope.scope(); err == nil && sc.Parallel > 0 {
		return sc.Parallel
	}
	return ensureWindowDefault
}

// --------------------------------------------------------------- stores

// ensureDir is where ensure keeps its records: the specs by digest, the
// rehearsals and the undo data of each caller.
func ensureDir() (string, error) {
	root, err := censusRoot()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "ensure")
	return dir, os.MkdirAll(dir, 0o700)
}

func saveSpec(s *ensureSpec) error {
	dir, err := ensureDir()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(dir, "spec-"+s.digest()+".json"), raw)
}

func loadSpec(digest string) (*ensureSpec, error) {
	dir, err := ensureDir()
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "spec-"+digest+".json"))
	if err != nil {
		return nil, &codedError{Code: "spec_missing", Msg: fmt.Sprintf("the change spec %s of that plan is not kept any more (%v): plan again", shortDigest(digest), oneLineErr(err))}
	}
	var s ensureSpec
	if err := json.Unmarshal(raw, &s); err != nil || s.digest() != digest {
		return nil, &codedError{Code: "spec_missing", Msg: fmt.Sprintf("the change spec %s of that plan does not read back as itself: plan again", shortDigest(digest))}
	}
	return &s, nil
}

// rehearsal is one rehearsal that held.
type rehearsal struct {
	Caller  string       `json:"caller"`
	Spec    string       `json:"spec"`
	Name    string       `json:"name"`
	Cohort  string       `json:"cohort"`
	Machine string       `json:"machine"`
	At      string       `json:"at"`
	Until   string       `json:"until"`
	Proof   machineProof `json:"proof"`
}

func rehearsalsPath() (string, error) {
	dir, err := ensureDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "rehearsals-"+autoPrefix()+".json"), nil
}

func loadRehearsals() []rehearsal {
	p, err := rehearsalsPath()
	if err != nil {
		return nil
	}
	var rs []rehearsal
	if raw, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(raw, &rs) // unreadable: no rehearsal, and a roll-out is refused
	}
	return rs
}

func recordRehearsal(r rehearsal) error {
	p, err := rehearsalsPath()
	if err != nil {
		return err
	}
	unlock, err := lockState(p + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	now := time.Now()
	var kept []rehearsal
	for _, x := range loadRehearsals() {
		if t, err := time.Parse(time.RFC3339, x.Until); err == nil && now.Before(t) {
			kept = append(kept, x)
		}
	}
	kept = append(kept, r)
	raw, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	return writePrivate(p, raw)
}

// rehearsalFor is the caller's standing rehearsal of the change spec for a cohort.
func rehearsalFor(spec, cohort string, now time.Time) *rehearsal {
	rs := loadRehearsals()
	for i := len(rs) - 1; i >= 0; i-- {
		r := rs[i]
		t, err := time.Parse(time.RFC3339, r.Until)
		if r.Caller == autoPrefix() && r.Spec == spec && r.Cohort == cohort && err == nil && now.Before(t) {
			return &r
		}
	}
	return nil
}

// ------------------------------------------------------------------ plan

// ensurePlan is what a plan's answer [aN] keeps besides its lines.
type ensurePlan struct {
	Spec     string                 `json:"spec"` // the digest
	Name     string                 `json:"name"`
	Targets  string                 `json:"targets,omitempty"` // the plan's targets, quoted: what `changed` is asked about
	Machines map[string]planMachine `json:"machines"`
}

// planMachine is one machine as the plan found it.
type planMachine struct {
	Verdict string `json:"verdict"` // would-change | already | cannot | cannot-check | not-for | unread
	Cohort  string `json:"cohort,omitempty"`
	Native  bool   `json:"native,omitempty"`
	Why     string `json:"why,omitempty"`
}

// machinesOf is the list as machines a converge reaches.
func machinesOf(rs *resolved) []*ensureMachine {
	var out []*ensureMachine
	for _, h := range rs.hosts {
		if h.spec.Whole {
			out = append(out, &ensureMachine{Path: h.label, host: h})
		}
		for _, g := range h.guests {
			out = append(out, &ensureMachine{Path: h.label + "/" + g, host: h, guest: g})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return census.GuestLess(out[i].Path, out[j].Path) })
	return out
}

// planCensus is the census a plan reads the cohorts from: the change spec's for
// query, and each machine's OS (on its machine line, which every census
// has). Narrowed to what the for query needs, or to the units (the
// cheapest part that enters each guest); never saved.
func (o *ensureOptions) planCensus(rs *resolved, spec *ensureSpec) (census.Doc, error) {
	q := firstNonEmpty(spec.For, "unit state=failed")
	defer func() { frontSource, frontCollected = "", "" }()
	doc, _, err := o.fo.frontCollect(rs, []string{q}, collectProof, census.Facets{})
	return doc, err
}

// planOutput is a plan as --json prints it.
type planOutput struct {
	Handle   string                 `json:"handle,omitempty"`
	Name     string                 `json:"name"`
	Spec     string                 `json:"spec"`
	Intent   string                 `json:"intent"`
	For      string                 `json:"for,omitempty"`
	Lines    []census.AskLine       `json:"lines"`
	Unread   []census.AskNotRead    `json:"unread,omitempty"`
	Machines map[string]planMachine `json:"machines"`
	NoUndo   bool                   `json:"no_undo,omitempty"`
}

// plan checks every machine of the targets and answers which would change.
func (o *ensureOptions) plan(ft *frontTargets, spec *ensureSpec) error {
	rs, err := o.fo.frontResolve(ft)
	if err != nil {
		return err
	}
	doc, err := o.planCensus(rs, spec)
	if err != nil {
		return err
	}
	es := cutTo(doc, rs.paths()).Entries()
	read := census.ReadMachines(es)
	osOf := map[string]string{}
	osRead := map[string]bool{}
	for _, e := range es {
		if e.Kind == "machine" {
			osRead[e.Path] = e.Field("os") != ""
			osOf[e.Path] = firstNonEmpty(e.Field("os"), "unknown")
		}
	}
	var forStates machineStates
	if spec.For != "" {
		q, _ := census.ParseAsk(spec.For)
		forStates = statesOf(doc, rs, q)
	}
	plan := &ensurePlan{Spec: spec.digest(), Name: spec.Name, Targets: ft.quoted(), Machines: map[string]planMachine{}}
	var todo []*ensureMachine
	for _, m := range machinesOf(rs) {
		pm := planMachine{}
		why := rs.why(m.Path)
		execOff := m.guest != "" && strings.Contains(why, "guest-exec is disabled")
		switch {
		case why != "" && !execOff:
			pm.Verdict, pm.Why = "unread", why
		case !read[m.Path] && !(execOff && osRead[m.Path]):
			// Of a guest with guest-exec disabled the census has the machine's
			// own facts, from the agent's queries, and nothing of its contents:
			// its cohort is known, and the change says whether it can go there.
			pm.Verdict, pm.Why = "unread", firstNonEmpty(why, "not in the census")
		case spec.For != "" && forStates.unread[m.Path] != "":
			pm.Verdict, pm.Why = "unread", "for "+spec.For+": "+forStates.unread[m.Path]
		case spec.For != "" && forStates.state[m.Path] == "(none)":
			pm.Verdict, pm.Why = "not-for", spec.For+": none"
		case execOff && spec.needsCommands(true):
			pm.Verdict, pm.Why = "cannot", spec.commandFor(true)+" needs guest-exec, which is disabled in the guest"
		}
		pm.Cohort = "os=" + osOf[m.Path]
		if spec.For != "" && pm.Verdict == "" {
			pm.Cohort += " for=" + census.FlatQuote(forStates.state[m.Path])
		}
		if m.guest == "" {
			// A host is reached another way than a guest (a session of the
			// account, not the agent as root): neither rehearses for the other.
			pm.Cohort += " kind=host"
		}
		plan.Machines[m.Path] = pm
		if pm.Verdict == "" {
			todo = append(todo, m)
		}
	}
	conv := newConverger(spec, o.timeout)
	checks := eachMachine(todo, o.window(), func(m *ensureMachine) planMachine {
		pm := plan.Machines[m.Path]
		if spec.SSHKey != nil {
			if _, err := conv.reach.sshKeys(m, "get", spec.SSHKey.User, nil, conv.deadline); err == nil {
				m.native = true
			} else if !errors.Is(err, errSSHNative) {
				pm.Verdict, pm.Why = "cannot-check", "guest-ssh-get-authorized-keys: "+oneLine(err.Error(), 200)
				return pm
			}
			if m.native {
				pm.Cohort += " via=agent-ssh"
			} else {
				pm.Cohort += " via=shell"
				if why := rs.why(m.Path); why != "" {
					pm.Verdict, pm.Why = "cannot", why+", and the agent's ssh calls are not enabled"
					return pm
				}
			}
			pm.Native = m.native
		}
		var p machineProof
		st := conv.look(m, &p)
		switch st.verdict {
		case "already":
			pm.Verdict = "already"
		case "change":
			pm.Verdict = "would-change"
		case "cannot":
			pm.Verdict, pm.Why = "cannot", st.why
			if made := spec.creates(st.reads); made != "" && rs.why(m.Path) != "" {
				// A machine that got here with a reason not to run is a guest
				// with guest-exec disabled.
				pm.Why = made + " is absent, and removing it again (undo) needs guest-exec, which is disabled in the guest"
			}
		default:
			pm.Verdict, pm.Why = "cannot-check", st.why
		}
		return pm
	})
	for i, m := range todo {
		plan.Machines[m.Path] = checks[i]
	}
	if err := saveSpec(spec); err != nil {
		return &codedError{Code: "state_unwritable", Msg: "the change spec could not be kept (" + oneLineErr(err) + "): a plan that cannot be rolled out is not printed"}
	}
	ans, out := planAnswer(spec, plan)
	handle := ""
	err = updateHandles(func(hs *handleStore) bool {
		handle = hs.allocate("a", handleRecord{Caller: autoPrefix(), Taken: doc.Taken(), Hosts: rs.hostsMap(), Answer: &ans, Plan: plan})
		return true
	})
	if err != nil {
		return &codedError{Code: "state_unwritable", Msg: "the plan could not be recorded (" + oneLineErr(err) + "): its handle would name nothing"}
	}
	out.Handle = handle
	if o.json {
		printJSON(out)
	} else {
		printPlan(spec, plan, out, handle)
	}
	nextHint = planNext(spec, plan, out, handle)
	for _, pm := range plan.Machines {
		if pm.Verdict == "unread" || pm.Verdict == "cannot-check" {
			return &ExitError{Code: 3, Silent: true}
		}
	}
	return nil
}

// planOrder is the order of a plan's lines.
var planOrder = map[string]int{"would-change": 0, "already": 1, "cannot": 2, "cannot-check": 3, "not-for": 4}

// planAnswer is a plan as an answer: its lines (would change by cohort,
// then already, cannot apply, cannot check, not for this change), the
// would-change machines as the answer's machines ({{aN}}), and the
// machines not read.
func planAnswer(spec *ensureSpec, plan *ensurePlan) (census.AskAnswer, planOutput) {
	type key struct{ verdict, detail string }
	groups := map[key][]string{}
	unread := map[string][]string{}
	read := 0
	var change []string
	for m, pm := range plan.Machines {
		switch pm.Verdict {
		case "unread":
			unread[pm.Why] = append(unread[pm.Why], m)
			continue
		case "would-change":
			change = append(change, m)
			groups[key{pm.Verdict, pm.Cohort}] = append(groups[key{pm.Verdict, pm.Cohort}], m)
		case "already":
			groups[key{pm.Verdict, ""}] = append(groups[key{pm.Verdict, ""}], m)
		default:
			groups[key{pm.Verdict, pm.Why}] = append(groups[key{pm.Verdict, pm.Why}], m)
		}
		read++
	}
	keys := make([]key, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if planOrder[keys[i].verdict] != planOrder[keys[j].verdict] {
			return planOrder[keys[i].verdict] < planOrder[keys[j].verdict]
		}
		return keys[i].detail < keys[j].detail
	})
	words := map[string]string{"would-change": "would change", "already": "already", "cannot": "cannot apply", "cannot-check": "cannot check", "not-for": "not for this change"}
	a := census.AskAnswer{Query: "ensure " + spec.Name, Level: "all", Read: read}
	for _, k := range keys {
		ms := groups[k]
		census.SortMachines(ms)
		fact := words[k.verdict]
		switch {
		case k.verdict == "would-change":
			fact += " " + k.detail
		case k.detail != "":
			fact += " reason=" + census.FlatQuote(census.FlatNote(k.detail))
		}
		a.Answers = append(a.Answers, census.AskLine{Fact: fact, Count: len(ms), Of: read, Machines: ms})
	}
	census.SortMachines(change)
	a.Total = &census.AskLine{Fact: "would change", Count: len(change), Of: read, Machines: change}
	whys := make([]string, 0, len(unread))
	for w := range unread {
		whys = append(whys, w)
	}
	sort.Strings(whys)
	for _, w := range whys {
		census.SortMachines(unread[w])
		a.Unread = append(a.Unread, unread[w]...)
		a.UnreadWhy = append(a.UnreadWhy, census.AskNotRead{Area: w, Machines: unread[w]})
	}
	census.SortMachines(a.Unread)
	if a.Unread == nil {
		a.Unread = []string{}
	}
	out := planOutput{Name: spec.Name, Spec: shortDigest(plan.Spec), Intent: spec.Intent, For: spec.For,
		Lines: a.Answers, Unread: a.UnreadWhy, Machines: plan.Machines, NoUndo: !spec.undoKnown()}
	return a, out
}

// printPlan writes a plan in the shape of an answer.
func printPlan(spec *ensureSpec, plan *ensurePlan, out planOutput, handle string) {
	total := len(plan.Machines)
	nUnread := 0
	for _, u := range out.Unread {
		nUnread += len(u.Machines)
	}
	fmt.Printf("# hauntty ensure plan %s spec=%s machines=%d read=%d unread=%d — nothing was changed\n", spec.Name, shortDigest(plan.Spec), total, total-nUnread, nUnread)
	fmt.Printf("# intent: %s\n", spec.Intent)
	if nUnread > 0 {
		var parts []string
		for _, u := range out.Unread {
			parts = append(parts, u.Area+": "+strings.Join(census.CompressMachines(u.Machines), " "))
		}
		fmt.Printf("[u1] unread %d, not checked (say so) — %s\n", nUnread, strings.Join(parts, "; "))
	}
	u := ""
	if nUnread > 0 {
		u = " [u1]"
	}
	fmt.Printf("# [%s] ensure %s   %d of %d read%s\n", handle, spec.Name, total-nUnread, total, u)
	for i, l := range out.Lines {
		mark := ""
		if strings.HasPrefix(l.Fact, "would change") {
			cohort := strings.TrimPrefix(l.Fact, "would change ")
			if r := rehearsalFor(plan.Spec, cohort, time.Now()); r != nil {
				mark = " rehearsed=" + r.Machine
			}
		}
		fmt.Printf("[%s.%d] %d %s%s   on: %s\n", handle, i+1, l.Count, l.Fact, mark, strings.Join(census.CompressMachines(l.Machines), " "))
	}
	if !spec.undoKnown() {
		fmt.Println("# no undo: the apply command has none, so the change cannot be rehearsed, and what is not rehearsed is not rolled out — add --undo (or undo in the change spec)")
	}
	if spec.NotShown == "" {
		fmt.Println("# no not-shown: say what the proof will not show (--not-shown) before it is rehearsed")
	}
}

// planNext is the step after a plan: rehearse the first cohort that has no
// rehearsal, or roll out when every cohort has one.
func planNext(spec *ensureSpec, plan *ensurePlan, out planOutput, handle string) string {
	if handle == "" || !spec.undoKnown() || spec.NotShown == "" {
		return ""
	}
	for _, l := range out.Lines {
		if !strings.HasPrefix(l.Fact, "would change") || len(l.Machines) == 0 {
			continue
		}
		cohort := strings.TrimPrefix(l.Fact, "would change ")
		if rehearsalFor(plan.Spec, cohort, time.Now()) == nil {
			return fmt.Sprintf("hauntty ensure '{{%s}}' --rehearse=%s   (the canary of %s; then --yes)", handle, l.Machines[0], cohort)
		}
	}
	if a := out.Lines; len(a) > 0 && strings.HasPrefix(a[0].Fact, "would change") {
		return fmt.Sprintf("hauntty ensure '{{%s}}' --yes   (every cohort is rehearsed)", handle)
	}
	return ""
}

// -------------------------------------------------- rehearse and roll out

// planTarget reads the one plan a --rehearse or --yes call is about.
func (o *ensureOptions) planTarget(targets []string) (handleRecord, []string, string, error) {
	toks := splitTargets(targets)
	if o.fo.hostsFile != "" || len(toks) != 1 || !answerTargetRE.MatchString(toks[0]) {
		what := "--yes rolls out"
		if o.rehearse != "" {
			what = "--rehearse rehearses"
		}
		return handleRecord{}, nil, "", &codedError{Code: "usage", Msg: what + " what a plan of yours named: its target is that plan, '{{aN}}' (or one of its lines, '{{aN.M}}'), and no machine typed by hand",
			Hint: "plan first: hauntty ensure <targets> '<recipe>' (or --spec F, or --check/--apply); then hauntty ensure '{{aN}}' --rehearse, then --yes"}
	}
	m := answerTargetRE.FindStringSubmatch(toks[0])
	rec, err := myAnswer(fanMaxAgeDefault)(m[1])
	if err != nil {
		return rec, nil, "", err
	}
	if rec.Plan == nil {
		return rec, nil, "", &codedError{Code: "usage", Msg: fmt.Sprintf("{{%s}} is an answer, not a plan of hauntty ensure: plan the change first", m[1]),
			Hint: "hauntty ensure '{{" + m[1] + "}}' '<recipe>'   (a plan on the machines of that answer)"}
	}
	machines := answerMachines(*rec.Answer)
	if m[2] != "" {
		k, _ := strconv.Atoi(m[2])
		if k < 1 || k > len(rec.Answer.Answers) {
			return rec, nil, "", &codedError{Code: "usage", Msg: fmt.Sprintf("target %s: the plan [%s] has no line %d", toks[0], m[1], k)}
		}
		machines = rec.Answer.Answers[k-1].Machines
	}
	var change []string
	for _, x := range machines {
		if rec.Plan.Machines[x].Verdict == "would-change" {
			change = append(change, x)
		}
	}
	if len(change) == 0 {
		return rec, nil, "", &codedError{Code: "no_targets", Msg: fmt.Sprintf("target %s names no machine the plan said would change: nothing to do", toks[0])}
	}
	return rec, change, m[1], nil
}

// onPlan is --rehearse and --yes: the plan's spec, on the plan's machines.
func (o *ensureOptions) onPlan(targets []string, given *ensureSpec) error {
	rec, machines, handle, err := o.planTarget(targets)
	if err != nil {
		return err
	}
	spec, err := loadSpec(rec.Plan.Spec)
	if err != nil {
		return err
	}
	if given != nil && given.digest() != rec.Plan.Spec {
		return &codedError{Code: "spec_mismatch", Msg: fmt.Sprintf("the change given (%s) is not the one [%s] planned (%s): a roll-out and a rehearsal carry out exactly what their plan checked", shortDigest(given.digest()), handle, shortDigest(rec.Plan.Spec)),
			Hint: "drop the change from this call (the plan holds it), or plan the new one: hauntty ensure <targets> <change>"}
	}
	if err := spec.rehearsable(); err != nil {
		return err
	}
	if o.rehearse != "" {
		return o.rehearseOn(rec, handle, spec, machines)
	}
	return o.rollOut(rec, handle, spec, machines)
}

// resolveMachines routes a plan's machines through the targets that
// reached their hosts, and resolves them.
func (o *ensureOptions) resolveMachines(rec handleRecord, machines []string) (*resolved, []*ensureMachine, error) {
	p := &targetParser{ft: &frontTargets{}}
	if err := p.addMachines("{{plan}}", rec, machines); err != nil {
		return nil, nil, err
	}
	if p.clash != nil {
		return nil, nil, p.clash
	}
	sweepIdle(o.fo.idleLimit(), time.Now())
	rs, err := o.fo.frontResolve(p.ft)
	if err != nil {
		return nil, nil, err
	}
	var out []*ensureMachine
	for _, m := range machinesOf(rs) {
		if slices.Contains(machines, m.Path) {
			m.native = rec.Plan.Machines[m.Path].Native
			out = append(out, m)
		}
	}
	return rs, out, nil
}

// rehearsalOutput is a rehearsal as --json prints it.
type rehearsalOutput struct {
	Change   string       `json:"change"` // the rehearsal's own change record
	Record   string       `json:"record"`
	Name     string       `json:"name"`
	Spec     string       `json:"spec"`
	Machine  string       `json:"machine"`
	Cohort   string       `json:"cohort"`
	Held     bool         `json:"held"`
	FailedAt string       `json:"failed_at,omitempty"`
	Why      string       `json:"why,omitempty"`
	Until    string       `json:"until,omitempty"`
	Proof    machineProof `json:"proof"`
}

func (o *ensureOptions) rehearseOn(rec handleRecord, handle string, spec *ensureSpec, machines []string) error {
	target := o.rehearse
	if target == rehearseFirst {
		// The first machine of the first cohort that has no rehearsal.
		target = machines[0]
		for _, l := range rec.Answer.Answers {
			cohort := strings.TrimPrefix(l.Fact, "would change ")
			if strings.HasPrefix(l.Fact, "would change") && len(l.Machines) > 0 && rehearsalFor(rec.Plan.Spec, cohort, time.Now()) == nil {
				target = l.Machines[0]
				break
			}
		}
	}
	if !slices.Contains(machines, target) {
		return &codedError{Code: "usage", Msg: fmt.Sprintf("--rehearse=%s: not a machine the plan [%s] said would change", target, handle),
			Hint: fmt.Sprintf("one of: %s", strings.Join(census.CompressMachines(machines), " "))}
	}
	rs, ms, err := o.resolveMachines(rec, []string{target})
	if err != nil {
		return err
	}
	if len(ms) != 1 {
		return &codedError{Code: "target_not_runnable", Msg: fmt.Sprintf("%s could not be reached to rehearse on: nothing was changed", target)}
	}
	cohort := rec.Plan.Machines[target].Cohort
	conv := newConverger(spec, o.timeout)
	cs, err := newChange(changeRecordFile{Kind: kindRehearsal, Name: spec.Name, Spec: rec.Plan.Spec, Change: spec, Plan: handle, Targets: rec.Plan.Targets, Hosts: rs.hostsMap()})
	if err != nil {
		return noRecord(err)
	}
	defer cs.close()
	conv.keep = cs.keep
	cs.announce()
	stop := newStopper(cs) // the one machine goes on to its undo
	defer stop.close()
	markChanged([]string{ms[0].host.ref})
	conv.ask = func(m *ensureMachine) (string, error) {
		after, err := o.askAfter(rs, spec, []string{m.Path})
		if err != nil {
			return "", fmt.Errorf("the census failed: %s", oneLineErr(err))
		}
		if why := after.unread[m.Path]; why != "" {
			return "", errors.New("not read: " + why)
		}
		return after.state[m.Path], nil
	}
	p, step, why := conv.rehearse(ms[0])
	if err := cs.end(""); err != nil {
		fmt.Fprintf(os.Stderr, "hauntty: warning: the end of the rehearsal is not in its change record (%s)\n", oneLineErr(err))
	}
	out := rehearsalOutput{Change: cs.ID, Record: cs.dir, Name: spec.Name, Spec: shortDigest(rec.Plan.Spec), Machine: target, Cohort: cohort, Held: step == "", FailedAt: step, Why: why, Proof: p}
	if step == "" {
		now := time.Now()
		r := rehearsal{Caller: autoPrefix(), Spec: rec.Plan.Spec, Name: spec.Name, Cohort: cohort, Machine: target, At: stamp(now), Until: stamp(now.Add(rehearsalMaxAge)), Proof: p}
		if err := recordRehearsal(r); err != nil {
			return &codedError{Code: "state_unwritable", Msg: "the rehearsal held, but it could not be recorded (" + oneLineErr(err) + "): a roll-out would refuse it"}
		}
		out.Until = r.Until
	}
	if o.json {
		printJSON(out)
	} else {
		printRehearsal(spec, out)
		if len(cs.mayDiffer()) > 0 {
			fmt.Printf("# %s may not be as it was found: hauntty undo %s takes the change back (its undo data is in %s)\n", target, cs.ID, cs.dir)
		}
	}
	if step != "" {
		return &ExitError{Code: 1, Silent: true}
	}
	nextHint = fmt.Sprintf("hauntty ensure '{{%s}}' --yes   (the canary %s first, then waves)", handle, target)
	for _, l := range rec.Answer.Answers {
		c := strings.TrimPrefix(l.Fact, "would change ")
		if strings.HasPrefix(l.Fact, "would change") && len(l.Machines) > 0 && rehearsalFor(rec.Plan.Spec, c, time.Now()) == nil {
			nextHint = fmt.Sprintf("hauntty ensure '{{%s}}' --rehearse=%s   (the canary of %s)", handle, l.Machines[0], c)
			break
		}
	}
	return nil
}

// printRehearsal writes a rehearsal, step by step.
func printRehearsal(spec *ensureSpec, out rehearsalOutput) {
	fmt.Printf("# hauntty ensure rehearsal %s spec=%s on %s (cohort %s)\n", spec.Name, out.Spec, out.Machine, out.Cohort)
	for _, s := range out.Proof.Steps {
		fmt.Printf("%s: %s\n", s.Step, stepText(s.stepResult))
	}
	for _, f := range out.Proof.Files {
		fmt.Printf("file %s %s → %s%s\n", f.Path, digestText(f.Before), digestText(f.After), attrsText(f))
	}
	if out.Held {
		fmt.Printf("# rehearsed: changed, already on a second pass, undone, left as found — it stands for cohort %s until %s\n", out.Cohort, out.Until)
		return
	}
	fmt.Printf("# not rehearsed: failed at %s reason=%s; undo: %s — nothing rolls out on this spec\n", out.FailedAt, census.FlatQuote(census.FlatNote(out.Why)), firstNonEmpty(out.Proof.Undo, "nothing to undo"))
}

// stepText is one step's result in a few words.
func stepText(r stepResult) string {
	if r.ok() {
		t := "rc=0"
		if len(r.Out) == 1 && strings.HasPrefix(r.Out[0], "sha256:") {
			d, rest, _ := strings.Cut(strings.TrimPrefix(r.Out[0], "sha256:"), " ")
			t = digestText(d)
			if rest != "" {
				t += " " + rest
			}
		} else if len(r.Out) == 1 && strings.HasPrefix(r.Out[0], "absent") {
			t = r.Out[0]
		}
		return t
	}
	return r.why()
}

// attrsText is a file's owner, group and mode in a proof line, with a blank
// before it: once when they are the same before and after.
func attrsText(f fileProof) string {
	switch {
	case f.BeforeAttrs == f.AfterAttrs && f.AfterAttrs != "":
		return " " + f.AfterAttrs + " (kept)"
	case f.BeforeAttrs == "" && f.AfterAttrs == "":
		return ""
	}
	return " " + firstNonEmpty(f.BeforeAttrs, "-") + "→" + firstNonEmpty(f.AfterAttrs, "-")
}

func digestText(d string) string {
	if d == "absent" || d == "" {
		return "absent"
	}
	return shortDigest(d)
}

// rolloutOutput is a roll-out (or an undo) as --json prints it.
type rolloutOutput struct {
	Handle    string         `json:"handle,omitempty"`
	Change    string         `json:"change"` // the change's id: what hauntty undo takes besides the handle
	Record    string         `json:"record"` // the directory its undo data is in
	Name      string         `json:"name"`
	Spec      string         `json:"spec"`
	Plan      string         `json:"plan,omitempty"`
	UndoOf    string         `json:"undo_of,omitempty"`
	Rehearsed []string       `json:"rehearsed,omitempty"` // the rehearsed machine and when, per cohort
	Canaries  []string       `json:"canaries,omitempty"`  // one per cohort: the first waves, each alone
	Waves     [][]string     `json:"waves"`
	Stopped   string         `json:"stopped,omitempty"`
	Proof     []string       `json:"proof"`
	NotShown  string         `json:"not_shown"`
	Machines  []machineProof `json:"machines"`
}

// convergeRecord is what a proof [cN] of ensure keeps besides its lines.
type convergeRecord struct {
	Change    string         `json:"change"` // the change record: of the roll-out, also in the proof of its undo
	Spec      string         `json:"spec"`
	Targets   string         `json:"targets,omitempty"` // the plan's targets
	Name      string         `json:"name"`
	Plan      string         `json:"plan,omitempty"`
	UndoOf    string         `json:"undo_of,omitempty"`
	Rehearsed []string       `json:"rehearsed,omitempty"`
	NotShown  string         `json:"not_shown"`
	Machines  []machineProof `json:"machines"`
}

func (o *ensureOptions) rollOut(rec handleRecord, handle string, spec *ensureSpec, machines []string) error {
	// NEVER SHIP TO A COHORT WHAT WAS NOT REHEARSED ON ITS CANARY.
	cohorts := map[string][]string{}
	for _, m := range machines {
		c := rec.Plan.Machines[m].Cohort
		cohorts[c] = append(cohorts[c], m)
	}
	names := make([]string, 0, len(cohorts))
	for c := range cohorts {
		names = append(names, c)
	}
	sort.Strings(names)
	var missing, commands []string
	var rehearsed []string
	var canaries []string // one of each cohort
	now := time.Now()
	for _, c := range names {
		r := rehearsalFor(rec.Plan.Spec, c, now)
		if r == nil {
			ms := cohorts[c]
			census.SortMachines(ms)
			cmd := fmt.Sprintf("hauntty ensure '{{%s}}' --rehearse=%s", handle, ms[0])
			missing = append(missing, fmt.Sprintf("cohort %s (%d machine(s)): %s", c, len(ms), cmd))
			commands = append(commands, cmd)
			continue
		}
		rehearsed = append(rehearsed, r.Machine+"@"+r.At)
		// The rehearsed machine, or the cohort's first when it is not among
		// the machines of this roll-out (it is already as wanted, or a line of
		// the plan without it was named).
		canary := r.Machine
		if !slices.Contains(cohorts[c], canary) {
			census.SortMachines(cohorts[c])
			canary = cohorts[c][0]
		}
		canaries = append(canaries, canary)
	}
	if len(missing) > 0 {
		return &codedError{Code: "not_rehearsed", Msg: fmt.Sprintf("nothing was changed: %d cohort(s) of the plan [%s] have no standing rehearsal of %s %s — a change is shipped only to a cohort it was rehearsed on:\n  %s",
			len(missing), handle, spec.Name, shortDigest(rec.Plan.Spec), strings.Join(missing, "\n  ")),
			Hint: commands[0]}
	}
	rs, ms, err := o.resolveMachines(rec, machines)
	if err != nil {
		return err
	}
	// Every machine of the plan has its place in the waves, also one that
	// cannot be reached now: as a canary it is the evidence that is missing.
	unread := map[string]string{}
	at := map[string]*ensureMachine{}
	for _, m := range ms {
		at[m.Path] = m
		if why := rs.why(m.Path); why != "" && !(strings.Contains(why, "guest-exec is disabled") && !spec.needsCommands(m.native)) {
			unread[m.Path] = why
		}
	}
	census.SortMachines(canaries)
	census.SortMachines(machines)
	order := make([]*ensureMachine, 0, len(machines))
	for _, x := range append(slices.Clone(canaries), machines...) {
		if len(order) >= len(canaries) && slices.Contains(canaries, x) {
			continue
		}
		m := at[x]
		if m == nil {
			m = &ensureMachine{Path: x}
			unread[x] = firstNonEmpty(rs.why(x), "not reached")
		}
		order = append(order, m)
	}
	markChanged(rs.refs())
	wave := o.wave
	if wave == 0 {
		wave = o.window()
	}
	conv := newConverger(spec, o.timeout)
	proofs := map[string]machineProof{}
	undos := map[string]*machineUndo{}
	cs, err := newChange(changeRecordFile{Kind: kindRollout, Name: spec.Name, Spec: rec.Plan.Spec, Change: spec, Plan: handle, Targets: rec.Plan.Targets, Hosts: rs.hostsMap()})
	if err != nil {
		return noRecord(err)
	}
	defer cs.close()
	conv.keep = cs.keep
	cs.announce()
	stop := newStopper(cs)
	defer stop.close()
	w := &waveRun{canaries: canaries, alone: len(canaries), size: wave, maxFail: o.maxFail, stop: stop, proofs: proofs,
		good: func(p machineProof) bool { return p.Outcome == "changed" || p.Outcome == "already" }}
	w.do = func(batch []*ensureMachine) {
		type res struct {
			p machineProof
			u *machineUndo
		}
		rr := eachMachine(batch, wave, func(m *ensureMachine) res {
			if why := stop.stopped(); why != "" {
				return res{p: machineProof{Machine: m.Path, Outcome: "not-started", Why: why}}
			}
			if why := unread[m.Path]; why != "" {
				return res{p: machineProof{Machine: m.Path, Outcome: "unread", Why: why}}
			}
			p, u := conv.converge(m, false)
			if spec.VerifyQuery == "" || p.Outcome != "changed" {
				conv.ended(&p, u) // else the query says how it ended
			}
			return res{p, u}
		})
		for k, m := range batch {
			proofs[m.Path], undos[m.Path] = rr[k].p, rr[k].u
		}
		if spec.VerifyQuery != "" {
			o.verifyByQuery(rs, conv, batch, proofs, undos)
		}
	}
	w.run(order)
	var all []machineProof
	for _, m := range machines {
		all = append(all, proofs[m])
	}
	sort.SliceStable(all, func(i, j int) bool { return census.GuestLess(all[i].Machine, all[j].Machine) })
	cr := &convergeRecord{Change: cs.ID, Spec: rec.Plan.Spec, Targets: rec.Plan.Targets, Name: spec.Name, Plan: handle, Rehearsed: rehearsed, NotShown: spec.NotShown, Machines: all}
	head := fmt.Sprintf("# proof: ensure %s spec=%s plan=[%s] rehearsed on %s   on %d machine(s)", spec.Name, shortDigest(rec.Plan.Spec), handle, strings.Join(rehearsed, " "), len(machines))
	return o.finishProof(rs, spec, cr, head, w, cs)
}

// noRecord refuses a call that would change a machine with no record.
func noRecord(err error) error {
	return &codedError{Code: "state_unwritable", Msg: "the change record, which an undo needs, could not be made (" + oneLineErr(err) + "): nothing was changed"}
}

// askAfter takes the census query of a spec's verify on these machines now.
func (o *ensureOptions) askAfter(rs *resolved, spec *ensureSpec, paths []string) (machineStates, error) {
	q, err := census.ParseAsk(spec.VerifyQuery)
	if err != nil {
		return machineStates{}, err
	}
	return o.fo.proofCollect(rs.only(paths), q)
}

// verifyByQuery takes the census query of a spec's verify on the machines
// of a wave that changed: a machine it does not name failed at verify (and
// is undone), one it could not read is unverified.
func (o *ensureOptions) verifyByQuery(rs *resolved, conv *converger, batch []*ensureMachine, proofs map[string]machineProof, undos map[string]*machineUndo) {
	var changed []string
	for _, m := range batch {
		if proofs[m.Path].Outcome == "changed" {
			changed = append(changed, m.Path)
		}
	}
	if len(changed) == 0 {
		return
	}
	after, err := o.askAfter(rs, conv.spec, changed)
	for _, m := range batch {
		p := proofs[m.Path]
		if p.Outcome != "changed" {
			continue
		}
		at := time.Now()
		switch {
		case err != nil:
			p.Outcome, p.Why = "unverified", "verify "+conv.spec.VerifyQuery+": the census failed: "+oneLineErr(err)
		case after.unread[m.Path] != "":
			p.Outcome, p.Why = "unverified", "verify "+conv.spec.VerifyQuery+": not read: "+after.unread[m.Path]
		case after.state[m.Path] == "":
			p.Outcome, p.Why = "unverified", "verify "+conv.spec.VerifyQuery+": the census says nothing of it"
		case after.state[m.Path] == "(none)":
			conv.note(&p, "verify "+conv.spec.VerifyQuery, at, errors.New("not named by the census"))
			conv.failed(m, &p, undos[m.Path], "verify", "the census does not answer "+conv.spec.VerifyQuery+" for it")
		default:
			conv.note(&p, "verify "+conv.spec.VerifyQuery, at, nil, after.state[m.Path])
		}
		conv.ended(&p, undos[m.Path])
		proofs[m.Path] = p
	}
}

// only is the list cut to these machines.
func (rs *resolved) only(paths []string) *resolved {
	keep := map[string]bool{}
	for _, p := range paths {
		keep[p] = true
	}
	out := &resolved{ft: rs.ft, plan: rs.plan, rootErr: rs.rootErr}
	for _, h := range rs.hosts {
		spec := *h.spec
		nh := *h
		nh.spec = &spec
		nh.spec.Whole = h.spec.Whole && keep[h.label]
		nh.guests = nil
		for _, g := range h.guests {
			if keep[h.label+"/"+g] {
				nh.guests = append(nh.guests, g)
			}
		}
		if nh.spec.Whole || len(nh.guests) > 0 {
			out.hosts = append(out.hosts, &nh)
		}
	}
	return out
}

// outcomeText is how a proof line names an outcome.
func outcomeText(p machineProof) string {
	if p.NotCompared {
		p.NotCompared = false
		return outcomeText(p) + "; the state the change left was not recorded, so it was not compared before restoring, and an edit made since would have been overwritten"
	}
	switch p.Outcome {
	case "changed":
		return "changed and verified"
	case "already":
		if p.Undo != "" {
			return "already " + p.Undo + ": nothing to do" // an undo's
		}
		return "already"
	case "undone":
		return firstNonEmpty(p.Undo, undone) // or undoneAgain
	case "failed":
		t := "failed at " + p.FailedAt
		if p.Undo == "undone" {
			t += ", undone"
		} else if p.Undo != "" {
			t += ", " + p.Undo
		}
		return t
	case "unknown":
		return "unknown at " + p.FailedAt + ": it may still be running there, and the machine was not put back"
	case "cannot":
		return "cannot apply"
	case "not-started":
		return "not started"
	case "unverified":
		return firstNonEmpty(p.Undo, "changed, not verified") // an undo's: differsAgain
	}
	return "unread"
}

// detailText is the part of a machine's proof that two machines share when
// the change did the same there: the check's codes, the state's digests,
// each file's digests, the results of validate and reload.
func detailText(p machineProof) string {
	var parts []string
	rc := func(r *int) string {
		if r == nil {
			return "-"
		}
		return fmt.Sprint(*r)
	}
	if p.CheckBefore != nil || p.CheckAfter != nil {
		parts = append(parts, "check rc="+rc(p.CheckBefore)+"→"+rc(p.CheckAfter))
	}
	if p.StateBefore != "" {
		after := "-" // not captured: the change did not get there
		if p.StateAfter != "" {
			after = shortDigest(p.StateAfter)
		}
		parts = append(parts, "state "+shortDigest(p.StateBefore)+"→"+after)
	}
	for _, f := range p.Files {
		parts = append(parts, f.Path+" "+digestText(f.Before)+"→"+digestText(f.After)+attrsText(f))
	}
	for _, s := range p.Steps {
		if s.Step == "validate" || s.Step == "reload" || s.Step == "undo validate" || s.Step == "undo reload" {
			parts = append(parts, s.Step+" "+stepText(s.stepResult))
		}
	}
	if p.Route != "" {
		parts = append(parts, "via="+p.Route)
	}
	return strings.Join(parts, " · ")
}

// finishProof prints and records a roll-out's (or an undo's) proof.
func (o *ensureOptions) finishProof(rs *resolved, spec *ensureSpec, cr *convergeRecord, head string, w *waveRun, cs *changeStore) error {
	rec := changeRecord{Query: "ensure " + spec.Name, Command: "hauntty ensure " + spec.Name + " " + shortDigest(cr.Spec), Taken: stamp(time.Now()), Converge: cr}
	if cr.UndoOf != "" {
		rec.Command = "hauntty undo " + changeRef(cr.UndoOf)
	}
	type gk struct {
		rank      int // what went well first
		text, why string
	}
	ranks := map[string]int{"changed": 0, "undone": 0, "already": 1}
	groups := map[gk][]string{}
	var order []gk
	details := map[string][]string{}
	var dorder []string
	total := len(cr.Machines)
	for _, p := range cr.Machines {
		why := ""
		switch p.Outcome {
		case "changed", "undone":
			rec.Changed = append(rec.Changed, p.Machine)
		case "already":
			rec.Unchanged = append(rec.Unchanged, p.Machine)
		case "unread", "unverified":
			rec.Unread = append(rec.Unread, p.Machine)
			why = p.Why
		default:
			rec.Failed = append(rec.Failed, p.Machine)
			why = p.Why
		}
		rank, ok := ranks[p.Outcome]
		if !ok {
			rank = 2
		}
		k := gk{rank, outcomeText(p), why}
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], p.Machine)
		if p.Outcome == "changed" || p.Outcome == "undone" || p.Outcome == "failed" || p.Outcome == "unknown" {
			d := detailText(p)
			if d == "" {
				continue
			}
			if details[d] == nil {
				dorder = append(dorder, d)
			}
			details[d] = append(details[d], p.Machine)
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].rank < order[j].rank })
	line := func(s string) {
		rec.Proof = append(rec.Proof, s)
	}
	line(head)
	for _, k := range order {
		l := fmt.Sprintf("%d/%d %s", len(groups[k]), total, k.text)
		if k.why != "" {
			l += " reason=" + census.FlatQuote(census.FlatNote(k.why))
		}
		line(l + "   on: " + strings.Join(census.CompressMachines(groups[k]), " "))
	}
	for _, d := range dorder {
		line("detail: " + d + "   on: " + strings.Join(census.CompressMachines(details[d]), " "))
	}
	notShown := firstNonEmpty(cr.NotShown, "(not stated)")
	if len(spec.Files) > 0 {
		notShown += "; of a file, its bytes, owner, group and mode are compared, and nothing else (ACLs, extended attributes, hard links, times)"
	}
	if spec.Apply != "" && spec.Capture == "" && slices.ContainsFunc(cr.Machines, func(p machineProof) bool { return p.Undo == undone || p.Undo == undoneAgain }) {
		notShown += "; the change has no capture: that its apply was undone is the check's word alone"
	}
	line("not shown: " + notShown)
	h := recordProof(rec, rec.Taken, rs.hostsMap())
	if cr.UndoOf == "" {
		if err := cs.end(h); err != nil {
			fmt.Fprintf(os.Stderr, "hauntty: warning: the proof's name is not in the change record (%s): hauntty undo %s takes it back\n", oneLineErr(err), cs.ID)
		}
	}
	waves, stopped := w.waves, w.stopped
	out := rolloutOutput{Handle: h, Change: cs.ID, Record: cs.dir, Name: spec.Name, Spec: shortDigest(cr.Spec), Plan: cr.Plan, UndoOf: cr.UndoOf, Rehearsed: cr.Rehearsed,
		Canaries: w.canaries, Waves: waves, Stopped: stopped, Proof: rec.Proof, NotShown: cr.NotShown, Machines: cr.Machines}
	if o.json {
		printJSON(out)
	} else {
		for i, names := range waves {
			label := fmt.Sprintf("wave %d", i+1)
			if i < len(w.canaries) {
				label += " (canary)"
			}
			fmt.Printf("# %s: %s\n", label, strings.Join(census.CompressMachines(names), " "))
		}
		if stopped != "" {
			fmt.Printf("# %s: no further wave started\n", stopped)
		}
		for _, l := range rec.Proof {
			fmt.Println(l)
		}
		if h != "" {
			undo := ""
			if cr.UndoOf == "" {
				undo = "; hauntty undo '{{" + h + "}}' takes it back"
			}
			fmt.Printf("# [%s] {{%s}} the machines it changed, {{%s.proof}} these lines, {{%s.failed}}, {{%s.unchanged}}, {{%s.u}}%s\n", h, h, h, h, h, h, undo)
		}
		if cr.UndoOf == "" {
			fmt.Printf("# change %s: its undo data is in %s (hauntty undo %s, from any session of this account)\n", cs.ID, cs.dir, cs.ID)
		} else {
			if left := cs.mayDiffer(); len(left) > 0 {
				fmt.Printf("# change %s: still to be taken back on %d machine(s): %s\n", cs.ID, len(left), strings.Join(census.CompressMachines(left), " "))
			}
			if late := cs.landLater(); len(late) > 0 {
				fmt.Printf("# %s was unknown once, and what was sent may still land there: hauntty undo %s compares it again\n", strings.Join(census.CompressMachines(late), " "), cs.ID)
			}
		}
	}
	if h != "" {
		nextHint = "hauntty changed " + firstNonEmpty(cr.Targets, rs.ft.quoted()) + "   (every census difference since your first look: this change's, and no other)"
	}
	switch {
	case len(rec.Failed) > 0:
		return &ExitError{Code: 1, Silent: true}
	case len(rec.Unread) > 0:
		return &ExitError{Code: 3, Silent: true}
	}
	return nil
}

// waveRun is machines worked on in waves: the ones that go alone, then
// waves of a size, until too many failed or a signal came.
type waveRun struct {
	canaries []string // a roll-out's, one of each cohort
	alone    int      // how many of the first machines each go alone
	size     int
	maxFail  int
	stop     *stopper
	// do works on one wave and leaves a proof of every machine of it.
	do     func([]*ensureMachine)
	proofs map[string]machineProof
	// good is what lets the next wave start. Any other outcome counts
	// against maxFail: a machine nobody could read or verify is no evidence
	// that the change is right. In a roll-out maxFail is for the waves after
	// the canaries, and for no unknown machine (halt).
	good func(machineProof) bool

	waves   [][]string
	stopped string // why no further wave started
}

// halt is why a wave of a roll-out stops it whatever maxFail says ("" = it
// does not). A canary is the evidence the waves go by. Under an unknown
// machine something may still be running. An undo has no canaries, and one
// machine must not keep the others changed: maxFail counts all of them.
func (w *waveRun) halt(batch []*ensureMachine, canary bool) string {
	if len(w.canaries) == 0 {
		return ""
	}
	var unknown []string
	for _, m := range batch {
		if w.proofs[m.Path].Outcome == "unknown" {
			unknown = append(unknown, m.Path)
		}
	}
	const flag = "--max-fail does not count "
	if len(unknown) > 0 {
		is, it := "is", "it"
		if len(unknown) > 1 {
			is, it = "are", "them"
		}
		return fmt.Sprintf("stopped: %s %s unknown, and what was sent may still be running there (%s%s)", strings.Join(census.CompressMachines(unknown), " "), is, flag, it)
	}
	if p := w.proofs[batch[0].Path]; canary && !w.good(p) && p.Outcome != "not-started" {
		how := map[string]string{"unread": "was not read", "unverified": "was not verified", "cannot": "cannot take the change"}[p.Outcome]
		return fmt.Sprintf("stopped: the canary %s %s (%scanaries)", p.Machine, firstNonEmpty(how, "failed"), flag)
	}
	return ""
}

func (w *waveRun) run(ms []*ensureMachine) {
	bad, unseen := 0, 0 // unseen: the ones of bad that did not fail, but were not read or not verified
	halt := ""
	for i := 0; i < len(ms); {
		if w.stopped = firstNonEmpty(w.stop.stopped(), halt); w.stopped == "" && bad > w.maxFail {
			what := "failure(s)"
			if unseen == bad {
				what = "machine(s) not verified"
			} else if unseen > 0 {
				what = "machine(s) that failed or were not verified"
			}
			w.stopped = fmt.Sprintf("stopped after %d %s (--max-fail %d)", bad, what, w.maxFail)
		}
		if w.stopped != "" {
			for _, m := range ms[i:] {
				w.proofs[m.Path] = machineProof{Machine: m.Path, Outcome: "not-started", Why: w.stopped}
			}
			return
		}
		n := w.size
		if i < w.alone {
			n = 1
		}
		batch := ms[i:min(i+n, len(ms))]
		w.do(batch)
		halt = w.halt(batch, i < w.alone)
		i += len(batch)
		var names []string
		for _, m := range batch {
			p := w.proofs[m.Path]
			if p.Outcome == "not-started" {
				w.stopped = p.Why
				continue
			}
			names = append(names, m.Path)
			if !w.good(p) {
				bad++
				if p.Outcome == "unread" || p.Outcome == "unverified" {
					unseen++
				}
			}
		}
		w.waves = append(w.waves, names)
	}
}
