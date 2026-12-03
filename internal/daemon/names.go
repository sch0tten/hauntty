package daemon

import (
	"crypto/rand"
	"fmt"
)

// Session names — memorable adjective-noun handles (docker-style, haunt-themed)
// generated daemon-side so every session carries a human-graspable alias to its
// SID. Agents address sessions by name (`-s spectral-willow`) without keeping
// their own SID bookkeeping; the daemon remains the single source of truth.

var nameAdjectives = [...]string{
	"spectral", "phantom", "misty", "silent", "hollow", "moonlit", "shadowy", "veiled",
	"pale", "drifting", "whispering", "haunted", "dusky", "eerie", "wailing", "gliding",
	"flickering", "foggy", "ashen", "ghostly", "mournful", "restless", "midnight", "gloomy",
	"spooky", "wandering", "howling", "creaking", "fading", "lurking", "twilight", "hushed",
}

var nameNouns = [...]string{
	"willow", "raven", "owl", "moth", "fox", "lantern", "harbor", "abbey",
	"marsh", "heron", "birch", "tower", "bramble", "crypt", "creek", "bell",
	"manor", "attic", "cellar", "grove", "wisp", "shade", "ember", "mirror",
	"candle", "gargoyle", "cauldron", "tomb", "crow", "bat", "spider", "pumpkin",
}

// randIndex returns a random index in [0, n). Modulo bias is irrelevant at
// this scale (name picking, not cryptography).
func randIndex(n int) int {
	b := make([]byte, 2)
	if _, err := rand.Read(b); err != nil {
		return 0
	}
	return (int(b[0])<<8 | int(b[1])) % n
}

// generateName returns an adjective-noun name for which taken() is false.
// With 1024 combinations and at most MaxSessions live sessions, a free name is
// found almost immediately; the suffix fallback is a practically-unreachable
// safety net.
func generateName(taken func(string) bool) string {
	for i := 0; i < 64; i++ {
		name := nameAdjectives[randIndex(len(nameAdjectives))] + "-" + nameNouns[randIndex(len(nameNouns))]
		if !taken(name) {
			return name
		}
	}
	return "session-" + randToken()[:6]
}

// ValidateName reports whether an explicit session name is usable: lowercase
// alphanumeric/hyphen, starting with a letter, at most 32 chars — and not
// SID-shaped (8 hex chars), so a name can never be mistaken for a session ID
// when resolving `-s <ref>`.
func ValidateName(name string) error {
	if len(name) == 0 || len(name) > 32 {
		return fmt.Errorf("session name must be 1-32 characters")
	}
	if name[0] < 'a' || name[0] > 'z' {
		return fmt.Errorf("session name must start with a lowercase letter")
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return fmt.Errorf("session name may only contain lowercase letters, digits, and hyphens")
		}
	}
	if isHexSID(name) {
		return fmt.Errorf("session name %q looks like a session ID (8 hex chars) — pick a different name", name)
	}
	return nil
}

// isHexSID reports whether s has the exact shape of a SID (8 lowercase hex).
func isHexSID(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
