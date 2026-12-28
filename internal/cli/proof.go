package cli

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/spf13/cobra"
)

// A change proves itself, and "what changed" needs nothing repeated.
//
// `run --change '<cmd>' --verify[='<query>']` evaluates the query on the
// list before and after the command — the same list the command runs on —
// and prints the transition grouped, one line per distinct before → after.
// A machine where the command failed, timed out or did not run, or that was
// not read before or after for the part the query is about, is its own
// line, "not verified", with the reason: never "unchanged". The proof is
// named ([c1]) for `hauntty fill`.
//
// `hauntty changed <targets>` takes a full census of the targets again and
// prints the grouped diff against the caller's first full census of exactly
// those targets (its baseline).

// changeRecord is one proof.
type changeRecord struct {
	Query     string   `json:"query,omitempty"`
	Command   string   `json:"command,omitempty"`
	Changed   []string `json:"changed"`             // machines whose answer moved
	Unchanged []string `json:"unchanged,omitempty"` // machines whose answer is what it was
	Failed    []string `json:"failed,omitempty"`    // not verified: the command failed, timed out or did not run there
	Unread    []string `json:"unread,omitempty"`    // not verified: not read before or after, for the part asked
	Proof     []string `json:"proof"`               // the lines as printed
	Taken     string   `json:"taken"`
	// Converge is set on the proof of `hauntty ensure --yes` (and of
	// `hauntty undo`): the change spec, the rehearsals it rests on, and each
	// machine's steps.
	Converge *convergeRecord `json:"converge,omitempty"`
}

// list is one of the machine lists of a change, by the form a reference
// names it with ({{c1}}, {{c1.failed}}, {{c1.unchanged}}, {{c1.u}}): what
// fill writes out and what a target names. ok is false for a form that is
// not a list of machines.
func (rec changeRecord) list(form string) (machines []string, ok bool) {
	switch form {
	case "":
		return rec.Changed, true
	case "failed":
		return rec.Failed, true
	case "unchanged":
		return rec.Unchanged, true
	case "u":
		return rec.Unread, true
	}
	return nil, false
}

// machineStates is what one query says of each machine of the list in one
// census: the facts its matching lines state ("(none)" when it has none),
// and the machines it cannot say anything about, with why.
type machineStates struct {
	state  map[string]string
	unread map[string]string
	taken  string
}

// statesOf evaluates a query machine by machine over the list.
func statesOf(doc census.Doc, rs *resolved, q *census.AskQuery) machineStates {
	paths := rs.paths()
	cut := cutTo(doc, paths)
	es := cut.Entries()
	ms := machineStates{state: map[string]string{}, unread: map[string]string{}, taken: doc.Taken()}
	readings, err := census.ReadEach(q, es, census.FacetsOfReach(doc.Reach), paths)
	if err != nil {
		for _, p := range paths {
			ms.unread[p] = err.Error()
		}
		return ms
	}
	for _, p := range paths {
		r := readings[p]
		switch {
		case !r.Read:
			ms.unread[p] = firstNonEmpty(rs.why(p), "not read")
		case r.NotRead != "":
			ms.unread[p] = r.NotRead
		default:
			f := r.Facts
			sort.Strings(f)
			ms.state[p] = strings.Join(dedupeArgs(f), "; ")
			if ms.state[p] == "" {
				ms.state[p] = "(none)"
			}
		}
	}
	return ms
}

// proofCollect takes the query's census of the list now — never a saved
// one, and it is not saved: a proof compares what is there before with what
// is there after.
func (o *frontOptions) proofCollect(rs *resolved, q *census.AskQuery) (machineStates, error) {
	doc, _, err := o.frontCollect(rs, []string{q.Raw}, collectProof, census.Facets{})
	if err != nil {
		return machineStates{}, err
	}
	return statesOf(doc, rs, q), nil
}

// runVerified is run --change … --verify: the query on the list before, the
// command, the query again after, and the transition — named [c1].
func (o *frontOptions) runVerified(ft *frontTargets, command []string) error {
	query := o.verify
	if query == verifyFromTargets {
		switch len(ft.Queries) {
		case 0:
			return &codedError{Code: "usage", Msg: "--verify needs a query, or targets that came from an answer of yours ({{a3}})",
				Hint: "hauntty run <targets> --change '<command>' --verify='<query>'"}
		case 1:
			query = ft.Queries[0]
		default:
			return &codedError{Code: "usage", Msg: fmt.Sprintf("the targets came from answers to %d different queries (%s): say which one proves the change", len(ft.Queries), strings.Join(ft.Queries, " · ")),
				Hint: "hauntty run <targets> --change '<command>' --verify='<query>'"}
		}
	}
	switch {
	case !o.change:
		return &codedError{Code: "usage", Msg: "--verify proves a change: add --change (a command that only reads has nothing to prove)"}
	case o.once:
		return &codedError{Code: "usage", Msg: "--verify looks at the targets before and after the command, and --once closes the sessions after the first look: drop --once"}
	}
	q, err := census.ParseAsk(query)
	if err != nil {
		return askExit(err, false)
	}
	rs, err := o.frontResolve(ft)
	if err != nil {
		return err
	}
	before, err := o.proofCollect(rs, q)
	if err != nil {
		return err
	}
	results, runErr := o.runOnList(rs, command)
	ran := false
	for _, r := range results {
		ran = ran || r.RC != nil
	}
	if runErr != nil && !ran {
		return runErr // nothing ran: there is nothing to prove
	}
	after, err := o.proofCollect(rs, q)
	if err != nil {
		fmt.Printf("# proof: not taken — the census after the command failed (%s); the command's own rows above are all that is known\n", census.FlatNote(err.Error()))
		return err
	}
	rec := transitions(os.Stdout, query, rs, before, after, rs.failedOf(results))
	rec.Command = strings.Join(command, " ")
	h := recordProof(rec, after.taken, rs.hostsMap())
	if h != "" {
		fmt.Printf("# [%s] {{%s}} the machines it changed, {{%s.proof}} these lines, {{%s.failed}}, {{%s.unchanged}}, {{%s.u}}\n", h, h, h, h, h, h)
	}
	// The report is filled about the same targets, collected after the
	// change: never from a census taken before it.
	nextHint = "hauntty fill " + ft.quoted() + " <template> -o <report>"
	if h != "" {
		nextHint += "   (the template writes this proof as {{" + h + ".proof}})"
	}
	return runErr
}

// failedOf is the machines of the list where the command failed, timed out
// or did not run, and why — with its exit code. A machine of the list with
// no row at all did not run.
func (rs *resolved) failedOf(results []eachResult) map[string]string {
	out := map[string]string{}
	seen := map[string]bool{}
	for _, r := range results {
		m := rs.pathOfRow(r.Target)
		seen[m] = true
		switch {
		case r.RC == nil:
			out[m] = "not run: " + firstNonEmpty(r.Error, r.ErrorCode, "no result")
		case r.TimedOut:
			out[m] = fmt.Sprintf("timed out (rc=%d)", *r.RC)
		case *r.RC != 0:
			why := fmt.Sprintf("rc=%d", *r.RC)
			if len(r.Stderr) > 0 {
				why += " " + r.Stderr[0]
			}
			out[m] = why
		}
	}
	for _, p := range rs.paths() {
		if !seen[p] {
			if _, ok := out[p]; !ok {
				out[p] = "not run: " + firstNonEmpty(rs.why(p), "no result")
			}
		}
	}
	return out
}

// pathOfRow is the machine of the list a fan-out row is about: a guest row
// is <host>/<guest> already; a host row names the host as its session
// reports it, which is matched to the list by that session.
func (rs *resolved) pathOfRow(target string) string {
	if strings.Contains(target, "/") {
		return target
	}
	for _, h := range rs.hosts {
		if target == h.label || h.t.Err == nil && target == targetHost(h.t.Info, h.t.Ref) || target == h.ref {
			return h.label
		}
	}
	return target
}

// transitions prints the proof over the list: one line per distinct
// change, the machines where nothing changed, and every machine that cannot
// be verified, with why.
func transitions(w io.Writer, query string, rs *resolved, before, after machineStates, failed map[string]string) changeRecord {
	rec := changeRecord{Query: query, Taken: time.Now().UTC().Format(time.RFC3339)}
	paths := rs.paths()
	total := len(paths)
	groups := map[string][]string{}
	var keys []string
	notVerified := map[string][]string{}
	var whys []string
	note := func(why, m string) {
		if notVerified[why] == nil {
			whys = append(whys, why)
		}
		notVerified[why] = append(notVerified[why], m)
	}
	rcs := map[string]int{}
	for _, p := range paths {
		why := failed[p]
		switch {
		case why == "":
			rcs["rc=0"]++
		case strings.HasPrefix(why, "not run"):
			rcs["not run"]++
		case strings.HasPrefix(why, "timed out"):
			rcs["timed out"]++
		default:
			rcs[strings.Fields(why)[0]]++
		}
		b, okB := before.state[p]
		a, okA := after.state[p]
		switch {
		case why != "":
			rec.Failed = append(rec.Failed, p)
			note(why, p)
		case !okB || !okA:
			u := firstNonEmpty(before.unread[p], after.unread[p], "not read")
			rec.Unread = append(rec.Unread, p)
			note("not read: "+u, p)
		case a == b:
			rec.Unchanged = append(rec.Unchanged, p)
		default:
			key := b + " → " + a
			if groups[key] == nil {
				keys = append(keys, key)
			}
			groups[key] = append(groups[key], p)
			rec.Changed = append(rec.Changed, p)
		}
	}
	sort.SliceStable(keys, func(i, j int) bool { return len(groups[keys[i]]) > len(groups[keys[j]]) })
	line := func(s string) {
		rec.Proof = append(rec.Proof, s)
		fmt.Fprintln(w, s)
	}
	codes := make([]string, 0, len(rcs))
	for c := range rcs {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	var rcText []string
	for _, c := range codes {
		rcText = append(rcText, fmt.Sprintf("%s on %d", c, rcs[c]))
	}
	line(fmt.Sprintf("# proof: %s   before → after on %d machine(s); the command: %s", query, total, strings.Join(rcText, " · ")))
	for _, k := range keys {
		line(fmt.Sprintf("%d/%d %s   on: %s", len(groups[k]), total, k, strings.Join(census.CompressMachines(groups[k]), " ")))
	}
	if len(rec.Unchanged) > 0 {
		line(fmt.Sprintf("%d/%d unchanged   on: %s", len(rec.Unchanged), total, strings.Join(census.CompressMachines(rec.Unchanged), " ")))
	}
	for _, why := range whys {
		line(fmt.Sprintf("%d/%d not verified reason=%s   on: %s", len(notVerified[why]), total, census.FlatQuote(census.FlatNote(why)), strings.Join(census.CompressMachines(notVerified[why]), " ")))
	}
	return rec
}

// ------------------------------------------------------------- baseline

var baselineCmd = &cobra.Command{
	Use:   "baseline [<targets>]",
	Short: "Which census is your baseline for these targets: your first full census of exactly them (what `hauntty changed` compares with)",
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			first := map[string]bool{}
			for _, r := range loadFrontRecords() {
				if first[r.Key] {
					continue
				}
				first[r.Key] = true
				fmt.Printf("targets=%s taken=%s reach=%s census=%s%s\n", census.FlatQuote(r.Key), r.Taken, r.Reach, r.JSON, goneNote(r.JSON))
			}
			if len(first) == 0 {
				fmt.Println("# no baseline yet: your first `hauntty ask <targets> …` on a set of targets takes it")
			}
			return nil
		}
		ft, err := parseTargets(args, nil)
		if err != nil {
			return err
		}
		b := baselineOf(ft.key())
		if b == nil {
			fmt.Printf("# no baseline for %s: your first `hauntty ask %s '<query>'` takes it\n", ft, ft.quoted())
			return nil
		}
		fmt.Printf("targets=%s taken=%s reach=%s census=%s%s\n", census.FlatQuote(b.Key), b.Taken, b.Reach, b.JSON, goneNote(b.JSON))
		return nil
	},
}

// notCompared is every machine of the list read neither in the baseline nor
// now, by reason: a machine that stopped or started being read has its own
// line in the diff (readability). The reason is this look's; when the
// baseline gave another, it is kept beside it (was) — on this line only:
// a changed reason is not a change of the machine.
func notCompared(rs *resolved, b *frontRecord, old, cur []census.FlatEntry) ([]census.DiffNotCompared, int) {
	oldRead, curRead := census.ReadMachines(old), census.ReadMachines(cur)
	oldWhy, curWhy := unreadReasons(old), unreadReasons(cur)
	type key struct{ now, was string }
	byWhy := map[key][]string{}
	n := 0
	for _, p := range rs.paths() {
		if oldRead[p] || curRead[p] {
			continue
		}
		now := firstNonEmpty(rs.why(p), curWhy[p])
		then := firstNonEmpty(b.Why[p], oldWhy[p])
		k := key{now: firstNonEmpty(now, then, "not read at the baseline or now")}
		if now != "" && then != "" && then != now {
			k.was = then
		}
		byWhy[k] = append(byWhy[k], p)
		n++
	}
	keys := make([]key, 0, len(byWhy))
	for k := range byWhy {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].now != keys[j].now {
			return keys[i].now < keys[j].now
		}
		return keys[i].was < keys[j].was
	})
	var out []census.DiffNotCompared
	for _, k := range keys {
		out = append(out, census.DiffNotCompared{Reason: k.now, Was: k.was, Machines: byWhy[k]})
	}
	return out, n
}

// unreadReasons is, per machine of a flat view, the census's own reason its
// contents were not read (its first blind line, without the "contents not
// censused — " every such reason starts with).
func unreadReasons(es []census.FlatEntry) map[string]string {
	byPath := map[string][]census.FlatEntry{}
	for _, e := range es {
		if e.Kind == "blind" {
			byPath[e.Path] = append(byPath[e.Path], e)
		}
	}
	out := map[string]string{}
	for p, bs := range byPath {
		out[p] = strings.TrimPrefix(census.BlindReason(bs), "contents not censused — ")
	}
	return out
}

// goneNote marks a baseline whose file was removed.
func goneNote(file string) string {
	if fileExists(file) {
		return ""
	}
	return " gone=true"
}

// newChangedCmd is `hauntty changed`, its flags bound to fo.
func newChangedCmd(fo *frontOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "changed <targets>",
		Short: "What changed on these targets since your first look at them: a full census now, diffed with your baseline",
		Long: `What changed on a set of targets since your baseline: your first full
census of exactly these targets (taken by your first 'hauntty ask' on them;
'hauntty baseline <targets>' names it). A full census of the targets is
taken now, with the baseline's facets, and the grouped diff of the two is
printed — the same diff as 'hauntty inventory --diff'.

--guest-parallel bounds the guests in flight per hypervisor. There is no
-t: each guest of the census is bounded by the census's own limits (each
agent call, each command of the probe, the guest's whole census), and a
guest past them is named unread with the reason.

  hauntty changed 'hv1/*' hv2`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			frontRetry = func(ts []string) string { return "hauntty changed " + quoteAll(ts) }
			ft, err := fo.frontBegin(args, fanMaxAgeDefault)
			if err != nil {
				return err
			}
			if err := fo.checkScope(ft); err != nil {
				return err
			}
			b := baselineOf(ft.key())
			if b == nil {
				return &codedError{Code: "no_baseline", Msg: fmt.Sprintf("no baseline of yours for %s: a baseline is your first full census of exactly these targets", ft),
					Hint: fmt.Sprintf("ask first: hauntty ask %s '<query>' --max-age 0   (then, after a change: hauntty changed %s)", ft.quoted(), ft.quoted())}
			}
			if !fileExists(b.JSON) {
				// Never the next census in its place: changes since the first
				// look would go unreported without a word.
				forgetBaseline(ft.key())
				return &codedError{Code: "baseline_missing", Msg: fmt.Sprintf("your baseline for %s (taken=%s) was removed: what changed since then cannot be shown — its record is dropped, so the next full census of these targets is the new baseline", ft, b.Taken),
					Hint: fmt.Sprintf("hauntty ask %s '<query>' --max-age 0   (takes the new baseline; later: hauntty changed %s)", ft.quoted(), ft.quoted())}
			}
			rs, err := fo.frontResolve(ft)
			if err != nil {
				return err
			}
			// The baseline's facets are collected again, so that a fact it
			// has is never read as removed.
			defer func() { frontSource, frontCollected = "", "" }()
			frontSource = "collected"
			doc, file, err := fo.frontCollect(rs, nil, collectFull, census.FacetsOfReach(b.Reach))
			if err != nil {
				return err
			}
			base, err := loadCensusDoc(b.JSON)
			if err != nil {
				return &codedError{Code: "census_unreadable", Msg: "baseline: " + err.Error()}
			}
			old := cutTo(base, b.Paths).Entries()
			cur := cutTo(doc, rs.paths()).Entries()
			d := census.DiffFlatOpts(old, cur, census.DiffOpts{})
			d.Baseline, d.BaselineTaken, d.Taken, d.Saved = b.JSON, base.Taken(), doc.Taken(), file
			d.NotCompared, d.Summary.NotCompared = notCompared(rs, b, old, cur)
			o := census.DiffTextOpts{Compact: agentOut}
			switch {
			case fo.json:
				printJSON(d)
			case len(rs.paths()) >= census.DedupMin:
				census.WriteDiffGrouped(os.Stdout, d, o)
			default:
				census.WriteDiffText(os.Stdout, d, o)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&fo.json, "json", false, "The diff as one JSON object")
	cmd.Flags().StringVar(&fo.hostsFile, "hosts-file", "", "Read (more) targets from a file, one or several per line")
	fo.scope.bindParallel(cmd.Flags())
	return cmd
}

var changedCmd = newChangedCmd(&frontOptions{})

func init() {
	rootCmd.AddCommand(baselineCmd, changedCmd)
}
