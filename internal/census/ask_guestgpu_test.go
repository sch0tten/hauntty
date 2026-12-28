package census

import (
	"reflect"
	"strings"
	"testing"
)

// guestGPUNotRead are the contract fleet's domains whose GPU facet was not read.
var guestGPUNotRead = []string{"node02/dark", "node03/db01", "node03/lab-dark", "node03/lab-old"}

// A vm line without guest_has_gpu= was not read for the GPU facet
// (protocol.GuestGPUArea): a census taken without --health, a definition
// libvirt would not give. A question about that facet leaves such a domain
// out of the answer and out of the denominator, and names it — "not read"
// is never "no".
//
// The contract fleet: node02 has nine domains (qa-n02-001 yes, dark not read,
// the other seven no), node03 three, none of them read.
func TestAskGuestGPUNamesTheDomainsNotRead(t *testing.T) {
	doc := contractDocFixture()
	const wantNotRead = "vms/gpu:node02/dark,node03/db01,node03/lab-dark,node03/lab-old"

	a := answerOf(t, doc, "vm guest_has_gpu=yes")
	if got := matchedOf(a); !reflect.DeepEqual(got, []string{"node02/qa-n02-001"}) {
		t.Errorf("vm guest_has_gpu=yes matched %v, want [node02/qa-n02-001]", got)
	}
	if got := notReadText(a); got != wantNotRead {
		t.Errorf("vm guest_has_gpu=yes: not read = %q, want %q", got, wantNotRead)
	}
	if a.Answers[0].Of != 8 {
		t.Errorf("vm guest_has_gpu=yes denominator = %d, want 8 (12 domains minus the 4 not read): %+v", a.Answers[0].Of, a)
	}

	a = answerOf(t, doc, "vm guest_has_gpu=no")
	if got := notReadText(a); got != wantNotRead {
		t.Errorf("vm guest_has_gpu=no: not read = %q, want %q", got, wantNotRead)
	}
	matched := matchedOf(a)
	if len(matched) != 7 {
		t.Fatalf("vm guest_has_gpu=no matched %v, want the 7 domains that answer no: %+v", matched, a)
	}
	for _, m := range guestGPUNotRead {
		if contains(matched, m) {
			t.Errorf("vm guest_has_gpu=no answers %s, whose facet was not read", m)
		}
	}

	a = answerOf(t, doc, "not vm guest_has_gpu=yes")
	if a.Answers[0].Count != 7 {
		t.Errorf("not vm guest_has_gpu=yes = %d, want 7 (the four not read are in neither side): %+v", a.Answers[0].Count, a)
	}
	if contains(a.Answers[0].Machines, "node02/dark") {
		t.Errorf("not vm guest_has_gpu=yes says node02/dark does not have a GPU; its facet was not read: %v", a.Answers[0].Machines)
	}

	a = answerOf(t, doc, "vm guest_gpu_type=nvidia-558")
	if got := matchedOf(a); !reflect.DeepEqual(got, []string{"node02/qa-n02-001"}) {
		t.Errorf("vm guest_gpu_type=nvidia-558 matched %v, want [node02/qa-n02-001]", got)
	}
	if got := notReadText(a); got != wantNotRead {
		t.Errorf("vm guest_gpu_type=nvidia-558: not read = %q, want %q", got, wantNotRead)
	}

	// A question that does not need the facet names nobody.
	if got := notReadText(answerOf(t, doc, "vm state=running")); got != "" {
		t.Errorf("vm state=running: not read = %q, want nobody", got)
	}
	// Two conditions, one of them the facet: the domains not read are named.
	if got := notReadText(answerOf(t, doc, "vm state=running guest_has_gpu=no")); got != wantNotRead {
		t.Errorf("vm state=running guest_has_gpu=no: not read = %q, want %q", got, wantNotRead)
	}
}

// A vm query grouped by the facet asks it too: the domains whose facet was
// not read answer none of its groups, are named, and are out of the
// denominator. (Grouped by it and asked nothing else, every domain's own line
// matches, so each is kept — a line it did report; cf. "ctr by restarts".)
func TestAskGuestGPUByNamesTheDomainsNotRead(t *testing.T) {
	doc := contractDocFixture()
	const wantNotRead = "vms/gpu:node02/dark,node03/db01,node03/lab-dark,node03/lab-old"
	// rhel9 is the one domain whose line states a note, and none of the four
	// whose facet was not read does: they match nothing and are named.
	a := answerOf(t, doc, "vm note=* by guest_has_gpu")
	if got := notReadText(a); got != wantNotRead {
		t.Errorf("vm note=* by guest_has_gpu: not read = %q, want %q", got, wantNotRead)
	}
	if len(a.Answers) != 1 || !strings.HasPrefix(a.Answers[0].Fact, "vm guest_has_gpu=no") || a.Answers[0].Count != 1 ||
		!reflect.DeepEqual(a.Answers[0].Machines, []string{"node02/rhel9"}) {
		t.Errorf("vm note=* by guest_has_gpu = %+v, want one line vm guest_has_gpu=no on node02/rhel9", a.Answers)
	}
	if a.Answers[0].Of != 8 {
		t.Errorf("vm note=* by guest_has_gpu denominator = %d, want 8", a.Answers[0].Of)
	}
}
