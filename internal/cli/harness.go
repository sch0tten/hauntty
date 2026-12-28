package cli

// The variables an agent harness sets and hauntty reads, in ONE table.
// callerID (front.go) and resolveProfile (profile.go) read it. A second
// harness is a row here and a row in the contract's table
// (guide_contract.md);
// TestHarnessVariablesAreTheContractsTable holds the two equal, and
// TestNoOtherFileNamesAHarnessVariable keeps every other file naming them
// through this table instead of by string.

// harnessVar is one environment variable that an agent harness sets and hauntty reads.
type harnessVar struct {
	Name string // the variable
	Use  string // harnessProfile or harnessCaller
}

const (
	harnessProfile = "profile" // set to anything: the caller is an agent (profile.go)
	harnessCaller  = "caller"  // its value identifies the caller (callerID)
)

// harnessVars is every harness variable read, in the order each use reads them. hauntty's own variables
// (HAUNTTY_PROFILE, HAUNTTY_CALLER) come first and are not here. A second harness is a row here and a row in
// the contract's table (guide_contract.md), which TestHarnessVariablesAreTheContractsTable holds equal.
var harnessVars = []harnessVar{
	{"AI_AGENT", harnessProfile},
	{"CLAUDECODE", harnessProfile},
	{"CLAUDE_CODE_SESSION_ID", harnessCaller},
}

// harnessNames is the names of the variables read for use, in order.
func harnessNames(use string) []string {
	var names []string
	for _, v := range harnessVars {
		if v.Use == use {
			names = append(names, v.Name)
		}
	}
	return names
}

// harnessSaysAgent is the first variable of the table that says an agent is
// calling: how the environment is read is the caller's business, because
// resolveProfile tests these with no TrimSpace.
func harnessSaysAgent(getenv func(string) string) (name string, ok bool) {
	for _, n := range harnessNames(harnessProfile) {
		if getenv(n) != "" {
			return n, true
		}
	}
	return "", false
}
