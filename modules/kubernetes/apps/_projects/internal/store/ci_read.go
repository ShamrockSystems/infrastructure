package store

// Read-only CI snapshot for the orchestrator brief (INFRA-136). CI tables
// are owned by internal/ci; this store DTO lets orchestration read them via
// an optional BriefSource interface without importing the reducer package
// (which keeps internal/ci's DB tests free of an import cycle with store).

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/model"
)

// CIStatus is the ci_status row fields the brief shows.
type CIStatus struct {
	Repo            string
	Branch          string
	HeadSHA         string
	HeadAt          *time.Time
	State           string
	Why             string
	UnknownReason   string
	StuckPhase      string
	RedSince        *time.Time
	StuckSince      *time.Time
	FirstBadSHA     string
	CulpritPR       int
	CulpritTicket   string
	LastGreenSHA    string
	LastFinishedSHA string
	Fingerprints    []string
	UpdatedAt       *time.Time
}

// CIFailure is one open ci_failures row.
type CIFailure struct {
	Fingerprint string
	Kind        string
	Name        string
	Conclusion  string
	HeadSHA     string
	FirstBadSHA string
	DetailsURL  string
	FirstSeenAt time.Time
	ConfirmedAt *time.Time
}

// CISnapshot is a project's base-branch CI status and open failures.
type CISnapshot struct {
	Status   CIStatus
	Failures []CIFailure
}

// LoadCISnapshot reads the project's base-branch CI row and open failures.
// ok is false when no ci_status row exists yet (unknown, no backfill).
func (s *Store) LoadCISnapshot(ctx context.Context, projectID, branch string) (CISnapshot, bool, error) {
	var st CIStatus
	var updated time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT repo, branch, head_sha, head_at, state, why, unknown_reason, stuck_phase,
		       red_since, stuck_since, first_bad_sha, culprit_pr, culprit_ticket,
		       last_green_sha, last_finished_sha, fingerprints, updated_at
		FROM ci_status
		WHERE project_id = $1 AND branch = $2
	`, projectID, branch).Scan(
		&st.Repo, &st.Branch, &st.HeadSHA, &st.HeadAt, &st.State, &st.Why, &st.UnknownReason, &st.StuckPhase,
		&st.RedSince, &st.StuckSince, &st.FirstBadSHA, &st.CulpritPR, &st.CulpritTicket,
		&st.LastGreenSHA, &st.LastFinishedSHA, &st.Fingerprints, &updated,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CISnapshot{}, false, nil
	}
	if err != nil {
		return CISnapshot{}, false, err
	}
	st.UpdatedAt = &updated
	rows, err := s.pool.Query(ctx, `
		SELECT fingerprint, kind, name, conclusion, head_sha, first_bad_sha, details_url, first_seen_at, confirmed_at
		FROM ci_failures
		WHERE project_id = $1 AND branch = $2 AND cleared_at IS NULL
		ORDER BY fingerprint
	`, projectID, branch)
	if err != nil {
		return CISnapshot{}, false, err
	}
	defer rows.Close()
	snap := CISnapshot{Status: st, Failures: []CIFailure{}}
	for rows.Next() {
		var f CIFailure
		if err := rows.Scan(&f.Fingerprint, &f.Kind, &f.Name, &f.Conclusion, &f.HeadSHA, &f.FirstBadSHA,
			&f.DetailsURL, &f.FirstSeenAt, &f.ConfirmedAt); err != nil {
			return CISnapshot{}, false, err
		}
		snap.Failures = append(snap.Failures, f)
	}
	return snap, true, rows.Err()
}

// ListOpenCIMainTickets returns the project's open (not done/wontfix)
// tickets labelled ci-main, with their bodies for CI-Fingerprint parsing.
// It is used by server-generated CI state notes (INFRA-136).
func (s *Store) ListOpenCIMainTickets(ctx context.Context, projectID string) ([]model.Ticket, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id, number, key, body_md, status
		FROM tickets
		WHERE project_id = $1
		  AND labels @> '["ci-main"]'::jsonb
		  AND status NOT IN ('done', 'wontfix')
		ORDER BY created_at ASC, key ASC
	`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Ticket{}
	for rows.Next() {
		var t model.Ticket
		if err := rows.Scan(&t.ID, &t.ProjectID, &t.Number, &t.Key, &t.BodyMD, &t.Status); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
