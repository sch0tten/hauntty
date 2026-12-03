package sshx

import (
	"fmt"
	"path"
	"strings"
)

// The remote binary lives in /tmp, which every account on the host can write
// to. Before connect ever ran there, another local user could have created
// /tmp/hauntty, and a client that simply executed that path would run their
// program as the connecting account.
//
// Every remote invocation therefore goes through guardedSh. The script it
// builds defines __ht_ok, the check, and __ht, which runs the binary only
// after the check has passed in the same call. The check passes only when,
// at that moment:
//
//   - the path exists (a missing binary returns 127: a path that is absent
//     when it is checked is never executed, because the name could be
//     created by someone else between the check and the exec);
//   - it is a regular file, not a symlink, owned by the account running the
//     script;
//   - neither its group nor others may write to it;
//   - it has exactly one link (name): a hard link is another name for the
//     same file, made by whoever could write the directory it is in, so
//     with fs.protected_hardlinks off (or on macOS) another account could
//     put one of this account's own files, say an old staged build, at
//     the name and choose which of them runs;
//   - its directory is owned by root or by this account, and is either not
//     writable by group and others or sticky.
//
// Together these mean that nobody but this account and root can replace,
// rename or change the file after the check, so the file executed a moment
// later is the file that was checked. When the check fails the script says
// why on stderr and __ht returns the check's status (126 for a refusal).
//
// What the check does not prove: anything about the file's content. It does
// not show that the file is a hauntty build, or which one; the version probe
// and the deploy decide that, and a file of this account's that was never
// deployed by hauntty is run like one that was. Root and the account itself
// are trusted. The directory's owner is trusted only when it is root or this
// account; an existing directory owned by anyone else is refused.
//
// The script runs under /bin/sh whatever the account's login shell is, uses
// only the shell's test (with -O and -k, which dash, bash, busybox and the
// BSD sh all have), ls and id, and must contain no single quote, because it
// travels inside one pair of them. ls -l prints the mode first, as ten
// characters: the sixth is the group's write bit and the ninth the others'.
// The second field is the link count.

const guardFn = `__ht_ok() { ` +
	`if [ ! -e %[1]s ] && [ ! -L %[1]s ]; then echo "hauntty: %[1]s does not exist on this host" >&2; return 127; fi; ` +
	`if [ -L %[1]s ] || [ ! -f %[1]s ] || [ ! -O %[1]s ]; then echo "hauntty: %[1]s on this host is not a regular file owned by this account, so it was not run. Another local user may have created it: remove it, or ask them to." >&2; return 126; fi; ` +
	`set -- $(ls -ln %[1]s); case $1 in ?????w*|????????w*) echo "hauntty: %[1]s on this host can be written by its group or by others, so it was not run. Remove it; connect deploys a fresh copy." >&2; return 126;; esac; ` +
	`if [ "$2" != 1 ]; then echo "hauntty: %[1]s on this host has $2 links (another name for the same file), so it was not run. Remove it; connect deploys a fresh copy." >&2; return 126; fi; ` +
	`set -- $(ls -lndL %[2]s); case $1 in ?????w*|????????w*) if [ ! -k %[2]s ]; then echo "hauntty: %[2]s on this host can be written by its group or by others and is not sticky, so %[1]s in it was not run." >&2; return 126; fi;; esac; ` +
	`if [ "$3" != 0 ] && [ "$3" != "$(id -u)" ]; then echo "hauntty: %[2]s on this host belongs to another account, so %[1]s in it was not run." >&2; return 126; fi; ` +
	`}; __ht() { __ht_ok || return $?; %[1]s "$@"; }; `

// guardedSh returns a command line for the remote login shell that runs
// script under /bin/sh with __ht defined for binary.
func guardedSh(binary, script string) string {
	full := fmt.Sprintf(guardFn, binary, path.Dir(binary)) + script
	if strings.Contains(full, "'") {
		// A programming error, not input: every caller passes fixed text and
		// values checked by looksLikeSID, checkSessionName or a constant.
		panic("sshx: guarded script contains a single quote")
	}
	return "/bin/sh -c '" + full + "'"
}

// guardedInstall is the script that puts a staged binary in place: it
// refuses to replace a file owned by someone else (the rename would fail in a
// sticky directory anyway, with a message that explains nothing), then makes
// the staged file executable and renames it over the destination.
//
// The result of the rename is checked as well. mv onto a name that is a
// directory moves the file into it, and a directory can appear at the name
// between the check and the mv (another account cannot replace this
// account's file in a sticky directory, but it can create the name after
// this account's file is gone). The install is reported as done only when
// the destination is then a regular file of this account's, not a link:
// otherwise it fails with 126, and the next guard refuses whatever is there.
// mv -T, which would not move into a directory, is GNU only.
func guardedInstall(staged, dest string) string {
	return fmt.Sprintf(`if [ -e %[2]s ] || [ -L %[2]s ]; then if [ ! -O %[2]s ]; then echo "hauntty: %[2]s on this host belongs to another account and cannot be replaced. Remove it, or ask its owner to." >&2; exit 126; fi; fi; chmod 755 %[1]s && mv -f %[1]s %[2]s && `+
		`if [ -L %[2]s ] || [ ! -f %[2]s ] || [ ! -O %[2]s ]; then echo "hauntty: %[2]s on this host was replaced by something else during the install, so the binary is not in place. Remove it, or ask its owner to." >&2; exit 126; fi`, staged, dest)
}
