package census

import (
	"bytes"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The census fixtures of these tests are built by package censustest
// (internal/census/censustest); what is built from them here needs the
// census types, which censustest cannot import.

// synthFleet is the synthetic fleet: two hypervisors (hv1, hv2) with n
// guests each, and — when lost is set — a third target that could not be
// censused at all.
func synthFleet(n int, lost bool) *Fleet {
	f := &Fleet{TakenAt: "2026-12-01T09:00:00Z", Machines: censustest.SynthHosts(n)}
	if lost {
		f.Errors = []FleetError{{Target: "hv9", ErrorCode: "session_unreachable", Error: "session x-hv9: daemon went away"}}
	}
	f.Summary = SummarizeFleet(f, len(f.Machines)+len(f.Errors))
	return f
}

// synthDoc is synthFleet as a census document, with its reach.
func synthDoc(n int, lost bool) Doc {
	f := synthFleet(n, lost)
	f.Reach = censustest.SynthReach
	return Doc{Fleet: f, Reach: censustest.SynthReach}
}

// synthAfter is synthDoc(30) after an operator's shift (censustest.Shift).
func synthAfter() Doc {
	doc := synthDoc(30, false)
	censustest.Shift(doc.Fleet.Machines)
	return doc
}

// qaFleet is the fleet of same-image guests, censustest.NKHosts.
func qaFleet(n int) *Fleet {
	return &Fleet{TakenAt: "2026-12-01T18:00:00Z", Machines: censustest.NKHosts(n)}
}

// mustSchema is a published JSON Schema, decoded.
func mustSchema(t *testing.T, which string) map[string]any {
	t.Helper()
	text, err := SchemaText(which)
	if err != nil {
		t.Fatal(err)
	}
	return censustest.ParseSchema(t, text)
}

// linesOf returns the flat lines of one machine and kind ("" = every kind).
func linesOf(es []FlatEntry, path, kind string) []string {
	var out []string
	for _, e := range es {
		if e.Path == path && (kind == "" || e.Kind == kind) {
			out = append(out, e.String())
		}
	}
	return out
}

func flatText(doc Doc) string {
	var buf bytes.Buffer
	WriteFlat(&buf, doc.FlatHdr(""), doc.Entries())
	return buf.String()
}

// oneHost is a single machine "hv1" with the given containers and listeners.
func oneHost(cs []protocol.ContainerInfo, ps []protocol.PortInfo) []FlatEntry {
	inv := &protocol.InventoryInfo{Hostname: "hv1", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}, Containers: cs, Ports: ps}
	return (Doc{Single: inv}).Entries()
}
