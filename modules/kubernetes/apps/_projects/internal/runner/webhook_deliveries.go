package runner

// Failed GitHub webhook delivery recovery (INFRA-93-C).
//
// Projects owns the recovery state, retry policy/backoff, attempt caps and
// the redelivery_requested_at marker that makes a redelivered event carry
// data.reconciled=true (INFRA-93-A/B). The runner stays stateless and only
// talks to GitHub (through `gh` as shamrock-agents) and the authenticated
// Projects runner endpoints:
//
//  1. POST /v1/runner/webhook-deliveries/targets: projects with a repo, the
//     public webhook URL, the cached hook id (0 means discover) and the
//     delivery-time floor not_before derived from the server watermark/oldest
//     unresolved failure. A failed targets call means no GitHub calls at all.
//  2. Per project, discover the repository webhook when hook_id is 0 with
//     `gh api --paginate repos/{owner}/{repo}/hooks?per_page=100`, or re-read
//     the cached hook with `gh api repos/{owner}/{repo}/hooks/{id}` on every
//     scan so a subscription edited after discovery is still noticed. The
//     decode type deliberately keeps only id/active/events/config.url: the
//     hooks response contains config.secret, and the runner must never
//     decode, log or store it. config.url is matched exactly (scheme/host
//     case-insensitive, trailing slash ignored), preferring a unique active
//     hook; zero matches or remaining ambiguity skip the project, never
//     guess. A cached hook id that 404s is rediscovered once. When the
//     hook's events lack push, check_run or check_suite (INFRA-137), the
//     runner logs a warning with only the missing event names and includes
//     the observed hook health in the report so the server can flag it.
//  3. List deliveries with `gh api --paginate --slurp .../deliveries` (all
//     pages flattened). Do not ask GitHub for ?status=failure: timeout
//     deliveries can have status_code outside 400-599 and GitHub itself
//     selects on status. Client-side, entries older than not_before are
//     ignored, observations are grouped by guid (any attempt with status
//     "OK" means that GUID recovered), and one representative per GUID is
//     reported to POST /v1/runner/webhook-deliveries/report. The server
//     replies with reserved due actions plus recovered/abandoned summaries.
//  4. Execute each action sequentially with `gh api --include -X POST
//     .../deliveries/{id}/attempts`, capturing the HTTP status (202 accepted;
//     404/422 are delivery-specific abandon reasons). Report every outcome
//     to POST /v1/runner/webhook-deliveries/attempts. A 403/429/rate-limit or
//     any other gh error stops the cycle so a burst cannot spend attempts
//     blindly; the server defers rate-limited attempts without burning one.
//
// Logs are structured slog fields only: IDs, event/action/status, attempt
// counts, HTTP statuses and missing required event names. Never payloads,
// request/response headers, tokens or the webhook secret.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
)

const (
	webhookRecoveryDefaultInterval = 5 * time.Minute
	webhookDeliveriesPerPage       = 100
	webhookAttemptErrorCap         = 2048
)

// ghHook is the minimal repository webhook view the runner decodes. The
// GitHub hooks response also carries config.secret; it is deliberately not
// part of this type so it is never decoded, logged, stored or forwarded.
type ghHook struct {
	ID     int64    `json:"id"`
	Active bool     `json:"active"`
	Events []string `json:"events"`
	Config struct {
		URL string `json:"url"`
	} `json:"config"`
}

// ghDelivery is the minimal delivery entry the runner decodes. Request and
// response payloads/headers in GitHub's response are deliberately ignored.
type ghDelivery struct {
	ID          int64     `json:"id"`
	GUID        string    `json:"guid"`
	DeliveredAt time.Time `json:"delivered_at"`
	Redelivery  bool      `json:"redelivery"`
	Status      string    `json:"status"`
	StatusCode  int       `json:"status_code"`
	Event       string    `json:"event"`
	Action      string    `json:"action"`
}

// decodeGHList decodes both `gh api --paginate`'s concatenated JSON arrays
// (hooks) and `--paginate --slurp`'s nested outer array of pages
// (deliveries), flattening every page into one slice.
func decodeGHList[T any](raw []byte) ([]T, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var out []T
	for {
		var doc json.RawMessage
		if err := dec.Decode(&doc); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		items, err := decodeGHValue[T](doc)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func decodeGHValue[T any](raw []byte) ([]T, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[0] != '[' {
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		return []T{v}, nil
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, err
	}
	var out []T
	for _, elem := range elems {
		elem = bytes.TrimSpace(elem)
		if len(elem) == 0 {
			continue
		}
		if elem[0] == '[' {
			sub, err := decodeGHValue[T](elem)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
			continue
		}
		var v T
		if err := json.Unmarshal(elem, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func parseGHHooks(raw []byte) ([]ghHook, error) {
	hooks, err := decodeGHList[ghHook](raw)
	if err != nil {
		return nil, fmt.Errorf("gh api hooks: %w", err)
	}
	return hooks, nil
}

func parseGHHook(raw []byte) (ghHook, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ghHook{}, fmt.Errorf("gh api hook: empty response")
	}
	var hook ghHook
	if err := json.Unmarshal(raw, &hook); err != nil {
		return ghHook{}, fmt.Errorf("gh api hook: %w", err)
	}
	return hook, nil
}

func parseGHDeliveries(raw []byte) ([]ghDelivery, error) {
	deliveries, err := decodeGHList[ghDelivery](raw)
	if err != nil {
		return nil, fmt.Errorf("gh api deliveries: %w", err)
	}
	return deliveries, nil
}

// normalizeWebhookURL canonicalises the parts GitHub treats loosely (scheme
// and host case, trailing slash) while keeping the path exact.
func normalizeWebhookURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme == "" {
		return strings.TrimRight(raw, "/")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String()
}

func hookMatchesURL(hook ghHook, webhookURL string) bool {
	want := normalizeWebhookURL(webhookURL)
	if want == "" {
		return false
	}
	return normalizeWebhookURL(hook.Config.URL) == want
}

// selectWebhookHook returns the unique hook whose config.url matches
// webhookURL. With several URL matches, a single active hook is preferred;
// zero matches or remaining ambiguity report ok=false (never guess).
func selectWebhookHook(hooks []ghHook, webhookURL string) (hook ghHook, matches int, ok bool) {
	var matched, active []ghHook
	for _, h := range hooks {
		if !hookMatchesURL(h, webhookURL) {
			continue
		}
		matched = append(matched, h)
		if h.Active {
			active = append(active, h)
		}
	}
	switch {
	case len(matched) == 1:
		return matched[0], len(matched), true
	case len(matched) > 1 && len(active) == 1:
		return active[0], len(matched), true
	default:
		return ghHook{}, len(matched), false
	}
}

// selectWebhookDeliveries converts parsed GitHub deliveries into the
// observations to report. Entries delivered before notBefore are ignored,
// observations are grouped by GUID (any status "OK" attempt recovers the
// whole GUID), and one representative per GUID is returned: the latest OK
// entry when recovered, otherwise the latest failed entry. Recovered groups
// are included so the server can close previously-failed rows; only groups
// without an OK entry can be scheduled for redelivery.
func selectWebhookDeliveries(deliveries []ghDelivery, notBefore time.Time) []model.WebhookDeliveryObservation {
	obs := make([]model.WebhookDeliveryObservation, 0, len(deliveries))
	for _, d := range deliveries {
		if !notBefore.IsZero() && d.DeliveredAt.Before(notBefore) {
			continue
		}
		obs = append(obs, model.WebhookDeliveryObservation{
			GUID:        d.GUID,
			DeliveryID:  d.ID,
			DeliveredAt: d.DeliveredAt,
			Status:      d.Status,
			StatusCode:  d.StatusCode,
			Event:       d.Event,
			Action:      d.Action,
			Redelivery:  d.Redelivery,
		})
	}
	groups := model.GroupWebhookDeliveries(obs)
	out := make([]model.WebhookDeliveryObservation, 0, len(groups))
	for _, g := range groups {
		out = append(out, g.Observation)
	}
	return out
}

// webhookRecoveryLoop runs recoverWebhookDeliveries every
// WebhookRecoveryInterval until ctx ends (same pattern as prProbeLoop).
func (r *Runner) webhookRecoveryLoop(ctx context.Context) {
	interval := r.cfg.WebhookRecoveryInterval
	if interval <= 0 {
		interval = webhookRecoveryDefaultInterval
	}
	for {
		r.recoverWebhookDeliveries(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// webhookCycleResult tells the project walk whether to keep going or stop
// the whole cycle (GitHub/rate-limit errors stop so a burst does not spend
// the remaining actions against a broken or throttled API).
type webhookCycleResult int

const (
	webhookCycleContinue webhookCycleResult = iota
	webhookCycleStop
)

func (r *Runner) nowUTC() time.Time {
	if r.now != nil {
		return r.now().UTC()
	}
	return time.Now().UTC()
}

func (r *Runner) recoverWebhookDeliveries(ctx context.Context) {
	var out model.WebhookDeliveryTargetsResponse
	code, err := r.apiPost(ctx, "/v1/runner/webhook-deliveries/targets", map[string]any{}, &out)
	if err != nil {
		slog.Warn("runner: webhook recovery: targets failed", "err", err)
		return
	}
	if code != 0 && (code < 200 || code >= 300) {
		slog.Warn("runner: webhook recovery: targets failed", "http", code)
		return
	}
	if !out.Enabled {
		return
	}
	for _, target := range out.Projects {
		if ctx.Err() != nil {
			return
		}
		if r.recoverProjectWebhookDeliveries(ctx, target) == webhookCycleStop {
			return
		}
	}
}

func (r *Runner) recoverProjectWebhookDeliveries(ctx context.Context, target model.WebhookDeliveryTarget) webhookCycleResult {
	repoPath, err := ghRepoPath(target.RepoURL)
	if err != nil {
		slog.Warn("runner: webhook recovery: invalid repo_url; skipping project", "project", target.Slug, "err", err)
		return webhookCycleContinue
	}

	hookID := target.HookID
	var hook ghHook
	haveHook := false
	if hookID <= 0 {
		h, ok, err := r.discoverWebhookHook(ctx, target.Slug, repoPath, target.WebhookURL)
		if err != nil {
			slog.Warn("runner: webhook recovery: hook discovery failed; stopping cycle", "project", target.Slug, "err", err)
			return webhookCycleStop
		}
		if !ok {
			return webhookCycleContinue
		}
		hook, hookID, haveHook = h, h.ID, true
	} else {
		h, err := r.getWebhookHook(ctx, repoPath, hookID)
		switch {
		case err == nil:
			hook, haveHook = h, true
		case isGHNotFound(err):
			// A cached hook id can go stale if the hook is deleted/recreated:
			// rediscover once, then list deliveries with the new id.
			h, ok, derr := r.discoverWebhookHook(ctx, target.Slug, repoPath, target.WebhookURL)
			if derr != nil {
				slog.Warn("runner: webhook recovery: hook rediscovery failed; stopping cycle", "project", target.Slug, "hook_id", hookID, "err", derr)
				return webhookCycleStop
			}
			if !ok {
				return webhookCycleContinue
			}
			if h.ID != hookID {
				slog.Info("runner: webhook recovery: rediscovered webhook hook", "project", target.Slug, "old_hook_id", hookID, "hook_id", h.ID)
			}
			hook, hookID, haveHook = h, h.ID, true
		default:
			logWebhookGHFailure("runner: webhook recovery: hook check failed; stopping cycle", target.Slug, hookID, err)
			return webhookCycleStop
		}
	}
	if haveHook {
		if missing := model.MissingWebhookEvents(hook.Events); len(missing) > 0 {
			slog.Warn("runner: webhook recovery: repository webhook is missing required events",
				"project", target.Slug, "hook_id", hookID, "missing_events", missing)
		}
	}

	scanStart := r.nowUTC()
	raw, err := r.listWebhookDeliveries(ctx, repoPath, hookID)
	if err != nil && isGHNotFound(err) {
		// The deliveries listing can 404 just after a hook is recreated:
		// rediscover once and retry the listing with the new id.
		h, ok, derr := r.discoverWebhookHook(ctx, target.Slug, repoPath, target.WebhookURL)
		if derr != nil {
			slog.Warn("runner: webhook recovery: hook rediscovery failed; stopping cycle", "project", target.Slug, "hook_id", hookID, "err", derr)
			return webhookCycleStop
		}
		if !ok {
			return webhookCycleContinue
		}
		if h.ID != hookID {
			slog.Info("runner: webhook recovery: rediscovered webhook hook", "project", target.Slug, "old_hook_id", hookID, "hook_id", h.ID)
			hook, hookID, haveHook = h, h.ID, true
			raw, err = r.listWebhookDeliveries(ctx, repoPath, hookID)
		} else {
			hook, haveHook = h, true
		}
	}
	if err != nil {
		logWebhookGHFailure("runner: webhook recovery: listing deliveries failed; stopping cycle", target.Slug, hookID, err)
		return webhookCycleStop
	}
	deliveries, err := parseGHDeliveries(raw)
	if err != nil {
		slog.Warn("runner: webhook recovery: parsing deliveries failed; stopping cycle", "project", target.Slug, "hook_id", hookID, "err", err)
		return webhookCycleStop
	}

	rep := model.WebhookDeliveryReport{
		Project:      target.Slug,
		HookID:       hookID,
		ScannedUntil: scanStart,
		Deliveries:   selectWebhookDeliveries(deliveries, target.NotBefore),
	}
	if haveHook {
		rep.Hook = &model.WebhookHookHealth{Active: hook.Active, Events: append([]string{}, hook.Events...)}
	}
	var res model.WebhookDeliveryReportResult
	code, err := r.apiPost(ctx, "/v1/runner/webhook-deliveries/report", rep, &res)
	if err != nil {
		slog.Warn("runner: webhook recovery: report failed", "project", target.Slug, "hook_id", hookID, "err", err)
		return webhookCycleContinue
	}
	if code != 0 && (code < 200 || code >= 300) {
		slog.Warn("runner: webhook recovery: report failed", "project", target.Slug, "hook_id", hookID, "http", code)
		return webhookCycleContinue
	}
	logWebhookReportSummaries(target.Slug, res)

	for _, action := range res.Actions {
		if ctx.Err() != nil {
			return webhookCycleStop
		}
		if r.executeWebhookRedelivery(ctx, repoPath, hookID, action) == webhookCycleStop {
			return webhookCycleStop
		}
	}
	return webhookCycleContinue
}

func (r *Runner) getWebhookHook(ctx context.Context, repoPath string, hookID int64) (ghHook, error) {
	raw, err := r.gh(ctx, "api", fmt.Sprintf("repos/%s/hooks/%d", repoPath, hookID))
	if err != nil {
		return ghHook{}, err
	}
	return parseGHHook(raw)
}

func (r *Runner) discoverWebhookHook(ctx context.Context, project, repoPath, webhookURL string) (ghHook, bool, error) {
	raw, err := r.gh(ctx, "api", "--paginate", fmt.Sprintf("repos/%s/hooks?per_page=%d", repoPath, webhookDeliveriesPerPage))
	if err != nil {
		return ghHook{}, false, err
	}
	hooks, err := parseGHHooks(raw)
	if err != nil {
		return ghHook{}, false, err
	}
	hook, matches, ok := selectWebhookHook(hooks, webhookURL)
	if ok {
		return hook, true, nil
	}
	if matches == 0 {
		slog.Warn("runner: webhook recovery: no matching webhook hook; skipping project",
			"project", project, "webhook_url", webhookURL, "hooks", len(hooks))
	} else {
		slog.Warn("runner: webhook recovery: ambiguous matching webhook hooks; skipping project",
			"project", project, "webhook_url", webhookURL, "matches", matches)
	}
	return ghHook{}, false, nil
}

func (r *Runner) listWebhookDeliveries(ctx context.Context, repoPath string, hookID int64) ([]byte, error) {
	return r.gh(ctx, "api", "--paginate", "--slurp",
		fmt.Sprintf("repos/%s/hooks/%d/deliveries?per_page=%d", repoPath, hookID, webhookDeliveriesPerPage))
}

// ghRepoPath turns a project's repo_url into owner/repo for gh api paths.
func ghRepoPath(repoURL string) (string, error) {
	arg, err := ghRepoArg(repoURL)
	if err != nil {
		return "", err
	}
	parts := strings.Split(arg, "/")
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return "", fmt.Errorf("repo_url %q is not a host/owner/repo URL", repoURL)
	}
	return parts[1] + "/" + parts[2], nil
}

func logWebhookReportSummaries(project string, res model.WebhookDeliveryReportResult) {
	for _, r := range res.Recovered {
		slog.Info("runner: webhook recovery: delivery recovered",
			"project", project, "delivery_guid", r.GUID, "delivery_id", r.DeliveryID,
			"attempts", r.Attempts)
	}
	for _, a := range res.Abandoned {
		slog.Warn("runner: webhook recovery: delivery abandoned",
			"project", project, "delivery_guid", a.GUID, "delivery_id", a.DeliveryID,
			"attempts", a.Attempts, "reason", a.Reason)
	}
}

func (r *Runner) executeWebhookRedelivery(ctx context.Context, repoPath string, hookID int64, action model.WebhookDeliveryAction) webhookCycleResult {
	raw, gerr := r.gh(ctx, "api", "--include", "-X", "POST",
		fmt.Sprintf("repos/%s/hooks/%d/deliveries/%d/attempts", repoPath, hookID, action.DeliveryID))
	status := parseGHIncludeStatus(raw)
	if status == 0 && gerr != nil {
		status = httpStatusFromError(gerr)
	}
	errText := webhookAttemptError(status, gerr)
	rateLimited := model.WebhookRecoveryRateLimited(status, errText)
	abandonReason := model.WebhookRecoveryAbandonHTTP(status)
	accepted := model.WebhookRecoveryAccepted(status, errText)

	req := model.WebhookDeliveryAttemptRequest{
		Project:    action.Project,
		GUID:       action.GUID,
		DeliveryID: action.DeliveryID,
		Attempt:    action.Attempt,
		HTTPStatus: status,
		Error:      errText,
	}
	var ares model.WebhookDeliveryAttemptResult
	_, reportErr := r.apiPost(ctx, "/v1/runner/webhook-deliveries/attempts", req, &ares)
	if reportErr != nil {
		slog.Warn("runner: webhook recovery: attempt report failed",
			"project", action.Project, "delivery_guid", action.GUID, "delivery_id", action.DeliveryID,
			"attempt", action.Attempt, "http_status", status, "err", reportErr)
	}

	fields := []any{
		"project", action.Project, "delivery_guid", action.GUID,
		"delivery_id", action.DeliveryID, "attempt", action.Attempt,
		"max_attempts", action.MaxAttempts, "http_status", status,
	}
	switch {
	case rateLimited:
		slog.Warn("runner: webhook recovery: redelivery rate limited; stopping cycle", append(fields, "err", errText)...)
	case abandonReason != "":
		slog.Warn("runner: webhook recovery: delivery abandoned", append(fields, "reason", abandonReason)...)
	case gerr != nil || !accepted:
		slog.Warn("runner: webhook recovery: redelivery failed; stopping cycle", append(fields, "err", errText)...)
	default:
		slog.Info("runner: webhook recovery: redelivery accepted", fields...)
	}
	if reportErr == nil {
		if ares.Abandoned {
			slog.Warn("runner: webhook recovery: attempt outcome abandoned",
				"project", action.Project, "delivery_guid", action.GUID, "delivery_id", action.DeliveryID,
				"attempts", ares.Attempts, "reason", ares.Reason)
		}
		if ares.Recovered {
			slog.Info("runner: webhook recovery: attempt outcome recovered",
				"project", action.Project, "delivery_guid", action.GUID, "delivery_id", action.DeliveryID,
				"attempts", ares.Attempts)
		}
	}

	if rateLimited || (abandonReason == "" && (gerr != nil || !accepted)) {
		return webhookCycleStop
	}
	return webhookCycleContinue
}

func logWebhookGHFailure(msg string, project string, hookID int64, err error) {
	status := httpStatusFromError(err)
	if model.WebhookRecoveryRateLimited(status, err.Error()) {
		slog.Warn(msg, "project", project, "hook_id", hookID, "http_status", status, "rate_limited", true, "err", err)
		return
	}
	slog.Warn(msg, "project", project, "hook_id", hookID, "http_status", status, "err", err)
}

// parseGHIncludeStatus reads the final/only HTTP status line from
// `gh api --include` output (`HTTP/2.0 202 Accepted` plus headers and body).
func parseGHIncludeStatus(raw []byte) int {
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if !strings.HasPrefix(strings.ToUpper(line), "HTTP/") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		code, err := strconv.Atoi(fields[1])
		if err == nil && code >= 100 && code <= 599 {
			return code
		}
	}
	return 0
}

// httpStatusFromError extracts an HTTP status from gh's error text, e.g.
// "gh api: HTTP 404: Not Found (https://api.github.com/...)".
func httpStatusFromError(err error) int {
	if err == nil {
		return 0
	}
	s := err.Error()
	lower := strings.ToLower(s)
	for _, marker := range []string{"http ", "status code ", "status "} {
		searchFrom := 0
		for {
			rel := strings.Index(lower[searchFrom:], marker)
			if rel < 0 {
				break
			}
			idx := searchFrom + rel + len(marker)
			fields := strings.Fields(strings.TrimSpace(s[idx:]))
			if len(fields) > 0 {
				token := strings.Trim(fields[0], ":,.;()")
				if code, convErr := strconv.Atoi(token); convErr == nil && code >= 100 && code <= 599 {
					return code
				}
			}
			searchFrom = idx
		}
	}
	return 0
}

func isGHNotFound(err error) bool {
	if err == nil {
		return false
	}
	if httpStatusFromError(err) == 404 {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "http 404") || strings.Contains(s, "not found")
}

// webhookAttemptError turns a gh failure into the bounded, status-only error
// reported to Projects and logged: response bodies/headers are never kept.
func webhookAttemptError(status int, err error) string {
	if status >= 400 {
		if text := http.StatusText(status); text != "" {
			return fmt.Sprintf("HTTP %d %s", status, text)
		}
		return fmt.Sprintf("HTTP %d", status)
	}
	if err != nil {
		return truncateWebhookError(err.Error())
	}
	if status == 0 {
		return "gh api: response did not include an HTTP status"
	}
	return ""
}

func truncateWebhookError(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > webhookAttemptErrorCap {
		return s[:webhookAttemptErrorCap]
	}
	return s
}
