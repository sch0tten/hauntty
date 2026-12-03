package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// The brief's first rule is NEVER CUT OR FILTER hauntty OUTPUT. A shipped
// text that pipes hauntty's output through a filter teaches the opposite by
// example, and an example is copied more readily than a rule is read.
// These are the commands that cut, filter or re-parse what they are given.
var outputFilters = map[string]bool{
	"grep": true, "egrep": true, "fgrep": true, "rg": true, "head": true, "tail": true, "cut": true,
	"jq": true, "yq": true, "awk": true, "gawk": true, "sed": true, "sort": true, "uniq": true,
	"wc": true, "tr": true, "column": true, "python": true, "python3": true, "perl": true,
	"ruby": true, "node": true, "less": true, "more": true, "tee": true, "xargs": true,
}

// pipeAllowed is where a pipe of hauntty's output is the documented
// contract, each with its reason. It is empty: every shipped example uses
// the form the tool offers instead (a flag, --json and the field it
// documents, a narrower question). A case added here needs its reason.
var pipeAllowed = map[string]string{}

// haunttyFilterPipe finds, in one line, a hauntty command whose output goes
// through an unquoted `|` into a filter, and returns the filter ("" if none).
// "hauntty" must stand as a command word (not /tmp/hauntty, a path or a
// binary name such as hauntty-linux-amd64); the scan of one command stops
// at what ends it: `;`, `&`, `)`, a comment, the end of an inline code span.
func haunttyFilterPipe(line string) (cmd, filter string) {
	for i := 0; i < len(line); i++ {
		if !strings.HasPrefix(line[i:], "hauntty ") {
			continue
		}
		if i > 0 && !strings.ContainsRune(" \t($`\"'", rune(line[i-1])) {
			continue
		}
		var quote byte
		for j := i + len("hauntty "); j < len(line); j++ {
			c := line[j]
			switch {
			case quote != 0:
				if c == quote {
					quote = 0
				} else if c == '\\' && quote == '"' {
					j++
				}
			case c == '\'' || c == '"':
				quote = c
			case c == '\\':
				j++
			case c == ';' || c == '&' || c == ')' || c == '`' || c == '#' && line[j-1] == ' ':
				j = len(line)
			case c == '|':
				if j+1 < len(line) && line[j+1] == '|' {
					j = len(line)
					break
				}
				words := strings.Fields(line[j+1:])
				if len(words) > 0 && outputFilters[strings.TrimLeft(words[0], "(")] {
					return strings.TrimSpace(line[i:j]), words[0]
				}
				j = len(line)
			}
		}
	}
	return "", ""
}

// shippedTexts is every text that ships and teaches hauntty: the Markdown
// documents (the root documents named below, docs/, e2e/; not the
// changelog, which is history, and not working notes named by a date), the
// guides compiled into the binary, and every verb's help (its text, its
// example, each flag's usage).
func shippedTexts(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join("..", "..")
	out := map[string]string{}
	notes := regexp.MustCompile(`\d{4}-\d{2}-\d{2}|^v\d|^handoff-|^HANDOFF-`)
	for _, pat := range []string{"README.md", "AGENTS.md", "CONTRIBUTING.md", "SECURITY.md", "ROADMAP.md", "CODE_OF_CONDUCT.md",
		"docs/*.md", "docs/adr/*.md", "e2e/*.md", "internal/cli/guide_*.md"} {
		files, err := filepath.Glob(filepath.Join(root, pat))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			rel, _ := filepath.Rel(root, f)
			rel = filepath.ToSlash(rel)
			if notes.MatchString(filepath.Base(rel)) {
				continue
			}
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			out[rel] = string(raw)
		}
	}
	if len(out) < 25 {
		t.Fatalf("only %d documents found; the glob is broken", len(out))
	}
	var walk func(c *cobra.Command, path string)
	walk = func(c *cobra.Command, path string) {
		var b strings.Builder
		b.WriteString(c.Short + "\n" + c.Long + "\n" + c.Example + "\n")
		c.LocalFlags().VisitAll(func(f *pflag.Flag) { b.WriteString(f.Usage + "\n") })
		out["hauntty "+path+" --help"] = b.String()
		for _, s := range c.Commands() {
			walk(s, strings.TrimSpace(path+" "+s.Name()))
		}
	}
	walk(rootCmd, "")
	return out
}

// No shipped text pipes hauntty's output into a filter (rule 1 of the brief).
func TestNoShippedTextFiltersHaunttyOutput(t *testing.T) {
	texts := shippedTexts(t)
	names := make([]string, 0, len(texts))
	for n := range texts {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		for k, line := range strings.Split(texts[name], "\n") {
			cmd, filter := haunttyFilterPipe(line)
			if filter == "" {
				continue
			}
			if _, ok := pipeAllowed[cmd]; ok {
				continue
			}
			t.Errorf("%s:%d pipes hauntty's output into %s (rule 1: never cut or filter hauntty output; give the flag, the --json field or the narrower question instead):\n  %s", name, k+1, filter, strings.TrimSpace(line))
		}
	}
	// The help also never tells the reader to grep what hauntty printed.
	for _, name := range names {
		if strings.HasSuffix(name, "--help") && regexp.MustCompile(`\bgrep it\b`).MatchString(texts[name]) {
			t.Errorf("%s tells the reader to grep hauntty's output", name)
		}
	}
}

// The scanner finds what it is for, and not a pipe inside the remote
// command, a path that ends in hauntty, or a Markdown table's bar.
func TestHaunttyFilterPipeReadsShell(t *testing.T) {
	for line, want := range map[string]string{
		`eval "$(hauntty connect user@host | grep -o 'HAUNTTY_[A-Z]*=[^ ]*')"`: "grep",
		"hauntty capabilities -s build --json | jq '{gpu: .gpu_telemetry}'":    "jq",
		"`hauntty list | head -3`":                                       "head",
		"hauntty inventory --flat|python3 -":                             "python3",
		`hauntty exec -s x "dmesg | grep -i xid | tail -20"`:             "",
		`hauntty exec -s x --raw '/tmp/hauntty corpus --failed | wc -l'`: "",
		"ln -sf \"hauntty-$(uname -s | tr A-Z a-z)\" hauntty":            "",
		"| `hauntty ask` | agent | `# hauntty ask v2 …` |":               "",
		"hauntty exec -s x 'a' || echo failed | tee log":                 "",
		"hauntty peek -s x -n 20   # last lines; never | head":           "",
		`/tmp/hauntty list | grep x`:                                     "",
		`hauntty exec -s x "printf '%s\n' \"a | b\"" | sort`:             "sort",
	} {
		if _, got := haunttyFilterPipe(line); got != want {
			t.Errorf("%q: found %q, want %q", line, got, want)
		}
	}
}
