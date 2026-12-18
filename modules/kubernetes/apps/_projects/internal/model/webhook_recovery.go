// Failed GitHub webhook delivery recovery policy and wire types
// (INFRA-93-A), plus webhook-health helpers (INFRA-137). The Projects server
// owns the retry policy and state; the herdr runner only discovers deliveries
// via GitHub, asks the server for due actions ticks and reports observations,
// attempt outcomes and its hook-subscription observation. Everything in this
// file is pure (no database or GitHub calls) so the selection, backoff,
// attempt-cap, retention and hook-health rules are unit-testable.
package model

import (
	"slices"
	"strings"
	"time"
)

const (
	// DefaultWebhookRecoveryMaxAttempts is the default cap on scheduled
	// redelivery attempts per failed delivery GUID (after which it is
	// abandoned). Configurable via PROJECTS_WEBHOOK_RECOVERY_MAX_ATTEMPTS.
	DefaultWebhookRecoveryMaxAttempts = 5
	// WebhookRecoveryActionCap bounds how many redelivery actions one scan
	// (report response) returns, oldest failed first, so a post-outage burst
	// is spread across scans and does not hammer GitHub.
	WebhookRecoveryActionCap = 20
	// WebhookRecoveryLookback is how far back the first scan looks when a
	// project has no watermark yet (matches GitHub's 24h example).
	WebhookRecoveryLookback = 24 * time.Hour
	// WebhookRecoveryOverlap re-reads a small window before the watermark so
	// a delivery that landed while the previous scan was running is seen.
	WebhookRecoveryOverlap = 10 * time.Minute
	// WebhookRecoveryBackoffBase and WebhookRecoveryBackoffMax shape the
	// exponential delay after an attempt: 2m, 4m, 8m, 16m, 30m, 30m, ...
	WebhookRecoveryBackoffBase = 2 * time.Minute
	WebhookRecoveryBackoffMax  = 30 * time.Minute
	// WebhookRecoveryRateLimitDefer postpones a rate-limited delivery without
	// burning one of its attempts.
	WebhookRecoveryRateLimitDefer = 5 * time.Minute
	// WebhookRecoveryRetention matches GitHub's 30-day webhook delivery
	// retention: older unresolved rows expire and terminal rows are pruned.
	WebhookRecoveryRetention = 30 * 24 * time.Hour
)

// Abandon reasons stored in github_webhook_deliveries.abandon_reason.
const (
	WebhookAbandonAttemptsExhausted = "attempts_exhausted"
	WebhookAbandonHTTP404           = "http_404"
	WebhookAbandonHTTP422           = "http_422"
	WebhookAbandonRetentionExpired  = "retention_expired"
)

// WebhookDeliveryTarget is one project the runner should scan for failed
// webhook deliveries (POST /v1/runner/webhook-deliveries/targets).
type WebhookDeliveryTarget struct {
	Slug       string    `json:"slug"`
	RepoURL    string    `json:"repo_url"`
	WebhookURL string    `json:"webhook_url"`
	HookID     int64     `json:"hook_id"`
	NotBefore  time.Time `json:"not_before"`
}

// WebhookDeliveryTargetsResponse is the targets endpoint response. Enabled
// is false (and Projects is empty) when the server has no webhook secret:
// the runner must not redeliver into a 404 and burn attempts.
type WebhookDeliveryTargetsResponse struct {
	Enabled  bool                    `json:"enabled"`
	Projects []WebhookDeliveryTarget `json:"projects"`
}

// WebhookDeliveryObservation is one delivery entry as GitHub's deliveries
// list returned it. Multiple observations can share a GUID (attempts of the
// same delivery); status is GitHub's delivery status ("OK" means delivered).
type WebhookDeliveryObservation struct {
	GUID        string    `json:"guid"`
	DeliveryID  int64     `json:"delivery_id"`
	DeliveredAt time.Time `json:"delivered_at"`
	Status      string    `json:"status"`
	StatusCode  int       `json:"status_code"`
	Event       string    `json:"event"`
	Action      string    `json:"action"`
	Redelivery  bool      `json:"redelivery"`
}

// WebhookRequiredEvents are the GitHub webhook events Projects' main-CI
// pipeline cannot work without (INFRA-137): push moves main's head and
// check_run/check_suite feed the CI reducer.
var WebhookRequiredEvents = []string{"push", "check_run", "check_suite"}

// WebhookHealthReasonPrefix begins every webhook-health unknown_reason so the
// reducer can tell a hook problem from the no-push (no backfill) reason.
const WebhookHealthReasonPrefix = "repository webhook is missing required GitHub events:"

// MissingWebhookEvents returns the required events absent from events, in
// WebhookRequiredEvents order. Matching is case-insensitive and trimmed; a
// GitHub wildcard "*" covers every required event.
func MissingWebhookEvents(events []string) []string {
	present := map[string]bool{}
	for _, raw := range events {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "*" {
			return []string{}
		}
		if e != "" {
			present[e] = true
		}
	}
	missing := []string{}
	for _, req := range WebhookRequiredEvents {
		if !present[req] {
			missing = append(missing, req)
		}
	}
	return missing
}

// WebhookMissingEventsReason is the ci_status.unknown_reason text for a hook
// missing required events. Only required event names are ever included.
func WebhookMissingEventsReason(missing []string) string {
	if len(missing) == 0 {
		return ""
	}
	return WebhookHealthReasonPrefix + " " + strings.Join(missing, ", ")
}

// WebhookMissingEventsNote is the one-time project note posted when the
// repository hook is first found missing required events. It carries only
// the required event names, never payloads, headers or the secret.
func WebhookMissingEventsNote(missing []string) string {
	if len(missing) == 0 {
		return ""
	}
	return "**GitHub webhook health:** the repository webhook is missing required events: " +
		strings.Join(missing, ", ") +
		". Projects' main-CI pipeline will not receive them; add them to the webhook in GitHub. The hook is re-checked on every webhook recovery scan."
}

// UnknownNoPushReason is the ci_status.unknown_reason of a row that has seen
// no push to branch yet (no event-log backfill, operator decision 2026-12-18).
func UnknownNoPushReason(branch string) string {
	if branch == "" {
		branch = "main"
	}
	return "no push to " + branch + " seen since Projects started tracking CI (no backfill)"
}

// WebhookHookHealth is the runner's observation of the repository hook's
// subscription on a scan (POST /v1/runner/webhook-deliveries/report). It is
// deliberately only the active flag and event names: the GitHub hooks
// response also carries config.secret, which is never decoded or sent.
type WebhookHookHealth struct {
	Active bool     `json:"active"`
	Events []string `json:"events"`
}

// WebhookHookHealthChange is the server-internal outcome of one report's hook
// observation (never serialized to the runner). It drives the one project
// note per unhealthy episode and the transition log.
type WebhookHookHealthChange struct {
	ProjectID       string
	ProjectSlug     string
	HookID          int64
	Missing         []string
	PreviousMissing []string
	Changed         bool
	Recovered       bool
	Notify          bool
}

// WebhookDeliveryReport is one project scan result
// (POST /v1/runner/webhook-deliveries/report). ScannedUntil is the scan's
// cutoff; the server advances the project watermark to it. Hook, when set,
// reports the repository hook's observed subscription (nil leaves the last
// known health alone, e.g. a runner that could not read the hook).
type WebhookDeliveryReport struct {
	Project      string                       `json:"project"`
	HookID       int64                        `json:"hook_id"`
	ScannedUntil time.Time                    `json:"scanned_until"`
	Deliveries   []WebhookDeliveryObservation `json:"deliveries"`
	Hook         *WebhookHookHealth           `json:"hook,omitempty"`
}

// WebhookDeliveryGroup is the GUID-grouped view of a report's observations.
// Recovered is true when any entry for the GUID has status "OK"; Observation
// is the latest failed entry (to redeliver) or, when recovered, the latest
// OK entry. EarliestDeliveredAt is the earliest delivered_at across the
// group, used as the row's first_seen_at / oldest-failed floor so a later
// attempt does not hide the original delivery time.
type WebhookDeliveryGroup struct {
	GUID                string
	Recovered           bool
	Observation         WebhookDeliveryObservation
	EarliestDeliveredAt time.Time
}

// WebhookDeliveryAction is one redelivery the runner should perform.
type WebhookDeliveryAction struct {
	Project     string `json:"project"`
	GUID        string `json:"guid"`
	DeliveryID  int64  `json:"delivery_id"`
	Attempt     int    `json:"attempt"`
	MaxAttempts int    `json:"max_attempts"`
}

// WebhookDeliverySummary is one recovered/abandoned transition summary in a
// report response.
type WebhookDeliverySummary struct {
	GUID       string `json:"guid"`
	DeliveryID int64  `json:"delivery_id,omitempty"`
	Attempts   int    `json:"attempts"`
	Reason     string `json:"reason,omitempty"`
}

// WebhookDeliveryReportResult is the report endpoint response: due actions
// (already reserved, with attempts incremented and redelivery_requested_at
// set before the response) and recovered/abandoned transition summaries.
type WebhookDeliveryReportResult struct {
	Recorded  int                      `json:"recorded"`
	Recovered []WebhookDeliverySummary `json:"recovered"`
	Abandoned []WebhookDeliverySummary `json:"abandoned"`
	Actions   []WebhookDeliveryAction  `json:"actions"`
	// HookHealth is server-internal (never sent to the runner): the API
	// handler uses Notify to post one project note for a new unhealthy hook.
	HookHealth *WebhookHookHealthChange `json:"-"`
}

// WebhookDeliveryAttemptRequest reports the outcome of executing one action
// (POST /v1/runner/webhook-deliveries/attempts).
type WebhookDeliveryAttemptRequest struct {
	Project    string `json:"project"`
	GUID       string `json:"guid"`
	DeliveryID int64  `json:"delivery_id"`
	Attempt    int    `json:"attempt"`
	HTTPStatus int    `json:"http_status"`
	Error      string `json:"error"`
}

// WebhookDeliveryAttemptResult is the attempts endpoint response.
type WebhookDeliveryAttemptResult struct {
	Project       string     `json:"project"`
	GUID          string     `json:"guid"`
	Attempts      int        `json:"attempts"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	Abandoned     bool       `json:"abandoned,omitempty"`
	Recovered     bool       `json:"recovered,omitempty"`
	Reason        string     `json:"reason,omitempty"`
}

// WebhookDelivery is one stored row of github_webhook_deliveries, used by
// the pure selection helpers.
type WebhookDelivery struct {
	ProjectID             string
	GUID                  string
	DeliveryID            int64
	Event                 string
	Action                string
	Status                string
	StatusCode            int
	FirstSeenAt           time.Time
	LastSeenAt            time.Time
	Attempts              int
	NextAttemptAt         *time.Time
	RedeliveryRequestedAt *time.Time
	LastAttemptAt         *time.Time
	LastAttemptHTTP       int
	LastAttemptError      string
	RecoveredAt           *time.Time
	AbandonedAt           *time.Time
	AbandonReason         string
}

// GroupWebhookDeliveries groups observations by delivery GUID (trimmed,
// empty GUIDs skipped) and picks one representative entry per GUID: the
// latest failed entry when none succeeded, or the latest OK entry when any
// entry has status "OK". "Latest" means highest delivery_id, then later
// delivered_at. Any OK entry recovers the whole GUID.
func GroupWebhookDeliveries(obs []WebhookDeliveryObservation) []WebhookDeliveryGroup {
	type acc struct {
		hasOK, hasFailed bool
		okObs, failedObs WebhookDeliveryObservation
		earliest         time.Time
	}
	byGUID := map[string]*acc{}
	for _, o := range obs {
		guid := strings.TrimSpace(o.GUID)
		if guid == "" {
			continue
		}
		o.GUID = guid
		o.Status = strings.TrimSpace(o.Status)
		a := byGUID[guid]
		if a == nil {
			a = &acc{}
			byGUID[guid] = a
		}
		if o.Status == "OK" {
			if !a.hasOK || webhookObservationNewer(o, a.okObs) {
				a.hasOK, a.okObs = true, o
			}
		} else if !a.hasFailed || webhookObservationNewer(o, a.failedObs) {
			a.hasFailed, a.failedObs = true, o
		}
		if !o.DeliveredAt.IsZero() && (a.earliest.IsZero() || o.DeliveredAt.Before(a.earliest)) {
			a.earliest = o.DeliveredAt
		}
	}
	out := make([]WebhookDeliveryGroup, 0, len(byGUID))
	for guid, a := range byGUID {
		g := WebhookDeliveryGroup{GUID: guid, Recovered: a.hasOK, EarliestDeliveredAt: a.earliest}
		if a.hasOK {
			g.Observation = a.okObs
		} else {
			g.Observation = a.failedObs
		}
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b WebhookDeliveryGroup) int {
		return strings.Compare(a.GUID, b.GUID)
	})
	return out
}

func webhookObservationNewer(a, b WebhookDeliveryObservation) bool {
	if a.DeliveryID != b.DeliveryID {
		return a.DeliveryID > b.DeliveryID
	}
	return a.DeliveredAt.After(b.DeliveredAt)
}

// WebhookRecoveryBackoff returns the delay after the attempt count just
// completed: 2m for attempt 1, doubling each attempt, capped at 30m.
func WebhookRecoveryBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	d := WebhookRecoveryBackoffBase
	for i := 1; i < attempts; i++ {
		if d >= WebhookRecoveryBackoffMax {
			return WebhookRecoveryBackoffMax
		}
		d *= 2
	}
	if d > WebhookRecoveryBackoffMax {
		return WebhookRecoveryBackoffMax
	}
	return d
}

// WebhookDeliveryNotBefore computes the delivery-time floor sent to the
// runner: the oldest unresolved failed delivery if there is one, else the
// watermark minus the overlap, else (first run) now minus the 24h lookback.
func WebhookDeliveryNotBefore(now time.Time, watermark, oldestUnresolved *time.Time) time.Time {
	if oldestUnresolved != nil && !oldestUnresolved.IsZero() {
		return *oldestUnresolved
	}
	if watermark != nil && !watermark.IsZero() {
		return watermark.Add(-WebhookRecoveryOverlap)
	}
	return now.Add(-WebhookRecoveryLookback)
}

// SelectDueWebhookDeliveries splits unresolved rows into due actions (ordered
// oldest failed first, capped at limit) and rows already at the attempt cap
// (which the caller abandons). Terminal rows are ignored. A nil limit uses
// the per-scan action cap; a non-positive maxAttempts uses the default.
func SelectDueWebhookDeliveries(rows []WebhookDelivery, now time.Time, maxAttempts, limit int) (due, exhausted []WebhookDelivery) {
	if maxAttempts <= 0 {
		maxAttempts = DefaultWebhookRecoveryMaxAttempts
	}
	if limit <= 0 {
		limit = WebhookRecoveryActionCap
	}
	for _, r := range rows {
		if r.RecoveredAt != nil || r.AbandonedAt != nil {
			continue
		}
		if r.Attempts >= maxAttempts {
			exhausted = append(exhausted, r)
			continue
		}
		if r.NextAttemptAt == nil || r.NextAttemptAt.After(now) {
			continue
		}
		due = append(due, r)
	}
	sortWebhookDeliveries(due)
	sortWebhookDeliveries(exhausted)
	if len(due) > limit {
		due = due[:limit]
	}
	return due, exhausted
}

func sortWebhookDeliveries(rows []WebhookDelivery) {
	slices.SortFunc(rows, func(a, b WebhookDelivery) int {
		if !a.FirstSeenAt.Equal(b.FirstSeenAt) {
			if a.FirstSeenAt.Before(b.FirstSeenAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.GUID, b.GUID)
	})
}

// WebhookDeliveryExpired reports whether an unresolved delivery is past
// GitHub's retention window and can no longer be redelivered.
func WebhookDeliveryExpired(firstSeenAt, now time.Time, retention time.Duration) bool {
	if firstSeenAt.IsZero() {
		return false
	}
	if retention <= 0 {
		retention = WebhookRecoveryRetention
	}
	return firstSeenAt.Before(now.Add(-retention))
}

// WebhookRecoveryRateLimited reports whether a redelivery outcome is a GitHub
// rate-limit response (429, or 403 which GitHub also uses for secondary rate
// limits, or an error mentioning rate limiting).
func WebhookRecoveryRateLimited(httpStatus int, errMsg string) bool {
	if httpStatus == 429 || httpStatus == 403 {
		return true
	}
	msg := strings.ToLower(errMsg)
	return strings.Contains(msg, "rate limit") || strings.Contains(msg, "secondary rate")
}

// WebhookRecoveryAbandonHTTP returns the abandon reason for terminal HTTP
// statuses from GitHub's redelivery API (404 delivery/hook gone, 422
// unprocessable), or "" when the status does not abandon immediately.
func WebhookRecoveryAbandonHTTP(httpStatus int) string {
	switch httpStatus {
	case 404:
		return WebhookAbandonHTTP404
	case 422:
		return WebhookAbandonHTTP422
	default:
		return ""
	}
}

// WebhookRecoveryAccepted reports whether a redelivery attempt was accepted
// (2xx, no transport error). A 202 is accepted, not delivery success: the
// next scan observes whether the redelivered webhook succeeded.
func WebhookRecoveryAccepted(httpStatus int, errMsg string) bool {
	return httpStatus >= 200 && httpStatus < 300 && strings.TrimSpace(errMsg) == ""
}
