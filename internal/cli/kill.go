package cli

import (
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// killOptions are the flags of `hauntty kill`.
type killOptions struct {
	target  string
	session string
	daemon  bool
}

// newKillCmd is `hauntty kill`, its flags bound to o.
func newKillCmd(o *killOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "kill [<ref>]",
		Short: "Kill a session",
		Long: `Kill a session, named like every other verb: a SID, a name, or a host
(positionally or with -s).

A spawned session ends alone; the daemon and its other sessions are untouched.
The primary session is the daemon itself: killing it shuts the daemon down and
ends every session on that host. When other sessions are alive that is refused
unless you pass --daemon, and the refusal names them (they may be other
agents' sessions). The daemon holds the same rule for any client.`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeSIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := o.session
			if len(args) == 1 {
				if ref != "" && ref != args[0] {
					return fmt.Errorf("give the session once: either positionally or with -s")
				}
				ref = args[0]
			}
			if ref == "" {
				return fmt.Errorf("kill needs an explicit session ref (it never defaults to $HAUNTTY_SID)")
			}
			conn, resolved, res, err := resolveSessionDetail(ref)
			if err != nil {
				return err
			}
			defer conn.Close()

			killSID := resolved
			if o.target != "" {
				killSID = o.target
			}

			// Say what this kill IS before doing it.
			lst, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
			if err != nil {
				return err
			}
			var victim *protocol.SessionInfo
			var others []string
			for i, s := range lst.Sessions {
				if s.SID == killSID || (s.Name != "" && s.Name == killSID) {
					victim = &lst.Sessions[i]
				}
			}
			if victim == nil {
				return fmt.Errorf("session %s not found on that daemon", killSID)
			}
			for _, s := range lst.Sessions {
				if s.SID != victim.SID {
					others = append(others, fmt.Sprintf("%s (%s, idle=%s)", shown(s.Name), shown(s.SID), strings.TrimPrefix(idleSuffix(s.LastActive), "  idle=")))
				}
			}
			where := victim.User + "@" + victim.Host
			if victim.Primary && len(others) > 0 && !o.daemon {
				return fmt.Errorf("%s (%s) is the primary session on %s: killing it shuts the daemon down and ends %d other session(s): %s\n"+
					"  to end only a spawned session, name that one; to really stop the daemon: hauntty kill %s --daemon",
					shown(victim.Name), shown(victim.SID), shown(where), len(others), strings.Join(others, ", "), shown(ref))
			}

			// The check above is this client being helpful: it names the other
			// sessions with their idle times. The rule itself is the daemon's,
			// which refuses the kill of a primary beside other sessions unless
			// the request carries stop_daemon, so --daemon has to travel.
			resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpKill, SID: victim.SID, StopDaemon: o.daemon})
			if err != nil {
				return err
			}
			if resp.Op == protocol.OpError {
				if resp.ErrorCode != "" {
					return &codedError{Code: resp.ErrorCode, Msg: resp.Error, SID: victim.SID}
				}
				return fmt.Errorf("%s", resp.Error)
			}

			if agentOut {
				fmt.Println(agentKillLine(victim.Name, victim.SID, where, victim.Primary, len(others)))
			} else if victim.Primary {
				fmt.Printf("session %s (%s) killed — it was the primary: the daemon on %s shut down", shown(victim.SID), shown(victim.Name), shown(where))
				if len(others) > 0 {
					fmt.Printf(" and ended %d other session(s)", len(others))
				}
				fmt.Println()
			} else {
				fmt.Printf("session %s (%s) killed — a spawned session; the daemon on %s and its %d other session(s) are untouched\n",
					shown(victim.SID), shown(victim.Name), shown(where), len(others))
			}

			// A daemon that stopped ends this connection when it is gone; the
			// local socket is dead only from then on, so the cleanup waits for
			// that and not for a guessed interval.
			if victim.Primary {
				waitClosed(conn, daemonStopWait)
			}
			// Reap only what this kill ended: the socket of the daemon it
			// stopped, once that no longer answers. A socket that is merely slow
			// may hold another agent's lease, and is not this kill's to remove.
			if victim.Primary {
				reapSIDs([]string{socketSID(res.Sock)})
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref: SID, name, or host")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().StringVar(&o.target, "target", "", "Session ID within the resolved daemon to kill (default: the session the ref resolved to)")
	cmd.Flags().BoolVar(&o.daemon, "daemon", false, "Allow killing a primary session while other sessions are alive (stops the daemon, ends them all)")
	return cmd
}

var killCmd = newKillCmd(&killOptions{})

// daemonStopWait bounds how long kill waits for a daemon it stopped to end
// the connection. A daemon that takes longer is still stopping; its socket
// is then removed by the next `clean` or `connect`.
const daemonStopWait = 5 * time.Second

// waitClosed returns when the peer has closed conn, or after d.
func waitClosed(conn net.Conn, d time.Duration) {
	conn.SetReadDeadline(time.Now().Add(d))
	// Both ways out of the copy, end of stream and the deadline, end the wait.
	_, _ = io.Copy(io.Discard, conn)
}
