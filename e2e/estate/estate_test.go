//go:build e2e

package estate

import (
	"encoding/json"
	"testing"
)

// The generator is the suite's ground truth, so its own promises are tested:
// a seed always means the same estate, and every estate has the per-node
// differences the cases rely on.
func TestGenerateIsDeterministic(t *testing.T) {
	for _, nodes := range []int{1, 3, 7} {
		a, err := Generate(42, nodes, "")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := Generate(42, nodes, "")
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if string(ja) != string(jb) {
			t.Fatalf("seed 42, %d nodes: two generations differ", nodes)
		}
		c, _ := Generate(43, nodes, "")
		jc, _ := json.Marshal(c)
		if string(ja) == string(jc) {
			t.Fatalf("%d nodes: seeds 42 and 43 gave the same estate", nodes)
		}
		// The key survives a JSON round trip unchanged (the driver relies on it).
		var back Estate
		if err := json.Unmarshal(ja, &back); err != nil {
			t.Fatal(err)
		}
		if jr, _ := json.Marshal(&back); string(jr) != string(ja) {
			t.Fatalf("%d nodes: the key changes across a JSON round trip", nodes)
		}
	}
}

func TestEstateInvariants(t *testing.T) {
	for seed := uint64(0); seed < 200; seed++ {
		for _, nodes := range []int{1, 2, 3, 5, 12} {
			e, err := Generate(seed, nodes, "")
			if err != nil {
				t.Fatal(err)
			}
			ports := map[int]string{}
			beacons := 0
			for _, n := range e.Nodes {
				owners := map[string]bool{}
				for _, s := range n.Services {
					if len(s.Name) > 15 {
						t.Fatalf("seed %d: service name %q exceeds the 15 characters of a process name", seed, s.Name)
					}
					if prev, dup := ports[s.Port]; dup {
						t.Fatalf("seed %d: port %d used by %s and %s", seed, s.Port, prev, n.Name)
					}
					ports[s.Port] = n.Name
					if s.State == "listening" {
						owners[s.User] = true
					}
					if s.Name == beaconName {
						beacons++
					}
				}
				if !owners[User] || !owners[SvcUser] {
					t.Fatalf("seed %d %s: needs a listener owned by %s and one by %s", seed, n.Name, User, SvcUser)
				}
				for _, p := range n.Expect.Ports {
					if (p.Origin != "") != p.Attributed {
						t.Fatalf("seed %d %s: port %d attributed=%t origin=%q: an origin is known exactly when the process is", seed, n.Name, p.Port, p.Attributed, p.Origin)
					}
				}
				if c := n.Crashed(); c.ExitRC < 2 || c.ExitRC > 125 {
					t.Fatalf("seed %d %s: crashed service exit code %d", seed, n.Name, c.ExitRC)
				}
				if n.Log.Lines <= 100 {
					t.Fatalf("seed %d %s: log has %d lines; it must exceed exec's inline cap of 100", seed, n.Name, n.Log.Lines)
				}
				if n.Log.ErrorLine < 0 || n.Log.ErrorLine > n.Log.Lines {
					t.Fatalf("seed %d %s: error line %d of %d", seed, n.Name, n.Log.ErrorLine, n.Log.Lines)
				}
			}
			if beacons != 1 {
				t.Fatalf("seed %d: %d beacon services, want exactly one", seed, beacons)
			}
			a := e.Answers
			if len(a.LogErrorNodes) == 0 || len(a.BlindNodes) == 0 {
				t.Fatalf("seed %d, %d nodes: a fleet question has an empty answer: %+v", seed, nodes, a)
			}
			if nodes > 1 && (len(a.LogErrorNodes) == nodes || len(a.BlindNodes) == nodes) {
				t.Fatalf("seed %d, %d nodes: a fleet question is answered by every node: %+v", seed, nodes, a)
			}
			if nodes >= 3 && len(a.ConfinedSudoNodes) == 0 {
				t.Fatalf("seed %d, %d nodes: no node with the confined-sudo flavor", seed, nodes)
			}
		}
	}
}
