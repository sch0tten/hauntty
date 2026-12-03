package daemon

// Version is the version string of the binary this daemon is running, set by
// the CLI at startup. It is reported in list responses so a client can see
// whether a RUNNING daemon is older than itself — deploying a new binary to
// the host does not change the code an already-running daemon executes.
var Version = "dev"

// SetVersion records the running binary's version for reporting.
func SetVersion(v string) { Version = v }
