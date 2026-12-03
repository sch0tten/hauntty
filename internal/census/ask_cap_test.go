package census

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// capDoc is synthDoc(40) with one more container on every read guest:
// every image tag but three runs on two or three guests, and three outdated
// tags run on one guest each, the lines an audit asks for.
func capDoc() Doc {
	doc := synthDoc(40, false)
	var guests []*protocol.InventoryInfo
	for _, hv := range doc.Fleet.Machines {
		for i := range hv.VMs {
			if g := hv.VMs[i].Nested; g != nil {
				guests = append(guests, g)
			}
		}
	}
	common := len(guests) - 3
	var tags []string
	for i := 0; i < common; i++ {
		tags = append(tags, fmt.Sprintf("registry.test/app:1.%d", min(i/2, common/2-1)))
	}
	tags = append(tags, "registry.test/app:0.9-old", "registry.test/app:0.8-old", "registry.test/app:0.7-old")
	for i, g := range guests {
		g.Containers = append(g.Containers, protocol.ContainerInfo{Runtime: "podman", Scope: "system", ID: fmt.Sprintf("ab%010d", i),
			Name: "app", Image: tags[i], State: "running"})
	}
	return doc
}

// An answer over the cap keeps both ends: the values on the most machines
// and the values on the fewest, with one line between them that says how
// many are not listed, on how many machines, and which flag lists them.
// --all lists every line; --json has every line either way.
func TestAskCapKeepsTheRarestValues(t *testing.T) {
	doc := capDoc()
	q := mustAsk(t, "ctr name=app by image")
	res, err := RunAsks([]*AskQuery{q}, doc, "", "")
	if err != nil {
		t.Fatal(err)
	}
	a := res.Asks[0]
	if len(a.Answers) <= askFactsMax {
		t.Fatalf("the fixture gives %d lines: it must give more than %d", len(a.Answers), askFactsMax)
	}
	var buf bytes.Buffer
	WriteAsks(&buf, res, FactOpts{FullNames: true})
	text := buf.String()
	if got := strings.Count(text, " ctr image="); got != askFactsMax {
		t.Errorf("%d answer lines printed, the cap is %d:\n%s", got, askFactsMax, text)
	}
	for _, old := range []string{"app:0.9-old", "app:0.8-old", "app:0.7-old"} {
		if !strings.Contains(text, old) {
			t.Errorf("the rarest value %s is not printed:\n%s", old, text)
		}
	}
	if !strings.Contains(text, " "+a.Answers[0].Fact+"   on: ") {
		t.Errorf("the most common value is not printed:\n%s", text)
	}
	hidden := a.Answers[askFactsMax/2 : len(a.Answers)-(askFactsMax-askFactsMax/2)]
	machines := 0
	for _, l := range hidden {
		machines += len(l.Machines) // one app container per guest: no machine is on two lines
	}
	censustest.MustContain(t, text, fmt.Sprintf("\n# … +%d more lines on %d machines, between the lines above (the most machines) and below (the fewest): --all lists them, --json has them all\n",
		len(hidden), machines))

	buf.Reset()
	WriteAsks(&buf, res, FactOpts{FullNames: true, All: true})
	if got := strings.Count(buf.String(), " ctr image="); got != len(a.Answers) {
		t.Errorf("--all printed %d of %d answer lines", got, len(a.Answers))
	}
	if strings.Contains(buf.String(), "more lines") {
		t.Error("--all still says lines were not listed")
	}
}
