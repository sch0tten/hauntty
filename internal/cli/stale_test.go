package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// savedCensusAt writes an empty saved census of label taken at t and
// returns its path.
func savedCensusAt(t *testing.T, label string, at time.Time) string {
	t.Helper()
	dir, err := censusDir(label)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, at.UTC().Format(censusTSLayout)+".json")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A change that is recorded makes an older census of that session stale,
// and says nothing.
func TestMarkChangedRecordsTheChangeQuietly(t *testing.T) {
	useStateDir(t)
	file := savedCensusAt(t, "node01", time.Now().Add(-time.Minute))
	if _, _, stale := censusStale(file); stale {
		t.Fatal("a census with no change after it is stale")
	}
	if errs := captureStderr(t, func() { markChanged([]string{"node01"}) }); errs != "" {
		t.Errorf("a recorded change printed: %q", errs)
	}
	if ref, _, stale := censusStale(file); !stale || ref != "node01" {
		t.Errorf("after the change through node01: stale %v, ref %q", stale, ref)
	}
}

// A change that cannot be recorded is said, every way the record can fail:
// a state directory in which the census directory cannot be made, a census
// directory in which the lock cannot be made, and one in which the lock
// can be taken but the record cannot be written. A census saved before it
// is then not refused by any reader, so the warning is the only notice.
func TestMarkChangedThatCannotBeRecordedIsSaid(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: no directory is unwritable")
	}
	for name, setup := range map[string]func(t *testing.T, state, root string){
		"state directory unwritable": func(t *testing.T, state, _ string) {
			mustMkdir(t, state)
			readOnly(t, state)
		},
		"census directory unwritable": func(t *testing.T, _, root string) {
			mustMkdir(t, root)
			readOnly(t, root)
		},
		"record unwritable under its lock": func(t *testing.T, _, root string) {
			mustMkdir(t, root)
			if err := os.WriteFile(filepath.Join(root, "CHANGED.lock"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			readOnly(t, root)
		},
	} {
		t.Run(name, func(t *testing.T) {
			state := useStateDir(t)
			root, err := censusRoot()
			if err != nil {
				t.Fatal(err)
			}
			setup(t, state, root)
			errs := captureStderr(t, func() { markChanged([]string{"node01", "node02"}) })
			for _, want := range []string{"warning", "node01,node02", "is not recorded", "not known to be stale", "--once"} {
				if !strings.Contains(errs, want) {
					t.Errorf("stderr lacks %q: %q", want, errs)
				}
			}
			if _, err := os.Stat(changedPath()); !os.IsNotExist(err) {
				t.Errorf("CHANGED exists after a failed mark: %v", err)
			}
		})
	}
}

// A change marks the caller's front-door records of the sessions it ran
// through, and only those, and says nothing.
func TestMarkChangedMarksTheFrontRecordsQuietly(t *testing.T) {
	useStateDir(t)
	if err := updateFrontRecords(func([]frontRecord) []frontRecord {
		return []frontRecord{{Key: "node01", Refs: []string{"x-node01"}}, {Key: "node02", Refs: []string{"x-node02"}}}
	}); err != nil {
		t.Fatal(err)
	}
	if errs := captureStderr(t, func() { markChanged([]string{"x-node01"}) }); errs != "" {
		t.Errorf("a recorded change printed: %q", errs)
	}
	rs := loadFrontRecords()
	if len(rs) != 2 || !rs[0].Stale || rs[1].Stale {
		t.Errorf("records after a change through x-node01: %+v", rs)
	}
}

// A front-door record that cannot be written is said the same way, before
// the command runs, although CHANGED was written: the front door reuses a
// census by its record.
func TestMarkChangedWithAnUnwritableFrontRecordIsSaid(t *testing.T) {
	useStateDir(t)
	mustMkdir(t, frontRecordsPath()) // a directory where the record goes: it cannot be replaced
	errs := captureStderr(t, func() { markChanged([]string{"node01"}) })
	for _, want := range []string{"warning", "node01", "is not recorded", "front-", "not known to be stale", "--once"} {
		if !strings.Contains(errs, want) {
			t.Errorf("stderr lacks %q: %q", want, errs)
		}
	}
	if strings.Count(errs, "\n") != 1 {
		t.Errorf("not one line: %q", errs)
	}
	if _, err := os.Stat(changedPath()); err != nil {
		t.Errorf("CHANGED not written beside the failed record: %v", err)
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

// readOnly makes dir unwritable for the rest of the test and writable again
// at its end, so the test's directory can be removed.
func readOnly(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}
