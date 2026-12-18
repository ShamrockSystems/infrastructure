package api

import (
	"errors"
	"net/http"
	"strconv"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

// handleListSubscriptions serves GET /api/v1/subscriptions. Query params:
// project (slug), run (run id), ticket (key), status, limit.
func (s *UIServer) handleListSubscriptions(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	q := r.URL.Query()
	limit := store.DefaultSubscriptionLimit
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	runID := q.Get("run")
	if runID == "" {
		runID = q.Get("run_id")
	}
	subs, err := s.store.ListSubscriptions(r.Context(), store.ListSubscriptionsFilter{
		Scope:     c.ProjectScope,
		Project:   q.Get("project"),
		RunID:     runID,
		TicketKey: q.Get("ticket"),
		Status:    q.Get("status"),
		Limit:     limit,
	})
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"subscriptions": subs,
		"count":         len(subs),
	})
}

// handleCancelSubscription serves POST /api/v1/subscriptions/{id}/cancel:
// the operator closes an open wait, trigger or rule subscription. It needs
// project:manage on the subscription's project and the session's CSRF token
// (requireSession). A parked run whose last wait this was is woken with
// wait.cancelled; cancelling a rule also disables that rule for the project.
func (s *UIServer) handleCancelSubscription(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	sub, err := s.store.GetSubscription(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, "subscription not found")
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := c.RequireCap(model.CapProjectManage, sub.ProjectSlug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	got, err := s.store.CancelSubscriptionAsOperator(r.Context(), sub.ID, c.Principal.ID, c.Principal.DisplayName, c.Principal.TrustTier)
	if errors.Is(err, store.ErrConflict) {
		apiErr(w, http.StatusConflict, "the subscription is already "+got.Status)
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, "subscription not found")
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Cancelling a rule subscription from the table disables that rule for the
	// project too, so the reconciler does not recreate it on the next sync.
	if sub.OwnerKind == subscriptions.OwnerRule {
		if rule, ok := orchestration.RuleFromNote(sub.Note); ok {
			proj, err := s.store.GetProjectByID(r.Context(), sub.ProjectID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				apiErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			if err == nil {
				kept := make([]string, 0, len(proj.EventRules))
				changed := false
				for _, id := range proj.EventRules {
					if id == rule {
						changed = true
						continue
					}
					kept = append(kept, id)
				}
				if changed {
					if _, err := s.store.UpdateProject(r.Context(), proj.Slug, store.UpdateProjectParams{EventRules: &kept}); err != nil {
						apiErr(w, http.StatusInternalServerError, err.Error())
						return
					}
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscription": got})
}
