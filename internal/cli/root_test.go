package cli

import (
	"testing"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"hauntty v1.9.3-7-ge18c6b0 (e18c6b0, x)", "hauntty v1.9.3 (1e26fe7, y)", 1},
		{"hauntty v1.9.3 (a, b)", "hauntty v1.10.0 (c, d)", -1},
		{"hauntty v1.10.0 (a, b)", "hauntty v1.10.0 (c, d)", 0},
		{"hauntty dev", "hauntty v1.10.0 (c, d)", 0},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
