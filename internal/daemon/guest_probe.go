package daemon

import (
	"fmt"
	"log"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The shell-probe tier (ADR-0007): a guest's census with nothing of ours
// inside the guest. The script's text is in guest_probe_script.go, the
// reply's framing in guest_probe_parse.go, and what each section means in
// guest_probe_sections.go; this file holds the protocol, the tier and the
// assembly of a census from a parsed reply.
//
// hauntty cannot assume it owns the guest image. Where no trusted hauntty is
// in a guest, the census is taken by ONE read-only POSIX sh script handed to
// `/bin/sh -c` over guest-exec. It writes nothing — no temp file, no binary —
// and prints a bounded, framed line protocol. Everything is PARSED HERE, on
// the hypervisor side, by the same Go parsers the binary tier uses
// (parseListUnits, parseUnitShow, parseCLIContainers, the package parsers,
// detectOSFrom, ParseKernelShell): the script only collects text. That is
// what keeps the two tiers from disagreeing about the same guest.
//
// The protocol:
//
//	#HAUNTTY-PROBE 1        first line
//	#S <section> [arg]      a section opens
//	 <data line>            data: always prefixed with ONE space
//	!<stderr line>          up to 3 lines of a failed command's stderr
//	#T <n>                  the section had n lines and was cut at its cap
//	#R <rc>                 the section command's exit status
//	#E <section>            the section closes
//	#END                    last line — its absence means a truncated reply
//
// Guest-controlled text (unit descriptions, container names, hostnames) only
// ever appears behind the one-space or "!" prefix, so it cannot forge a
// marker. A reply without the header or without #END is refused whole: a
// truncated reply is a blind spot, never a silently partial census.
//
// What the script may run is governed by the same invariant as the
// collectors: detect by artifact (a path, a binary on PATH) before invoking
// anything, and never invoke a CLI that might install what it was asked
// about. It reads /proc and /etc, and runs — only where present —
// ss -Htlnupe (the listeners; each holder it names is checked against that
// fd's link), systemctl (list-units, show), docker/podman ps (podman of
// another user: as that user, via su), dpkg-query / rpm -q / pacman -Q, and
// the kernel-log query `hauntty kernel` already uses as its shell fallback.
// A census narrowed to some parts (CensusOpts.Areas) sends only their
// sections; the machine facts are always read.

const (
	probeHeader = "#HAUNTTY-PROBE 1"
	probeEnd    = "#END"
	// probeFailed starts the one line a guest prints instead of a reply
	// when it lacks a tool the script cannot do without: an empty section
	// must never be mistaken for "nothing there".
	probeFailed = "#HAUNTTY-PROBE-FAILED"

	// shellSource is the source every area read by the probe reports.
	shellSource = "shell"

	// probeCmdTimeoutS bounds each command inside the guest, where the guest
	// has a `timeout` (coreutils or busybox). The whole script is bounded by
	// the guest-exec deadline either way.
	probeCmdTimeoutS = 20
)

// probeFacts answers the machine-fact detectors from a probe's facts section.
type probeFacts struct {
	files map[string]string // readable text by path
	dirs  map[string]bool
	any   map[string]bool // anything at that path
	link  map[string]string
	bins  map[string]bool

	uid, hostname, machineID, arch string
}

func (f *probeFacts) read(p string) (string, bool)     { s, ok := f.files[p]; return s, ok }
func (f *probeFacts) isDir(p string) bool              { return f.dirs[p] }
func (f *probeFacts) exists(p string) bool             { return f.any[p] }
func (f *probeFacts) readlink(p string) (string, bool) { s, ok := f.link[p]; return s, ok && s != "" }
func (f *probeFacts) have(bin string) bool             { return f.bins[bin] }

func newProbeFacts(s *probeSection) *probeFacts {
	f := &probeFacts{files: map[string]string{}, dirs: map[string]bool{}, any: map[string]bool{}, link: map[string]string{}, bins: map[string]bool{}}
	if s == nil {
		return f
	}
	var osr []string
	for _, l := range s.lines {
		k, v, _ := strings.Cut(l, " ")
		v = strings.TrimSpace(v)
		switch k {
		case "I":
			f.uid = v
		case "H":
			f.hostname = v
		case "M":
			f.machineID = v
		case "K":
			if v != "" {
				f.files["/proc/sys/kernel/osrelease"] = v
			}
		case "A":
			f.arch = v
		case "C":
			if v != "" {
				f.files["/proc/1/comm"] = v
			}
		case "L":
			f.link["/sbin/init"] = v
		case "D":
			f.dirs[v], f.any[v] = true, true
		case "F":
			f.any[v] = true
		case "B":
			f.bins[v] = true
		case "O":
			osr = append(osr, v)
		}
	}
	if len(osr) > 0 {
		f.files["/etc/os-release"] = strings.Join(osr, "\n")
	}
	return f
}

// probeCensus builds a guest's census from a parsed probe reply. run is how
// the Kubernetes collectors reach the guest when — and only when — the probe
// found Kubernetes artifacts there (nil: they are not run, and say so).
func probeCensus(p *guestProbe, o CensusOpts, run cmdRunner) *protocol.InventoryInfo {
	facts := newProbeFacts(p.sec("facts"))
	inv := &protocol.InventoryInfo{
		TakenAt:   time.Now().UTC().Format(time.RFC3339),
		Hostname:  facts.hostname,
		MachineID: facts.machineID,
	}
	// The guest agent runs everything as root; the probe says so itself
	// rather than this code assuming it.
	inv.Access = &protocol.AccessInfo{Root: facts.uid == "0", Sudo: "disabled"}
	if inv.Access.Root {
		inv.Access.Sudo = "ok"
	}
	inv.OS = detectOSFrom(facts)
	inv.OS.Arch = facts.arch

	names := probePasswd(p.sec("passwd"))
	userName := func(uid int) string {
		if n := names[uid]; n != "" {
			return n
		}
		return strconv.Itoa(uid)
	}

	// Only the parts the script was asked to read are parsed: a part that
	// was not asked has no section, and is recorded in Collected, never as
	// a section that failed.
	if o.collects("containers") {
		probeK8s(inv, p, run)
		probeContainers(inv, p, names)
		if o.collects("containers/os") {
			probeContainerFacts(inv, p, o.Packages)
		}
	}
	if o.collects("vms") {
		probeVMs(inv, p)
	}
	if o.collects("ports") {
		probePorts(inv, p, userName)
	}
	if o.collects("units") || len(o.Units) > 0 {
		dispatchUnits(inv, facts.bins["systemctl"], o.Units, func() {
			collectUnits(inv, probeUnitRunner(p, o.Units), false, true, func(uid string) string {
				n, _ := strconv.Atoi(uid)
				return names[n]
			}, o.Units)
		})
	}
	inv.Collected = o.collected()
	probePackages(inv, p, o.Packages)
	if o.Kernel {
		probeKernel(inv, p)
	}
	if o.Health {
		if !o.NoGPUs {
			probeGPUs(inv, p)
		}
		probeHealth(inv, p)
	}
	// Every area this tier read was read by the script (or, for Kubernetes,
	// by the collectors over the same agent): say so in one word.
	for i := range inv.Sources {
		s := &inv.Sources[i]
		if s.Source != "" && s.Source != shellSource {
			// What the script (or a collector over the same agent) ran.
			s.Note = joinNotes("via "+s.Source, s.Note)
		}
		s.Source = shellSource
	}
	protocol.BuildVisibility(inv)
	return inv
}

// probePasswd reads the passwd section ("<uid> <name>" lines; the first
// entry of a uid wins, as getpwuid's does).
func probePasswd(s *probeSection) map[int]string {
	names := map[int]string{}
	if s == nil {
		return names
	}
	for _, l := range s.lines {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		if uid, err := strconv.Atoi(f[0]); err == nil {
			if _, dup := names[uid]; !dup {
				names[uid] = f[1]
			}
		}
	}
	return names
}

// shellProbeCensus turns a probe reply into a census, or says why it cannot.
func shellProbeCensus(out string, o CensusOpts, run cmdRunner) (inv *protocol.InventoryInfo, err error) {
	// The reply was written by whoever is root in the guest, and this runs
	// in a per-guest goroutine of the fan-out, where an escaped panic ends
	// the process: the hypervisor's daemon and every session on it. A fault
	// in a parser the reply can reach costs this guest its census instead.
	defer recoverReply(&inv, &err)
	p, err := parseProbe(out)
	if err != nil {
		return nil, err
	}
	// The facts section always carries the uid line: without it the reply's
	// own framing tool did not work, and every empty section below would
	// read as "nothing there".
	if f := newProbeFacts(p.sec("facts")); p.sec("facts") == nil || f.uid == "" {
		return nil, fmt.Errorf("the reply has no machine facts")
	}
	return probeCensus(p, o, run), nil
}

// recoverReply turns a panic raised while a guest's reply was being parsed
// into the error of that parse, and logs it as the bug it is.
func recoverReply(inv **protocol.InventoryInfo, err *error) {
	if r := recover(); r != nil {
		log.Printf("BUG: panic while parsing a guest's probe reply (that guest is reported unread, the daemon continues): %v\n%s", r, debug.Stack())
		*inv, *err = nil, fmt.Errorf("the reply could not be parsed: a fault in hauntty's parser, logged on this host (%v)", r)
	}
}

// tierShellProbe is the default tier for a guest with no trusted hauntty in
// it: run the read-only script as root over guest-exec, parse it here.
// Nothing is written in the guest.
func (r *censusRun) tierShellProbe(g *guestReach) (*protocol.InventoryInfo, string, bool) {
	ask := g.ask(r)
	deadline := guestCensusDeadline
	if ask.Kernel {
		deadline += KernelSelfWorstCase
	}
	out, errOut, rc, truncated, err := g.sh(GuestProbeScript(ask), deadline)
	switch {
	case err != nil:
		return nil, "shell probe: " + firstLine(err.Error()), false
	case truncated:
		return nil, fmt.Sprintf("shell probe: the reply was cut at the guest reply bound (%d bytes) — not used (a partial census would read as a complete one)", protocol.MaxGuestReply), false
	}
	inv, perr := shellProbeCensus(out, ask, guestRunner(g.c, g.dom))
	if perr != nil {
		detail := perr.Error()
		if rc != 0 {
			detail += fmt.Sprintf(" (exit %d: %s)", rc, firstLine(strings.TrimSpace(errOut)))
		}
		return nil, "shell probe: " + detail, false
	}
	// A --deploy that was asked for and failed is still said, beside the
	// census this tier took instead.
	return inv, g.deployNote, true
}
