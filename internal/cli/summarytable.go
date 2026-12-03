package cli

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// printInvSummary prints the summary as compact JSON (--json) or a table.
func printInvSummary(inv *protocol.InventoryInfo, asJSON bool) {
	printSummary(census.BuildSummary(inv), asJSON)
}

// printSummary prints a built summary (one host's, or --each's merged one).
func printSummary(sum census.Summary, asJSON bool) {
	if asJSON {
		printJSON(sum)
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MACHINE\tCTRS\tBY SCOPE\tVMS\tTCP\tUNITS\tBLIND SPOTS")
	for _, m := range sum.Machines {
		ctrs, scope, vms, tcp, units := "-", "-", "-", "-", "-"
		if m.Censused {
			ctrs = fmt.Sprintf("%d", m.Containers)
			if m.Infra > 0 {
				ctrs += fmt.Sprintf(" (+%d infra)", m.Infra)
			}
			if len(m.ByScope) > 0 {
				scope = scopeLine(m.ByScope)
			}
			if m.VMsTotal > 0 {
				vms = fmt.Sprintf("%d/%d", m.VMsRunning, m.VMsTotal)
			}
			tcp = fmt.Sprintf("%d", m.TCPPorts)
			units = unitsCell(m.Units, m.UnitsFailed)
		}
		blind := "-"
		if len(m.BlindSpots) > 0 {
			blind = termSafe(strings.Join(m.BlindSpots, "; "))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", termSafe(m.Machine), ctrs, scope, vms, tcp, units, blind)
	}
	t := sum.Totals
	scope := "-"
	if len(t.ByScope) > 0 {
		scope = scopeLine(t.ByScope)
	}
	tctrs := fmt.Sprintf("%d", t.Containers)
	if t.Infra > 0 {
		tctrs += fmt.Sprintf(" (+%d infra)", t.Infra)
	}
	fmt.Fprintf(tw, "TOTAL (%d)\t%s\t%s\t%d/%d\t%d\t%s\t%d\n", t.Machines, tctrs, scope, t.VMsRunning, t.VMsTotal, t.TCPPorts, unitsCell(t.Units, t.UnitsFailed), t.BlindSpots)
	tw.Flush()
	if sum.Complete {
		fmt.Println("complete: yes — no blind spots")
		return
	}
	fmt.Printf("complete: NO — %d blind spot(s); \"nothing listed\" there means \"not seen\":\n", len(sum.BlindSpots))
	for _, b := range sum.BlindSpots {
		fmt.Printf("  · %s\n", termSafe(b))
	}
}

// unitsCell is "5" or "5 (1 failed)".
func unitsCell(running, failed int) string {
	if failed > 0 {
		return fmt.Sprintf("%d (%d failed)", running, failed)
	}
	return fmt.Sprintf("%d", running)
}

// scopeLine renders a by-scope map as "k=v k=v", keys sorted.
func scopeLine(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", termSafe(k), m[k])
	}
	return strings.Join(parts, " ")
}
