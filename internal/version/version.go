// Package version holds the single agent version. It is reported on every
// heartbeat (master-plan task 21) so the manager page can show which build a
// venue is running, and it is what the self-updater compares a release tag
// against (master-plan task 47).
package version

import "strings"

// Version is the bridge build identity sent to Orderly on every heartbeat.
//
// It is a VAR, not a const, because release.yml stamps the tag into it:
//
//	-ldflags "-X github.com/xyz/orderly-print-bridge/internal/version.Version=1.2.5"
//
// A `-X` on a const is silently ignored by the linker, which is how a release
// binary ends up reporting the developer's placeholder for a year. The default
// below is what an unstamped `go build` produces; bump it in the same commit as
// any behaviour change the server may need to reason about.
var Version = "1.2.5"

// UserAgent is the HTTP User-Agent every agent call carries. A func, not a
// const, so it follows a stamped Version instead of freezing the default at
// compile time.
func UserAgent() string { return "orderly-print-bridge/" + Version }

// Major returns the leading major number of Version (1 for "1.1.0", "v1.1.0"
// and "1.1.0-dev"), or 0 when it cannot be read.
//
// The self-updater refuses anything outside this major line: a v2 is a decision
// an operator makes, never something a nightly timer downloads onto a counter.
func Major(v string) int {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, ".-+"); i >= 0 {
		v = v[:i]
	}
	if v == "" {
		return 0
	}
	n := 0
	for _, r := range v {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// Compare orders two versions by semantic-version precedence: -1 when a is
// older than b, 0 when equal, +1 when newer. A leading "v" and "+build"
// metadata are ignored; a pre-release ("1.2.3-rc.1") is older than its release
// ("1.2.3"), and pre-release identifiers compare numerically when both are
// numbers ("rc.2" < "rc.10"), otherwise as text, and a shorter set of
// identifiers that is a prefix of a longer one is older. ok is false when
// either is not MAJOR.MINOR.PATCH with numeric parts; then nothing may be
// installed on the strength of the comparison.
func Compare(a, b string) (cmp int, ok bool) {
	pa, oka := parse(a)
	pb, okb := parse(b)
	if !oka || !okb {
		return 0, false
	}
	for i := range 3 {
		if c := compareInt(pa.core[i], pb.core[i]); c != 0 {
			return c, true
		}
	}
	switch {
	case len(pa.pre) == 0 && len(pb.pre) == 0:
		return 0, true
	case len(pa.pre) == 0:
		return 1, true
	case len(pb.pre) == 0:
		return -1, true
	}
	for i := 0; i < len(pa.pre) && i < len(pb.pre); i++ {
		if c := comparePre(pa.pre[i], pb.pre[i]); c != 0 {
			return c, true
		}
	}
	return compareInt(len(pa.pre), len(pb.pre)), true
}

type semver struct {
	core [3]int
	pre  []string
}

func parse(v string) (semver, bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	var s semver
	core, pre, hasPre := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return s, false
	}
	for i, p := range parts {
		n, ok := number(p)
		if !ok {
			return s, false
		}
		s.core[i] = n
	}
	if hasPre {
		s.pre = strings.Split(pre, ".")
		for _, id := range s.pre {
			if id == "" {
				return s, false
			}
		}
	}
	return s, true
}

// number reads a non-empty run of ASCII digits.
func number(s string) (int, bool) {
	if s == "" || len(s) > 9 {
		return 0, false
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int(r-'0')
	}
	return n, true
}

func compareInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// comparePre: numeric identifiers compare as numbers and sort before
// alphanumeric ones, which compare as text (semver 2.0.0, rule 11).
func comparePre(a, b string) int {
	na, oka := number(a)
	nb, okb := number(b)
	switch {
	case oka && okb:
		return compareInt(na, nb)
	case oka:
		return -1
	case okb:
		return 1
	}
	return strings.Compare(a, b)
}
