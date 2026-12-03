package cli

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"os/user"
	"strings"
	"syscall"
	"time"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// leaseHeartbeat is how often the holder writes to its stdout. The write is
// the liveness probe: once sshd has closed the channel it fails, and the
// holder exits — that is what turns a dead TCP link into a dropped lease.
// A variable only so that a test's holder process can shorten it.
var leaseHeartbeat = 20 * time.Second

// leaseDialWindow is how long the holder keeps trying to reach a daemon that
// may be a few hundred milliseconds from listening. A variable only so that
// a test's holder process can shorten it.
var leaseDialWindow = 10 * time.Second

// leaseCmd is the remote command `connect`'s ssh forwarder runs (ADR-0004).
// It is not meant to be typed by a person, so it is hidden; it exists so the
// forwarder, rather than `ssh -N`, is what holds the daemon's lease.
var leaseCmd = &cobra.Command{
	Use:    "lease <sid>",
	Short:  "Hold a client lease on a daemon for as long as this process lives (run by connect's ssh forwarder)",
	Hidden: true,
	Args:   cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return holdLease(args[0])
	},
}

// holdLease runs on the daemon's host. It reaches the daemon through the
// daemon's own socket in this account's state directory, which is also where
// connect's forward ends, so the lease and the forward are held on the same
// daemon. A daemon started with another base directory is still found under
// its well-known name. Both dials check that the socket and the process
// listening on it belong to this account (protocol.DialDaemon).
func holdLease(sid string) error {
	socks := []string{protocol.SocketPath(sid)}
	if base := daemon.DefaultBaseDir(); base != "" {
		socks = append([]string{protocol.DaemonSocketPath(base, sid)}, socks...)
	}
	var conn net.Conn
	var errs []error
	for end := time.Now().Add(leaseDialWindow); conn == nil; { // the daemon may be a few hundred ms from listening
		errs = errs[:0]
		for _, sock := range socks {
			c, err := protocol.DialDaemonTimeout(sock, 500*time.Millisecond)
			if err == nil {
				conn = c
				break
			}
			errs = append(errs, err)
		}
		if conn == nil {
			// Another account's socket does not become ours by waiting.
			if errors.Is(errors.Join(errs...), protocol.ErrForeignSocket) || !time.Now().Before(end) {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	if conn == nil {
		// The holder is the forwarder's remote command, and a build that
		// knows this verb gets no fallback (sshx.leaseScript): exiting
		// non-zero ends the ssh forwarder, so connect's round-trip check
		// fails loudly instead of leaving a forward to nothing.
		return fmt.Errorf("lease: no daemon of this account for %s: %w", sid, errors.Join(errs...))
	}

	conn.SetDeadline(time.Now().Add(5 * time.Second))
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpLease, Client: leaseClientLabel()})
	conn.SetDeadline(time.Time{})
	leased := err == nil && resp.Op != protocol.OpError
	if !leased {
		// A daemon older than leases (unknown op) still deserves its forward:
		// degrade to a plain tunnel holder rather than tearing the link down.
		why := "no reply"
		if err != nil {
			why = err.Error()
		} else if resp.Error != "" {
			why = resp.Error
		}
		fmt.Fprintf(os.Stderr, "lease: daemon declined (%s); holding the forward without a lease\n", shown(why))
		conn.Close()
		conn = nil
	}

	done := make(chan struct{}, 1)
	if conn != nil {
		go func() { // the daemon closing the connection means it is gone
			buf := make([]byte, 64)
			for {
				if _, err := conn.Read(buf); err != nil {
					done <- struct{}{}
					return
				}
			}
		}()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)

	t := time.NewTicker(leaseHeartbeat)
	defer t.Stop()
	for {
		select {
		case <-done:
			return nil
		case <-sig:
			return nil
		case <-t.C:
			if _, err := os.Stdout.Write([]byte("\n")); err != nil {
				return nil // sshd closed the channel: the link is dead
			}
		}
	}
}

// leaseClientLabel names the holder for the daemon's log: the remote-side
// user plus the ssh client address, which is what an operator can act on.
func leaseClientLabel() string {
	who := "?"
	if u, err := user.Current(); err == nil {
		who = u.Username
	}
	if h, err := os.Hostname(); err == nil {
		who += "@" + h
	}
	if sc := strings.Fields(os.Getenv("SSH_CONNECTION")); len(sc) >= 1 {
		who += " via " + sc[0]
	}
	return who
}

func init() {
	rootCmd.AddCommand(leaseCmd)
}
