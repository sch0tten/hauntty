package protocol

import (
	"reflect"
	"testing"
)

func TestCleanUnitAndPackageNames(t *testing.T) {
	got, err := CleanUnitNames([]string{" nginx ", "getty@tty1.service", "nginx.service", "data.mount", ""})
	if err != nil || !reflect.DeepEqual(got, []string{"data.mount", "getty@tty1.service", "nginx.service"}) {
		t.Errorf("CleanUnitNames = %v, %v", got, err)
	}
	for _, bad := range []string{"--now", "a b", "x;reboot", "$(id)", "-.mount", "a/b"} {
		if _, err := CleanUnitNames([]string{bad}); err == nil {
			t.Errorf("unit name %q must be refused", bad)
		}
	}
	pk, err := CleanPackageNames([]string{"openssl", " libssl3:amd64", "g++", "openssl", "python3.12", ""})
	if err != nil || !reflect.DeepEqual(pk, []string{"g++", "libssl3:amd64", "openssl", "python3.12"}) {
		t.Errorf("CleanPackageNames = %v, %v", pk, err)
	}
	for _, bad := range []string{"open*", "-rf", "OpenSSL", "a b", "x;y", "$(id)", "lib?", ".hidden"} {
		if _, err := CleanPackageNames([]string{bad}); err == nil {
			t.Errorf("package name %q must be refused (exact names only)", bad)
		}
	}
}
