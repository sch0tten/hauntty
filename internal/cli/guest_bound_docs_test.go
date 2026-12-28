package cli

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The guest reply bound is stated from its constant everywhere: no document
// gives the old limit (about 1 MiB) or a share of it as a plain fraction
// ("stdout 3/4"), which a stdout of exactly three quarters of the bound
// disproves; each document that states the shares gives them exactly, as
// the wrapper cuts them, compressed and plain.
func TestTheGuestReplyBoundIsStatedFromItsConstant(t *testing.T) {
	t.Parallel()
	// README.md is whichever the tree has: this test runs on the published
	// tree too, where the README is the published one.
	docs := []string{
		"README.md", "AGENTS.md",
		"internal/cli/guide_contract.md", "docs/agent-guide.md", "docs/json-output.md",
		"docs/protocol.md", "docs/census.md", "docs/security-model.md",
	}
	out, errb, plainOut, plainErr := daemon.GuestReplyCaps()
	if out+errb >= protocol.MaxGuestReply || errb != protocol.MaxGuestReply/4 || plainOut >= out || plainErr >= errb {
		t.Fatalf("the caps %d/%d (plain %d/%d) do not fit the bound %d", out, errb, plainOut, plainErr, protocol.MaxGuestReply)
	}
	comma := func(n int) string {
		s := strconv.Itoa(n)
		for i := len(s) - 3; i > 0; i -= 3 {
			s = s[:i] + "," + s[i:]
		}
		return s
	}
	old := regexp.MustCompile(`(?i)(about|~)\s*1\s*MiB|stdout 3/4|stderr 1/4|3/4 of it`)
	for _, p := range docs {
		text := readDocs(t, []string{p})
		flat := strings.Join(strings.Fields(text), " ")
		if m := old.FindString(flat); m != "" {
			t.Errorf("%s states the guest reply bound as %q, not from its constant", p, m)
		}
		if strings.Contains(flat, "a quarter") && strings.Contains(flat, "3 MiB − 64 KiB") {
			for _, n := range []int{out, errb, plainOut, plainErr} {
				if !strings.Contains(flat, comma(n)) {
					t.Errorf("%s states the shares but not %s", p, comma(n))
				}
			}
		}
	}
	// The help states the exact caps, from the constants.
	for _, n := range []int{protocol.MaxGuestReply, out, errb, plainOut, plainErr} {
		if !strings.Contains(guestReplyBoundText, fmt.Sprint(n)) {
			t.Errorf("guest exec --help does not state %d:\n%s", n, guestReplyBoundText)
		}
	}
	if strings.Contains(guestReplyBoundText, "3/4") {
		t.Errorf("guest exec --help gives a share as a fraction:\n%s", guestReplyBoundText)
	}
}
