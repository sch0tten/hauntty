package protocol

// GuestFanout is how one guest fan-out ran on a hypervisor (ADR-0006): the
// in-flight limit, how far the pressure guard took it down, and for how long.
type GuestFanout struct {
	Parallel    int     `json:"guest_parallel"`           // in-flight limit used (auto = CPU count clamped to 4–64)
	ParallelMin int     `json:"guest_parallel_min"`       // lowest the pressure guard took it to (= guest_parallel when never throttled)
	ThrottledS  float64 `json:"throttled"`                // seconds spent below the limit
	Guard       string  `json:"pressure_guard,omitempty"` // "off: …" when the hypervisor's PSI could not be read; empty = on
}

// GuestInfo is one libvirt domain as the HOST daemon sees it, plus the
// reachability of its qemu-guest-agent. This is the answer to "which of this
// host's guests can I reach without SSH".
type GuestInfo struct {
	Name    string      `json:"name"`
	UUID    string      `json:"uuid,omitempty"` // fleet-unique; names collide, UUIDs don't
	State   string      `json:"state"`          // "running", "shutoff", "paused", ...
	VCPU    int         `json:"vcpu,omitempty"`
	MemMiB  uint64      `json:"mem_mib,omitempty"` // maximum memory
	CurMiB  uint64      `json:"cur_mib,omitempty"` // current memory (the balloon's actual)
	IPs     []string    `json:"ips,omitempty"`
	Agent   *GuestAgent `json:"agent,omitempty"`
	Hauntty *GuestBin   `json:"hauntty,omitempty"` // hauntty found inside the guest (probed on request)
}

// GuestAgent reports whether a domain's qemu-guest-agent answers, and which
// RPCs it will actually honour. Per-RPC capability is READ from
// guest-info.supported_commands, never assumed: Debian/Ubuntu ship guest-exec
// enabled while RHEL-family images block guest-exec and guest-file-* by
// default via /etc/sysconfig/qemu-ga.
type GuestAgent struct {
	Present  bool   `json:"present"`
	Detail   string `json:"detail,omitempty"` // why not, in plain language
	Version  string `json:"version,omitempty"`
	Exec     bool   `json:"exec"`    // guest-exec + guest-exec-status enabled
	FileIO   bool   `json:"file_io"` // guest-file-open/write/close/read enabled
	Hostname string `json:"hostname,omitempty"`
	Arch     string `json:"arch,omitempty"` // uname -m inside the guest
	// Reply says how a command's output comes back from this guest:
	// "gzip" (compressed in the guest, unpacked by the daemon) or "plain".
	// Empty when no command has run there yet (a census asks no shell
	// before its first tier).
	Reply string `json:"reply,omitempty"`
}

// How a guest command's output came back (GuestAgent.Reply, GuestResult.Reply,
// Capabilities.GuestReply).
const (
	ReplyGzip  = "gzip"  // piped through gzip in the guest, unpacked by the daemon
	ReplyPlain = "plain" // as the command wrote it
)

// The error_code a daemon sends with a failed guest op, beside error.
const (
	ErrGuestDeadline         = "guest_deadline"          // the command did not finish within its deadline: the daemon stopped waiting and sent nothing to stop it, so it may still run in the guest
	ErrGuestUnpackBound      = "guest_unpack_bound"      // the compressed output unpacks past MaxGuestExecUnpacked
	ErrGuestReplyTooLarge    = "guest_reply_too_large"   // libvirt refused to carry the reply (its message limit)
	ErrGuestChannelBroken    = "guest_channel_broken"    // libvirt holds the domain's agent channel broken until it reconnects
	ErrGuestAgentUnavailable = "guest_agent_unavailable" // no agent answering, no channel, or exec disabled in the image
	ErrGuestNoBound          = "guest_no_bound"          // the guest lacks the tools that bound a command's output: not run
	ErrGuestReplyLost        = "guest_reply_lost"        // the command ran; its output did not arrive as the wrapper sent it
	ErrGuestSSHDisabled      = "agent_ssh_disabled"      // guest-ssh-keys: the guest's agent does not have guest-ssh-*-authorized-keys enabled
)

// GuestBin describes a hauntty binary found inside a guest.
type GuestBin struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256,omitempty"`
	Version string `json:"version,omitempty"`
	// VersionNote says why a trusted binary has no Version: asking it
	// failed, did not finish in time or printed nothing. An absent Version
	// without a note is an untrusted binary, which is never asked.
	VersionNote string `json:"version_note,omitempty"`
	Current     bool   `json:"current"` // digest matches the binary this daemon runs
	// Trust says why it may run as root in the guest: "root" (root-owned,
	// not group/world-writable, not a symlink), "digest" (a build the asker
	// vouches for; run from a root-private copy) — or "untrusted" (reported,
	// never executed). docs/security-model.md, guest binaries.
	Trust string `json:"trust,omitempty"`
}

// GuestResult is the outcome of one guest-agent operation. Transport is always
// "guest-agent" — stated explicitly so a caller can never mistake this for a
// session exec: there is no cwd/env persistence, no seq history, no background
// pid tracking, and the output is bounded inside the guest by MaxGuestReply
// and by MaxGuestExecUnpacked once unpacked.
type GuestResult struct {
	VM        string    `json:"vm"`
	Transport string    `json:"transport"` // "guest-agent"
	RC        int       `json:"rc"`
	Stdout    []string  `json:"stdout,omitempty"`
	Stderr    []string  `json:"stderr,omitempty"`
	Truncated bool      `json:"truncated,omitempty"` // the output is not whole: cut in the guest at MaxGuestReply (Cut says how much), or by the agent
	Reply     string    `json:"reply,omitempty"`     // exec: "gzip" or "plain", how the output came back (ReplyGzip)
	ElapsedS  float64   `json:"elapsed_s,omitempty"`
	File      *FileInfo `json:"file,omitempty"`     // guest-push / guest-pull / guest-deploy
	Deployed  bool      `json:"deployed,omitempty"` // deploy: bytes actually moved (false = already current)
	Skipped   bool      `json:"skipped,omitempty"`  // deploy --all: this guest could not accept a binary, and that is not a failure of the run
	Note      string    `json:"note,omitempty"`
	Cut       *GuestCut `json:"cut,omitempty"`      // exec: the output was cut in the guest at MaxGuestReply
	SSHKeys   []string  `json:"ssh_keys,omitempty"` // guest-ssh-keys: the user's authorized keys after the call
}

// GuestCut says how much of a guest command's output came back when the
// output was cut inside the guest, before the agent captured it, at
// MaxGuestReply (each stream at its share, daemon.GuestReplyCaps). The exit code beside it is
// still the command's own.
type GuestCut struct {
	Bound          int   `json:"bound"`           // MaxGuestReply: what may reach the agent, both streams together
	StdoutBytes    int64 `json:"stdout_bytes"`    // what the command wrote to stdout; -1 when it was not learnt
	StdoutReturned int64 `json:"stdout_returned"` // what of it is in this result
	StderrBytes    int64 `json:"stderr_bytes"`    // what the command wrote to stderr; -1 when it was not learnt
	StderrReturned int64 `json:"stderr_returned"` // what of it is in this result
}
