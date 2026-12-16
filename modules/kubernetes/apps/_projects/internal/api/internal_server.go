package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

type InternalServer struct {
	store    *store.Store
	verifier auth.WorkloadVerifier
	signer   *auth.TokenSigner
	mcp      *mcp.Server
}

func NewInternalServer(st *store.Store, verifier auth.WorkloadVerifier, signer *auth.TokenSigner, mcpSrv *mcp.Server) *InternalServer {
	return &InternalServer{
		store:    st,
		verifier: verifier,
		signer:   signer,
		mcp:      mcpSrv,
	}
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
	mux.HandleFunc("POST /v1/sts/assume", s.handleSTSAssume)
	mux.Handle("/mcp", s.withSTSCaller(s.mcp.HTTPHandler()))
	mux.HandleFunc("POST /v1/runner/claim", s.withRunnerAuth(s.handleRunnerClaim))
	mux.HandleFunc("POST /v1/runner/runs/{id}/status", s.withRunnerAuth(s.handleRunnerStatus))
	mux.HandleFunc("POST /v1/runner/steering/poll", s.withRunnerAuth(s.handleRunnerSteerPoll))
	mux.HandleFunc("POST /v1/runner/steering/{id}/ack", s.withRunnerAuth(s.handleRunnerSteerAck))
	return mux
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
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	run, err := s.store.ClaimNextQueuedRun(r.Context(), req.AllowedPrefixes)
	if errors.Is(err, store.ErrNotFound) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *InternalServer) handleRunnerStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Status    model.RunStatus `json:"status"`
		HCAddr    string          `json:"hc_addr"`
		HCName    string          `json:"hc_name"`
		TurnCount int             `json:"turn_count"`
		LastError string          `json:"last_error"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.store.UpdateRunStatus(r.Context(), id, req.Status, req.HCAddr, req.HCName, req.TurnCount, req.LastError); err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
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
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
