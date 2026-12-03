package cli

import (
	"path/filepath"
	"strings"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// completeSessionIDs returns live session IDs for shell completion.
func completeSessionIDs(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	matches, _ := filepath.Glob(protocol.SocketGlob())
	bound, _ := loadState() // an unusable record binds nothing: only socket IDs are offered
	var sids []string
	for _, sockPath := range matches {
		// Verify the session is alive by connecting
		conn, err := protocol.DialDaemon(sockPath)
		if err != nil {
			continue
		}

		resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
		conn.Close()
		if err != nil {
			continue
		}

		// A candidate lands on the operator's command line, and all of this
		// was reported by a remote daemon: only a well-formed SID or name is
		// offered, and the description is reduced to printable text.
		for _, s := range resp.Sessions {
			if !looksLikeSIDRef(s.SID) {
				continue
			}
			name := s.Name
			if daemon.ValidateName(name) != nil {
				name = ""
			}
			where := printable(s.User + "@" + s.Host + ":" + s.CWD)
			// Only what would resolve is offered: an ID or a name this
			// client did not bind is not a ref here (bindings.go).
			bySID, byName := bound.refsOf(socketSID(sockPath), s)
			if bySID && strings.HasPrefix(s.SID, toComplete) {
				sids = append(sids, s.SID+"\t"+name+" "+where)
			}
			if byName && name != "" && strings.HasPrefix(name, toComplete) {
				sids = append(sids, name+"\t"+s.SID+" "+where)
			}
		}
	}
	return sids, cobra.ShellCompDirectiveNoFileComp
}

// completeStreamNames completes stdout/stderr for --stream flag.
func completeStreamNames(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return []string{"stdout\tstandard output", "stderr\tstandard error"}, cobra.ShellCompDirectiveNoFileComp
}

// completeSIDArg is for commands that take session ID as a positional arg.
var completeSIDArg = func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) == 0 {
		return completeSessionIDs(cmd, args, toComplete)
	}
	return nil, cobra.ShellCompDirectiveNoFileComp
}

// printable replaces everything but printable ASCII with '?', for text from a
// remote daemon that is about to be shown in the operator's terminal.
func printable(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c < 0x20 || c > 0x7e {
			b[i] = '?'
		}
	}
	return string(b)
}
