package daemon

import (
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Which guest-side hauntty may run as root (docs/security-model.md, "guest binaries").
//
// Everything a hypervisor runs in a guest over the agent runs as ROOT, and the
// places a hauntty is looked for include /tmp, where any unprivileged guest
// user can create a file. "The first executable found" is therefore a local
// privilege escalation for every guest user. A candidate runs only when one of
// two things holds:
//
//   - digest: its sha256 is one of the builds the asker vouches for (the
//     daemon's own binary; the client's own linux builds).
//   - root: it is a regular file (not a symlink) owned by root and writable by
//     neither group nor others, and EVERY directory on its resolved path is
//     root-owned and writable by root alone — except that the immediate
//     parent may instead be root-owned and sticky (/tmp), where nobody but
//     root can rename or replace a root-owned file. Only root could have put
//     those bytes there or can change them. `guest deploy` leaves exactly that.
//
// The digest that classifies a candidate is taken with the same bounds as the
// copy below (__ht_sum): the candidate may be any guest user's file, so it can
// be of any size, or be swapped for a FIFO or a device once it has passed a
// check. An unbounded sha256sum on it would run in the guest, as root, long
// after the agent call that started it had given up.
//
// Either way the candidate is never executed in place: it is COPIED into a
// root-private mktemp file — read through an fd that must be a regular file,
// at most guestRunCap bytes, within guestCopyTimeoutS — and that copy is
// re-digested (against the vouched-for list, or for "root" against the digest
// the probe classified) and run. A file swapped between the check and the run
// (for another file, a symlink, a FIFO that would block a root `cp` forever, a
// device that would fill /tmp) is never executed and never stalls the caller.
//
// Anything else is reported "untrusted" and never executed; callers fall back
// to what needs no guest binary (the sh + awk kernel query) or say why.

// guestRunCap bounds the private copy of a guest binary (a hauntty is ~9 MiB);
// guestCopyTimeoutS bounds reading it.
const (
	guestRunCap       = 64 << 20
	guestCopyTimeoutS = 30
)

// GuestTrustFuncs defines the sh functions that classify and run a guest-side
// candidate under the rule above. digests are the vouched-for sha256 values;
// anything that is not 64 hex characters is dropped, so the list can never
// inject into the script.
//
//	__ht_stream PATH           → PATH's bytes on stdout: through an fd that must be a regular file,
//	                             at most __ht_cap + 1 of them, killed after __ht_cpto seconds
//	__ht_sum PATH              → sha256 of PATH, read through __ht_stream; empty when there is no
//	                             tool, PATH is not a regular file of at most __ht_cap bytes, or the
//	                             read did not finish in time (never the digest of part of a file)
//	__ht_trust PATH            → prints "digest SUM" | "root SUM" (rc 0),
//	                             "untrusted SUM" (rc 1), nothing (rc 1: not a regular executable)
//	__ht_run PATH KIND SUM ARGS… → runs a private copy by that rule; 125 = refused at run time
//
// __ht_uid (the owner that counts as root) and __ht_cap / __ht_cpto exist so
// tests can exercise the rule without root; production scripts never change them.
//
// __ht_stream's watchdog is a subshell that sleeps one second __ht_cpto times
// and then kills the read. When the read ends first, the function stops the
// watchdog with SIGKILL and reaps it. A signal the watchdog would have to
// catch is not a reliable stop: a shell runs a trap that arrives just before
// `wait` only once the wait is over, and bash 3.2 can lose a signal that
// arrives while the subshell is still installing its trap. Either way the
// function, and the agent command around it, would wait out the whole
// __ht_cpto, after which the watchdog would kill the pid the read had, which
// may by then be another process's. SIGKILL ends the watchdog wherever it
// is. What it can leave behind is the one `sleep 1` it was in, which ends by
// itself within the second; it must hold none of the caller's descriptors,
// or a caller reading the output (a command substitution, the agent) would
// wait for it. The watchdog's stdio is /dev/null and it closes 3 to 9. Above
// 9 are the copies a shell keeps of descriptors a redirection replaced for
// one command; those are close-on-exec, except that bash 3.2 leaves the copy
// open when the redirection on a function call closes or duplicates an open
// descriptor (`f 4>&-`). So no function here is called that way: __ht_sum
// closes its status descriptor with exec, in a subshell, which keeps no copy.
func GuestTrustFuncs(digests []string) string {
	var ok []string
	for _, d := range digests {
		if isHex64(d) {
			ok = append(ok, strings.ToLower(d))
		}
	}
	return `__ht_digests=' ` + strings.Join(ok, " ") + ` '
__ht_uid=0; __ht_cap=` + strconv.Itoa(guestRunCap) + `; __ht_cpto=` + strconv.Itoa(guestCopyTimeoutS) + `
__ht_stream() {
  ( exec 3<"$1" || exit 1; { [ ! -e /dev/fd/3 ] || [ -f /dev/fd/3 ]; } || exit 1; exec head -c $((__ht_cap + 1)) <&3 ) 2>/dev/null &
  __ht_cp=$!
  ( __ht_n=0; while [ "$__ht_n" -lt "$__ht_cpto" ]; do sleep 1; __ht_n=$((__ht_n + 1)); done; kill -9 "$__ht_cp" 2>/dev/null ) >/dev/null 2>&1 </dev/null 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&- &
  __ht_wd=$!
  wait "$__ht_cp"; __ht_cprc=$?
  kill -9 "$__ht_wd" 2>/dev/null; wait "$__ht_wd" 2>/dev/null
  return "$__ht_cprc"
}
__ht_fits() { [ -n "$(find "$1" -prune -type f -size -$((__ht_cap + 1))c 2>/dev/null)" ]; }
__ht_sum() {
  __ht_fits "$1" || return 0
  __ht_o=$( { { ( exec 4>&-; __ht_stream "$1" ); echo "$?" >&4; } | { sha256sum 2>/dev/null || shasum -a 256 2>/dev/null; } | cut -d' ' -f1; } 4>&1 )
  case "$__ht_o" in
  "0
"*) echo "${__ht_o#0
}" ;;
  esac
}
__ht_known() { [ -n "$1" ] && case "$__ht_digests" in *" $1 "*) return 0;; esac; return 1; }
__ht_rootdir() { [ -n "$(find "$1" -prune -type d \( -user 0 -o -user "$__ht_uid" \) ! -perm -020 ! -perm -002 2>/dev/null)" ]; }
__ht_rootonly() {
  [ -n "$1" ] && [ ! -L "$1" ] && [ -f "$1" ] || return 1
  __ht_d=$(cd -P "$(dirname "$1")" 2>/dev/null && pwd -P) || return 1
  __ht_f=${__ht_d%/}/$(basename "$1")
  [ ! -L "$__ht_f" ] && [ -n "$(find "$__ht_f" -prune -type f -links 1 \( -user 0 -o -user "$__ht_uid" \) ! -perm -020 ! -perm -002 2>/dev/null)" ] || return 1
  __ht_rootdir "$__ht_d" || [ -n "$(find "$__ht_d" -prune -type d \( -user 0 -o -user "$__ht_uid" \) -perm -1000 2>/dev/null)" ] || return 1
  __ht_a=$__ht_d
  while [ "$__ht_a" != / ] && [ -n "$__ht_a" ]; do
    __ht_a=$(dirname "$__ht_a"); __ht_rootdir "$__ht_a" || return 1
  done
}
__ht_trust() {
  [ -n "$1" ] && [ ! -L "$1" ] && [ -f "$1" ] && [ -x "$1" ] || return 1
  __ht_s=$(__ht_sum "$1"); [ -n "$__ht_s" ] || __ht_s=-
  if [ "$__ht_s" != - ] && __ht_rootonly "$1"; then echo "root $__ht_s"; return 0; fi
  if __ht_known "$__ht_s"; then echo "digest $__ht_s"; return 0; fi
  echo "untrusted $__ht_s"; return 1
}
__ht_read() { __ht_stream "$1" >"$2" && [ "$(wc -c <"$2")" -le "$__ht_cap" ]; }
__ht_copy() { [ ! -L "$1" ] && [ -f "$1" ] && __ht_read "$1" "$2"; }
__ht_run() {
  __ht_p=$1; __ht_k=$2; __ht_e=$3; shift 3
  case "$__ht_k" in
  root) __ht_rootonly "$__ht_p" || { echo "hauntty: $__ht_p is no longer root-only" >&2; return 125; }
        __ht_src=$__ht_f
        case "$__ht_e" in ""|-) echo "hauntty: $__ht_p: no digest to tie the check to the run" >&2; return 125 ;; esac ;;
  digest) __ht_src=$__ht_p ;;
  *) echo "hauntty: $__ht_p is not trusted" >&2; return 125 ;;
  esac
  __ht_t=$(mktemp /tmp/.hauntty-run.XXXXXX 2>/dev/null) || { echo "hauntty: mktemp failed" >&2; return 125; }
  __ht_ok=0
  if __ht_copy "$__ht_src" "$__ht_t" && chmod 0700 "$__ht_t"; then
    __ht_s=$(__ht_sum "$__ht_t")
    case "$__ht_k" in
    digest) __ht_known "$__ht_s" && __ht_ok=1 ;;
    root) [ "$__ht_s" = "$__ht_e" ] && __ht_ok=1 ;;
    esac
  fi
  if [ "$__ht_ok" = 1 ]; then
    "$__ht_t" "$@"; __ht_rc=$?
  else
    echo "hauntty: $__ht_p changed since it was checked (or is not a bounded regular file)" >&2; __ht_rc=125
  fi
  rm -f "$__ht_t"; return $__ht_rc
}
`
}

// GuestHaunttyCandidates is the sh word list of places a guest-side hauntty is
// looked for, in preference order, ending with whatever `command -v` finds.
func GuestHaunttyCandidates() string {
	return strings.Join(quoteAll(guestHaunttyPaths), " ") + ` "$(command -v hauntty 2>/dev/null)"`
}

// guestHaunttyProbe prints one "KIND SUM PATH" line per candidate that exists.
func guestHaunttyProbe(digests []string) string {
	return GuestTrustFuncs(digests) + `for p in ` + GuestHaunttyCandidates() + `; do t=$(__ht_trust "$p"); [ -n "$t" ] && echo "$t $p"; done; true`
}

// pickGuestHauntty reads guestHaunttyProbe's output: a candidate of this
// daemon's own build wins, then the first trusted one; when only untrusted
// ones exist, the first is returned marked untrusted (reported, never run).
func pickGuestHauntty(out, selfSum string) *protocol.GuestBin {
	var trusted, untrusted *protocol.GuestBin
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || seen[f[2]] {
			continue
		}
		kind, sum, path := f[0], f[1], f[2]
		if sum == "-" {
			sum = ""
		}
		seen[path] = true
		bin := &protocol.GuestBin{Path: path, SHA256: sum, Trust: kind, Current: sum != "" && sum == selfSum}
		switch kind {
		case protocol.TrustDigest, protocol.TrustRoot:
			if bin.Current {
				return bin
			}
			if trusted == nil {
				trusted = bin
			}
		case protocol.TrustUntrusted:
			bin.Current = false
			if untrusted == nil {
				untrusted = bin
			}
		}
	}
	if trusted != nil {
		return trusted
	}
	return untrusted
}

// GuestBinCommand runs a trusted guest-side hauntty with args (an sh-ready
// string) under the rule above, as one sh -c script.
func GuestBinCommand(digests []string, bin *protocol.GuestBin, args string) string {
	kind := protocol.TrustUntrusted
	if bin.Trust == protocol.TrustDigest || bin.Trust == protocol.TrustRoot {
		kind = bin.Trust
	}
	sum := bin.SHA256
	if !isHex64(sum) {
		sum = "-"
	}
	return GuestTrustFuncs(digests) + "HAUNTTY_JSON_PRETTY=0; export HAUNTTY_JSON_PRETTY; __ht_run " +
		shellQuote(bin.Path) + " " + kind + " " + strings.ToLower(sum) + " " + args
}

// guestSumScript prints the sha256 of one path in the guest, or nothing,
// under the bounds of the trust rule's own digest.
func guestSumScript(path string) string {
	return GuestTrustFuncs(nil) + "__ht_sum " + shellQuote(path)
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
