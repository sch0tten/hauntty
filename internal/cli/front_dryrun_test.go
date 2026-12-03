package cli

import (
	"strings"
	"testing"
)

// The next step a dry run on several machines prints is a call that runs:
// the command was declared neither --read-only nor --change, so the step
// declares it read-only and names --change.
func TestDryRunNextStepRuns(t *testing.T) {
	withAgentOut(t)
	fleetOne(t)
	nextHint = ""
	mustCLI(t, "run", "@x-hv1/web-*", "--dry-run", "true")
	if !strings.HasPrefix(nextHint, "hauntty run '@x-hv1/web-*' --read-only 'true'") || !strings.Contains(nextHint, "--change") {
		t.Errorf("after a dry run with no declaration: %q", nextHint)
	}
	nextHint = ""
	mustCLI(t, "run", "@x-hv1/web-1", "--dry-run", "true")
	if nextHint != "hauntty run '@x-hv1/web-1' 'true'   (the same call, run)" {
		t.Errorf("one machine needs no declaration: %q", nextHint)
	}
}
