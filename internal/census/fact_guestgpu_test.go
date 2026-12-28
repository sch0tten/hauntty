package census

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

// A guest GPU fact is counted over the domains whose vm line
// carries guest_has_gpu= — a domain whose definition was not read states
// nothing, and is in neither the count nor its except: list.

var factSpaces = regexp.MustCompile(" {2,}")

func TestFactGuestGPUNotReadSkipsUnreadDomains(t *testing.T) {
	vm := func(id, has string) FlatEntry {
		e := FlatEntry{Path: "h", Kind: "vm", ID: []string{id}}
		e.Set("guest_has_gpu", has)
		return e
	}
	byPath := map[string][]FlatEntry{"h": {vm("a", "no"), vm("b", ""), vm("c/d", "yes")}}
	domains := map[string]bool{"h/a": true, "h/b": true, "h/c/d": true}

	want := map[string]bool{"h/b": true}
	for _, f := range []fact{
		{kind: "vm", fields: []FlatField{{"guest_has_gpu", "no"}}},
		{kind: "vm", fields: []FlatField{{"guest_gpu_type", "nvidia-558"}}},
	} {
		got := vmGPUNotRead(f, domains, byPath)
		if len(got) != len(want) || !got["h/b"] {
			t.Errorf("vmGPUNotRead(%s) = %v, want %v", f, got, want)
		}
	}
	if nr := vmGPUNotRead(fact{kind: "vm", fields: []FlatField{{"state", "running"}}}, domains, byPath); nr != nil {
		t.Errorf("a vm fact that asks nothing of the GPU has domains not read: %v", nr)
	}
}

func TestFactGuestGPUByFactCountsOnlyReadDomains(t *testing.T) {
	doc := contractDocFixture()
	views := map[string]string{}
	for name, o := range map[string]FactOpts{"text": {}, "all": {All: true, FullNames: true}} {
		var buf bytes.Buffer
		WriteFactView(&buf, FactViewOf(doc, contractSaved), o)
		views[name] = buf.String()
	}
	lines := func(view string) []string {
		return strings.Split(strings.TrimRight(views[view], "\n"), "\n")
	}
	has := func(view, want string) bool {
		for _, l := range lines(view) {
			if strings.Contains(factSpaces.ReplaceAllString(l, " "), want) {
				return true
			}
		}
		return false
	}

	for _, want := range []string{
		"7/8 vm guest_has_gpu=no",
		"1/8 vm guest_has_gpu=yes on: node02/qa-n02-001",
		"1/8 vm guest_gpu_type=nvidia-558 on: node02/qa-n02-001",
	} {
		if !has("text", want) {
			t.Errorf("by-fact text has no line %q\n%s", want, views["text"])
		}
	}
	// The minority is named in --all: the default view leaves it to the
	// "yes" line beside this one, which already names that one domain.
	if !has("all", "7/8 vm guest_has_gpu=no except: node02/qa-n02-001") {
		t.Errorf("--all has no line %q\n%s", "7/8 vm guest_has_gpu=no except: node02/qa-n02-001", views["all"])
	}
	for _, view := range []string{"text", "all"} {
		for _, l := range lines(view) {
			if !strings.Contains(l, "guest_has_gpu") {
				continue
			}
			if strings.Contains(l, "node02/dark") || strings.Contains(l, "node03/") {
				t.Errorf("%s: a guest GPU fact names a domain whose definition was not read: %s", view, l)
			}
		}
		// Every other vm fact still counts all twelve domains.
		for _, l := range lines(view) {
			if strings.Contains(l, " vm state=running") && !strings.Contains(l, "/12") {
				t.Errorf("%s: vm state=running lost its denominator: %s", view, l)
			}
		}
	}
}
