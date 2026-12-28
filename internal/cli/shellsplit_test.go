package cli

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The splitter of a shell command line, for the harness gate: the gate is handed
// one line of shell text and must find the hauntty calls in it, so a line that
// splits wrong is a call that goes unguarded. Every line below is one an agent
// could write; the rendering says which commands the splitter found, which
// pipeline and stage it put each of them in, and what they are redirected into.

// renderShell renders one command per row: "<pipe>.<stage> ", then the words of
// a simple command joined by "|", or "<keyword>" for a compound command; then,
// for each redirection, a space, the descriptor number when one was written, the
// operator and the target; then " loop" and " subst" for the flags that are set.
func renderShell(cmds []shellCmd) []string {
	var out []string
	for _, c := range cmds {
		b := &strings.Builder{}
		fmt.Fprintf(b, "%d.%d ", c.Pipe, c.Stage)
		if c.Keyword != "" {
			b.WriteString("<" + c.Keyword + ">")
		} else {
			words := make([]string, 0, len(c.Words))
			for _, w := range c.Words {
				words = append(words, w.Text)
			}
			b.WriteString(strings.Join(words, "|"))
		}
		for _, r := range c.Redirs {
			b.WriteString(" ")
			if r.Fd >= 0 {
				fmt.Fprintf(b, "%d", r.Fd)
			}
			b.WriteString(r.Op + r.Target)
		}
		if c.Loop {
			b.WriteString(" loop")
		}
		if c.Subst {
			b.WriteString(" subst")
		}
		out = append(out, b.String())
	}
	return out
}

// shellSplitCase is one line of shell text, the commands the splitter must find
// in it and, where the row gives them, the text of a pipeline and the Raw a word
// has to keep.
type shellSplitCase struct {
	src   string
	want  []string
	pipes map[int]string
	// rawWord, rawCmd and rawIndex check one word's Raw, the text as written with
	// its quotes. An empty rawWord means the row checks none.
	rawWord     string
	rawCmd      int
	rawIndex    int
	noPipelines bool
}

func TestTheSplitterReadsCommandsAsAShellDoes(t *testing.T) {
	for _, tc := range []shellSplitCase{
		{
			src:   "hauntty ask 'hv1/*' 'port tcp/22' | head -5",
			want:  []string{"0.0 hauntty|ask|hv1/*|port tcp/22", "0.1 head|-5"},
			pipes: map[int]string{0: "hauntty ask 'hv1/*' 'port tcp/22' | head -5"},
		},
		{
			src:   "cd /tmp && hauntty list | wc -l",
			want:  []string{"0.0 cd|/tmp", "1.0 hauntty|list", "1.1 wc|-l"},
			pipes: map[int]string{1: "hauntty list | wc -l"},
		},
		{
			src:   "hauntty run hv1 --read-only 'ss -ltnp' > out.txt",
			want:  []string{"0.0 hauntty|run|hv1|--read-only|ss -ltnp >out.txt"},
			pipes: map[int]string{0: "hauntty run hv1 --read-only 'ss -ltnp' > out.txt"},

			rawWord: "'ss -ltnp'", rawCmd: 0, rawIndex: 4,
		},
		{
			src:  "hauntty run hv1 x 2>&1",
			want: []string{"0.0 hauntty|run|hv1|x 2>&1"},
		},
		{
			src:  "hauntty list &>/dev/null",
			want: []string{"0.0 hauntty|list &>/dev/null"},
		},
		{
			src:  "hauntty list 1>>log 2>err.txt",
			want: []string{"0.0 hauntty|list 1>>log 2>err.txt"},
		},
		{
			src:  "hauntty list >| f",
			want: []string{"0.0 hauntty|list >|f"},
		},
		{
			src:  "hauntty list<<<x",
			want: []string{"0.0 hauntty|list <<<x"},
		},
		{
			src:  "echo hauntty | head",
			want: []string{"0.0 echo|hauntty", "0.1 head"},
		},
		{
			src:   "cat <<'EOF' | head\nhauntty ask x | head\nEOF\n",
			want:  []string{"0.0 cat <<EOF", "0.1 head"},
			pipes: map[int]string{0: "cat <<'EOF' | head"},
		},
		{
			src:  "cat <<-EOF\n\thauntty list | head\n\tEOF\nhauntty version",
			want: []string{"0.0 cat <<-EOF", "1.0 hauntty|version"},
		},
		{
			src:  "cat <<EOF\nhauntty $(hauntty list)\nEOF",
			want: []string{"0.0 cat <<EOF"},
		},
		{
			src:   "for h in hv1 hv2; do hauntty run $h --read-only uptime; done",
			want:  []string{"0.0 <for>", "1.0 hauntty|run|$h|--read-only|uptime loop"},
			pipes: map[int]string{0: "for h in hv1 hv2; do hauntty run $h --read-only uptime; done"},
		},
		{
			src:  "while read h; do hauntty list; done < hosts",
			want: []string{"0.0 <while> <hosts", "1.0 read|h", "2.0 hauntty|list loop"},
		},
		{
			src:  "for a in 1; do for b in 2; do hauntty list; done; done",
			want: []string{"0.0 <for>", "1.0 <for> loop", "2.0 hauntty|list loop"},
		},
		{
			src:  "hauntty list | while read l; do echo $l; done",
			want: []string{"0.0 hauntty|list", "0.1 <while>", "1.0 read|l", "2.0 echo|$l loop"},
		},
		{
			src: "x=$(hauntty ask a 'port tcp/22' | head -1); echo \"$x\"",
			want: []string{
				"0.0 x=$(hauntty ask a 'port tcp/22' | head -1)",
				"1.0 hauntty|ask|a|port tcp/22 subst",
				"1.1 head|-1 subst",
				"2.0 echo|$x",
			},
		},
		{
			src:  "echo `hauntty list | head`",
			want: []string{"0.0 echo|`hauntty list | head`", "1.0 hauntty|list subst", "1.1 head subst"},
		},
		{
			src:  `echo "n=$(hauntty list)"`,
			want: []string{"0.0 echo|n=$(hauntty list)", "1.0 hauntty|list subst"},
		},
		{
			src:  "diff <(hauntty list) <(hauntty list)",
			want: []string{"0.0 diff|<(hauntty list)|<(hauntty list)", "1.0 hauntty|list subst", "2.0 hauntty|list subst"},
		},
		{
			src:  "rtk err hauntty list",
			want: []string{"0.0 rtk|err|hauntty|list"},
		},
		{
			src:  "HAUNTTY_PROFILE=agent hauntty list | tail",
			want: []string{"0.0 HAUNTTY_PROFILE=agent|hauntty|list", "0.1 tail"},
		},
		{
			src:  "hauntty run 'hv1/web-*' --read-only 'journalctl -n 50 | grep -i error'",
			want: []string{"0.0 hauntty|run|hv1/web-*|--read-only|journalctl -n 50 | grep -i error"},
		},
		{
			src:  "hauntty run hv1 \"a \\\"b\\\" c\" $'d\\'e'",
			want: []string{"0.0 hauntty|run|hv1|a \"b\" c|d'e"},
		},
		{
			src:  "hauntty list # | head",
			want: []string{"0.0 hauntty|list"},
		},
		{
			src:  "echo a#b",
			want: []string{"0.0 echo|a#b"},
		},
		{
			src:   "a | b |& c || d ; e & f",
			want:  []string{"0.0 a", "0.1 b", "0.2 c", "1.0 d", "2.0 e", "3.0 f"},
			pipes: map[int]string{0: "a | b |& c"},
		},
		{
			src:  "hauntty list \\\n | head",
			want: []string{"0.0 hauntty|list", "0.1 head"},
		},
		{
			src:  "hauntty list\nhauntty version | head",
			want: []string{"0.0 hauntty|list", "1.0 hauntty|version", "1.1 head"},
		},
		{
			src:   "{ hauntty list; } > f",
			want:  []string{"0.0 <{> >f", "1.0 hauntty|list"},
			pipes: map[int]string{0: "{ hauntty list; } > f"},
		},
		{
			src:   "(hauntty list) | head",
			want:  []string{"0.0 <(>", "1.0 hauntty|list", "0.1 head"},
			pipes: map[int]string{0: "(hauntty list) | head"},
		},
		{
			src:  "if hauntty list | grep -q x; then echo y; fi",
			want: []string{"0.0 <if>", "1.0 hauntty|list", "1.1 grep|-q|x", "2.0 echo|y"},
		},
		{
			src:  "time hauntty list | head",
			want: []string{"0.0 hauntty|list", "0.1 head"},
		},
		{
			src:  "! hauntty list",
			want: []string{"0.0 hauntty|list"},
		},
		{
			src:  "xargs -n1 hauntty run",
			want: []string{"0.0 xargs|-n1|hauntty|run"},
		},
		{
			src:  "echo $((1+2)) | head",
			want: []string{"0.0 echo|$((1+2))", "0.1 head"},
		},
		{
			src:  "hauntty fill 'hv1/*' r.tpl -o r.md",
			want: []string{"0.0 hauntty|fill|hv1/*|r.tpl|-o|r.md"},
		},
		{
			src:         "",
			want:        nil,
			noPipelines: true,
		},
		// A comment ends its line, not the here-documents that line promised:
		// their bodies still follow it, and are still not commands.
		{
			src:  "cat <<EOF # the body follows\nhauntty list | head\nEOF",
			want: []string{"0.0 cat <<EOF"},
		},
		{
			src:  "hauntty list # one\nhauntty version | head",
			want: []string{"0.0 hauntty|list", "1.0 hauntty|version", "1.1 head"},
		},
		{
			src:  "for h in hv1; do hauntty list # each\ndone",
			want: []string{"0.0 <for>", "1.0 hauntty|list loop"},
		},
	} {
		t.Run(tc.src, func(t *testing.T) {
			cmds, pipes, err := splitShell(tc.src)
			if err != nil {
				t.Fatalf("refused a line a shell runs: %v", err)
			}
			if got := renderShell(cmds); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("commands:\n got %q\nwant %q", got, tc.want)
			}
			for i, want := range tc.pipes {
				if i >= len(pipes) {
					t.Fatalf("pipeline %d is not there, %d are", i, len(pipes))
				}
				if got := tc.src[pipes[i].Start:pipes[i].End]; got != want {
					t.Errorf("pipeline %d is %q, want %q", i, got, want)
				}
			}
			if tc.noPipelines && len(pipes) != 0 {
				t.Errorf("%d pipelines for a line with no command", len(pipes))
			}
			if tc.rawWord != "" {
				if tc.rawCmd >= len(cmds) || tc.rawIndex >= len(cmds[tc.rawCmd].Words) {
					t.Fatalf("word %d of command %d is not there", tc.rawIndex, tc.rawCmd)
				}
				if got := cmds[tc.rawCmd].Words[tc.rawIndex].Raw; got != tc.rawWord {
					t.Errorf("the Raw of that word is %q, want %q", got, tc.rawWord)
				}
			}
		})
	}
}

// The lines the splitter must refuse: what it cannot read with certainty comes
// back as an error and no half of a split, because a harness gate that does
// nothing is better than one that guards the wrong command.
func TestTheSplitterRefusesWhatItCannotSplit(t *testing.T) {
	deep := strings.Repeat("$(", 65) + strings.Repeat(")", 65)
	for _, src := range []string{
		"hauntty list | head 'unterminated",
		`echo "abc`,
		"echo $'abc",
		"echo $(hauntty list",
		"echo `x",
		"diff <(hauntty list",
		"case $x in a) hauntty list;; esac",
		"f() { hauntty list; }",
		"function f { :; }",
		"for x in a; do hauntty list",
		"done",
		"fi",
		"then x",
		"}",
		")",
		"{ hauntty list",
		"(hauntty list",
		"if x; then y",
		"for ((i=0;i<3;i++)); do :; done",
		"select x in a; do :; done",
		"hauntty list >",
		"a ;; b",
		"echo ${x",
		"hauntty list >\nout.txt",
		deep,
	} {
		t.Run(src, func(t *testing.T) {
			cmds, pipes, err := splitShell(src)
			if err == nil {
				t.Fatalf("split into %q", renderShell(cmds))
			}
			if cmds != nil || pipes != nil {
				t.Fatalf("a refusal came with a half split: %q", renderShell(cmds))
			}
		})
	}
}

// FuzzSplitShell: whatever the line is, the splitter either refuses it whole or
// describes it with offsets and words that are in that line. A split that points
// outside the source is as useless to the gate as no split at all.
func FuzzSplitShell(f *testing.F) {
	seeds := []string{
		"hauntty ask 'hv1/*' 'port tcp/22' | head -5",
		"cd /tmp && hauntty list | wc -l",
		"hauntty run hv1 --read-only 'ss -ltnp' > out.txt",
		"hauntty run hv1 x 2>&1",
		"hauntty list &>/dev/null",
		"hauntty list 1>>log 2>err.txt",
		"hauntty list >| f",
		"hauntty list<<<x",
		"echo hauntty | head",
		"cat <<'EOF' | head\nhauntty ask x | head\nEOF\n",
		"cat <<-EOF\n\thauntty list | head\n\tEOF\nhauntty version",
		"cat <<EOF\nhauntty $(hauntty list)\nEOF",
		"for h in hv1 hv2; do hauntty run $h --read-only uptime; done",
		"while read h; do hauntty list; done < hosts",
		"for a in 1; do for b in 2; do hauntty list; done; done",
		"hauntty list | while read l; do echo $l; done",
		"x=$(hauntty ask a 'port tcp/22' | head -1); echo \"$x\"",
		"echo `hauntty list | head`",
		`echo "n=$(hauntty list)"`,
		"diff <(hauntty list) <(hauntty list)",
		"rtk err hauntty list",
		"HAUNTTY_PROFILE=agent hauntty list | tail",
		"hauntty run 'hv1/web-*' --read-only 'journalctl -n 50 | grep -i error'",
		"hauntty run hv1 \"a \\\"b\\\" c\" $'d\\'e'",
		"hauntty list # | head",
		"echo a#b",
		"a | b |& c || d ; e & f",
		"hauntty list \\\n | head",
		"hauntty list\nhauntty version | head",
		"{ hauntty list; } > f",
		"(hauntty list) | head",
		"if hauntty list | grep -q x; then echo y; fi",
		"time hauntty list | head",
		"! hauntty list",
		"xargs -n1 hauntty run",
		"echo $((1+2)) | head",
		"hauntty fill 'hv1/*' r.tpl -o r.md",
		"",
		"hauntty list | head 'unterminated",
		`echo "abc`,
		"echo $'abc",
		"echo $(hauntty list",
		"echo `x",
		"diff <(hauntty list",
		"case $x in a) hauntty list;; esac",
		"f() { hauntty list; }",
		"function f { :; }",
		"for x in a; do hauntty list",
		"done",
		"fi",
		"then x",
		"}",
		")",
		"{ hauntty list",
		"(hauntty list",
		"if x; then y",
		"for ((i=0;i<3;i++)); do :; done",
		"select x in a; do :; done",
		"hauntty list >",
		"a ;; b",
		"cat <<EOF # the body follows\nhauntty list | head\nEOF",
		"for h in hv1; do hauntty list # each\ndone",
		"echo ${x",
		strings.Repeat("$(", 65) + strings.Repeat(")", 65),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		cmds, pipes, err := splitShell(src)
		if err != nil {
			if cmds != nil || pipes != nil {
				t.Fatalf("%q refused and split: %v", src, err)
			}
			return
		}
		for i, p := range pipes {
			if p.Start < 0 || p.Start > p.End || p.End > len(src) {
				t.Fatalf("pipeline %d of %q is %d..%d of %d bytes", i, src, p.Start, p.End, len(src))
			}
		}
		for i, c := range cmds {
			if c.Pipe < 0 || c.Pipe >= len(pipes) {
				t.Fatalf("command %d of %q is in pipeline %d of %d", i, src, c.Pipe, len(pipes))
			}
			if c.Stage < 0 {
				t.Fatalf("command %d of %q has stage %d", i, src, c.Stage)
			}
			if c.Start < 0 || c.Start >= len(src) {
				t.Fatalf("command %d of %q starts at %d of %d bytes", i, src, c.Start, len(src))
			}
			if i > 0 && c.Start < cmds[i-1].Start {
				t.Fatalf("command %d of %q starts before the one before it", i, src)
			}
			for _, w := range c.Words {
				if w.Raw == "" || !strings.Contains(src, w.Raw) {
					t.Fatalf("word %q of %q is not a word of the line", w.Raw, src)
				}
			}
		}
	})
}
