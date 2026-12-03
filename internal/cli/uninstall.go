package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
	"github.com/spf13/cobra"
)

var uninstallCmd = &cobra.Command{
	Use:   "uninstall <host>",
	Short: "Remove hauntty from a remote host",
	Long: `Stops the connecting account's hauntty daemons on the remote host and
removes what hauntty put there for that account:
  - The hauntty binary (/tmp/hauntty)
  - All session data (~/.hauntty/)
  - Socket symlinks (/tmp/hauntty-*.sock)
  - Staged binaries (/tmp/hauntty-staged-<uid>-*)
  - The staging directory a failed deploy left (/tmp/hauntty-stage.*)

Only the account's own daemons are stopped, and in /tmp only names that
belong to the connecting account are removed; another account's are left
where they are. Also cleans up the local socket symlinks for that host.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		host := args[0]

		fmt.Printf("stopping hauntty daemons on %s...\n", host)
		_, _ = sshx.Run(host, stopDaemonsScript) // no daemon to stop is not a failure; the removal below is what reports

		fmt.Printf("removing hauntty files on %s...\n", host)
		out, _ := sshx.Run(host, uninstallScript)
		// The last line, not the word anywhere: an rm error that names a
		// path such as /home/donegal/… is not a confirmation.
		if lines := strings.Split(strings.TrimSpace(out), "\n"); lines[len(lines)-1] != "done" {
			return fmt.Errorf("cleanup may have failed on %s: %s", host, out)
		}

		fmt.Printf("cleaning local sockets and tunnels for %s...\n", host)
		// The remote daemons are gone now, so every local socket that pointed
		// at this host fails the liveness probe — reap them AND their SSH
		// forwarders. (An `ssh -N -f` forwarder outlives its remote daemon and
		// keeps accepting connections; removing only dangling files left it
		// holding a dead socket that `list` then reported as `broken pipe`.)
		if _, _, err := reapDeadSockets(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: local socket cleanup: %v\n", err)
		}

		fmt.Printf("hauntty removed from %s\n", host)
		return nil
	},
}

// stopDaemonsScript ends the connecting account's daemons on the host.
var stopDaemonsScript = stopDaemonsScriptFor(sshx.RemoteBinary)

// stopDaemonsScriptFor matches what connect starts and nothing else: a
// process of the account's real user ID (pkill -U, with the ID from id -u,
// so a run as root stops root's daemons and no other account's) whose
// command line begins with "<binary> daemon" followed by a space or its end
// (pkill -f with an anchored extended regular expression, which procps,
// busybox and the BSD pkill of macOS all take). The shell that runs it, and
// a process whose arguments merely mention the text, do not begin with the
// binary's path and are not matched.
//
// It runs under /bin/sh whatever the account's login shell is and contains
// no single quote, because it travels inside one pair of them. pkill's exit
// status (1 when nothing matched) is not a failure: the removal that follows
// is what reports.
func stopDaemonsScriptFor(binary string) string {
	for _, c := range binary {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/_-", c)) {
			// A programming error, not input: the binary is a constant, or a
			// test's own directory.
			panic("uninstall: binary path " + binary + " needs quoting in a pattern")
		}
	}
	return `/bin/sh -c 'pkill -U "$(id -u)" -f "^` + binary + ` daemon( |\$)" 2>/dev/null; true'`
}

// uninstallScript removes the account's state directory, then the binary,
// the socket links, the staged binaries and any staging directory a failed
// deploy left, of those in /tmp only the ones that belong to the account.
// /tmp is shared and sticky: another account's name there is not this
// account's to remove, and trying would fail the whole uninstall, so each
// name is removed only if the name itself (a link is not followed) belongs
// to the account. The last line is "done" only when every removal it
// attempted succeeded.
//
// It runs under /bin/sh whatever the account's login shell is, and uses only
// rm, ls and id, so the same text works on Linux and macOS; it contains no
// single quote, because it travels inside one pair of them.
var uninstallScript = uninstallScriptFor("~", sshx.RemoteBinary, protocol.DefaultSocketDir, stagedDirPrefix, sshx.StageDirPrefix)

// uninstallScriptFor is uninstallScript for a home directory, a binary, a
// socket directory and the name prefixes of staged binaries and staging
// directories, none of which may contain a space or a quote. A staged
// binary's name carries the account's user ID after the prefix, so only
// the account's own names are even looked at.
func uninstallScriptFor(home, binary, sockDir, stagedPrefix, stagePrefix string) string {
	return "/bin/sh -c '" +
		"exec 2>&1; rm -rf " + home + "/.hauntty || exit 1; " +
		"for f in " + binary + " " + sockDir + "/hauntty-*.sock " + stagedPrefix + "$(id -u)-* " + stagePrefix + "*; do " +
		`if [ -e "$f" ] || [ -L "$f" ]; then set -- $(ls -ldn "$f"); if [ "$3" = "$(id -u)" ]; then rm -rf "$f" || exit 1; fi; fi; ` +
		"done; echo done'"
}
