package sshx

import (
	"errors"
	"fmt"
	"os"
)

// RemoteBinary is where connect deploys hauntty on a host and where every
// remote invocation (daemon start, lease holder, discovery, upgrade) finds it.
const RemoteBinary = "/tmp/hauntty"

// BootstrapResult contains the result of a successful bootstrap.
type BootstrapResult struct {
	SID      string
	SockPath string // local socket path (forwarded)
	Host     string
	Started  bool // a new daemon was started (false = an existing one was reused)
	Deployed bool // the binary was copied to the host on this call
	// DeploySkipped: NoDeploy found a running daemon and left the remote
	// binary as it was, whatever its version.
	DeploySkipped bool
}

// BootstrapOptions tunes BootstrapWith.
type BootstrapOptions struct {
	Binary string // local binary to deploy (default: self)
	Name   string // primary session name for a freshly started daemon
	// Daemon are the flags of a freshly started daemon. A daemon that is
	// found running is reused as it is: its flags are the ones it was
	// started with, and a restart is never implicit.
	Daemon DaemonFlags
	// NoDeploy: when a daemon already runs on the host, never scp/replace the
	// remote binary — even on a version mismatch. The wire protocol is
	// backward compatible, and the running daemon keeps its old code until a
	// restart anyway, so the copy buys nothing on that call but an scp. With
	// no daemon running the binary is deployed as usual (one must exist).
	NoDeploy bool
	// AcceptSID, when set, is asked about the session ID the host reported
	// before anything is forwarded under it. The ID is the host's own text
	// and names a local socket that the forward removes and replaces: a
	// host that reports the ID of another host's socket would take that
	// socket, and every command addressed to the ID, for itself. The caller
	// knows which IDs it has recorded for which target; an error here ends
	// the bootstrap with no local socket touched.
	AcceptSID func(sid string) error
	// Quiet: a daemon that is found running (and reused) is not announced.
	// What is started or deployed still is.
	Quiet bool
}

// forwardAccepted forwards sid only after the caller has accepted it.
func (steps bootstrapSteps) forwardAccepted(host, sid string, opts BootstrapOptions) (*BootstrapResult, error) {
	if opts.AcceptSID != nil {
		if err := opts.AcceptSID(sid); err != nil {
			return nil, err
		}
	}
	return steps.forward(host, sid)
}

// bootstrapSteps are the remote operations a bootstrap sequences. They are
// values so that the order, and what a failed step prevents, can be tested
// without a host: a test builds its own set and never touches this one.
type bootstrapSteps struct {
	platform    func(host string) (string, string, error)
	needsDeploy func(host, remotePath, localBinary string) (bool, error)
	deploy      func(host, localBinary, remotePath string) error
	findSession func(host, remotePath string) (string, error)
	start       func(host, remotePath, name string, flags DaemonFlags) (string, error)
	forward     func(host, sid string) (*BootstrapResult, error)
}

// overSSH is the set of steps that reaches a real host.
func overSSH() bootstrapSteps {
	return bootstrapSteps{
		platform:    detectRemotePlatform,
		needsDeploy: checkNeedsDeploy,
		deploy:      deploy,
		findSession: findExistingSession,
		start:       startRemoteDaemonWith,
		forward:     Forward,
	}
}

// BootstrapWith connects to a remote host: it deploys hauntty if needed,
// starts the daemon or finds the running one, and forwards its socket,
// through the user's own ssh and scp. opts.Name becomes the primary
// session's name on a freshly started daemon; on a reused daemon the caller
// resolves it (the session of that name is reused or spawned).
func BootstrapWith(host string, opts BootstrapOptions) (*BootstrapResult, error) {
	return overSSH().bootstrap(host, opts)
}

func (steps bootstrapSteps) bootstrap(host string, opts BootstrapOptions) (*BootstrapResult, error) {
	remotePath := RemoteBinary

	// --no-deploy: a running daemon is reused as it is. Asked first, so the
	// common case (the host already serves sessions) costs one ssh round trip
	// and no platform probe, version probe, or scp.
	if opts.NoDeploy {
		sid, err := steps.findSession(host, remotePath)
		if err != nil && !errors.Is(err, errNoSessions) {
			return nil, err
		}
		if sid != "" {
			if !opts.Quiet {
				fmt.Fprintf(os.Stderr, "found existing daemon, primary session: %s (--no-deploy: remote binary left as is)\n", sid)
			}
			res, err := steps.forwardAccepted(host, sid, opts)
			if res != nil {
				res.DeploySkipped = true
			}
			return res, err
		}
		// No daemon: one has to be started, and that needs a binary.
	}

	localBinary := opts.Binary
	if localBinary == "" {
		var err error
		localBinary, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("find local binary: %w", err)
		}
	}

	remoteOS, remoteArch, err := steps.platform(host)
	if err != nil {
		return nil, fmt.Errorf("detect remote platform: %w", err)
	}

	// A host of another platform gets the binary built for it.
	remoteBin := localBinary
	if needsCrossBuild(remoteOS, remoteArch) {
		remoteBin, err = findCrossBinary(localBinary, remoteOS, remoteArch)
		if err != nil {
			return nil, fmt.Errorf("deploy to %s: %w", host, err)
		}
	}

	// Check remote version
	needsDeploy, err := steps.needsDeploy(host, remotePath, localBinary)
	if err != nil {
		// Binary likely doesn't exist — deploy it
		needsDeploy = true
	}

	if needsDeploy {
		fmt.Fprintf(os.Stderr, "deploying hauntty to %s...\n", host)
		if err := steps.deploy(host, remoteBin, remotePath); err != nil {
			return nil, fmt.Errorf("deploy: %w", err)
		}
	}

	// Check for existing daemon
	sid, err := steps.findSession(host, remotePath)
	if err != nil && !errors.Is(err, errNoSessions) {
		return nil, err
	}
	if sid != "" {
		if !opts.Quiet {
			fmt.Fprintf(os.Stderr, "found existing daemon, primary session: %s\n", sid)
		}
		// --name on a reused daemon is resolved by the caller (internal/cli/connect.go):
		// the session of that name is reused or spawned, never ignored.
		res, err := steps.forwardAccepted(host, sid, opts)
		if res != nil {
			res.Deployed = needsDeploy
		}
		return res, err
	}

	// Start daemon remotely
	fmt.Fprintf(os.Stderr, "starting hauntty daemon on %s...\n", host)
	sid, err = steps.start(host, remotePath, opts.Name, opts.Daemon)
	if err != nil {
		return nil, fmt.Errorf("start daemon: %w", err)
	}

	fmt.Fprintf(os.Stderr, "session: %s\n", sid)

	res, err := steps.forwardAccepted(host, sid, opts)
	if res != nil {
		res.Started, res.Deployed = true, needsDeploy
	}
	return res, err
}
