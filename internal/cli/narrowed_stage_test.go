package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// asBareCommitClient is a client stamped from a tree with no tag:
// `git describe --tags --always` gives the commit alone (what e2e/run.sh
// stamps in a fresh `git init` snapshot, as local CI makes one).
func asBareCommitClient(t *testing.T) {
	t.Helper()
	savedV, savedC, savedD := Version, Commit, BuildDate
	t.Cleanup(func() { Version, Commit, BuildDate = savedV, savedC, savedD })
	Version, Commit, BuildDate = "3ae66e0", "3ae66e0", "2026-12-03T02:19:03Z"
}

// A narrowed census (a later ask's) is taken by this build's collectors in
// the caller's session. Through a daemon of this very build that worked only
// when the build's version was a release: stamped with a bare commit, the
// staging gate called the daemon "not a release", the daemon took the census
// in full, and the ask said collected=full — read in the end-to-end suite
// as a first look whose baseline had been lost.
func TestANarrowedCensusStagesThroughThisVeryBuild(t *testing.T) {
	asBareCommitClient(t)
	body := "#!/bin/sh\necho fake\n"
	bin := filepath.Join(t.TempDir(), "hauntty-linux-amd64")
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	saved := localBinary
	localBinary = func(goos, goarch string) (string, string, error) { return bin, hex.EncodeToString(sum[:]), nil }
	t.Cleanup(func() { localBinary = saved })

	d := &stagingDaemon{version: VersionString(), files: map[string]string{}, outputs: map[int][]string{},
		runOut: `{"hostname":"node01","ports":[{"proto":"tcp","addr":"0.0.0.0","port":22,"user":"root"}],"sources":[{"area":"ports","status":"ok"}],"visibility":{"complete":true,"blind_spots":[]}}`}
	sock := d.serve(t)
	o := withCensusFlags(t)
	o.collect, o.collecting = "ports", true
	if err := o.validate(nil); err != nil {
		t.Fatal(err)
	}
	if ok, why := stagingSupported(VersionString()); !ok {
		t.Errorf("this very build is refused as a daemon to stage through: %s", why)
	}
	inv, err := censusVia(t, o, sock)
	if err != nil {
		t.Fatalf("a narrowed census through a daemon of this build: %v", err)
	}
	if inv.Via != "staged-binary" {
		note := ""
		if inv.Staged != nil {
			note = inv.Staged.Note
		}
		t.Fatalf("taken by the daemon (in full), not by this build's collectors: via=%s note=%q", inv.Via, note)
	}

	// The same rule as the other capability gates: this build, or a rebuild
	// of its commit, is this code. Another bare commit is not a release and
	// not this build; two unstamped dev builds cannot be told apart.
	for ver, want := range map[string]bool{
		VersionString(): true,
		"hauntty 3ae66e0 (3ae66e0, 2026-12-04T00:00:00Z)": true,
		"hauntty 1111111 (1111111, 2026-12-03T02:19:03Z)": false,
		"hauntty dev": false,
		"":            false,
	} {
		if got, why := stagingSupported(ver); got != want {
			t.Errorf("stagingSupported(%q) = %v (%s), want %v", ver, got, why, want)
		}
	}
	Version = "dev"
	if ok, _ := stagingSupported("hauntty dev"); ok {
		t.Error("a dev daemon is taken for this dev client's build")
	}
}

// When no host of a narrowed census could be narrowed, the census is whole
// and the header says collected=full — which is also what a first look says.
// Why the narrowing was refused is said on stderr, once.
func TestAFullCensusInPlaceOfANarrowedOneSaysWhy(t *testing.T) {
	o := withCensusFlags(t)
	o.collect, o.collecting = "ports", true
	if err := o.validate(nil); err != nil {
		t.Fatal(err)
	}
	note := "not staged: the daemon's version \"hauntty 1111111 (1111111, x)\" is not a release"
	doc := census.Doc{Reach: "host+collect=ports", Fleet: &census.Fleet{Machines: []*protocol.InventoryInfo{
		{Hostname: "node01", Via: "daemon", Staged: &protocol.StagedInfo{Note: note}},
		{Hostname: "node02", Via: "daemon", Staged: &protocol.StagedInfo{Note: note}},
	}}}
	defer func() { frontCollected = "" }()
	stderr := captureStderr(t, func() { o.applyCollect(&doc) })
	if frontCollected != "full" || doc.Reach != "host" {
		t.Errorf("collected=%q reach=%q", frontCollected, doc.Reach)
	}
	if strings.Count(stderr, "\n") != 1 || !strings.Contains(stderr, "collected in full on node01, node02, not narrowed to ports") || !strings.Contains(stderr, "is not a release") {
		t.Errorf("the refused narrowing is not said once, with its reason: %q", stderr)
	}
	// A dev client's census is whole by design (it never stages): no word.
	doc.Fleet.Machines[0].Staged, doc.Fleet.Machines[1].Staged = nil, nil
	if s := captureStderr(t, func() { o.applyCollect(&doc) }); s != "" {
		t.Errorf("a census with no refused narrowing printed %q", s)
	}
}

// The first look's baseline is never lost and never moved, whatever runs
// after it: more narrowed censuses of the same targets than are kept (saved
// files and records are both pruned), daemon clocks ahead of and behind the
// client's, and another process of the same caller rewriting the records
// meanwhile. Each `ask --max-age 0` is narrowed (never a second first look),
// and `changed` compares with the first census.
func TestTheBaselineHoldsThroughARunOfCensuses(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	sshd := []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", User: "root"}}
	f := newFakeFleet(t, &fakeHost{name: "node01", ports: sshd}, &fakeHost{name: "node02", ports: sshd}, &fakeHost{name: "node03", ports: sshd})
	targets := []string{"@x-node01", "@x-node02", "@x-node03"}
	key := "@x-node01 @x-node02 @x-node03"
	// ask [flags] <targets> <question>
	ask := func(args ...string) string {
		flags, q := args[:len(args)-1], args[len(args)-1]
		return mustCLI(t, append(append(append([]string{"ask"}, flags...), targets...), q)...)
	}

	out := ask("port tcp/22")
	if !strings.Contains(out, " source=collected") {
		t.Fatalf("first look:\n%s", out)
	}
	base := baselineOf(key)
	if base == nil || !fileExists(base.JSON) {
		t.Fatalf("no baseline after the first look: %+v", base)
	}
	if out := ask("port tcp/22"); !strings.Contains(out, " source=saved") {
		t.Fatalf("the first look did not answer the same targets again:\n%s", out)
	}

	// The daemons' clocks: the same second, ahead, behind (the census's
	// taken= is the daemon's; file names and ages are the client's).
	skews := []time.Duration{0, 0, time.Second, -time.Second, 90 * time.Minute, -90 * time.Minute, 25 * time.Hour}
	var n atomic.Int64
	inner := frontCensusFn
	frontCensusFn = func(o *inventoryOptions, refs []string) (*census.Fleet, error) {
		fl, err := inner(o, refs)
		if fl != nil {
			fl.TakenAt = time.Now().Add(skews[int(n.Add(1))%len(skews)]).UTC().Format(time.RFC3339)
		}
		return fl, err
	}

	// Another process of this caller rewrites the records all along (records
	// of other targets, under the same lock), and a reader checks that the
	// baseline is there at every instant: a rewrite is a rename, never a
	// truncated file.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var lost atomic.Int64
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = updateFrontRecords(func(all []frontRecord) []frontRecord {
				return append(all, frontRecord{Key: fmt.Sprintf("@x-other%02d", i%7), JSON: "/nonexistent.json", Taken: time.Now().UTC().Format(time.RFC3339)})
			})
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if b := baselineOf(key); b == nil || b.JSON != base.JSON {
				lost.Add(1)
			}
		}
	}()

	const rounds = 70 // over censusKeep (50) saved files and frontRecordKeep (60) records
	for i := 0; i < rounds; i++ {
		out := ask("--max-age", "0", "port tcp/22")
		if !strings.Contains(out, "collected=ports") {
			close(stop)
			wg.Wait()
			t.Fatalf("round %d: not narrowed (a second first look):\n%s", i, out)
		}
		if b := baselineOf(key); b == nil || b.JSON != base.JSON || !fileExists(b.JSON) {
			close(stop)
			wg.Wait()
			t.Fatalf("round %d: the baseline moved or is gone: %+v (was %s)", i, b, base.JSON)
		}
	}
	close(stop)
	wg.Wait()
	if l := lost.Load(); l != 0 {
		t.Errorf("a reader saw no baseline (or another) %d time(s) while the records were rewritten", l)
	}
	dir := filepath.Dir(base.JSON)
	if got := len(savedCensuses(dir)); got > censusKeep+1 {
		t.Errorf("%d censuses kept, want at most %d and the baseline", got, censusKeep)
	}
	if len(f.censuses) != rounds+1 {
		t.Errorf("%d censuses taken, want %d", len(f.censuses), rounds+1)
	}
	frontCensusFn = inner
	out = mustCLI(t, append([]string{"changed"}, targets...)...)
	if !strings.Contains(out, "0 added, 0 removed, 0 changed") {
		t.Errorf("changed against the first look:\n%s", out)
	}
}
