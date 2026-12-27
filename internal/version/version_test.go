package version

import "testing"

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.2.2", "1.2.1", 1},
		{"1.2.1", "1.2.2", -1},
		{"1.2.2", "1.2.2", 0},
		{"v1.2.2", "1.2.2", 0},
		{"1.2.10", "1.2.9", 1},
		{"1.10.0", "1.9.9", 1},
		{"2.0.0", "1.99.99", 1},
		{"1.2.3", "1.2.3-rc.1", 1},
		{"1.2.3-rc.1", "1.2.3", -1},
		{"1.2.3-rc.10", "1.2.3-rc.2", 1},
		{"1.2.3-rc.1", "1.2.3-beta.9", 1},
		{"1.2.3-alpha", "1.2.3-alpha.1", -1},
		{"1.2.3-1", "1.2.3-alpha", -1},
		{"1.2.3-rc.1", "1.2.2", 1},
		{"1.2.3+build.7", "1.2.3", 0},
		{"1.2.3-rc.1+build", "1.2.3-rc.1", 0},
	} {
		got, ok := Compare(c.a, c.b)
		if !ok || got != c.want {
			t.Errorf("Compare(%q, %q) = %d, %v; want %d, true", c.a, c.b, got, ok, c.want)
		}
	}
}

func TestCompareRefusesWhatItCannotRead(t *testing.T) {
	for _, c := range [][2]string{
		{"dev", "1.2.2"},
		{"1.2.2", ""},
		{"1.2", "1.2.2"},
		{"1.2.2.1", "1.2.2"},
		{"1.x.2", "1.2.2"},
		{"1.2.2-", "1.2.2"},
		{"1.2.2-rc..1", "1.2.2"},
	} {
		if _, ok := Compare(c[0], c[1]); ok {
			t.Errorf("Compare(%q, %q) must report it cannot compare", c[0], c[1])
		}
	}
}
