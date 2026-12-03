package censustest

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata golden files")

// Update says whether the test binary was run with -update: the golden
// files, the contract document and the schemas are then rewritten.
func Update() bool { return *update }

// regenerate is the command that rewrites every generated file.
const regenerate = "go test ./internal/census ./internal/cli -run 'TestContract|TestSchemas|TestGolden' -update"

// GoldenFile compares got with a checked-in file, byte for byte; with
// -update it rewrites the file.
func GoldenFile(t testing.TB, path, got string) {
	t.Helper()
	if Update() {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run: %s)", err, regenerate)
	}
	if got != string(want) {
		a, b := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := 0; i < len(a) || i < len(b); i++ {
			var x, y string
			if i < len(a) {
				x = a[i]
			}
			if i < len(b) {
				y = b[i]
			}
			if x != y {
				t.Fatalf("%s is stale (%s), first difference at line %d:\n got: %s\nwant: %s", path, regenerate, i+1, x, y)
			}
		}
	}
}
