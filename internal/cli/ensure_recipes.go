package cli

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// Recipes: specs made from parameters.
//
// A recipe is the change spec a careful operator would write for a change that
// comes up again and again: the check, the state an undo needs, the apply,
// the undo and what the proof does not show. It goes through the one
// execution path, plan, rehearsal and roll-out included; `hauntty ensure
// --recipes` prints the card, generated from this table.

// recipe is one row of the table.
type recipe struct {
	name string // the word that starts it
	form string // how it is written, as the card shows it
	what string // what it keeps, in one line
	// build makes the change spec from the words after the name; key is the
	// --stdin-file payload (ssh-key), persist is --persist.
	build func(args string, key []byte, persist bool) (*ensureSpec, error)
}

// recipes is the table: the card, the parser and the help are made from it.
// It is filled in init: its builders name their own row.
var recipes []recipe

func init() {
	recipes = []recipe{
		{"sched", "sched=<name>", "block devices' I/O scheduler, from the list each device offers (none on current kernels, noop on older ones: said, never translated); --persist adds a udev rule", schedRecipe},
		{"ssh-key", "ssh-key <user>", "the public key in --stdin-file in <user>'s authorized_keys (the guest agent's ssh calls where it has them, else a shell)", sshKeyRecipe},
		{"sysctl", "sysctl <key>=<value>", "a kernel parameter now; --persist adds /etc/sysctl.d/90-hauntty-<key>.conf", sysctlRecipe},
		{"unit", "unit <name> enabled|disabled|masked", "a systemd unit's enablement (what starts at boot)", unitRecipe},
		{"line", "line <path> present|absent <text>", "one exact line in a file, the file written whole; undo restores its bytes", lineRecipe},
	}
}

// writeRecipeCard prints the recipes, one line each: the card `ensure
// --recipes` prints (about 1 KiB, test-held).
func writeRecipeCard(w io.Writer) {
	fmt.Fprintln(w, "# hauntty ensure <targets> '<recipe>' [--persist]: a plan; then --rehearse, then --yes")
	for _, r := range recipes {
		fmt.Fprintf(w, "%s: %s\n", r.form, r.what)
	}
	fmt.Fprintln(w, "# your own: --spec <file> or --check/--apply/--undo (guide --full: a stated change)")
}

// recipeOf finds the recipe an argument starts ("" name: none), and the
// words after its name as given: a builder trims what its recipe allows.
func recipeOf(arg string) (*recipe, string, bool) {
	a := strings.TrimLeft(arg, " \t\n")
	for i := range recipes {
		r := &recipes[i]
		switch {
		case r.name == "sched" && strings.HasPrefix(a, "sched="):
			return r, strings.TrimPrefix(a, "sched="), true
		case strings.HasPrefix(a, r.name+" "):
			return r, strings.TrimPrefix(a, r.name+" "), true
		case strings.TrimSpace(a) == r.name:
			return r, "", true
		}
	}
	return nil, "", false
}

func recipeError(r *recipe, format string, a ...any) error {
	return &codedError{Code: "usage", Msg: fmt.Sprintf("recipe %s: ", r.name) + fmt.Sprintf(format, a...),
		Hint: fmt.Sprintf("hauntty ensure <targets> '%s'   (hauntty ensure --recipes lists them)", r.form)}
}

// shNewline sets nl to a newline, in a script that stays on one line.
const shNewline = `nl=$(printf '\nx'); nl=${nl%x}; `

var notSpecNameRE = regexp.MustCompile(`[^a-z0-9.-]+`)

// recipeSpecName is a spec's name made from a recipe's words: a label, so
// what a name cannot hold becomes a '-' and a long one is cut.
func recipeSpecName(words ...string) string {
	n := strings.Trim(notSpecNameRE.ReplaceAllString(strings.ToLower(strings.Join(words, "-")), "-"), "-.")
	return n[:min(len(n), 63)]
}

// --------------------------------------------------------------- sched

var schedNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// schedDevices is the shell loop over the block devices whose scheduler
// can be chosen (the file offers more than one; loop, ram and zram devices
// are left alone), with body run for each: $f the file, $d the device, $s
// what it offers. One shell, no process per device.
func schedDevices(body string) string {
	return `for f in /sys/block/*/queue/scheduler; do [ -r "$f" ] || continue; d=${f#/sys/block/}; d=${d%%/*}; ` +
		`case $d in loop*|ram*|zram*) continue;; esac; s=$(cat "$f") || continue; case $s in *" "*) ;; *) continue;; esac; ` + body + `; done`
}

func schedRecipe(args string, _ []byte, persist bool) (*ensureSpec, error) {
	r := &recipes[0]
	w := strings.TrimSpace(args)
	if !schedNameRE.MatchString(w) {
		return nil, recipeError(r, "%q is not a scheduler name (none, mq-deadline, bfq, kyber; noop and deadline on older kernels)", w)
	}
	other := map[string]string{"noop": "none", "none": "noop"}[w]
	hint := ""
	if other != "" {
		era := map[string]string{"noop": "current kernels call it none", "none": "older kernels call it noop"}[w]
		hint = `case " $s " in *" $o "*|*" [$o] "*) echo "$d offers $s: no $w on this kernel ($era): ask for sched=$o"; exit 125;; esac; `
		hint = strings.NewReplacer("$o", other, "$w", w, "$era", era).Replace(hint)
	}
	check := "r=0; " + schedDevices(`case " $s " in *" [`+w+`] "*) ;; *" `+w+` "*) echo "$d: $s"; r=1;; *) `+hint+`echo "$d offers $s, not `+w+`"; exit 125;; esac`) + "; exit $r"
	capture := schedDevices(`c=${s#*\[}; c=${c%%\]*}; echo "$d $c"`)
	apply := schedDevices(`case " $s " in *" [` + w + `] "*) continue;; esac; echo ` + w + ` > "$f" || exit 1`)
	// Every device is tried: one that is gone does not keep the others as
	// the change left them. (A '!' in a name stands for a '/': cciss!c0d0.)
	undo := `n=0; r=0; while read -r d c x; do [ -n "$d" ] || continue; n=1; case "$d/$c/$x" in *[!A-Za-z0-9_!/-]*|*/*/*/*|*/*/?*|*//) echo "not a captured state: $d $c $x"; r=1; continue;; esac; ` +
		`{ echo "$c" > "/sys/block/$d/queue/scheduler"; } 2>/dev/null || { echo "$d: could not be set back to $c"; r=1; }; done; ` +
		`[ $n = 1 ] || { echo "no captured state: nothing was changed"; exit 1; }; exit $r`
	s := &ensureSpec{Name: "sched-" + w, Recipe: "sched=" + w,
		Intent: "every block device that offers a choice uses the " + w + " I/O scheduler", Check: check, Capture: capture, Apply: apply, Undo: undo,
		NotShown: "devices that offer one scheduler only, and loop, ram and zram devices, are left as they are; a device added later is not covered unless --persist"}
	if persist {
		rule := "/etc/udev/rules.d/60-hauntty-scheduler.rules"
		s.Files = []ensureFile{{Path: rule, Mode: 0o644, Content: []byte("# written by hauntty ensure sched=" + w + "\n" +
			`ACTION=="add|change", SUBSYSTEM=="block", KERNEL!="loop*|ram*|zram*", ATTR{queue/scheduler}="` + w + `"` + "\n")}}
		s.Persist = []string{"file " + rule}
		s.NotShown = "that udev applies the rule at the next boot (it is read then, and on the next change event); devices that offer one scheduler only, and loop, ram and zram devices, are left as they are"
	}
	return s, s.validate("recipe sched")
}

// ------------------------------------------------------------- sysctl

var (
	sysctlKeyRE   = regexp.MustCompile(`^[a-z0-9_][a-z0-9_./-]{0,127}$`)
	sysctlValueRE = regexp.MustCompile(`^[A-Za-z0-9 _.:,/+-]{1,256}$`)
)

func sysctlRecipe(args string, _ []byte, persist bool) (*ensureSpec, error) {
	r := &recipes[2]
	k, v, ok := strings.Cut(strings.TrimSpace(args), "=")
	k, v = strings.TrimSpace(k), strings.Join(strings.Fields(v), " ")
	switch {
	case !ok || !sysctlKeyRE.MatchString(k):
		return nil, recipeError(r, "%q is not <key>=<value> (vm.swappiness=10)", args)
	case !sysctlValueRE.MatchString(v):
		return nil, recipeError(r, "value %q: letters, digits, spaces and . : , / + - _ only", v)
	}
	qk, qv := shellQuote(k), shellQuote(v)
	s := &ensureSpec{Name: recipeSpecName("sysctl", k), Recipe: "sysctl " + k + "=" + v,
		Intent: "the kernel parameter " + k + " is " + v,
		// A directory (vm) prints every parameter under it, and a few
		// parameters print a table: neither is one value to put back.
		Check: `v=$(sysctl -n ` + qk + ` 2>&1) || { echo "no parameter ` + k + `: $v"; exit 125; }; ` + shNewline +
			`case $v in *"$nl"*) echo "` + k + ` prints more than one line: it is not one parameter with one value"; exit 125;; esac; ` +
			`set -f; set -- $v; [ "$*" = ` + qv + ` ]`,
		// v= tells an empty value from no captured state.
		Capture: `v=$(sysctl -n ` + qk + `) || exit 1; printf 'v=%s\n' "$v"`,
		Apply:   `sysctl -q -w ` + shellQuote(k+"="+v),
		Undo: `IFS= read -r v; case $v in v=*) v=${v#v=};; *) echo "no captured state: nothing was changed"; exit 1;; esac; ` +
			`sysctl -q -w "` + k + `=$v" || exit 1; n=$(sysctl -n ` + qk + `) || exit 1; ` +
			`[ "$n" = "$v" ] || { printf '%s\n' "` + k + ` is $n after the undo, not $v"; exit 1; }`,
		NotShown: "whether the programs that use " + k + " read it again (some read a parameter only when they start)" +
			map[bool]string{true: "", false: "; it does not survive a reboot (--persist)"}[persist]}
	if persist {
		f := "/etc/sysctl.d/90-hauntty-" + strings.ReplaceAll(k, "/", ".") + ".conf"
		s.Files = []ensureFile{{Path: f, Mode: 0o644, Content: []byte("# written by hauntty ensure\n" + k + " = " + v + "\n")}}
		s.Persist = []string{"file " + f}
	}
	return s, s.validate("recipe sysctl")
}

// --------------------------------------------------------------- unit

func unitRecipe(args string, _ []byte, persist bool) (*ensureSpec, error) {
	r := &recipes[3]
	f := strings.Fields(args)
	if len(f) != 2 || !specUnitRE.MatchString(f[0]) || strings.HasPrefix(f[0], "-") {
		return nil, recipeError(r, "%q is not <unit> enabled|disabled|masked", args)
	}
	n, want := f[0], f[1]
	u := "u=" + shellQuote(n) + "; "
	var apply string
	// The states the change can start from: those its undo can put back.
	from := "enabled|disabled|masked"
	switch want {
	case "enabled":
		apply = u + `systemctl unmask "$u" >/dev/null 2>&1; systemctl enable "$u"`
	case "disabled":
		apply = u + `systemctl unmask "$u" >/dev/null 2>&1; systemctl disable "$u"`
	case "masked":
		apply = u + `systemctl mask "$u"`
		from += "|static|indirect|generated" // unmasked, they are what they were
	default:
		return nil, recipeError(r, "%q: the state is enabled, disabled or masked", want)
	}
	if persist {
		return nil, recipeError(r, "--persist: a unit's enablement is kept across reboots already")
	}
	// The state is is-enabled's word on stdout (its exit code and stderr say
	// other things), then the links that enable the unit. A unit enabled and
	// then masked keeps its links and is "masked" like any other: without
	// them an undo would leave it enabled, or not, under its mask.
	state := u + `s=$(systemctl is-enabled "$u" 2>/dev/null); [ -n "$s" ] || { echo "systemctl does not say how $u is enabled"; exit 1; }; echo "$s"; ` +
		`for l in /etc/systemd/system/*/` + shellQuote(unitFileName(n)) + `; do [ -h "$l" ] && echo "$l"; done; exit 0`
	s := &ensureSpec{Name: recipeSpecName("unit", n, want), Recipe: "unit " + n + " " + want,
		Intent: n + " is " + want,
		Check: u + `s=$(systemctl is-enabled "$u" 2>/dev/null); case $s in ` + want + `) exit 0;; ` + from + `) printf '%s\n' "$u is $s"; exit 1;; ` +
			`''|not-found) printf '%s\n' "no unit $u: $s$(systemctl is-enabled "$u" 2>&1 >/dev/null)"; exit 125;; ` +
			`*) printf '%s\n' "$u is $s: it cannot be ` + want + ` and put back"; exit 125;; esac`,
		Capture: state,
		Apply:   apply,
		Undo: u + `old=$(cat); ` + shNewline + `case ${old%%"$nl"*} in ` +
			`enabled) systemctl unmask "$u"; systemctl enable "$u";; ` +
			`disabled) systemctl unmask "$u"; systemctl disable "$u";; ` +
			`masked) systemctl unmask "$u"; case $old in *"$nl"*) systemctl enable "$u";; *) systemctl disable "$u";; esac; systemctl mask "$u";; ` +
			`static|indirect|generated) systemctl unmask "$u";; ` +
			`*) echo "no captured state: nothing was changed"; exit 1;; esac; ` +
			`now=$(` + state + `); [ "$now" = "$old" ] || { printf '%s\n' "$u is not as it was: $(echo $now), was $(echo $old)"; exit 1; }`,
		Persist:  []string{"note systemd keeps a unit's enablement across reboots"},
		NotShown: "whether " + n + " runs now: enablement decides what starts at the next boot (start or stop it with hauntty run); units its Also= names are enabled and disabled with it"}
	return s, s.validate("recipe unit")
}

// unitFileName is a unit's file name: systemctl reads a name with no unit
// type as a service.
func unitFileName(n string) string {
	switch n[strings.LastIndex(n, ".")+1:] {
	case "service", "socket", "target", "timer", "path", "mount", "automount", "swap", "slice", "scope", "device":
		if strings.Contains(n, ".") {
			return n
		}
	}
	return n + ".service"
}

// --------------------------------------------------------------- line

func lineRecipe(args string, _ []byte, persist bool) (*ensureSpec, error) {
	r := &recipes[4]
	f, ok := lineOf(strings.TrimLeft(args, " \t"))
	if !ok {
		return nil, recipeError(r, "%q is not <path> present|absent <text>", args)
	}
	if persist {
		return nil, recipeError(r, "--persist: a line in a file is kept across reboots already")
	}
	if err := checkSpecPath(f.Path); err != nil {
		return nil, recipeError(r, "%v", err)
	}
	base := f.Path[strings.LastIndex(f.Path, "/")+1:]
	s := &ensureSpec{Name: recipeSpecName("line", base, f.State),
		Recipe: "line " + f.Path + " " + f.State, Intent: "the line is " + f.State + " in " + f.Path,
		Files:    []ensureFile{f},
		NotShown: "whether the program that reads " + f.Path + " has read it again: a reload needs a spec of your own (--spec)"}
	return s, s.validate("recipe line")
}

// ------------------------------------------------------------ ssh-key

var (
	sshUserRE = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)
	sshKeyRE  = regexp.MustCompile(`^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp(256|384|521)|sk-ssh-ed25519@openssh\.com|sk-ecdsa-sha2-nistp256@openssh\.com) [A-Za-z0-9+/]+={0,3}( [ -~]{0,200})?$`)
)

// sshPublicKey reads one public key from the --stdin-file payload, and
// refuses anything that is not one (a private key above all).
func sshPublicKey(raw []byte) (string, error) {
	text := strings.TrimSpace(string(raw))
	if strings.Contains(text, "PRIVATE KEY") {
		return "", &codedError{Code: "usage", Msg: "recipe ssh-key: --stdin-file holds a PRIVATE key: nothing was read into a command, and nothing was sent — give the .pub file"}
	}
	if strings.Contains(text, "\n") || !sshKeyRE.MatchString(text) || strings.ContainsAny(text, "'\\") {
		return "", &codedError{Code: "usage", Msg: "recipe ssh-key: --stdin-file is not one public key line (ssh-ed25519 AAAA… comment)",
			Hint: "hauntty ensure <targets> 'ssh-key <user>' --stdin-file ~/.ssh/id_ed25519.pub"}
	}
	return text, nil
}

func sshKeyRecipe(args string, key []byte, persist bool) (*ensureSpec, error) {
	r := &recipes[1]
	u := strings.TrimSpace(args)
	switch {
	case !sshUserRE.MatchString(u):
		return nil, recipeError(r, "%q is not a user name", u)
	case key == nil:
		return nil, recipeError(r, "the key comes from --stdin-file <file.pub>")
	case persist:
		return nil, recipeError(r, "--persist: authorized_keys is kept across reboots already")
	}
	k, err := sshPublicKey(key)
	if err != nil {
		return nil, err
	}
	qu, qk := shellQuote(u), shellQuote(k)
	home := `h=$(getent passwd ` + qu + ` | cut -d: -f6); [ -n "$h" ] || { echo "no user ` + u + `"; exit 125; }; f="$h/.ssh/authorized_keys"; `
	there := `[ -f "$f" ] && grep -qxF -- ` + qk + ` "$f"`
	s := &ensureSpec{Name: recipeSpecName("ssh-key", u), Recipe: "ssh-key " + u, SSHKey: &ensureKey{User: u, Key: k},
		Intent:  "the key " + keyLabel(k) + " is in " + u + "'s authorized_keys",
		Check:   home + there + ` && exit 0; ` + sshKeyCannot + `exit 1`,
		Capture: home + `if [ -d "$h/.ssh" ]; then echo dir=yes; else echo dir=no; fi; if [ -e "$f" ]; then ` + sshKeyState + `echo "file=$s"; else echo file=no; fi`,
		// The key goes on a line of its own: a last line with no newline is
		// ended first ($(…) is empty when the last byte is a newline). The
		// file is appended to in place, so its owner, group and mode stay.
		Apply: home + there + ` && exit 0; ` + sshKeyCannot + `g=$(id -gn ` + qu + `) || exit 1; ` +
			`[ -d "$h/.ssh" ] || { mkdir -m 700 "$h/.ssh" && chown "` + u + `:$g" "$h/.ssh"; } || exit 1; ` +
			`[ -e "$f" ] || { (umask 077; : > "$f") && chown "` + u + `:$g" "$f"; } || exit 1; ` +
			`if [ -n "$(tail -c 1 "$f")" ]; then printf '\n%s\n' ` + qk + ` >> "$f"; else printf '%s\n' ` + qk + ` >> "$f"; fi`,
		Undo:     `LC_ALL=C; IFS= read -r dl; IFS= read -r fl; ` + home + `k=` + qk + `; ` + sshKeyUndo,
		NotShown: "that the key logs in (sshd's own settings, AllowUsers, the network): try it; through the guest agent's ssh calls, a ~/.ssh or authorized_keys the agent created stays after an undo, and so does the mode 0600 the agent sets"}
	return s, s.validate("recipe ssh-key")
}

// sshKeyCannot ends a shell step with 125 where the key cannot be added and
// taken back: $h is the user's home, $f the key file. A symlink is never
// written through: in a guest the writer is root, and the user decides where
// it points.
const sshKeyCannot = `[ -d "$h" ] || { echo "no home directory $h"; exit 125; }; ` +
	`for p in "$h/.ssh" "$f"; do [ -h "$p" ] && { t=$(ls -ld "$p"); echo "$p is a symlink to ${t##* -> }: state the change for its target"; exit 125; }; done; ` +
	`[ -x "$h" ] && { [ ! -e "$h/.ssh" ] || [ -x "$h/.ssh" ]; } && { [ ! -e "$f" ] || [ -r "$f" ]; } || { echo "this account cannot read $f"; exit 125; }; ` +
	`[ ! -e "$f" ] || [ -f "$f" ] || { echo "$f is not a regular file"; exit 125; }; ` +
	`[ ! -e "$f" ] || [ "$(wc -c < "$f")" -le 262144 ] || { echo "$f is larger than 262144 bytes"; exit 125; }; `

// sshKeyState sets s to what identifies the key file $f as it is: its mode,
// owner and group, and the checksum and size of its bytes. The keys
// themselves are not captured: the change only adds to the end of the file,
// so the previous bytes are still in it, and the checksum says which they are.
const sshKeyState = `a=$(ls -ldn "$f") && c=$(cksum < "$f") || exit 1; set -- $a; s="$1 $3 $4"; set -- $c; s="$s $1 $2"; `

// sshKeyUndo takes the key $k off the end of $f, given the two captured
// lines $dl and $fl. The bytes it would leave are compared with the captured
// state before they are written, and again after: a file that is not what
// the change left is not touched, and no path reaches the end without the
// state being the one captured.
const sshKeyUndo = shNewline +
	`no() { echo "$1"; exit 1; }; ` +
	`case "$dl $fl" in "dir=yes file="?*|"dir=no file=no") ;; *) no "no captured state: nothing was touched";; esac; ` +
	`if [ -h "$h/.ssh" ] || [ -h "$f" ]; then no "$f is a symlink now: nothing was touched"; fi; ` +
	`if [ "$fl" = file=no ]; then ` +
	`if [ -e "$f" ]; then c=$(cat "$f" && echo x) || exit 1; ` +
	`case $c in x|"$k${nl}x") rm -f -- "$f" || exit 1;; *) no "$f changed since the key was added: it was not touched";; esac; fi; ` +
	`if [ "$dl" = dir=no ] && [ -e "$h/.ssh" ]; then rmdir "$h/.ssh" || no "$h/.ssh was absent before and is not empty: it stays"; fi; exit 0; fi; ` +
	`[ -f "$f" ] || no "$f is gone: it was there before the change"; ` +
	sshKeyState + `[ "file=$s" = "$fl" ] && exit 0; ` +
	`set -- $s; w="$1 $2 $3"; c=$(cat "$f" && echo x) || exit 1; c=${c%x}; ` +
	`for p in "${c%"$k$nl"}" "${c%"$nl$k$nl"}"; do set -- $(printf '%s' "$p" | cksum); [ "file=$w $1 $2" = "$fl" ] || continue; ` +
	`printf '%s' "$p" > "$f" || exit 1; ` + sshKeyState + `[ "file=$s" = "$fl" ] && exit 0; no "$f does not have its previous bytes after the undo"; done; ` +
	`no "$f changed since the key was added: it was not touched"`

// keyLabel names a key in a line: its type and comment, never the key.
func keyLabel(k string) string {
	f := strings.Fields(k)
	if len(f) >= 3 {
		return f[0] + " " + strings.Join(f[2:], " ")
	}
	sum := 0
	for _, c := range f[len(f)-1] {
		sum = sum*31 + int(c)
	}
	return fmt.Sprintf("%s …%04x", f[0], sum&0xffff)
}

// buildRecipe makes the change spec of a recipe argument; stdinFile is
// --stdin-file (read for ssh-key only).
func buildRecipe(arg, stdinFile string, persist bool) (*ensureSpec, error) {
	r, args, ok := recipeOf(arg)
	if !ok {
		return nil, &codedError{Code: "usage", Msg: fmt.Sprintf("%q is not a recipe", arg), Hint: "hauntty ensure --recipes"}
	}
	var key []byte
	if r.name == "ssh-key" && stdinFile != "" {
		raw, err := os.ReadFile(stdinFile)
		if err != nil {
			return nil, &codedError{Code: "usage", Msg: "--stdin-file: " + err.Error()}
		}
		key = raw
	} else if stdinFile != "" {
		return nil, recipeError(r, "--stdin-file feeds the ssh-key recipe its key; %s takes none", r.name)
	}
	return r.build(args, key, persist)
}
