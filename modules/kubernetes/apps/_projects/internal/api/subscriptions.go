package api

import (
	"net/http"
	"strconv"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/store"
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
