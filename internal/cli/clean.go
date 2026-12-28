package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
	"github.com/spf13/cobra"
)

var cleanCmd = &cobra.Command{
	Use:   "clean",
	Short: "Remove stale session sockets and dead tunnels",
	Long: `Probes every local hauntty socket with a real request and reaps the ones
whose daemon no longer answers — removing the socket file and killing the
orphaned SSH forwarder that may still be holding it, and dropping the SID
from the local target cache (~/.hauntty/targets.json). A dial alone is not a
liveness test: a dead tunnel still accepts connections and only fails at
write time. For sockets that DO answer, duplicate forwarders left by repeated
connects are ended, keeping the newest.

It also removes the harness gate's records of sessions given the brief
(~/.hauntty/gate/, see hauntty hook) that are older than 7 days.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		// Records of the harness gate older than a week go too (gatestate.go).
		pruneGateRecords(time.Now())
		alive, removed, err := reapDeadSockets()
		if err != nil {
			return err
		}

		if removed == 0 && alive == 0 {
			fmt.Println("no sessions found")
		} else if removed == 0 {
			fmt.Printf("%d active session(s), nothing to clean\n", alive)
		} else {
			fmt.Printf("removed %d stale socket(s), %d active session(s) remaining\n", removed, alive)
		}
		return nil
	},
}

// reapDeadSockets probes every local hauntty socket with an OpList round-trip
// (the same probe `list` performs) and reaps dead ones: the socket file is
// removed and the SSH forwarder that created it is killed. This covers both
// halves of the orphaned-tunnel failure mode: a forwarder that outlived its
// daemon still accepts connect(2) and only breaks at write/read time, so a
// bare dial reports it "active" forever.
func reapDeadSockets() (alive, removed int, err error) { return reapSocketsTo(os.Stdout, true) }

// reapSocketsTo removes dead local sockets and their forwarders, and drops
// what the client had bound through each: a dead socket's names must not be
// inherited by whatever is forwarded under that ID next. pruneDuplicates
// also ends extra forwarders of live sockets, which is housekeeping for
// clean and connect: `kill A` must not end forwarders of session B.
//
// What it did is reported on w. A command whose stdout is parsed (upgrade
// --json, the KEY=value lines of connect --upgrade) passes stderr, so that
// no cleanup line precedes its own output.
func reapSocketsTo(w io.Writer, pruneDuplicates bool) (alive, removed int, err error) {
	socks, err := localSockets()
	if err != nil {
		return 0, 0, err
	}

	for _, sock := range socks {
		base := filepath.Base(sock)
		sid := strings.TrimPrefix(base, "hauntty-")
		sid = strings.TrimSuffix(sid, ".sock")

		// /tmp is shared: a socket of another account is neither ours to
		// probe nor ours to remove, and must not be reported as cleaned up.
		if !protocol.OwnedByCaller(sock) {
			continue
		}
		if socketAnswers(sock) {
			alive++
			if !pruneDuplicates {
				continue
			}
			if n := sshx.PruneDuplicateTunnels(sid); n > 0 {
				fmt.Fprintf(w, "ended %d duplicate forwarder(s) for %s (kept the newest)\n", n, sid)
			}
			continue
		}
		osguard.Remove(sock)
		sshx.KillTunnel(sid)
		hint := targetHint(sid)
		if err := forgetTarget(sid); err != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", err)
		}
		fmt.Fprintf(w, "removed stale socket: %s (%s)%s\n", sid, sock, hint)
		removed++
	}
	return alive, removed, nil
}

// socketAnswers reports whether a daemon actually responds on the socket —
// a full request/response round-trip under a deadline, not just a dial.
func socketAnswers(sock string) bool {
	conn, err := protocol.DialDaemonTimeout(sock, 500*time.Millisecond)
	if err != nil {
		return false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
	return err == nil && resp.Op != ""
}

// localSockets lists the daemon sockets on this machine that the cleanup may
// probe and reap. It is a variable so that a test hands the cleanup its own
// list: a test that ran the real one would probe the operator's live
// sessions and drop the tunnel of any host that was slow to answer.
var localSockets = func() ([]string, error) {
	return filepath.Glob(protocol.SocketGlob())
}
