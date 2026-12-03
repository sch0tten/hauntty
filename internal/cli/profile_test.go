package cli

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// Tests run in the script profile unless they say otherwise: the suite is
// usually started by an agent harness (AI_AGENT / CLAUDECODE are in its
// environment), and a golden file must not depend on who ran the tests.
func init() { activeProfile, activeProfileWhy = profileScript, "tests" }

// withProfile sets the caller profile for one test.
func withProfile(t *testing.T, p string) {
	t.Helper()
	savedP, savedW := activeProfile, activeProfileWhy
	t.Cleanup(func() { activeProfile, activeProfileWhy = savedP, savedW })
	activeProfile, activeProfileWhy = p, "test"
}

// Every branch of the resolution, in its order.
func TestProfileResolution(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	for _, tt := range []struct {
		name, flag string
		env        func(string) string
		tty        bool
		want, why  string
	}{
		{"nothing, a pipe", "", env(), false, "script", "stdout is not a terminal"},
		{"nothing, a terminal", "", env(), true, "human", "stdout is a terminal"},
		{"AI_AGENT", "", env("AI_AGENT", "harness_2"), false, "agent", "AI_AGENT"},
		{"CLAUDECODE", "", env("CLAUDECODE", "1"), false, "agent", "CLAUDECODE"},
		{"an agent harness with a terminal is still an agent", "", env("AI_AGENT", "x"), true, "agent", "AI_AGENT"},
		{"HAUNTTY_PROFILE beats the harness", "", env("HAUNTTY_PROFILE", "script", "AI_AGENT", "x", "CLAUDECODE", "1"), true, "script", "HAUNTTY_PROFILE"},
		{"HAUNTTY_PROFILE=human in a pipe", "", env("HAUNTTY_PROFILE", " Human "), false, "human", "HAUNTTY_PROFILE"},
		{"--profile beats the environment", "script", env("HAUNTTY_PROFILE", "agent", "AI_AGENT", "x"), true, "script", "--profile"},
		{"--profile agent with nothing else", "agent", env(), false, "agent", "--profile"},
	} {
		got, why, err := resolveProfile(tt.flag, tt.env, tt.tty)
		if err != nil || got != tt.want || why != tt.why {
			t.Errorf("%s: %q (%s), %v; want %q (%s)", tt.name, got, why, err, tt.want, tt.why)
		}
	}
	// A value that is no profile is refused, naming where it came from and the valid ones.
	for flag, e := range map[string]func(string) string{"robot": env(), "": env("HAUNTTY_PROFILE", "robot")} {
		_, _, err := resolveProfile(flag, e, false)
		var ce *codedError
		if !errors.As(err, &ce) || ce.Code != "usage" || !strings.Contains(err.Error(), "agent, human, script") {
			t.Errorf("profile %q: %v", flag, err)
		}
	}
	// The flag is read from the raw arguments, before cobra parses anything.
	for args, want := range map[string]string{
		"exec --profile agent -s x true": "agent", "--profile=human list": "human", "exec -s x -- echo --profile agent": "", "list": "", "exec --profile": "",
	} {
		if got := profileArg(strings.Fields(args)); got != want {
			t.Errorf("profileArg(%q) = %q, want %q", args, got, want)
		}
	}
	// hauntty talking to hauntty is always the script profile.
	for args, want := range map[string]bool{
		"daemon --orphan-grace 5m": true, "lease abcd1234": true, "inventory --self --json": true, "kernel --self": true,
		"inventory --each a,b": false, "exec -s x -- hauntty daemon": false, "exec -s x daemon": false,
	} {
		if got := machineRun(strings.Fields(args)); got != want {
			t.Errorf("machineRun(%q) = %v", args, got)
		}
	}
	t.Setenv("AI_AGENT", "harness_2")
	saved, savedWhy := activeProfile, activeProfileWhy
	t.Cleanup(func() { activeProfile, activeProfileWhy = saved, savedWhy })
	if err := initProfile([]string{"inventory", "--self", "--json"}); err != nil || activeProfile != profileScript {
		t.Errorf("a --self run under an agent's environment: %q %v", activeProfile, err)
	}
	if err := initProfile([]string{"list"}); err != nil || activeProfile != profileAgent || profileLine() != "profile=agent (AI_AGENT)" {
		t.Errorf("an agent's own call: %q (%s) %v", activeProfile, profileLine(), err)
	}
	if err := initProfile([]string{"list", "--profile", "nobody"}); err == nil {
		t.Error("an invalid --profile must stop the call")
	}
}

// The profile is reported: in every --json envelope (but the script
// profile's, which stays byte for byte what it was), by capabilities in
// every profile, and on the guide's first line.
func TestProfileIsReported(t *testing.T) {
	obj := map[string]any{"rc": 0}
	for _, p := range []string{profileAgent, profileHuman} {
		withProfile(t, p)
		out := censustest.CaptureStdout(t, func() { printJSON(obj) })
		var back map[string]any
		if err := json.Unmarshal([]byte(out), &back); err != nil || back["profile"] != p || !strings.HasSuffix(strings.TrimSpace(out), `"profile":"`+p+`"}`) {
			t.Errorf("%s: envelope %s (%v)", p, out, err)
		}
		if first := strings.SplitN(renderGuide(false), "\n", 2)[0]; !strings.HasSuffix(first, "— profile="+p+" (test)") {
			t.Errorf("%s: the guide's first line: %s", p, first)
		}
	}
	withProfile(t, profileScript)
	if out := censustest.CaptureStdout(t, func() { printJSON(obj) }); out != "{\"rc\":0}\n" {
		t.Errorf("script: the envelope changed: %q", out)
	}
	if out := censustest.CaptureStdout(t, func() { printJSONProfile(obj, true) }); out != "{\"rc\":0,\"profile\":\"script\"}\n" {
		t.Errorf("capabilities reports the profile in every profile: %q", out)
	}
	// Shapes that are not a non-empty object.
	withProfile(t, profileAgent)
	for in, want := range map[string]string{"{}\n": "{\"profile\":\"agent\"}\n", "[1,2]\n": "[1,2]\n", "\"x\"\n": "\"x\"\n", "{\"a\":{\"b\":1}}": "{\"a\":{\"b\":1},\"profile\":\"agent\"}"} {
		if got := string(withProfileJSON([]byte(in), false)); got != want {
			t.Errorf("withProfileJSON(%q) = %q, want %q", in, got, want)
		}
	}
	for _, f := range []string{"profile", "no-hints"} {
		if rootCmd.PersistentFlags().Lookup(f) == nil {
			t.Errorf("the root command has no --%s", f)
		}
	}
}
