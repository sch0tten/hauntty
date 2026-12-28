package cli

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/spf13/cobra"
)

// minResidentInterval is the shortest time between two passes of the
// resident inventory that the daemon accepts.
const minResidentInterval = 10 * time.Second

// daemonOptions are the flags of `hauntty daemon`.
type daemonOptions struct {
	baseDir           string
	foreground        bool
	name              string
	orphanGrace       time.Duration
	guestGzip         bool
	residentInventory bool
	residentInterval  time.Duration
}

// daemonChildArgs is the argument list of the background child `hauntty
// daemon` starts: what it had before ("daemon", "--base-dir" o.baseDir,
// then "--name" o.name when set, "--orphan-grace" <d>, "--guest-gzip=false"
// when off), then, only when o.residentInventory is true,
// "--resident-inventory" followed by "--resident-interval" and
// o.residentInterval.String().
func daemonChildArgs(o *daemonOptions) []string {
	childArgs := []string{"daemon", "--base-dir", o.baseDir}
	if o.name != "" {
		childArgs = append(childArgs, "--name", o.name)
	}
	childArgs = append(childArgs, "--orphan-grace", o.orphanGrace.String())
	if !o.guestGzip {
		childArgs = append(childArgs, "--guest-gzip=false")
	}
	if o.residentInventory {
		childArgs = append(childArgs, "--resident-inventory", "--resident-interval", o.residentInterval.String())
	}
	return childArgs
}

// newDaemonCmd is `hauntty daemon`, its flags bound to o. The --base-dir
// default is the running account's state directory, read when the command
// is built.
func newDaemonCmd(o *daemonOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Start the hauntty daemon",
		Long:  "Start the hauntty daemon, which manages persistent shell sessions.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.residentInventory && o.residentInterval < minResidentInterval {
				// An inventory that passes more often than this would hammer
				// libvirtd: refused before a log file is opened, a daemon
				// built or a child started.
				return fmt.Errorf("daemon: --resident-interval %s is under the minimum of %s", o.residentInterval, minResidentInterval)
			}
			if o.baseDir == "" {
				// No home directory, and no --base-dir: refused before a log
				// file is opened, which would otherwise land in the working
				// directory.
				return fmt.Errorf("daemon: no base directory: this account has no home directory ($HOME is not set); pass --base-dir")
			}
			if o.foreground || os.Getenv("HAUNTTY_DAEMON_CHILD") == "1" {
				// Foreground: asked for explicitly, or this is the child the
				// background start made.
				_ = daemon.EnsureStateDir(o.baseDir) // Start creates it again and reports a failure
				logFile := filepath.Join(o.baseDir, "hauntty.log")
				if f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, daemon.StateFileMode); err == nil {
					log.SetOutput(f)
				}
				log.SetPrefix("hauntty: ")
				log.SetFlags(log.LstdFlags | log.Lshortfile)

				daemon.SetVersion(VersionString())
				d := daemon.New(o.baseDir)
				d.PrimaryName = o.name
				d.OrphanGrace = o.orphanGrace
				d.ResidentInventory = o.residentInventory
				d.ResidentInterval = o.residentInterval
				daemon.SetGuestReplyCompression(o.guestGzip)
				return d.Start()
			}

			// Fork ourselves into the background
			exe, err := os.Executable()
			if err != nil {
				return fmt.Errorf("find executable: %w", err)
			}

			// Ensure base dir exists for the log file
			_ = daemon.EnsureStateDir(o.baseDir) // opening the log reports a failure
			logFile := filepath.Join(o.baseDir, "hauntty.log")
			lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, daemon.StateFileMode)
			if err != nil {
				return fmt.Errorf("open log: %w", err)
			}

			child := exec.Command(exe, daemonChildArgs(o)...)
			child.Env = append(os.Environ(), "HAUNTTY_DAEMON_CHILD=1")
			child.Stdout = lf
			child.Stderr = lf
			child.Dir = "/"

			if err := child.Start(); err != nil {
				lf.Close()
				return fmt.Errorf("fork daemon: %w", err)
			}

			fmt.Printf("hauntty daemon started (pid %d)\n", child.Process.Pid)
			fmt.Printf("log: %s\n", logFile)

			// Detach — don't wait for child
			child.Process.Release()
			lf.Close()
			return nil
		},
	}
	cmd.Flags().StringVar(&o.baseDir, "base-dir", daemon.DefaultBaseDir(), "Base directory for session data")
	cmd.Flags().BoolVar(&o.foreground, "foreground", false, "Run in foreground (don't daemonize)")
	cmd.Flags().StringVar(&o.name, "name", "", "Name for the primary session (default: auto-generated)")
	cmd.Flags().DurationVar(&o.orphanGrace, "orphan-grace", daemon.DefaultOrphanGrace, "Reap all sessions and exit after this long with no client lease and no client activity (0 = never; sessions then persist until killed)")
	cmd.Flags().BoolVar(&o.guestGzip, "guest-gzip", true, "Have a guest command's output compressed with gzip in the guest, where it has gzip, and unpacked here (false, or HAUNTTY_GUEST_GZIP=0: plain; false also sets HAUNTTY_GUEST_GZIP=0 for the sessions it starts, so a staged census in them is plain too)")
	cmd.Flags().BoolVar(&o.residentInventory, "resident-inventory", false, "On a host with libvirt: keep each domain's host devices (which guest has a GPU) in memory, read from libvirt every --resident-interval with no request in flight; never calls a guest agent; ends with the daemon (off unless asked)")
	cmd.Flags().DurationVar(&o.residentInterval, "resident-interval", daemon.DefaultResidentInterval, "Time between two passes of the resident inventory (minimum 10s)")
	return cmd
}

var daemonCmd = newDaemonCmd(&daemonOptions{})
