package store

// Failed GitHub webhook delivery recovery state (INFRA-93-A). The server
// owns the retry policy so a runner restart cannot bypass caps or backoff:
//
//   - a report groups observations by delivery GUID (any status "OK" means
//     the GUID recovered); new failed GUIDs start due immediately;
//   - returning an action atomically increments attempts, records
//     last_attempt_at, sets next_attempt_at=now+backoff(attempts) and writes
//     redelivery_requested_at (the marker INFRA-93-B's webhook handler reads
//     before inserting an event, so a redelivery is marked reconciled);
//   - an attempt result can abandon (404/422, attempts exhausted), defer
//     without burning an attempt (403/429 rate limit), or simply record the
//     accepted/failed outcome for the next scan;
//   - terminal rows (recovered_at/abandoned_at) never return actions and are
//     pruned after GitHub's 30-day delivery retention; unresolved rows older
//     than that expire as abandoned.
//   - a report's hook observation (INFRA-137) records required-event gaps
//     (push/check_run/check_suite) in github_webhook_scans and mirrors them
//     into ci_status.unknown_reason/webhook_missing_events, with a
//     one-note-per-episode marker and a post-commit transition log.
//
// State transitions log once with structured fields (never payloads or
// secrets; the server never reads the webhook secret).

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

const webhookDeliveryColumns = `
	project_id, guid, delivery_id, event, action, status, status_code,
	first_seen_at, last_seen_at, attempts, next_attempt_at, redelivery_requested_at,
	last_attempt_at, last_attempt_http, last_attempt_error,
	recovered_at, abandoned_at, abandon_reason`

// webhookRecoveryEvent is the structured data attached to a transition log
// and response summary.
type webhookRecoveryEvent struct {
	Project    string
	GUID       string
	Event      string
	Action     string
	Status     string
	Reason     string
	DeliveryID int64
	StatusCode int
	Attempts   int
}

func (e webhookRecoveryEvent) summary() model.WebhookDeliverySummary {
	return model.WebhookDeliverySummary{
		GUID:       e.GUID,
		DeliveryID: e.DeliveryID,
		Attempts:   e.Attempts,
		Reason:     e.Reason,
	}
}

func scanWebhookDelivery(row pgx.Row) (model.WebhookDelivery, error) {
	var d model.WebhookDelivery
	err := row.Scan(
		&d.ProjectID, &d.GUID, &d.DeliveryID, &d.Event, &d.Action, &d.Status, &d.StatusCode,
		&d.FirstSeenAt, &d.LastSeenAt, &d.Attempts, &d.NextAttemptAt, &d.RedeliveryRequestedAt,
		&d.LastAttemptAt, &d.LastAttemptHTTP, &d.LastAttemptError,
		&d.RecoveredAt, &d.AbandonedAt, &d.AbandonReason,
	)
	return d, err
}

// ListWebhookDeliveryTargets returns each active project with a repository,
// its cached hook id and the delivery-time floor the runner should scan
// from: the oldest unresolved failed delivery, else watermark minus the
// overlap, else a 24h lookback on the first scan.
func (s *Store) ListWebhookDeliveryTargets(ctx context.Context, webhookURL string, now time.Time) ([]model.WebhookDeliveryTarget, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rows, err := s.pool.Query(ctx, `
		SELECT p.slug, p.repo_url, COALESCE(sc.hook_id, 0), sc.watermark,
		       (SELECT min(d.first_seen_at)
		        FROM github_webhook_deliveries d
		        WHERE d.project_id = p.id
		          AND d.recovered_at IS NULL AND d.abandoned_at IS NULL)
		FROM projects p
		LEFT JOIN github_webhook_scans sc ON sc.project_id = p.id
		WHERE p.archived_at IS NULL AND p.repo_url <> ''
		ORDER BY p.created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []model.WebhookDeliveryTarget{}
	for rows.Next() {
		var t model.WebhookDeliveryTarget
		var watermark, oldest *time.Time
		if err := rows.Scan(&t.Slug, &t.RepoURL, &t.HookID, &watermark, &oldest); err != nil {
			return nil, err
		}
		t.WebhookURL = webhookURL
		t.NotBefore = model.WebhookDeliveryNotBefore(now, watermark, oldest)
		out = append(out, t)
	}
	return out, rows.Err()
}

// RecordWebhookDeliveryReport applies one project scan's observations,
// advances the scan watermark/hook cache, expires old unresolved rows,
// prunes terminal rows past retention, and reserves up to the per-scan
// action cap of due redeliveries. Every returned action has already had
// attempts incremented, last_attempt_at/next_attempt_at set and
// redelivery_requested_at written in the committed transaction. When the
// report carries a hook observation (INFRA-137) it also records missing
// required events (push/check_run/check_suite), updates the base branch's
// ci_status.unknown_reason, and reports whether one project note is due.
func (s *Store) RecordWebhookDeliveryReport(ctx context.Context, rep model.WebhookDeliveryReport, webhookURL string, now time.Time, maxAttempts int) (model.WebhookDeliveryReportResult, error) {
	res := model.WebhookDeliveryReportResult{
		Recovered: []model.WebhookDeliverySummary{},
		Abandoned: []model.WebhookDeliverySummary{},
		Actions:   []model.WebhookDeliveryAction{},
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	if maxAttempts <= 0 {
		maxAttempts = model.DefaultWebhookRecoveryMaxAttempts
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var projectID, baseBranch string
	err = tx.QueryRow(ctx, `SELECT id, COALESCE(NULLIF(base_branch, ''), 'main') FROM projects WHERE slug = $1 FOR UPDATE`, rep.Project).Scan(&projectID, &baseBranch)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, ErrNotFound
	}
	if err != nil {
		return res, err
	}

	scanUntil := rep.ScannedUntil
	if scanUntil.IsZero() {
		scanUntil = now
	}
	scanUntil = scanUntil.UTC()

	var hookChange *model.WebhookHookHealthChange
	if rep.Hook != nil {
		// Serialize with the CI reducer (same advisory lock it takes before
		// touching ci_status) so a concurrent push/check event and a hook
		// health update cannot overwrite each other's unknown_reason.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, events.AdvisoryLockID); err != nil {
			return res, err
		}
		var prevMissing []string
		var prevNotified bool
		err := tx.QueryRow(ctx, `
			SELECT hook_missing_events, hook_health_notified
			FROM github_webhook_scans
			WHERE project_id = $1
			FOR UPDATE
		`, projectID).Scan(&prevMissing, &prevNotified)
		if errors.Is(err, pgx.ErrNoRows) {
			prevMissing, prevNotified = []string{}, false
			err = nil
		}
		if err != nil {
			return res, err
		}
		if prevMissing == nil {
			prevMissing = []string{}
		}
		newMissing := model.MissingWebhookEvents(rep.Hook.Events)
		if newMissing == nil {
			newMissing = []string{}
		}
		newNotified := prevNotified
		if len(newMissing) == 0 {
			newNotified = false
		}
		hookChange = &model.WebhookHookHealthChange{
			ProjectID:       projectID,
			ProjectSlug:     rep.Project,
			HookID:          rep.HookID,
			Missing:         newMissing,
			PreviousMissing: prevMissing,
			Changed:         !slices.Equal(prevMissing, newMissing),
			Recovered:       len(prevMissing) > 0 && len(newMissing) == 0,
		}
		if len(newMissing) > 0 && !prevNotified {
			newNotified = true
			hookChange.Notify = true
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO github_webhook_scans
			  (project_id, hook_id, hook_url, watermark, last_scan_at, last_scan_error,
			   hook_missing_events, hook_health_notified, updated_at)
			VALUES ($1, $2, $3, $4, $5, '', $6, $7, $5)
			ON CONFLICT (project_id) DO UPDATE SET
			  hook_id = CASE WHEN EXCLUDED.hook_id > 0 THEN EXCLUDED.hook_id ELSE github_webhook_scans.hook_id END,
			  hook_url = CASE WHEN EXCLUDED.hook_url <> '' THEN EXCLUDED.hook_url ELSE github_webhook_scans.hook_url END,
			  watermark = CASE
			    WHEN github_webhook_scans.watermark IS NULL THEN EXCLUDED.watermark
			    WHEN EXCLUDED.watermark IS NULL THEN github_webhook_scans.watermark
			    ELSE GREATEST(github_webhook_scans.watermark, EXCLUDED.watermark)
			  END,
			  hook_missing_events = EXCLUDED.hook_missing_events,
			  hook_health_notified = EXCLUDED.hook_health_notified,
			  last_scan_at = EXCLUDED.last_scan_at,
			  last_scan_error = '',
			  updated_at = EXCLUDED.updated_at
		`, projectID, rep.HookID, webhookURL, scanUntil, now, newMissing, newNotified); err != nil {
			return res, err
		}
		if len(newMissing) > 0 {
			reason := model.WebhookMissingEventsReason(newMissing)
			if _, err := tx.Exec(ctx, `
				INSERT INTO ci_status (project_id, branch, state, unknown_reason, webhook_missing_events, updated_at)
				VALUES ($1, $2, 'unknown', $3, $4, $5)
				ON CONFLICT (project_id, branch) DO UPDATE SET
				  unknown_reason = $3,
				  webhook_missing_events = $4
			`, projectID, baseBranch, reason, newMissing, now); err != nil {
				return res, err
			}
		} else {
			// Healthy observation: only clear the hook-health reason. An
			// existing row falls back to the no-push reason while unknown;
			// no row is created here (state stays absent/unknown until the
			// first main push, no backfill).
			if _, err := tx.Exec(ctx, `
				UPDATE ci_status SET
				  webhook_missing_events = '{}',
				  unknown_reason = CASE WHEN state = 'unknown' THEN $3 ELSE '' END
				WHERE project_id = $1 AND branch = $2
			`, projectID, baseBranch, model.UnknownNoPushReason(baseBranch)); err != nil {
				return res, err
			}
		}
		res.HookHealth = hookChange
	} else if _, err := tx.Exec(ctx, `
		INSERT INTO github_webhook_scans
		  (project_id, hook_id, hook_url, watermark, last_scan_at, last_scan_error, updated_at)
		VALUES ($1, $2, $3, $4, $5, '', $5)
		ON CONFLICT (project_id) DO UPDATE SET
		  hook_id = CASE WHEN EXCLUDED.hook_id > 0 THEN EXCLUDED.hook_id ELSE github_webhook_scans.hook_id END,
		  hook_url = CASE WHEN EXCLUDED.hook_url <> '' THEN EXCLUDED.hook_url ELSE github_webhook_scans.hook_url END,
		  watermark = CASE
		    WHEN github_webhook_scans.watermark IS NULL THEN EXCLUDED.watermark
		    WHEN EXCLUDED.watermark IS NULL THEN github_webhook_scans.watermark
		    ELSE GREATEST(github_webhook_scans.watermark, EXCLUDED.watermark)
		  END,
		  last_scan_at = EXCLUDED.last_scan_at,
		  last_scan_error = '',
		  updated_at = EXCLUDED.updated_at
	`, projectID, rep.HookID, webhookURL, scanUntil, now); err != nil {
		return res, err
	}

	groups := model.GroupWebhookDeliveries(rep.Deliveries)
	existing := map[string]model.WebhookDelivery{}
	if len(groups) > 0 {
		guids := make([]string, 0, len(groups))
		for _, g := range groups {
			guids = append(guids, g.GUID)
		}
		rows, err := tx.Query(ctx, `
			SELECT `+webhookDeliveryColumns+`
			FROM github_webhook_deliveries
			WHERE project_id = $1 AND guid = ANY($2)
			FOR UPDATE
		`, projectID, guids)
		if err != nil {
			return res, err
		}
		for rows.Next() {
			d, err := scanWebhookDelivery(rows)
			if err != nil {
				rows.Close()
				return res, err
			}
			existing[d.GUID] = d
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, err
		}
	}

	var recoveredLogs, abandonedLogs []webhookRecoveryEvent
	for _, g := range groups {
		d, exists := existing[g.GUID]
		if exists && (d.RecoveredAt != nil || d.AbandonedAt != nil) {
			// Terminal rows never reopen; just record that we still see them.
			if _, err := tx.Exec(ctx, `
				UPDATE github_webhook_deliveries SET last_seen_at = $3
				WHERE project_id = $1 AND guid = $2
			`, projectID, g.GUID, now); err != nil {
				return res, err
			}
			continue
		}

		if g.Recovered {
			if !exists {
				// A delivery that never failed needs no recovery row.
				continue
			}
			obs := g.Observation
			var e webhookRecoveryEvent
			err := tx.QueryRow(ctx, `
				UPDATE github_webhook_deliveries
				SET status = $3, status_code = $4, last_seen_at = $5,
				    recovered_at = COALESCE(recovered_at, $5), next_attempt_at = NULL
				WHERE project_id = $1 AND guid = $2
				  AND recovered_at IS NULL AND abandoned_at IS NULL
				RETURNING delivery_id, event, action, status, status_code, attempts
			`, projectID, g.GUID, obs.Status, obs.StatusCode, now).
				Scan(&e.DeliveryID, &e.Event, &e.Action, &e.Status, &e.StatusCode, &e.Attempts)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return res, err
			}
			e.Project, e.GUID = rep.Project, g.GUID
			recoveredLogs = append(recoveredLogs, e)
			res.Recovered = append(res.Recovered, e.summary())
			res.Recorded++
			continue
		}

		obs := g.Observation
		if !exists {
			deliveredAt := g.EarliestDeliveredAt
			if deliveredAt.IsZero() {
				deliveredAt = obs.DeliveredAt
			}
			if deliveredAt.IsZero() {
				deliveredAt = now
			}
			tag, err := tx.Exec(ctx, `
				INSERT INTO github_webhook_deliveries
				  (project_id, guid, delivery_id, event, action, status, status_code,
				   first_seen_at, last_seen_at, attempts, next_attempt_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 0, $9)
				ON CONFLICT (project_id, guid) DO NOTHING
			`, projectID, g.GUID, obs.DeliveryID, obs.Event, obs.Action, obs.Status, obs.StatusCode,
				deliveredAt.UTC(), now)
			if err != nil {
				return res, err
			}
			if tag.RowsAffected() > 0 {
				res.Recorded++
			}
			continue
		}

		// Already-known failed delivery seen again: refresh its latest
		// observation without touching attempts, backoff or the marker.
		tag, err := tx.Exec(ctx, `
			UPDATE github_webhook_deliveries
			SET delivery_id = CASE WHEN $3::bigint > 0 THEN $3 ELSE delivery_id END,
			    event = CASE WHEN $4 <> '' THEN $4 ELSE event END,
			    action = CASE WHEN $5 <> '' THEN $5 ELSE action END,
			    status = $6, status_code = $7, last_seen_at = $8
			WHERE project_id = $1 AND guid = $2
		`, projectID, g.GUID, obs.DeliveryID, obs.Event, obs.Action, obs.Status, obs.StatusCode, now)
		if err != nil {
			return res, err
		}
		if tag.RowsAffected() > 0 {
			res.Recorded++
		}
	}

	// Rows at the attempt cap with no OK observation are abandoned (this
	// also covers a lost final attempt report and a delivery that vanished
	// from GitHub's list after the last attempt).
	rows, err := tx.Query(ctx, `
		UPDATE github_webhook_deliveries
		SET abandoned_at = $2, abandon_reason = $3, next_attempt_at = NULL
		WHERE project_id = $1 AND recovered_at IS NULL AND abandoned_at IS NULL
		  AND attempts >= $4
		RETURNING guid, delivery_id, event, action, status, status_code, attempts
	`, projectID, now, model.WebhookAbandonAttemptsExhausted, maxAttempts)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var e webhookRecoveryEvent
		e.Project, e.Reason = rep.Project, model.WebhookAbandonAttemptsExhausted
		if err := rows.Scan(&e.GUID, &e.DeliveryID, &e.Event, &e.Action, &e.Status, &e.StatusCode, &e.Attempts); err != nil {
			rows.Close()
			return res, err
		}
		abandonedLogs = append(abandonedLogs, e)
		res.Abandoned = append(res.Abandoned, e.summary())
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}

	// Unresolved rows older than GitHub's retention window can no longer be
	// listed or redelivered: abandon them as expired.
	cutoff := now.Add(-model.WebhookRecoveryRetention)
	rows, err = tx.Query(ctx, `
		UPDATE github_webhook_deliveries
		SET abandoned_at = $2, abandon_reason = $3, next_attempt_at = NULL
		WHERE project_id = $1 AND recovered_at IS NULL AND abandoned_at IS NULL
		  AND first_seen_at < $4
		RETURNING guid, delivery_id, event, action, status, status_code, attempts
	`, projectID, now, model.WebhookAbandonRetentionExpired, cutoff)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var e webhookRecoveryEvent
		e.Project, e.Reason = rep.Project, model.WebhookAbandonRetentionExpired
		if err := rows.Scan(&e.GUID, &e.DeliveryID, &e.Event, &e.Action, &e.Status, &e.StatusCode, &e.Attempts); err != nil {
			rows.Close()
			return res, err
		}
		abandonedLogs = append(abandonedLogs, e)
		res.Abandoned = append(res.Abandoned, e.summary())
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}

	// 30-day terminal-row pruning.
	pruneTag, err := tx.Exec(ctx, `
		DELETE FROM github_webhook_deliveries
		WHERE (recovered_at IS NOT NULL AND recovered_at < $1)
		   OR (abandoned_at IS NOT NULL AND abandoned_at < $1)
	`, cutoff)
	if err != nil {
		return res, err
	}
	pruned := pruneTag.RowsAffected()

	// Select due actions oldest failed first, under the per-scan cap.
	dueRows, err := tx.Query(ctx, `
		SELECT `+webhookDeliveryColumns+`
		FROM github_webhook_deliveries
		WHERE project_id = $1 AND recovered_at IS NULL AND abandoned_at IS NULL
		  AND next_attempt_at IS NOT NULL AND next_attempt_at <= $2
		ORDER BY first_seen_at ASC, guid ASC
		FOR UPDATE
	`, projectID, now)
	if err != nil {
		return res, err
	}
	var candidates []model.WebhookDelivery
	for dueRows.Next() {
		d, err := scanWebhookDelivery(dueRows)
		if err != nil {
			dueRows.Close()
			return res, err
		}
		candidates = append(candidates, d)
	}
	dueRows.Close()
	if err := dueRows.Err(); err != nil {
		return res, err
	}
	due, _ := model.SelectDueWebhookDeliveries(candidates, now, maxAttempts, model.WebhookRecoveryActionCap)
	dueByGUID := map[string]model.WebhookDelivery{}
	for _, d := range due {
		attempt := d.Attempts + 1
		next := now.Add(model.WebhookRecoveryBackoff(attempt))
		if _, err := tx.Exec(ctx, `
			UPDATE github_webhook_deliveries
			SET attempts = $3,
			    last_attempt_at = $4,
			    next_attempt_at = $5,
			    redelivery_requested_at = COALESCE(redelivery_requested_at, $4)
			WHERE project_id = $1 AND guid = $2
		`, projectID, d.GUID, attempt, now, next); err != nil {
			return res, err
		}
		res.Actions = append(res.Actions, model.WebhookDeliveryAction{
			Project:     rep.Project,
			GUID:        d.GUID,
			DeliveryID:  d.DeliveryID,
			Attempt:     attempt,
			MaxAttempts: maxAttempts,
		})
		dueByGUID[d.GUID] = d
	}

	if err := tx.Commit(ctx); err != nil {
		return res, err
	}

	// One-time transition logs (and one per-attempt schedule log), after the
	// transaction commits so rolled-back work is never logged.
	if hookChange != nil && (hookChange.Changed || hookChange.Notify) {
		switch {
		case hookChange.Recovered:
			slog.Info("github webhook health: repository hook recovered required events",
				"project", hookChange.ProjectSlug, "hook_id", hookChange.HookID,
				"previous_missing_events", hookChange.PreviousMissing)
		case len(hookChange.Missing) > 0:
			slog.Warn("github webhook health: repository hook is missing required events",
				"project", hookChange.ProjectSlug, "hook_id", hookChange.HookID,
				"missing_events", hookChange.Missing,
				"previous_missing_events", hookChange.PreviousMissing)
		}
	}
	for _, e := range recoveredLogs {
		slog.Info("github webhook recovery: delivery recovered",
			"project", e.Project, "delivery_guid", e.GUID, "delivery_id", e.DeliveryID,
			"event", e.Event, "action", e.Action, "status", e.Status,
			"status_code", e.StatusCode, "attempts", e.Attempts)
	}
	for _, e := range abandonedLogs {
		slog.Warn("github webhook recovery: delivery abandoned",
			"project", e.Project, "delivery_guid", e.GUID, "delivery_id", e.DeliveryID,
			"event", e.Event, "action", e.Action, "status", e.Status,
			"status_code", e.StatusCode, "attempts", e.Attempts, "reason", e.Reason)
	}
	for _, a := range res.Actions {
		d := dueByGUID[a.GUID]
		slog.Info("github webhook recovery: attempt scheduled",
			"project", a.Project, "delivery_guid", a.GUID, "delivery_id", a.DeliveryID,
			"event", d.Event, "action", d.Action, "status", d.Status,
			"status_code", d.StatusCode, "attempt", a.Attempt, "max_attempts", a.MaxAttempts)
	}
	if pruned > 0 {
		slog.Info("github webhook recovery: pruned terminal deliveries", "count", pruned, "before", cutoff)
	}
	return res, nil
}

// RecordWebhookDeliveryAttempt records the outcome of one scheduled
// redelivery attempt. 404/422 abandons the delivery immediately; 403/429
// (rate limit) refunds the attempt reserved when the action was returned and
// defers next_attempt_at; an ordinary failure at the attempt cap abandons;
// a 202-accepted or under-cap failure leaves the next scan to observe the
// result.
func (s *Store) RecordWebhookDeliveryAttempt(ctx context.Context, req model.WebhookDeliveryAttemptRequest, now time.Time, maxAttempts int) (model.WebhookDeliveryAttemptResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	if maxAttempts <= 0 {
		maxAttempts = model.DefaultWebhookRecoveryMaxAttempts
	}
	res := model.WebhookDeliveryAttemptResult{Project: req.Project, GUID: strings.TrimSpace(req.GUID)}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var projectID string
	err = tx.QueryRow(ctx, `SELECT id FROM projects WHERE slug = $1`, req.Project).Scan(&projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, ErrNotFound
	}
	if err != nil {
		return res, err
	}

	d, err := scanWebhookDelivery(tx.QueryRow(ctx, `
		SELECT `+webhookDeliveryColumns+`
		FROM github_webhook_deliveries
		WHERE project_id = $1 AND guid = $2
		FOR UPDATE
	`, projectID, res.GUID))
	if errors.Is(err, pgx.ErrNoRows) {
		return res, ErrNotFound
	}
	if err != nil {
		return res, err
	}

	if d.RecoveredAt != nil || d.AbandonedAt != nil {
		// Idempotent replay of an attempt report for an already-terminal row.
		res.Attempts = d.Attempts
		res.Recovered = d.RecoveredAt != nil
		res.Abandoned = d.AbandonedAt != nil
		res.Reason = d.AbandonReason
		return res, nil
	}

	errMsg := strings.TrimSpace(req.Error)
	if len(errMsg) > 2048 {
		errMsg = errMsg[:2048]
	}

	newAttempts := d.Attempts
	next := d.NextAttemptAt
	abandonedAt := d.AbandonedAt
	reason := d.AbandonReason
	rateLimited := false
	abandonedNow := false

	switch {
	case model.WebhookRecoveryRateLimited(req.HTTPStatus, req.Error):
		rateLimited = true
		if newAttempts > 0 {
			newAttempts--
		}
		t := now.Add(model.WebhookRecoveryRateLimitDefer)
		next = &t
	case model.WebhookRecoveryAbandonHTTP(req.HTTPStatus) != "":
		reason = model.WebhookRecoveryAbandonHTTP(req.HTTPStatus)
		abandonedAt = &now
		next = nil
		abandonedNow = true
	case model.WebhookRecoveryAccepted(req.HTTPStatus, req.Error):
		if next == nil {
			t := now.Add(model.WebhookRecoveryBackoff(newAttempts))
			next = &t
		}
	default:
		if d.Attempts >= maxAttempts {
			reason = model.WebhookAbandonAttemptsExhausted
			abandonedAt = &now
			next = nil
			abandonedNow = true
		} else if next == nil {
			t := now.Add(model.WebhookRecoveryBackoff(newAttempts))
			next = &t
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE github_webhook_deliveries
		SET delivery_id = CASE WHEN $3::bigint > 0 THEN $3 ELSE delivery_id END,
		    last_attempt_http = $4,
		    last_attempt_error = $5,
		    attempts = $6,
		    next_attempt_at = $7,
		    abandoned_at = $8,
		    abandon_reason = $9
		WHERE project_id = $1 AND guid = $2
	`, projectID, d.GUID, req.DeliveryID, req.HTTPStatus, errMsg,
		newAttempts, next, abandonedAt, reason); err != nil {
		return res, err
	}
	if err := tx.Commit(ctx); err != nil {
		return res, err
	}

	res.Attempts = newAttempts
	res.NextAttemptAt = next
	res.Abandoned = abandonedNow
	if abandonedNow {
		res.Reason = reason
	}

	switch {
	case rateLimited:
		slog.Warn("github webhook recovery: rate limited; attempt deferred",
			"project", req.Project, "delivery_guid", d.GUID, "delivery_id", d.DeliveryID,
			"event", d.Event, "action", d.Action, "status", d.Status, "status_code", d.StatusCode,
			"http_status", req.HTTPStatus, "attempts", newAttempts, "next_attempt_at", next)
	case abandonedNow:
		slog.Warn("github webhook recovery: delivery abandoned",
			"project", req.Project, "delivery_guid", d.GUID, "delivery_id", d.DeliveryID,
			"event", d.Event, "action", d.Action, "status", d.Status, "status_code", d.StatusCode,
			"attempts", newAttempts, "http_status", req.HTTPStatus, "reason", reason)
	default:
		slog.Info("github webhook recovery: attempt reported",
			"project", req.Project, "delivery_guid", d.GUID, "delivery_id", d.DeliveryID,
			"event", d.Event, "action", d.Action, "status", d.Status, "status_code", d.StatusCode,
			"attempt", d.Attempts, "max_attempts", maxAttempts,
			"http_status", req.HTTPStatus, "error", errMsg)
	}
	return res, nil
}

// WebhookDeliveryRedeliveryRequested reports whether the server has
// requested a redelivery for (project, guid), i.e. the redelivery marker the
// webhook handler checks to mark a redelivered event data.reconciled=true
// (INFRA-93-B). A missing row is false, not an error.
func (s *Store) WebhookDeliveryRedeliveryRequested(ctx context.Context, projectID, guid string) (bool, error) {
	var requested bool
	err := s.pool.QueryRow(ctx, `
		SELECT redelivery_requested_at IS NOT NULL
		FROM github_webhook_deliveries
		WHERE project_id = $1 AND guid = $2
	`, projectID, strings.TrimSpace(guid)).Scan(&requested)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return requested, err
}

// PruneWebhookDeliveries deletes recovered/abandoned rows whose terminal
// timestamp is before olderThan and returns how many went. Scan processing
// also runs this inline with the 30-day retention cutoff.
func (s *Store) PruneWebhookDeliveries(ctx context.Context, olderThan time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM github_webhook_deliveries
		WHERE (recovered_at IS NOT NULL AND recovered_at < $1)
		   OR (abandoned_at IS NOT NULL AND abandoned_at < $1)
	`, olderThan)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
