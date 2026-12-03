package census

import (
	"strings"
)

// Package version comparison for `inventory --ask 'pkg … version<X'`: the
// rules of dpkg and rpm, implemented here — no shelling out
// to dpkg --compare-versions or rpmdev-vercmp, so an answer is the same on
// every client and --from needs no tool on this machine. Anything else (apk,
// pacman) is compared in natural version order, and the answer says so.

// versionOrder names the rule compareVersion applied for a manager.
func versionOrder(mgr string) string {
	switch mgr {
	case "dpkg", "rpm":
		return mgr
	}
	return "natural"
}

// comparePkgVersion orders two versions by the rules of mgr: -1, 0 or +1.
func comparePkgVersion(mgr, a, b string) int {
	switch mgr {
	case "dpkg":
		return dpkgCompare(a, b)
	case "rpm":
		return rpmCompare(a, b)
	}
	return naturalCompare(a, b)
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
func isAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// ----------------------------------------------------------------- dpkg

// dpkgSplit is [epoch:]upstream[-revision]: the epoch ends at the FIRST
// colon, the revision starts at the LAST hyphen.
func dpkgSplit(v string) (epoch, upstream, revision string) {
	v = strings.TrimSpace(v)
	if i := strings.IndexByte(v, ':'); i >= 0 {
		epoch, v = v[:i], v[i+1:]
	}
	if i := strings.LastIndexByte(v, '-'); i >= 0 {
		v, revision = v[:i], v[i+1:]
	}
	return epoch, v, revision
}

// dpkgOrder is the weight of one character in the non-digit part of a
// version: "~" sorts before everything, even the end of the string; then the
// end (and a digit, which ends the non-digit part); then letters; then
// everything else.
func dpkgOrder(s string, i int) int {
	if i >= len(s) || isDigit(s[i]) {
		return 0
	}
	c := s[i]
	switch {
	case c == '~':
		return -1
	case isAlpha(c):
		return int(c)
	}
	return int(c) + 256
}

// dpkgVerrevcmp is dpkg's verrevcmp (lib/dpkg/version.c): alternate
// non-digit parts, compared by dpkgOrder, and digit parts, compared as
// numbers.
func dpkgVerrevcmp(a, b string) int {
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		for i < len(a) && !isDigit(a[i]) || j < len(b) && !isDigit(b[j]) {
			if ac, bc := dpkgOrder(a, i), dpkgOrder(b, j); ac != bc {
				return sign(ac - bc)
			}
			i++
			j++
		}
		for i < len(a) && a[i] == '0' {
			i++
		}
		for j < len(b) && b[j] == '0' {
			j++
		}
		first := 0
		for i < len(a) && isDigit(a[i]) && j < len(b) && isDigit(b[j]) {
			if first == 0 {
				first = int(a[i]) - int(b[j])
			}
			i++
			j++
		}
		if i < len(a) && isDigit(a[i]) {
			return 1
		}
		if j < len(b) && isDigit(b[j]) {
			return -1
		}
		if first != 0 {
			return sign(first)
		}
	}
	return 0
}

// dpkgCompare orders two Debian versions: epoch as a number (absent = 0),
// then the upstream part, then the revision (absent = "0").
func dpkgCompare(a, b string) int {
	ae, au, ar := dpkgSplit(a)
	be, bu, br := dpkgSplit(b)
	if c := dpkgVerrevcmp(ae, be); c != 0 { // an epoch is digits: verrevcmp is its numeric order
		return c
	}
	if c := dpkgVerrevcmp(au, bu); c != 0 {
		return c
	}
	return dpkgVerrevcmp(ar, br)
}

// ------------------------------------------------------------------ rpm

// rpmSplit is [epoch:]version[-release].
func rpmSplit(v string) (epoch, version, release string, hasEpoch, hasRelease bool) {
	v = strings.TrimSpace(v)
	if i := strings.IndexByte(v, ':'); i >= 0 {
		epoch, v, hasEpoch = v[:i], v[i+1:], true
	}
	if i := strings.LastIndexByte(v, '-'); i >= 0 {
		v, release, hasRelease = v[:i], v[i+1:], true
	}
	return epoch, v, release, hasEpoch, hasRelease
}

// rpmVercmp is rpm's rpmvercmp (rpmio/rpmvercmp.c): segments of digits or
// of letters, separators ignored, a digit segment newer than a letter
// segment, "~" older than anything and "^" newer than the end but older
// than a further segment.
func rpmVercmp(a, b string) int {
	if a == b {
		return 0
	}
	sep := func(c byte) bool { return !isDigit(c) && !isAlpha(c) && c != '~' && c != '^' }
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		for i < len(a) && sep(a[i]) {
			i++
		}
		for j < len(b) && sep(b[j]) {
			j++
		}
		aTilde, bTilde := i < len(a) && a[i] == '~', j < len(b) && b[j] == '~'
		if aTilde || bTilde {
			if !aTilde {
				return 1
			}
			if !bTilde {
				return -1
			}
			i++
			j++
			continue
		}
		aCaret, bCaret := i < len(a) && a[i] == '^', j < len(b) && b[j] == '^'
		if aCaret || bCaret {
			switch {
			case i >= len(a):
				return -1
			case j >= len(b):
				return 1
			case !aCaret:
				return 1
			case !bCaret:
				return -1
			}
			i++
			j++
			continue
		}
		if i >= len(a) || j >= len(b) {
			break
		}
		si, sj := i, j
		num := isDigit(a[i])
		if num {
			for i < len(a) && isDigit(a[i]) {
				i++
			}
			for j < len(b) && isDigit(b[j]) {
				j++
			}
		} else {
			for i < len(a) && isAlpha(a[i]) {
				i++
			}
			for j < len(b) && isAlpha(b[j]) {
				j++
			}
		}
		sa, sb := a[si:i], b[sj:j]
		if sb == "" {
			// The segments are of different types: digits are newer.
			if num {
				return 1
			}
			return -1
		}
		if num {
			sa, sb = strings.TrimLeft(sa, "0"), strings.TrimLeft(sb, "0")
			if len(sa) != len(sb) {
				return sign(len(sa) - len(sb))
			}
		}
		if c := strings.Compare(sa, sb); c != 0 {
			return c
		}
	}
	switch {
	case i >= len(a) && j >= len(b):
		return 0
	case i < len(a):
		return 1
	}
	return -1
}

// rpmCompare orders two rpm versions. A side that names no epoch, or no
// release, does not decide on it: the census records <version>-<release>
// without the epoch, and a question like "older than 3.0.7" is about the
// version whatever the release.
func rpmCompare(a, b string) int {
	ae, av, ar, aHasE, aHasR := rpmSplit(a)
	be, bv, br, bHasE, bHasR := rpmSplit(b)
	if aHasE && bHasE {
		if c := rpmVercmp(ae, be); c != 0 {
			return c
		}
	}
	if c := rpmVercmp(av, bv); c != 0 {
		return c
	}
	if aHasR && bHasR {
		return rpmVercmp(ar, br)
	}
	return 0
}

// -------------------------------------------------------------- natural

// naturalCompare orders two strings the way a person orders versions: runs
// of digits as numbers, everything else byte by byte. Not a package
// manager's rule — the fallback, and the answer that used it says so.
func naturalCompare(a, b string) int {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if isDigit(a[i]) && isDigit(b[j]) {
			si, sj := i, j
			for i < len(a) && isDigit(a[i]) {
				i++
			}
			for j < len(b) && isDigit(b[j]) {
				j++
			}
			na, nb := strings.TrimLeft(a[si:i], "0"), strings.TrimLeft(b[sj:j], "0")
			if len(na) != len(nb) {
				return sign(len(na) - len(nb))
			}
			if c := strings.Compare(na, nb); c != 0 {
				return c
			}
			continue
		}
		if a[i] != b[j] {
			return sign(int(a[i]) - int(b[j]))
		}
		i++
		j++
	}
	return sign((len(a) - i) - (len(b) - j))
}
