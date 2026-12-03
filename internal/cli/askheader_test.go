package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
)

// randomNames are n distinct guest names that share no prefix a machine
// list could fold: seven letters each, none of them a hex digit, from a
// fixed sequence so the test is the same on every run.
func randomNames(n int) []string {
	const letters = "ghjkmnpqrstvwxyz"
	seen := map[string]bool{}
	var out []string
	x := uint32(2463534242)
	for len(out) < n {
		var b strings.Builder
		for i := 0; i < 7; i++ {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			b.WriteByte(letters[x%uint32(len(letters))])
		}
		if name := b.String(); !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// The header of `inventory --from <saved> --ask` states the census's reach,
// and a census scoped to its guests by name lists every guest there. On a
// fleet of 2,500 guests with names that do not fold, every question of a
// batch still gets its answer within the agent profile's output budget: the
// header writes the list short.
func TestAskHeaderLeavesRoomForTheAnswers(t *testing.T) {
	withAgentOut(t)
	doc := synthDoc(1250, false)
	names := randomNames(2500)
	k := 0
	for _, hv := range doc.Fleet.Machines {
		for i := range hv.VMs {
			if strings.HasPrefix(hv.VMs[i].Name, "vm-") {
				hv.VMs[i].Name = names[k]
				if g := hv.VMs[i].Nested; g != nil {
					g.Hostname = names[k]
				}
				k++
			}
		}
	}
	if k != len(names) {
		t.Fatalf("%d guests renamed, want %d", k, len(names))
	}
	reach := "nest+agent+match=" + strings.Join(names, ",") + "+kernel+pkg=zlib1g+unit=logship.service"
	doc.Fleet.Reach, doc.Reach = reach, reach
	data, err := json.Marshal(doc.Value())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "census.json")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	queries := []string{"unit state=failed", "kerr", "ctr state!=running", "port tcp/7070", "count ctr>=4", "pkg zlib1g version<1:1.3.dfsg+really1.3.1-1"}
	args := []string{"inventory", "--from", file}
	for _, q := range queries {
		args = append(args, "--ask", q)
	}
	stdout := mustCLI(t, args...)
	var out strings.Builder
	writeAgentOutput(&out, []byte(stdout), "", outputBudgetDefault)
	text := out.String()
	header, _, _ := strings.Cut(text, "\n")
	if len(header) > 1024 {
		t.Errorf("the header is %d bytes: %.200s…", len(header), header)
	}
	if !strings.Contains(header, "+kernel+pkg=zlib1g+unit=logship.service") {
		t.Errorf("the header lost the facets of the reach: %.400s", header)
	}
	for i, q := range queries {
		re := regexp.MustCompile(`(?m)^# (ask ` + fmt.Sprint(i+1) + `:|\[a` + fmt.Sprint(i+1) + `\]) ` + regexp.QuoteMeta(q) + ` .*\n(\[a\d+\.\d+\] )?\d+ `)
		if !re.MatchString(text) {
			t.Errorf("question %d (%s) has no answer line within the budget", i+1, q)
		}
	}
	if strings.Contains(text, "# cut:") {
		t.Errorf("the answers were cut:\n%s", text[max(0, len(text)-400):])
	}
	// --json carries the reach whole.
	var res census.AskResult
	if err := json.Unmarshal([]byte(mustCLI(t, "inventory", "--from", file, "--ask", "kerr", "--json")), &res); err != nil {
		t.Fatal(err)
	}
	if res.Reach != reach {
		t.Errorf("--json reach is %d bytes, want the whole %d", len(res.Reach), len(reach))
	}
}
