package cli

import (
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// The census fixtures of these tests are built by package censustest
// (internal/census/censustest); what is built from them here needs the
// census types, which censustest cannot import.

// synthFleet is the synthetic fleet: two hypervisors (hv1, hv2) with n
// guests each, and — when lost is set — a third target that could not be
// censused at all.
func synthFleet(n int, lost bool) *census.Fleet {
	f := &census.Fleet{TakenAt: "2026-12-01T09:00:00Z", Machines: censustest.SynthHosts(n)}
	if lost {
		f.Errors = []census.FleetError{{Target: "hv9", ErrorCode: "session_unreachable", Error: "session x-hv9: daemon went away"}}
	}
	f.Summary = census.SummarizeFleet(f, len(f.Machines)+len(f.Errors))
	return f
}

// synthDoc is synthFleet as a census document, with its reach.
func synthDoc(n int, lost bool) census.Doc {
	f := synthFleet(n, lost)
	f.Reach = censustest.SynthReach
	return census.Doc{Fleet: f, Reach: censustest.SynthReach}
}

// synthAfter is synthDoc(30) after an operator's shift (censustest.Shift).
func synthAfter() census.Doc {
	doc := synthDoc(30, false)
	censustest.Shift(doc.Fleet.Machines)
	return doc
}

// qaFleet is the fleet of same-image guests, censustest.NKHosts.
func qaFleet(n int) *census.Fleet {
	return &census.Fleet{TakenAt: "2026-12-01T18:00:00Z", Machines: censustest.NKHosts(n)}
}

// mustSchema is a published JSON Schema, decoded.
func mustSchema(t *testing.T, which string) map[string]any {
	t.Helper()
	text, err := schemaText(which)
	if err != nil {
		t.Fatal(err)
	}
	return censustest.ParseSchema(t, text)
}
