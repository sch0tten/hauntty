// Command hauntty gives an agent persistent, observable shell sessions on
// remote hosts over SSH. The same binary is the client on the operator's
// machine and the daemon it deploys to each host.
//
// Everything is in internal/: there is no Go API. The contract is the wire
// protocol (docs/protocol.md) and the --json output (docs/json-output.md,
// with JSON Schemas in docs/schema/).
package main

import (
	_ "embed"
	"fmt"
	"os"

	"github.com/sch0tten/hauntty/internal/cli"
)

// The agent guide ships inside the binary so the contract travels with the
// code to every host hauntty deploys itself onto, and can never be a
// different version from the behavior it describes.
//
//go:embed docs/agent-guide.md
var agentGuide string

// Set by -ldflags at build time; the Makefile is the one place that does it
// (make build, make build-all). buildStamp carries the other three in one
// string, so that a binary can be recognised as this build by its bytes.
var (
	version    = "dev"
	commit     = "unknown"
	buildDate  = "unknown"
	buildStamp = ""
)

func main() {
	cli.Version = version
	cli.Commit = commit
	cli.BuildDate = buildDate
	cli.BuildStamp = buildStamp
	cli.FullGuide = agentGuide
	if err := cli.Execute(); err != nil {
		code, silent := cli.ExitCode(err)
		if !silent {
			// One line with the remedy for an agent; the error's own text otherwise.
			fmt.Fprintln(os.Stderr, cli.ErrorText(err))
		}
		os.Exit(code)
	}
}
