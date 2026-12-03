package daemon

import (
	"strings"
	"testing"
)

func TestValidateName(t *testing.T) {
	valid := []string{"build", "spectral-willow", "gpu-run-2", "a", strings.Repeat("x", 32)}
	for _, n := range valid {
		if err := ValidateName(n); err != nil {
			t.Errorf("ValidateName(%q) = %v, want nil", n, err)
		}
	}

	invalid := []string{
		"",                      // empty
		strings.Repeat("x", 33), // too long
		"Build",                 // uppercase
		"2fast",                 // starts with digit
		"-lead",                 // starts with hyphen
		"has space",             // space
		"has_underscore",        // underscore
		"deadbeef",              // SID-shaped: 8 hex chars must be rejected
		"0abc12ef",              // SID-shaped (starts with digit anyway)
	}
	for _, n := range invalid {
		if err := ValidateName(n); err == nil {
			t.Errorf("ValidateName(%q) = nil, want error", n)
		}
	}
}

func TestGenerateNameShapeAndUniqueness(t *testing.T) {
	taken := map[string]bool{}
	for i := 0; i < 100; i++ {
		name := generateName(func(n string) bool { return taken[n] })
		if taken[name] {
			t.Fatalf("generateName returned already-taken name %q", name)
		}
		taken[name] = true
		if err := ValidateName(name); err != nil {
			t.Fatalf("generated name %q fails its own validation: %v", name, err)
		}
		if isHexSID(name) {
			t.Fatalf("generated name %q is SID-shaped", name)
		}
	}
}

func TestControllerAssignsUniqueNames(t *testing.T) {
	c := NewController(t.TempDir())
	// Sessions without shells: naming happens at registration and doesn't
	// touch the PTY, so bare structs are enough here.
	a := &Session{SID: "aaaaaaaa"}
	b := &Session{SID: "bbbbbbbb"}
	c.AddSession(a)
	c.AddSession(b)
	if a.Name == "" || b.Name == "" {
		t.Fatalf("sessions not auto-named: %q, %q", a.Name, b.Name)
	}
	if a.Name == b.Name {
		t.Fatalf("duplicate auto-generated names: %q", a.Name)
	}

	// Explicit duplicate must be rejected by the limited (spawn) path.
	dup := &Session{SID: "cccccccc", Name: a.Name}
	if err := c.AddSessionLimited(dup, 16); err == nil {
		t.Fatalf("AddSessionLimited accepted duplicate name %q", a.Name)
	}

	// Lookup by name resolves to the right session.
	got, ok := c.GetSessionByName(b.Name)
	if !ok || got.SID != b.SID {
		t.Fatalf("GetSessionByName(%q) = %v, %v; want SID %s", b.Name, got, ok, b.SID)
	}
}
