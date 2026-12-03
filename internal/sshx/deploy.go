package sshx

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func checkNeedsDeploy(host, remotePath, localBinary string) (bool, error) {
	// 2>&1 so the probe works even against old binaries that printed their
	// version to stderr; a probe that yields nothing must read as "unknown",
	// never as "same".
	remoteVersion, err := sshRun(host, guardedSh(remotePath, "__ht version 2>&1"))
	if err != nil {
		return true, err
	}

	// CombinedOutput for the same reason on the local side.
	out, err := exec.Command(localBinary, "version").CombinedOutput()
	if err != nil {
		return true, nil
	}

	return needsDeployDecision(remoteVersion, string(out)), nil
}

// needsDeployDecision compares the two version probes. Any empty or unknown
// side and any mismatch means deploy. Two empty answers must deploy as well:
// read as "same version" they would leave an old binary in place after every
// upgrade whose probes both failed to print anything.
func needsDeployDecision(remote, local string) bool {
	remote = strings.TrimSpace(remote)
	local = strings.TrimSpace(local)
	if remote == "" || local == "" {
		return true
	}
	// Both "dev" with no commit info → can't tell, force deploy
	if remote == "hauntty dev" && local == "hauntty dev" {
		fmt.Fprintf(os.Stderr, "both versions are 'dev' (no version stamp), forcing deploy\n")
		return true
	}
	return remote != local
}

// deploy ships the binary beside its destination and renames it into place.
// scp straight onto the path fails with ETXTBSY while a daemon is executing
// that file, which is the normal state of a host that is being upgraded. A
// rename over a running executable is allowed: the process keeps its inode,
// so the daemon runs on until it is restarted.
func deploy(host, localBinary, remotePath string) error {
	if err := CheckTarget(host); err != nil {
		return err
	}
	// The staged copy goes into a directory only this account can enter,
	// made by mktemp: a fixed name in /tmp could be a symlink someone else
	// planted for scp to write through. It is on the same filesystem as the
	// destination, so the rename that installs it is atomic.
	out, err := sshRun(host, "/bin/sh -c 'umask 077 && mktemp -d "+StageDirPrefix+"XXXXXX'")
	if err != nil {
		return fmt.Errorf("create staging directory: %w", err)
	}
	stageDir := strings.TrimSpace(out)
	if !validStageDir(stageDir) {
		return fmt.Errorf("create staging directory: unexpected answer %q", stageDir)
	}
	staging := stageDir + "/hauntty"
	// cleanup removes what a failed copy or install left behind. It runs
	// when the deploy has already failed: the error that is returned is the
	// step's own, and whether the private directory could be removed does
	// not change it.
	cleanup := func() {
		_, _ = sshRun(host, "/bin/sh -c 'rm -f "+staging+"; rmdir "+stageDir+"'")
	}

	cmd := exec.Command("scp", "-q", "--", localBinary, fmt.Sprintf("%s:%s", host, staging))
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		cleanup()
		return fmt.Errorf("scp: %w", err)
	}
	if _, err := sshRun(host, "/bin/sh -c '"+guardedInstall(staging, remotePath)+" && rmdir "+stageDir+"'"); err != nil {
		cleanup()
		return fmt.Errorf("install %s: %w", remotePath, err)
	}
	return nil
}

// StageDirPrefix is the start of the name of the private directory a deploy
// copies the binary into before it is renamed into place. A deploy that
// fails between the two can leave one behind; uninstall removes this
// account's.
const StageDirPrefix = "/tmp/hauntty-stage."

// validStageDir accepts exactly what the mktemp template can produce. The
// value comes back from the remote and is then used in a command line.
func validStageDir(d string) bool {
	const prefix = StageDirPrefix
	if !strings.HasPrefix(d, prefix) || len(d) == len(prefix) || len(d) > len(prefix)+16 {
		return false
	}
	for _, c := range d[len(prefix):] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}
