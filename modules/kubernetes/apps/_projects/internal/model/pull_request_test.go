package model

import "testing"

func TestCanonicalPRURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/ShamrockSystems/infrastructure/pull/113":       "https://github.com/shamrocksystems/infrastructure/pull/113",
		"https://github.com/ShamrockSystems/infrastructure/pull/113/files": "https://github.com/shamrocksystems/infrastructure/pull/113",
		" https://GITHUB.com/O/R/pull/9/#discussion_r1 ":                   "https://github.com/o/r/pull/9",
		"http://github.com/o/r.git/pull/9":                                 "https://github.com/o/r/pull/9",
	} {
		if got := CanonicalPRURL(in); got != want {
			t.Fatalf("CanonicalPRURL(%q) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"", "https://github.com/o/r/issues/9", "https://github.com/o/r/pull/x", "https://github.com/o/r/pull/0", "ftp://github.com/o/r/pull/1"} {
		if got := CanonicalPRURL(in); got != "" {
			t.Fatalf("CanonicalPRURL(%q) = %q, want empty", in, got)
		}
	}
}

func TestMergeableValid(t *testing.T) {
	for _, m := range []Mergeable{MergeableMergeable, MergeableConflicting, MergeableUnknown} {
		if !m.Valid() {
			t.Fatalf("%q should be valid", m)
		}
	}
	for _, m := range []Mergeable{"", "conflicting", "DIRTY"} {
		if m.Valid() {
			t.Fatalf("%q should be invalid", m)
		}
	}
}
