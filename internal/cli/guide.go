package cli

import (
	_ "embed"
	"fmt"
	"os"
	"strings"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/spf13/cobra"
)

// The agent guide is compiled into the binary. That is the point: hauntty
// self-deploys, so the contract travels with the code to every host, and the
// instructions an agent reads can never be a different version from the
// behavior it is driving. A doc that lives only in a repo goes stale the
// moment a fleet runs a different build.
//
//go:embed guide_contract.md
var guideContract string

// guideBrief is what a bare `hauntty guide` prints: the contract cut to what an
// agent needs on its first turn. Whatever it prints is re-read on every later
// turn of that agent, so it is held to a byte budget (guide_test.go); the
// whole contract is printed only when asked for. The sizes of the three
// forms are stated once, in the command's help below.
//
//go:embed guide_brief.md
var guideBrief string

// FullGuide is the agent guide (docs/agent-guide.md), embedded by the root package (embed
// patterns cannot climb out of a package directory) and injected at startup.
var FullGuide string

// guideOptions are the flags of `hauntty guide`.
type guideOptions struct {
	full     bool
	contract bool
	keys     bool
}

// newGuideCmd is `hauntty guide`, its flags bound to o.
func newGuideCmd(o *guideOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "guide",
		Aliases: []string{"agent-guide", "contract"},
		Short:   "Print the brief agent contract for this build (--contract: every rule, the reference; --full: procedures and examples)",
		Long: `Print the operating rules for driving this exact hauntty build.

Everything here is embedded in the binary, so it always matches the behavior
of the version you are running. Three sizes, and a card:
  hauntty guide             the brief contract (~3.5 KiB) — paste this into an agent
  hauntty guide --contract  every rule, with the reasons: the reference (~130 KiB)
  hauntty guide --full      procedures and worked examples (~102 KiB; read a section, not context)
  hauntty guide --keys      every kind of a question and its keys (about 1 KiB; also hauntty ask --keys)

hauntty contract is hauntty guide --contract; hauntty agent-guide is hauntty guide.

A site's own rules (where to report problems, which hosts are off limits) go
in ~/.hauntty/guide.local.md on the machine the client runs on. When that file
exists, all three sizes print it after the guide, under a heading that names
the file. It is accepted only as a regular file (not a symlink) owned by you,
not writable by group or others, of at most 16 KiB; otherwise the reason is
printed on stderr and the guide is printed without it.

Printing any of the three writes the current time to ~/.hauntty/guide-read
(creating ~/.hauntty if needed): for an hour after, no other command ends
by offering the guide.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.keys {
				census.WriteAskCard(os.Stdout)
				return nil
			}
			noteGuideRead() // so that the next commands do not offer it again
			if o.full {
				if FullGuide == "" {
					return fmt.Errorf("full guide not embedded in this build")
				}
				fmt.Print(withLocalGuide(FullGuide, os.Stderr))
				return nil
			}
			// The alias says which text it prints: `contract` is the contract,
			// never the brief.
			fmt.Print(withLocalGuide(renderGuide(o.contract || cmd.CalledAs() == "contract"), os.Stderr))
			return nil
		},
	}
	cmd.Flags().BoolVar(&o.full, "full", false, "Print the agent guide: procedures and worked examples (every rule is in --contract)")
	cmd.Flags().BoolVar(&o.contract, "contract", false, "Print the full contract (every rule, with reasons) instead of the brief")
	cmd.Flags().BoolVar(&o.keys, "keys", false, "Print every kind of a question and its keys: the card hauntty ask --keys prints")
	return cmd
}

var guideCmd = newGuideCmd(&guideOptions{})

// contractLimit is the budget of the rendered contract
// (`hauntty guide --contract`) in bytes. The contract is read on demand, not
// carried in context, so this is a ceiling against silent growth: past it,
// something moves to the agent guide or is said once instead of twice.
const contractLimit = 132 * 1024

// contractContents is the table of contents of a contract body: the line
// "## Contents", an empty line, then one line "- <heading text>" per line of
// body that starts with "## ", and under it one line "  - <heading text>" per
// line that starts with "### ", in the order they occur, then an empty line.
// A line inside a fenced code block (between two lines starting with "```")
// is never a heading. Heading text is the line without its "## " or "### "
// prefix, trimmed of trailing spaces.
func contractContents(body string) string {
	var toc strings.Builder
	toc.WriteString("## Contents\n\n")
	inFence := false
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		// A "### " line is a subheading of the "## " line above it, and is
		// listed indented under it, in the order the body has them.
		switch text := line; {
		case strings.HasPrefix(text, "### "):
			toc.WriteString("  - " + strings.TrimRight(text[len("### "):], " ") + "\n")
		case strings.HasPrefix(text, "## "):
			toc.WriteString("- " + strings.TrimRight(text[len("## "):], " ") + "\n")
		}
	}
	toc.WriteString("\n")
	return toc.String()
}

// renderGuide is the text of this build's guide: the brief, or the full
// contract. `guide` prints it followed by the site's addendum, if there is
// one (guide_local.go).
func renderGuide(contract bool) string {
	if contract {
		// The grammar of answers, the diff and a fan-out's result is generated
		// from the registry (package census), not written twice: these are
		// §8–§15 of `hauntty inventory --contract`, for the build that runs.
		var gen strings.Builder
		gen.WriteString("\n---\n\nThe sections below are generated by this build from its registry: §8–§15 of\n`hauntty inventory --contract` (which also holds every line kind and field).\n\n")
		census.WriteAnswerContract(&gen, thisContract())
		body := guideContract + gen.String()
		// The contract opens with what is in it, so an agent that opens it
		// reads an index before 120 KiB. It is generated from the rendered
		// body, so the generated sections are listed with the written ones.
		contents := contractContents(body)
		lines := strings.Split(body, "\n")
		inFence := false
		for i, line := range lines {
			if strings.HasPrefix(line, "```") {
				inFence = !inFence
				continue
			}
			if !inFence && strings.HasPrefix(line, "## ") {
				// After the two intro paragraphs, before the first section.
				lines[i] = contents + line
				break
			}
		}
		body = strings.Join(lines, "\n")
		return fmt.Sprintf("# hauntty agent contract — %s\n\n%s\nFull guide: hauntty guide --full\n", VersionString(), body)
	}
	return briefText(profileLine())
}

// briefText is the brief as `guide` prints it, under a first line that
// names the profile as line says it (profileLine).
func briefText(line string) string {
	return fmt.Sprintf("# hauntty %s brief — %s\n\n%s", shortVersion(VersionString()), line, guideBrief)
}

func init() {
	rootCmd.AddCommand(guideCmd)
}

// thisContract is what the contract document states about this build that
// the census registry does not hold.
func thisContract() census.ContractParams {
	return census.ContractParams{
		ByOutputVersion:  byOutputVersion,
		ByOutputMin:      byOutputMin,
		ByOutputMaxLines: byOutputMaxLines,
		ByOutputMaxBytes: byOutputMaxBytes,
		ByLineVersion:    byLineVersion,
		ByOutputAutoMax:  byOutputAutoMax,
		OutputBudget:     outputBudgetDefault,
		HandleKeep:       handleKeep,
	}
}
