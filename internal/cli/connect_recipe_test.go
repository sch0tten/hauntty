package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// connectRecipe is the shell lines of the agent guide's lifecycle that take
// connect's output into the environment: from the line that evaluates
// connect's output to the export.
func connectRecipe(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "agent-guide.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, lifecycle, ok := strings.Cut(string(doc), "\n## The lifecycle\n")
	if !ok {
		t.Fatal("docs/agent-guide.md has no section \"The lifecycle\"")
	}
	var recipe []string
	for _, l := range strings.Split(lifecycle, "\n") {
		switch {
		case len(recipe) == 0 && strings.HasPrefix(l, `eval "$(hauntty connect `):
			recipe = append(recipe, l)
		case len(recipe) > 0:
			recipe = append(recipe, l)
			if strings.HasPrefix(l, "export ") {
				return strings.Join(recipe, "\n")
			}
		}
	}
	t.Fatal("the lifecycle of docs/agent-guide.md has no eval of connect's output followed by an export")
	return ""
}

// The connect recipe of the agent guide works, in bash and in zsh, on what
// connect prints: HAUNTTY_SID ends up exported to the commands that follow,
// and nothing else of the shell's is overwritten. The recipe pipes nothing
// (rule 1 of the brief): it asks for the script profile, whose output for one
// host is only HAUNTTY_*= words. A shell function named hauntty stands in for
// the binary and prints the text the real code paths format — the script
// profile's when the recipe asks for it, else the agent profile's, whose
// host= and status= words a shell must not evaluate; nothing connects
// anywhere.
func TestConnectRecipeWorksOnWhatConnectPrints(t *testing.T) {
	recipe := connectRecipe(t)
	const sid, name, host = "0a1b2c3d", "x-node02", "ops@node02"

	var agent bytes.Buffer
	writeAgentOutput(&agent, []byte(agentSessionLine(name, sid, host, "started")+"\n"),
		"next: "+connectNext([]string{name})+"\n", outputBudgetDefault)
	outputs := map[string]string{
		"script profile":          connectLines(sid, name, protocol.SocketPath(sid), host),
		"script profile, no name": connectLines(sid, "", protocol.SocketPath(sid), host),
	}
	if strings.Contains(recipe, "|") {
		t.Errorf("the recipe pipes connect's output (rule 1: never cut or filter hauntty output):\n%s", recipe)
	}

	// Each shell without its startup files, so that only the recipe runs.
	shells := [][]string{{"bash", "--noprofile", "--norc"}}
	if _, err := exec.LookPath("zsh"); err == nil {
		shells = append(shells, []string{"zsh", "-f"})
	} else {
		t.Log("zsh not found: the recipe is run in bash only")
	}
	// Nothing of the caller's HAUNTTY_* or shell startup reaches the shells:
	// an exported HAUNTTY_SID inherited from here would hide a missing export.
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HAUNTTY_") && !strings.HasPrefix(kv, "BASH_ENV=") && !strings.HasPrefix(kv, "ENV=") {
			env = append(env, kv)
		}
	}
	dir := t.TempDir()
	for what, out := range outputs {
		file := filepath.Join(dir, "connect.out")
		if err := os.WriteFile(file, []byte(out), 0o600); err != nil {
			t.Fatal(err)
		}
		// host and status are names the agent profile's line also uses;
		// the recipe must leave a shell's own variables alone.
		agentFile := filepath.Join(dir, "connect.agent")
		if err := os.WriteFile(agentFile, agent.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		script := "hauntty() { case \" $* \" in *' --profile script '*|*' --profile=script '*) cat \"$CONNECT_OUT\";; *) cat \"$AGENT_OUT\";; esac; }\n" +
			"host=mine\n" +
			recipe + "\n" +
			"[ \"$host\" = mine ] || { echo \"host was overwritten: $host\" >&2; exit 3; }\n" +
			"/bin/sh -c 'printf %s \"$HAUNTTY_SID\"'\n"
		for _, argv := range shells {
			sh := argv[0]
			cmd := exec.Command(sh, append(argv[1:], "-c", script)...)
			cmd.Env = append(env[:len(env):len(env)], "CONNECT_OUT="+file, "AGENT_OUT="+agentFile)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil || stderr.Len() > 0 {
				t.Errorf("%s, %s: the recipe failed (%v): %s\nrecipe:\n%s\noutput:\n%s", sh, what, err, stderr.String(), recipe, out)
				continue
			}
			if got := stdout.String(); got != sid {
				t.Errorf("%s, %s: a command run after the recipe sees HAUNTTY_SID=%q, want %q\noutput:\n%s", sh, what, got, sid, out)
			}
		}
	}
}
