// CI-main ticket fingerprints, dedupe and caps (INFRA-71-C).
//
// The store owns the enforcement so every surface (MCP create_ticket/update_ticket,
// the web UI and direct store callers) sees the same rules:
//
//   - A ticket labelled ci-main has at least one valid `CI-Fingerprint:` line
//     in its body; absent or malformed lines are refused on create and update.
//   - A fingerprint covered by an open ticket is refused, naming the covering
//     ticket. A wontfix ticket covers for 7 days after closing; a done ticket
//     does not cover a recurrence.
//   - At most 3 ci-main tickets per project per rolling 24 hours, and at most
//     1 new ci-main ticket per orchestrator pass (operator decisions
//     2026-12-18).
//   - update_ticket cannot bypass those rules: adding the ci-main label runs
//     the same checks, editing a ci-main ticket re-validates its fingerprints
//     and coverage, and fingerprints/reserved label cannot be stripped off an
//     existing ci-main ticket.
//
// Coverage is parsed from the ticket bodies on read (no link table to drift);
// FingerprintCoverage is the shared helper brief/get_ticket (INFRA-136) call.
package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/model"
)

const (
	// DefaultMaxCIMainPer24h is the rolling 24h creation cap per project.
	DefaultMaxCIMainPer24h = 3
	// DefaultMaxCIPerPass is the new ci-main ticket cap per orchestrator pass.
	DefaultMaxCIPerPass = 1
	// ciMainCapWindow is the rolling cap window.
	ciMainCapWindow = 24 * time.Hour
)

// MaxCIMainPer24h, CIMainWontfixWindow and MaxCIPerPass are settable for
// config wiring/tests; zero means the defaults above.
type CISettings struct {
	MaxPer24h       int
	WontfixCoverage time.Duration
	MaxPerPass      int
}

func defaultCISettings() CISettings {
	return CISettings{
		MaxPer24h:       DefaultMaxCIMainPer24h,
		WontfixCoverage: model.DefaultCIFingerprintWontfixWindow,
		MaxPerPass:      DefaultMaxCIPerPass,
	}
}

func (s *Store) ciSettings() CISettings {
	out := defaultCISettings()
	if s == nil {
		return out
	}
	if s.MaxCIMainPer24h > 0 {
		out.MaxPer24h = s.MaxCIMainPer24h
	}
	if s.CIMainWontfixCoverage > 0 {
		out.WontfixCoverage = s.CIMainWontfixCoverage
	}
	if s.MaxCIPerPass > 0 {
		out.MaxPerPass = s.MaxCIPerPass
	}
	return out
}

// FingerprintCoverage resolves each currently covered fingerprint in a
// project to its covering ticket: open ci-main tickets always cover, wontfix
// tickets only within the 7-day window, done tickets never cover. It is the
// shared coverage helper for brief and get_ticket in INFRA-136.
func (s *Store) FingerprintCoverage(ctx context.Context, projectSlug string, now time.Time) (map[string]model.FingerprintCoverage, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return fingerprintCoverageQuery(ctx, s.pool, projectSlug, now, s.ciSettings().WontfixCoverage)
}

// CoveringTicketForFingerprint returns the ticket covering fingerprint at now,
// or nil when no open/recent-wontfix ci-main ticket covers it.
func (s *Store) CoveringTicketForFingerprint(ctx context.Context, projectSlug, fingerprint string, now time.Time) (*model.FingerprintCoverage, error) {
	cov, err := s.FingerprintCoverage(ctx, projectSlug, now)
	if err != nil {
		return nil, err
	}
	c, ok := cov[strings.TrimSpace(fingerprint)]
	if !ok {
		return nil, nil
	}
	return &c, nil
}

// CIMainWontfixWindow returns the configured wontfix coverage duration.
func (s *Store) CIMainWontfixWindow() time.Duration {
	return s.ciSettings().WontfixCoverage
}

func ciTicketFingerprints(labels []string, body string) ([]model.CIFingerprint, error) {
	if !containsLabel(labels, model.LabelCIMain) {
		return nil, nil
	}
	fps, err := model.ParseCIFingerprints(body)
	if err != nil {
		return nil, fmt.Errorf("ticket has label %q: %w", model.LabelCIMain, err)
	}
	return fps, nil
}

func containsLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

func ciFingerprintStrings(fps []model.CIFingerprint) []string {
	out := make([]string, len(fps))
	for i, fp := range fps {
		out[i] = fp.Raw
	}
	return out
}

// fingerprintCoverageQuery parses all open and wontfix ci-main tickets in the
// project and keeps the ticket covering each fingerprint at now. Query rows
// are ordered open-first/oldest-first so deterministic precedence is open
// over wontfix, then earlier ticket.
func fingerprintCoverageQuery(ctx context.Context, q querier, projectSlug string, now time.Time, window time.Duration) (map[string]model.FingerprintCoverage, error) {
	rows, err := q.Query(ctx, `
		SELECT t.id, t.key, t.status, t.body_md, t.closed_at, t.updated_at, t.created_at
		FROM tickets t
		JOIN projects p ON p.id = t.project_id
		WHERE p.slug = $1
		  AND t.labels @> '["ci-main"]'::jsonb
		  AND t.status <> 'done'
		ORDER BY CASE WHEN t.status = 'wontfix' THEN 1 ELSE 0 END, t.created_at, t.key
	`, projectSlug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]model.FingerprintCoverage{}
	for rows.Next() {
		var id, key, body string
		var status model.TicketStatus
		var closedAt *time.Time
		var updatedAt, createdAt time.Time
		if err := rows.Scan(&id, &key, &status, &body, &closedAt, &updatedAt, &createdAt); err != nil {
			return nil, err
		}
		for _, fp := range model.ExtractCIFingerprints(body) {
			cov := model.FingerprintCoverage{
				Fingerprint: fp.Raw,
				TicketID:    id,
				TicketKey:   key,
				Status:      status,
				ClosedAt:    closedAt,
				UpdatedAt:   updatedAt,
				CreatedAt:   createdAt,
			}
			if !cov.CoversAt(now, window) {
				continue
			}
			cov.CoversUntil = cov.CoverageUntil(window)
			if _, exists := out[fp.Raw]; !exists {
				out[fp.Raw] = cov
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// checkCIFingerprintCoverage applies the open/recent-wontfix coverage rule to
// parsed fingerprints, ignoring excludeTicketID (the ticket being updated).
func checkCIFingerprintCoverage(cov map[string]model.FingerprintCoverage, fps []string, excludeTicketID string, now time.Time, window time.Duration) error {
	for _, fp := range fps {
		c, ok := cov[fp]
		if !ok || c.TicketID == excludeTicketID || !c.CoversAt(now, window) {
			continue
		}
		if c.Status == model.StatusWontFix {
			until := c.CoverageUntil(window)
			when := "within 7 days"
			if until != nil {
				when = "until " + until.UTC().Format(time.RFC3339)
			}
			return fmt.Errorf("fingerprint %s is covered by wontfix ticket %s (%s)", fp, c.TicketKey, when)
		}
		return fmt.Errorf("fingerprint %s is already covered by open ticket %s (%s)", fp, c.TicketKey, c.Status)
	}
	return nil
}

// countCICreatedWithin counts ticket creation times in the rolling window.
// The boundary is strict: a ticket created exactly window ago is outside.
func countCICreatedWithin(created []time.Time, now time.Time, window time.Duration) int {
	cutoff := now.Add(-window)
	n := 0
	for _, t := range created {
		if t.After(cutoff) {
			n++
		}
	}
	return n
}

func checkCIMainTicketCap(count, max int, projectSlug string) error {
	if max <= 0 {
		max = DefaultMaxCIMainPer24h
	}
	if count >= max {
		return fmt.Errorf("ci-main ticket cap reached: project %s already has %d ci-main tickets in the last 24h (cap %d per rolling 24h); wait before filing another", projectSlug, count, max)
	}
	return nil
}

func ciTicketCreationTimes(ctx context.Context, q querier, projectSlug, excludeTicketID string) ([]time.Time, error) {
	rows, err := q.Query(ctx, `
		SELECT t.created_at
		FROM tickets t
		JOIN projects p ON p.id = t.project_id
		WHERE p.slug = $1
		  AND t.labels @> '["ci-main"]'::jsonb
		  AND ($2 = '' OR t.id <> $2)
	`, projectSlug, excludeTicketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var at time.Time
		if err := rows.Scan(&at); err != nil {
			return nil, err
		}
		out = append(out, at)
	}
	return out, rows.Err()
}

// orchestratorPassRunID returns the orchestrator run id of the caller's STS
// session, or "" for non-orchestrator callers.
func orchestratorPassRunID(ctx context.Context) string {
	c, ok := auth.CallerFromContext(ctx)
	if !ok || c.Role.Name != "orchestrator" {
		return ""
	}
	return model.RunIDFromSessionRef(c.SessionRef)
}

// countCIPerPass counts distinct tickets this orchestrator run created or
// labelled ci-main, excluding excludeTicketID.
func countCIPerPass(ctx context.Context, q querier, projectID, runID, excludeTicketID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `
		SELECT count(DISTINCT t.id)
		FROM events e
		JOIN tickets t ON t.id = e.ticket_id
		WHERE e.caused_by_run_id = $1
		  AND e.type IN ('ticket.created', 'ticket.updated')
		  AND t.project_id = $2
		  AND t.labels @> '["ci-main"]'::jsonb
		  AND ($3 = '' OR t.id <> $3)
		  AND (
		    e.type = 'ticket.created'
		    OR COALESCE(e.data->'labels_added', '[]'::jsonb) @> '["ci-main"]'::jsonb
		  )
	`, runID, projectID, excludeTicketID).Scan(&n)
	return n, err
}

func checkCIPerPassCap(count, max int) error {
	if max <= 0 {
		max = DefaultMaxCIPerPass
	}
	if count >= max {
		return fmt.Errorf("this orchestrator pass has already created %d ci-main ticket(s) (cap %d new CI ticket per pass); leave further CI tickets for the next pass", count, max)
	}
	return nil
}

// checkCITicketRules runs fingerprint coverage and (for a new ci-main ticket)
// the 24h and per-pass caps inside the caller's transaction.
func checkCITicketRules(ctx context.Context, q querier, settings CISettings, projectID, projectSlug string, fps []model.CIFingerprint, excludeTicketID string, now time.Time, isNewCITicket bool) error {
	if len(fps) == 0 {
		return nil
	}
	cov, err := fingerprintCoverageQuery(ctx, q, projectSlug, now, settings.WontfixCoverage)
	if err != nil {
		return err
	}
	if err := checkCIFingerprintCoverage(cov, ciFingerprintStrings(fps), excludeTicketID, now, settings.WontfixCoverage); err != nil {
		return err
	}
	if !isNewCITicket {
		return nil
	}
	created, err := ciTicketCreationTimes(ctx, q, projectSlug, excludeTicketID)
	if err != nil {
		return err
	}
	if err := checkCIMainTicketCap(countCICreatedWithin(created, now, ciMainCapWindow), settings.MaxPer24h, projectSlug); err != nil {
		return err
	}
	if runID := orchestratorPassRunID(ctx); runID != "" {
		n, err := countCIPerPass(ctx, q, projectID, runID, excludeTicketID)
		if err != nil {
			return err
		}
		if err := checkCIPerPassCap(n, settings.MaxPerPass); err != nil {
			return err
		}
	}
	return nil
}

// lockProjectForCITicket serializes ci-main create/relabel cap checks with
// CreateTicket's project row lock.
func lockProjectForCITicket(ctx context.Context, tx pgx.Tx, projectID string) error {
	var id string
	err := tx.QueryRow(ctx, `SELECT id FROM projects WHERE id = $1 FOR UPDATE`, projectID).Scan(&id)
	if err == pgx.ErrNoRows {
		return ErrNotFound
	}
	return err
}
