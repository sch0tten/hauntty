package cli

import (
	"fmt"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// peekOptions are the flags of `hauntty peek`.
type peekOptions struct {
	session string
	target  string
	lines   int
}

// newPeekCmd is `hauntty peek`, its flags bound to o.
func newPeekCmd(o *peekOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "peek",
		Short: "The session's terminal (last N lines) and the running command's output so far",
		Long: `Peek prints the last N lines of the session's terminal. A command's output
reaches the terminal only when the command ends, so while one runs peek
also prints the tail of its record, each line marked [stdout] or [stderr],
under a line that names its seq; a prompt it printed without a newline is
the last line of its stream. The output of a command run with --stdin-file
or --redact is withheld until it ends and its masks are written, and peek
says so.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			conn, resolved, err := resolveSession(o.session)
			if err != nil {
				return err
			}
			defer conn.Close()

			target := o.target
			if target == "" {
				target = resolved
			}

			resp, err := protocol.SendRequest(conn, &protocol.Request{
				Op:    protocol.OpPeek,
				SID:   target,
				Lines: o.lines,
			})
			if err != nil {
				return err
			}

			if resp.Op == protocol.OpError {
				return daemonError(resp)
			}

			for _, line := range resp.DataLines {
				fmt.Println(line)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref: SID, name, or host (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().StringVar(&o.target, "target", "", "Target session ID within daemon (default: primary)")
	cmd.Flags().IntVarP(&o.lines, "lines", "n", 20, "Lines of the terminal, and of each stream of a running command, to show")
	return cmd
}

var peekCmd = newPeekCmd(&peekOptions{})
