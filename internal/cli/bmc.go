package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/sch0tten/hauntty/internal/redfish"
)

// hauntty bmc: a physical server's hardware and firmware inventory, read
// from its BMC over Redfish. GET only (package redfish); nothing on the BMC
// or the server is changed, nothing is deployed on it. The reading runs in
// this process, or, with -s, on that session's host as a staged run of this
// build (`bmc --self --json`), the credentials travelling as the command's
// stdin payload, which is never recorded (ADR-0005's staged shape: no wire
// op, no daemon restart).

// bmcParallel is how many BMCs are read at once. Each BMC is read one
// request at a time.
const bmcParallel = 4

type bmcOptions struct {
	session      string
	stdinFile    string
	json         bool
	all          bool
	self         bool
	insecure     bool
	pins         []string
	caFile       string
	maxResources int
	timeout      time.Duration
	output       string
	noSave       bool
}

// bmcFleet is the --json document of a call from the client.
type bmcFleet struct {
	BMCs    []*redfish.Report `json:"bmcs"`
	Summary bmcSummary        `json:"summary"`
}

type bmcSummary struct {
	BMCs       int `json:"bmcs"`
	Complete   int `json:"complete"`
	Incomplete int `json:"incomplete"` // read, with blind spots
	Failed     int `json:"failed"`     // not read at all (error_code)
}

func newBMCCmd(o *bmcOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bmc <address>...",
		Short: "A physical server's hardware and firmware inventory from its BMC (Redfish, read-only)",
		Long: `Read a server's baseboard management controller over Redfish and report
the server's inventory: the system, chassis and BMC identity (manufacturer,
model, serial, UUID), processors, every memory slot (populated or absent),
storage controllers and drives, PCIe slots, devices and functions, network
adapters and interfaces, power supplies, fans, temperatures, voltages and
sensors, secure boot and its certificates, the BMC's accounts and network
protocols, BIOS settings (current, and pending ones staged for the next
boot), log services with their entry counts, and every firmware version the
BMC reports (the firmware inventory, the BIOS, the BMC, drives, NICs, PCIe
devices, microcode).

Read-only by construction: only GET is ever sent (the transport refuses any
other method), no Redfish session is created, no action is requested. The
BMC is read one request at a time.

<address> is a host, host:port or https://host[:port]; http:// is refused.

Credentials: --stdin-file F, one line user:password (- reads stdin). Never on
the command line, never in the output. Without them only what the BMC serves
anonymously is read.

TLS: the certificate must chain to the system's roots and name the address,
or match a --pin sha256:<hex> (most BMCs are self-signed: the error names the
fingerprint the BMC presented, to pin after checking it), or --ca-file adds
roots. --insecure checks nothing and says so in the report.

Where it runs: in this process by default; with -s <session>, on that
session's host (a BMC network only some hosts reach), as a staged run of
this build, the credentials on the command's stdin (never recorded).

Every resource that could not be read is a blind spot (denied, absent,
error, truncated); exit 1 when a BMC was not read whole. A vendor (OEM)
resource the account may not read is a blind spot and a warning, and does
not make the read incomplete.`,
		Example: `  hauntty bmc 192.0.2.16 --stdin-file ~/.bmc-node01 --pin sha256:3f…
  printf '%s:%s\n' "$BMC_USER" "$BMC_PASS" | hauntty bmc 192.0.2.16 --stdin-file - --insecure
  hauntty bmc 192.0.2.16 -s node02 --stdin-file F --pin sha256:3f…   # read from node02's network
  hauntty bmc 192.0.2.16 --stdin-file F --pin sha256:3f… --json --all # every resource the BMC served`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBMC(o, args)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&o.session, "session", "s", "", "Read from this session's host (a staged run of this build), not from this machine")
	f.StringVar(&o.stdinFile, "stdin-file", "", "The BMC account: a file whose first line is user:password (- = stdin). Never recorded, never printed")
	f.BoolVar(&o.json, "json", false, "One JSON object (for agents): {bmcs: [report…], summary}; with --self, the one report")
	f.BoolVar(&o.all, "all", false, "Also every resource body the BMC served, by path, and the members of log-entry collections (with --json)")
	f.BoolVar(&o.self, "self", false, "Read from this machine, in this process, and print the one report (what a staged run runs)")
	f.BoolVar(&o.insecure, "insecure", false, "Do not verify the BMC's certificate (the report says tls=unverified); prefer --pin")
	f.StringArrayVar(&o.pins, "pin", nil, "Accept exactly the certificate whose DER has this SHA-256 (sha256:<hex>); repeatable")
	f.StringVar(&o.caFile, "ca-file", "", "PEM roots to verify the BMC's certificate with, beside the system's (not with -s)")
	f.IntVar(&o.maxResources, "max-resources", redfish.DefaultMaxResources, "Read at most this many resources per BMC")
	f.VarP(newSecondsDuration(&o.timeout, 0), "timeout", "t", "Per-BMC deadline (default 5m); duration or bare seconds")
	f.StringVarP(&o.output, "output", "o", "", "Write the report (text, or JSON with --json) to this file, mode 0600, and print one summary line per BMC")
	f.BoolVar(&o.noSave, "no-save", false, "Do not keep the report in ~/.hauntty/bmc/ (where hauntty ask finds it to join to the host)")
	return cmd
}

var bmcCmd = newBMCCmd(&bmcOptions{})

func init() { rootCmd.AddCommand(bmcCmd) }

func runBMC(o *bmcOptions, addrs []string) error {
	usage := func(msg string) error { return &codedError{Code: "usage", Msg: msg} }
	if o.self && o.session != "" {
		return usage("--self reads from this machine; -s reads from a session's host: give one")
	}
	if o.session != "" && o.caFile != "" {
		return usage("--ca-file names a file on this machine and cannot travel to a staged run: use --pin with -s")
	}
	if o.insecure && len(o.pins) > 0 {
		return usage("--pin verifies the certificate and --insecure does not: give one")
	}
	if o.maxResources < 1 {
		return usage("--max-resources must be at least 1")
	}
	for _, p := range o.pins {
		if _, err := redfish.NormalizePin(p); err != nil {
			return usage(err.Error())
		}
	}
	// Here, before anything runs: a staged run puts the address on a command
	// line the host records, so one with a user-info part must never get
	// that far.
	for _, a := range addrs {
		if _, err := redfish.ParseEndpoint(a); err != nil {
			return usage(err.Error())
		}
	}
	creds, err := bmcCredentials(o.stdinFile)
	if err != nil {
		return &codedError{Code: "bmc_credentials", Msg: err.Error(), Hint: "one line user:password in the file; - reads stdin"}
	}
	timeout := o.timeout
	if timeout <= 0 {
		timeout = redfish.DefaultCallTimeout
	}
	reports := make([]*redfish.Report, len(addrs))
	parallel := bmcParallel
	if o.session != "" {
		// One session runs one command at a time (if_busy=fail): a second
		// staged run beside the first would be refused session_busy.
		parallel = 1
	}
	var (
		wg  sync.WaitGroup
		sem = make(chan struct{}, parallel)
	)
	var read func(addr string) *redfish.Report
	if o.session != "" {
		t, err := resolveBMCVantage(o.session)
		if err != nil {
			return err
		}
		read = func(addr string) *redfish.Report { return bmcStaged(o, t, addr, creds, timeout) }
	} else {
		read = func(addr string) *redfish.Report { return bmcLocal(o, addr, creds, timeout) }
	}
	for i, a := range addrs {
		wg.Add(1)
		go func(i int, a string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			reports[i] = read(a)
		}(i, a)
	}
	wg.Wait()

	// Kept for hauntty ask (ADR-0016): on this machine only, so a staged
	// half (--self, on the vantage host) never saves; its client does.
	if !o.self && !o.noSave {
		now := time.Now()
		for _, r := range reports {
			if p, err := saveBMCReport(r, now); err != nil {
				fmt.Fprintf(os.Stderr, "hauntty: warning: the report of %s was not saved: %s\n", shown(r.BMC), shown(err.Error()))
			} else if p != "" {
				fmt.Fprintf(os.Stderr, "# bmc report saved: %s\n", shown(p))
			}
			now = now.Add(time.Millisecond) // two addresses of one BMC never share a name
		}
	}

	if o.output != "" {
		if err := writeBMCFile(o, reports); err != nil {
			return &codedError{Code: "bmc_output", Msg: err.Error()}
		}
		for _, r := range reports {
			fmt.Println(bmcSummaryLine(r, o.output))
		}
	} else if o.self {
		// The staged protocol: exactly one report per run.
		for _, r := range reports {
			if o.json {
				printJSON(r)
			} else {
				printBMCText(os.Stdout, r)
			}
		}
	} else {
		f := bmcFleet{BMCs: reports, Summary: summarizeBMCs(reports)}
		if o.json {
			printJSON(f)
		} else {
			for i, r := range reports {
				if i > 0 {
					fmt.Println()
				}
				printBMCText(os.Stdout, r)
			}
		}
	}
	for _, r := range reports {
		printWarningsStderr(r.Warnings)
	}
	if o.self && o.json {
		// The staged protocol: the report carries the verdict (complete,
		// error_code), and a staged run that exits non-zero has its output
		// dropped as a failure of the run.
		return nil
	}
	for _, r := range reports {
		if r.ErrorCode != "" || !r.Complete {
			return &ExitError{Code: 1, Silent: true}
		}
	}
	return nil
}

// writeBMCFile writes the report to -o, readable by the caller only: it
// holds serial numbers, MAC addresses and the BMC's account names.
func writeBMCFile(o *bmcOptions, reports []*redfish.Report) error {
	f, err := os.OpenFile(o.output, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	switch {
	case o.json && o.self && len(reports) == 1:
		err = writeJSON(f, reports[0], true)
	case o.json:
		err = writeJSON(f, bmcFleet{BMCs: reports, Summary: summarizeBMCs(reports)}, true)
	default:
		for i, r := range reports {
			if i > 0 {
				fmt.Fprintln(f)
			}
			printBMCText(f, r)
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// bmcSummaryLine is what -o prints per BMC.
func bmcSummaryLine(r *redfish.Report, path string) string {
	r = shownCopy(r)
	if r.ErrorCode != "" {
		return fmt.Sprintf("bmc %s  error %s: %s", r.BMC, r.ErrorCode, r.Error)
	}
	verdict := "complete"
	if n := oemDenied(r); r.Complete && n > 0 {
		verdict = fmt.Sprintf("complete, %d vendor resources unreadable", n)
	}
	if !r.Complete {
		verdict = fmt.Sprintf("incomplete (%d blind spots)", len(r.Sources.BlindSpots))
	}
	return fmt.Sprintf("bmc %s  %d parts, %d firmware rows, %d resources read, %s  -> %s", r.BMC,
		len(r.Parts), len(r.Firmware), r.Sources.Read, verdict, shown(path))
}

// oemDenied counts the vendor resources the account could not read.
func oemDenied(r *redfish.Report) int {
	n := 0
	for _, b := range r.Sources.BlindSpots {
		if b.OEM && b.Status == "denied" {
			n++
		}
	}
	return n
}

// bmcCredentials reads --stdin-file. A file others can read is used, with a
// warning: the account is the BMC's administrator more often than not.
func bmcCredentials(path string) (redfish.Credentials, error) {
	if path == "" {
		return redfish.Credentials{}, nil
	}
	var r io.Reader
	if path == "-" {
		r = os.Stdin
	} else {
		f, err := os.Open(path)
		if err != nil {
			return redfish.Credentials{}, fmt.Errorf("--stdin-file: %w", err)
		}
		defer f.Close()
		if st, err := f.Stat(); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o077 != 0 {
			fmt.Fprintf(os.Stderr, "hauntty: warning: %s is readable by others (mode %o): it holds a BMC account\n", shown(path), st.Mode().Perm())
		}
		r = f
	}
	return redfish.ParseCredentials(r)
}

func bmcRequest(o *bmcOptions, addr string, creds redfish.Credentials) redfish.Request {
	return redfish.Request{
		Address: addr,
		Options: redfish.Options{Creds: creds, Pins: o.pins, CAFile: o.caFile, Insecure: o.insecure},
		Limits:  redfish.Limits{MaxResources: o.maxResources, AllLogs: o.all},
		All:     o.all,
		Via:     "client",
	}
}

// bmcLocal reads a BMC in this process.
func bmcLocal(o *bmcOptions, addr string, creds redfish.Credentials, timeout time.Duration) *redfish.Report {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return redfish.Inventory(ctx, bmcRequest(o, addr, creds))
}

// resolveBMCVantage resolves -s to the one session whose host reads.
func resolveBMCVantage(ref string) (eachTarget, error) {
	all, st, stErr := liveSessionsAndRecord()
	ts, err := resolveEachRefs([]string{ref}, all, st, stErr)
	if err != nil {
		return eachTarget{}, err
	}
	if len(ts) != 1 {
		return eachTarget{}, &codedError{Code: "no_session_ref", Msg: fmt.Sprintf("-s %s names %d sessions; name one", ref, len(ts)), Hint: "hauntty list"}
	}
	if ts[0].Err != nil {
		return eachTarget{}, &codedError{Code: ts[0].Err.ErrorCode, Msg: ts[0].Err.Error, Hint: "hauntty list"}
	}
	return ts[0], nil
}

// bmcSelfArgs is the staged run's command line. The credentials are not on
// it: they are the command's stdin.
func bmcSelfArgs(o *bmcOptions, addr string, timeout time.Duration, withCreds bool) string {
	a := "bmc --self --json " + shellQuote(addr) + intArg("max-resources", o.maxResources) +
		" -t " + strconv.Itoa(max(1, int(math.Ceil(timeout.Seconds()))))
	if withCreds {
		a += " --stdin-file -"
	}
	for _, p := range o.pins {
		a += " --pin " + shellQuote(p)
	}
	if o.insecure {
		a += " --insecure"
	}
	if o.all {
		a += " --all"
	}
	return a
}

// bmcStaged reads a BMC from a session's host: this build, staged there.
func bmcStaged(o *bmcOptions, t eachTarget, addr string, creds redfish.Credentials, timeout time.Duration) *redfish.Report {
	vantage := targetHost(t.Info, t.Ref)
	var stdin []byte
	if !creds.IsZero() {
		stdin = []byte(creds.User + ":" + creds.Password + "\n")
	}
	// The session's budget covers staging the binary as well as the read.
	out, info, _, err := runStagedAttemptsInput(t.Sock, t.Info.SID, bmcSelfArgs(o, addr, timeout, stdin != nil), stdin, timeout+time.Minute)
	fail := func(code, msg string) *redfish.Report {
		return &redfish.Report{Schema: redfish.Schema, BMC: addr, Via: "staged-binary", Vantage: vantage,
			Parts: []redfish.Part{}, Firmware: []redfish.Firmware{}, Counts: []redfish.Count{},
			Sources: redfish.Sources{BlindSpots: []redfish.BlindSpot{}}, ErrorCode: code, Error: msg}
	}
	if err != nil {
		// A staged run whose binary exited 1 still printed its report: an
		// incomplete read is a report, not a failure of the run.
		if r, ok := parseBMCReport(out); ok {
			r.Via, r.Vantage = "staged-binary", vantage
			return r
		}
		code := "bmc_staged_failed"
		var ce *codedError
		if errors.As(err, &ce) {
			code = ce.Code
		}
		return fail(code, err.Error())
	}
	r, ok := parseBMCReport(out)
	if !ok {
		return fail("bmc_staged_failed", "the staged run's output is not a bmc report")
	}
	r.Via, r.Vantage = "staged-binary", vantage
	_ = info
	return r
}

func parseBMCReport(out string) (*redfish.Report, bool) {
	out = strings.TrimSpace(out)
	if i := strings.IndexByte(out, '{'); i > 0 {
		out = out[i:]
	}
	var r redfish.Report
	if out == "" || json.Unmarshal([]byte(out), &r) != nil || r.Schema != redfish.Schema {
		return nil, false
	}
	if r.Parts == nil {
		r.Parts = []redfish.Part{}
	}
	return &r, true
}

func summarizeBMCs(rs []*redfish.Report) bmcSummary {
	s := bmcSummary{BMCs: len(rs)}
	for _, r := range rs {
		switch {
		case r.ErrorCode != "":
			s.Failed++
		case r.Complete:
			s.Complete++
		default:
			s.Incomplete++
		}
	}
	return s
}

// ---- text ----

// bmcGrouped are the kinds printed as one line of name=reading pairs.
var bmcGrouped = map[string]string{"fan": "fans", "temperature": "temperatures", "voltage": "voltages", "sensor": "sensors"}

// printBMCText prints one report. Every string the BMC served goes through
// : text from a BMC is untrusted, like text from a daemon.
func printBMCText(w io.Writer, r *redfish.Report) {
	// Every string, at any depth: what the BMC served, and with -s every
	// field of a report another host produced. bmcPartLine and bmcReading
	// print parts of this copy only.
	r = shownCopy(r)
	via := ""
	if r.Vantage != "" {
		via = " via " + r.Vantage
	}
	if r.ErrorCode != "" {
		fmt.Fprintf(w, "bmc %s%s  error %s: %s\n", r.BMC, via, r.ErrorCode, r.Error)
		if r.Hint != "" {
			fmt.Fprintf(w, "hint: %s\n", r.Hint)
		}
		return
	}
	svc := strings.TrimSpace(strings.Join([]string{r.Service.Product, r.Service.Vendor}, " / "))
	fmt.Fprintf(w, "bmc %s%s  %s, Redfish %s  tls=%s %s  auth=%s\n", r.BMC, via, strings.Trim(svc, " /"),
		r.Service.RedfishVersion, r.TLS.Mode, r.TLS.Fingerprint, r.Auth)
	verdict := "complete"
	if n := oemDenied(r); r.Complete && n > 0 {
		verdict = fmt.Sprintf("complete (%d vendor resources unreadable: see the warning)", n)
	}
	if !r.Complete {
		verdict = fmt.Sprintf("INCOMPLETE: %d blind spots", len(r.Sources.BlindSpots))
		if r.Sources.Budget != "" {
			verdict += fmt.Sprintf(", %s budget ran out with %d paths unread", r.Sources.Budget, r.Sources.Unvisited)
		}
	}
	var counts []string
	for _, c := range r.Counts {
		counts = append(counts, fmt.Sprintf("%s=%d", c.Kind, c.N))
	}
	fmt.Fprintf(w, "read %d resources in %.1fs (%d requests); %s\n", r.Sources.Read, float64(r.DurationMS)/1000, r.Requests, verdict)
	fmt.Fprintf(w, "parts %s\n", strings.Join(counts, " "))

	groups := map[string][]string{}
	var groupOrder []string
	functions, usbPorts := 0, 0
	for _, p := range r.Parts {
		if g, ok := bmcGrouped[p.Kind]; ok {
			if _, seen := groups[g]; !seen {
				groupOrder = append(groupOrder, g)
			}
			groups[g] = append(groups[g], bmcReading(p))
			continue
		}
		if p.Kind == "pcie_function" {
			functions++ // folded into their device's ids=; every one is in --json
			continue
		}
		if p.Kind == "usb_port" {
			usbPorts++
			continue
		}
		fmt.Fprintln(w, bmcPartLine(p))
	}
	for _, g := range groupOrder {
		fmt.Fprintf(w, "%-18s %s\n", g, strings.Join(groups[g], " "))
	}
	if functions > 0 {
		fmt.Fprintf(w, "%-18s %d (folded into each pcie_device's ids=; listed in --json)\n", "pcie_functions", functions)
	}
	if usbPorts > 0 {
		fmt.Fprintf(w, "%-18s %d (listed in --json)\n", "usb_ports", usbPorts)
	}
	for _, f := range r.Firmware {
		extra := f.Source
		if f.Updateable != nil && *f.Updateable {
			extra += ", updateable"
		}
		if f.ReleaseAt != "" {
			extra += ", released " + f.ReleaseAt
		}
		fmt.Fprintf(w, "%-18s %s  %s  (%s)\n", "firmware", f.Component, f.Version, extra)
	}
	for _, b := range r.BIOS {
		line := fmt.Sprintf("%-18s %s  %d attributes", "bios_settings", b.Path, len(b.Attributes))
		if b.Registry != "" {
			line += " (registry " + b.Registry + ")"
		}
		if len(b.Pending) > 0 {
			keys := make([]string, 0, len(b.Pending))
			for k := range b.Pending {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var kv []string
			for i, k := range keys {
				if i == 12 {
					kv = append(kv, fmt.Sprintf("… %d more in --json", len(keys)-12))
					break
				}
				kv = append(kv, k+"="+shown(fmt.Sprint(b.Pending[k]))) // an `any` holds strings shownCopy cannot reach
			}
			line += fmt.Sprintf("; %d pending for the next boot: %s", len(b.Pending), strings.Join(kv, " "))
		} else {
			line += "; none pending"
		}
		fmt.Fprintln(w, line)
	}
	for _, l := range r.Logs {
		line := fmt.Sprintf("%-18s %s", "log", firstNonEmpty(l.Name, l.Path))
		if l.Type != "" {
			line += " (" + l.Type + ")"
		}
		if l.Entries != nil {
			line += fmt.Sprintf("  %d entries", *l.Entries)
			if l.MaxRecords != nil {
				line += fmt.Sprintf(" of %d", *l.MaxRecords)
			}
		} else {
			line += "  entries not read"
		}
		if l.Overwrite != "" {
			line += ", " + l.Overwrite
		}
		if l.Enabled != nil && !*l.Enabled {
			line += ", disabled"
		}
		fmt.Fprintln(w, line)
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "note: %s\n", n)
	}
	for _, b := range r.Sources.BlindSpots {
		status := b.Status
		if b.OEM && b.Status == "denied" {
			status = "denied (oem, warned; not counted against complete)"
		}
		line := fmt.Sprintf("blind spot %-9s %s", status, b.Path)
		if b.HTTP != 0 {
			line += fmt.Sprintf(" (HTTP %d)", b.HTTP)
		}
		if b.Error != "" {
			line += ": " + b.Error
		}
		fmt.Fprintln(w, line)
	}
}

// bmcPartLine is one part: kind, name, identity, facts, then state and
// health when they are not the ordinary Enabled/OK.
func bmcPartLine(p redfish.Part) string {
	f := []string{fmt.Sprintf("%-18s %s", p.Kind, p.Name)}
	if p.State == "Absent" {
		return f[0] + "  absent"
	}
	if id := strings.TrimSpace(p.Manufacturer + " " + p.Model); id != "" {
		f = append(f, " "+id)
	}
	for _, kv := range [][2]string{{"sn", p.Serial}, {"pn", p.PartNumber}, {"sku", p.SKU}, {"fw", p.Firmware}} {
		if kv[1] != "" {
			f = append(f, kv[0]+"="+kv[1])
		}
	}
	keys := make([]string, 0, len(p.Facts))
	for k := range p.Facts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := p.Facts[k]
		if strings.ContainsAny(v, " \t") {
			v = `"` + v + `"` // not strconv.Quote: v is escaped already
		}
		f = append(f, k+"="+v)
	}
	if p.State != "" && p.State != "Enabled" {
		f = append(f, "state="+p.State)
	}
	if p.Health != "" && p.Health != "OK" {
		f = append(f, "HEALTH="+p.Health)
	}
	if len(p.Blank) > 0 {
		f = append(f, "blank="+strings.Join(p.Blank, ","))
	}
	return strings.Join(f, " ")
}

// bmcReading is name=value for a fan, a temperature, a voltage or a sensor.
func bmcReading(p redfish.Part) string {
	name := strings.ReplaceAll(p.Name, " ", "_")
	if p.State == "Absent" {
		return name + "=absent"
	}
	var v string
	switch p.Kind {
	case "temperature":
		v = p.Facts["reading_c"] + "C"
	case "voltage":
		v = p.Facts["reading_v"] + "V"
	default:
		v = p.Facts["reading"] + strings.ToLower(p.Facts["units"])
	}
	if p.Facts["reading"] == "" && p.Facts["reading_c"] == "" && p.Facts["reading_v"] == "" {
		v = "no-reading"
	}
	if p.Health != "" && p.Health != "OK" {
		v += "!" + p.Health
	}
	return name + "=" + v
}
