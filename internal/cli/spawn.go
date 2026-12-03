package cli

import (
	"fmt"
	"os"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// spawnOptions are the flags of `hauntty spawn`.
type spawnOptions struct {
	session string
	name    string
}

// newSpawnCmd is `hauntty spawn`, its flags bound to o.
func newSpawnCmd(o *spawnOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "spawn",
		Short: "Spawn a new parallel session within the daemon",
		Long:  "Creates a new session (PTY + bash) within the same daemon. Each session has its own shell state, working directory and log. Returns the new session ID and name.",
		RunE: func(cmd *cobra.Command, args []string) error {
			parent, err := dialRef(o.session)
			if err != nil {
				return err
			}
			defer parent.Conn.Close()

			resp, err := protocol.SendRequest(parent.Conn, &protocol.Request{
				Op:   protocol.OpSpawn,
				Name: o.name,
			})
			if err != nil {
				return err
			}
			if resp.Op == protocol.OpError {
				return fmt.Errorf("spawn: %s", resp.Error)
			}

			// Both values were reported by the remote; see envlines.go.
			sid, err := envSID(resp.SID, "the daemon")
			if err != nil {
				return err
			}
			name, err := bindSpawned(parent.Sock, sid, envName(resp.Name, "the daemon"), o.name)
			if err != nil {
				return err
			}
			if agentOut {
				fmt.Println(agentSessionLine(name, sid, "", "spawned"))
				return nil
			}
			fmt.Printf("HAUNTTY_SID=%s\n", sid)
			if name != "" {
				fmt.Printf("HAUNTTY_NAME=%s\n", name)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref to reach the daemon: SID, name, or host (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().StringVar(&o.name, "name", "", "Name for the new session, e.g. 'build' (default: auto-generated)")
	return cmd
}

var spawnCmd = newSpawnCmd(&spawnOptions{})

// bindSpawned records a session spawned through the forwarded socket sock as
// bound to it, and returns the name the caller may print as a ref ("" when
// the name is not bound to that session on this client). A spawned session
// has no socket of its own: its ID and its name are refs through the record
// alone, so a session that cannot be recorded is an error, with the ID in
// it for the operator who wants to end it.
func bindSpawned(sock, sid, name, typed string) (string, error) {
	by := namedByDaemon
	if typed != "" && name == typed {
		by = namedByOperator
	}
	bound, notes, err := sessionBinding{PSID: socketSID(sock), SID: sid, Name: name, NamedBy: by}.record()
	for _, n := range notes {
		fmt.Fprintf(os.Stderr, "note: %s\n", n)
	}
	if err != nil {
		return "", &codedError{Code: "session_not_bound", SID: sid,
			Msg:  fmt.Sprintf("spawn: %v; session %s exists on the daemon but was not bound and cannot be addressed from this client", err, sid),
			Hint: "hauntty list"}
	}
	if !bound {
		return "", nil
	}
	return name, nil
}
