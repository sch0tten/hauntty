package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// What an agent harness is about to run, and what it is told before it runs
// it. A harness runs `hauntty hook claude` as a PreToolUse hook for every
// shell command its agent sends and as a SessionStart hook: the event arrives
// on stdin as one JSON object, and stdout is the whole answer, read by the
// harness rather than by a person.
//
// The gate answers a line that calls hauntty and nothing else. What the line
// breaks is decided by judgeCommand (gaterules.go), which quotes the brief; a
// session is handed that brief once, which is what the records of gatestate.go
// are for; and what the text cannot settle is a note rather than a refusal,
// because the line may still be the right one.
//
// The gate fails open. It always exits 0 and never writes on stderr: a hook
// that fails could stop the agent's shell, so an answer is always allowed to
// be absent, and what the gate cannot do it leaves undone and writes into the
// gate log instead. The answer is built in memory and handed to stdout once,
// because half an answer is worse than none.

// hookStdinMax is the largest hook event read; a larger one is not answered.
const hookStdinMax = 1 << 20

// hookClaudeSettings is what `hauntty hook claude --print-settings` prints.
const hookClaudeSettings = `{
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "hauntty hook claude"}]}
    ],
    "SessionStart": [
      {"matcher": "compact|clear", "hooks": [{"type": "command", "command": "hauntty hook claude"}]}
    ]
  }
}
`

// The harness answered here and the parts of its events the gate reads.
const (
	hookHarnessClaude = "claude"       // the one harness with a hook this verb answers
	hookPreToolUse    = "PreToolUse"   // the event before the harness runs a tool
	hookSessionStart  = "SessionStart" // the event when a session's context begins again
	hookBashTool      = "Bash"         // the tool whose command the gate reads
	hookDeny          = "deny"         // the permission decision that stops the command
)

// hookEvent is the part of a hook event the gate reads.
type hookEvent struct {
	SessionID string `json:"session_id"`
	Event     string `json:"hook_event_name"`
	Tool      string `json:"tool_name"`
	Source    string `json:"source"`
	Input     struct {
		Command string `json:"command"`
	} `json:"tool_input"`
}

// hookAnswer is an answer: one object, under the one key the harness reads.
type hookAnswer struct {
	Output hookOutput `json:"hookSpecificOutput"`
}

// hookOutput is what the harness does with the answer: the event it answers,
// and either the decision about the command or what the agent is handed to
// read. An empty field says nothing and is left out of the answer.
type hookOutput struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision,omitempty"`
	PermissionDecisionReason string `json:"permissionDecisionReason,omitempty"`
	AdditionalContext        string `json:"additionalContext,omitempty"`
}

// hookNameRE is the shape of a harness name that may be written to the gate
// log: one word. A name from anything else is left out rather than given a
// place in a file an operator reads line by line.
var hookNameRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// hookLogName is the harness as a gate row names it: "" when what was given
// is not a name.
func hookLogName(harness string) string {
	if !hookNameRE.MatchString(harness) {
		return ""
	}
	return harness
}

// hookJSON is one answer as the harness reads it: the object and the newline
// that ends it. HTML is written as it is, because the text carried here is the
// brief, and its rules are quoted byte for byte.
func hookJSON(ans hookAnswer) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(ans); err != nil {
		return "" // what the gate builds encodes; what cannot is no answer at all
	}
	return b.String()
}

// hookBrief is the text a session is handed on its first call: exactly what
// `hauntty --profile agent guide` prints on stdout, so that the rules read
// from the gate and the rules read for oneself are one text and not two.
func hookBrief() string {
	p, why, _ := resolveProfile(profileAgent, func(string) string { return "" }, false)
	return withLocalGuide(briefText(profileLineOf(p, why)), io.Discard)
}

// runHook answers one hook event of the harness read from in, on out. It never
// fails: what it cannot do it leaves undone, says nothing about on out, and
// records in the gate log.
func runHook(harness string, in io.Reader, out io.Writer, now time.Time) {
	var answer string
	row := gateRow{Harness: hookLogName(harness)}
	record := func(action, rule, detail string) {
		row.Action, row.Rule, row.Detail = action, rule, detail
		_ = logGate(row, now)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			// The gate's own failure, and the one thing that must not happen is
			// the agent's shell being stopped for it: nothing is answered, and
			// the log says the gate is what failed.
			answer = ""
			record("error", "", "internal")
			return
		}
		if answer != "" {
			_, _ = io.WriteString(out, answer)
		}
	}()

	if harness != hookHarnessClaude {
		record("error", "", "harness")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(in, hookStdinMax+1))
	if err != nil || len(raw) > hookStdinMax || strings.TrimSpace(string(raw)) == "" {
		record("error", "", "stdin")
		return
	}
	var ev hookEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		record("error", "", "stdin")
		return
	}
	// From here the row can say which session it answers and on which event.
	row.Caller, row.Event = ev.SessionID, ev.Event

	if ev.Event == hookSessionStart {
		// The harness compacted the session's context or cleared it: whatever
		// of the brief was in it is gone, so the record goes too and the next
		// call brings the brief again. Every other start has nothing to forget.
		if ev.Source != "compact" && ev.Source != "clear" || ev.SessionID == "" {
			return
		}
		removed, err := forgetBrief(ev.SessionID)
		if err != nil {
			record("error", "", "state")
			return
		}
		if removed {
			record("forgot", "", "")
		}
		return
	}
	// Only a shell command is judged. Another tool, and every other event, is
	// nothing the brief has to answer for.
	if ev.Event != hookPreToolUse || ev.Tool != hookBashTool {
		return
	}
	cmd := strings.TrimSpace(ev.Input.Command)
	if cmd == "" {
		record("error", "", "command")
		return
	}
	v, err := judgeCommand(cmd, askedRecently(ev.SessionID, now))
	if err != nil {
		record("error", "", "split")
		return
	}
	if v.Calls == 0 {
		return // a line that does not call hauntty is not the brief's business
	}

	// The brief, to the session that has not had it yet. With no session id
	// there is no way to know whether it has, so nothing is sent: rules
	// repeated before every command teach nothing and are read as noise.
	brief := ""
	if ev.SessionID == "" {
		record("error", "", "session")
	} else {
		first, err := claimBrief(ev.SessionID)
		switch {
		case err != nil:
			record("error", "", "state") // the judgement below stands without the brief
		case first && !v.GuideOnly:
			brief = hookBrief()
			noteGuideRead() // the rules came to the session: no need to offer them
		}
	}

	if v.Refusal != nil {
		reason := v.Refusal.Reason
		if brief != "" {
			reason += "\n\n" + brief
		}
		answer = hookJSON(hookAnswer{Output: hookOutput{
			HookEventName:            ev.Event,
			PermissionDecision:       hookDeny,
			PermissionDecisionReason: reason,
		}})
		record("refused", v.Refusal.Rule, "")
		if brief != "" {
			record("brief", "", "")
		}
		return
	}
	// Allowed: what the gate could not decide from the text, and after it the
	// rules the session has not been given. With nothing of either there is no
	// answer to make.
	notes := make([]string, 0, len(v.Notes))
	for _, n := range v.Notes {
		notes = append(notes, n.Text)
		record("noted", n.Rule, "")
	}
	context := strings.Join(notes, "\n")
	if context != "" && brief != "" {
		context += "\n\n"
	}
	context += brief
	if context != "" {
		answer = hookJSON(hookAnswer{Output: hookOutput{HookEventName: ev.Event, AdditionalContext: context}})
	}
	if brief != "" {
		record("brief", "", "")
	}
}

// hookCmd is `hauntty hook <harness>`: the verb a harness calls, and the verb
// an operator uses to ask how to register it.
var hookCmd = newHookCmd()

func newHookCmd() *cobra.Command {
	var printSettings bool
	cmd := &cobra.Command{
		Use:   "hook <harness>",
		Short: "Answer one agent-harness hook event read on stdin: the gate that keeps the brief",
		Long: `Answer one hook event of an agent harness.

The harness writes the event to stdin as one JSON object and reads the answer
on stdout, so this is the one command whose output is not meant for a person.
It answers at most one JSON object and the newline that ends it, and nothing
else. It reads at most 1 MiB of stdin.

Three answers, and the commonest is no answer at all:

  deny                 the command about to run breaks a rule of the brief.
                       The reason quotes that rule, names the pipeline that
                       broke it and gives the command to run instead.
  additionalContext    what the agent is handed to read: the brief, the first
                       time its session calls hauntty, and a note about the
                       line when the text alone cannot settle whether it is
                       the right one.
  (no answer)          everything else, which is most commands.

The gate fails open. It exits 0 whatever happens and writes nothing on
stderr, because a hook that misbehaves could stop the agent's shell and an
answer is always allowed to be absent: what it cannot judge it leaves
undone. Only a line that calls hauntty is judged, and only a Bash command.

Which session has already been handed the brief is remembered in one record
per session under ~/.hauntty/gate/. A SessionStart whose source says the
harness compacted or cleared the session drops that record, so the next call
brings the brief again. Every answer is logged in ~/.hauntty/gate.jsonl:
when, for which session, on which event, what the gate did and by which rule.
A line of that log never holds the command it read, its arguments or its
targets; truncating it is the operator's, and clean prunes the records. A
delivery of the brief also writes the guide's read stamp
(~/.hauntty/guide-read), as printing the guide does, so no command offers the
guide for an hour after it.

--print-settings prints the stanza that registers this hook with the harness,
for the operator to put into the harness's own configuration: hauntty never
writes a harness's configuration itself.`,
		Args:               cobra.ArbitraryArgs,
		FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true},
		RunE: func(cmd *cobra.Command, args []string) error {
			// Nothing here is returned as an error: an error would be turned
			// into a non-zero exit, and a non-zero exit of a hook is the
			// harness's problem, not the agent's.
			if printSettings {
				if len(args) == 1 && args[0] == hookHarnessClaude {
					fmt.Print(hookClaudeSettings)
				}
				return nil
			}
			harness := ""
			if len(args) == 1 {
				harness = args[0]
			}
			runHook(harness, os.Stdin, os.Stdout, time.Now())
			return nil
		},
	}
	cmd.Flags().BoolVar(&printSettings, "print-settings", false, "Print the settings stanza that registers this hook with the harness, and read nothing")
	return cmd
}

func init() {
	rootCmd.AddCommand(hookCmd)
}
