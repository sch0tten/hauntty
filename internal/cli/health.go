package cli

import (
	"fmt"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// healthOptions are the flags of `hauntty health`.
type healthOptions struct {
	session string
	json    bool
}

// newHealthCmd is `hauntty health`, its flags bound to o.
func newHealthCmd(o *healthOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "health",
		Short: "Report the remote host's load, memory pressure, and GPUs",
		Long: `Snapshot the remote host's health over the hauntty channel: load average,
PSI pressure stall info (cpu/memory/io), memory, and any NVIDIA GPUs (detected
at runtime via the host's own nvidia-smi — no GPU dependency is built in).

The daemon gathers everything on the remote side and returns it structured, so
an agent never has to shell out to cat /proc or parse nvidia-smi itself.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			conn, _, err := resolveSession(o.session)
			if err != nil {
				return err
			}
			defer conn.Close()

			resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpHealth})
			if err != nil {
				return err
			}
			if resp.Op == protocol.OpError {
				return daemonError(resp)
			}
			if resp.Health == nil {
				return fmt.Errorf("no health data returned (old daemon? re-run 'hauntty connect' to redeploy)")
			}

			if o.json {
				printJSON(resp.Health)
				return nil
			}

			printHealth(resp.Health)
			return nil
		},
	}
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref: SID, name, or host (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().BoolVar(&o.json, "json", false, "Emit the raw health snapshot as JSON")
	return cmd
}

var healthCmd = newHealthCmd(&healthOptions{})

func printHealth(h *protocol.HealthInfo) {
	h = shownCopy(h)
	if h.Hostname != "" {
		fmt.Printf("host: %s", h.Hostname)
		if h.NumCPU > 0 {
			fmt.Printf("  cpus=%d", h.NumCPU)
		}
		if h.UptimeS > 0 {
			fmt.Printf("  uptime=%s", humanDuration(h.UptimeS))
		}
		fmt.Println()
	}

	if len(h.LoadAvg) == 3 {
		fmt.Printf("load: %.2f %.2f %.2f", h.LoadAvg[0], h.LoadAvg[1], h.LoadAvg[2])
		if h.NumCPU > 0 {
			// Saturation hint: 1m load relative to core count.
			fmt.Printf("  (%.0f%% of %d cores, 1m)", h.LoadAvg[0]/float64(h.NumCPU)*100, h.NumCPU)
		}
		fmt.Println()
	}

	if len(h.Pressure) > 0 {
		fmt.Println("pressure (PSI % stalled, some avg10/60/300):")
		for _, res := range []string{"cpu", "memory", "io"} {
			p, ok := h.Pressure[res]
			if !ok {
				continue
			}
			fmt.Printf("  %-7s some %5.2f /%5.2f /%5.2f", res, p.SomeAvg10, p.SomeAvg60, p.SomeAvg300)
			if p.FullAvg10 != 0 || p.FullAvg60 != 0 || p.FullAvg300 != 0 {
				fmt.Printf("   full %5.2f /%5.2f /%5.2f", p.FullAvg10, p.FullAvg60, p.FullAvg300)
			}
			fmt.Println()
		}
	}

	if h.Memory != nil {
		m := h.Memory
		usedKB := usedOf(m.TotalKB, m.AvailableKB)
		fmt.Printf("mem:  %.1f/%.1f GiB used  (%.1f GiB avail)",
			float64(usedKB)/1048576, float64(m.TotalKB)/1048576, float64(m.AvailableKB)/1048576)
		if m.SwapTotalKB > 0 {
			swapUsed := usedOf(m.SwapTotalKB, m.SwapFreeKB)
			fmt.Printf("   swap %.1f/%.1f GiB", float64(swapUsed)/1048576, float64(m.SwapTotalKB)/1048576)
		}
		fmt.Println()
	}

	if len(h.GPUs) > 0 {
		src := h.GPUSource
		if src == "" {
			src = "?"
		}
		fmt.Printf("gpu (%s):\n", src)
		for _, g := range h.GPUs {
			printGPU(g)
		}
	} else if h.GPUNote != "" {
		fmt.Printf("gpu:  none — %s\n", h.GPUNote)
	}

	for _, w := range h.Warnings {
		fmt.Printf("warn: %s\n", w)
	}
}

func printGPU(g protocol.GPUInfo) {
	fmt.Printf("  [%d] %s", g.Index, g.Name)
	if g.PerfState != "" {
		fmt.Printf("  %s", g.PerfState)
	}
	if g.MIGEnabled {
		fmt.Print("  MIG")
	}
	if g.UUID != "" {
		fmt.Printf("  %s", g.UUID)
	}
	fmt.Println()

	// Line 1: utilization + memory. Utilization the driver did not report
	// is n/a with its reason, never 0 %.
	fmt.Printf("      util %s", gpuUtilText(g))
	if protocol.Deref(g.UtilEncoder) > 0 || protocol.Deref(g.UtilDecoder) > 0 {
		fmt.Printf(" (enc %d%% dec %d%%)", protocol.Deref(g.UtilEncoder), protocol.Deref(g.UtilDecoder))
	}
	fmt.Printf("   mem %s", gpuMemText(g.MemUsedMiB, g.MemTotalMiB))
	fmt.Println()

	// Line 2: thermal / power / clocks.
	parts := []string{}
	if g.TempC > 0 {
		t := fmt.Sprintf("%d°C", g.TempC)
		if g.TempSlowdownC > 0 {
			t += fmt.Sprintf(" (slow@%d)", g.TempSlowdownC)
		}
		parts = append(parts, t)
	}
	if g.FanSpeedPct != nil {
		parts = append(parts, fmt.Sprintf("fan %d%%", *g.FanSpeedPct))
	}
	if g.PowerLimitW > 0 {
		parts = append(parts, fmt.Sprintf("%.0f/%.0f W", g.PowerW, g.PowerLimitW))
	} else if g.PowerW > 0 {
		parts = append(parts, fmt.Sprintf("%.0f W", g.PowerW))
	}
	if g.ClockSMMHz > 0 {
		c := fmt.Sprintf("sm %d", g.ClockSMMHz)
		if g.ClockMaxSMMHz > 0 {
			c += fmt.Sprintf("/%d", g.ClockMaxSMMHz)
		}
		c += " MHz"
		if g.ClockMemMHz > 0 {
			c += fmt.Sprintf("  mem %d MHz", g.ClockMemMHz)
		}
		parts = append(parts, c)
	}
	if len(parts) > 0 {
		fmt.Printf("      %s\n", strings.Join(parts, "   "))
	}

	// Line 3: pressure / reliability — only when there's something to say.
	flags := []string{}
	if len(g.ThrottleReasons) > 0 {
		flags = append(flags, "throttled: "+strings.Join(g.ThrottleReasons, ","))
	}
	if g.ECC != nil && g.ECC.Enabled {
		vu, au, vc := protocol.Deref(g.ECC.VolatileUncorrected), protocol.Deref(g.ECC.AggregateUncorrected), protocol.Deref(g.ECC.VolatileCorrected)
		if vu > 0 || au > 0 {
			flags = append(flags, fmt.Sprintf("ECC uncorr vol=%d agg=%d", vu, au))
		} else if vc > 0 {
			flags = append(flags, fmt.Sprintf("ECC corr vol=%d", vc))
		}
	}
	if g.RemappedRows != nil && (g.RemappedRows.Pending || g.RemappedRows.Failed || g.RemappedRows.Uncorrectable > 0) {
		flags = append(flags, fmt.Sprintf("remapped_rows unc=%d pending=%v failed=%v",
			g.RemappedRows.Uncorrectable, g.RemappedRows.Pending, g.RemappedRows.Failed))
	}
	if g.PCIeGen > 0 {
		flags = append(flags, fmt.Sprintf("pcie gen%dx%d", g.PCIeGen, g.PCIeWidth))
	}
	if n := protocol.Deref(g.NVLinkActiveLinks); n > 0 {
		flags = append(flags, fmt.Sprintf("nvlink %d links", n))
	}
	if len(flags) > 0 {
		fmt.Printf("      %s\n", strings.Join(flags, "   "))
	}

	// MIG instances, one line each.
	if g.MIGEnabled && len(g.MIG) == 0 {
		fmt.Println("      mig: no instance listed")
	}
	for _, m := range g.MIG {
		line := fmt.Sprintf("      mig [%d] %s", m.Index, firstNonEmpty(m.Profile, "?"))
		if ids := migIDs(m.GPUInstanceID, m.ComputeInstanceID); ids != "" {
			line += "  " + ids
		}
		if m.MemTotalMiB != nil {
			line += "   mem " + gpuMemText(m.MemUsedMiB, m.MemTotalMiB)
		}
		if m.UUID != "" {
			line += "   " + m.UUID
		}
		fmt.Println(line)
	}

	// Line 4: resident compute processes, with the MIG instance each runs in.
	if len(g.Processes) > 0 {
		ps := make([]string, 0, len(g.Processes))
		for _, p := range g.Processes {
			mem := "mem n/a"
			if p.UsedMemMiB != nil {
				mem = fmt.Sprintf("%d MiB", *p.UsedMemMiB)
			}
			if ids := migIDs(p.GPUInstanceID, p.ComputeInstanceID); ids != "" {
				mem += ", " + ids
			}
			ps = append(ps, fmt.Sprintf("pid %d (%s)", p.PID, mem))
		}
		fmt.Printf("      procs: %s\n", strings.Join(ps, ", "))
	} else if g.ProcessesNote != "" {
		fmt.Printf("      procs: n/a (%s)\n", g.ProcessesNote)
	}
}

// gpuUtilText is "12% gpu / 3% mem", or n/a for what the driver did not
// report, with its reason.
func gpuUtilText(g protocol.GPUInfo) string {
	if g.UtilGPU == nil && g.UtilMem == nil {
		if g.UtilNote != "" {
			return "n/a (" + g.UtilNote + ")"
		}
		return "n/a"
	}
	pct := func(p *int) string {
		if p == nil {
			return "n/a"
		}
		return fmt.Sprintf("%d%%", *p)
	}
	return pct(g.UtilGPU) + " gpu / " + pct(g.UtilMem) + " mem"
}

// gpuMemText is "used/total MiB (pct)", or n/a when memory was not read. A
// used amount absent beside a total is a daemon that omitted a zero (MIG
// instances did, before used could be told from unread): it prints as 0.
func gpuMemText(used, total *int) string {
	if total == nil {
		return "n/a"
	}
	u := protocol.Deref(used)
	return fmt.Sprintf("%d/%d MiB (%.0f%%)", u, *total, memPct(u, *total))
}

// migIDs is "gi 1 ci 0", the ids nvidia-smi prints as GI and CI; "" when
// the driver gave neither.
func migIDs(gi, ci *int) string {
	var parts []string
	if gi != nil {
		parts = append(parts, fmt.Sprintf("gi %d", *gi))
	}
	if ci != nil {
		parts = append(parts, fmt.Sprintf("ci %d", *ci))
	}
	return strings.Join(parts, " ")
}

func memPct(used, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(used) / float64(total) * 100
}

func humanDuration(seconds float64) string {
	s := int64(seconds)
	d := s / 86400
	hh := (s % 86400) / 3600
	mm := (s % 3600) / 60
	if d > 0 {
		return fmt.Sprintf("%dd%dh", d, hh)
	}
	if hh > 0 {
		return fmt.Sprintf("%dh%dm", hh, mm)
	}
	return fmt.Sprintf("%dm", mm)
}

func init() {
	rootCmd.AddCommand(healthCmd)
}

// usedOf is total minus what is still free, 0 when a daemon reports more
// free than total: the counters are read at slightly different moments, and
// unsigned subtraction would otherwise print an enormous figure.
func usedOf(total, free uint64) uint64 {
	if free >= total {
		return 0
	}
	return total - free
}
