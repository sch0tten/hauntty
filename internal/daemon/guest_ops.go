package daemon

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Request handlers for the guest-agent ops. Each handler is two steps: open
// a libvirt connection of its own (these requests are infrequent, the socket
// is local, and a connection per request leaves no shared state for
// concurrent clients to race on), then do the work on that connection. The
// second step takes the connection as an argument, so it runs unchanged on a
// connection whose other end is a test's hypervisor.
//
// Where several guests are visited in one request they are visited
// concurrently, under the call's guest fan-out (guest_scope.go): a bound the
// caller sets or the hypervisor's CPU count suggests, a pool of connections
// that each carry as many guests as libvirtd serves at once per connection,
// and a pressure guard. Results are written into a pre-sized slice by index,
// so output order never depends on scheduling.

// agentUnusableError marks a guest this transport simply cannot reach — no
// agent, or an agent with the needed RPCs disabled. It is a distinct type
// because a fleet operation must tell "this guest is out of reach" apart from
// "the operation failed", and matching on message text would rot.
type agentUnusableError struct{ msg string }

func (e agentUnusableError) Error() string { return e.msg }

func isAgentUnusable(err error) bool {
	var e agentUnusableError
	return errors.As(err, &e)
}

// agentUnavailable explains a missing agent RPC once, the same way everywhere.
func agentUnavailable(name string, ga *protocol.GuestAgent) error {
	detail := "the guest agent is not answering"
	if ga != nil && ga.Detail != "" {
		detail = ga.Detail
	}
	return agentUnusableError{fmt.Sprintf("guest %s: %s", name, detail)}
}

// handleGuestList enumerates the host's domains with agent reachability. The
// read-only libvirt socket can enumerate but cannot issue agent commands, so
// that case is reported rather than silently producing agent-less guests.
//
// With req.VMMatch only the matching domains are listed and probed; the
// second result counts the ones left out. The probes run under the call's
// guest fan-out (req.GuestParallel, the pressure guard, 5 per connection).
func handleGuestList(req *protocol.Request) ([]protocol.GuestInfo, int, *protocol.GuestFanout, error) {
	globs, err := CleanVMMatch(req.VMMatch)
	if err != nil {
		return nil, 0, nil, err
	}
	if err := CheckGuestParallel(req.GuestParallel); err != nil {
		return nil, 0, nil, err
	}
	c, err := openLibvirt()
	if err != nil {
		return nil, 0, nil, fmt.Errorf("libvirt: %w", err)
	}
	defer c.close()
	return listGuests(c, globs, req.GuestParallel, selfSHA256())
}

// listGuests is handleGuestList on an open connection. selfSum is the digest
// that tells a guest-side hauntty of this build from another.
func listGuests(c *virtConn, globs []string, parallel int, selfSum string) ([]protocol.GuestInfo, int, *protocol.GuestFanout, error) {
	vms, err := c.domains()
	if err != nil {
		return nil, 0, nil, err
	}
	vms, filtered := filterVMs(vms, globs)

	guests := make([]protocol.GuestInfo, len(vms))
	var idx []int
	for i := range vms {
		guests[i] = protocol.GuestInfo{
			Name: vms[i].Name, UUID: vms[i].UUID, State: vms[i].State,
			VCPU: vms[i].VCPU, MemMiB: vms[i].MemMiB, CurMiB: vms[i].CurMiB,
		}
		if vms[i].State != "running" {
			continue
		}
		if c.readOnly {
			guests[i].Agent = &protocol.GuestAgent{
				Present: false,
				Detail:  "read-only libvirt socket (" + c.sock + ") — agent commands need the read-write socket, i.e. membership in the libvirt group",
			}
			continue
		}
		idx = append(idx, i)
	}
	if len(idx) == 0 {
		return guests, filtered, nil, nil
	}
	fan := newGuestFan(parallel)
	fan.run(c, idx, func(i int, c *virtConn) {
		dom, err := c.lookup(guests[i].Name)
		if err != nil {
			guests[i].Agent = &protocol.GuestAgent{Present: false, Detail: firstLine(err.Error())}
			return
		}
		guests[i].IPs = c.leaseIPs(dom)
		ga := agentProbe(c.l, dom)
		guests[i].Agent = ga
		if ga.Present && ga.Exec {
			if len(guests[i].IPs) == 0 {
				guests[i].IPs = c.agentIPs(dom)
			}
			guests[i].Hauntty = findGuestHauntty(c.l, dom, selfSum)
		}
	})
	stats := fan.stop()
	return guests, filtered, &stats, nil
}

// handleGuestExec runs one command in a guest. It is stateless by nature:
// there is no cwd or environment carried between calls, and output is bounded
// inside the guest at protocol.MaxGuestReply (compressed where the guest has
// gzip, guest_reply.go).
func handleGuestExec(req *protocol.Request) (*protocol.GuestResult, error) {
	c, err := openGuestConn(req.VM)
	if err != nil {
		return nil, err
	}
	defer c.close()
	return execInGuest(c, req)
}

// execInGuest is handleGuestExec on an open connection.
func execInGuest(c *virtConn, req *protocol.Request) (*protocol.GuestResult, error) {
	if strings.TrimSpace(req.Cmd) == "" {
		return nil, fmt.Errorf("no command given")
	}
	dom, err := c.agentDomain(req.VM)
	if err != nil {
		return nil, err
	}
	ga := agentProbe(c.l, dom)
	if !ga.Present || !ga.Exec {
		return nil, agentUnavailable(req.VM, ga)
	}

	deadline := time.Duration(req.TimeoutS) * time.Second
	if deadline <= 0 {
		deadline = 10 * time.Minute
	}
	start := time.Now()
	r, err := agentShReply(c.l, dom, req.Cmd, deadline)
	if err != nil {
		return nil, err
	}
	return &protocol.GuestResult{
		VM:        req.VM,
		Transport: "guest-agent",
		RC:        r.rc,
		Stdout:    splitLines(r.stdout),
		Stderr:    splitLines(r.stderr),
		Truncated: r.truncated,
		Cut:       r.cut,
		Reply:     r.reply,
		ElapsedS:  time.Since(start).Seconds(),
	}, nil
}

// handleGuestDeploy places this daemon's binary in one guest or in every
// running guest whose agent can accept it. This is the transport's only write,
// so it names what it did per guest rather than reporting a single verdict.
//
// all_vms with vm_match narrows "every running guest" to the matching ones.
// A client never relies on that (an older daemon ignores vm_match and would
// write to ALL of them): it resolves the set itself and sends one request
// per guest. The filter here only makes sure a daemon that DOES know the
// field can never be the one that widens.
func handleGuestDeploy(req *protocol.Request) ([]protocol.GuestResult, *protocol.GuestFanout, error) {
	globs, err := CleanVMMatch(req.VMMatch)
	if err != nil {
		return nil, nil, err
	}
	if err := CheckGuestParallel(req.GuestParallel); err != nil {
		return nil, nil, err
	}
	c, err := openLibvirt()
	if err != nil {
		return nil, nil, fmt.Errorf("libvirt: %w", err)
	}
	defer c.close()
	return deployToGuests(c, req, globs, readSelfBinary())
}

// deployToGuests is handleGuestDeploy on an open connection; self is the
// build to place, read once for the whole request.
func deployToGuests(c *virtConn, req *protocol.Request, globs []string, self *selfBinary) ([]protocol.GuestResult, *protocol.GuestFanout, error) {
	if c.readOnly {
		return nil, nil, fmt.Errorf("connected to the read-only libvirt socket (%s) — deploying needs the read-write socket, i.e. membership in the libvirt group", c.sock)
	}

	var targets []string
	switch {
	case req.VM != "":
		targets = []string{req.VM}
	case req.AllVMs:
		vms, err := c.domains()
		if err != nil {
			return nil, nil, err
		}
		total := len(vms)
		vms, _ = filterVMs(vms, globs)
		if len(globs) > 0 && len(vms) == 0 {
			return nil, nil, fmt.Errorf("no domain matches %s on this host (%d domain(s) exist)", strings.Join(globs, ","), total)
		}
		for _, vm := range vms {
			if vm.State == "running" {
				targets = append(targets, vm.Name)
			}
		}
		if len(targets) == 0 {
			return nil, nil, fmt.Errorf("no running guests on this host")
		}
	default:
		return nil, nil, fmt.Errorf("name a guest with --vm, or --all for every running guest")
	}

	out := make([]protocol.GuestResult, len(targets))
	idx := make([]int, len(targets))
	for i := range targets {
		idx[i] = i
	}
	fan := newGuestFan(req.GuestParallel)
	fan.run(c, idx, func(i int, c *virtConn) {
		name := targets[i]
		out[i] = protocol.GuestResult{VM: name, Transport: "guest-agent"}
		dom, err := c.lookup(name)
		if err != nil {
			out[i].RC = -1
			out[i].Note = firstLine(err.Error())
			return
		}
		res, err := guestDeploy(c, dom, name, req.Dest, self)
		if err != nil {
			// A guest with no usable agent is not a failure of a fleet
			// run — it is a guest this transport cannot reach, which the
			// operator needs told without the run reporting an error.
			if req.AllVMs && isAgentUnusable(err) {
				out[i].Skipped = true
				out[i].Note = firstLine(err.Error())
				return
			}
			out[i].RC = -1
			out[i].Note = firstLine(err.Error())
			return
		}
		out[i] = *res
	})
	stats := fan.stop()
	return out, &stats, nil
}

// handleGuestPush writes a file into a guest. The rename into place needs
// guest-exec; where the image disables it the write still happens, and the
// result says it was not atomic rather than implying it was.
func handleGuestPush(req *protocol.Request) (*protocol.GuestResult, error) {
	if int64(len(req.Data)) > protocol.MaxTransferBytes {
		return nil, fmt.Errorf("file is %d bytes; hauntty guest push is for operational files up to %d bytes — use a shared volume or scp from the hypervisor for anything larger",
			len(req.Data), protocol.MaxTransferBytes)
	}
	if req.Path == "" || !strings.HasPrefix(req.Path, "/") {
		return nil, fmt.Errorf("guest paths must be absolute — a guest-agent write has no working directory to resolve against")
	}
	c, err := openGuestConn(req.VM)
	if err != nil {
		return nil, err
	}
	defer c.close()
	return pushToGuest(c, req)
}

// pushToGuest is handleGuestPush on an open connection, after the request's
// own bounds were checked.
func pushToGuest(c *virtConn, req *protocol.Request) (*protocol.GuestResult, error) {
	dom, err := c.agentDomain(req.VM)
	if err != nil {
		return nil, err
	}
	ga := agentProbe(c.l, dom)
	if !ga.Present || !ga.FileIO {
		return nil, agentUnavailable(req.VM, ga)
	}

	mode := req.Mode
	if mode == 0 {
		mode = 0644
	}
	if req.Attrs != nil {
		if mode = req.Attrs.Mode; mode&^0o7777 != 0 {
			return nil, fmt.Errorf("mode %#o: at most 07777", mode)
		}
	}
	start := time.Now()
	res := &protocol.GuestResult{VM: req.VM, Transport: "guest-agent"}

	if ga.Exec {
		if err := agentInstallAs(c.l, dom, req.Path, req.Data, mode, req.Attrs, req.NoFollow); err != nil {
			return nil, err
		}
	} else if req.Attrs != nil || req.NoFollow {
		// Written in place, it could go through a symlink, and nothing could
		// be said of its owner and mode.
		return nil, fmt.Errorf("%s was not written: its owner and mode, and that it is no symlink, need guest-exec, which is disabled in this image", req.Path)
	} else {
		res.Note = "guest-exec is disabled in this image: written in place, not atomically, and the mode was left at the agent's default"
		if err := agentWriteFile(c.l, dom, req.Path, req.Data); err != nil {
			return nil, err
		}
	}

	res.ElapsedS = time.Since(start).Seconds()
	res.File = &protocol.FileInfo{
		Path: req.Path, Size: int64(len(req.Data)), Mode: mode, SHA256: hashBytes(req.Data),
	}
	// Verified from the guest's side where it can be; the client checks the
	// digest too, so a corrupt transfer cannot be reported as success by either end.
	if ga.Exec {
		if got := guestSHA256(c.l, dom, req.Path); got != "" && got != res.File.SHA256 {
			return nil, fmt.Errorf("digest mismatch after write: sent %s, guest has %s", res.File.SHA256, got)
		}
	}
	return res, nil
}

// handleGuestPull reads a file out of a guest.
func handleGuestPull(req *protocol.Request) (*protocol.GuestResult, []byte, error) {
	if req.Path == "" || !strings.HasPrefix(req.Path, "/") {
		return nil, nil, fmt.Errorf("guest paths must be absolute — a guest-agent read has no working directory to resolve against")
	}
	c, err := openGuestConn(req.VM)
	if err != nil {
		return nil, nil, err
	}
	defer c.close()
	return pullFromGuest(c, req)
}

// pullFromGuest is handleGuestPull on an open connection.
func pullFromGuest(c *virtConn, req *protocol.Request) (*protocol.GuestResult, []byte, error) {
	dom, err := c.agentDomain(req.VM)
	if err != nil {
		return nil, nil, err
	}
	ga := agentProbe(c.l, dom)
	if !ga.Present || !ga.FileIO {
		return nil, nil, agentUnavailable(req.VM, ga)
	}

	start := time.Now()
	res := &protocol.GuestResult{VM: req.VM, Transport: "guest-agent"}
	var look *protocol.FileInfo
	switch {
	case req.NoFollow && ga.Exec:
		if look, err = guestLook(c.l, dom, req.Path); err != nil {
			return nil, nil, err
		}
		if look.Link != "" || look.Absent {
			res.File, res.ElapsedS = look, time.Since(start).Seconds()
			return res, nil, nil
		}
	case req.NoFollow:
		res.Note = "guest-exec is disabled in this image: the file's owner and mode, and whether the path is a symlink, were not read"
	}
	data, err := agentReadFile(c.l, dom, req.Path, protocol.MaxTransferBytes)
	if err != nil {
		return nil, nil, err
	}
	if look != nil {
		look.Size, look.SHA256 = int64(len(data)), hashBytes(data)
		res.File, res.ElapsedS = look, time.Since(start).Seconds()
		return res, data, nil
	}
	// guest-file-read carries no mode, and reporting a zero one reads as a
	// claim about the file rather than as an absence of information.
	var mode uint32
	if ga.Exec {
		if out, _, rc, _, err := agentSh(c.l, dom, "stat -c %a "+shellQuote(req.Path), 15*time.Second); err == nil && rc == 0 {
			if m, perr := strconv.ParseUint(strings.TrimSpace(out), 8, 32); perr == nil {
				mode = uint32(m)
			}
		}
	}
	res.ElapsedS = time.Since(start).Seconds()
	res.File = &protocol.FileInfo{
		Path: req.Path, Size: int64(len(data)), Mode: mode, SHA256: hashBytes(data),
	}
	return res, data, nil
}

// openGuestConn opens libvirt for a request that names one guest. A request
// that names none is refused before anything is opened.
func openGuestConn(ref string) (*virtConn, error) {
	if ref == "" {
		return nil, errNoGuestNamed
	}
	c, err := openLibvirt()
	if err != nil {
		return nil, fmt.Errorf("libvirt: %w", err)
	}
	return c, nil
}

var errNoGuestNamed = errors.New("no guest named — pass --vm <domain>")

// agentDomain resolves the one domain a request names, on a connection that
// can issue agent commands: the read-only socket enumerates domains and
// refuses every agent call, so it is refused here, by name, first.
func (c *virtConn) agentDomain(ref string) (libvirt.Domain, error) {
	if ref == "" {
		return libvirt.Domain{}, errNoGuestNamed
	}
	if c.readOnly {
		return libvirt.Domain{}, fmt.Errorf("connected to the read-only libvirt socket (%s) — guest-agent commands need the read-write socket, i.e. membership in the libvirt group", c.sock)
	}
	return c.lookup(ref)
}

// splitLines turns captured output into the line array the protocol carries,
// without inventing a trailing empty line for output that ends in a newline.
func splitLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}
