package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
)

// frontRecordFixture is a resolved list of one whole host and the saved
// census file a record of it points at.
func frontRecordFixture(t *testing.T) (*resolved, string) {
	t.Helper()
	spec := &frontHost{Host: "node01", Whole: true}
	rs := &resolved{ft: &frontTargets{Hosts: []*frontHost{spec}},
		hosts: []*rHost{{spec: spec, ref: "x-node01", label: "node01"}}}
	dir, err := censusDir("x-node01")
	if err != nil {
		t.Fatal(err)
	}
	mustMkdir(t, dir)
	return rs, filepath.Join(dir, "20261201T000000Z.flat")
}

// The first full census of a target set is recorded and marked as its
// baseline, without a word.
func TestRecordFrontCensusIsQuiet(t *testing.T) {
	useStateDir(t)
	rs, flat := frontRecordFixture(t)
	if errs := captureStderr(t, func() { recordFrontCensus(rs, flat, census.Doc{}, "") }); errs != "" {
		t.Errorf("a recorded census printed: %q", errs)
	}
	if b := baselineOf(rs.ft.key()); b == nil || b.JSON != censusJSONOf(flat) {
		t.Errorf("baseline = %+v", b)
	}
	if _, err := os.Stat(baselineMark(flat)); err != nil {
		t.Errorf("no baseline mark: %v", err)
	}
}

// A census whose record cannot be written is said: it will not answer
// again and `hauntty changed` has no baseline from it.
func TestRecordFrontCensusThatCannotBeRecordedIsSaid(t *testing.T) {
	useStateDir(t)
	rs, flat := frontRecordFixture(t)
	mustMkdir(t, frontRecordsPath())
	errs := captureStderr(t, func() { recordFrontCensus(rs, flat, census.Doc{}, "") })
	for _, want := range []string{"warning", flat, "not recorded", "not answer", "baseline"} {
		if !strings.Contains(errs, want) {
			t.Errorf("stderr lacks %q: %q", want, errs)
		}
	}
}

// A baseline whose pruning mark cannot be written is said: the record is
// there, but the census it points at can be pruned.
func TestRecordFrontCensusWithAnUnwritableBaselineMarkIsSaid(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: no directory is unwritable")
	}
	useStateDir(t)
	rs, flat := frontRecordFixture(t)
	readOnly(t, filepath.Dir(flat))
	errs := captureStderr(t, func() { recordFrontCensus(rs, flat, census.Doc{}, "") })
	for _, want := range []string{"warning", "your baseline", "pruned"} {
		if !strings.Contains(errs, want) {
			t.Errorf("stderr lacks %q: %q", want, errs)
		}
	}
	if baselineOf(rs.ft.key()) == nil {
		t.Error("the record was not written")
	}
}

// Records of a removed baseline that cannot be dropped are said: the next
// full census is not the new baseline until they are.
func TestForgetBaselineThatCannotBeWrittenIsSaid(t *testing.T) {
	useStateDir(t)
	if errs := captureStderr(t, func() { forgetBaseline("node01") }); errs != "" {
		t.Errorf("a written drop printed: %q", errs)
	}
	useStateDir(t) // a fresh state directory, in which the record cannot be written
	mustMkdir(t, frontRecordsPath())
	errs := captureStderr(t, func() { forgetBaseline("node01") })
	for _, want := range []string{"warning", "not dropped", "not the new baseline"} {
		if !strings.Contains(errs, want) {
			t.Errorf("stderr lacks %q: %q", want, errs)
		}
	}
}
