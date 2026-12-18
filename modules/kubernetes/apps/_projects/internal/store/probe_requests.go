package store

// "Probe now" for the runner's PR probe (INFRA-77, part E of INFRA-70).
//
// A merge to a project's base branch is when its open PRs can start to
// conflict, but GitHub sends no event for that, so the probe used to find it
// only on its next 10-minute round. The github.push webhook (INFRA-55) does
// arrive, so the server turns a push to the base branch into a "probe now"
// flag in the runner heartbeat.
//
// The flag is derived from the event log, not stored: the runner sends the
// seq of the last github.push it has acted on, and the server answers with
// the projects that got a base-branch push after it plus the new cursor.
// Nothing to set in the webhook handler, nothing to clear, no migration, and
// a heartbeat lost in transit is simply asked again with the same cursor.
// Redelivered (reconciled) pushes count too: a late probe is harmless.

import (
	"context"
)

// BasePushesSince returns the seq of the newest github.push event (at least
// afterSeq) and the slugs of the live projects with a repository that got a
// push to their base branch after afterSeq. With afterSeq < 0 the runner has
// no cursor yet (it just started and probes anyway), so only the cursor is
// returned.
func (s *Store) BasePushesSince(ctx context.Context, afterSeq int64) (int64, []string, error) {
	var latest int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM events WHERE type = 'github.push'`,
	).Scan(&latest); err != nil {
		return 0, nil, err
	}
	if afterSeq < 0 {
		return latest, []string{}, nil
	}
	if latest < afterSeq {
		// Events were pruned or the cursor is from another database: keep it.
		latest = afterSeq
	}
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT p.slug
		FROM events e
		JOIN projects p ON p.id = e.project_id
		WHERE e.type = 'github.push' AND e.seq > $1 AND e.seq <= $2
		  AND e.data->>'ref' = 'refs/heads/' || p.base_branch
		  AND p.archived_at IS NULL AND p.repo_url <> ''
		ORDER BY p.slug
	`, afterSeq, latest)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	slugs := []string{}
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return 0, nil, err
		}
		slugs = append(slugs, slug)
	}
	return latest, slugs, rows.Err()
}
