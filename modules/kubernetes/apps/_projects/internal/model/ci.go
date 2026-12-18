// Main-CI ticket fingerprints (INFRA-71-C).
//
// A ticket labelled `ci-main` reports the failing main-branch CI items it
// covers through `CI-Fingerprint:` lines in its body:
//
//	CI-Fingerprint: ci:<owner/repo>:<branch>:<kind>:<name>
//
// with kind one of eval, build, effect, suite or stuck. One line per
// fingerprint, and a ticket may carry several. This file owns the label
// constant, the strict parser used when a ci-main ticket is created or
// edited, and the coverage value shared with the brief/get_ticket surfaces
// (INFRA-136) so every surface agrees on what a fingerprint is and how long
// a wontfix ticket covers it.
package model

import (
	"fmt"
	"strings"
	"time"
	"unicode"
)

const (
	// LabelCIMain marks a ticket that covers main-branch CI failures. The
	// store enforces its fingerprint, dedupe and cap rules on create/update.
	LabelCIMain = "ci-main"
	// CIFingerprintHeader prefixes each fingerprint line in a ticket body.
	CIFingerprintHeader = "CI-Fingerprint:"
	// CIFingerprintFormat is the human-readable format in parse errors.
	CIFingerprintFormat = "ci:<owner/repo>:<branch>:<kind>:<name>"
	// DefaultCIFingerprintWontfixWindow: a wontfix ticket keeps covering its
	// fingerprints for 7 days (operator decision 2026-12-18).
	DefaultCIFingerprintWontfixWindow = 7 * 24 * time.Hour
)

// CIFingerprintKinds are the allowed fingerprint kinds.
var CIFingerprintKinds = []string{"eval", "build", "effect", "suite", "stuck"}

// CIFingerprint is one parsed `CI-Fingerprint:` value. Raw is the trimmed
// canonical line value used as the coverage key everywhere.
type CIFingerprint struct {
	Raw    string
	Repo   string
	Branch string
	Kind   string
	Name   string
}

func (f CIFingerprint) String() string { return f.Raw }

func validCIFingerprintKind(k string) bool {
	for _, v := range CIFingerprintKinds {
		if k == v {
			return true
		}
	}
	return false
}

func validCIRepo(repo string) bool {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	for _, part := range parts {
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
				return false
			}
		}
	}
	return true
}

func hasCISpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// ParseCIFingerprint validates one fingerprint value (without the
// `CI-Fingerprint:` header). The name may contain colons and spaces (check
// names such as `nixbot/nix-build github:ShamrockSystems/...` do), so the
// first four colons delimit the fields and the rest is the name. Stuck
// fingerprints carry their phase in the name, e.g.
// `ci:ShamrockSystems/infrastructure:main:stuck:no_checks`.
func ParseCIFingerprint(v string) (CIFingerprint, error) {
	raw := strings.TrimSpace(v)
	if raw == "" {
		return CIFingerprint{}, fmt.Errorf("empty fingerprint; expected %s", CIFingerprintFormat)
	}
	parts := strings.SplitN(raw, ":", 5)
	if len(parts) != 5 {
		return CIFingerprint{}, fmt.Errorf("malformed fingerprint %q: expected %s", raw, CIFingerprintFormat)
	}
	if parts[0] != "ci" {
		return CIFingerprint{}, fmt.Errorf("malformed fingerprint %q: must start with \"ci:\"", raw)
	}
	repo, branch, kind := parts[1], parts[2], parts[3]
	name := strings.TrimSpace(parts[4])
	if !validCIRepo(repo) {
		return CIFingerprint{}, fmt.Errorf("malformed fingerprint %q: repo must be <owner/repo>", raw)
	}
	if branch == "" || hasCISpaceOrControl(branch) {
		return CIFingerprint{}, fmt.Errorf("malformed fingerprint %q: branch must be non-empty without spaces or control characters", raw)
	}
	if !validCIFingerprintKind(kind) {
		return CIFingerprint{}, fmt.Errorf("malformed fingerprint %q: kind %q must be one of eval|build|effect|suite|stuck", raw, kind)
	}
	if name == "" {
		return CIFingerprint{}, fmt.Errorf("malformed fingerprint %q: name must be non-empty", raw)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return CIFingerprint{}, fmt.Errorf("malformed fingerprint %q: name contains control characters", raw)
		}
	}
	return CIFingerprint{Raw: raw, Repo: repo, Branch: branch, Kind: kind, Name: name}, nil
}

func ciFingerprintHeaderValue(rawLine string) (value string, hasHeader bool, malformedHeader bool) {
	line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
	if strings.HasPrefix(line, CIFingerprintHeader) {
		return strings.TrimSpace(strings.TrimPrefix(line, CIFingerprintHeader)), true, false
	}
	// Catch obvious typos of the header itself (`CI-Fingerprint <fp>`,
	// lowercase header without the colon) so they are reported as malformed
	// rather than silently ignored when another valid line exists.
	if strings.HasPrefix(strings.ToLower(line), "ci-fingerprint") {
		return line, false, true
	}
	return "", false, false
}

// ParseCIFingerprints strictly extracts every `CI-Fingerprint:` line from a
// ticket body. It rejects absent, empty or malformed lines with an error
// naming the line (or the header format when none is present). Duplicate
// values are collapsed while keeping first-seen order.
func ParseCIFingerprints(body string) ([]CIFingerprint, error) {
	lines := strings.Split(body, "\n")
	out := []CIFingerprint{}
	seen := map[string]bool{}
	for i, rawLine := range lines {
		lineNo := i + 1
		value, hasHeader, malformedHeader := ciFingerprintHeaderValue(rawLine)
		if malformedHeader {
			return nil, fmt.Errorf("body_md line %d: malformed %q line: expected %q followed by %s", lineNo, strings.TrimSpace(rawLine), CIFingerprintHeader, CIFingerprintFormat)
		}
		if !hasHeader {
			continue
		}
		if value == "" {
			return nil, fmt.Errorf("body_md line %d: %q has no fingerprint; expected %s", lineNo, CIFingerprintHeader, CIFingerprintFormat)
		}
		fp, err := ParseCIFingerprint(value)
		if err != nil {
			return nil, fmt.Errorf("body_md line %d: %w", lineNo, err)
		}
		if !seen[fp.Raw] {
			seen[fp.Raw] = true
			out = append(out, fp)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no %q line found; a %q ticket needs at least one line %q (%s)", CIFingerprintHeader, LabelCIMain, CIFingerprintHeader, CIFingerprintFormat)
	}
	return out, nil
}

// ExtractCIFingerprints leniently returns every valid fingerprint in body,
// ignoring malformed lines. Coverage reads use it so an older or manually
// edited ticket still covers the fingerprints it has in valid form; the
// create/update path still uses the strict parser.
func ExtractCIFingerprints(body string) []CIFingerprint {
	out := []CIFingerprint{}
	seen := map[string]bool{}
	for _, rawLine := range strings.Split(body, "\n") {
		value, hasHeader, malformedHeader := ciFingerprintHeaderValue(rawLine)
		if malformedHeader || !hasHeader || value == "" {
			continue
		}
		fp, err := ParseCIFingerprint(value)
		if err != nil {
			continue
		}
		if !seen[fp.Raw] {
			seen[fp.Raw] = true
			out = append(out, fp)
		}
	}
	return out
}

// FingerprintCoverage is the ticket that covers one fingerprint for dedupe
// and brief/get_ticket coverage reads (INFRA-136). Open tickets cover always;
// a wontfix ticket covers for the 7-day window after it closed; a done ticket
// never covers a recurrence.
type FingerprintCoverage struct {
	Fingerprint string       `json:"fingerprint"`
	TicketID    string       `json:"ticket_id"`
	TicketKey   string       `json:"ticket_key"`
	Status      TicketStatus `json:"status"`
	ClosedAt    *time.Time   `json:"closed_at,omitempty"`
	UpdatedAt   time.Time    `json:"updated_at,omitempty"`
	CreatedAt   time.Time    `json:"created_at,omitempty"`
	CoversUntil *time.Time   `json:"covers_until,omitempty"`
}

// WontfixAt is when a wontfix ticket stopped being open. closed_at is set on
// transition; updated_at/created_at are fallbacks for rows without it.
func (c FingerprintCoverage) WontfixAt() time.Time {
	if c.ClosedAt != nil {
		return *c.ClosedAt
	}
	if !c.UpdatedAt.IsZero() {
		return c.UpdatedAt
	}
	return c.CreatedAt
}

// CoversAt reports whether this ticket covers its fingerprint at now. Done
// tickets never cover; wontfix coverage expires strictly after window (7d by
// default); every other (open) status covers.
func (c FingerprintCoverage) CoversAt(now time.Time, window time.Duration) bool {
	if c.Status == StatusDone {
		return false
	}
	if c.Status != StatusWontFix {
		return true
	}
	if window <= 0 {
		window = DefaultCIFingerprintWontfixWindow
	}
	return now.Before(c.WontfixAt().Add(window))
}

// CoverageUntil returns the expiry instant for a wontfix ticket, or nil for an
// open ticket (which has no expiry).
func (c FingerprintCoverage) CoverageUntil(window time.Duration) *time.Time {
	if c.Status != StatusWontFix {
		return nil
	}
	if window <= 0 {
		window = DefaultCIFingerprintWontfixWindow
	}
	until := c.WontfixAt().Add(window)
	return &until
}
