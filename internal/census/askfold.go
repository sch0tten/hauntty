package census

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// The machine lists of an answer in the agent profile's text (ask v2):
// prefix folding as everywhere (CompressMachines), plus ranges and
// first-word groups. ExpandMachines reads them back.

// AnswerNames writes a machine list as ask v2 does: by the directory part
// of each path, numbers that run three or more in a row as a range
// (hv1/vm-{0001-0041,0043}), and names that end in no number by their first
// word when two or more share it (hv1/web-{blue,green}). A path a folded form
// could misread is written whole, quoted when it must be. ExpandMachines
// reads it back, exactly.
func AnswerNames(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	type numKey struct {
		pre   string
		width int
	}
	type dirGroup struct {
		dir   string
		nums  map[numKey][]int64
		other []string
		whole []string
	}
	var order []*dirGroup
	byDir := map[string]*dirGroup{}
	var out []string
	for _, p := range paths {
		i := strings.LastIndexByte(p, '/')
		dir, leaf := p[:i+1], p[i+1:]
		if leaf == "" || strings.ContainsAny(p, "{},\"\\ \t='") || FlatQuote(p) != p {
			if g := byDir[dir]; g != nil {
				g.whole = append(g.whole, p)
			} else {
				out = append(out, machineToken(p))
			}
			continue
		}
		g := byDir[dir]
		if g == nil {
			g = &dirGroup{dir: dir, nums: map[numKey][]int64{}}
			byDir[dir] = g
			order = append(order, g)
		}
		j := len(leaf)
		for j > 0 && isDigit(leaf[j-1]) {
			j--
		}
		switch digits := leaf[j:]; {
		case digits == "":
			g.other = append(g.other, leaf)
		case len(digits) > 18:
			g.whole = append(g.whole, p) // beyond an int64: not folded
		default:
			n, _ := strconv.ParseInt(digits, 10, 64)
			k := numKey{leaf[:j], len(digits)}
			g.nums[k] = append(g.nums[k], n)
		}
	}
	for _, g := range order {
		keys := make([]numKey, 0, len(g.nums))
		for k := range g.nums {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].pre != keys[j].pre {
				return keys[i].pre < keys[j].pre
			}
			return keys[i].width < keys[j].width
		})
		for _, k := range keys {
			parts := numberRuns(g.nums[k], k.width)
			if len(parts) == 1 && !strings.Contains(parts[0], "-") {
				out = append(out, g.dir+k.pre+parts[0])
			} else {
				out = append(out, g.dir+k.pre+"{"+strings.Join(parts, ",")+"}")
			}
		}
		out = append(out, wordGroups(g.dir, g.other)...)
		for _, p := range g.whole {
			out = append(out, machineToken(p))
		}
	}
	return strings.Join(out, " ")
}

// numberRuns writes numbers of one width, sorted, with runs of three or more
// consecutive ones as first-last.
func numberRuns(nums []int64, width int) []string {
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	f := func(n int64) string { return fmt.Sprintf("%0*d", width, n) }
	var out []string
	for i := 0; i < len(nums); {
		j := i
		for j+1 < len(nums) && nums[j+1] == nums[j]+1 {
			j++
		}
		if j-i >= 2 {
			out = append(out, f(nums[i])+"-"+f(nums[j]))
		} else {
			for _, n := range nums[i : j+1] {
				out = append(out, f(n))
			}
		}
		for j+1 < len(nums) && nums[j+1] == nums[j] {
			j++ // a duplicate is written once
		}
		i = j + 1
	}
	return out
}

// wordGroups writes names that end in no number: those that share their
// first word (up to and including the first "-") with another as
// <dir><word>{<rest>,…}, the others as <dir>{a,b} (or <dir>a alone).
func wordGroups(dir string, names []string) []string {
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	word := func(n string) string {
		i := strings.IndexByte(n, '-')
		if i < 0 || i == len(n)-1 {
			return ""
		}
		return n[:i+1]
	}
	count := map[string]int{}
	for _, n := range names {
		count[word(n)]++
	}
	groups := map[string][]string{}
	var prefixes []string
	for _, n := range names {
		p := word(n)
		if p != "" && count[p] < 2 {
			p = ""
		}
		if groups[p] == nil {
			prefixes = append(prefixes, p)
		}
		groups[p] = append(groups[p], n[len(p):])
	}
	sort.Strings(prefixes)
	var out []string
	for _, p := range prefixes {
		ms := groups[p]
		if len(ms) == 1 {
			out = append(out, dir+p+ms[0])
			continue
		}
		out = append(out, dir+p+"{"+strings.Join(ms, ",")+"}")
	}
	return out
}
