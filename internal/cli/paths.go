package cli

import (
	"os"
	"path/filepath"
)

// stateDir returns the client's own state directory, ~/.hauntty: the cache
// of ssh targets (targets.go) and the saved censuses (invsave.go). It is the
// only place in this package that names the directory, and a variable so
// that a test hands the code a directory of its own. A daemon's records live
// under the same name on the host it runs on; that is daemon.DefaultBaseDir.
var stateDir = func() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".hauntty"), nil
}
