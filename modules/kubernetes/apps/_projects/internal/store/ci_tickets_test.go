package store

// Pure unit tests for the CI-main ticket rules (INFRA-71-C). The DB-backed
// end-to-end cases live in internal/mcp/ci_tickets_db_test.go so the boundary
// math, error wording and coverage decisions are exercised even without
// PROJECTS_TEST_DATABASE_URL.

import (
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
)

func TestCITicketFingerprintsRequiresLabelAndValidLines(t *testing.T) {
	if fps, err := ciTicketFingerprints([]string{"bug"}, "no fingerprint"); err != nil || len(fps) != 0 {
		t.Fatalf("ticket without ci-main label: fps=%v err=%v", fps, err)
	}
	for _, body := range []string{"", "## Goal\nno fingerprint line\n", "CI-Fingerprint: ci:bad\n"} {
		if _, err := ciTicketFingerprints([]string{model.LabelCIMain}, body); err == nil {
			t.Fatalf("label ci-main with body %q unexpectedly accepted", body)
		} else if !strings.Contains(err.Error(), "ci-main") {
			t.Fatalf("error %q should name label ci-main", err)
		}
	}
	fps, err := ciTicketFingerprints([]string{model.LabelCIMain}, "CI-Fingerprint: ci:owner/repo:main:eval:nixbot/nix-eval\n")
	if err != nil || len(fps) != 1 || fps[0].Raw != "ci:owner/repo:main:eval:nixbot/nix-eval" {
		t.Fatalf("valid ci-main ticket: fps=%v err=%v", fps, err)
	}
}

func TestCheckCIFingerprintCoverage(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	window := 7 * 24 * time.Hour
	fp := "ci:owner/repo:main:build:nixbot/nix-build"
	other := "ci:owner/repo:main:eval:nixbot/nix-eval"

	open := model.FingerprintCoverage{
		Fingerprint: fp, TicketID: "t-open", TicketKey: "INFRA-10", Status: model.StatusInReview,
	}
	if err := checkCIFingerprintCoverage(map[string]model.FingerprintCoverage{fp: open}, []string{fp}, "", now, window); err == nil {
		t.Fatal("open duplicate unexpectedly allowed")
	} else if !strings.Contains(err.Error(), "INFRA-10") || !strings.Contains(err.Error(), "open ticket") {
		t.Fatalf("open duplicate error should name covering ticket: %v", err)
	}
	// Updating the covering ticket itself does not collide with itself.
	if err := checkCIFingerprintCoverage(map[string]model.FingerprintCoverage{fp: open}, []string{fp}, "t-open", now, window); err != nil {
		t.Fatalf("ticket collided with itself: %v", err)
	}

	recent := now.Add(-(6*24 + 23) * time.Hour)
	wont := model.FingerprintCoverage{
		Fingerprint: other, TicketID: "t-wf", TicketKey: "INFRA-11", Status: model.StatusWontFix, ClosedAt: &recent,
	}
	err := checkCIFingerprintCoverage(map[string]model.FingerprintCoverage{other: wont}, []string{other}, "", now, window)
	if err == nil || !strings.Contains(err.Error(), "INFRA-11") || !strings.Contains(err.Error(), "wontfix ticket") {
		t.Fatalf("recent wontfix duplicate: %v", err)
	}

	expired := now.Add(-7*24*time.Hour - time.Minute)
	wontClosed := model.FingerprintCoverage{
		Fingerprint: other, TicketID: "t-wf", TicketKey: "INFRA-11", Status: model.StatusWontFix, ClosedAt: &expired,
	}
	if err := checkCIFingerprintCoverage(map[string]model.FingerprintCoverage{other: wontClosed}, []string{other}, "", now, window); err != nil {
		t.Fatalf("expired wontfix should not cover: %v", err)
	}
	done := model.FingerprintCoverage{Fingerprint: fp, TicketID: "t-done", TicketKey: "INFRA-12", Status: model.StatusDone}
	if err := checkCIFingerprintCoverage(map[string]model.FingerprintCoverage{fp: done}, []string{fp}, "", now, window); err != nil {
		t.Fatalf("done ticket should not cover a recurrence: %v", err)
	}
}

func TestCountCICreatedWithinBoundary(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	window := 24 * time.Hour
	cutoff := now.Add(-window)
	cases := []struct {
		at   time.Time
		want int
	}{
		{now, 1},
		{cutoff.Add(time.Nanosecond), 1}, // just inside
		{cutoff, 0},                      // exactly 24h ago: outside (rolling boundary)
		{cutoff.Add(-time.Nanosecond), 0},
	}
	for _, tc := range cases {
		if got := countCICreatedWithin([]time.Time{tc.at}, now, window); got != tc.want {
			t.Fatalf("created at %s: got %d, want %d", tc.at, got, tc.want)
		}
	}
	if got := countCICreatedWithin(nil, now, window); got != 0 {
		t.Fatalf("no tickets: got %d", got)
	}
}

func TestCICapsBoundaryAndErrors(t *testing.T) {
	if err := checkCIMainTicketCap(2, 3, "infra"); err != nil {
		t.Fatalf("2 existing under cap 3 should allow the 3rd: %v", err)
	}
	err := checkCIMainTicketCap(3, 3, "infra")
	if err == nil {
		t.Fatal("3 existing at cap 3 must refuse the 4th")
	}
	for _, want := range []string{"infra", "cap 3", "24h"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("cap error %q missing %q", err, want)
		}
	}
	if err := checkCIPerPassCap(0, 1); err != nil {
		t.Fatalf("first ticket in a pass should be allowed: %v", err)
	}
	if err := checkCIPerPassCap(1, 1); err == nil || !strings.Contains(err.Error(), "per pass") {
		t.Fatalf("second ticket in a pass: %v", err)
	}
}
