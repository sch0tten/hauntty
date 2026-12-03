package sshx

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// detectRemotePlatform returns the remote host's GOOS and GOARCH from
// `uname -sm`. The OS matters as much as the arch: a Mac answers `arm64` to
// `uname -m`, and the linux/arm64 binary does not run there.
func detectRemotePlatform(host string) (string, string, error) {
	out, err := sshRun(host, "uname -sm")
	// Right after a reboot a socket-activated sshd can refuse the first
	// connection; ssh's own failure is exit 255. Two short retries, never
	// for an answer that names an auth problem.
	for i := 0; i < 2 && err != nil && exitStatus255(err) && retryableSSH(err); i++ {
		time.Sleep(3 * time.Second)
		out, err = sshRun(host, "uname -sm")
	}
	if err != nil {
		return "", "", err
	}
	goos, goarch := parseUnameSM(out)
	return goos, goarch, nil
}

// parseUnameSM maps `uname -sm` output ("Linux x86_64", "Darwin arm64") to
// Go's names; anything unrecognized passes through lowercased, so the
// missing-binary error names what the host actually is.
func parseUnameSM(out string) (string, string) {
	f := strings.Fields(out)
	if len(f) < 2 {
		return "linux", unameArch(strings.TrimSpace(out))
	}
	return strings.ToLower(f[0]), unameArch(f[1])
}

func unameArch(m string) string {
	switch m {
	case "x86_64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return m
	}
}

func needsCrossBuild(remoteOS, remoteArch string) bool {
	return remoteOS != runtime.GOOS || remoteArch != runtime.GOARCH
}

// FindCrossBinary is findCrossBinary for other packages (the staged census,
// ADR-0005, needs the same lookup and the same error).
func FindCrossBinary(localBinary, remoteOS, remoteArch string) (string, error) {
	return findCrossBinary(localBinary, remoteOS, remoteArch)
}

// missingCrossBinaryError says exactly which file is missing and how to make
// it. A client run from a build directory that only ran `make build` has no
// cross binaries, and "no binary found" alone does not tell its reader that
// one command produces them.
type missingCrossBinaryError struct {
	OS, Arch, Dir, Want string
}

func (e *missingCrossBinaryError) Error() string {
	return fmt.Sprintf("this client has no binary for %s/%s: expected %s beside it (in %s) — run 'make build-all' in the hauntty source tree, or put the release asset %s there",
		e.OS, e.Arch, filepath.Base(e.Want), e.Dir, filepath.Base(e.Want))
}

// findCrossBinary looks for a pre-built binary matching the remote platform
// (hauntty-<os>-<arch>, as `make build-all` names them). The client's own
// path is resolved through symlinks first, so a ~/.local/bin/hauntty that
// links into a build directory finds the cross binaries built there.
func findCrossBinary(localBinary, remoteOS, remoteArch string) (string, error) {
	if err := checkPlatform(remoteOS, remoteArch); err != nil { // both come from the host, and become a file name
		return "", err
	}
	dirs := []string{filepath.Dir(localBinary)}
	if real, err := filepath.EvalSymlinks(localBinary); err == nil && filepath.Dir(real) != dirs[0] {
		dirs = append(dirs, filepath.Dir(real))
	}
	for _, dir := range dirs {
		candidates := []string{filepath.Join(dir, fmt.Sprintf("hauntty-%s-%s", remoteOS, remoteArch))}
		if remoteOS == "linux" {
			candidates = append(candidates, filepath.Join(dir, fmt.Sprintf("hauntty_%s", remoteArch)))
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				return c, nil
			}
		}
	}
	return "", &missingCrossBinaryError{OS: remoteOS, Arch: remoteArch, Dir: dirs[0],
		Want: filepath.Join(dirs[0], fmt.Sprintf("hauntty-%s-%s", remoteOS, remoteArch))}
}
