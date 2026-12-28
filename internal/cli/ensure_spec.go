package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sch0tten/hauntty/internal/census"
)

// A change stated as the state wanted.
//
// An ensureSpec is what `hauntty ensure` converges machines to: how to tell
// that a machine is already there (check, and the files it must hold), what
// moves it there (files written whole, an apply command), what must pass
// before anything reloads (validate), what proves it after (verify, the
// persistence checks), and how to take it back (undo: derived for the files,
// stated for the command). A recipe (ensure_recipes.go) is a spec made from
// parameters, the CLI flags are a spec of four commands, and a spec file is
// one written by hand: there is one execution path.
//
// The file form is line-oriented and strict, so that it is validated with a
// line number before anything connects:
//
//	hauntty change 1
//	name      syslog-remote
//	intent    forward every syslog message to 192.0.2.4
//	for       pkg rsyslog
//	file      /etc/rsyslog.d/90-hauntty-remote.conf mode=0644 <<END
//	*.* @@192.0.2.4:514
//	END
//	validate  rsyslogd -N1
//	reload    systemctl restart rsyslog
//	verify    systemctl is-active --quiet rsyslog
//	persist   file /etc/rsyslog.d/90-hauntty-remote.conf
//	not-shown that 192.0.2.4 receives the messages
//
// Any value may be a block instead: `<<TAG` ends the key's line, and the
// lines up to one that is exactly TAG are the value.

// specHeader is the first line of a spec file: the format and its version.
const specHeader = "hauntty change 1"

// Bounds of a spec: everything it holds travels to every machine of a
// roll-out and is kept with the caller's records.
const (
	specMaxFiles      = 8
	specMaxFileBytes  = 1 << 20 // one file written whole, and one file's previous bytes kept for undo
	specMaxCmdBytes   = 64 << 10
	specMaxBytes      = 4 << 20
	specMaxPersist    = 8
	specStepDefault   = 2 * time.Minute
	specStepMax       = 30 * time.Minute
	specCannotApplyRC = 125 // a check that exits 125 says the change cannot apply on that machine (git bisect's "cannot test")
)

// ensureFile is one file a spec writes, whole, or one line it keeps present
// or absent in a file.
type ensureFile struct {
	Path string `json:"path"`
	// Mode is the mode written (0: an existing file keeps its own, a new
	// one gets 0644).
	Mode  uint32 `json:"mode,omitempty"`
	Owner string `json:"owner,omitempty"` // user[:group], given with the write
	// Content is the bytes wanted, for a whole file.
	Content []byte `json:"content,omitempty"`
	// State is "present" or "absent" for a line, "" for a whole file.
	State string `json:"state,omitempty"`
	Line  string `json:"line,omitempty"`
}

// whole says whether f is a whole file (not a line in one).
func (f ensureFile) whole() bool { return f.State == "" }

// ensureKey is a public key kept in a user's authorized_keys (the ssh-key
// recipe): through the guest agent's own ssh calls when a guest's agent
// has them enabled, else through the change spec's shell commands.
type ensureKey struct {
	User string `json:"user"`
	Key  string `json:"key"`
}

// ensureSpec is one change, as the state wanted.
type ensureSpec struct {
	Name   string `json:"name"`
	Intent string `json:"intent"`
	// For is the census query that selects the machines this change is for
	// (its cohort); "" = every machine of the targets.
	For string `json:"for,omitempty"`
	// Check exits 0 when the machine is already in the wanted state, 125
	// when the change cannot apply there (the reason on its last line), any
	// other code when it would change. Files are checked besides, by their
	// bytes, with no command.
	Check string `json:"check,omitempty"`
	// Capture prints the state an undo needs (fed to Undo on its stdin) and
	// whose digest the proof keeps before and after.
	Capture  string       `json:"capture,omitempty"`
	Apply    string       `json:"apply,omitempty"`
	Files    []ensureFile `json:"files,omitempty"`
	Validate string       `json:"validate,omitempty"`
	Reload   string       `json:"reload,omitempty"`
	// Verify is a command (default: the check again); VerifyQuery a census
	// query that must name the machine after the change.
	Verify      string   `json:"verify,omitempty"`
	VerifyQuery string   `json:"verify_query,omitempty"`
	Undo        string   `json:"undo,omitempty"`
	Persist     []string `json:"persist,omitempty"`
	NotShown    string   `json:"not_shown,omitempty"`
	TimeoutS    int      `json:"timeout_s,omitempty"`
	// SSHKey is set by the ssh-key recipe: the key, for the agent's own
	// calls where a guest has them.
	SSHKey *ensureKey `json:"ssh_key,omitempty"`
	// Recipe is the recipe the change spec was made from ("" = written by the
	// caller, in a file or with flags).
	Recipe string `json:"recipe,omitempty"`
}

// specError is a spec that is not valid: where, and why.
func specError(where string, line int, format string, a ...any) error {
	at := where
	if line > 0 {
		at = fmt.Sprintf("%s:%d", where, line)
	}
	return &codedError{Code: "spec_invalid", Msg: at + ": " + fmt.Sprintf(format, a...),
		Hint: "a spec starts with `" + specHeader + "`; keys: " + strings.Join(specKeys, " ") + " (hauntty guide --full, the reference of ensure)"}
}

var specKeys = []string{"name", "intent", "for", "check", "capture", "apply", "file", "line", "validate", "reload", "verify", "undo", "persist", "not-shown", "timeout"}

// specSingle are the keys a spec states at most once.
var specSingle = map[string]bool{"name": true, "intent": true, "for": true, "check": true, "capture": true, "apply": true,
	"validate": true, "reload": true, "verify": true, "undo": true, "not-shown": true, "timeout": true}

var (
	specNameRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)
	specOwnerRE = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}(:[a-z_][a-z0-9_.-]{0,31})?$`)
	specTagRE   = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,15}$`)
	specUnitRE  = regexp.MustCompile(`^[A-Za-z0-9@._:\\-]{1,128}$`)
)

// readSpecFile reads and validates a spec file. A file named with from= in
// it is read relative to the change spec's own directory.
func readSpecFile(file string) (*ensureSpec, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, &codedError{Code: "spec_invalid", Msg: "--spec: " + err.Error()}
	}
	if len(raw) > specMaxBytes {
		return nil, specError(file, 0, "the change spec is %d bytes; at most %d", len(raw), specMaxBytes)
	}
	return parseSpec(file, raw, filepath.Dir(file))
}

// parseSpec reads a spec's text; dir is where from= files are read.
func parseSpec(where string, raw []byte, dir string) (*ensureSpec, error) {
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return nil, specError(where, 0, "a spec is UTF-8 text with no NUL byte")
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	s := &ensureSpec{}
	seen := map[string]int{}
	headed := false
	for i := 0; i < len(lines); i++ {
		n, l := i+1, lines[i]
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if !headed {
			if t != specHeader {
				return nil, specError(where, n, "the first line is %q, not %q", t, specHeader)
			}
			headed = true
			continue
		}
		key, val, _ := strings.Cut(t, " ")
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		if !slices.Contains(specKeys, key) {
			return nil, specError(where, n, "unknown key %q", key)
		}
		if specSingle[key] && seen[key] > 0 {
			return nil, specError(where, n, "%s is stated twice (first on line %d)", key, seen[key])
		}
		seen[key] = n
		// A block: the lines up to the tag are the value (for file, the
		// content; for any other key, the value itself).
		var block *string
		if j := strings.LastIndex(val, "<<"); j >= 0 && specTagRE.MatchString(strings.TrimSpace(val[j+2:])) {
			tag := strings.TrimSpace(val[j+2:])
			val = strings.TrimSpace(val[:j])
			var body []string
			end := -1
			for k := i + 1; k < len(lines); k++ {
				if lines[k] == tag {
					end = k
					break
				}
				body = append(body, lines[k])
			}
			if end < 0 {
				return nil, specError(where, n, "the block <<%s is not closed: a line that is exactly %s ends it", tag, tag)
			}
			b := strings.Join(body, "\n")
			if len(body) > 0 {
				b += "\n"
			}
			block, i = &b, end
		} else if key == "line" {
			// The text of a line is kept as written, blanks at its end too.
			_, val, _ = strings.Cut(strings.TrimLeft(l, " \t"), " ")
			val = strings.TrimLeft(val, " \t")
		}
		if err := s.set(where, n, key, val, block, dir); err != nil {
			return nil, err
		}
	}
	if !headed {
		return nil, specError(where, 0, "empty: a spec starts with %q", specHeader)
	}
	if err := s.validate(where); err != nil {
		return nil, err
	}
	if s.Apply != "" && s.Check == "" && s.Capture == "" {
		// The files speak for themselves; nothing speaks for the command.
		return nil, specError(where, seen["apply"], "apply with neither a check command nor a capture: nothing could show that the apply was undone, so the change could never be rehearsed — add a check command or a capture")
	}
	if s.NotShown == "" {
		// A spec is written once and rolled out many times: what its proof
		// cannot see is said where the change is.
		return nil, specError(where, 0, "no not-shown: ALWAYS STATE WHAT THE PROOF DOES NOT SHOW (not-shown that 192.0.2.4 receives the messages)")
	}
	return s, nil
}

// set reads one key's value into s.
func (s *ensureSpec) set(where string, n int, key, val string, block *string, dir string) error {
	cmdVal := func() (string, error) {
		v := val
		if block != nil {
			if val != "" {
				return "", specError(where, n, "%s has a value and a block: one or the other", key)
			}
			v = strings.TrimSuffix(*block, "\n")
		}
		if strings.TrimSpace(v) == "" {
			return "", specError(where, n, "%s has no value", key)
		}
		return v, nil
	}
	var err error
	switch key {
	case "name":
		s.Name, err = cmdVal()
	case "intent":
		s.Intent, err = cmdVal()
	case "for":
		s.For, err = cmdVal()
	case "check":
		s.Check, err = cmdVal()
	case "capture":
		s.Capture, err = cmdVal()
	case "apply":
		s.Apply, err = cmdVal()
	case "validate":
		s.Validate, err = cmdVal()
	case "reload":
		s.Reload, err = cmdVal()
	case "undo":
		s.Undo, err = cmdVal()
	case "not-shown":
		s.NotShown, err = cmdVal()
	case "verify":
		var v string
		if v, err = cmdVal(); err == nil {
			s.setVerify(v)
		}
	case "persist":
		var v string
		if v, err = cmdVal(); err == nil {
			if _, perr := persistCheck(v); perr != nil {
				return specError(where, n, "%v", perr)
			}
			s.Persist = append(s.Persist, v)
		}
	case "timeout":
		d, perr := time.ParseDuration(val)
		if perr != nil {
			return specError(where, n, "timeout %q is not a duration (30s, 5m)", val)
		}
		if !wholeSeconds(d) {
			return specError(where, n, "timeout %s: a step's deadline is a whole number of seconds, 1s or more", val)
		}
		s.TimeoutS = int(d.Seconds())
	case "file":
		return s.setFile(where, n, val, block, dir)
	case "line":
		if block != nil {
			return specError(where, n, "line takes one line, not a block")
		}
		f, ok := lineOf(val)
		if !ok {
			return specError(where, n, "line is `line <path> present|absent <text>`")
		}
		s.Files = append(s.Files, f)
	}
	return err
}

// wholeSeconds says whether d can be a step's deadline: a record and the
// wire say it in seconds, and none is never what was asked for.
func wholeSeconds(d time.Duration) bool { return d >= time.Second && d%time.Second == 0 }

// lineOf reads `<path> present|absent <text>`, one space between each. The
// text is everything after the second space, as given: an indent is part of
// a line, and one written without it is another line.
func lineOf(val string) (ensureFile, bool) {
	f := strings.SplitN(val, " ", 3)
	if len(f) < 3 || (f[1] != "present" && f[1] != "absent") || strings.TrimSpace(f[2]) == "" {
		return ensureFile{}, false
	}
	return ensureFile{Path: f[0], State: f[1], Line: f[2]}, true
}

// setVerify takes a verify value: a census query (it starts with a kind of
// the ask grammar and reads as one) or a command.
func (s *ensureSpec) setVerify(v string) {
	if readsAsQuery(v, census.AskKinds()) {
		if _, err := census.ParseAsk(v); err == nil {
			s.VerifyQuery = v
			return
		}
	}
	s.Verify = v
}

// setFile reads `file <path> [mode=0644] [owner=u:g] [from=<local>]` and its
// content (a block, or the local file from= names).
func (s *ensureSpec) setFile(where string, n int, val string, block *string, dir string) error {
	f := strings.Fields(val)
	if len(f) == 0 {
		return specError(where, n, "file is `file <path> [mode=0644] [owner=user:group] [from=<local file>]` and its content in a block (<<END … END)")
	}
	ef := ensureFile{Path: f[0]}
	from := ""
	for _, kv := range f[1:] {
		k, v, ok := strings.Cut(kv, "=")
		switch {
		case !ok:
			return specError(where, n, "file: %q is not key=value (mode=, owner=, from=)", kv)
		case k == "mode":
			m, err := strconv.ParseUint(v, 8, 32)
			if err != nil || m > 0o7777 || m == 0 {
				return specError(where, n, "file: mode %q is not an octal mode (0644)", v)
			}
			ef.Mode = uint32(m)
		case k == "owner":
			ef.Owner = v
		case k == "from":
			from = v
		default:
			return specError(where, n, "file: unknown %s= (mode=, owner=, from=)", k)
		}
	}
	switch {
	case from != "" && block != nil:
		return specError(where, n, "file: from= and a block: the content is one or the other")
	case from != "":
		if !filepath.IsAbs(from) {
			from = filepath.Join(dir, from)
		}
		st, err := os.Stat(from)
		if err != nil {
			return specError(where, n, "file: from=%s: %v", from, err)
		}
		if !st.Mode().IsRegular() || st.Size() > specMaxFileBytes {
			return specError(where, n, "file: from=%s is not a regular file of at most %d bytes", from, specMaxFileBytes)
		}
		raw, err := os.ReadFile(from)
		if err != nil {
			return specError(where, n, "file: from=%s: %v", from, err)
		}
		ef.Content = raw
	case block != nil:
		ef.Content = []byte(*block)
	default:
		return specError(where, n, "file %s has no content: a block (<<END … END) or from=<local file>", ef.Path)
	}
	s.Files = append(s.Files, ef)
	return nil
}

// validate holds a spec to its rules; where names it in the errors.
func (s *ensureSpec) validate(where string) error {
	bad := func(format string, a ...any) error { return specError(where, 0, format, a...) }
	switch {
	case s.Name == "":
		return bad("no name: a spec has a name (name syslog-remote)")
	case !specNameRE.MatchString(s.Name):
		return bad("name %q: lower-case letters, digits, '.' and '-', at most 63", s.Name)
	case s.Intent == "":
		return bad("no intent: say in one line what the change is for")
	case s.Apply == "" && len(s.Files) == 0 && s.SSHKey == nil:
		return bad("nothing changes: a spec has an apply command, a file or a line")
	case s.Check == "" && len(s.Files) == 0 && s.SSHKey == nil:
		return bad("nothing is checked: a spec has a check command, or files whose bytes are the check")
	case s.Reload != "" && s.Validate == "":
		return bad("reload with no validate: ALWAYS VALIDATE BEFORE RELOAD — add the daemon's own syntax check (rsyslogd -N1, nginx -t, sshd -t)")
	case s.TimeoutS < 0 || time.Duration(s.TimeoutS)*time.Second > specStepMax:
		return bad("timeout is per step, at most %s", specStepMax)
	case len(s.Files) > specMaxFiles:
		return bad("%d files: at most %d", len(s.Files), specMaxFiles)
	case len(s.Persist) > specMaxPersist:
		return bad("%d persist lines: at most %d", len(s.Persist), specMaxPersist)
	case strings.ContainsAny(s.Name+s.Intent+s.NotShown, "\n"):
		return bad("name, intent and not-shown are one line each")
	}
	if s.For != "" {
		if _, err := census.ParseAsk(s.For); err != nil {
			return bad("for %q is not a census query: %v", s.For, oneLineErr(err))
		}
	}
	for _, c := range []struct{ k, v string }{{"check", s.Check}, {"capture", s.Capture}, {"apply", s.Apply}, {"validate", s.Validate},
		{"reload", s.Reload}, {"verify", s.Verify}, {"undo", s.Undo}} {
		if len(c.v) > specMaxCmdBytes {
			return bad("%s is %d bytes; a command is at most %d", c.k, len(c.v), specMaxCmdBytes)
		}
	}
	paths := map[string]bool{}
	for _, f := range s.Files {
		if err := checkSpecPath(f.Path); err != nil {
			return bad("%v", err)
		}
		if paths[f.Path] {
			return bad("%s is written twice: one file or line per path", f.Path)
		}
		paths[f.Path] = true
		switch {
		case len(f.Content) > specMaxFileBytes:
			return bad("%s is %d bytes; a file written is at most %d", f.Path, len(f.Content), specMaxFileBytes)
		case f.Owner != "" && !specOwnerRE.MatchString(f.Owner):
			return bad("%s: owner %q is user or user:group", f.Path, f.Owner)
		case !f.whole() && (f.Line == "" || strings.ContainsAny(f.Line, "\n\x00")):
			return bad("%s: a line is one line of text", f.Path)
		}
	}
	return nil
}

// checkSpecPath holds a path a spec writes to an absolute, clean path.
func checkSpecPath(p string) error {
	switch {
	case !strings.HasPrefix(p, "/"):
		return fmt.Errorf("%q: a path is absolute", p)
	case path.Clean(p) != p || p == "/":
		return fmt.Errorf("%q: a path is clean (no .., no //, no trailing /)", p)
	case strings.ContainsAny(p, "\n\t\x00'\"$`\\"):
		return fmt.Errorf("%q: a path has no quote, backslash, $, tab or newline", p)
	}
	return nil
}

// persistCheck is the command that checks one persist line, "" for a note
// (stated, not checkable).
func persistCheck(p string) (string, error) {
	f := strings.Fields(p)
	switch {
	case len(f) >= 2 && f[0] == "note":
		return "", nil
	case len(f) == 2 && f[0] == "file":
		if err := checkSpecPath(f[1]); err != nil {
			return "", fmt.Errorf("persist file: %w", err)
		}
		return "test -f " + shellQuote(f[1]), nil
	case len(f) == 3 && f[0] == "unit" && f[2] == "enabled" && specUnitRE.MatchString(f[1]):
		return "systemctl is-enabled --quiet -- " + shellQuote(f[1]), nil
	}
	return "", fmt.Errorf("persist %q: persist is `file <path>`, `unit <name> enabled` or `note <text>`", p)
}

// persistCommand is every checkable persist line as one command ("" when
// none is checkable): one process per kind, not one per line.
func (s *ensureSpec) persistCommand() string {
	var cs []string
	for _, p := range s.Persist {
		if c, _ := persistCheck(p); c != "" {
			cs = append(cs, c)
		}
	}
	return strings.Join(cs, " && ")
}

// undoKnown says whether every part of the change can be taken back: the
// files always can (their previous bytes are kept), a command only by an
// undo command.
func (s *ensureSpec) undoKnown() bool {
	return s.Apply == "" || s.Undo != ""
}

// rehearsable refuses a spec that a rehearsal could not leave as it found it.
func (s *ensureSpec) rehearsable() error {
	switch {
	case !s.undoKnown():
		return &codedError{Code: "no_undo", Msg: "this change has an apply command and no undo: a rehearsal must leave its machine as it found it, and nothing is rolled out that was not rehearsed",
			Hint: "add --undo '<command>' (or undo in the change spec); for files, undo is derived from their previous bytes"}
	case s.NotShown == "":
		return &codedError{Code: "usage", Msg: "say what the proof does not show: ALWAYS STATE WHAT THE PROOF DOES NOT SHOW",
			Hint: "add --not-shown '<what the check cannot see>' (or not-shown in the change spec)"}
	}
	return nil
}

// timeout is the deadline of each step on each machine.
func (s *ensureSpec) timeout() time.Duration {
	if s.TimeoutS > 0 {
		return time.Duration(s.TimeoutS) * time.Second
	}
	return specStepDefault
}

// digest names a spec by its content: what a plan, a rehearsal and a proof
// record, so that a roll-out is refused for any other spec.
func (s *ensureSpec) digest() string {
	raw, _ := json.Marshal(s)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// short is a digest as printed.
func shortDigest(d string) string {
	if len(d) > 12 {
		return "sha256:" + d[:12]
	}
	return "sha256:" + d
}

// needsCommands says whether converging a machine, or taking the change
// back, runs a command there (a guest whose agent refuses guest-exec can
// still be reached for files and the agent's own ssh calls). It is what the
// spec alone says; the removal of a file the change creates depends on the
// machine (creates).
func (s *ensureSpec) needsCommands(native bool) bool { return s.commandFor(native) != "" }

// commandFor names the first part of the change that needs a command on the
// machine ("" = none does).
func (s *ensureSpec) commandFor(native bool) string {
	for _, f := range s.Files {
		switch {
		case f.Owner != "":
			return "the owner of " + f.Path
		case f.Mode != 0:
			return "the mode of " + f.Path
		}
	}
	parts := []struct{ name, cmd string }{{"validate", s.Validate}, {"reload", s.Reload}, {"verify", s.Verify}, {"persist", s.persistCommand()}}
	if s.SSHKey == nil || !native {
		parts = append(parts, []struct{ name, cmd string }{{"check", s.Check}, {"capture", s.Capture}, {"apply", s.Apply}, {"undo", s.Undo}}...)
	}
	for _, p := range parts {
		if p.cmd != "" {
			return p.name
		}
	}
	return ""
}

// creates is the first file the change would make where there is none, given
// the files as read ("" = it makes none). Taking such a change back removes
// the file, and that is a command.
func (s *ensureSpec) creates(reads map[string]fileRead) string {
	for _, f := range s.Files {
		if r, ok := reads[f.Path]; ok && r.Absent && f.State != "absent" {
			return f.Path
		}
	}
	return ""
}

// flagSpec is the change spec of the four flags: check, apply, verify, undo.
func flagSpec(check, apply, verify, undo, notShown string) (*ensureSpec, error) {
	s := &ensureSpec{Check: check, Apply: apply, Undo: undo, NotShown: notShown}
	if verify != "" {
		s.setVerify(verify)
	}
	sum := sha256.Sum256([]byte(check + "\x00" + apply))
	s.Name = "adhoc-" + hex.EncodeToString(sum[:4])
	s.Intent = "check: " + oneLine(check, 120) + " · apply: " + oneLine(apply, 120)
	if err := s.validate("the flags"); err != nil {
		var ce *codedError
		if errors.As(err, &ce) {
			ce.Msg = strings.TrimPrefix(ce.Msg, "the flags: ")
			ce.Hint = "hauntty ensure <targets> --check '<exits 0 when already so>' --apply '<command>' [--verify '<command or query>'] [--undo '<command>']"
		}
		return nil, err
	}
	return s, nil
}

// oneLine is s on one line, cut at n bytes.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}
