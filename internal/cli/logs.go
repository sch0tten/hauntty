package cli

import (
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// logsTimeout bounds the runtime's own work. A tail is bounded by
// construction, so a command still running after this is stuck on the runtime,
// not on the size of the log.
const logsTimeout = 60 * time.Second

// logsResult is the single object --json emits: where the container was found,
// how it was addressed, and what the tail returned.
type logsResult struct {
	VM      string   `json:"vm,omitempty"`
	Node    string   `json:"node"`
	Runtime string   `json:"runtime"`
	Scope   string   `json:"scope"`
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Tail    int      `json:"tail"`
	RC      int      `json:"rc"`
	Lines   []string `json:"lines"`
}

// logContainer is a container plus the node whose census reported it — enough
// to name it unambiguously in an ambiguity report and to reach it afterwards.
type logContainer struct {
	node string
	c    protocol.ContainerInfo
}

func (l logContainer) String() string {
	return fmt.Sprintf("%s  %s/%s  node=%s  id=%s", l.c.Name, l.c.Runtime, l.c.Scope, l.node, l.c.ID)
}

// logsOptions are the flags of `hauntty logs`.
type logsOptions struct {
	session string
	vm      string
	tail    int
	json    bool
}

// newLogsCmd is `hauntty logs`, its flags bound to o.
func newLogsCmd(o *logsOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "logs <container>",
		Short: "Tail a container's log on a host or inside a VM",
		Long: `Tails a container's log over the channel hauntty already holds — no container
CLI on the client, no ssh nesting, no quoting surface.

The container is named by its name or an id prefix and resolved against a live
census of the target, the same one 'hauntty inventory' takes. A ref matching
more than one container is refused with every match listed rather than guessed
at; a ref matching nothing reports whatever the census could not read, because
"not found" and "not there" are different claims.

With --vm the container is looked for inside that libvirt guest and tailed
through its guest agent, so a guest with no session, no sshd and no route is
still readable.

This is a bounded tail: the last --tail lines, once. Streaming (--follow) and
time windows (--since) are deliberately not offered; they need durable offset
semantics this verb does not have yet.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := args[0]
			if ref == "" {
				return fmt.Errorf("name a container by name or id prefix")
			}
			if o.tail < 1 {
				return fmt.Errorf("--tail must be at least 1")
			}
			conn, target, err := resolveSession(o.session)
			if err != nil {
				return err
			}
			defer conn.Close()

			inv, err := logsCensus(conn, target, o.vm)
			if err != nil {
				return err
			}
			matches := matchContainers(inv, ref, o.vm)
			switch len(matches) {
			case 1:
			case 0:
				return noMatchError(inv, ref, o.vm)
			default:
				var b strings.Builder
				fmt.Fprintf(&b, "%q matches %d containers — narrow it with --vm or a fuller id:", ref, len(matches))
				for _, m := range matches {
					fmt.Fprintf(&b, "\n  %s", m)
				}
				return fmt.Errorf("%s", b.String())
			}
			m := matches[0]

			// Only the host path can meet a scope its identity does not own — the
			// guest transport already runs as root inside the guest.
			run := logsRunHost
			if o.vm != "" {
				run = func(conn net.Conn, target, command string) (int, []string, error) {
					return logsRunGuest(conn, target, o.vm, command)
				}
			}
			command, err := containerLogsCmd(m.c, o.tail, o.vm == "")
			if err != nil {
				return err
			}
			rc, lines, err := run(conn, target, command)
			if err != nil {
				return err
			}
			if lines == nil {
				lines = []string{}
			}

			if o.json {
				printJSON(logsResult{VM: o.vm, Node: m.node, Runtime: m.c.Runtime, Scope: m.c.Scope,
					ID: m.c.ID, Name: m.c.Name, Tail: o.tail, RC: rc, Lines: lines})
				return nil
			}
			if o.vm != "" {
				fmt.Printf("vm: %s\n", o.vm)
			}
			// The container's log lines are printed as they are, like a
			// command's output; what the census says about the container is
			// escaped.
			fmt.Printf("container: %s\nnode: %s\nruntime: %s/%s\nid: %s\ntail: %d\nrc: %d\n---\n",
				shown(m.c.Name), shown(m.node), shown(m.c.Runtime), shown(m.c.Scope), shown(m.c.ID), o.tail, rc)
			for _, line := range lines {
				fmt.Println(line)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&o.session, "session", "s", "", "Session ref: SID, name, or host (default: $HAUNTTY_SID)")
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().StringVar(&o.vm, "vm", "", "Look inside this libvirt guest and tail through its guest agent")
	cmd.Flags().IntVar(&o.tail, "tail", 100, "Number of trailing lines to return")
	cmd.Flags().BoolVar(&o.json, "json", false, "Emit one JSON result object (for agents)")
	return cmd
}

var logsCmd = newLogsCmd(&logsOptions{})

// logsCensus returns the census the ref must be resolved against: the host's,
// or with --vm the guest's own, taken over the agent because a guest worth
// addressing this way is often one nothing can log into. One level down is all
// this verb needs — --vm names a domain of the host being asked.
func logsCensus(conn net.Conn, target, domain string) (*protocol.InventoryInfo, error) {
	if domain != "" {
		// The guest's census comes from the daemon over the agent; a daemon
		// older than the guest-binary trust rule would run whatever hauntty
		// it finds in the guest — a guest user's /tmp/hauntty included — as
		// root. Never ask one.
		if ver, host := sessionDaemonInfo(conn, target); !daemonHasGuestTrust(ver) {
			return nil, &codedError{Code: "daemon_lacks_guest_trust",
				Msg: fmt.Sprintf("logs --vm needs the hypervisor daemon to census %s over its agent, and daemon %s on %s lacks the guest-binary trust rule (it would run guest binaries any guest user can plant, as root)",
					domain, daemonVerLabel(ver), orStr(host, target)),
				Hint: "upgrade that daemon (ends its sessions): hauntty connect <host> --upgrade; or read the container from a session inside the guest"}
		}
	}
	inv, err := defaultInventoryOptions().fetchInventory(conn, target, domain != "", 1)
	if err != nil {
		return nil, err
	}
	if domain == "" {
		return inv, nil
	}
	var names []string
	for i := range inv.VMs {
		vm := &inv.VMs[i]
		names = append(names, vm.Name)
		if vm.Name != domain && vm.UUID != domain {
			continue
		}
		if vm.Nested != nil {
			return vm.Nested, nil
		}
		return nil, fmt.Errorf("vm %s: %s", domain, unreachableGuest(vm))
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no vm %q on %s — its census saw no domains at all", domain, inv.Hostname)
	}
	return nil, fmt.Errorf("no vm %q on %s — domains seen: %s", domain, inv.Hostname, strings.Join(names, ", "))
}

// unreachableGuest explains in the guest's own terms why no census came back
// from it. Each cause has a different remedy, and the caller cannot pick one
// from a bare "unavailable".
func unreachableGuest(vm *protocol.VMInfo) string {
	switch {
	case vm.State != "running":
		return "domain is " + vm.State
	case vm.Agent == nil || !vm.Agent.Present:
		detail := "its qemu-guest-agent does not answer"
		if vm.Agent != nil && vm.Agent.Detail != "" {
			detail += ": " + vm.Agent.Detail
		}
		return detail
	case !vm.Agent.Exec:
		return "its guest agent has guest-exec disabled, so nothing inside it can be listed"
	}
	return "no hauntty inside it to take a census — run: hauntty guest deploy --vm " + vm.Name
}

// matchContainers selects containers by ref in tiers: an exact id beats an
// id-prefix or an exact name, the same precedence session refs resolve with.
// Every member of the winning tier is returned so the caller can refuse an
// ambiguous ref instead of picking a container nobody named.
func matchContainers(inv *protocol.InventoryInfo, ref, vm string) []logContainer {
	node := censusNode(inv, vm)
	var exact, loose []logContainer
	for _, c := range inv.Containers {
		lc := logContainer{node: node, c: c}
		switch {
		case c.ID == ref:
			exact = append(exact, lc)
		// A census keeps short ids, so a full id pasted from `ps --no-trunc`
		// has to match in the other direction too.
		case strings.HasPrefix(c.ID, ref) || strings.HasPrefix(ref, c.ID) || c.Name == ref:
			loose = append(loose, lc)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return loose
}

// noMatchError reports a miss together with everything the census was blind to.
// A probe that could not read a runtime has not established that the container
// is absent, and saying so is the difference between an answer and a wrong one.
func noMatchError(inv *protocol.InventoryInfo, ref, vm string) error {
	where := "on " + censusNode(inv, vm)
	if vm != "" {
		where = "in vm " + vm
	}
	spots := logsBlindSpots(inv)
	if len(spots) == 0 {
		return fmt.Errorf("no container matching %q %s", ref, where)
	}
	return fmt.Errorf("no container matching %q %s — but a match may be hidden: %s",
		ref, where, strings.Join(spots, "; "))
}

// logsBlindSpots lists what the census could not read. Container areas are
// named one by one because each carries its own remedy; the visibility rollup
// covers what an area cannot express, such as a guest nothing could reach.
// A facet of the containers (containers/os: the OS of a listed container)
// hides no container, and is left out of both.
func logsBlindSpots(inv *protocol.InventoryInfo) []string {
	var out []string
	for _, s := range inv.Sources {
		if !strings.HasPrefix(s.Area, "containers/") || census.FacetArea(s.Area) || s.Status == "ok" || s.Status == "absent" {
			continue
		}
		entry := s.Area + " " + s.Status
		if s.Note != "" {
			entry += " (" + s.Note + ")"
		}
		out = append(out, entry)
	}
	if inv.Visibility != nil && !inv.Visibility.Complete {
		for _, b := range inv.Visibility.BlindSpots {
			if area, _, _ := strings.Cut(b, ": "); !census.FacetArea(area) {
				out = append(out, b)
			}
		}
	}
	return out
}

func censusNode(inv *protocol.InventoryInfo, vm string) string {
	if inv.Hostname != "" {
		return inv.Hostname
	}
	if vm != "" {
		return vm
	}
	return "host"
}

// logsRuntimes are the container CLIs `logs` runs, by the runtime name a
// census row carries for a container it can tail. The row is data from the
// far side (for a Kubernetes row the runtime is text out of the cluster's
// API), and the runtime is the one field that becomes a command word, which
// quoting cannot make safe: it is looked up here, never interpolated.
var logsRuntimes = map[string]string{"docker": "docker", "podman": "podman"}

// logsRuntimeFor returns the CLI that tails the container of a census row,
// or the refusal for a row `logs` has no command for.
func logsRuntimeFor(c protocol.ContainerInfo) (string, error) {
	if c.Scope == "k8s" {
		return "", &codedError{Code: "logs_unsupported",
			Msg: fmt.Sprintf("container %s (%s) belongs to a Kubernetes pod: the census lists those, and logs cannot tail them — read it on the node with kubectl logs or crictl logs",
				printable(c.Name), printable(c.ID))}
	}
	cli, ok := logsRuntimes[c.Runtime]
	if !ok || c.Scope != "system" && c.Scope != "user" {
		return "", &codedError{Code: "logs_unsupported",
			Msg: fmt.Sprintf("container %s (%s) is listed with runtime %q and scope %q: logs tails docker and podman containers of scope system or user, and runs nothing for any other row",
				printable(c.Name), printable(c.ID), printable(c.Runtime), printable(c.Scope))}
	}
	return cli, nil
}

// containerLogsCmd builds the shell command that tails one container, adapting
// at runtime to the identity it turns out to be running as — the client cannot
// know that, and the two transports differ: a session runs as its user, the
// guest agent always as root.
//
// A rootless container is only visible to the user whose podman owns it, so an
// owner the census named is switched to rather than assumed. Getting this wrong
// is not a permission error but a "no such container", which reads as absence.
//
// escalate gates only the sudo fallback. An unprivileged attempt is captured
// rather than streamed, so a permission error cannot appear ahead of the log
// the escalated attempt returns.
//
// Every value of the census row that reaches the command is either looked up
// in a fixed table (the runtime) or a single-quoted argument (the id, the
// owner): a row cannot contribute shell text.
func containerLogsCmd(c protocol.ContainerInfo, tail int, escalate bool) (string, error) {
	runtime, err := logsRuntimeFor(c)
	if err != nil {
		return "", err
	}
	tailCmd := fmt.Sprintf("%s logs --tail %d %s 2>&1", runtime, tail, shellQuote(c.ID))

	if c.Scope != "user" {
		if !escalate {
			return tailCmd, nil
		}
		return fmt.Sprintf(
			`if [ "$(id -u)" -eq 0 ]; then %s; else o=$(%s) && { [ -z "$o" ] || printf '%%s\n' "$o"; } || sudo -n %s; fi`,
			tailCmd, tailCmd, tailCmd), nil
	}

	// Rootless: the runtime directory belongs to the owner, and `id -u` inside
	// the switched shell is what resolves it — not the caller's uid.
	withRuntime := `export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"; ` + tailCmd
	if c.Owner == "" {
		return withRuntime, nil
	}
	asOwner := "su -s /bin/sh " + shellQuote(c.Owner) + " -c " +
		shellQuote(`export XDG_RUNTIME_DIR=/run/user/$(id -u); `+tailCmd)
	// The id and owner are printf arguments, never part of the format or of
	// a double-quoted string, where a `$(…)` in either would run.
	otherwise := fmt.Sprintf(
		`printf 'hauntty: %%s is owned by %%s — needs root or sudo to read\n' %s %s >&2; exit 13`,
		shellQuote(c.ID), shellQuote(c.Owner))
	if escalate {
		otherwise = "sudo -n " + asOwner
	}
	return fmt.Sprintf(`if [ "$(id -un)" = %s ]; then %s; elif [ "$(id -u)" -eq 0 ]; then %s; else %s; fi`,
		shellQuote(c.Owner), withRuntime, asOwner, otherwise), nil
}

// logsRunHost runs the tail in the host session and returns its exit code with
// the captured output. The command merges stderr into stdout, so one stream
// carries the log and any failure text in the order they happened.
func logsRunHost(conn net.Conn, target, command string) (int, []string, error) {
	enc := protocol.NewEncoder(conn)
	dec := protocol.NewDecoder(conn)
	conn.SetDeadline(time.Now().Add(logsTimeout + 30*time.Second))
	if err := enc.Encode(&protocol.Request{
		Op: protocol.OpExec, SID: target, Cmd: command, TimeoutS: int(logsTimeout.Seconds()),
	}); err != nil {
		return 0, nil, fmt.Errorf("send exec: %w", err)
	}
	var ack protocol.Response
	if err := dec.Decode(&ack); err != nil {
		return 0, nil, fmt.Errorf("read ack: %w", err)
	}
	if ack.Op == protocol.OpError {
		return 0, nil, fmt.Errorf("exec: %s", ack.Error)
	}

	var rc, stdoutLines int
	for {
		var resp protocol.Response
		if err := dec.Decode(&resp); err != nil {
			return 0, nil, fmt.Errorf("waiting for the tail to finish: %w", err)
		}
		if resp.Op == protocol.OpError {
			return 0, nil, fmt.Errorf("exec: %s", resp.Error)
		}
		if resp.Op != protocol.OpDone {
			continue // status ticks carry no result
		}
		if resp.RC != nil {
			rc = *resp.RC
		}
		stdoutLines = resp.StdoutLines
		break
	}
	if stdoutLines == 0 {
		return rc, nil, nil
	}

	conn.SetDeadline(time.Now().Add(30 * time.Second))
	lines, err := fetchStream(enc, dec, target, ack.Seq, "stdout", 0, 0)
	if err != nil {
		return rc, nil, fmt.Errorf("read log: %w", err)
	}
	return rc, lines, nil
}

// logsRunGuest runs the tail inside a guest over the agent transport.
func logsRunGuest(conn net.Conn, target, vm, command string) (int, []string, error) {
	conn.SetDeadline(time.Now().Add(logsTimeout + 30*time.Second))
	resp, err := protocol.SendRequest(conn, &protocol.Request{
		Op: protocol.OpGuestExec, SID: target, VM: vm,
		Cmd: command, TimeoutS: int(logsTimeout.Seconds()),
	})
	if err != nil {
		return 0, nil, err
	}
	if resp.Op == protocol.OpError {
		return 0, nil, fmt.Errorf("guest exec: %s", staleDaemonHint(resp.Error))
	}
	if resp.Guest == nil {
		return 0, nil, fmt.Errorf("guest exec: empty response")
	}
	// The command redirects stderr into stdout, so anything the agent still
	// reports separately came from outside it — show it rather than drop it.
	lines := append(resp.Guest.Stdout, resp.Guest.Stderr...)
	if resp.Guest.Truncated {
		// A note, not a field: stdout stays exactly the result asked for, in
		// both output modes.
		fmt.Fprintf(os.Stderr, "note: this output was cut in the guest at the %d-byte guest reply bound — lower --tail\n", protocol.MaxGuestReply)
	}
	return resp.Guest.RC, lines, nil
}

func init() {
	rootCmd.AddCommand(logsCmd)
}
