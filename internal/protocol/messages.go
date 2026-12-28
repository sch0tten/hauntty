package protocol

import "strings"

// Request/response messages for the hauntty wire protocol.
// Line-delimited JSON over unix socket.

// Operations
const (
	OpExec      = "exec"
	OpAck       = "ack"
	OpDone      = "done"
	OpRead      = "read"
	OpData      = "data"
	OpPeek      = "peek"
	OpScreen    = "screen"
	OpWatch     = "watch"
	OpPoll      = "poll"
	OpStatus    = "status"
	OpList      = "list"
	OpSessions  = "sessions"
	OpKill      = "kill"
	OpOK        = "ok"
	OpError     = "error"
	OpPrompt    = "prompt"       // command is waiting for user input
	OpInput     = "input"        // client sends text to PTY stdin
	OpSpawn     = "spawn"        // create a new session within this daemon
	OpWait      = "wait"         // block until a process exits or a command completes
	OpHealth    = "health"       // host health: load, PSI pressure, memory, GPUs
	OpCaps      = "capabilities" // what telemetry this daemon can provide
	OpInventory = "inventory"    // host footprint: VMs, containers, listening ports
	OpPush      = "push"         // send a small file to the host over this channel
	OpPull      = "pull"         // fetch a small file from the host over this channel

	// OpLease ties the daemon's sessions to the client transport (ADR-0004).
	// The connection that sends it is held open by the ssh forwarder itself
	// (`hauntty lease <sid>` runs as the forwarder's remote command); when the
	// link dies, sshd closes that process, the connection drops, and the daemon
	// reaps its sessions after an orphan grace. One request, one `ok` reply,
	// then silence until the connection closes.
	OpLease = "lease"

	// Guest-agent ops (ADR-0003). These reach a libvirt GUEST through the
	// qemu-guest-agent's virtio-serial channel — no sshd, no guest
	// credentials, no guest networking. They are a REACH, not a session:
	// request/response only, bounded output, no cwd/env persistence.
	OpGuestList   = "guest-list"   // domains + agent liveness + per-RPC gate
	OpGuestExec   = "guest-exec"   // one-shot command in a guest (runs as root)
	OpGuestDeploy = "guest-deploy" // ship this daemon's binary into a guest (the only write)
	OpGuestPush   = "guest-push"   // write a file into a guest
	OpGuestPull   = "guest-pull"   // read a file out of a guest
	// OpGuestSSHKeys is the agent's own guest-ssh-{get,add,remove}-
	// authorized-keys: a user's authorized keys, with no guest-exec and no
	// guest-file-*. Refused with error_code agent_ssh_disabled
	// when the guest's agent does not have them enabled.
	OpGuestSSHKeys = "guest-ssh-keys"
)

// MaxTransferBytes caps push/pull. This is an operational-file channel —
// configs, scripts, dumps — carried as base64 over line-delimited JSON, which
// costs ~33% and wants buffering. Anything larger belongs in scp/rsync, and
// the binary says so rather than letting users discover it as slowness.
const MaxTransferBytes = 16 << 20

// MaxTimeoutS is the largest timeout_s a daemon accepts on exec and wait, in
// seconds: seven days. A timeout is how long a daemon may hold a goroutine
// (and, for exec, a monitor) for one request, so it has an upper bound that
// does not depend on the peer; a request above it, or below zero, is refused
// with error_code "usage" instead of being cut to fit, because a wait that
// ends earlier than asked reads as "the thing did not happen".
const MaxTimeoutS = 7 * 24 * 60 * 60

// GuestFileChunk is the payload size of one guest-file-write/read RPC.
//
// It is a safety limit, not a tuning knob. Measured against qemu-ga 8.2.2
// (ADR-0003): a write of 128 KiB raw (170 KiB base64) is accepted; one of
// 256 KiB raw (341 KiB base64) leaves the guest agent unresponsive for good.
// Every later RPC to that domain times out, and recovery needs a restart of
// qemu-guest-agent inside the guest, which is the access this transport
// exists to not require. 64 KiB is half the known-good ceiling. Do not
// raise it.
const GuestFileChunk = 64 << 10

// MaxGuestReply is the most output one guest-exec may leave for the agent
// to capture: stdout and stderr together, the wrapper's own marks included,
// counted as the agent captures it (the compressed bytes where the guest has
// gzip). It is enforced INSIDE the guest, before the agent sees a byte:
// every command whose output is the answer runs in a wrapper that cuts each
// stream at its share and reports how much the command wrote
// (daemon/guest_reply.go). Commands of the daemon's own whose output is a
// few lines by construction are not wrapped.
//
// Two libvirt limits decide it, and the second is the reason it exists:
//
//   - libvirtd hands an agent's reply to its client as one RPC string of at
//     most 4 MiB (VIR_NET_MESSAGE_STRING_MAX). Past it the call fails
//     ("Unable to encode message payload") and nothing else happens.
//   - libvirtd reads the agent's reply into a buffer of 10 MiB
//     (QEMU_AGENT_MAX_RESPONSE_LEN). A reply that does not fit puts that
//     domain's agent connection into an error state: every later agent call
//     to the domain is refused until the channel reconnects (a guest reboot,
//     an agent restart inside the guest, or a libvirtd restart). That is the
//     harm GuestFileChunk exists to prevent for writes, here for replies.
//
// The reply carries the output as base64 (4 bytes per 3) in a JSON object of
// a few hundred bytes. 3 MiB of output would be exactly 4 MiB of base64, so
// the bound is 3 MiB less 64 KiB: 3,080,192 bytes, at most 4,106,928 bytes
// of base64 and well under 4,194,304 with the envelope. What reaches the
// 10 MiB buffer is then under a 2.5th of it, and still under it if a JSON
// writer escaped every base64 character. Do not raise it.
const MaxGuestReply = 3<<20 - 64<<10

// MaxGuestExecUnpacked bounds what one compressed guest-exec reply may unpack
// to, stdout and stderr together. The daemon checks it after receipt, where
// MaxGuestReply was enforced in the guest before. A guest is not trusted: a
// few KiB of gzip can unpack to gigabytes, so the daemon stops at this bound
// and refuses the reply rather than hold it. The value is what fits in one protocol frame
// (MaxFrameBytes) even when every byte needs a six-byte JSON escape.
const MaxGuestExecUnpacked = 4 << 20

// Command states (used in OpStatus responses)
const (
	StateRunning      = "running"       // CPU or I/O active
	StateWaitingInput = "waiting_input" // process sleeping on tty read
	StateIOWait       = "io_wait"       // kernel disk I/O wait
	StateIdle         = "idle"          // sleeping, not on tty
	StateDone         = "done"          // command completed
)

// Request is the unified request envelope sent from client to daemon.
type Request struct {
	Op             string `json:"op"`
	Cmd            string `json:"cmd,omitempty"`             // exec
	Seq            int    `json:"seq,omitempty"`             // exec (optional: the daemon assigns the next one if 0, and refuses one that is not above every seq the session has used, error_code seq_used), poll, read, wait
	Stream         string `json:"stream,omitempty"`          // read: "stdout" or "stderr"
	Offset         int    `json:"offset,omitempty"`          // read: line offset
	Limit          int    `json:"limit,omitempty"`           // read: max lines
	Lines          int    `json:"lines,omitempty"`           // peek: number of lines
	SID            string `json:"sid,omitempty"`             // target session ref: SID or name (empty = primary); used by exec, read, peek, poll, input, watch, kill
	Name           string `json:"name,omitempty"`            // spawn: requested session name (empty = daemon auto-generates)
	NonInteractive bool   `json:"non_interactive,omitempty"` // exec: auto-answer prompts with yes
	Input          string `json:"input,omitempty"`           // input: text to send to PTY
	TimeoutS       int    `json:"timeout_s,omitempty"`       // exec/wait: hard deadline in seconds (0 = daemon default; at most MaxTimeoutS)
	Subshell       bool   `json:"subshell,omitempty"`        // exec: run in a subshell so `exit`/`set -e` can't kill the session shell (default for --script)
	Stdin          []byte `json:"stdin,omitempty"`           // exec: bytes fed to the command's stdin; never recorded in cmdline/log/corpus (base64 on the wire)
	Path           string `json:"path,omitempty"`            // push/pull: remote path (relative paths resolve against the session's CWD)
	Data           []byte `json:"data,omitempty"`            // push: file contents (base64 on the wire)
	Mode           uint32 `json:"mode,omitempty"`            // push: file mode to create with (0 = 0644)
	WaitPID        int    `json:"wait_pid,omitempty"`        // wait: block until this PID exits
	Client         string `json:"client,omitempty"`          // lease: who holds it (informational, e.g. "ops@workstation via 192.0.2.11")
	IfBusy         string `json:"if_busy,omitempty"`         // exec: "fail" = refuse with error_code session_busy when an earlier command still runs on the session; "" = queue behind it (what a client that predates the field gets)
	Redact         bool   `json:"redact,omitempty"`          // exec: mask credentials (URL userinfo, password=/token= params, --api-key style flags) in the recorded output
	NoRedactStdin  bool   `json:"no_redact_stdin,omitempty"` // exec: do NOT mask the stdin payload where it shows up in recorded output (masking is the default)
	PreserveMode   bool   `json:"preserve_mode,omitempty"`   // push: an existing destination keeps its mode; Mode applies only to a new file
	Sudo           bool   `json:"sudo,omitempty"`            // pull: read through `sudo -n cat` when this user cannot open the file
	// NoFollow, on pull and guest-pull: say what is at the path itself (see
	// FileInfo). On push and guest-push: refuse to replace a symlink. Attrs, on
	// push and guest-push: the file has exactly these before it is renamed into
	// place, or nothing is written; Mode and PreserveMode are then not read. A
	// daemon that predates them drops both, so a client sends them only to one
	// whose pull answered with what no_follow asks for.
	NoFollow   bool       `json:"no_follow,omitempty"`
	Attrs      *FileAttrs `json:"attrs,omitempty"`
	WaitFile   string     `json:"wait_file,omitempty"`   // wait: block until this file exists (relative = session cwd) ...
	WaitMatch  string     `json:"wait_match,omitempty"`  // wait: ... and, if set, until a line of it matches this regex (RE2)
	StopDaemon bool       `json:"stop_daemon,omitempty"` // kill: permit ending the PRIMARY session while other sessions are alive, which stops the daemon and ends them all; without it that kill is refused (error_code primary_has_sessions)

	// Guest-agent ops (ADR-0003)
	VM        string   `json:"vm,omitempty"`         // guest-*: target libvirt domain (name or UUID)
	AllVMs    bool     `json:"all_vms,omitempty"`    // guest-deploy: every running, agent-reachable guest
	Dest      string   `json:"dest,omitempty"`       // guest-deploy: path inside the guest (default /tmp/hauntty-agent)
	NestAgent bool     `json:"nest_agent,omitempty"` // inventory: nest guests through the guest agent (read-only)
	NestDepth int      `json:"nest_depth,omitempty"` // inventory: levels of guests to descend (a guest that is itself a hypervisor nests its own)
	NoSudo    bool     `json:"no_sudo,omitempty"`    // inventory: never escalate; report what this identity alone can see
	SSHAction string   `json:"ssh_action,omitempty"` // guest-ssh-keys: get | add | remove
	SSHUser   string   `json:"ssh_user,omitempty"`   // guest-ssh-keys: the guest user whose authorized_keys it is
	SSHKeys   []string `json:"ssh_keys,omitempty"`   // guest-ssh-keys add/remove: public key lines

	// Scoped guest census (ADR-0006). A daemon that predates these fields
	// ignores every one of them, which is why a client never relies on one
	// of them to narrow anything: --vm-match is enforced where the client's
	// own code runs (internal/cli/guestscope.go), and these are an optimisation for
	// daemons that know them.
	VMMatch       []string `json:"vm_match,omitempty"`       // guest-list, guest-deploy with all_vms, inventory: only domains whose NAME matches one of these globs (path.Match)
	GuestParallel int      `json:"guest_parallel,omitempty"` // guest-list, guest-deploy, inventory: guests in flight on this hypervisor (1–128); 0 = auto (CPU count clamped to 4–64)
	NestDeploy    bool     `json:"nest_deploy,omitempty"`    // inventory with nest_agent: deploy this daemon's build into in-scope guests that lack it, then census them (the one write)
	FacetKernel   bool     `json:"facet_kernel,omitempty"`   // inventory: embed the kernel-error brief
	FacetPkgs     []string `json:"facet_pkgs,omitempty"`     // inventory: report these packages (exact names)
	FacetUnits    []string `json:"facet_units,omitempty"`    // inventory: always report these system units
	FacetHealth   bool     `json:"facet_health,omitempty"`   // inventory: the health line of every machine and the host-first GPU census (ADR-0008)
	NestTiers     []string `json:"nest_tiers,omitempty"`     // inventory with nest_agent: the guest tiers the census may use (guest-binary, shell-probe, agent-info); empty = all, in order
}

// Response is the unified response envelope sent from daemon to client.
type Response struct {
	Op          string `json:"op"`
	SID         string `json:"sid,omitempty"`  // returned by spawn, included in session-targeted responses
	Name        string `json:"name,omitempty"` // session's memorable name (spawn response)
	Seq         int    `json:"seq,omitempty"`
	RC          *int   `json:"rc,omitempty"` // pointer to distinguish 0 from absent
	StdoutLines int    `json:"stdout_lines,omitempty"`
	StderrLines int    `json:"stderr_lines,omitempty"`
	CWD         string `json:"cwd,omitempty"`
	State       string `json:"state,omitempty"` // status: classification
	// StateReason says why State is "unknown": the daemon's account is not
	// shown what the foreground process is blocked in (another user's
	// process, such as sudo at its password prompt), and it does not guess.
	StateReason    string         `json:"state_reason,omitempty"`
	Stream         string         `json:"stream,omitempty"` // data
	DataLines      []string       `json:"lines,omitempty"`  // data, screen
	Sessions       []SessionInfo  `json:"sessions,omitempty"`
	DaemonVersion  string         `json:"daemon_version,omitempty"` // version of the binary the RUNNING daemon executes (list); differs from the deployed binary until the daemon restarts
	MachineID      string         `json:"machine_id,omitempty"`     // list: the daemon host's identity (/etc/machine-id; Mac: hardware UUID); lets a client tell two daemons on one machine apart from two machines
	Leases         int            `json:"leases,omitempty"`         // list/lease: client leases currently held (0 = orphaned, see orphaned_since)
	OrphanedSince  string         `json:"orphaned_since,omitempty"` // list: when the daemon last had neither a lease nor session activity; reaping starts orphan_grace_s after it
	OrphanGraceS   int            `json:"orphan_grace_s,omitempty"` // list: the daemon's orphan grace in seconds (0 = reaping disabled)
	Error          string         `json:"error,omitempty"`
	Prompt         string         `json:"prompt,omitempty"`          // detected interactive prompt text
	CPU            float64        `json:"cpu,omitempty"`             // CPU percentage (status)
	IOBytes        int64          `json:"io_bytes,omitempty"`        // total I/O bytes (status)
	Elapsed        float64        `json:"elapsed_s,omitempty"`       // seconds since exec (status)
	ChildPID       int            `json:"child_pid,omitempty"`       // foreground child PID (status)
	BackgroundPIDs []int          `json:"background_pids,omitempty"` // lingering background jobs spawned by the command (status, done)
	Health         *HealthInfo    `json:"health,omitempty"`          // host health snapshot (health)
	Caps           *Capabilities  `json:"capabilities,omitempty"`    // capabilities query
	Inventory      *InventoryInfo `json:"inventory,omitempty"`       // host footprint (inventory)
	File           *FileInfo      `json:"file,omitempty"`            // push/pull result
	Data           []byte         `json:"data,omitempty"`            // pull: file contents (base64 on the wire)
	Guests         []GuestInfo    `json:"guests,omitempty"`          // guest-list
	Guest          *GuestResult   `json:"guest,omitempty"`           // guest-exec / guest-push / guest-pull
	GuestResults   []GuestResult  `json:"guest_results,omitempty"`   // guest-deploy: one entry per guest touched
	ErrorCode      string         `json:"error_code,omitempty"`      // machine-readable error class (session_busy, ...) alongside Error
	QueuedBehind   int            `json:"queued_behind,omitempty"`   // ack/error: seq of the earlier command still running on this session
	BusyForS       float64        `json:"busy_for_s,omitempty"`      // ack/error: how long that earlier command has been running
	Redactions     int            `json:"redactions,omitempty"`      // done: how many credential occurrences were masked in the recorded output
	TimedOut       bool           `json:"timed_out,omitempty"`       // done: the hard deadline (-t) ended the command line (Error contains DeadlineWentOn when it went on)
	NextOffset     int            `json:"next_offset,omitempty"`     // data: the read stopped at the response cap (MaxReadBytes) before the end of what was asked; continue from this line offset. Absent = nothing was held back

	// guest-list from a daemon that knows vm_match and was sent it: the globs
	// it applied (the client's proof the list is already narrowed — absent
	// from an older daemon, whose full list the client narrows itself) and
	// how many domains they left out.
	VMMatch     []string     `json:"vm_match,omitempty"`
	VMsFiltered int          `json:"vms_filtered,omitempty"`
	Fanout      *GuestFanout `json:"fanout,omitempty"` // guest-list / guest-deploy: how the guest fan-out ran

	// ResidentInventory (list): the daemon was started with
	// --resident-inventory. It says what was asked, not that a poller runs:
	// on a host with no libvirt socket none starts. A restart by `upgrade`
	// or `connect --upgrade` reads it to start the new daemon the same way.
	// Absent from a daemon that predates it, which reads as "not asked".
	ResidentInventory bool `json:"resident_inventory,omitempty"`
}

// DeadlineWentOn is in the error of a `done` with timed_out when the command
// line did not end at its deadline: it keeps its own trap on SIGINT in the
// session shell, which ran the trap and went on with the line. Every other
// timed-out command was stopped with the rest of its line. A client that
// says "stopped" checks for it.
const DeadlineWentOn = "went on with the rest of the command line"

// One of these is in the error of a `done` with rc -1 when the shell never
// ran the command, which is therefore not running. Of every other command
// that ended with no exit code the daemon knows only that its shell is gone:
// a process that ignores the hangup, or left the session, can outlive it.
const (
	NeverStarted = "never started; nothing was interrupted"
	NeverRan     = "withdrawn and never ran"
	DidNotRun    = "the command did not run"
)

// SaysNeverRan reads such an error.
func SaysNeverRan(msg string) bool {
	return strings.Contains(msg, NeverStarted) || strings.Contains(msg, NeverRan) || strings.Contains(msg, DidNotRun)
}

// FileInfo describes a transferred file. The sha256 is what scp does not give
// you: verification without a second round trip, so push-verify-install is a
// single idiom.
type FileInfo struct {
	Path   string `json:"path"` // absolute path on the host
	Size   int64  `json:"size"`
	Mode   uint32 `json:"mode"`
	SHA256 string `json:"sha256"`

	// The answer to a pull or guest-pull with no_follow. Exactly one of Attrs,
	// Link and Absent says what is at the path itself; none of them means that
	// it was not looked at (an older daemon, or a guest where no command runs),
	// and is no statement about the file.
	Attrs  *FileAttrs `json:"attrs,omitempty"`
	Link   string     `json:"link,omitempty"`   // the path is a symlink, and this is its target; no data
	Absent bool       `json:"absent,omitempty"` // nothing is at the path; no data
	// NoKeep says why a push by this daemon's account could not give a new
	// file these attributes ("" = it can).
	NoKeep string `json:"no_keep,omitempty"`
}

// FileAttrs is what a file is besides its bytes: its owner, its group and
// its whole mode (07777).
type FileAttrs struct {
	UID  uint32 `json:"uid"`
	GID  uint32 `json:"gid"`
	Mode uint32 `json:"mode"`
	// Owner is user:group by name, as the machine has them; for reading only.
	Owner string `json:"owner,omitempty"`
}

// StagedInfo names the binary a staged run used (ADR-0005): a client-matching
// hauntty placed beside an older daemon, sha256-guarded, never over the
// daemon's own /tmp/hauntty unless that file already IS the client's build.
// Note explains why a staged run was not used, when it was not.
type StagedInfo struct {
	Path          string `json:"path,omitempty"`
	Version       string `json:"version,omitempty"`
	SHA256        string `json:"sha256,omitempty"`
	Pushed        bool   `json:"pushed,omitempty"` // bytes moved on this call (false = already in place)
	DaemonVersion string `json:"daemon_version,omitempty"`
	Note          string `json:"note,omitempty"`
}

// SessionInfo describes an active session.
type SessionInfo struct {
	SID        string `json:"sid"`
	Name       string `json:"name,omitempty"` // memorable alias (adjective-noun), unique within a daemon
	User       string `json:"user,omitempty"`
	Host       string `json:"host,omitempty"`
	IP         string `json:"ip,omitempty"`
	PID        int    `json:"pid"`
	Created    string `json:"created"`
	CWD        string `json:"cwd"`
	LastSeq    int    `json:"last_seq"`
	Primary    bool   `json:"primary,omitempty"`
	Alive      bool   `json:"alive"`
	LastActive string `json:"last_active,omitempty"` // RFC3339; last exec/input/spawn on this session (its creation if none yet)
	RunningSeq int    `json:"running_seq,omitempty"` // seq of the command running right now (0 = idle at the prompt)
	RunningFor int    `json:"running_for_s,omitempty"`
	LastCmd    string `json:"last_cmd,omitempty"`    // first line of the most recent command, truncated to 120 chars
	LastCmdAt  string `json:"last_cmd_at,omitempty"` // RFC3339 start time of that command
}
