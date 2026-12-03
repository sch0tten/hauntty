package cli

import (
	"fmt"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// capabilitiesOptions are the flags of `hauntty capabilities`.
type capabilitiesOptions struct {
	session string
	json    bool
}

// newCapabilitiesCmd is `hauntty capabilities`, its flags bound to o.
func newCapabilitiesCmd(o *capabilitiesOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "capabilities",
		Aliases: []string{"caps"},
		Short:   "Report what telemetry a remote daemon can provide",
		Long: `Ask a daemon what it can report: host telemetry (always), and whether GPU
telemetry is available — via in-process NVML (when the driver's
libnvidia-ml.so loads) or the nvidia-smi fallback — plus driver/NVML/CUDA
versions, GPU count, and the metric keys this daemon can populate. Lets an agent branch on
capability before requesting health.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			conn, _, err := resolveSession(o.session)
			if err != nil {
				return err
			}
			defer conn.Close()

			resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpCaps})
			if err != nil {
				return err
			}
			if resp.Op == protocol.OpError {
				return daemonError(resp)
			}
			if resp.Caps == nil {
				return fmt.Errorf("no capabilities returned (old daemon? re-run 'hauntty connect' to redeploy)")
			}

			if o.json {
				printJSONProfile(resp.Caps, true)
				return nil
			}

			// Who hauntty takes its caller for, and why: the profile shapes the
			// defaults of every command (profile.go).
			// (Not in the script profile, whose text is byte for byte what it
			// was; `--json` carries "profile" in every profile.)
			if currentProfile() != profileScript {
				fmt.Println(profileLine())
			}
			printCaps(resp.Caps)
			return nil
		},
	}
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref: SID, name, or host (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().BoolVar(&o.json, "json", false, "Emit the raw capabilities as JSON")
	return cmd
}

var capabilitiesCmd = newCapabilitiesCmd(&capabilitiesOptions{})

func printCaps(c *protocol.Capabilities) {
	c = shownCopy(c)
	fmt.Printf("host_telemetry: %v\n", yesno(c.HostTelemetry))
	fmt.Printf("gpu_telemetry:  %v", yesno(c.GPUTelemetry))
	if c.GPUTelemetry && c.GPUSource != "" {
		src := c.GPUSource
		switch src {
		case "nvml":
			src = "nvml (in-process)"
		case "nvidia-smi":
			src = "nvidia-smi (fallback)"
		}
		fmt.Printf("  via %s", src)
	}
	fmt.Println()
	if c.GPUCount > 0 {
		fmt.Printf("gpu_count: %d\n", c.GPUCount)
	}
	if c.DriverVersion != "" {
		fmt.Printf("driver: %s", c.DriverVersion)
		if c.NVMLVersion != "" {
			fmt.Printf("   nvml: %s", c.NVMLVersion)
		}
		if c.CUDAVersion != "" {
			fmt.Printf("   cuda: %s", c.CUDAVersion)
		}
		fmt.Println()
	}
	if len(c.GPUMetrics) > 0 {
		fmt.Printf("gpu_metrics (%d): %s\n", len(c.GPUMetrics), strings.Join(c.GPUMetrics, ", "))
	}
	if c.GuestReply != "" {
		fmt.Printf("guest_reply: %s\n", c.GuestReply)
	}
	if c.Note != "" {
		fmt.Printf("note: %s\n", c.Note)
	}
}

func yesno(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func init() {
	rootCmd.AddCommand(capabilitiesCmd)
}
