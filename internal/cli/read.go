package cli

import (
	"fmt"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// readOptions are the flags of `hauntty read`.
type readOptions struct {
	session string
	target  string
	seq     int
	stream  string
	offset  int
	limit   int
	last    bool
}

// newReadCmd is `hauntty read`, its flags bound to o.
func newReadCmd(o *readOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "read",
		Short: "Read output from a completed command",
		Long: `Read a command's recorded stdout or stderr by sequence number (--seq N, as
printed by exec and carried in its --json result), or the session's most recent
command with --last.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.seq == 0 && !o.last {
				return fmt.Errorf("specify --seq N or --last")
			}
			if o.seq != 0 && o.last {
				return fmt.Errorf("--seq and --last are mutually exclusive")
			}
			conn, resolved, err := resolveSession(o.session)
			if err != nil {
				return err
			}
			defer conn.Close()

			target := o.target
			if target == "" {
				target = resolved
			}
			if o.last {
				resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
				if err != nil {
					return err
				}
				for _, s := range resp.Sessions {
					if s.SID == target {
						o.seq = s.LastSeq
					}
				}
				if o.seq == 0 {
					return fmt.Errorf("session %s has run no command yet", target)
				}
			}

			enc := protocol.NewEncoder(conn)
			dec := protocol.NewDecoder(conn)

			// Read the command text first
			if err := enc.Encode(&protocol.Request{
				Op:     protocol.OpRead,
				Seq:    o.seq,
				SID:    target,
				Stream: "cmdline",
			}); err != nil {
				return err
			}
			var cmdResp protocol.Response
			if err := dec.Decode(&cmdResp); err != nil {
				return err
			}
			if cmdResp.Op == protocol.OpData && len(cmdResp.DataLines) > 0 {
				fmt.Printf("seq: %d\n", o.seq)
				fmt.Printf("cmd: %s\n", shownCommand(cmdResp.DataLines[0]))
				fmt.Printf("stream: %s\n", o.stream)
				fmt.Println("---")
			}

			// Read the requested stream. The daemon answers a long one in parts
			// (next_offset); each part is printed as it arrives.
			return readFollowing(enc, dec, protocol.Request{
				Op:     protocol.OpRead,
				Seq:    o.seq,
				SID:    target,
				Stream: o.stream,
				Offset: o.offset,
				Limit:  o.limit,
			}, func(lines []string) {
				for _, line := range lines {
					fmt.Println(line)
				}
			})
		},
	}
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref: SID, name, or host (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().StringVar(&o.target, "target", "", "Target session ID within daemon (default: primary)")
	cmd.Flags().IntVar(&o.seq, "seq", 0, "Command sequence number")
	cmd.Flags().BoolVar(&o.last, "last", false, "Read the session's most recent command (its last seq)")
	cmd.Flags().StringVar(&o.stream, "stream", "stdout", "Stream to read (stdout/stderr)")
	cmd.RegisterFlagCompletionFunc("stream", completeStreamNames)
	cmd.Flags().IntVar(&o.offset, "offset", 0, "Line offset")
	cmd.Flags().IntVar(&o.limit, "limit", 0, "Max lines to return (0=all)")
	return cmd
}

var readCmd = newReadCmd(&readOptions{})
