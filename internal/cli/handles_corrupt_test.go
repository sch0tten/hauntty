package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
)

// corruptHandleBytes is a handle file cut off in the middle of its JSON: real
// bytes that say nothing about the numbers they used to hold.
const corruptHandleBytes = `{"next":{"a":41},"records":[{"handle":"a41"`

// writeHandleFile puts the bytes of a handle file in place in this test's
// state directory and returns its path.
func writeHandleFile(t *testing.T, raw string) string {
	t.Helper()
	p := handleStorePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// writeCorruptHandleFile is a handle file that is not a store.
func writeCorruptHandleFile(t *testing.T) string {
	t.Helper()
	return writeHandleFile(t, corruptHandleBytes)
}

// handleFileBytes is the handle file as it stands, to compare against what was
// written: a corrupt file is left where it is.
func handleFileBytes(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

// allocA gives one record the next number of the letter "a" and returns it.
func allocA(t *testing.T) string {
	t.Helper()
	name := ""
	if err := updateHandles(func(hs *handleStore) bool {
		name = hs.allocate("a", handleRecord{Caller: autoPrefix()})
		return true
	}); err != nil {
		t.Fatalf("allocation on a readable file: %v", err)
	}
	return name
}

// A handle file that is not a store gives no handle and is not written over:
// numbering from an empty store would give an [a1] of an earlier output a new
// meaning.
func TestCorruptHandleFileGivesNoHandleAndIsNotOverwritten(t *testing.T) {
	useStateDir(t)
	path := writeCorruptHandleFile(t)
	called := false
	err := updateHandles(func(hs *handleStore) bool {
		called = true
		hs.allocate("a", handleRecord{})
		return true
	})
	var ce *handlesCorruptError
	if err == nil || !errors.As(err, &ce) {
		t.Fatalf("a handle file that is not a store must be refused, got %v", err)
	}
	if !strings.Contains(err.Error(), "is not a readable handle file") {
		t.Errorf("message: %v", err)
	}
	if called {
		t.Error("fn ran on a file that is not a store")
	}
	if got := handleFileBytes(t, path); got != corruptHandleBytes {
		t.Errorf("the file was written over: %q", got)
	}
}

// …and it resolves nothing: {{a41}} is refused by name, not answered with the
// first record of a store rebuilt from scratch.
func TestCorruptHandleFileResolvesNothing(t *testing.T) {
	useStateDir(t)
	writeCorruptHandleFile(t)
	rec, err := myHandle("a41")
	switch {
	case err == nil:
		t.Fatalf("{{a41}} resolved from a file that is not a store: %+v", rec)
	case !strings.Contains(err.Error(), "{{a41}}") || !strings.Contains(err.Error(), "is not a readable handle file"):
		t.Errorf("message: %v", err)
	}
	if _, ok := findHandle("a41"); ok {
		t.Error("findHandle named a record of a file that is not a store")
	}
}

// An answer of a call is printed unnamed rather than numbered again from 1.
func TestCorruptHandleFileLeavesAnswersUnnamed(t *testing.T) {
	useStateDir(t)
	path := writeCorruptHandleFile(t)
	r := &census.AskResult{Asks: []census.AskAnswer{{Query: "vm"}}}
	nameAnswers(r, "", nil, nil)
	if r.Asks[0].Handle != "" {
		t.Errorf("an answer was named %q from a file that is not a store", r.Asks[0].Handle)
	}
	if got := handleFileBytes(t, path); got != corruptHandleBytes {
		t.Errorf("the file was written over: %q", got)
	}
}

// A file that is not there, or holds nothing, is no corrupt file: a first use
// — and the use after the person moved the file away — starts at 1.
func TestMissingAndEmptyHandleFilesStartAtOne(t *testing.T) {
	useStateDir(t)
	if got := allocA(t); got != "a1" {
		t.Errorf("no file at all: %s, want a1", got)
	}
	for _, empty := range []string{"", "\n"} {
		useStateDir(t)
		writeHandleFile(t, empty)
		if got := allocA(t); got != "a1" {
			t.Errorf("file %q: %s, want a1", empty, got)
		}
	}
}

// A store that can be read keeps counting where it left off.
func TestValidHandleFileKeepsItsNumbers(t *testing.T) {
	useStateDir(t)
	path := writeHandleFile(t, `{"next":{"a":7},"records":[]}`)
	if got := allocA(t); got != "a8" {
		t.Fatalf("next allocation: %s, want a8", got)
	}
	var hs handleStore
	if err := json.Unmarshal([]byte(handleFileBytes(t, path)), &hs); err != nil {
		t.Fatalf("the file written is not valid JSON: %v", err)
	}
	if hs.Next["a"] != 8 {
		t.Errorf("next.a = %d, want 8", hs.Next["a"])
	}
}
