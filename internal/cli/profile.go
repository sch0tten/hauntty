package cli

import (
	"bytes"
	"fmt"
	"os"
	"strings"
)

// The caller profile (ADR-0010): ONE switch for who is
// calling, the way TERM and a terminal check let a Unix tool change its
// behaviour for its caller.
//
//	agent   a model drives hauntty and reads every byte it prints: lines
//	        under contract instead of envelopes, a bounded output, the next
//	        step named
//	human   a person at a terminal
//	script  anything else — exactly the behaviour before profiles existed
//
// Resolved once per invocation, in this order: --profile, HAUNTTY_PROFILE,
// an agent harness that announces itself (AI_AGENT or CLAUDECODE set),
// stdout is a terminal → human, otherwise script.
//
// The profile changes DEFAULTS AND PRESENTATION ONLY, never what a command
// does, and an explicit format flag (--json, --raw, --flat, --tree,
// --per-machine, …) always wins. This file is the one place that decides
// it: commands ask currentProfile / agentDefaults, they never read the
// environment themselves.

const (
	profileAgent  = "agent"
	profileHuman  = "human"
	profileScript = "script"
)

// The resolution of this invocation (set by initProfile; tests pin it).
var (
	activeProfile    string
	activeProfileWhy string
)

// resolveProfile decides the profile from its three inputs. why names what
// decided it, in the words the guide's first line prints.
func resolveProfile(flagVal string, getenv func(string) string, stdoutTTY bool) (profile, why string, err error) {
	valid := func(v, from string) (string, string, error) {
		switch v = strings.ToLower(strings.TrimSpace(v)); v {
		case profileAgent, profileHuman, profileScript:
			return v, from, nil
		}
		return "", "", &codedError{Code: "usage", Msg: fmt.Sprintf("%s %q: the profile is one of agent, human, script", from, v),
			Hint: "hauntty --profile agent <command>   (or unset it: the profile is then detected)"}
	}
	agentVar, agentSays := harnessSaysAgent(getenv) // the table's order, after hauntty's own variable
	switch {
	case strings.TrimSpace(flagVal) != "":
		return valid(flagVal, "--profile")
	case strings.TrimSpace(getenv("HAUNTTY_PROFILE")) != "":
		return valid(getenv("HAUNTTY_PROFILE"), "HAUNTTY_PROFILE")
	case agentSays:
		return profileAgent, agentVar, nil
	case stdoutTTY:
		return profileHuman, "stdout is a terminal", nil
	}
	return profileScript, "stdout is not a terminal", nil
}

// profileArg reads --profile out of the raw arguments: the profile shapes
// how even a flag error is printed, so it is needed before cobra has parsed
// anything. Stops at "--".
func profileArg(args []string) string {
	for i, a := range args {
		switch {
		case a == "--":
			return ""
		case a == "--profile" && i+1 < len(args):
			return args[i+1]
		case strings.HasPrefix(a, "--profile="):
			return strings.TrimPrefix(a, "--profile=")
		}
	}
	return ""
}

// machineRun says whether this invocation is hauntty talking to hauntty —
// the daemon, a lease holder, a harness hook whose stdout another program
// parses, a staged or guest-side `--self` run whose output another hauntty
// parses. Such a run is always the script profile, whatever the environment
// of the shell it was started from says.
func machineRun(args []string) bool {
	for i, a := range args {
		if a == "--" {
			break
		}
		if a == "--self" || i == 0 && (a == "daemon" || a == "lease" || a == "hook") {
			return true
		}
	}
	return false
}

// initProfile resolves the profile for this invocation from the raw
// arguments and the environment. A bad value is an error before anything runs.
func initProfile(args []string) error {
	if machineRun(args) {
		activeProfile, activeProfileWhy = profileScript, "a machine-to-machine run"
		return nil
	}
	p, why, err := resolveProfile(profileArg(args), os.Getenv, isTTY(os.Stdout))
	if err != nil {
		activeProfile, activeProfileWhy = profileScript, "invalid profile"
		return err
	}
	activeProfile, activeProfileWhy = p, why
	return nil
}

// currentProfile is the profile of this invocation.
func currentProfile() string {
	if activeProfile == "" {
		_ = initProfile(os.Args[1:]) // Execute has reported a bad --profile; here it falls back to script
	}
	return activeProfile
}

// profileLine is "profile=agent (AI_AGENT)": the profile and what decided it.
func profileLine() string {
	return profileLineOf(currentProfile(), activeProfileWhy)
}

// profileLineOf is the profile line of profile p, decided by why.
func profileLineOf(p, why string) string {
	return fmt.Sprintf("profile=%s (%s)", p, why)
}

// agentProfile says whether a model is the caller.
func agentProfile() bool { return currentProfile() == profileAgent }

// withProfileJSON adds "profile" to a JSON object's envelope (as its last
// property). The script profile's envelopes are left byte for byte as they
// were before profiles existed, unless always is set (capabilities: the
// place a caller asks).
func withProfileJSON(raw []byte, always bool) []byte {
	p := currentProfile()
	if p == profileScript && !always {
		return raw
	}
	body := bytes.TrimRight(raw, " \n")
	if len(body) < 2 || body[0] != '{' || body[len(body)-1] != '}' {
		return raw
	}
	tail := raw[len(body):]
	add := fmt.Sprintf(`"profile":%q}`, p)
	if inner := bytes.TrimSpace(body[1 : len(body)-1]); len(inner) > 0 {
		add = "," + add
	}
	out := append(append([]byte{}, body[:len(body)-1]...), add...)
	return append(out, tail...)
}
