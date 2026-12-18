package model

import (
	"slices"
	"testing"
	"time"
)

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

func TestPullRequestSummary(t *testing.T) {
	checked := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	pr := PullRequest{
		PRURL: "https://github.com/shamrocksystems/infrastructure/pull/217", TicketID: "t1", Number: 217,
		HeadRef: "agent/infra-129", HeadSHA: "head", BaseRef: "main", BaseSHA: "base",
		Draft: false, Author: "app/shamrock-agents", Mergeable: MergeableMergeable,
		GitHubLabels: []string{"ci:ready", "other"}, CheckedAt: &checked,
	}
	s := pr.Summary()
	if s == nil || s.Number != 217 || s.HeadSHA != "head" || s.BaseSHA != "base" ||
		s.Mergeable != MergeableMergeable || s.Draft ||
		!slices.Equal(s.GitHubLabels, []string{"ci:ready", "other"}) ||
		!s.HasGitHubLabel("ci:ready") || s.HasGitHubLabel("missing") ||
		s.CheckedAt == nil || !s.CheckedAt.Equal(checked) {
		t.Fatalf("Summary = %+v", s)
	}
	// A nil label slice still marshals as [] for github_labels.
	bare := (PullRequest{PRURL: pr.PRURL, Number: 1, Mergeable: MergeableUnknown}).Summary()
	if bare.GitHubLabels == nil || len(bare.GitHubLabels) != 0 {
		t.Fatalf("bare Summary labels = %#v", bare.GitHubLabels)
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
