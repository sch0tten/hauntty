package cli

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/spf13/cobra"
)

// Version, Commit and BuildDate identify this build. main sets them from the
// values the linker stamped; `connect` compares the whole version line to
// decide whether a host's binary is this one.
var (
	Version   string
	Commit    string
	BuildDate string
)

var rootCmd = &cobra.Command{
	Use:   "hauntty",
	Short: "Persistent, observable shell sessions on remote hosts, for AI agents",
	Long:  "hauntty gives LLM agents persistent, observable shell sessions on remote hosts.",
	// A runtime error is one line naming the failure; dumping the whole usage
	// block after it buried the actual message (and main prints the error, so
	// cobra printing it too showed it twice).
	SilenceUsage:  true,
	SilenceErrors: true,
}

// Execute runs the command line and returns its error. main turns the error
// into an exit code with ExitCode.
func Execute() error {
	// The collectors compare a guest-side hauntty's version with this build's
	// (a census with --deploy never downgrades a guest), and they run in a
	// daemon, in `--self` and in a staged run alike — so every invocation
	// knows its own version, not only `hauntty daemon`.
	daemon.SetVersion(VersionString())
	addCompletionInstall(rootCmd)
	// Who is calling (profile.go): decided once, before anything is parsed
	// or printed, from the raw arguments and the environment.
	if err := initProfile(os.Args[1:]); err != nil {
		return err
	}
	// The agent profile bounds what is printed and closes it with the next
	// step (agentout.go); everything else prints as it always did.
	beginOutput(os.Args[1:])
	c, err := rootCmd.ExecuteC()
	endOutput(c)
	return err
}

func init() {
	// Flag mistakes still point at the usage, in one line rather than the block.
	rootCmd.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		// A misspelt flag is answered with the nearest ones and a command
		// that works — not with a --help to go and read.
		var ue *codedError
		if errors.As(unknownFlagError(c, err), &ue) {
			if jsonRequested() {
				return emitJSONError(ue, "usage")
			}
			if agentProfile() {
				return ue
			}
			return fmt.Errorf("%s e.g. %s\nrun '%s --help' for usage", ue.Msg, ue.Hint, c.CommandPath())
		}
		err = fmt.Errorf("%w\nrun '%s --help' for usage", err, c.CommandPath())
		if jsonRequested() {
			// A --json caller gets JSON for a bad flag too, not a stderr line
			// that its json.load turns into a traceback.
			return emitJSONError(err, "usage")
		}
		return err
	})
	// The profile is read from the raw arguments before anything is
	// parsed (initProfile); the flag is declared so that cobra accepts it
	// and lists it.
	rootCmd.PersistentFlags().String("profile", "", "Who is calling: agent (lines under contract, bounded output, the next step named), human, or script (exactly the classic behaviour). Default: detected — HAUNTTY_PROFILE, an agent harness ($AI_AGENT or $CLAUDECODE set), a terminal = human, else script. Changes defaults and presentation only; --json, --raw, --flat … always win (the agent profile still bounds --flat and --per-machine)")
	rootCmd.PersistentFlags().Bool("no-hints", false, "Agent profile: do not end the output with a \"next:\" line")
	rootCmd.AddCommand(daemonCmd)
	rootCmd.AddCommand(execCmd)
	rootCmd.AddCommand(pollCmd)
	rootCmd.AddCommand(readCmd)
	rootCmd.AddCommand(peekCmd)
	rootCmd.AddCommand(attachCmd)
	rootCmd.AddCommand(listCmd)
	rootCmd.AddCommand(killCmd)
	rootCmd.AddCommand(cleanCmd)
	rootCmd.AddCommand(uninstallCmd)
	rootCmd.AddCommand(spawnCmd)
	rootCmd.AddCommand(corpusCmd)
	rootCmd.AddCommand(versionCmd)
}

// shortVersion reduces a full version string ("hauntty v1.2.3 (abc123, …)")
// to just its version token ("v1.2.3") for compact human messages. Comparison
// always uses the full string; only display is shortened. A daemon reports
// the version it shows, so the token is escaped for the terminal (shown):
// a well-formed version is unchanged.
func shortVersion(s string) string {
	f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(s), "hauntty"))
	if len(f) == 0 {
		return shown(s)
	}
	return shown(f[0])
}

// VersionString returns the full version string for display and comparison.
func VersionString() string {
	if Version == "dev" {
		return "hauntty dev"
	}
	return fmt.Sprintf("hauntty %s (%s, %s)", Version, Commit, BuildDate)
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version",
	Run: func(cmd *cobra.Command, args []string) {
		// stdout, deliberately. cobra's cmd.Println goes to stderr, and the
		// deploy compares what `version` prints on stdout at both ends: two
		// empty answers would read as "same version" and skip every upgrade.
		// The version string is a result, not a diagnostic.
		fmt.Println(VersionString())
	},
}

// compareVersions orders two version strings as `git describe` prints them
// ("hauntty v1.2.3-7-ge18c6b0 (…)"): by the vX.Y.Z tag, then by the commit
// count past it. Returns -1, 0, +1; 0 also when either cannot be parsed.
func compareVersions(a, b string) int {
	pa, oka := parseVersion(shortVersion(a))
	pb, okb := parseVersion(shortVersion(b))
	if !oka || !okb {
		return 0
	}
	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// parseVersion reads "v1.2.3", "v1.2.3-7-gabc", "v1.2.3-dirty" into
// [major, minor, patch, commits-past-tag].
func parseVersion(v string) ([4]int, bool) {
	var out [4]int
	v = strings.TrimPrefix(v, "v")
	parts := strings.SplitN(v, "-", 3)
	nums := strings.Split(parts[0], ".")
	if len(nums) != 3 {
		return out, false
	}
	for i, n := range nums {
		x, err := strconv.Atoi(n)
		if err != nil {
			return out, false
		}
		out[i] = x
	}
	if len(parts) >= 2 {
		if x, err := strconv.Atoi(parts[1]); err == nil {
			out[3] = x
		}
	}
	return out, true
}

// skewDirection says which side is behind, for skew messages.
func skewDirection(daemonVersion string) string {
	if sameCommit(daemonVersion, VersionString()) {
		return "same commit, rebuilt — no code change"
	}
	switch compareVersions(daemonVersion, VersionString()) {
	case 1:
		return "the daemon is newer"
	case -1:
		return "the daemon is older"
	default:
		return "different builds"
	}
}

// sameCommit reports whether two full version strings were built from the same
// tag and commit and differ only in build date — a plain rebuild, not a code
// change. Staleness (upgrade) still compares the whole string: a different
// binary is a different binary. Only the wording of the message changes.
func sameCommit(a, b string) bool {
	ca, cb := commitOf(a), commitOf(b)
	return ca != "" && ca == cb && shortVersion(a) == shortVersion(b)
}

// commitOf extracts the commit from "hauntty vX (commit, date)".
func commitOf(v string) string {
	i, j := strings.Index(v, "("), strings.Index(v, ",")
	if i < 0 || j < i {
		return ""
	}
	return strings.TrimSpace(v[i+1 : j])
}
