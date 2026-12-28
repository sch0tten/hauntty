package census

import (
	"bytes"
	"strings"
	"testing"
)

// askHeaderFixtures is a result of two answers, once without a front door
// and twice with one (as TestContractAskHeadersAreThePrintedOnes builds
// them), so both header forms are reachable through WriteAsks.
func askHeaderFixtures(t *testing.T) (AskResult, []AskResult) {
	t.Helper()
	res, err := RunAsks(ParseAsksEach([]string{"ctr by scope", "vm state!=running"}), contractDocFixture(), contractSaved, "")
	if err != nil {
		t.Fatal(err)
	}
	front := func(f AskFront) AskResult {
		r := res
		r.Front = &f
		return r
	}
	return res, []AskResult{
		front(AskFront{Machines: 7, Unread: 1, Source: "collected"}),
		front(AskFront{Machines: 7, Unread: 0, Source: "saved", Age: "2m", From: "hv1+hv2"}),
	}
}

// TestAskHeaderIsTheFirstLineBothWritersPrint: the one function says what
// both text writers print, byte for byte — v1's and v2's header, in the
// front door's form and in the census form.
func TestAskHeaderIsTheFirstLineBothWritersPrint(t *testing.T) {
	res, fronts := askHeaderFixtures(t)
	results := append([]AskResult{res}, fronts...)
	opts := []FactOpts{{}, {Compact: true}, {Compact: true, All: true}}
	for _, r := range results {
		for _, o := range opts {
			version := AskTextVersion(o)
			front := r.Front != nil
			if version != askVersionV2 {
				front = o.Compact && front
			}
			var b bytes.Buffer
			WriteAsks(&b, r, o)
			got, _, ok := strings.Cut(b.String(), "\n")
			if !ok {
				t.Fatalf("version %s, compact=%t all=%t, front=%t: no header line", version, o.Compact, o.All, r.Front != nil)
			}
			if want := askHeader(r, version, front); got != want {
				t.Errorf("version %s, compact=%t all=%t, front=%t: the writer prints\n  %s\naskHeader says\n  %s", version, o.Compact, o.All, r.Front != nil, got, want)
			}
		}
	}
}

// TestAskHeaderWithoutAFrontIsTheCensusForm: the front door's form needs a
// front door — asked for without one, askHeader says the census form rather
// than reach into a nil.
func TestAskHeaderWithoutAFrontIsTheCensusForm(t *testing.T) {
	res, _ := askHeaderFixtures(t)
	r := res
	r.Front = nil
	got := askHeader(r, askVersion, true)
	if !strings.HasPrefix(got, "# hauntty census ask ") {
		t.Errorf("no front, asked for the front form: got\n  %s\nwant the census form", got)
	}
}
