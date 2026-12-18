package model

import (
	"strings"
	"testing"
	"time"
)

func TestParseCIFingerprintValid(t *testing.T) {
	cases := []struct {
		raw, repo, branch, kind, name string
	}{
		{"ci:ShamrockSystems/infrastructure:main:eval:nixbot/nix-eval", "ShamrockSystems/infrastructure", "main", "eval", "nixbot/nix-eval"},
		{"ci:ShamrockSystems/infrastructure:main:build:nixbot/nix-build github:ShamrockSystems/infrastructure#checks.foo", "ShamrockSystems/infrastructure", "main", "build", "nixbot/nix-build github:ShamrockSystems/infrastructure#checks.foo"},
		{"ci:owner/repo:release/1.2:effect:nixbot/effect", "owner/repo", "release/1.2", "effect", "nixbot/effect"},
		{"ci:owner/repo:main:suite:suite", "owner/repo", "main", "suite", "suite"},
		{"ci:owner/repo:main:stuck:no_checks", "owner/repo", "main", "stuck", "no_checks"},
		{"ci:owner/repo:main:stuck:build", "owner/repo", "main", "stuck", "build"},
		// surrounding spaces are trimmed, colon in name is preserved
		{"  ci:owner/repo:main:effect:nixbot/effect github:org/repo#a  ", "owner/repo", "main", "effect", "nixbot/effect github:org/repo#a"},
	}
	for _, tc := range cases {
		fp, err := ParseCIFingerprint(tc.raw)
		if err != nil {
			t.Fatalf("ParseCIFingerprint(%q): %v", tc.raw, err)
		}
		if fp.Raw != strings.TrimSpace(tc.raw) || fp.Repo != tc.repo || fp.Branch != tc.branch || fp.Kind != tc.kind || fp.Name != tc.name {
			t.Fatalf("ParseCIFingerprint(%q) = %+v", tc.raw, fp)
		}
	}
}

func TestParseCIFingerprintMalformed(t *testing.T) {
	cases := []struct {
		raw, want string
	}{
		{"", "empty fingerprint"},
		{"ci:owner/repo:main:eval", "malformed fingerprint"},
		{"github:owner/repo:main:eval:name", "must start with"},
		{"ci:owner/repo:main:bogus:name", "kind"},
		{"ci:owner:main:eval:name", "repo must be"},
		{"ci:owner/repo/extra:main:eval:name", "repo must be"},
		{"ci:owner/repo withspace:main:eval:name", "repo must be"},
		{"ci:owner/repo::eval:name", "branch must be"},
		{"ci:owner/repo:ma in:eval:name", "branch must be"},
		{"ci:owner/repo:main:eval:   ", "name must be"},
		{"ci:owner/repo:main:eval:na\x01me", "control"},
	}
	for _, tc := range cases {
		_, err := ParseCIFingerprint(tc.raw)
		if err == nil {
			t.Fatalf("ParseCIFingerprint(%q) unexpectedly succeeded", tc.raw)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("ParseCIFingerprint(%q) error = %q, want substring %q", tc.raw, err, tc.want)
		}
	}
}

func TestParseCIFingerprintsBody(t *testing.T) {
	body := strings.Join([]string{
		"## Goal",
		"CI on main is red.",
		"CI-Fingerprint: ci:ShamrockSystems/infrastructure:main:eval:nixbot/nix-eval",
		"  CI-Fingerprint: ci:ShamrockSystems/infrastructure:main:build:nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x  ",
		"CI-Fingerprint: ci:ShamrockSystems/infrastructure:main:eval:nixbot/nix-eval",
		"Notes mention CI-Fingerprint: only at a line start counts.",
	}, "\r\n")
	fps, err := ParseCIFingerprints(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(fps) != 2 || fps[0].Kind != "eval" || fps[1].Kind != "build" {
		t.Fatalf("parsed fingerprints = %+v", fps)
	}
	if got := len(ExtractCIFingerprints(body)); got != 2 {
		t.Fatalf("ExtractCIFingerprints returned %d, want 2", got)
	}
}

func TestParseCIFingerprintsErrors(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"absent", "## Goal\nno lines here\n", "no \"CI-Fingerprint:\" line found"},
		{"empty value", "CI-Fingerprint:\n", "has no fingerprint"},
		{"malformed value", "## Goal\nCI-Fingerprint: ci:owner/repo:main:nope:x\n", "body_md line 2"},
		{"malformed header", "CI-Fingerprint ci:owner/repo:main:eval:x\n", "malformed"},
		{"bad value after valid", "CI-Fingerprint: ci:owner/repo:main:eval:x\nCI-Fingerprint: nope\n", "body_md line 2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCIFingerprints(tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseCIFingerprints error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestExtractCIFingerprintsLenient(t *testing.T) {
	body := "CI-Fingerprint: ci:owner/repo:main:eval:ok\nCI-Fingerprint: broken\nCI-Fingerprint: \nCI-Fingerprint: ci:owner/repo:main:suite:also-ok\n"
	fps := ExtractCIFingerprints(body)
	if len(fps) != 2 || fps[0].Raw != "ci:owner/repo:main:eval:ok" || fps[1].Raw != "ci:owner/repo:main:suite:also-ok" {
		t.Fatalf("ExtractCIFingerprints = %+v", fps)
	}
}

func TestFingerprintCoverageCoversAt(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	closed6d := now.Add(-(6*24 + 23) * time.Hour)
	closed7d := now.Add(-7 * 24 * time.Hour)
	closed7d1s := now.Add(-7*24*time.Hour - time.Second)

	open := FingerprintCoverage{Status: StatusInReview}
	if !open.CoversAt(now, DefaultCIFingerprintWontfixWindow) {
		t.Fatal("open ticket must cover")
	}
	if open.CoverageUntil(DefaultCIFingerprintWontfixWindow) != nil {
		t.Fatal("open ticket has no coverage expiry")
	}
	if (&FingerprintCoverage{Status: StatusDone}).CoversAt(now, DefaultCIFingerprintWontfixWindow) {
		t.Fatal("done ticket must not cover a recurrence")
	}
	if !(&FingerprintCoverage{Status: StatusWontFix, ClosedAt: &closed6d}).CoversAt(now, DefaultCIFingerprintWontfixWindow) {
		t.Fatal("wontfix closed 6d23h ago must still cover")
	}
	if (&FingerprintCoverage{Status: StatusWontFix, ClosedAt: &closed7d}).CoversAt(now, DefaultCIFingerprintWontfixWindow) {
		t.Fatal("wontfix closed exactly 7d ago must be expired")
	}
	if (&FingerprintCoverage{Status: StatusWontFix, ClosedAt: &closed7d1s}).CoversAt(now, DefaultCIFingerprintWontfixWindow) {
		t.Fatal("wontfix closed over 7d ago must be expired")
	}
	until := (&FingerprintCoverage{Status: StatusWontFix, ClosedAt: &closed6d}).CoverageUntil(DefaultCIFingerprintWontfixWindow)
	if until == nil || !until.Equal(closed6d.Add(DefaultCIFingerprintWontfixWindow)) {
		t.Fatalf("wontfix coverage until = %v", until)
	}
	// Fallback to updated_at when closed_at is absent.
	updated3d := now.Add(-3 * 24 * time.Hour)
	fb := FingerprintCoverage{Status: StatusWontFix, UpdatedAt: updated3d}
	if !fb.CoversAt(now, DefaultCIFingerprintWontfixWindow) {
		t.Fatal("wontfix without closed_at should fall back to updated_at")
	}
}
