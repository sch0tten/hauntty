package cli

import (
	"fmt"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// pollOptions are the flags of `hauntty poll`.
type pollOptions struct {
	session string
	target  string
	seq     int
}

// newPollCmd is `hauntty poll`, its flags bound to o.
func newPollCmd(o *pollOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "poll",
		Short: "Poll for command completion",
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
				Op:  protocol.OpPoll,
				Seq: o.seq,
				SID: target,
			})
			if err != nil {
				return err
			}

			if resp.Op == protocol.OpError {
				return daemonError(resp)
			}

			fmt.Printf("state: %s\n", shown(resp.State))
			if resp.RC != nil {
				fmt.Printf("rc: %d\n", *resp.RC)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref: SID, name, or host (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().StringVar(&o.target, "target", "", "Target session ID within daemon (default: primary)")
	cmd.Flags().IntVar(&o.seq, "seq", 0, "Command sequence number")
	cmd.MarkFlagRequired("seq")
	return cmd
}

var pollCmd = newPollCmd(&pollOptions{})
