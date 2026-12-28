package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
	"github.com/spf13/cobra"
)

// upgradeOptions are the flags of `hauntty upgrade`.
type upgradeOptions struct {
	dryRun    bool
	yes       bool
	force     bool
	json      bool
	hostsFile string
	// residentInventory: every daemon this upgrade restarts is restarted
	// with --resident-inventory (see connect --resident-inventory), or,
	// typed false, without it. Not typed, each daemon keeps what it was
	// started with (restartFlags).
	residentInventory bool
	residentTyped     bool
}

// restartFlags is what this upgrade typed, for restartFlags.resolve.
func (o *upgradeOptions) restartFlags() restartFlags {
	return restartFlags{typed: sshx.DaemonFlags{ResidentInventory: o.residentInventory}, residentTyped: o.residentTyped}
}

// fleetHost is one upgrade candidate.
type fleetHost struct {
	Target     string // ssh target, e.g. "ops@node02"
	Sock       string // local socket of its daemon, if one is live
	PrimarySID string
	Name       string // primary session name
	Guessed    bool   // Target was derived from the reported hostname, not a remembered alias
	Version    string // version the RUNNING daemon reports ("" = unknown/older build)
	Sessions   int
	Snapshot   []upgradeSession // every session the restart ends and re-creates
	Note       string
	Remote     *sshx.RemoteState // set when the host was probed over ssh because no local forward reaches it
}

// upgradeHostReport is one host's row in the plan and the result.
type upgradeHostReport struct {
	Target        string `json:"target"`
	Status        string `json:"status"` // up_to_date | stale | no_daemon | unreachable | upgraded | refused | failed
	DaemonVersion string `json:"daemon_version,omitempty"`
	NowRunning    string `json:"now_running,omitempty"`
	ReachedVia    string `json:"reached_via,omitempty"` // forward | remote-cli
	TargetGuessed bool   `json:"target_guessed,omitempty"`
	// Sessions are the sessions the restart ends — and re-creates by name.
	Sessions        []upgradeSession `json:"sessions,omitempty"`
	RunningCommands int              `json:"running_commands,omitempty"`
	// WouldRefuse (plan): a session runs a command, so --yes refuses this
	// host unless --force.
	WouldRefuse         bool              `json:"would_refuse,omitempty"`
	SessionsRestored    []restoredSession `json:"sessions_restored,omitempty"`
	SessionsNotRestored []lostSession     `json:"sessions_not_restored,omitempty"`
	// ResidentInventory (result): the restarted daemon was started with
	// --resident-inventory; FlagsCarried names the flags it got from the
	// daemon it replaced rather than from this command.
	ResidentInventory bool     `json:"resident_inventory,omitempty"`
	FlagsCarried      []string `json:"flags_carried,omitempty"`
	ErrorCode         string   `json:"error_code,omitempty"`
	Error             string   `json:"error,omitempty"`
	Hint              string   `json:"hint,omitempty"`

	host fleetHost
}

type upgradeSummary struct {
	Hosts               int `json:"hosts"`
	UpToDate            int `json:"up_to_date"`
	Stale               int `json:"stale"` // hosts to upgrade (incl. no_daemon)
	Unreachable         int `json:"unreachable"`
	Upgraded            int `json:"upgraded,omitempty"`
	Refused             int `json:"refused,omitempty"`
	Failed              int `json:"failed,omitempty"`
	SessionsRestored    int `json:"sessions_restored,omitempty"`
	CWDNotRestored      int `json:"cwd_not_restored,omitempty"`
	SessionsNotRestored int `json:"sessions_not_restored,omitempty"`
}

type upgradeReport struct {
	ClientVersion string              `json:"client_version"`
	Executed      bool                `json:"executed"`
	Force         bool                `json:"force,omitempty"`
	Hosts         []upgradeHostReport `json:"hosts"`
	NotPreserved  string              `json:"not_preserved"`
	Summary       upgradeSummary      `json:"summary"`
}

// newUpgradeCmd is `hauntty upgrade`, its flags bound to o.
func newUpgradeCmd(o *upgradeOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "upgrade [user@host ...]",
		Short: "Update hauntty across the fleet (restart stale daemons onto the current binary)",
		Long: `Bring hosts up to this client's version.

With no arguments, the fleet is every host reachable through a live local
session. Pass explicit ssh targets, or --hosts-file, to drive the list from
somewhere else (an infrastructure registry, a text file) — hauntty stays
registry-agnostic: it upgrades what you name.

Upgrading a host means restarting its daemon, which ends every session on that
host, so this is a two-step command: run it to see the plan (every session the
restart ends, its cwd, and any command it is running), add --yes to execute.
--dry-run is the explicit form of the preview.

After the restart every session is re-created under the same name, in the same
working directory (a cwd that no longer exists is reported; the session then
starts in its home directory). Environment variables, shell variables,
functions and aliases, background jobs, history, SIDs and seq numbers do not
survive. A host where a session is running a command is refused under --yes
unless --force, which kills that command.

A daemon that was started with --resident-inventory is restarted with it:
the flag is carried over (the result says so). --resident-inventory starts
every restarted daemon with it; --resident-inventory=false starts them
without it.

--json prints one object: {client_version, executed, hosts:[{target, status,
daemon_version, sessions[], running_commands, would_refuse,
sessions_restored[{name, sid, old_sid, cwd, cwd_restored, note}],
sessions_not_restored[], resident_inventory, flags_carried[], error_code,
error}], not_preserved, summary}.

A host whose daemon already matches this client is skipped, not restarted.
A daemon with no ssh target recorded on this client is listed under the user
and host name it reports and is not upgraded (status unreachable, error_code
target_not_recorded): a reported name is never connected to. Name its target.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			o.residentTyped = cmd.Flags().Changed("resident-inventory")
			hosts, err := fleetCandidates(args, o.hostsFile)
			if err != nil {
				return err
			}
			rep := upgradeReport{ClientVersion: VersionString(), Force: o.force, NotPreserved: notPreservedNote, Hosts: []upgradeHostReport{}}
			if len(hosts) == 0 {
				if o.json {
					printJSON(rep)
					return nil
				}
				fmt.Println("no hosts found — pass ssh targets explicitly, or connect to a host first")
				return nil
			}
			for _, h := range hosts {
				rep.Hosts = append(rep.Hosts, planHost(h, o.force))
			}
			rep.Summary = summarizeUpgrade(rep.Hosts)
			execute := o.yes && !o.dryRun

			if !o.json {
				printUpgradePlan(rep, execute)
			}
			s := rep.Summary
			if s.Stale == 0 || !execute {
				if o.json {
					printJSON(rep)
				}
				if s.Stale == 0 && s.Unreachable > 0 {
					if o.json {
						return &ExitError{Code: 1, Silent: true}
					}
					return fmt.Errorf("nothing to upgrade among the reachable hosts; %d unreachable", s.Unreachable)
				}
				return nil
			}

			rep.Executed = true
			if !o.json {
				fmt.Printf("\nupgrading %d host(s)...\n", s.Stale)
			}
			for i := range rep.Hosts {
				if r := &rep.Hosts[i]; r.Status == "stale" || r.Status == "no_daemon" {
					executeUpgrade(r, o.force, o.restartFlags())
					if !o.json {
						printUpgradeResult(r)
					}
				}
			}
			rep.Summary = summarizeUpgrade(rep.Hosts)
			s = rep.Summary
			if o.json {
				printJSON(rep)
			} else {
				fmt.Printf("\nupgraded %d/%d host(s)", s.Upgraded, s.Upgraded+s.Refused+s.Failed)
				if s.Refused > 0 {
					fmt.Printf("; %d refused (a session is running a command — --force kills it)", s.Refused)
				}
				fmt.Printf("\nnote: %s\n", notPreservedNote)
			}
			if s.Failed > 0 || s.Refused > 0 {
				if o.json {
					return &ExitError{Code: 1, Silent: true}
				}
				return fmt.Errorf("%d host(s) failed to upgrade, %d refused", s.Failed, s.Refused)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&o.dryRun, "dry-run", false, "Show the plan and exit (the default when --yes is absent)")
	cmd.Flags().BoolVarP(&o.yes, "yes", "y", false, "Execute the upgrade (restarts daemons; their sessions end and are re-created by name and cwd)")
	cmd.Flags().BoolVar(&o.force, "force", false, "With --yes: restart a host even when a session is running a command (that command is killed)")
	cmd.Flags().BoolVar(&o.residentInventory, "resident-inventory", false, "With --yes: start every daemon this upgrade restarts with --resident-inventory (see `hauntty daemon --help`); =false starts them without it. Not given, a daemon that was started with it keeps it")
	cmd.Flags().BoolVar(&o.json, "json", false, "One JSON object: the plan, or with --yes the result (sessions_restored per host)")
	cmd.Flags().StringVar(&o.hostsFile, "hosts-file", "", "Read ssh targets from a file (one per line, # comments allowed)")
	return cmd
}

var upgradeCmd = newUpgradeCmd(&upgradeOptions{})

// planHost classifies one candidate and lists what its restart would end.
func planHost(h fleetHost, force bool) upgradeHostReport {
	r := upgradeHostReport{Target: h.Target, DaemonVersion: h.Version, TargetGuessed: h.Guessed, host: h}
	switch {
	case h.Sock != "":
		r.ReachedVia = "forward"
	case h.Remote != nil:
		r.ReachedVia = "remote-cli"
	}
	switch {
	case h.Note != "":
		r.Status, r.ErrorCode, r.Error = "unreachable", "unreachable", h.Note
		return r
	case h.Guessed:
		// The target is the host name the daemon reports: never a place to
		// ssh to and deploy, since the daemon chose it.
		r.Status, r.ErrorCode = "unreachable", "target_not_recorded"
		r.Error = fmt.Sprintf("no ssh target is recorded on this client for the daemon behind socket %s; it reports itself as %s, and a reported host name is not used as a target, so this host is not upgraded",
			socketSID(h.Sock), h.Target)
		r.Hint = "hauntty upgrade <user@host> (the ssh target you connect it with)"
		return r
	case h.Sock == "" && h.Remote == nil:
		r.Status = "no_daemon"
		return r
	case h.Version != "" && h.Version == VersionString():
		r.Status = "up_to_date"
		return r
	}
	r.Status = "stale"
	r.Sessions = h.Snapshot
	r.RunningCommands = len(runningIn(h.Snapshot))
	r.WouldRefuse = r.RunningCommands > 0 && !force
	return r
}

func summarizeUpgrade(hosts []upgradeHostReport) upgradeSummary {
	s := upgradeSummary{Hosts: len(hosts)}
	for _, r := range hosts {
		switch r.Status {
		case "up_to_date":
			s.UpToDate++
		case "unreachable":
			s.Unreachable++
		case "stale", "no_daemon":
			s.Stale++
		case "upgraded":
			s.Upgraded++
		case "refused":
			s.Refused++
		case "failed":
			s.Failed++
		}
		s.SessionsRestored += len(r.SessionsRestored)
		s.SessionsNotRestored += len(r.SessionsNotRestored)
		for _, x := range r.SessionsRestored {
			if x.CWD != "" && !x.CWDRestored {
				s.CWDNotRestored++
			}
		}
	}
	if s.Upgraded+s.Refused+s.Failed > 0 {
		s.Stale += s.Upgraded + s.Refused + s.Failed // stale = hosts the run set out to upgrade
	}
	return s
}

// printUpgradePlan is the text plan: per host its state, and for a stale one
// every session the restart ends and re-creates.
func printUpgradePlan(rep upgradeReport, execute bool) {
	fmt.Printf("client version: %s\n\n", shortVersion(rep.ClientVersion))
	var running []string
	for _, r := range rep.Hosts {
		h := r.host
		switch r.Status {
		case "unreachable":
			fmt.Printf("  %-28s  %s\n", shown(r.Target), shown(r.Error))
			continue
		case "no_daemon":
			fmt.Printf("  %-28s  no daemon running — connect will deploy and start one\n", r.Target)
			continue
		case "up_to_date":
			fmt.Printf("  %-28s  up to date (%s)\n", r.Target, shortVersion(r.DaemonVersion))
			continue
		}
		from := "daemon version unknown (it reports none)"
		if r.DaemonVersion != "" {
			from = shortVersion(r.DaemonVersion)
		}
		fmt.Printf("  %-28s  %s → %s  (restarts %d session(s), re-created by name)%s\n",
			r.Target, from, shortVersion(rep.ClientVersion), len(r.Sessions), remoteNote(h))
		for _, s := range r.Sessions {
			mark := " "
			if s.Primary {
				mark = "*"
			}
			line := fmt.Sprintf("      %s %-20s cwd=%s", mark, orStr(shown(s.Name), "(unnamed "+shown(s.SID)+" — cannot be re-created)"), orStr(shown(s.CWD), "?"))
			if s.RunningSeq > 0 {
				line += fmt.Sprintf("   running seq %d (%s) — a restart kills it", s.RunningSeq, idleDuration(time.Duration(s.RunningForS)*time.Second))
				running = append(running, shown(sessionLabel(s))+" on "+r.Target)
			}
			fmt.Println(line)
		}
	}
	s := rep.Summary
	if s.Unreachable > 0 {
		fmt.Printf("\n%d host(s) could not be reached and were not assessed\n", s.Unreachable)
	}
	if s.Stale == 0 {
		if s.Unreachable == 0 {
			fmt.Println("\nfleet is up to date; nothing to do")
		}
		return
	}
	if len(running) > 0 {
		if rep.Force {
			fmt.Printf("\n! %d session(s) are running a command (%s): --force kills them\n", len(running), strings.Join(running, ", "))
		} else {
			fmt.Printf("\n! %d session(s) are running a command (%s): --yes refuses those host(s) unless --force, which kills the command\n", len(running), strings.Join(running, ", "))
		}
	}
	if !execute {
		fmt.Printf("\n%d host(s) would be upgraded. Re-run with --yes to execute.\n", s.Stale)
		fmt.Printf("note: %s\n", notPreservedNote)
	}
}

// executeUpgrade restarts one host and records what it re-created.
func executeUpgrade(r *upgradeHostReport, force bool, rf restartFlags) {
	h := r.host
	var out *upgradeOutcome
	var err error
	switch {
	case h.Sock == "" && h.Remote == nil:
		// No daemon at all: a plain connect deploys and starts the
		// current binary, which is the whole upgrade.
		var res *sshx.BootstrapResult
		flags, _ := rf.resolve(false) // no daemon: nothing to carry over
		if res, err = bootstrapHost(h.Target, "", "", flags); err == nil {
			out = &upgradeOutcome{Result: res, Flags: flags}
		}
	case h.Sock == "":
		// A live daemon with no local forward: stop it through its own CLI
		// on the host, then bootstrap as for a fresh host.
		out, err = upgradeViaRemoteCLI(h.Target, force, rf)
	default:
		out, err = upgradeDaemon(h.Target, h.Sock, "", "", force, rf)
	}
	if out != nil && out.Before != nil {
		r.Sessions = out.Before // the snapshot taken right before the restart
		r.RunningCommands = len(runningIn(out.Before))
	}
	r.WouldRefuse = false
	if err != nil {
		r.Status, r.ErrorCode, r.Error = "failed", "upgrade_failed", err.Error()
		if ce := (*codedError)(nil); errors.As(err, &ce) {
			r.ErrorCode, r.Error, r.Hint = ce.Code, ce.Msg, ce.Hint
			if ce.Code == "session_running" {
				r.Status = "refused"
			}
		}
		return
	}
	r.Status = "upgraded"
	// Record what a connect to this target would: the new socket's target
	// and the primary under the name its daemon reports. upgradeDaemon has
	// already carried over what was bound through the old socket; the two
	// paths that start from no local forward had nothing to carry.
	now := queryDaemon(out.Result.SockPath)
	if _, err := bindConnected(out.Result.SID, h.Target, out.Result.SID, envName(now.Name, "the daemon on "+h.Target), ""); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %s: %v\n", h.Target, err)
	}
	r.NowRunning = now.Version
	r.SessionsRestored, r.SessionsNotRestored = out.Restored, out.Lost
	r.ResidentInventory, r.FlagsCarried = out.Flags.ResidentInventory, out.Carried
}

// printUpgradeResult is the text form of one executed host.
func printUpgradeResult(r *upgradeHostReport) {
	fmt.Printf("\n== %s\n", r.Target)
	switch r.Status {
	case "refused":
		fmt.Fprintf(os.Stderr, "   refused: %s\n   hint: %s\n", shown(r.Error), shown(r.Hint))
		return
	case "failed":
		fmt.Fprintf(os.Stderr, "   failed: %s\n", shown(r.Error))
		return
	}
	fmt.Printf("   now running %s; re-created %d of %d session(s)\n", shortVersion(r.NowRunning), len(r.SessionsRestored), len(r.Sessions))
	if len(r.FlagsCarried) > 0 {
		fmt.Printf("   %s\n", carriedNote(r.Target, r.FlagsCarried))
	} else if r.ResidentInventory {
		fmt.Printf("   started with --resident-inventory\n")
	}
	for _, x := range r.SessionsRestored {
		mark := " "
		if x.Primary {
			mark = "*"
		}
		cwd := ""
		switch {
		case x.CWD == "":
		case x.CWDRestored:
			cwd = "  cwd=" + shown(x.CWD)
		default:
			cwd = "  cwd not restored: " + shown(x.Note)
		}
		fmt.Printf("   %s %-20s %s%s\n", mark, shown(x.Name), shown(x.SID), cwd)
	}
	for _, l := range r.SessionsNotRestored {
		fmt.Printf("   ! %-20s not re-created: %s\n", shown(orStr(l.Name, l.OldSID)), shown(l.Reason))
	}
}

// fleetCandidates builds the host list: explicit args and/or hostsFile
// (--hosts-file) first, otherwise every host with a live local session.
// Each candidate is annotated with what its running daemon reports.
func fleetCandidates(args []string, hostsFile string) ([]fleetHost, error) {
	explicit := append([]string{}, args...)
	if hostsFile != "" {
		f, err := os.Open(hostsFile)
		if err != nil {
			return nil, fmt.Errorf("read hosts file: %w", err)
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			explicit = append(explicit, strings.Fields(line)[0])
		}
	}

	// Index live daemons by the ssh target they were reached through.
	live := map[string]fleetHost{}
	for _, c := range allLocalSessions() {
		if !c.Info.Primary {
			continue
		}
		target := targetFor(c.Info.SID)
		guessed := target == ""
		if target == "" {
			// No target recorded (connected by an older client, or the
			// record was cleared): the reported identity labels the row and
			// is never connected to (planHost).
			target = c.Info.User + "@" + c.Info.Host
		}
		h := fleetHost{Target: target, Sock: c.Sock, PrimarySID: c.Info.SID, Name: c.Info.Name, Guessed: guessed}
		if ver, snap, err := snapshotDaemon(c.Sock); err == nil {
			h.Version, h.Snapshot, h.Sessions = ver, snap, len(snap)
		}
		live[target] = h
	}
	// Housekeeping: entries of sockets that are gone. A failure leaves stale
	// entries, which bind nothing that answers.
	_ = forgetGoneSockets(func(sid string) bool {
		_, err := os.Lstat(protocol.SocketPath(sid))
		return err == nil
	})

	if len(explicit) > 0 {
		out := make([]fleetHost, 0, len(explicit))
		seen := map[string]bool{}
		for _, t := range explicit {
			if seen[t] {
				continue
			}
			seen[t] = true
			// A row keyed by a daemon's reported name is not the typed
			// target: that host is asked over ssh like one with no forward.
			if h, ok := live[t]; ok && !h.Guessed {
				out = append(out, h)
				continue
			}
			// No local forward reaches this host. That is not "no daemon":
			// ask the host itself (remote01 had a live daemon with 16
			// sessions behind no forward at all).
			st, err := sshx.ProbeRemote(t)
			switch {
			case err != nil:
				out = append(out, fleetHost{Target: t, Note: fmt.Sprintf("unreachable: %v", err)})
			case st.PrimarySID == "":
				out = append(out, fleetHost{Target: t}) // truly no daemon: connect will deploy+start
			default:
				rs := st
				out = append(out, fleetHost{Target: t, PrimarySID: st.PrimarySID, Name: st.PrimaryName,
					Sessions: st.Sessions, Version: st.DaemonVersion, Remote: &rs, Snapshot: snapshotFromRemote(st.List)})
			}
		}
		return out, nil
	}

	out := make([]fleetHost, 0, len(live))
	for _, h := range live {
		out = append(out, h)
	}
	return out, nil
}

// remoteNote marks a host whose daemon was found by asking the host, because
// no local forward reaches it; its restart goes through the remote CLI.
func remoteNote(h fleetHost) string {
	if h.Remote != nil {
		return "  [no local forward — daemon reported by the host itself; stop goes via its CLI]"
	}
	return ""
}

// daemonVersionAt reports the running version and session count at a socket.
func daemonVersionAt(sock string) (string, int) {
	conn, err := protocol.DialDaemon(sock)
	if err != nil {
		return "", 0
	}
	defer conn.Close()
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
	if err != nil {
		return "", 0
	}
	return resp.DaemonVersion, len(resp.Sessions)
}

func init() {
	rootCmd.AddCommand(upgradeCmd)
}
