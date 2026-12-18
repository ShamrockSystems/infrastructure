package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/metrics"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/redact"
	"shamrock.systems/projects/internal/runner"
	"shamrock.systems/projects/internal/store"
)

// SteeringAcker is told when the runner acknowledges a steering message, so
// the Discord bot can mark the operator's original message (✅ on delivery).
type SteeringAcker interface {
	SteerAcked(ctx context.Context, steeringID, status string)
}

type InternalServer struct {
	store      *store.Store
	verifier   auth.WorkloadVerifier
	signer     *auth.TokenSigner
	mcp        *mcp.Server
	lifecycle  *lifecycle.Service
	dispatch   *dispatch.Dispatcher
	steerAcker SteeringAcker
	metrics    *metrics.Metrics

	// GitHub webhook delivery recovery (INFRA-93-A). configured is false
	// until main confirms the webhook secret was loaded, in which case
	// targets answers with no projects.
	webhookRecoveryConfigured  bool
	webhookRecoveryPublicURL   string
	webhookRecoveryMaxAttempts int

	// armAutoMerge gates returning arm targets for merge-queue auto-merge
	// (INFRA-126). Off (PROJECTS_ARM_AUTO_MERGE unset/false) until the
	// operator enables it after INFRA-121's merge queue and ruleset are live;
	// no targets means the runner makes no GitHub mutation.
	armAutoMerge bool
}

func NewInternalServer(st *store.Store, verifier auth.WorkloadVerifier, signer *auth.TokenSigner, mcpSrv *mcp.Server, lc *lifecycle.Service, dp *dispatch.Dispatcher, ackers ...SteeringAcker) *InternalServer {
	s := &InternalServer{
		dispatch:  dp,
		store:     st,
		verifier:  verifier,
		signer:    signer,
		mcp:       mcpSrv,
		lifecycle: lc,
	}
	if len(ackers) > 0 {
		s.steerAcker = ackers[0]
	}
	return s
}

// ConfigureAutoMergeArming turns arm targets on or off (INFRA-122-C,
// PROJECTS_ARM_AUTO_MERGE, default false). Off is the dormant default.
func (s *InternalServer) ConfigureAutoMergeArming(enabled bool) {
	s.armAutoMerge = enabled
}

// SetMetrics exposes GET /metrics on the cluster-internal API listener and
// enables HTTP/runner metrics collection.
func (s *InternalServer) SetMetrics(m *metrics.Metrics) {
	s.metrics = m
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func apiErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *InternalServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	if s.metrics != nil {
		mux.Handle("GET /metrics", s.metrics.Handler())
	}
	mux.HandleFunc("POST /v1/sts/assume", s.handleSTSAssume)
	mux.Handle("/mcp", s.withSTSCaller(s.mcp.HTTPHandler()))
	mux.HandleFunc("POST /v1/runner/claim", s.withRunnerAuth(s.handleRunnerClaim))
	mux.HandleFunc("POST /v1/runner/runs/{id}/status", s.withRunnerAuth(s.handleRunnerStatus))
	mux.HandleFunc("POST /v1/runner/runs/{id}/cold", s.withRunnerAuth(s.handleRunnerColdPark))
	mux.HandleFunc("POST /v1/runner/runs/{id}/activity", s.withRunnerAuth(s.handleRunnerActivity))
	mux.HandleFunc("POST /v1/runner/runs/{id}/abandon", s.withRunnerAuth(s.handleRunnerAbandon))
	mux.HandleFunc("POST /v1/runner/heartbeat", s.withRunnerAuth(s.handleRunnerHeartbeat))
	mux.HandleFunc("POST /v1/runner/usage", s.withRunnerAuth(s.handleRunnerUsage))
	mux.HandleFunc("POST /v1/runner/tickets/state", s.withRunnerAuth(s.handleRunnerTicketState))
	mux.HandleFunc("POST /v1/runner/tickets/{key}/note", s.withRunnerAuth(s.handleRunnerTicketNote))
	mux.HandleFunc("POST /v1/runner/prs/targets", s.withRunnerAuth(s.handleRunnerPRTargets))
	mux.HandleFunc("POST /v1/runner/prs/arm-targets", s.withRunnerAuth(s.handleRunnerPRArmTargets))
	mux.HandleFunc("POST /v1/runner/prs/armed", s.withRunnerAuth(s.handleRunnerPRArmed))
	mux.HandleFunc("POST /v1/runner/prs", s.withRunnerAuth(s.handleRunnerPRs))
	mux.HandleFunc("POST /v1/runner/stacks/link-targets", s.withRunnerAuth(s.handleRunnerStackLinkTargets))
	mux.HandleFunc("POST /v1/runner/stacks/linked", s.withRunnerAuth(s.handleRunnerStackLinked))
	mux.HandleFunc("POST /v1/runner/webhook-deliveries/targets", s.withRunnerAuth(s.handleRunnerWebhookDeliveryTargets))
	mux.HandleFunc("POST /v1/runner/webhook-deliveries/report", s.withRunnerAuth(s.handleRunnerWebhookDeliveryReport))
	mux.HandleFunc("POST /v1/runner/webhook-deliveries/attempts", s.withRunnerAuth(s.handleRunnerWebhookDeliveryAttempt))
	mux.HandleFunc("POST /v1/runner/steering/poll", s.withRunnerAuth(s.handleRunnerSteerPoll))
	mux.HandleFunc("POST /v1/runner/steering/{id}/ack", s.withRunnerAuth(s.handleRunnerSteerAck))
	return s.metrics.InstrumentMux("api", mux, []string{"GET /metrics"}, nil)
}

func (s *InternalServer) authenticateWorkload(r *http.Request) (model.Principal, error) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		return model.Principal{}, errors.New("missing bearer token")
	}
	iss, sub, azp, err := s.verifier.VerifyWorkload(r.Context(), raw)
	if err != nil {
		return model.Principal{}, err
	}
	p, err := s.store.ResolveWorkloadPrincipal(r.Context(), iss, sub, azp)
	if err != nil {
		return model.Principal{}, errors.New("unregistered workload principal")
	}
	return p, nil
}

func (s *InternalServer) handleSTSAssume(w http.ResponseWriter, r *http.Request) {
	p, err := s.authenticateWorkload(r)
	if err != nil {
		apiErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	var req struct {
		Role       string   `json:"role"`
		Projects   []string `json:"projects"`
		SessionRef string   `json:"session_ref"`
		TTL        string   `json:"ttl"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Role == "" {
		apiErr(w, http.StatusBadRequest, "role required")
		return
	}
	role, err := s.store.GetVirtualRole(r.Context(), req.Role)
	if err != nil {
		apiErr(w, http.StatusForbidden, "unknown virtual role")
		return
	}
	// Special roles are additive web-only capabilities: no workload or agent
	// session may ever assume one, even if it is bound to the principal.
	if role.Special {
		apiErr(w, http.StatusForbidden, "special roles cannot be assumed")
		return
	}
	ok, err := s.store.CanAssumeRole(r.Context(), p.ID, role.Name, req.Projects)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		apiErr(w, http.StatusForbidden, "principal not permitted to assume role")
		return
	}

	ttl := time.Duration(role.MaxTTLSeconds) * time.Second
	if req.TTL != "" {
		if d, err := time.ParseDuration(req.TTL); err == nil && d > 0 && d < ttl {
			ttl = d
		}
	}
	if ttl <= 0 {
		ttl = time.Hour
	}

	now := time.Now().UTC()
	exp := now.Add(ttl)
	sess, err := s.store.CreateSTSSession(r.Context(), model.STSSession{
		PrincipalID:  p.ID,
		AssumedRole:  role.Name,
		ProjectScope: req.Projects,
		SessionRef:   req.SessionRef,
		ExpiresAt:    exp,
	})
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	tok, err := s.signer.SignSTS(auth.STSTokenClaims{
		STSID:       sess.ID,
		PrincipalID: p.ID,
		AssumedRole: role.Name,
		Projects:    req.Projects,
		SessionRef:  req.SessionRef,
		Iat:         now.Unix(),
		Exp:         exp.Unix(),
	})
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token":      tok,
		"sts_id":     sess.ID,
		"role":       role.Name,
		"projects":   req.Projects,
		"expires_at": exp.Format(time.RFC3339),
	})
}

func (s *InternalServer) withSTSCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || raw == "" {
			apiErr(w, http.StatusUnauthorized, "missing STS bearer token")
			return
		}
		claims, err := s.signer.VerifySTS(raw, time.Now())
		if err != nil {
			apiErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		sess, err := s.store.GetActiveSTSSession(r.Context(), claims.STSID)
		if err != nil {
			apiErr(w, http.StatusUnauthorized, "sts session expired or revoked")
			return
		}
		p, err := s.store.GetPrincipalByID(r.Context(), sess.PrincipalID)
		if err != nil {
			apiErr(w, http.StatusUnauthorized, "principal not found")
			return
		}
		role, err := s.store.GetVirtualRole(r.Context(), sess.AssumedRole)
		if err != nil {
			apiErr(w, http.StatusForbidden, "role not found")
			return
		}
		if runID := model.RunIDFromSessionRef(sess.SessionRef); runID != "" {
			_ = s.store.TouchRunMCP(r.Context(), runID)
		}
		caller := auth.Caller{
			Principal:    p,
			Role:         role,
			STSSessionID: sess.ID,
			ProjectScope: sess.ProjectScope,
			SessionRef:   sess.SessionRef,
		}
		next.ServeHTTP(w, r.WithContext(auth.WithCaller(r.Context(), caller)))
	})
}

func (s *InternalServer) withRunnerAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.authenticateWorkload(r)
		if err != nil {
			apiErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		if p.TrustTier != model.TrustInternal || p.Azp != "herdr" {
			apiErr(w, http.StatusForbidden, "only herdr runner may access runner endpoints")
			return
		}
		next(w, r)
	}
}

func (s *InternalServer) handleRunnerClaim(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AllowedPrefixes []string `json:"allowed_prefixes"`
		// LaneLimits, when sent, caps launched runs per lane counted from
		// the database, so a restarted runner can't overfill a lane with
		// runs it hasn't re-adopted yet.
		LaneLimits map[runner.Lane]int `json:"lane_limits"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	prefixes := req.AllowedPrefixes
	backends, err := s.store.LaunchedRunBackends(r.Context())
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(req.LaneLimits) > 0 {
		prefixes = runner.PrefixesWithCapacity(prefixes, backends, req.LaneLimits)
	}
	// A model's own concurrency limit (catalog max_concurrent) holds at
	// launch too: queued runs wait for a running one to end.
	launched := map[string]int{}
	for _, b := range backends {
		launched[b]++
	}
	if len(prefixes) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// The limits are the catalog's with the operator's overrides, read
	// once for this claim rather than once per queued run.
	ctx, err := s.dispatch.WithEffective(r.Context())
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	run, err := s.store.ClaimNextQueuedRun(r.Context(), func(backend string) bool {
		return runner.BackendAllowed(backend, prefixes) && !s.dispatch.AtCapacity(ctx, backend, launched[backend])
	})
	if errors.Is(err, store.ErrNotFound) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.metrics.RecordRunClaimed()
	s.withCacheTTL(&run)
	writeJSON(w, http.StatusOK, run)
}

// withCacheTTL sets the run's model's cache_ttl from the Nix catalog
// (INFRA-37-D): the runner compares it with how long a woken run waited.
// cache_ttl has no database override, so the base catalog is the truth.
func (s *InternalServer) withCacheTTL(run *model.AgentRun) {
	if s.dispatch == nil {
		return
	}
	m, ok := s.dispatch.Catalog().ByBackend(run.Backend)
	if !ok {
		return
	}
	if d, ok := m.CacheTTLDuration(); ok {
		secs := int64(d / time.Second)
		run.CacheTTLSeconds = &secs
	}
}

func (s *InternalServer) handleRunnerStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Status    model.RunStatus `json:"status"`
		HCAddr    string          `json:"hc_addr"`
		HCName    string          `json:"hc_name"`
		TurnCount int             `json:"turn_count"`
		LastError string          `json:"last_error"`
		Nudges    int             `json:"nudge_count"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	// A run that already ended server-side (finish_run, abandon, a stop)
	// keeps its final status: the runner's view of the terminal lags.
	if cur, err := s.store.GetRun(r.Context(), id); err == nil && !cur.Status.IsActive() {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ended", "run_status": string(cur.Status)})
		return
	}
	effective, err := s.store.ApplyRunnerStatus(r.Context(), id, req.Status, req.HCAddr, req.HCName, req.TurnCount, req.LastError)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if req.Nudges > 0 {
		_ = s.store.SetRunNudges(r.Context(), id, req.Nudges)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "run_status": effective})
}

// handleRunnerColdPark records that the runner compacted and exited a
// waiting/waking run's pi process and removed its hc terminal (cold parking,
// INFRA-37-J). The run keeps its status, subscriptions and worktree; a later
// wake relaunches `pi --session <run id>`.
func (s *InternalServer) handleRunnerColdPark(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Compacted bool `json:"compacted"`
	}
	// An empty body is fine and means uncompacted (a terminal lost across a
	// herdr restart was converted without pi-vcc).
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req)
	status, err := s.store.MarkRunColdParked(r.Context(), id, req.Compacted)
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "run_status": string(status)})
}

// handleRunnerActivity stores a run's activity snapshot (model.RunActivity,
// v1). Bodies are capped at 32 KiB, a snapshot for an ended run is ignored,
// and redaction runs again here on ingest (the runner redacts before posting).
func (s *InternalServer) handleRunnerActivity(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var a model.RunActivity
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, model.MaxRunActivityBytes))
	if err := dec.Decode(&a); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			apiErr(w, http.StatusRequestEntityTooLarge, "activity body exceeds 32 KiB")
			return
		}
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if a.V != model.RunActivityVersion {
		apiErr(w, http.StatusBadRequest, fmt.Sprintf("unsupported activity version %d", a.V))
		return
	}
	prepareActivity(&a)
	cur, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apiErr(w, http.StatusNotFound, "run not found")
		} else {
			apiErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	if !cur.Status.IsActive() {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ended", "run_status": string(cur.Status)})
		return
	}
	stored, err := s.store.UpdateRunActivity(r.Context(), id, a)
	if errors.Is(err, store.ErrActivityTooLarge) {
		apiErr(w, http.StatusRequestEntityTooLarge, "activity snapshot exceeds 32 KiB")
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !stored {
		// The run ended between the check above and the UPDATE.
		if cur, err := s.store.GetRun(r.Context(), id); err == nil {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ended", "run_status": string(cur.Status)})
			return
		}
		apiErr(w, http.StatusNotFound, "run not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// prepareActivity applies the server-side ingest rules to a snapshot:
// redaction of every free-text field, then the schema's size caps (status_msg
// 200 chars, last_text 400 chars, recent at most 20 newest-last entries) and
// non-null arrays.
func prepareActivity(a *model.RunActivity) {
	redact.RedactActivity(a)
	a.StatusMsg = truncateRunes(a.StatusMsg, 200)
	a.LastText = truncateRunes(a.LastText, 400)
	if len(a.Recent) > 20 {
		a.Recent = a.Recent[len(a.Recent)-20:]
	}
	if a.Children == nil {
		a.Children = []model.ActivityChild{}
	}
	if a.Recent == nil {
		a.Recent = []model.ActivityRecent{}
	}
}

func truncateRunes(s string, max int) string {
	if max <= 0 || len(s) <= max { // byte length bounds the rune count
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// handleRunnerHeartbeat: the runner lists the runs it tracks; the reply is
// every launched run plus those, so it can adopt and drop runs. A runner
// that sends pr_probe_after_seq also gets pr_probe, its "probe now" flag
// (INFRA-77): the projects whose base branch got a push since that github.push
// seq, and the new cursor (store.BasePushesSince). A negative seq asks only
// for the cursor.
func (s *InternalServer) handleRunnerHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RunIDs          []string `json:"run_ids"`
		PRProbeAfterSeq *int64   `json:"pr_probe_after_seq"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	runs, err := s.store.RunnerHeartbeat(r.Context(), req.RunIDs)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if runs == nil {
		runs = []model.AgentRun{}
	}
	for i := range runs {
		s.withCacheTTL(&runs[i])
	}
	resp := map[string]any{"runs": runs}
	if req.PRProbeAfterSeq != nil {
		seq, projects, err := s.store.BasePushesSince(r.Context(), *req.PRProbeAfterSeq)
		if err != nil {
			apiErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp["pr_probe"] = model.PRProbeRequest{Seq: seq, Projects: projects}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleRunnerAbandon: the watchdog closes a run whose agent never called
// finish_run. The payload carries the run's final activity snapshot, which
// the lifecycle service renders as the "Last activity" block (redacted and
// capped here again on ingest, like the activity endpoint does).
func (s *InternalServer) handleRunnerAbandon(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Status   model.RunStatus    `json:"status"`
		Reason   string             `json:"reason"`
		Tail     string             `json:"transcript_tail"`
		Nudges   int                `json:"nudge_count"`
		Activity *model.RunActivity `json:"activity"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<17)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Status == "" {
		req.Status = model.RunAbandoned
	}
	if req.Activity != nil {
		if req.Activity.V == model.RunActivityVersion {
			prepareActivity(req.Activity)
		} else {
			req.Activity = nil
		}
	}
	if req.Nudges > 0 {
		_ = s.store.SetRunNudges(r.Context(), id, req.Nudges)
	}
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		apiErr(w, http.StatusNotFound, "run not found")
		return
	}
	closed, err := s.lifecycle.Abandon(r.Context(), run, req.Status, req.Reason, req.Tail, req.Activity)
	if errors.Is(err, lifecycle.ErrAlreadyClosed) {
		// A retry (the first abandon/finish committed but its response was
		// lost): reload the run so the reply carries its final state, not the
		// active status read before the close attempt.
		final, getErr := s.store.GetRun(r.Context(), id)
		if getErr != nil {
			if errors.Is(getErr, store.ErrNotFound) {
				apiErr(w, http.StatusNotFound, "run not found")
			} else {
				apiErr(w, http.StatusInternalServerError, getErr.Error())
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":     "ended",
			"run_status": string(final.Status),
			"outcome":    final.Outcome,
			"run":        final,
		})
		return
	}
	if err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, closed)
}

func (s *InternalServer) handleRunnerSteerPoll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RunIDs []string `json:"run_ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	msgs, err := s.store.ListPendingSteering(r.Context(), req.RunIDs)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if msgs == nil {
		msgs = []model.SteeringMessage{}
	}
	writeJSON(w, http.StatusOK, msgs)
}

func (s *InternalServer) handleRunnerSteerAck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.store.MarkSteeringDone(r.Context(), id, req.Status, req.Error); err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.steerAcker != nil {
		s.steerAcker.SteerAcked(r.Context(), id, req.Status)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleRunnerTicketState: the worktree sweep asks what became of the
// tickets it holds worktrees for. Missing tickets are left out.
func (s *InternalServer) handleRunnerTicketState(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Keys []string `json:"keys"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	type state struct {
		Status     model.TicketStatus `json:"status"`
		PRURL      string             `json:"pr_url,omitempty"`
		ActiveRuns int                `json:"active_runs"`
	}
	out := map[string]state{}
	for _, k := range req.Keys {
		t, err := s.store.GetTicketByKey(r.Context(), k)
		if err != nil {
			continue
		}
		out[k] = state{Status: t.Status, PRURL: t.PRURL, ActiveRuns: t.ActiveRunCount}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *InternalServer) handleRunnerTicketNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || strings.TrimSpace(req.Content) == "" {
		apiErr(w, http.StatusBadRequest, "content required")
		return
	}
	t, err := s.store.GetTicketByKey(r.Context(), r.PathValue("key"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "ticket not found")
		return
	}
	s.lifecycle.Note(r.Context(), t, req.Content)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleRunnerUsage stores the runner's quota probes.
func (s *InternalServer) handleRunnerUsage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reports []catalog.ProviderUsage `json:"reports"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.store.SaveUsage(r.Context(), req.Reports); err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordCapacity(r.Context())
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// recordCapacity emits capacity.changed when this usage report changed which
// tiers have budget (INFRA-37-F). The report is already saved, so a failure
// here is only logged: the next report compares against the log again.
func (s *InternalServer) recordCapacity(ctx context.Context) {
	if s.dispatch == nil {
		return
	}
	tiers, err := s.dispatch.TiersWithBudget(ctx)
	if err != nil {
		slog.Warn("usage: computing tiers with budget failed", "err", err)
		return
	}
	if n, err := s.store.RecordCapacity(ctx, tiers); err != nil {
		slog.Warn("usage: recording capacity.changed failed", "err", err)
	} else if n > 0 {
		slog.Info("usage: capacity changed", "tiers_available", tiers, "projects", n)
	}
}

// handleRunnerPRTargets lists, per project with a repository, the tickets
// whose PRs the runner's mergeability probe checks (INFRA-73).
func (s *InternalServer) handleRunnerPRTargets(w http.ResponseWriter, r *http.Request) {
	projects, err := s.store.ListPRProbeTargets(r.Context())
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

// handleRunnerPRs records one project's probe result: PR mergeability,
// the merge-conflict label and github.pull_request.mergeability events.
// A report is at most 100 PRs (the runner's gh pr list limit) of a few
// conflicting files each, well under the 1 MiB cap.
func (s *InternalServer) handleRunnerPRs(w http.ResponseWriter, r *http.Request) {
	var req model.PRReport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Project == "" {
		apiErr(w, http.StatusBadRequest, "project required")
		return
	}
	res, err := s.store.RecordPullRequests(r.Context(), req)
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Probe-detected ejections (missed dequeue webhook backstop): the store
	// has labelled the ticket queue-failed and marked the head ejected; post
	// the same kind of thread note once per ejected head.
	for _, ej := range res.QueueEjections {
		reason := ej.Reason
		if reason == "" {
			reason = store.QueueMissedWebhookReason
		}
		if s.lifecycle != nil {
			if _, err := s.lifecycle.MarkQueueFailed(r.Context(), ej.TicketKey, ej.PRURL, "", ej.Number,
				reason, nil); err != nil {
				slog.Warn("runner: queue ejection label/note failed", "ticket", ej.TicketKey, "err", err)
			}
			continue
		}
		t, err := s.store.GetTicketByKey(r.Context(), ej.TicketKey)
		if err != nil {
			slog.Warn("runner: queue ejection note: ticket lookup failed", "ticket", ej.TicketKey, "err", err)
			continue
		}
		s.noteTicket(r.Context(), t, lifecycle.QueueFailedMessage(ej.Number, reason, nil, ""))
	}
	writeJSON(w, http.StatusOK, res)
}

// handleRunnerPRArmTargets lists the reviewed agent PRs the runner may
// enable merge-queue auto-merge for (INFRA-126). With the feature off the
// list is empty, so the runner calls no GitHub mutation.
func (s *InternalServer) handleRunnerPRArmTargets(w http.ResponseWriter, r *http.Request) {
	projects := []model.ArmTargetProject{}
	if s.armAutoMerge {
		got, err := s.store.ListArmTargets(r.Context())
		if err != nil {
			apiErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		projects = got
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

// handleRunnerPRArmed records that the runner enabled merge-queue
// auto-merge for a reviewed PR head and posts the one-line ticket thread
// note. The store re-checks the arm rules against the locked ticket and PR,
// stores armed_head_sha and emits the arm event; a repeated report for the
// same head is idempotent and posts no second note.
func (s *InternalServer) handleRunnerPRArmed(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Project   string `json:"project"`
		TicketKey string `json:"ticket_key"`
		PRURL     string `json:"pr_url"`
		HeadSHA   string `json:"head_sha"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Project) == "" || strings.TrimSpace(req.TicketKey) == "" ||
		strings.TrimSpace(req.PRURL) == "" || strings.TrimSpace(req.HeadSHA) == "" {
		apiErr(w, http.StatusBadRequest, "project, ticket_key, pr_url and head_sha required")
		return
	}
	t, pr, changed, err := s.store.RecordPullRequestArmed(r.Context(), req.Project, req.TicketKey, req.PRURL, req.HeadSHA)
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		apiErr(w, http.StatusConflict, err.Error())
		return
	}
	if changed {
		s.noteTicket(r.Context(), t, fmt.Sprintf("armed #%d at %s; your approval queues it", pr.Number, req.HeadSHA))
	}
	writeJSON(w, http.StatusOK, map[string]any{"armed": true, "changed": changed, "number": pr.Number})
}

// handleRunnerStackLinkTargets lists the stacked dependency edges the
// runner may link into native GitHub stacks (INFRA-151). With
// PROJECTS_STACKED_DISPATCH off the list is empty, so the runner calls no
// GitHub mutation.
func (s *InternalServer) handleRunnerStackLinkTargets(w http.ResponseWriter, r *http.Request) {
	projects := []model.StackLinkTargetProject{}
	if s.store.StackedDispatch {
		got, err := s.store.ListStackLinkTargets(r.Context())
		if err != nil {
			apiErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		projects = got
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

// handleRunnerStackLinked records the outcome of the runner's attempt to
// link one stacked dependency edge on GitHub. A linked outcome is idempotent;
// a failed outcome increments stack_link_attempts and, once the bounded
// attempts are spent, records failed and posts one ticket thread note.
func (s *InternalServer) handleRunnerStackLinked(w http.ResponseWriter, r *http.Request) {
	var req model.StackLinkReport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Project) == "" || strings.TrimSpace(req.TicketKey) == "" || strings.TrimSpace(req.PRURL) == "" {
		apiErr(w, http.StatusBadRequest, "project, ticket_key and pr_url required")
		return
	}
	res, err := s.store.RecordStackLink(r.Context(), req)
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, err.Error())
		return
	}
	if errors.Is(err, store.ErrStackValidation) {
		apiErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// noteTicket posts a system note to a ticket's thread via lifecycle (which
// mirrors it to Discord when the bot is running), or appends it directly in
// tests without a lifecycle service.
func (s *InternalServer) noteTicket(ctx context.Context, t model.Ticket, content string) {
	if s.lifecycle != nil {
		s.lifecycle.Note(ctx, t, content)
		return
	}
	if _, err := s.store.AppendMessage(ctx, model.ChannelMessage{
		OwnerType:     model.OwnerTicket,
		OwnerID:       t.ID,
		Source:        "system",
		AssumedRole:   "system",
		AuthorDisplay: "herdr-runner [watchdog]",
		TrustTier:     model.TrustInternal,
		Content:       content,
	}); err != nil {
		slog.Warn("runner: ticket note failed", "ticket", t.Key, "err", err)
	}
}
