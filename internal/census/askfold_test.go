package census

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// benchExpand reads a machine list back from answer text with no knowledge
// of the census (the reader the rules of ask v2 were compared with): a token
// pre{a,b,c-d} is pre followed by each member, a member <n>-<m> of one width
// a range (and of no leading zeros, an unpadded one), anything else a name.
func benchExpand(s string) (names []string, cut bool) {
	brace := regexp.MustCompile(`^([^{}]*)\{([^{}]*)\}$`)
	rng := regexp.MustCompile(`^(\d+)-(\d+)$`)
	for _, tok := range strings.Fields(s) {
		if regexp.MustCompile(`^(\+\d+|more|…|\.\.\.)$`).MatchString(tok) {
			cut = true
			continue
		}
		m := brace.FindStringSubmatch(tok)
		if m == nil {
			names = append(names, strings.Trim(tok, `"`))
			continue
		}
		for _, mem := range strings.Split(m[2], ",") {
			r := rng.FindStringSubmatch(mem)
			switch {
			case r != nil && len(r[1]) == len(r[2]):
				a, _ := strconv.Atoi(r[1])
				b, _ := strconv.Atoi(r[2])
				for i := a; i <= b; i++ {
					names = append(names, fmt.Sprintf("%s%0*d", m[1], len(r[1]), i))
				}
			case r != nil && !strings.HasPrefix(r[1], "0") && !strings.HasPrefix(r[2], "0"):
				a, _ := strconv.Atoi(r[1])
				b, _ := strconv.Atoi(r[2])
				for i := a; i <= b; i++ {
					names = append(names, m[1]+strconv.Itoa(i))
				}
			default:
				names = append(names, m[1]+mem)
			}
		}
	}
	return names, cut
}

// AnswerNames folds a list that ExpandMachines reads back exactly, and the
// bench's reader too whenever no name needed quoting.
func TestAnswerNames(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want string
	}{
		{[]string{"hv1/vm-001", "hv1/vm-002", "hv1/vm-003", "hv1/vm-005", "hv2/vm-099"}, "hv1/vm-{001-003,005} hv2/vm-099"},
		{[]string{"hv1/vm-8", "hv1/vm-9", "hv1/vm-10", "hv1/vm-11", "hv1/vm-12"}, "hv1/vm-{8,9} hv1/vm-{10-12}"},
		{[]string{"hv1/amber-otter", "hv1/amber-heron", "hv1/dusk", "hv1/ember", "hv1/cedar-lake"}, "hv1/{cedar-lake,dusk,ember} hv1/amber-{heron,otter}"},
		{[]string{"hv1/web", "hv1/db-1"}, "hv1/db-1 hv1/web"},
		{[]string{"hv1", "hv2", "hv3"}, "hv{1-3}"},
		{[]string{"hv1/a b", "hv1/c"}, `"hv1/a b" hv1/c`},
		{[]string{"hv1/x{1}", "hv1/y,2"}, `"hv1/x{1}" "hv1/y,2"`},
	} {
		got := AnswerNames(c.in)
		if got != c.want {
			t.Errorf("AnswerNames(%q) = %q, want %q", c.in, got, c.want)
		}
		back, err := ExpandMachines(got)
		if err != nil {
			t.Fatal(err)
		}
		want := append([]string{}, c.in...)
		sort.Strings(want)
		sort.Strings(back)
		if strings.Join(back, "\n") != strings.Join(want, "\n") {
			t.Errorf("ExpandMachines(%q) = %q", got, back)
		}
	}
}

func FuzzAnswerNames(f *testing.F) {
	for _, s := range []string{"hv1/vm-001\nhv1/vm-002\nhv1/vm-003\nhv2/vm-010", "a-b\na-c\nd\ne-1\ne-2", "x/0001\nx/0002\nx/0004", "h/a b\nh/{c}\n#x\nh/y,1",
		"hv1/w-" + strings.Repeat("1", 20) + "\nhv1/w-" + strings.Repeat("1", 19) + "2", "1\n2\n3\n10", "h/x-\nh/x-y\nh/x-z", "h/a-1-2\nh/a-1-3\nh/a-1-4"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		seen := map[string]bool{}
		var in []string
		for _, n := range strings.Split(s, "\n") {
			if n != "" && !seen[n] {
				seen[n] = true
				in = append(in, n)
			}
		}
		sort.Strings(in)
		text := AnswerNames(in)
		back, err := ExpandMachines(text)
		if err != nil {
			t.Fatalf("ExpandMachines(%q): %v", text, err)
		}
		sort.Strings(back)
		if strings.Join(back, "\x00") != strings.Join(in, "\x00") {
			t.Fatalf("%q folds to %q, which reads back as %q", in, text, back)
		}
		if strings.ContainsAny(text, "\n") {
			t.Fatalf("a folded list holds a line break: %q", text)
		}
		quoted := false
		for _, n := range in {
			quoted = quoted || FlatQuote(n) != n || strings.ContainsAny(n, "{},\"\\ \t='")
		}
		for _, tok := range strings.Fields(text) {
			// The bench takes these tokens for the mark of a cut list.
			quoted = quoted || regexp.MustCompile(`^(\+\d+|more|…|\.\.\.)$`).MatchString(tok)
		}
		if !quoted {
			names, cut := benchExpand(text)
			sort.Strings(names)
			if cut || strings.Join(names, "\x00") != strings.Join(in, "\x00") {
				t.Fatalf("the bench reads %q as %q", text, names)
			}
		}
	})
}
