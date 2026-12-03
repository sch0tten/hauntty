package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Kernel errors as a first-class query.
//
// The per-machine half of `hauntty kernel`: what `kernel --self --json` runs
// on a host (through a session, staged when the daemon is older — ADR-0005)
// or in a guest (its own hauntty over the agent). KernelShellScript is the
// same query in POSIX sh + awk for a guest that has no hauntty new enough.
//
// Three things a single `dmesg` call gets wrong, each handled here:
//   - the ring buffer wraps: under a flood of retries dmesg holds a few
//     hundred lines of a boot the journal holds thousands of. The journal is
//     read first, and a wrapped ring is detected and reported, not hidden.
//   - a flood is one problem: lines are grouped by a normalized message
//     (PCI address → <pci>, 0x… → <hex>, digits → <n>) with count, worst
//     priority and first/last seen.
//   - not everything in the kernel log is from the kernel: any process may
//     write to /dev/kmsg. Such lines carry a syslog facility other than kern
//     (0), and are flagged userspace_injected: an "Xid 79" written that way
//     is not a GPU fault.

// kernelCmdTimeout bounds journalctl/dmesg; a journal read is slower than the
// inventory's quick probes.
const kernelCmdTimeout = 30 * time.Second

// KernelSelfWorstCase bounds one KernelSelf: dmesg, the journal count and the
// journal read, each up to kernelCmdTimeout and each retried once at most
// (under sudo -n, or without --output-fields). A caller's deadline for a
// remote `kernel --self` must exceed it.
const KernelSelfWorstCase = 6 * kernelCmdTimeout

// kernelMaxGroups caps the groups a machine reports (largest counts kept).
const kernelMaxGroups = 40

var priorityNames = []string{"emerg", "alert", "crit", "err", "warning", "notice", "info", "debug"}

var facilityNames = []string{"kern", "user", "mail", "daemon", "auth", "syslog", "lpr", "news",
	"uucp", "cron", "authpriv", "ftp", "ntp", "security", "console", "solaris-cron",
	"local0", "local1", "local2", "local3", "local4", "local5", "local6", "local7"}

// ParsePriority accepts a syslog level name ("err", "warning"…) or digit.
func ParsePriority(s string) (int, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return 3, nil
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 0 && n <= 7 {
		return n, nil
	}
	aliases := map[string]string{"error": "err", "warn": "warning", "critical": "crit", "emergency": "emerg", "panic": "emerg"}
	if a, ok := aliases[s]; ok {
		s = a
	}
	for i, n := range priorityNames {
		if n == s {
			return i, nil
		}
	}
	return 0, fmt.Errorf("priority %q: use emerg|alert|crit|err|warning|notice|info|debug or 0-7", s)
}

func priorityName(p int) string {
	if p >= 0 && p < len(priorityNames) {
		return priorityNames[p]
	}
	return strconv.Itoa(p)
}

func facilityName(f int) string {
	if f >= 0 && f < len(facilityNames) {
		return facilityNames[f]
	}
	if f < 0 {
		return "unknown"
	}
	return strconv.Itoa(f)
}

// ParseSince reads --since: "boot" (or "") is zero time; otherwise a
// duration back from now ("90m", "6h", "2d").
func ParseSince(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "boot" {
		return time.Time{}, nil
	}
	if strings.HasSuffix(s, "d") {
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && n > 0 {
			return now.Add(-time.Duration(n) * 24 * time.Hour), nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return time.Time{}, fmt.Errorf("--since %q: use boot or a duration like 30m, 6h, 2d", s)
	}
	return now.Add(-d), nil
}

var (
	pciRE   = regexp.MustCompile(`[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-7]`)
	hexRE   = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	digitRE = regexp.MustCompile(`[0-9]+`)
)

// NormalizeKernelMessage turns a message into its group key. The same three
// rules, in the same order, are in KernelShellScript's awk so a guest's
// groups mean the same thing as a host's.
func NormalizeKernelMessage(m string) string {
	m = strings.TrimSpace(strings.ReplaceAll(m, "\t", " "))
	m = pciRE.ReplaceAllString(m, "<pci>")
	m = hexRE.ReplaceAllString(m, "<hex>")
	m = digitRE.ReplaceAllString(m, "<n>")
	return clip(m, 240)
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// kernelLine is one kernel log record, whatever it was read from.
type kernelLine struct {
	prio, fac int // fac -1 = unknown
	at        time.Time
	msg       string
}

// kernelAgg groups lines into a report's Groups/Total/Injected.
type kernelAgg struct {
	groups map[string]*protocol.KernelGroup
	first  map[string]time.Time
	last   map[string]time.Time
	worst  map[string]int
	order  []string
	total  int
	inj    int
}

func newKernelAgg() *kernelAgg {
	return &kernelAgg{groups: map[string]*protocol.KernelGroup{}, first: map[string]time.Time{},
		last: map[string]time.Time{}, worst: map[string]int{}}
}

func (a *kernelAgg) add(l kernelLine) {
	a.total++
	injected := l.fac > 0
	if injected {
		a.inj++
	}
	if strings.TrimSpace(l.msg) == "" {
		l.msg = "(empty message)"
	}
	pat := NormalizeKernelMessage(l.msg)
	key := strconv.Itoa(l.fac) + "\x00" + pat
	g, ok := a.groups[key]
	if !ok {
		g = &protocol.KernelGroup{Pattern: pat, Facility: facilityName(l.fac), UserspaceInjected: injected,
			Sample: clip(strings.TrimSpace(l.msg), 300)}
		a.groups[key] = g
		a.order = append(a.order, key)
		a.worst[key] = l.prio
	}
	g.Count++
	if l.prio < a.worst[key] {
		a.worst[key] = l.prio
	}
	if !l.at.IsZero() {
		if f, ok := a.first[key]; !ok || l.at.Before(f) {
			a.first[key] = l.at
		}
		if la, ok := a.last[key]; !ok || l.at.After(la) {
			a.last[key] = l.at
		}
	}
}

// fill writes the aggregate into a report, largest groups first.
func (a *kernelAgg) fill(r *protocol.KernelReport) {
	r.Total, r.Injected = a.total, a.inj
	keys := append([]string{}, a.order...)
	sort.SliceStable(keys, func(i, j int) bool { return a.groups[keys[i]].Count > a.groups[keys[j]].Count })
	r.Groups = []protocol.KernelGroup{}
	for i, k := range keys {
		if i >= kernelMaxGroups {
			r.GroupsTruncated = len(keys) - kernelMaxGroups
			break
		}
		g := *a.groups[k]
		g.Priority = priorityName(a.worst[k])
		if t, ok := a.first[k]; ok {
			g.First = t.UTC().Format(time.RFC3339)
		}
		if t, ok := a.last[k]; ok {
			g.Last = t.UTC().Format(time.RFC3339)
		}
		r.Groups = append(r.Groups, g)
	}
}

// journalRecord is the subset of `journalctl -o json` read here. Values are
// strings; MESSAGE is an array of bytes when it is not valid UTF-8.
type journalRecord struct {
	Realtime string          `json:"__REALTIME_TIMESTAMP"`
	Priority string          `json:"PRIORITY"`
	Facility string          `json:"SYSLOG_FACILITY"`
	Message  json.RawMessage `json:"MESSAGE"`
}

// parseJournalJSON reads journalctl -o json output (one object per line).
func parseJournalJSON(out string) []kernelLine {
	var lines []kernelLine
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var rec journalRecord
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		l := kernelLine{prio: 6, fac: -1}
		if p, err := strconv.Atoi(rec.Priority); err == nil {
			l.prio = p
		}
		if f, err := strconv.Atoi(rec.Facility); err == nil {
			l.fac = f
		}
		if us, err := strconv.ParseInt(rec.Realtime, 10, 64); err == nil {
			l.at = time.UnixMicro(us)
		}
		var s string
		if json.Unmarshal(rec.Message, &s) == nil {
			l.msg = s
		} else {
			var b []byte
			var ints []int
			if json.Unmarshal(rec.Message, &ints) == nil {
				for _, x := range ints {
					if x < 0 || x > 0xff {
						x = '?' // not a byte: shown as '?', like an invalid byte below
					}
					b = append(b, byte(x))
				}
			}
			l.msg = strings.ToValidUTF8(string(b), "?")
		}
		lines = append(lines, l)
	}
	return lines
}

var dmesgRawRE = regexp.MustCompile(`^<(\d+)>\[\s*(\d+(?:\.\d+)?)\]\s?(.*)$`)

// parseDmesgRaw reads `dmesg -r` ("<N>[  ts] msg", N = facility<<3 | level).
// Continuation lines (no prefix) are not records and are skipped. Returns
// every record (any priority), with ts as seconds since boot.
func parseDmesgRaw(out string, boot time.Time) (lines []kernelLine, firstTS float64, n int) {
	firstTS = -1
	for _, raw := range strings.Split(out, "\n") {
		m := dmesgRawRE.FindStringSubmatch(raw)
		if m == nil {
			continue
		}
		code, _ := strconv.Atoi(m[1])
		ts, _ := strconv.ParseFloat(m[2], 64)
		if firstTS < 0 {
			firstTS = ts
		}
		n++
		l := kernelLine{prio: code & 7, fac: code >> 3, msg: m[3]}
		if !boot.IsZero() {
			l.at = boot.Add(time.Duration(ts * float64(time.Second)))
		}
		lines = append(lines, l)
	}
	if firstTS < 0 {
		firstTS = 0
	}
	return
}

// ringWrapped decides from the evidence whether the ring buffer lost this
// boot's beginning: its oldest record is not from boot time, or it holds far
// fewer kernel lines than the journal does for the same boot.
func ringWrapped(r *protocol.KernelRing) bool {
	if r == nil || !r.Readable {
		return false
	}
	if r.DmesgFirstS > 1.0 {
		return true
	}
	return r.JournalLines > 0 && r.DmesgLines*2 < r.JournalLines
}

// kernelRun runs one command with the kernel timeout.
var kernelRun = func(name string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), kernelCmdTimeout)
	defer cancel()
	cmd := commandContext(ctx, name, args...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

// journalNeedsPrivilege recognises journalctl telling a non-member user that
// it is only showing that user's own journal.
func journalNeedsPrivilege(stderr string) bool {
	s := strings.ToLower(stderr)
	return strings.Contains(s, "insufficient permissions") || strings.Contains(s, "not seeing messages from other users") ||
		strings.Contains(s, "no journal files were opened")
}

// runPrivileged runs name args; when the attempt looks denied (or deniedFn
// says so) and sudo -n is allowed, it runs it again under sudo -n.
func runPrivileged(useSudo bool, deniedFn func(string, string, error) bool, name string, args ...string) (string, string, string, error) {
	out, errb, err := kernelRun(name, args...)
	if !deniedFn(out, errb, err) || !useSudo {
		return out, errb, name, err
	}
	out2, errb2, err2 := kernelRun("sudo", append([]string{"-n", name}, args...)...)
	if err2 != nil {
		return out, errb, name, err
	}
	return out2, errb2, "sudo-" + name, nil
}

// bootTime is the kernel's boot instant (/proc/stat btime).
func bootTime() time.Time {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "btime ") {
			if s, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "btime ")), 10, 64); err == nil {
				return time.Unix(s, 0)
			}
		}
	}
	return time.Time{}
}

// KernelSelf takes this machine's kernel-error report in-process.
func KernelSelf(prio int, since time.Time, noSudo bool) *protocol.KernelReport {
	host, _ := os.Hostname()
	r := &protocol.KernelReport{Machine: host, Via: "self", Priority: priorityName(prio), Since: "boot", Groups: []protocol.KernelGroup{}}
	if !since.IsZero() {
		r.Since = since.UTC().Format(time.RFC3339)
	}
	useSudo := os.Geteuid() != 0 && !noSudo && sudoInstalled()
	ring := &protocol.KernelRing{}
	r.Ring = ring

	// The ring buffer is always read, for the wrap evidence, and is the
	// source when there is no journal. The journal is preferred: it keeps
	// what the ring buffer has overwritten.
	dmesgLines, dmesgSrc := kernelReadRing(ring, useSudo)
	journalOK := kernelReadJournal(r, ring, useSudo, prio, since)
	if !journalOK {
		if !ring.Readable {
			r.Source = "none"
			r.ErrorCode = "kernel_log_unreadable"
			r.Error = "neither the journal nor dmesg could be read" + orDefault(prefixed("; ", ring.Note), "")
			return r
		}
		r.Source = dmesgSrc
		agg := newKernelAgg()
		for _, l := range dmesgLines {
			if l.prio > prio || (!since.IsZero() && !l.at.IsZero() && l.at.Before(since)) {
				continue
			}
			agg.add(l)
		}
		agg.fill(r)
	}
	kernelNotes(r, ring, journalOK)
	return r
}

// kernelReadRing reads dmesg into ring and returns its lines with the source
// that answered ("dmesg" or its sudo form). An unreadable ring leaves
// ring.Readable false and says why in ring.Note.
func kernelReadRing(ring *protocol.KernelRing, useSudo bool) ([]kernelLine, string) {
	if _, err := exec.LookPath("dmesg"); err != nil {
		return nil, "dmesg"
	}
	out, errb, src, err := runPrivileged(useSudo, func(o, e string, err error) bool {
		return err != nil || strings.TrimSpace(o) == ""
	}, "dmesg", "-r")
	if err != nil {
		ring.Note = "dmesg not readable: " + firstLine(orDefault(errb, errString(err)))
		return nil, "dmesg"
	}
	ring.Readable = true
	var lines []kernelLine
	lines, ring.DmesgFirstS, ring.DmesgLines = parseDmesgRaw(out, bootTime())
	return lines, src
}

// kernelReadJournal fills r from the journal of this boot and reports whether
// it did. It counts the boot's kernel lines first (ring.JournalLines), then
// reads the ones at or above prio.
//
// The count runs without -q: -q also silences journalctl's warning that a
// user outside the journal's group sees only its own entries, and that
// warning is the signal that sudo -n is needed.
func kernelReadJournal(r *protocol.KernelReport, ring *protocol.KernelRing, useSudo bool, prio int, since time.Time) bool {
	if _, err := exec.LookPath("journalctl"); err != nil {
		return false
	}
	denied := func(o, e string, err error) bool { return journalNeedsPrivilege(e) }
	cnt, cerrb, csrc, cerr := runPrivileged(useSudo, denied, "journalctl", "-k", "-b", "--no-pager", "-o", "cat")
	if cerr != nil || journalNeedsPrivilege(cerrb) {
		r.Notes = append(r.Notes, "journal unreadable: "+firstLine(orDefault(cerrb, errString(cerr))))
		return false
	}
	for _, l := range strings.Split(cnt, "\n") {
		if l != "" && !strings.HasPrefix(l, "-- ") {
			ring.JournalLines++
		}
	}
	if ring.JournalLines == 0 {
		return false
	}
	viaSudo := csrc == "sudo-journalctl"
	args := func(fields bool) []string {
		a := []string{"-k", "-b", "-q", "--no-pager", "-p", strconv.Itoa(prio), "-o", "json"}
		if fields {
			a = append(a, "--output-fields=PRIORITY,SYSLOG_FACILITY,MESSAGE")
		}
		if !since.IsZero() {
			a = append(a, "--since=@"+strconv.FormatInt(since.Unix(), 10))
		}
		if viaSudo {
			a = append([]string{"-n", "journalctl"}, a...)
		}
		return a
	}
	name := "journalctl"
	if viaSudo {
		name = "sudo"
	}
	out, errb, err := kernelRun(name, args(true)...)
	if err != nil && strings.Contains(errb, "output-fields") {
		// systemd < 236: no --output-fields; full records parse the same.
		out, errb, err = kernelRun(name, args(false)...)
	}
	if err != nil {
		r.Notes = append(r.Notes, "journal unreadable: "+firstLine(orDefault(errb, errString(err))))
		return false
	}
	r.Source = strings.TrimSuffix(csrc, "ctl")
	agg := newKernelAgg()
	for _, l := range parseJournalJSON(out) {
		agg.add(l)
	}
	agg.fill(r)
	return true
}

// kernelNotes adds what a reader has to know about the counts: whether the
// ring buffer wrapped (and so whether they are complete), and how many lines
// were not written by the kernel.
func kernelNotes(r *protocol.KernelReport, ring *protocol.KernelRing, journalOK bool) {
	r.RingWrapped = ringWrapped(ring)
	if r.RingWrapped {
		note := fmt.Sprintf("ring buffer wrapped: dmesg holds %d line(s) from %.0fs after boot", ring.DmesgLines, ring.DmesgFirstS)
		if ring.JournalLines > 0 {
			note += fmt.Sprintf(", the journal %d", ring.JournalLines)
		}
		if journalOK {
			note += " — counts here come from the journal and are complete"
		} else {
			note += " — counts are a lower bound (no journal)"
		}
		r.Notes = append(r.Notes, note)
	}
	if r.Injected > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf("%d line(s) were written to /dev/kmsg by a process (syslog facility not kern): flagged userspace_injected, not kernel events", r.Injected))
	}
}

func prefixed(p, s string) string {
	if s == "" {
		return ""
	}
	return p + s
}

// KernelShellScript is the kernel query in POSIX sh + awk, for a guest whose
// hauntty is missing or predates `kernel --self` (it runs as root over the
// guest agent). It prints:
//
//	R <journal_lines> <dmesg_lines> <dmesg_first_s> <dmesg_readable 0|1>
//	S journal|dmesg|none
//	T <total> <injected>          (only when the read succeeded)
//	F <reason>                    (instead, when it did not: the journal export
//	                               or the dmesg read failed, or awk did — never
//	                               a clean "T 0 0")
//	G <count>\t<worst prio>\t<facility>\t<first us>\t<last us>\t<pattern>\t<sample>   (≤ kernelMaxGroups, largest first)
//
// The awk normalization is NormalizeKernelMessage's three rules in the same
// order. Intervals ({4}) are spelled out: mawk does not support them.
func KernelShellScript(prio int, since time.Time) string {
	sinceS := int64(0)
	if !since.IsZero() {
		sinceS = since.Unix()
	}
	hx := "[0-9a-fA-F]"
	pci := hx + hx + hx + hx + ":" + hx + hx + ":" + hx + hx + `\.[0-7]`
	awkAgg := `
function norm(m,  k) { k = m; gsub(/\t/, " ", k); gsub(/` + pci + `/, "<pci>", k); gsub(/0x[0-9a-fA-F]+/, "<hex>", k); gsub(/[0-9]+/, "<n>", k); return substr(k, 1, 240) }
function add(p, f, t, m,  key) {
  if (p == "") p = 6
  if (f == "") f = -1
  tot++; if (f + 0 > 0) inj++
  gsub(/\t/, " ", m); if (m ~ /^ *$/) m = "(empty message)"
  key = f "\t" norm(m)
  if (!(key in cnt)) { cnt[key] = 0; worst[key] = p; first[key] = t; last[key] = t; samp[key] = substr(m, 1, 300) }
  cnt[key]++
  if (p + 0 < worst[key] + 0) worst[key] = p
  if (t != "" && (first[key] == "" || t + 0 < first[key] + 0)) first[key] = t
  if (t != "" && (last[key] == "" || t + 0 > last[key] + 0)) last[key] = t
}
END {
  if (failed) { print "F " failed; exit 0 }
  printf "T %d %d\n", tot, inj
  for (k in cnt) { split(k, kk, "\t"); printf "G %d\t%s\t%s\t%s\t%s\t%s\t%s\n", cnt[k], worst[k], kk[1], first[k], last[k], substr(k, length(kk[1]) + 2), samp[k] }
}`
	return fmt.Sprintf(`P=%d; S=%d; JC=0; DR=0; DC=0; DF=0
if command -v dmesg >/dev/null 2>&1 && dmesg -r >/dev/null 2>&1; then
  DR=1; DC=$(dmesg -r 2>/dev/null | grep -c '^<')
  DF=$(dmesg -r 2>/dev/null | sed -n 's/^<[0-9]*>\[ *\([0-9.]*\)\].*/\1/p' | head -n 1)
fi
if command -v journalctl >/dev/null 2>&1; then JC=$(journalctl -k -b -q --no-pager -o cat 2>/dev/null | wc -l); fi
echo "R ${JC:-0} ${DC:-0} ${DF:-0} $DR"
if [ "${JC:-0}" -gt 0 ]; then
  echo "S journal"
  SA=""; [ "$S" -gt 0 ] && SA="--since=@$S"
  OUT=$( { journalctl -k -b -q --no-pager -p "$P" $SA -o export --output-fields=PRIORITY,SYSLOG_FACILITY,MESSAGE 2>/dev/null || journalctl -k -b -q --no-pager -p "$P" $SA -o export 2>/dev/null || printf '\n__HAUNTTY_READ_FAILED__\n\n'; } | awk 'BEGIN { RS = ""; FS = "\n" }
{ p = ""; f = ""; t = ""; m = ""
  for (i = 1; i <= NF; i++) {
    if ($i == "__HAUNTTY_READ_FAILED__") { failed = "journalctl -o export failed"; next }
    if (substr($i, 1, 9) == "PRIORITY=") p = substr($i, 10)
    else if (substr($i, 1, 16) == "SYSLOG_FACILITY=") f = substr($i, 17)
    else if (substr($i, 1, 21) == "__REALTIME_TIMESTAMP=") t = substr($i, 22)
    else if (substr($i, 1, 8) == "MESSAGE=") m = substr($i, 9)
    else if ($i == "MESSAGE") m = "(binary message)"
  }
  # A binary MESSAGE can hold a blank line (or its length bytes a newline),
  # splitting one entry into paragraphs: only the part carrying PRIORITY is
  # an entry, the fragments are not lines.
  if (p == "") next
  add(p, f, t, m) }
%s'); AR=$?
elif [ "$DR" = 1 ]; then
  echo "S dmesg"
  BT=$(awk '/^btime/ { print $2 }' /proc/stat 2>/dev/null)
  OUT=$( { dmesg -r 2>/dev/null || printf '\n__HAUNTTY_READ_FAILED__\n'; } | awk -v P="$P" -v S="$S" -v BT="${BT:-0}" '
$0 == "__HAUNTTY_READ_FAILED__" { failed = "dmesg -r failed"; next }
/^<[0-9]+>/ { c = substr($0, 2, index($0, ">") - 2) + 0; l = c %% 8; fa = int(c / 8)
  rest = substr($0, index($0, ">") + 1); ts = 0
  if (substr(rest, 1, 1) == "[") { e = index(rest, "]"); ts = substr(rest, 2, e - 2) + 0; rest = substr(rest, e + 1); sub(/^ /, "", rest) }
  if (l > P) next
  at = BT + ts; if (S > 0 && at < S) next
  add(l, fa, sprintf("%%.0f", at * 1000000), rest) }
%s'); AR=$?
else
  echo "S none"; exit 0
fi
[ "$AR" = 0 ] || echo "F awk exited $AR"
printf '%%s\n' "$OUT" | grep '^[TF] '
printf '%%s\n' "$OUT" | grep '^G ' | sort -k2,2nr | head -n %d
`, prio, sinceS, awkAgg, awkAgg, kernelMaxGroups)
}

// ParseKernelShell turns KernelShellScript's output into a report.
func ParseKernelShell(out string, prio int, since time.Time) (*protocol.KernelReport, error) {
	r := &protocol.KernelReport{Priority: priorityName(prio), Since: "boot", Groups: []protocol.KernelGroup{}}
	if !since.IsZero() {
		r.Since = since.UTC().Format(time.RFC3339)
	}
	ring := &protocol.KernelRing{}
	sawR, sawT := false, false
	var failed []string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "R "):
			f := strings.Fields(line)
			if len(f) >= 5 {
				ring.JournalLines, _ = strconv.Atoi(f[1])
				ring.DmesgLines, _ = strconv.Atoi(f[2])
				ring.DmesgFirstS, _ = strconv.ParseFloat(f[3], 64)
				ring.Readable = f[4] == "1"
				sawR = true
			}
		case strings.HasPrefix(line, "S "):
			r.Source = strings.TrimSpace(line[2:]) + "-shell"
		case strings.HasPrefix(line, "T "):
			f := strings.Fields(line)
			if len(f) >= 3 {
				var e1, e2 error
				r.Total, e1 = strconv.Atoi(f[1])
				r.Injected, e2 = strconv.Atoi(f[2])
				sawT = e1 == nil && e2 == nil
			}
		case strings.HasPrefix(line, "F "):
			failed = append(failed, strings.TrimSpace(line[2:]))
		case strings.HasPrefix(line, "G "):
			f := strings.SplitN(line[2:], "\t", 7)
			if len(f) < 7 {
				continue
			}
			count, _ := strconv.Atoi(f[0])
			p, _ := strconv.Atoi(f[1])
			fac, err := strconv.Atoi(f[2])
			if err != nil {
				fac = -1
			}
			g := protocol.KernelGroup{Pattern: f[5], Count: count, Priority: priorityName(p),
				Facility: facilityName(fac), UserspaceInjected: fac > 0, Sample: f[6]}
			if us, err := strconv.ParseInt(f[3], 10, 64); err == nil && us > 0 {
				g.First = time.UnixMicro(us).UTC().Format(time.RFC3339)
			}
			if us, err := strconv.ParseInt(f[4], 10, 64); err == nil && us > 0 {
				g.Last = time.UnixMicro(us).UTC().Format(time.RFC3339)
			}
			r.Groups = append(r.Groups, g)
		}
	}
	if !sawR {
		return nil, fmt.Errorf("unexpected output from the kernel shell query: %s", firstLine(out))
	}
	sort.SliceStable(r.Groups, func(i, j int) bool { return r.Groups[i].Count > r.Groups[j].Count })
	r.Ring = ring
	if r.Source == "none-shell" {
		r.Source = "none"
		r.ErrorCode = "kernel_log_unreadable"
		r.Error = "neither the journal nor dmesg could be read"
		return r, nil
	}
	// A read that failed is never "clean": no verdict line, or an explicit
	// failure, makes the machine unreachable (blind), not 0 errors.
	if len(failed) > 0 || !sawT {
		why := strings.Join(failed, "; ")
		if why == "" {
			why = "the query printed no total (its pipeline did not finish)"
		}
		r.ErrorCode = "kernel_query_failed"
		r.Error = "the kernel log could not be read in the guest shell: " + why
		r.Total, r.Injected, r.Groups = 0, 0, []protocol.KernelGroup{}
		return r, nil
	}
	shown := 0
	for _, g := range r.Groups {
		shown += g.Count
	}
	r.RingWrapped = ringWrapped(ring)
	if r.RingWrapped {
		note := fmt.Sprintf("ring buffer wrapped: dmesg holds %d line(s) from %.0fs after boot, the journal %d", ring.DmesgLines, ring.DmesgFirstS, ring.JournalLines)
		if r.Source == "dmesg-shell" {
			note += " — counts are a lower bound (no journal)"
		}
		r.Notes = append(r.Notes, note)
	}
	if shown < r.Total && len(r.Groups) >= kernelMaxGroups {
		r.Notes = append(r.Notes, fmt.Sprintf("only the %d largest groups are listed", kernelMaxGroups))
	}
	if r.Injected > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf("%d line(s) were written to /dev/kmsg by a process (syslog facility not kern): flagged userspace_injected, not kernel events", r.Injected))
	}
	return r, nil
}
