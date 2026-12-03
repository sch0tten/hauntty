package census

import (
	"strconv"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// At a budget smaller than the answers' lines without their lists, the
// rarest lines of the call (the fewest machines) keep their machines, what
// an audit looks for, and the text says, before the answers, that the
// budget is too small for the rest; at a budget that fits, nothing is said.
func TestASmallBudgetNeverDropsTheRarestNames(t *testing.T) {
	res, err := RunAsks(ParseAsksEach([]string{"ctr name=app by image", "port tcp/22", "ctr by state"}), budgetDoc(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := range res.Asks {
		res.Asks[i].Handle = "a" + strconv.Itoa(i+1)
	}
	for _, budget := range []int{1, 600, 1500, 4000} {
		text := v2Text(res, budget)
		// Every answer line, and the fewest machines any of them has.
		var lines []string
		least := 0
		for _, l := range strings.Split(text, "\n") {
			if strings.HasPrefix(l, "[a") { // a line of a split answer
				l = strings.SplitN(l, "] ", 2)[1]
			}
			n, err := strconv.Atoi(strings.SplitN(l, " ", 2)[0])
			if err != nil || n == 0 {
				continue
			}
			lines = append(lines, l)
			if least == 0 || n < least {
				least = n
			}
		}
		for _, l := range lines {
			if n, _ := strconv.Atoi(strings.SplitN(l, " ", 2)[0]); n == least && !strings.Contains(l, "   on: ") {
				t.Errorf("budget %d: a rarest line lost its machines: %q\n%s", budget, l, text)
			}
		}
		small := "# note: the output budget is too small for these answers even with only their rarest lines named"
		if over := budget < 4000; over != strings.Contains(text, small) {
			t.Errorf("budget %d: the too-small note is %v, want %v\n%s", budget, !over, over, text)
		}
		if strings.Contains(text, small) {
			// Said before the first answer, so that a cut at the end of the
			// output cannot take it.
			if strings.Index(text, small) > strings.Index(text, "# [a1]") {
				t.Errorf("budget %d: the note comes after the answers\n%s", budget, text)
			}
		}
	}
	censustest.MustContain(t, v2Text(res, 4000), askNamesLeftOut)
}
