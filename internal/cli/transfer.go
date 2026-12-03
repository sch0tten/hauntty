package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// transferOptions are the flags of `hauntty push` and `hauntty pull`.
type transferOptions struct {
	session string // -s: the session when the path has no <ref>: prefix
	json    bool
	quiet   bool
	mode    string // push --mode
	sudo    bool   // pull --sudo
}

// splitRemote parses "<ref>:<path>" into its parts. A bare path (no colon)
// means "use -s / $HAUNTTY_SID", so `push app.conf /etc/app.conf` works when
// the caller already has a session in the environment.
func splitRemote(arg string) (ref, path string) {
	i := strings.Index(arg, ":")
	if i < 0 {
		return "", arg
	}
	return arg[:i], arg[i+1:]
}

// transferDial reaches the session of ref, or of session when the path
// named none.
func transferDial(ref, session string) (net.Conn, string, error) {
	if ref == "" {
		ref = session
	}
	conn, target, err := resolveSession(ref)
	if err != nil {
		return nil, "", err
	}
	conn.SetDeadline(time.Now().Add(120 * time.Second))
	return conn, target, nil
}

// reportFile prints what a transfer wrote.
func reportFile(verb string, f *protocol.FileInfo, local string, asJSON bool) {
	if asJSON {
		printJSON(map[string]any{
			"op": verb, "path": f.Path, "size": f.Size,
			"mode": fmt.Sprintf("%04o", f.Mode), "sha256": f.SHA256, "local": local,
		})
		return
	}
	fmt.Printf("%s: %s\nsize: %d\nmode: %04o\nsha256: %s\n", verb, shown(f.Path), f.Size, f.Mode, shown(f.SHA256))
}

// staleDaemonHint turns the daemon's blunt "unknown op" into the actionable
// truth: that host is running an older hauntty than this client.
func staleDaemonHint(err string) string {
	if strings.Contains(err, "unknown op") {
		return err + " — this host's daemon predates the command; upgrade it: hauntty upgrade --yes"
	}
	return err
}

// newPushCmd is `hauntty push`, its flags bound to o.
func newPushCmd(o *transferOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "push <local-file> [<ref>:]<remote-path>",
		Short: "Copy a small file to a host over the existing channel",
		Long: `Send an operational file — a config, a script, a dump — to a host over the
SSH channel hauntty already holds. No second connection, no scp quoting.

The remote path may be prefixed with a session ref (name, SID, or host);
without one, -s / $HAUNTTY_SID is used. A relative remote path resolves
against the session's working directory. The write is atomic (temp file +
rename), and the result carries size, mode and sha256 so push-verify-install
is one idiom rather than a second round trip.

This is not a general file-transfer tool: transfers are capped at 16 MiB.
Use scp/rsync for archives, images and disks.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			localPath, remote := args[0], args[1]
			ref, remotePath := splitRemote(remote)
			if remotePath == "" {
				return fmt.Errorf("remote path required, e.g. %s infra:/etc/app.conf", localPath)
			}

			st, err := os.Stat(localPath)
			if err != nil {
				return err
			}
			if st.IsDir() {
				return fmt.Errorf("%s is a directory — push transfers single files", localPath)
			}
			if st.Size() > protocol.MaxTransferBytes {
				return fmt.Errorf("%s is %d bytes; push is for operational files up to %d — use scp/rsync",
					localPath, st.Size(), protocol.MaxTransferBytes)
			}
			data, err := os.ReadFile(localPath)
			if err != nil {
				return err
			}

			// If the remote path looks like a directory, keep the local basename —
			// the shell convention callers expect.
			if strings.HasSuffix(remotePath, "/") {
				remotePath += filepath.Base(localPath)
			}

			conn, target, err := transferDial(ref, o.session)
			if err != nil {
				return err
			}
			defer conn.Close()

			// Mode: an explicit --mode always wins; otherwise a new remote file
			// takes the local file's mode and an existing one keeps its own, so
			// that overwriting a remote script does not drop its +x.
			mode := uint32(st.Mode().Perm())
			preserve := true
			if o.mode != "" {
				m, perr := strconv.ParseUint(o.mode, 8, 32)
				if perr != nil || m > 0o7777 {
					return fmt.Errorf("--mode %q: give an octal mode like 0755", o.mode)
				}
				mode, preserve = uint32(m), false
			}
			resp, err := protocol.SendRequest(conn, &protocol.Request{
				Op:           protocol.OpPush,
				SID:          target,
				Path:         remotePath,
				Data:         data,
				Mode:         mode,
				PreserveMode: preserve,
			})
			if err != nil {
				return err
			}
			if resp.Op == protocol.OpError {
				return fmt.Errorf("push: %s", staleDaemonHint(resp.Error))
			}
			if resp.File == nil {
				return fmt.Errorf("push: empty response")
			}
			// Verify what landed matches what we sent, before telling anyone it worked.
			local := sha256.Sum256(data)
			if hex.EncodeToString(local[:]) != resp.File.SHA256 {
				return fmt.Errorf("push: checksum mismatch — local %s, remote %s",
					hex.EncodeToString(local[:]), resp.File.SHA256)
			}
			if !o.quiet {
				reportFile("pushed", resp.File, localPath, o.json)
			}
			return nil
		},
	}
	o.bindFlags(cmd)
	cmd.Flags().StringVar(&o.mode, "mode", "", "Octal mode for the remote file (default: an existing file keeps its mode; a new one gets the local file's)")
	return cmd
}

var pushCmd = newPushCmd(&transferOptions{})

// newPullCmd is `hauntty pull`, its flags bound to o.
func newPullCmd(o *transferOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pull [<ref>:]<remote-path> [local-path]",
		Short: "Fetch a small file from a host over the existing channel",
		Long: `Fetch an operational file from a host over the SSH channel hauntty already
holds. The remote path may be prefixed with a session ref; a relative path
resolves against the session's working directory. Without a local path, the
file is written into the current directory under its remote basename.

Capped at 16 MiB — use scp/rsync for anything larger.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, remotePath := splitRemote(args[0])
			if remotePath == "" {
				return fmt.Errorf("remote path required, e.g. infra:/etc/app.conf")
			}

			conn, target, err := transferDial(ref, o.session)
			if err != nil {
				return err
			}
			defer conn.Close()

			resp, err := protocol.SendRequest(conn, &protocol.Request{
				Op:   protocol.OpPull,
				SID:  target,
				Path: remotePath,
				Sudo: o.sudo,
			})
			if err != nil {
				return err
			}
			if resp.Op == protocol.OpError {
				return fmt.Errorf("pull: %s", staleDaemonHint(resp.Error))
			}
			if resp.File == nil {
				return fmt.Errorf("pull: empty response")
			}
			sum := sha256.Sum256(resp.Data)
			if hex.EncodeToString(sum[:]) != resp.File.SHA256 {
				return fmt.Errorf("pull: checksum mismatch — the transfer was corrupted")
			}

			local := ""
			if len(args) == 2 {
				local = args[1]
			}
			localPath, err := pullDestination(remotePath, local)
			if err != nil {
				return err
			}
			if err := os.WriteFile(localPath, resp.Data, pullMode(resp.File.Mode)); err != nil {
				return err
			}
			if !o.quiet {
				reportFile("pulled", resp.File, localPath, o.json)
			}
			return nil
		},
	}
	o.bindFlags(cmd)
	cmd.Flags().BoolVar(&o.sudo, "sudo", false, "If this user cannot read the file, read it through passwordless `sudo -n cat` (the local copy is written 0600)")
	return cmd
}

var pullCmd = newPullCmd(&transferOptions{})

// bindFlags binds the flags push and pull share to o.
func (o *transferOptions) bindFlags(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref when the path has no <ref>: prefix (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().BoolVar(&o.json, "json", false, "Emit the result as JSON")
	cmd.Flags().BoolVarP(&o.quiet, "quiet", "q", false, "Print nothing on success (the sha256 is still verified)")
}

func init() {
	rootCmd.AddCommand(pushCmd, pullCmd)
}

// pullDestination decides where a pulled file is written. The name comes
// from what the operator asked for, never from the response: the remote
// daemon reports the path it resolved, and a client that used that report
// would let the remote choose which file in the current directory it
// overwrites.
func pullDestination(remotePath, local string) (string, error) {
	base := filepath.Base(remotePath)
	needBase := local == ""
	if !needBase {
		if st, err := os.Stat(local); err == nil && st.IsDir() {
			needBase = true
		}
	}
	if !needBase {
		return local, nil
	}
	if base == "." || base == ".." || base == string(filepath.Separator) {
		return "", fmt.Errorf("pull: %q has no file name to keep; give the local file name", remotePath)
	}
	return filepath.Join(local, base), nil
}

// pullMode is the mode of a pulled file's local copy: the permission bits the
// remote reported and nothing else. The value arrives as a bare number, and
// passed through unmasked it could carry setuid, setgid or sticky.
func pullMode(reported uint32) os.FileMode {
	mode := os.FileMode(reported) & os.ModePerm
	if mode == 0 {
		mode = 0o644
	}
	return mode
}
