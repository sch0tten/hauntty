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

// The documents a user or an agent reads to learn a verb or a flag. `--help`
// is generated from the same flags and is complete by construction; these
// are the prose around it, and each verb and flag must be in one of them.
// The README is not among them: the published one is written apart.
var userDocs = []string{
	"internal/cli/guide_brief.md",
	"internal/cli/guide_contract.md",
	"docs/agent-guide.md",
	"docs/census.md",
	"docs/census-contract.md",
	"docs/json-output.md",
}

// The daemon is started by `connect` over ssh, never by an operator; its
// flags are documented where the daemon is.
var daemonDocs = []string{"docs/architecture.md", "docs/protocol.md"}

func readDocs(t *testing.T, paths []string) string {
	t.Helper()
	var b strings.Builder
	for _, p := range paths {
		raw, err := os.ReadFile(filepath.Join("..", "..", p))
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

// visibleCommands is every command an operator can type, as its path after
// "hauntty" ("guest exec"), with the command.
func visibleCommands(root *cobra.Command) map[string]*cobra.Command {
	out := map[string]*cobra.Command{}
	var walk func(c *cobra.Command, path string)
	walk = func(c *cobra.Command, path string) {
		for _, s := range c.Commands() {
			if s.Hidden || s.Name() == "help" || s.Name() == "completion" {
				continue
			}
			p := strings.TrimSpace(path + " " + s.Name())
			out[p] = s
			walk(s, p)
		}
	}
	walk(root, "")
	return out
}

// Every verb and every flag the binary accepts is documented: a verb as
// `hauntty <verb>`, a flag as `--name` (or its one-letter form, `-s`, which
// is how the documents write the common ones). A flag added without a
// sentence fails here, naming the verb and the documents to put it in.
func TestEveryVerbAndFlagIsDocumented(t *testing.T) {
	t.Parallel()
	user, daemonText := readDocs(t, userDocs), readDocs(t, daemonDocs)
	// Flags every verb has, documented once (the caller profile, the
	// contract's §11) rather than per verb.
	global := map[string]bool{"help": true}
	rootCmd.PersistentFlags().VisitAll(func(f *pflag.Flag) { global[f.Name] = true })
	for _, name := range []string{"--profile", "--no-hints"} {
		if !strings.Contains(user, name) {
			t.Errorf("the global flag %s is in no document", name)
		}
	}
	mentions := func(text, form string) bool {
		return regexp.MustCompile(`(^|[^\w-])` + regexp.QuoteMeta(form) + `($|[^\w-])`).MatchString(text)
	}
	cmds := visibleCommands(rootCmd)
	paths := make([]string, 0, len(cmds))
	for p := range cmds {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if len(paths) < 30 {
		t.Fatalf("only %d verbs found; the walk is broken", len(paths))
	}
	for _, path := range paths {
		c := cmds[path]
		text, where := user, strings.Join(userDocs, ", ")
		if path == "daemon" {
			text, where = daemonText, strings.Join(daemonDocs, ", ")
		}
		if !strings.Contains(text, "hauntty "+path) {
			t.Errorf("`hauntty %s` is in none of %s", path, where)
		}
		c.NonInheritedFlags().VisitAll(func(f *pflag.Flag) {
			if f.Hidden || global[f.Name] {
				return
			}
			if mentions(text, "--"+f.Name) || (f.Shorthand != "" && mentions(text, "-"+f.Shorthand)) {
				return
			}
			t.Errorf("`hauntty %s --%s` is in none of %s", path, f.Name, where)
		})
	}
}

// docs/README.md is the index: it links every document that ships, so a
// document added without a row is found here, not by a reader who never
// learns it exists. Files named by a date or a version are working notes,
// not documentation, and are not indexed.
func TestDocsIndexLinksEveryDocument(t *testing.T) {
	root := filepath.Join("..", "..")
	index := readDocs(t, []string{"docs/README.md"})
	adrIndex := readDocs(t, []string{"docs/adr/README.md"})
	notes := regexp.MustCompile(`\d{4}-\d{2}-\d{2}|^v\d`)
	var want []string
	for _, pat := range []string{"docs/*.md", "docs/adr/*.md", "docs/schema/*.json", "e2e/*.md"} {
		files, err := filepath.Glob(filepath.Join(root, pat))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			rel, _ := filepath.Rel(root, f)
			rel = filepath.ToSlash(rel)
			if rel == "docs/README.md" || notes.MatchString(filepath.Base(rel)) {
				continue
			}
			want = append(want, rel)
		}
	}
	want = append(want, "README.md", "SECURITY.md", "ROADMAP.md", "CHANGELOG.md", "CONTRIBUTING.md", "AGENTS.md", "CODE_OF_CONDUCT.md")
	if len(want) < 25 {
		t.Fatalf("only %d documents found; the glob is broken", len(want))
	}
	for _, rel := range want {
		// docs/README.md links relative to docs/.
		link := strings.TrimPrefix(rel, "docs/")
		if !strings.HasPrefix(rel, "docs/") {
			link = "../" + rel
		}
		if !strings.Contains(index, "("+link+")") && !strings.Contains(index, "("+link+"#") {
			t.Errorf("docs/README.md does not link %s (as %s)", rel, link)
		}
		if strings.HasPrefix(rel, "docs/adr/") && rel != "docs/adr/README.md" && !strings.Contains(adrIndex, "("+strings.TrimPrefix(rel, "docs/adr/")+")") {
			t.Errorf("docs/adr/README.md does not link %s", rel)
		}
	}
}
