package cli

import (
	"fmt"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// waitOptions are the flags of `hauntty wait`, --until's among them.
type waitOptions struct {
	session string
	target  string
	pid     int
	seq     int
	timeout time.Duration
	file    string
	match   string
	until   string
	every   time.Duration
	each    string
	guests  bool
	json    bool

	scope   guestScopeFlags
	fan     fanTargetFlags
	connect connectFlags
}

// waitLong is the help text of `hauntty wait`.
const waitLong = `Block until something is so — a deterministic gate instead of polling.

  hauntty wait -s X-a --pid N | --seq N | --file <log> --match <re>       one session
  hauntty wait --each X-a,X-b --until 'CMD' -t 60s [--guests]         a health gate on many machines
  hauntty wait --connect a,b --name X --until 'CMD'                   …connecting first, in the same call
  --on '<machines>' / --on-ask '<query>'  exactly those   --guests-only  not the hosts   --dry-run  preview

Block until a target finishes — a deterministic gate instead of polling
with "sleep N" + "ssh host ps aux | grep". The daemon waits locally on the
remote host (against /proc or the command's exit-code file), so there are no
repeated SSH round-trips and no guessed intervals.

Examples:
  # A command left a background job running; gate on it deterministically:
  hauntty exec -s $SID "./long_job & echo started"   # prints background_pids: [12345]
  hauntty wait -s $SID --pid 12345                    # returns when pid 12345 exits

  # Wait for a previously-started command (by sequence number):
  hauntty wait -s $SID --seq 7

  # A job detached with nohup/setsid (its pid is not the session's): gate on
  # its log instead of an until-grep-sleep loop:
  hauntty wait -s $SID --file /tmp/bench.log --match 'DONE|FAILED' -t 2h

  # A health gate, as one call: the retry loop runs remotely as a single exec
  # (no client-side polling turns). Exit 0 when met, 1 when not:
  hauntty wait -s X-node02 --until 'curl -fsS localhost:8080/health' --every 2s -t 60s
  hauntty wait --each X-node02,X-node03 --guests --until 'systemctl is-active app' --json

--until returns {met, attempts, elapsed_ms, last_rc, last_output} (the last
attempt's output, bounded to 20 lines); with --each/--guests one object
{results:[…], summary:{targets, met, not_met, failed, skipped}}; a running
guest --guests could not run in counts as not met. Refs are session SIDs or
names, never hosts (the loop runs in the session); -s defaults to
$HAUNTTY_SID.

--file alone waits for the file to exist. Relative paths resolve against the
session's cwd. --match is an RE2 regex tested line by line; the matching line
is printed. -t takes a duration or bare seconds.`

// newWaitCmd is `hauntty wait`, its flags bound to o.
func newWaitCmd(o *waitOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "wait",
		Short: "Block until a process exits or a command completes",
		Long:  waitLong,
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.until != "" {
				return runUntil(o)
			}
			if o.each != "" || o.guests {
				return fmt.Errorf("--each/--guests gate on a condition: add --until 'CMD'")
			}
			if err := o.scope.needsGuests(false, "use it with --until 'CMD' --each <sessions> --guests"); err != nil {
				return err
			}
			n := 0
			for _, set := range []bool{o.pid != 0, o.seq != 0, o.file != ""} {
				if set {
					n++
				}
			}
			if n != 1 {
				return fmt.Errorf("specify exactly one of --pid, --seq or --file")
			}
			if o.match != "" && o.file == "" {
				return fmt.Errorf("--match needs --file")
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

			// Allow the client to wait a touch longer than the daemon deadline.
			conn.SetReadDeadline(time.Now().Add(o.timeout + 10*time.Second))

			resp, err := protocol.SendRequest(conn, &protocol.Request{
				Op:        protocol.OpWait,
				SID:       target,
				WaitPID:   o.pid,
				Seq:       o.seq,
				WaitFile:  o.file,
				WaitMatch: o.match,
				TimeoutS:  int(o.timeout.Seconds()),
			})
			if err != nil {
				return err
			}
			if resp.Op == protocol.OpError {
				return daemonError(resp)
			}

			if agentOut {
				fmt.Println(agentWaitLine(resp.State, resp.RC, o.seq != 0 && resp.Op == protocol.OpDone, resp.StdoutLines, resp.StderrLines, o.file, o.match, resp.DataLines, resp.Error))
				if resp.State == "timeout" {
					return &codedError{Code: "timeout", Msg: "wait timed out", Hint: "the same wait with a longer -t"}
				}
				return nil
			}
			fmt.Printf("state: %s\n", shown(resp.State))
			if resp.RC != nil {
				fmt.Printf("rc: %d\n", *resp.RC)
			}
			if o.seq != 0 && resp.Op == protocol.OpDone {
				fmt.Printf("stdout_lines: %d\nstderr_lines: %d\n", resp.StdoutLines, resp.StderrLines)
			}
			if o.file != "" && len(resp.DataLines) > 0 {
				if o.match != "" {
					fmt.Printf("line: %s\n", resp.DataLines[0])
				} else {
					fmt.Printf("path: %s\n", shown(resp.DataLines[0]))
				}
			}
			if resp.Error != "" {
				fmt.Printf("note: %s\n", shown(resp.Error))
			}
			if resp.State == "timeout" {
				return fmt.Errorf("wait timed out")
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref: SID, name, or host (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().StringVar(&o.target, "target", "", "Target session ID within daemon (default: primary)")
	cmd.Flags().IntVar(&o.pid, "pid", 0, "Block until this PID exits")
	cmd.Flags().IntVar(&o.seq, "seq", 0, "Block until this command sequence completes")
	cmd.Flags().VarP(newSecondsDuration(&o.timeout, 10*time.Minute), "timeout", "t", "Maximum time to wait: a duration (15m) or bare seconds")
	cmd.Flags().StringVar(&o.file, "file", "", "Block until this remote file exists (relative = session cwd); with --match, until a line matches")
	cmd.Flags().StringVar(&o.match, "match", "", "With --file: RE2 regex a line must match")
	cmd.Flags().StringVar(&o.until, "until", "", "Retry this shell condition remotely until it exits 0 (or -t passes): one exec, no client polling")
	cmd.Flags().DurationVar(&o.every, "every", time.Second, "With --until: pause between attempts")
	cmd.Flags().StringVar(&o.each, "each", "", "With --until: comma-separated session SIDs/names to gate on together")
	cmd.Flags().BoolVar(&o.guests, "guests", false, "With --until --each: also every running guest on those hypervisors (root, /bin/sh)")
	cmd.Flags().BoolVar(&o.json, "json", false, "With --until: one JSON result object")
	o.scope.bind(cmd.Flags())
	o.fan.bind(cmd.Flags(), "gate")
	o.connect.bind(cmd)
	return cmd
}

var waitCmd = newWaitCmd(&waitOptions{})

func init() {
	rootCmd.AddCommand(waitCmd)
}
