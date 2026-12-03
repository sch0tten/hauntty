package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// The census is the buffer: `--from last`, and the newest
// saved census as the default for `--ask` and `--on-ask` with no target.

func TestFromLast(t *testing.T) {
	var ff fanTargetFlags
	o := withCensusFlags(t)
	o.scope = withScope(t, "", "")
	reset := func() {
		o.flat, o.byFact, o.summary, o.diff, o.json, o.tree, o.self, o.fullNames, o.all = false, false, false, false, false, false, false, false, false
		o.asks, o.level, o.queries, o.each, o.session, o.from, o.maxAge, o.fromLast = nil, "", nil, "", "", "", invMaxAgeDefault, nil
	}
	run := func() (string, error) {
		var err error
		out := censustest.CaptureStdout(t, func() {
			if err = o.validate(nil); err == nil {
				err = o.run(nil)
			}
		})
		return out, err
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HAUNTTY_SID", "")
	var ce *codedError

	// Nothing saved yet: refused, with the call that takes a census.
	reset()
	o.asks = []string{"port tcp/22"}
	if _, err := run(); !errors.As(err, &ce) || ce.Code != "census_missing" || !strings.Contains(ce.Hint, "hauntty inventory --connect <host>") {
		t.Fatalf("no census saved: %v", err)
	}
	reset()
	o.from = "last"
	if _, err := run(); !errors.As(err, &ce) || ce.Code != "census_missing" {
		t.Errorf("--from last with nothing saved: %v", err)
	}

	// Two censuses of two names; the newest is "last", whoever took it.
	now := time.Now()
	older := synthDoc(4, false)
	older.Fleet.TakenAt = now.Add(-30 * time.Minute).UTC().Format(time.RFC3339)
	p1, err := saveCensus("a-hv1+a-hv2", older, now.Add(-30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	rememberLastCensus(p1, "a-hv1+a-hv2", []string{"a-hv1", "a-hv2"}, older, true)
	newer := synthDoc(30, false)
	newer.Fleet.TakenAt = now.Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	p2, err := saveCensus("x-hv1+x-hv2", newer, now.Add(-2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	rememberLastCensus(p2, "x-hv1+x-hv2", []string{"X-hv1", "X-hv2"}, newer, true)

	// A question with no target is asked of it; the header says which and how old.
	reset()
	o.asks = []string{"count ctr>=3", "not port tcp/22"}
	out, err := run()
	if err != nil {
		t.Fatal(err)
	}
	first := strings.SplitN(out, "\n", 2)[0]
	censustest.MustContain(t, first, "# hauntty census ask v1 ", " saved="+p2+" ", " asks=2 age=2m")
	censustest.MustContain(t, out, " 5/58 count ctr=4   on: ", " 2/58 not port tcp/22   on: hv1/vm-008 hv2/vm-046\n")
	if err := census.ValidateCommentLine(first); err != nil {
		t.Errorf("the header with age= is not a line of the contract: %v", err)
	}
	// --from last reprints the digest.
	reset()
	o.from = "last"
	out, err = run()
	if err != nil || !strings.HasPrefix(out, "# hauntty census by-fact v2 ") || !strings.Contains(strings.SplitN(out, "\n", 2)[0], " age=2m") {
		t.Errorf("--from last: %v\n%.300s", err, out)
	}
	// A target makes it live again: -s or --each is never replaced by "last".
	reset()
	o.asks, o.each = []string{"port tcp/22"}, "x-hv1"
	if err := o.validate(nil); err != nil || o.fromLast != nil || o.from != "" {
		t.Errorf("--each --ask must stay live: from=%q last=%v err=%v", o.from, o.fromLast, err)
	}
	reset()
	o.asks, o.session = []string{"port tcp/22"}, "x-hv1"
	if err := o.validate(nil); err != nil || o.fromLast != nil {
		t.Errorf("-s --ask must stay live: %v", err)
	}
	// Older than --max-age: refused, with the live call through the same
	// sessions and the --max-age that accepts it.
	reset()
	o.asks, o.maxAge = []string{"port tcp/22"}, time.Minute
	_, err = run()
	if !errors.As(err, &ce) || ce.Code != "census_stale" || !strings.Contains(ce.Msg, "is 2m old") || !strings.Contains(ce.Hint, "hauntty inventory --each X-hv1,X-hv2 --guests --ask '<query>'") || !strings.Contains(ce.Hint, "--max-age 3m") {
		t.Errorf("a stale last census: %v / %s", err, ce.Hint)
	}
	// --max-age 0 accepts no saved census; a longer bound accepts this one.
	reset()
	o.asks, o.maxAge = []string{"port tcp/22"}, 0
	if _, err = run(); !errors.As(err, &ce) || ce.Code != "census_stale" {
		t.Errorf("--max-age 0: %v", err)
	}
	reset()
	o.asks, o.maxAge = []string{"port tcp/22"}, 24*time.Hour
	if _, err = run(); err != nil {
		t.Errorf("--max-age 24h: %v", err)
	}

	// A fan-out: --on-ask with no --each runs through the sessions that took
	// the census, and asks that census.
	ff = withFan(t, "", "count ctr>=3", "", false, false)
	each := ""
	if err := ff.implicitCensus(&each); err != nil || each != "X-hv1,X-hv2" || ff.from != strings.TrimSuffix(p2, ".flat")+".json" {
		t.Errorf("implicit fan census: each=%q from=%q err=%v", each, ff.from, err)
	}
	// With --each given, nothing is implied.
	ff = withFan(t, "", "count ctr>=3", "", false, false)
	each = "y-hv1"
	if err := ff.implicitCensus(&each); err != nil || each != "y-hv1" || ff.from != "" {
		t.Errorf("--each given: each=%q from=%q", each, ff.from)
	}
	// Acting is stricter than asking: 15 minutes by default.
	stale := synthDoc(4, false)
	stale.Fleet.TakenAt = now.Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	p3, _ := saveCensus("x-hv1+x-hv2", stale, now.Add(time.Second))
	rememberLastCensus(p3, "x-hv1+x-hv2", []string{"X-hv1", "X-hv2"}, stale, true)
	ff = withFan(t, "", "count ctr>=3", "", false, false)
	each = ""
	if err := ff.implicitCensus(&each); !errors.As(err, &ce) || ce.Code != "census_stale" || each != "" {
		t.Errorf("a fan-out on a 20-minute-old census: %v", err)
	}
	// LAST is gone (an older release wrote the tree): the newest file of any
	// label is found, a question is answered — and a fan-out, which cannot
	// know the sessions, is refused with what to pass.
	lastPath, _ := lastCensusPath()
	os.Remove(lastPath)
	l, err := findLastCensus()
	if err != nil || l.Flat != p3 || len(l.Sessions) != 0 || l.Label != "x-hv1+x-hv2" {
		t.Errorf("without LAST: %+v %v", l, err)
	}
	ff = withFan(t, "", "count ctr>=3", "", false, false)
	ff.maxAge = time.Hour
	each = ""
	if err := ff.implicitCensus(&each); !errors.As(err, &ce) || !strings.Contains(ce.Hint, "--each <session>,<session> --on-ask 'count ctr>=3'") {
		t.Errorf("a fan-out with sessions unknown: %v", err)
	}
	// LAST names a file that was pruned: the same fallback.
	os.WriteFile(lastPath, []byte(`{"flat":"/gone.flat","json":"/gone.json","sessions":["z"]}`), 0o600)
	if l, err := findLastCensus(); err != nil || l.Flat != p3 {
		t.Errorf("LAST names a file that is gone: %+v %v", l, err)
	}
	if ageText(40*time.Second) != "40s" || ageText(12*time.Minute+5*time.Second) != "12m" || ageText(3*time.Hour+10*time.Minute) != "3h10m" || ageText(-time.Second) != "0s" {
		t.Error("ageText")
	}
	if filepath.Base(lastPath) != "LAST" {
		t.Errorf("LAST lives at %s", lastPath)
	}
}

// After a run that is not --read-only, no census taken through its sessions
// before it answers: the front door collects again, every other reader
// refuses it with the call that takes a fresh one.
func TestAChangeMakesEveryCensusBeforeItStale(t *testing.T) {
	f := fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80")
	// A read-only run leaves it fresh.
	mustCLI(t, "run", "@x-hv1/web-1", "--read-only", "cat /etc/hostname")
	censustest.MustContain(t, mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80"), "source=saved")

	f.after = func(f *fakeFleet) { f.guest("hv1/web-1").inv = guestInv("web-1", 22) }
	// One target and no declaration: it may change something.
	mustCLI(t, "run", "@x-hv1/web-1", "systemctl stop nginx")

	out := mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80")
	censustest.MustContain(t, out, "source=collected", "0/2 port tcp/80")

	tpl := filepath.Join(t.TempDir(), "r.tpl")
	_ = os.WriteFile(tpl, []byte("80 on: {{ask: port tcp/80}}\n"), 0o644)
	_, _, err := runCLI(t, "fill", tpl)
	if err == nil || !strings.Contains(err.Error(), "hauntty fill <targets> <template> -o <report>") {
		t.Errorf("fill without targets on a stale census: err=%v", err)
	}
	_, _, err = runCLI(t, "inventory", "--ask", "port tcp/80")
	if err == nil || !strings.Contains(err.Error(), "no longer says what is there") {
		t.Errorf("inventory --ask on a stale census: err=%v", err)
	}
	_, _, err = runCLI(t, "inventory", "--from", "last", "--ask", "port tcp/80")
	if err == nil {
		t.Error("inventory --from last on a stale census answered")
	}
	onAsk := noFan()
	onAsk.onAsk = "port tcp/80"
	if ms, _, err := onAsk.onAskTargets([]string{"x-hv1"}); err == nil {
		t.Errorf("--on-ask chose %v from a stale census", ms)
	}
}

// An exec fan-out declares nothing: the censuses before it are stale.
func TestAnExecFanOutMakesTheCensusStale(t *testing.T) {
	fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/web-1", "port tcp/80")
	if _, err := freshLastCensus(invMaxAgeDefault, "an answer"); err != nil {
		t.Fatalf("fresh census refused: %v", err)
	}
	_, _, _ = runCLI(t, "exec", "--each", "x-hv1", "true")
	if _, err := freshLastCensus(invMaxAgeDefault, "an answer"); err == nil || !strings.Contains(err.Error(), "x-hv1") {
		t.Errorf("after an exec fan-out: %v", err)
	}
}
