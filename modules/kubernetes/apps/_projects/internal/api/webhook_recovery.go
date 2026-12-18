package api

// Runner endpoints for failed GitHub webhook delivery recovery
// (INFRA-93-A): list per-project recovery targets, apply a scan report
// (returning server-scheduled redelivery actions) and record attempt
// outcomes. All three use the herdr runner auth and body caps like
// /v1/runner/prs*; the server makes no GitHub calls and never reads the
// webhook secret. When no webhook secret is configured (no webhook), targets
// answers enabled=false with no projects so the runner never redelivers into
// a 404.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// ConfigureWebhookRecovery sets the public webhook URL base, whether the
// server actually has a webhook secret configured, and the attempt cap from
// PROJECTS_WEBHOOK_RECOVERY_MAX_ATTEMPTS. main calls it after loading the
// secret file; an unconfigured server returns no targets.
func (s *InternalServer) ConfigureWebhookRecovery(configured bool, publicURL string, maxAttempts int) {
	s.webhookRecoveryConfigured = configured
	s.webhookRecoveryPublicURL = strings.TrimRight(strings.TrimSpace(publicURL), "/")
	if maxAttempts <= 0 {
		maxAttempts = model.DefaultWebhookRecoveryMaxAttempts
	}
	s.webhookRecoveryMaxAttempts = maxAttempts
}

func (s *InternalServer) webhookRecoveryLimit() int {
	if s.webhookRecoveryMaxAttempts <= 0 {
		return model.DefaultWebhookRecoveryMaxAttempts
	}
	return s.webhookRecoveryMaxAttempts
}

func (s *InternalServer) webhookRecoveryURL() string {
	return s.webhookRecoveryPublicURL + "/webhooks/github"
}

func (s *InternalServer) handleRunnerWebhookDeliveryTargets(w http.ResponseWriter, r *http.Request) {
	if !s.webhookRecoveryConfigured {
		writeJSON(w, http.StatusOK, model.WebhookDeliveryTargetsResponse{
			Enabled:  false,
			Projects: []model.WebhookDeliveryTarget{},
		})
		return
	}
	projects, err := s.store.ListWebhookDeliveryTargets(r.Context(), s.webhookRecoveryURL(), time.Now().UTC())
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if projects == nil {
		projects = []model.WebhookDeliveryTarget{}
	}
	writeJSON(w, http.StatusOK, model.WebhookDeliveryTargetsResponse{Enabled: true, Projects: projects})
}

// handleRunnerWebhookDeliveryReport applies one project scan result. The
// response carries due redelivery actions (capped per scan, oldest failed
// first) that were reserved atomically before the response, plus
// recovered/abandoned summaries.
func (s *InternalServer) handleRunnerWebhookDeliveryReport(w http.ResponseWriter, r *http.Request) {
	var req model.WebhookDeliveryReport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Project) == "" {
		apiErr(w, http.StatusBadRequest, "project required")
		return
	}
	res, err := s.store.RecordWebhookDeliveryReport(r.Context(), req, s.webhookRecoveryURL(), time.Now().UTC(), s.webhookRecoveryLimit())
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// A newly unhealthy repository hook posts one project note (the store
	// persists the notified marker so later scans stay quiet until recovery).
	// The note carries only required event names, never payloads or secrets.
	if res.HookHealth != nil && res.HookHealth.Notify {
		note := model.WebhookMissingEventsNote(res.HookHealth.Missing)
		if s.lifecycle != nil {
			s.lifecycle.ProjectNote(r.Context(), res.HookHealth.ProjectID, note)
		} else {
			lifecycle.New(s.store, nil).ProjectNote(r.Context(), res.HookHealth.ProjectID, note)
		}
	}
	writeJSON(w, http.StatusOK, res)
}

// handleRunnerWebhookDeliveryAttempt records one redelivery attempt outcome
// reported by the runner.
func (s *InternalServer) handleRunnerWebhookDeliveryAttempt(w http.ResponseWriter, r *http.Request) {
	var req model.WebhookDeliveryAttemptRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Project) == "" || strings.TrimSpace(req.GUID) == "" {
		apiErr(w, http.StatusBadRequest, "project and guid required")
		return
	}
	res, err := s.store.RecordWebhookDeliveryAttempt(r.Context(), req, time.Now().UTC(), s.webhookRecoveryLimit())
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}
