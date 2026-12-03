package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// attachOptions are the flags of `hauntty attach`.
type attachOptions struct {
	target string
}

// newAttachCmd is `hauntty attach`, its flags bound to o.
func newAttachCmd(o *attachOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attach <session-id>",
		Short: "Stream a session's terminal (read-only)",
		Long: "Stream a session's terminal, read-only, until interrupted.\n\n" +
			"The terminal shows a command's output when the command ends: while it runs, its\n" +
			"output goes to its record, and `hauntty peek` shows that record's tail.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeSIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			sid := args[0]
			conn, resolved, err := resolveSession(sid)
			if err != nil {
				return err
			}
			defer conn.Close()

			target := o.target
			if target == "" {
				target = resolved
			}

			// Send watch request with optional target session
			enc := protocol.NewEncoder(conn)
			if err := enc.Encode(&protocol.Request{Op: protocol.OpWatch, SID: target}); err != nil {
				return fmt.Errorf("send watch: %w", err)
			}

			targetDesc := sid
			if target != "" {
				targetDesc = target
			}
			fmt.Fprintf(os.Stderr, "attached to session %s (read-only, Ctrl-C to detach)\n", shown(targetDesc))

			// Stream PTY output to terminal
			_, err = io.Copy(os.Stdout, conn)
			return err
		},
	}
	cmd.Flags().StringVar(&o.target, "target", "", "Target session ID to watch (default: primary)")
	return cmd
}

var attachCmd = newAttachCmd(&attachOptions{})
