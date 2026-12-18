package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/ci"
	"shamrock.systems/projects/internal/discord"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/metrics"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/scheduler"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/workspace"
	"shamrock.systems/projects/web"
)

type UIServer struct {
	store     *store.Store
	oidc      *auth.OIDCWeb
	discord   discord.ChannelManager
	scheduler *scheduler.Scheduler
	dispatch  *dispatch.Dispatcher
	issuer    string
	publicURL string

	// catalogStore persists model catalog overrides; the store's, but for
	// handler tests.
	catalogStore catalogOverrideStore

	// MaxDispatchesPerPass fills {{max_dispatches}} in orchestrator prompts.
	MaxDispatchesPerPass int
	// MaxConflictFixesPerPass fills {{max_conflict_fixes}} in orchestrator prompts.
	MaxConflictFixesPerPass int

	// GitHub webhook state (INFRA-37-E). The secret lives only in memory,
	// loaded from PROJECTS_GITHUB_WEBHOOK_SECRET_FILE; empty means the
	// endpoint answers 404.
	githubWebhookSecret []byte
	githubOperatorLogin string
	// ciReducer derives main-branch CI state from push/check webhooks
	// (INFRA-134); nil disables it.
	ciReducer *ci.Reducer
	// ciNotes posts server-generated CI state notes to open ci-main ticket
	// threads on canonical ci.main.changed transitions (INFRA-136); nil uses
	// a lifecycle.Service over store+discord.
	ciNotes ci.ChangeNotifier
	// Test overrides for the store/lifecycle dependencies.
	githubStore  githubEventStore
	githubMerger githubTicketMerger
	githubQueue  githubQueueHandler

	// eventHub signals the Events page's live tails (SSE) when an event
	// commits; nil disables GET /api/v1/events/stream. streams counts open
	// tails against maxEventStreams.
	eventHub *events.Hub
	streams  atomic.Int32
	metrics  *metrics.Metrics
}

// SetEventHub enables the Events page's live tail.
func (s *UIServer) SetEventHub(h *events.Hub) { s.eventHub = h }

// SetMetrics enables HTTP and GitHub webhook metrics collection on the UI
// listener. It does not expose /metrics publicly (that lives on the internal
// API listener only).
func (s *UIServer) SetMetrics(m *metrics.Metrics) { s.metrics = m }

func NewUIServer(st *store.Store, oidcWeb *auth.OIDCWeb, dc discord.ChannelManager, sched *scheduler.Scheduler, dp *dispatch.Dispatcher, issuer, publicURL string) *UIServer {
	return &UIServer{
		store:        st,
		dispatch:     dp,
		oidc:         oidcWeb,
		discord:      dc,
		scheduler:    sched,
		issuer:       issuer,
		publicURL:    strings.TrimRight(publicURL, "/"),
		catalogStore: st,
	}
}

func (s *UIServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /auth/login", s.oidc.StartLogin)
	mux.HandleFunc("GET /auth/callback", s.handleCallback)
	mux.HandleFunc("POST /auth/logout", s.handleLogout)
	// GitHub signs deliveries instead of a session; see github_webhook.go.
	mux.HandleFunc("POST /webhooks/github", s.handleGitHubWebhook)

	mux.HandleFunc("GET /api/v1/me", s.handleMe)
	mux.HandleFunc("GET /api/v1/projects", s.requireSession(false, s.handleListProjects))
	mux.HandleFunc("POST /api/v1/projects", s.requireSession(true, s.handleCreateProject))
	mux.HandleFunc("PATCH /api/v1/projects/{slug}", s.requireSession(true, s.handleUpdateProject))
	mux.HandleFunc("POST /api/v1/projects/{slug}/archive", s.requireSession(true, s.handleArchiveProject))
	mux.HandleFunc("POST /api/v1/projects/{slug}/channel", s.requireSession(true, s.handleCreateProjectChannel))
	mux.HandleFunc("GET /api/v1/projects/{slug}/epics", s.requireSession(false, s.handleListEpics))
	mux.HandleFunc("POST /api/v1/projects/{slug}/epics", s.requireSession(true, s.handleCreateEpic))
	mux.HandleFunc("POST /api/v1/epics/{id}/close", s.requireSession(true, s.handleCloseEpic))
	mux.HandleFunc("GET /api/v1/projects/{slug}/tickets", s.requireSession(false, s.handleListTickets))
	mux.HandleFunc("GET /api/v1/projects/{slug}/stacks", s.requireSession(false, s.handleListStacks))
	mux.HandleFunc("POST /api/v1/projects/{slug}/tickets", s.requireSession(true, s.handleCreateTicket))
	mux.HandleFunc("POST /api/v1/projects/{slug}/orchestrate", s.requireSession(true, s.handleOrchestrate))

	mux.HandleFunc("GET /api/v1/tickets/{key}", s.requireSession(false, s.handleGetTicket))
	mux.HandleFunc("PATCH /api/v1/tickets/{key}", s.requireSession(true, s.handleUpdateTicket))
	mux.HandleFunc("POST /api/v1/tickets/{key}/transition", s.requireSession(true, s.handleTransitionTicket))
	mux.HandleFunc("POST /api/v1/tickets/{key}/dependencies", s.requireSession(true, s.handleAddTicketDependency))
	mux.HandleFunc("DELETE /api/v1/tickets/{key}/dependencies/{blocker_key}", s.requireSession(true, s.handleRemoveTicketDependency))

	mux.HandleFunc("GET /api/v1/messages", s.requireSession(false, s.handleListMessages))
	mux.HandleFunc("POST /api/v1/messages", s.requireSession(true, s.handlePostMessage))
	mux.HandleFunc("POST /api/v1/clarifications/{id}/answer", s.requireSession(true, s.handleAnswerClarification))

	mux.HandleFunc("GET /api/v1/events", s.requireSession(false, s.handleListEvents))
	mux.HandleFunc("GET /api/v1/events/stream", s.requireSession(false, s.handleEventStream))
	mux.HandleFunc("GET /api/v1/subscriptions", s.requireSession(false, s.handleListSubscriptions))
	mux.HandleFunc("POST /api/v1/subscriptions/{id}/cancel", s.requireSession(true, s.handleCancelSubscription))

	mux.HandleFunc("GET /api/v1/runs", s.requireSession(false, s.handleListRuns))
	mux.HandleFunc("GET /api/v1/runs/{id}", s.requireSession(false, s.handleGetRun))
	mux.HandleFunc("POST /api/v1/runs/{id}/stop", s.requireSession(true, s.handleStopRun))
	mux.HandleFunc("POST /api/v1/runs/{id}/steer", s.requireSession(true, s.handleSteerRun))
	mux.HandleFunc("GET /api/v1/tickets/{key}/brief", s.requireSession(false, s.handleTicketBrief))
	mux.HandleFunc("GET /api/v1/schedules/preview", s.requireSession(false, s.handleSchedulePreview))
	mux.HandleFunc("DELETE /api/v1/admin/bindings/{id}", s.requireSession(true, s.handleDeleteBinding))
	mux.HandleFunc("GET /api/v1/capacity", s.requireSession(false, s.handleCapacity))
	mux.HandleFunc("GET /api/v1/catalog", s.requireSession(false, s.handleGetCatalog))
	mux.HandleFunc("PUT /api/v1/catalog/overrides", s.requireSession(true, s.handlePutCatalogOverrides))
	mux.HandleFunc("DELETE /api/v1/catalog/overrides", s.requireSession(true, s.handleDeleteCatalogOverrides))
	mux.HandleFunc("POST /api/v1/runs", s.requireSession(true, s.handleCreateRun))

	mux.HandleFunc("GET /api/v1/schedules", s.requireSession(false, s.handleListSchedules))
	mux.HandleFunc("POST /api/v1/schedules", s.requireSession(true, s.handleCreateSchedule))
	mux.HandleFunc("PATCH /api/v1/schedules/{id}", s.requireSession(true, s.handleUpdateSchedule))
	mux.HandleFunc("DELETE /api/v1/schedules/{id}", s.requireSession(true, s.handleDeleteSchedule))
	mux.HandleFunc("POST /api/v1/schedules/{id}/toggle", s.requireSession(true, s.handleToggleSchedule))
	mux.HandleFunc("POST /api/v1/schedules/{id}/run-now", s.requireSession(true, s.handleRunScheduleNow))

	mux.HandleFunc("GET /api/v1/admin/rbac", s.requireSession(false, s.handleGetRBAC))
	mux.HandleFunc("POST /api/v1/admin/principals", s.requireSession(true, s.handleCreatePrincipal))
	mux.HandleFunc("POST /api/v1/admin/bindings", s.requireSession(true, s.handleCreateBinding))

	// Embedded SolidJS SPA fallback.
	distFS, err := fs.Sub(web.DistFS, "dist")
	if err == nil {
		fileSrv := http.FileServer(http.FS(distFS))
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/auth/") || strings.HasPrefix(r.URL.Path, "/webhooks/") {
				http.NotFound(w, r)
				return
			}
			clean := strings.TrimPrefix(r.URL.Path, "/")
			if clean == "" {
				clean = "index.html"
			}
			if _, statErr := fs.Stat(distFS, clean); statErr == nil {
				fileSrv.ServeHTTP(w, r)
				return
			}
			b, readErr := fs.ReadFile(distFS, "index.html")
			if readErr != nil {
				http.Error(w, "UI assets not built", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(b)
		})
	}
	return s.metrics.InstrumentMux("ui", mux, nil, []string{"GET /api/v1/events/stream"})
}

func (s *UIServer) handleCallback(w http.ResponseWriter, r *http.Request) {
	res, err := s.oidc.HandleCallback(r)
	if err != nil {
		http.Error(w, "login failed: "+err.Error(), http.StatusUnauthorized)
		return
	}
	p, err := s.store.UpsertHumanPrincipal(r.Context(), s.issuer, res.Subject, res.DisplayName)
	if err != nil {
		http.Error(w, "failed to record user: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.oidc.IssueCookie(w, r, p.ID, s.issuer, res.Subject, res.DisplayName); err != nil {
		http.Error(w, "failed to create session", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, res.ReturnTo, http.StatusFound)
}

func (s *UIServer) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.oidc.ClearCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

func (s *UIServer) sessionCaller(r *http.Request) (auth.Caller, auth.WebSessionClaims, error) {
	sess, err := s.oidc.ReadCookie(r)
	if err != nil {
		return auth.Caller{}, auth.WebSessionClaims{}, err
	}
	p, err := s.store.GetPrincipalByID(r.Context(), sess.PrincipalID)
	if err != nil {
		return auth.Caller{}, auth.WebSessionClaims{}, err
	}
	role, err := s.store.HighestHumanRole(r.Context(), p.ID)
	if err != nil {
		// Authenticated human with no write binding gets read-only role.
		role = model.VirtualRole{Name: "viewer"}
	}
	specials, err := s.store.ListGlobalSpecialRoles(r.Context(), p.ID)
	if err != nil {
		return auth.Caller{}, auth.WebSessionClaims{}, err
	}
	caller := auth.Caller{Principal: p, Role: role, SessionRef: "web", SpecialRoles: []string{}}
	for _, sr := range specials {
		caller.SpecialRoles = append(caller.SpecialRoles, sr.Name)
		caller.ExtraCaps = append(caller.ExtraCaps, sr.Capabilities...)
	}
	return caller, sess, nil
}

func (s *UIServer) requireSession(checkCSRF bool, next func(http.ResponseWriter, *http.Request, auth.Caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, sess, err := s.sessionCaller(r)
		if err != nil {
			apiErr(w, http.StatusUnauthorized, "login required")
			return
		}
		if checkCSRF {
			got := r.Header.Get("X-CSRF-Token")
			if got == "" || got != sess.CSRF {
				apiErr(w, http.StatusForbidden, "invalid csrf token")
				return
			}
		}
		next(w, r.WithContext(auth.WithCaller(r.Context(), caller)), caller)
	}
}

func (s *UIServer) handleMe(w http.ResponseWriter, r *http.Request) {
	caller, sess, err := s.sessionCaller(r)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":                false,
			"discord_enabled":              s.discord != nil && s.discord.Enabled(),
			"default_orchestrator_backend": s.dispatch.DefaultOrchestrator(r.Context()),
			"default_orchestrator_prompt":  orchestration.DefaultOrchestratorPrompt,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":                true,
		"principal":                    caller.Principal,
		"role":                         caller.Role,
		"capabilities":                 caller.Capabilities(),
		"special_roles":                caller.SpecialRoles,
		"csrf":                         sess.CSRF,
		"discord_enabled":              s.discord != nil && s.discord.Enabled(),
		"default_orchestrator_backend": s.dispatch.DefaultOrchestrator(r.Context()),
		"default_orchestrator_prompt":  orchestration.DefaultOrchestratorPrompt,
	})
}

func (s *UIServer) handleListProjects(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	list, err := s.store.ListProjects(r.Context(), r.URL.Query().Get("archived") == "1")
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if list == nil {
		list = []model.Project{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *UIServer) handleCreateProject(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	if err := c.RequireCap(model.CapProjectManage, ""); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var req struct {
		Slug                string   `json:"slug"`
		KeyPrefix           string   `json:"key_prefix"`
		Name                string   `json:"name"`
		Description         string   `json:"description"`
		OrchestratorBackend string   `json:"orchestrator_backend"`
		OrchestratorPrompt  string   `json:"orchestrator_prompt"`
		OrchestrationMode   string   `json:"orchestration_mode"`
		EventRules          []string `json:"event_rules"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Slug == "" || req.KeyPrefix == "" || req.Name == "" {
		apiErr(w, http.StatusBadRequest, "slug, key_prefix, and name are required")
		return
	}
	mode := strings.TrimSpace(req.OrchestrationMode)
	if mode == "" {
		mode = model.OrchestrationModeScheduled
	}
	if !model.ValidOrchestrationMode(mode) {
		apiErr(w, http.StatusBadRequest, "invalid orchestration_mode: want scheduled, reactive or resident")
		return
	}
	if req.EventRules != nil {
		rules, err := model.NormalizeEventRules(req.EventRules)
		if err != nil {
			apiErr(w, http.StatusBadRequest, "invalid event_rules: "+err.Error())
			return
		}
		req.EventRules = rules
	}
	orchBackend := strings.TrimSpace(req.OrchestratorBackend)
	if err := s.dispatch.ValidBackendSetting(r.Context(), orchBackend); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid orchestrator_backend: "+err.Error())
		return
	}
	pid := c.Principal.ID
	proj, err := s.store.CreateProject(r.Context(), req.Slug, req.KeyPrefix, req.Name, req.Description, &pid, orchBackend, req.OrchestratorPrompt)
	if err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	params := store.UpdateProjectParams{}
	needUpdate := false
	if mode != model.OrchestrationModeScheduled {
		params.OrchestrationMode = &mode
		needUpdate = true
	}
	if req.EventRules != nil {
		params.EventRules = &req.EventRules
		needUpdate = true
	}
	if needUpdate {
		if updated, err := s.store.UpdateProject(r.Context(), proj.Slug, params); err == nil {
			proj = updated
		} else {
			apiErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := orchestration.SyncProjectTriggers(r.Context(), s.store, proj, time.Now()); err != nil {
		slog.Warn("projects: syncing trigger subscriptions failed", "project", proj.Slug, "err", err)
	}
	if err := orchestration.SyncProjectRules(r.Context(), s.store, proj, time.Now()); err != nil {
		slog.Warn("projects: syncing rule subscriptions failed", "project", proj.Slug, "err", err)
	}
	if s.discord != nil && s.discord.Enabled() {
		if b, err := s.discord.EnsureBoardChannel(r.Context(), proj); err == nil {
			proj.DiscordChannelID = b.DiscordChannelID
		}
	}
	writeJSON(w, http.StatusCreated, proj)
}

func (s *UIServer) handleUpdateProject(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	slug := r.PathValue("slug")
	if err := c.RequireCap(model.CapProjectManage, slug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var req struct {
		Name                *string   `json:"name"`
		Description         *string   `json:"description"`
		OrchestratorBackend *string   `json:"orchestrator_backend"`
		OrchestratorPrompt  *string   `json:"orchestrator_prompt"`
		OrchestrationMode   *string   `json:"orchestration_mode"`
		EventRules          *[]string `json:"event_rules"`
		RepoURL             *string   `json:"repo_url"`
		BaseBranch          *string   `json:"base_branch"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<17)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.OrchestrationMode != nil {
		mode := strings.TrimSpace(*req.OrchestrationMode)
		if !model.ValidOrchestrationMode(mode) {
			apiErr(w, http.StatusBadRequest, "invalid orchestration_mode: want scheduled, reactive or resident")
			return
		}
		req.OrchestrationMode = &mode
	}
	if req.EventRules != nil {
		rules, err := model.NormalizeEventRules(*req.EventRules)
		if err != nil {
			apiErr(w, http.StatusBadRequest, "invalid event_rules: "+err.Error())
			return
		}
		req.EventRules = &rules
	}
	if req.OrchestratorBackend != nil {
		// "" means the catalog's orchestrator.
		trimmed := strings.TrimSpace(*req.OrchestratorBackend)
		if trimmed == s.dispatch.DefaultOrchestrator(r.Context()) {
			trimmed = ""
		}
		if err := s.dispatch.ValidBackendSetting(r.Context(), trimmed); err != nil {
			apiErr(w, http.StatusBadRequest, "invalid orchestrator_backend: "+err.Error())
			return
		}
		req.OrchestratorBackend = &trimmed
	}
	if req.RepoURL != nil {
		u := strings.TrimSpace(*req.RepoURL)
		if err := workspace.ValidRepoURL(u); u != "" && err != nil {
			apiErr(w, http.StatusBadRequest, "invalid repo_url: "+err.Error())
			return
		}
		req.RepoURL = &u
	}
	if req.BaseBranch != nil {
		b := strings.TrimSpace(*req.BaseBranch)
		if !workspace.ValidBranch(b) {
			apiErr(w, http.StatusBadRequest, "invalid base_branch")
			return
		}
		req.BaseBranch = &b
	}
	proj, err := s.store.UpdateProject(r.Context(), slug, store.UpdateProjectParams{
		Name:                req.Name,
		Description:         req.Description,
		OrchestratorBackend: req.OrchestratorBackend,
		OrchestratorPrompt:  req.OrchestratorPrompt,
		OrchestrationMode:   req.OrchestrationMode,
		EventRules:          req.EventRules,
		RepoURL:             req.RepoURL,
		BaseBranch:          req.BaseBranch,
	})
	if err != nil {
		apiErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err := orchestration.SyncProjectTriggers(r.Context(), s.store, proj, time.Now()); err != nil {
		slog.Warn("projects: syncing trigger subscriptions failed", "project", proj.Slug, "err", err)
	}
	if err := orchestration.SyncProjectRules(r.Context(), s.store, proj, time.Now()); err != nil {
		slog.Warn("projects: syncing rule subscriptions failed", "project", proj.Slug, "err", err)
	}
	writeJSON(w, http.StatusOK, proj)
}

func (s *UIServer) handleArchiveProject(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	slug := r.PathValue("slug")
	if err := c.RequireCap(model.CapProjectManage, slug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	proj, err := s.store.ArchiveProject(r.Context(), slug)
	if err != nil {
		apiErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err := orchestration.SyncProjectRules(r.Context(), s.store, proj, time.Now()); err != nil {
		slog.Warn("projects: syncing rule subscriptions failed", "project", proj.Slug, "err", err)
	}
	writeJSON(w, http.StatusOK, proj)
}

func (s *UIServer) handleCreateProjectChannel(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	slug := r.PathValue("slug")
	if err := c.RequireCap(model.CapProjectManage, slug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	proj, err := s.store.GetProjectBySlug(r.Context(), slug)
	if err != nil {
		apiErr(w, http.StatusNotFound, "project not found")
		return
	}
	if s.discord == nil || !s.discord.Enabled() {
		apiErr(w, http.StatusServiceUnavailable, "discord bot not connected")
		return
	}
	b, err := s.discord.EnsureBoardChannel(r.Context(), proj)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *UIServer) handleListEpics(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	proj, err := s.store.GetProjectBySlug(r.Context(), r.PathValue("slug"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "project not found")
		return
	}
	epics, err := s.store.ListEpics(r.Context(), proj.ID)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if epics == nil {
		epics = []model.Epic{}
	}
	writeJSON(w, http.StatusOK, epics)
}

// handleListStacks returns the project's native GitHub stacked-PR groups
// from the stored PR rows (INFRA-142): read-only, no GitHub call.
func (s *UIServer) handleListStacks(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	proj, err := s.store.GetProjectBySlug(r.Context(), r.PathValue("slug"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "project not found")
		return
	}
	groups, err := s.store.ListStackGroups(r.Context(), proj.Slug)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stacks": groups})
}

func (s *UIServer) handleCreateEpic(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	slug := r.PathValue("slug")
	if err := c.RequireCap(model.CapEpicManage, slug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	proj, err := s.store.GetProjectBySlug(r.Context(), slug)
	if err != nil {
		apiErr(w, http.StatusNotFound, "project not found")
		return
	}
	var req struct {
		Slug        string `json:"slug"`
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	pid := c.Principal.ID
	ep, err := s.store.CreateEpic(r.Context(), proj.ID, req.Slug, req.Title, req.Description, &pid)
	if err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, ep)
}

func (s *UIServer) handleCloseEpic(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	if err := c.RequireCap(model.CapEpicManage, ""); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	ep, err := s.store.CloseEpic(r.Context(), r.PathValue("id"))
	if err != nil {
		apiErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ep)
}

func (s *UIServer) handleListTickets(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	q := r.URL.Query()
	list, err := s.store.ListTickets(r.Context(), r.PathValue("slug"), q.Get("status"), q.Get("label"), q.Get("q"), q.Get("include_closed") != "0")
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if list == nil {
		list = []model.Ticket{}
	}
	writeJSON(w, http.StatusOK, list)
}

// writeStoreError maps the store's typed relation and dependency errors onto
// HTTP statuses: blocked dispatch/transition and closed/cyclic/conflicting
// state are 409, invalid self or cross-project links are 400, missing
// referents are 404, and anything unrecognised uses fallback (500 for an
// existing resource, 400 for create).
func writeStoreError(w http.ResponseWriter, err error, fallback int) {
	code := fallback
	switch {
	case errors.Is(err, store.ErrDependencyBlocked),
		errors.Is(err, store.ErrConflict),
		errors.Is(err, store.ErrTicketClosed),
		errors.Is(err, store.ErrRelationCycle):
		code = http.StatusConflict
	case errors.Is(err, store.ErrSelfRelation),
		errors.Is(err, store.ErrCrossProject):
		code = http.StatusBadRequest
	case errors.Is(err, store.ErrNotFound):
		code = http.StatusNotFound
	}
	apiErr(w, code, err.Error())
}

func (s *UIServer) handleCreateTicket(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	slug := r.PathValue("slug")
	var req struct {
		EpicID    *string  `json:"epic_id"`
		Title     string   `json:"title"`
		BodyMD    string   `json:"body_md"`
		Status    string   `json:"status"`
		Priority  string   `json:"priority"`
		Labels    []string `json:"labels"`
		ParentKey string   `json:"parent_key"`
		DependsOn []string `json:"depends_on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<18)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	st := model.TicketStatus(req.Status)
	if st == "" {
		st = model.StatusBacklog
	}
	if err := c.ValidateCreateTicket(slug, st); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	proj, err := s.store.GetProjectBySlug(r.Context(), slug)
	if err != nil {
		apiErr(w, http.StatusNotFound, "project not found")
		return
	}
	pid := c.Principal.ID
	t, err := s.store.CreateTicket(r.Context(), store.CreateTicketParams{
		ProjectID:   proj.ID,
		EpicID:      req.EpicID,
		Title:       req.Title,
		BodyMD:      req.BodyMD,
		Status:      st,
		Priority:    req.Priority,
		Labels:      req.Labels,
		SourceTrust: c.Principal.TrustTier,
		CreatedBy:   &pid,
		AssumedRole: c.Role.Name,
		ParentKey:   req.ParentKey,
		DependsOn:   req.DependsOn,
	})
	if err != nil {
		writeStoreError(w, err, http.StatusBadRequest)
		return
	}
	// A ticket created done or wontfix gets no thread, like the sweep.
	if s.discord != nil && s.discord.Enabled() && t.Status != model.StatusDone && t.Status != model.StatusWontFix {
		if b, err := s.discord.EnsureTicketThread(r.Context(), t); err == nil {
			t.DiscordThreadID = b.DiscordChannelID
			t.DiscordURL = model.DiscordChannelURL(b.DiscordGuildID, b.DiscordChannelID)
		}
	}
	writeJSON(w, http.StatusCreated, t)
}

func (s *UIServer) handleGetTicket(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	t, err := s.store.GetTicketByKey(r.Context(), r.PathValue("key"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "ticket not found")
		return
	}
	events, _ := s.store.ListTicketEvents(r.Context(), t.ID)
	msgs, _ := s.store.ListMessages(r.Context(), model.OwnerTicket, t.ID, 100)
	clarifications, _ := s.store.ListClarificationsForTicket(r.Context(), t.ID, 50)
	if clarifications == nil {
		clarifications = []model.Clarification{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":         t,
		"events":         events,
		"messages":       msgs,
		"clarifications": clarifications,
	})
}

func (s *UIServer) handleUpdateTicket(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	t, err := s.store.GetTicketByKey(r.Context(), r.PathValue("key"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "ticket not found")
		return
	}
	if err := c.ValidateEditTicket(t.ProjectSlug, t); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var req struct {
		Title        *string  `json:"title"`
		BodyMD       *string  `json:"body_md"`
		Priority     *string  `json:"priority"`
		Labels       []string `json:"labels"`
		HasLabels    bool     `json:"set_labels"`
		PRURL        *string  `json:"pr_url"`
		CommitSHA    *string  `json:"commit_sha"`
		AssigneeRole *string  `json:"assignee_role"`
		// EpicID: absent leaves it, "" or null clears it.
		EpicID json.RawMessage `json:"epic_id"`
		// ParentKey: absent leaves it, "" or null clears it.
		ParentKey json.RawMessage `json:"parent_key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<18)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	var epicID *string
	clearEpic := false
	if len(req.EpicID) > 0 {
		var e *string
		if err := json.Unmarshal(req.EpicID, &e); err != nil {
			apiErr(w, http.StatusBadRequest, "epic_id: a string or null")
			return
		}
		if e == nil || *e == "" {
			clearEpic = true
		} else {
			ep, err := s.store.GetEpic(r.Context(), *e)
			if err != nil || ep.ProjectID != t.ProjectID {
				apiErr(w, http.StatusBadRequest, "epic not found in this project")
				return
			}
			epicID = e
		}
	}
	if req.Priority != nil && !validPriority(*req.Priority) {
		apiErr(w, http.StatusBadRequest, "priority: low, medium, high or urgent")
		return
	}
	if req.Title != nil && strings.TrimSpace(*req.Title) == "" {
		apiErr(w, http.StatusBadRequest, "title can't be empty")
		return
	}
	parentPresent := len(req.ParentKey) > 0
	parentKey := ""
	if parentPresent {
		var p *string
		if err := json.Unmarshal(req.ParentKey, &p); err != nil {
			apiErr(w, http.StatusBadRequest, "parent_key: a string or null")
			return
		}
		if p != nil {
			parentKey = strings.TrimSpace(*p)
		}
	}
	pid := c.Principal.ID
	hasScalar := req.Title != nil || req.BodyMD != nil || req.Priority != nil || req.Labels != nil ||
		req.HasLabels || req.PRURL != nil || req.CommitSHA != nil || req.AssigneeRole != nil || len(req.EpicID) > 0
	var updated model.Ticket
	if parentPresent {
		updated, err = s.store.SetTicketParent(r.Context(), t.ID, parentKey, &pid, c.Role.Name)
		if err != nil {
			writeStoreError(w, err, http.StatusInternalServerError)
			return
		}
	}
	if hasScalar || !parentPresent {
		updated, err = s.store.UpdateTicket(r.Context(), t.ID, store.UpdateTicketParams{
			EpicID:      epicID,
			ClearEpic:   clearEpic,
			Title:       req.Title,
			BodyMD:      req.BodyMD,
			Priority:    req.Priority,
			Labels:      req.Labels,
			HasLabels:   req.HasLabels || req.Labels != nil,
			PRURL:       req.PRURL,
			CommitSHA:   req.CommitSHA,
			AssigneeRol: req.AssigneeRole,
		}, &pid, c.Role.Name)
		if err != nil {
			writeStoreError(w, err, http.StatusInternalServerError)
			return
		}
	}
	// Reload so the response carries relations too, whether this PATCH changed
	// the parent or only scalar fields.
	if detail, err := s.store.GetTicketByID(r.Context(), t.ID); err == nil {
		updated = detail
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *UIServer) handleAddTicketDependency(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	t, err := s.store.GetTicketByKey(r.Context(), r.PathValue("key"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "ticket not found")
		return
	}
	if err := c.ValidateEditTicket(t.ProjectSlug, t); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var req struct {
		BlockerKey string `json:"blocker_key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	blockerKey := strings.TrimSpace(req.BlockerKey)
	if blockerKey == "" {
		apiErr(w, http.StatusBadRequest, "blocker_key required")
		return
	}
	pid := c.Principal.ID
	updated, err := s.store.AddTicketDependency(r.Context(), t.ID, blockerKey, &pid, c.Role.Name)
	if err != nil {
		writeStoreError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *UIServer) handleRemoveTicketDependency(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	t, err := s.store.GetTicketByKey(r.Context(), r.PathValue("key"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "ticket not found")
		return
	}
	if err := c.ValidateEditTicket(t.ProjectSlug, t); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	blockerKey := strings.TrimSpace(r.PathValue("blocker_key"))
	if blockerKey == "" {
		apiErr(w, http.StatusBadRequest, "blocker_key required")
		return
	}
	pid := c.Principal.ID
	updated, err := s.store.RemoveTicketDependency(r.Context(), t.ID, blockerKey, &pid, c.Role.Name)
	if err != nil {
		writeStoreError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *UIServer) handleTransitionTicket(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	t, err := s.store.GetTicketByKey(r.Context(), r.PathValue("key"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "ticket not found")
		return
	}
	var req struct {
		ToStatus string `json:"to_status"`
		PRURL    string `json:"pr_url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	to := model.TicketStatus(req.ToStatus)
	if err := c.ValidateTransition(t.ProjectSlug, t, to, req.PRURL); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	pid := c.Principal.ID
	updated, err := s.store.TransitionTicket(r.Context(), t.ID, t.Status, to, req.PRURL, &pid, c.Role.Name)
	if errors.Is(err, store.ErrConflict) {
		apiErr(w, http.StatusConflict, "ticket moved concurrently; refresh")
		return
	}
	if err != nil {
		writeStoreError(w, err, http.StatusInternalServerError)
		return
	}
	// The Discord bot reconciles the ticket's thread from the store's
	// tickets-changed hook.
	writeJSON(w, http.StatusOK, updated)
}

func (s *UIServer) handleListMessages(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	q := r.URL.Query()
	ot := model.ChannelOwnerType(q.Get("owner_type"))
	oid := q.Get("owner_id")
	if ot == "" || oid == "" {
		apiErr(w, http.StatusBadRequest, "owner_type and owner_id required")
		return
	}
	msgs, err := s.store.ListMessages(r.Context(), ot, oid, 100)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if msgs == nil {
		msgs = []model.ChannelMessage{}
	}
	writeJSON(w, http.StatusOK, msgs)
}

func (s *UIServer) handlePostMessage(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	if err := c.RequireCap(model.CapDiscordPost, ""); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var req struct {
		OwnerType model.ChannelOwnerType `json:"owner_type"`
		OwnerID   string                 `json:"owner_id"`
		Content   string                 `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Content == "" {
		apiErr(w, http.StatusBadRequest, "content required")
		return
	}
	pid := c.Principal.ID
	if s.discord != nil {
		msg, err := s.discord.Post(r.Context(), discord.PostTarget{OwnerType: req.OwnerType, OwnerID: req.OwnerID}, &pid, c.Role.Name, "", c.Principal.DisplayName, c.Principal.TrustTier, req.Content, false, nil)
		if err != nil {
			apiErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, msg)
		return
	}
	msg, err := s.store.AppendMessage(r.Context(), model.ChannelMessage{
		OwnerType:        req.OwnerType,
		OwnerID:          req.OwnerID,
		Source:           "web",
		ActorPrincipalID: &pid,
		AssumedRole:      c.Role.Name,
		AuthorDisplay:    c.Principal.DisplayName,
		TrustTier:        c.Principal.TrustTier,
		Content:          req.Content,
	})
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, msg)
}

// handleAnswerClarification serves POST /api/v1/clarifications/{id}/answer:
// the operator answers a request_clarification question set interactively.
// It posts the answer as an operator message in the ticket thread (mirroring
// it to Discord when connected), marks the clarification answered, and wakes
// the run parked on its wait. It only records the operator's answer; nothing
// is approved, merged, enqueued or armed.
func (s *UIServer) handleAnswerClarification(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	cl, err := s.store.GetClarification(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, "clarification not found")
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := c.RequireCap(model.CapDiscordPost, cl.ProjectSlug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var req struct {
		Answers []model.ClarificationAnswer `json:"answers"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<17)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if cl.Status != model.ClarificationOpen {
		apiErr(w, http.StatusConflict, "the clarification is already "+cl.Status)
		return
	}
	answers, err := model.NormalizeClarificationAnswers(cl.Questions, req.Answers)
	if err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	pid := c.Principal.ID
	params := store.CompleteClarificationParams{
		ClarificationID:  cl.ID,
		Answers:          answers,
		ActorPrincipalID: pid,
		AssumedRole:      c.Role.Name,
		AuthorDisplay:    c.Principal.DisplayName,
		Trust:            c.Principal.TrustTier,
		Source:           "web",
	}
	if s.discord != nil {
		content := model.FormatClarificationAnswer(cl.TicketKey, answers)
		posted, err := s.discord.Post(r.Context(), discord.PostTarget{OwnerType: model.OwnerTicket, OwnerID: cl.TicketID}, &pid, c.Role.Name, "", c.Principal.DisplayName, c.Principal.TrustTier, content, false, nil)
		if err != nil {
			apiErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		params.AnswerMessageID = posted.ID
	}
	updated, msg, err := s.store.CompleteClarificationAnswer(r.Context(), params)
	if errors.Is(err, store.ErrConflict) {
		apiErr(w, http.StatusConflict, "the clarification is already answered")
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, "clarification not found")
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clarification": updated, "message": msg})
}

func (s *UIServer) handleListRuns(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	q := r.URL.Query()
	limit := 50
	if n, err := fmt.Sscan(q.Get("limit"), &limit); n != 1 || err != nil {
		limit = 50
	}
	list, err := s.store.ListRunsFiltered(r.Context(), store.RunFilter{
		Project: q.Get("project"), TicketKey: q.Get("ticket"), ParentID: q.Get("parent"),
		ActiveOnly: q.Get("active") == "1", Limit: limit,
	})
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if list == nil {
		list = []model.AgentRun{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *UIServer) handleCreateRun(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	var req struct {
		ProjectSlug string `json:"project"`
		TicketKey   string `json:"ticket_key"`
		AssumedRole string `json:"assumed_role"`
		Backend     string `json:"backend"`
		TierMin     int    `json:"tier_min"`
		Trivial     bool   `json:"trivial"`
		Prompt      string `json:"prompt"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<17)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := c.RequireCap(model.CapRunDispatch, req.ProjectSlug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	proj, err := s.store.GetProjectBySlug(r.Context(), req.ProjectSlug)
	if err != nil {
		apiErr(w, http.StatusNotFound, "project not found")
		return
	}
	if req.AssumedRole == "" {
		req.AssumedRole = "worker"
	}
	choice, err := s.dispatch.Resolve(r.Context(), catalog.Request{Backend: strings.TrimSpace(req.Backend), Role: req.AssumedRole, TierMin: req.TierMin, Trivial: req.Trivial})
	if err != nil {
		apiErr(w, http.StatusConflict, err.Error())
		return
	}
	var ticketID *string
	var reviewHead string
	if req.TicketKey != "" {
		t, err := s.store.GetTicketByKey(r.Context(), req.TicketKey)
		if err != nil {
			apiErr(w, http.StatusNotFound, "ticket not found")
			return
		}
		ticketID = &t.ID
		if strings.TrimSpace(req.Prompt) == "" {
			prompt, head, err := s.promptForTicket(r.Context(), t, req.AssumedRole)
			if err != nil {
				apiErr(w, http.StatusBadRequest, err.Error())
				return
			}
			req.Prompt, reviewHead = prompt, head
		} else if req.AssumedRole == "reviewer" && workspace.PRNumber(t.PRURL) == "" {
			apiErr(w, http.StatusBadRequest, t.Key+" has no pull request to review")
			return
		}
		if req.AssumedRole == "reviewer" && reviewHead == "" {
			if pr, err := s.store.GetPullRequestForTicket(r.Context(), t.ID); err == nil {
				reviewHead = pr.HeadSHA
			}
		}
	}
	if strings.TrimSpace(req.Prompt) == "" {
		apiErr(w, http.StatusBadRequest, "a run without a ticket needs a prompt")
		return
	}
	pid := c.Principal.ID
	run, err := s.store.CreateRun(r.Context(), model.AgentRun{
		ProjectID:              proj.ID,
		TicketID:               ticketID,
		RequestedByPrincipalID: &pid,
		AssumedRole:            req.AssumedRole,
		Backend:                choice.Backend,
		Prompt:                 req.Prompt,
		Status:                 model.RunQueued,
		ModelNote:              choice.Note,
		ReviewHeadSHA:          reviewHead,
	})
	if err != nil {
		writeStoreError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func (s *UIServer) handleOrchestrate(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	slug := r.PathValue("slug")
	if err := c.RequireCap(model.CapRunDispatch, slug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	proj, err := s.store.GetProjectBySlug(r.Context(), slug)
	if err != nil {
		apiErr(w, http.StatusNotFound, "project not found")
		return
	}
	var req struct {
		Backend string `json:"backend"`
		Prompt  string `json:"prompt"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req)
	backend := strings.TrimSpace(req.Backend)
	if backend == "" {
		backend = strings.TrimSpace(proj.OrchestratorBackend)
	}
	choice, err := s.dispatch.Resolve(r.Context(), catalog.Request{Backend: backend, Role: "orchestrator"})
	if err != nil {
		apiErr(w, http.StatusConflict, "orchestrator backend: "+err.Error())
		return
	}
	// One pass at a time: two would dispatch the same tickets.
	if active, err := s.store.ListRuns(r.Context(), proj.Slug, true, 50); err == nil {
		for _, run := range active {
			if run.AssumedRole == "orchestrator" {
				apiErr(w, http.StatusConflict, fmt.Sprintf("an orchestrator pass is already %s (run %s)", run.Status, run.ID[:8]))
				return
			}
		}
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		prompt = strings.TrimSpace(proj.OrchestratorPrompt)
	}
	if prompt == "" {
		prompt = orchestration.DefaultOrchestratorPrompt
	}
	prompt = orchestration.RenderOrchestratorPrompt(prompt, proj.Slug, s.MaxDispatchesPerPass, s.MaxConflictFixesPerPass)
	pid := c.Principal.ID
	run, err := s.store.CreateRun(r.Context(), model.AgentRun{
		ProjectID:              proj.ID,
		RequestedByPrincipalID: &pid,
		AssumedRole:            "orchestrator",
		Backend:                choice.Backend,
		ModelNote:              choice.Note,
		Prompt:                 prompt,
		Status:                 model.RunQueued,
	})
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func (s *UIServer) handleListSchedules(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	list, err := s.store.ListSchedules(r.Context(), r.URL.Query().Get("project"))
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if list == nil {
		list = []model.Schedule{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *UIServer) handleCreateSchedule(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	var req struct {
		ProjectSlug    string            `json:"project"`
		Name           string            `json:"name"`
		CronExpr       string            `json:"cron_expr"`
		NthWeekday     *model.NthWeekday `json:"nth_weekday"`
		Timezone       string            `json:"timezone"`
		AssumedRole    string            `json:"assumed_role"`
		Backend        string            `json:"backend"`
		PromptTemplate string            `json:"prompt_template"`
		OverlapPolicy  string            `json:"overlap_policy"`
		Enabled        bool              `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<17)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := c.RequireCap(model.CapScheduleManage, req.ProjectSlug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	proj, err := s.store.GetProjectBySlug(r.Context(), req.ProjectSlug)
	if err != nil {
		apiErr(w, http.StatusNotFound, "project not found")
		return
	}
	if err := s.dispatch.ValidBackendSetting(r.Context(), strings.TrimSpace(req.Backend)); err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Name) == "" || (strings.TrimSpace(req.PromptTemplate) == "" && req.AssumedRole != "orchestrator") {
		apiErr(w, http.StatusBadRequest, "name and prompt_template (optional for orchestrator schedules) are required")
		return
	}
	next, err := scheduler.NextAfter(req.CronExpr, req.NthWeekday, req.Timezone, time.Now().UTC())
	if err != nil {
		apiErr(w, http.StatusBadRequest, "invalid cron: "+err.Error())
		return
	}
	sc, err := s.store.CreateSchedule(r.Context(), model.Schedule{
		ProjectID:      proj.ID,
		Name:           req.Name,
		CronExpr:       req.CronExpr,
		NthWeekday:     req.NthWeekday,
		Timezone:       req.Timezone,
		AssumedRole:    req.AssumedRole,
		Backend:        req.Backend,
		PromptTemplate: req.PromptTemplate,
		OverlapPolicy:  req.OverlapPolicy,
		Enabled:        req.Enabled,
		NextRunAt:      &next,
	})
	if err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, sc)
}

func (s *UIServer) handleUpdateSchedule(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	sc, err := s.store.GetSchedule(r.Context(), r.PathValue("id"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	if err := c.RequireCap(model.CapScheduleManage, sc.ProjectSlug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var req struct {
		Name           *string         `json:"name"`
		CronExpr       *string         `json:"cron_expr"`
		NthWeekday     json.RawMessage `json:"nth_weekday"`
		Timezone       *string         `json:"timezone"`
		AssumedRole    *string         `json:"assumed_role"`
		Backend        *string         `json:"backend"`
		PromptTemplate *string         `json:"prompt_template"`
		OverlapPolicy  *string         `json:"overlap_policy"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<17)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Name != nil {
		sc.Name = strings.TrimSpace(*req.Name)
	}
	if req.CronExpr != nil {
		sc.CronExpr = strings.TrimSpace(*req.CronExpr)
	}
	if len(req.NthWeekday) > 0 {
		if strings.TrimSpace(string(req.NthWeekday)) == "null" {
			sc.NthWeekday = nil
		} else {
			var nw model.NthWeekday
			if err := json.Unmarshal(req.NthWeekday, &nw); err != nil {
				apiErr(w, http.StatusBadRequest, "invalid nth_weekday")
				return
			}
			sc.NthWeekday = &nw
		}
	}
	if req.Timezone != nil {
		sc.Timezone = strings.TrimSpace(*req.Timezone)
	}
	if req.AssumedRole != nil {
		sc.AssumedRole = strings.TrimSpace(*req.AssumedRole)
	}
	if req.Backend != nil {
		sc.Backend = strings.TrimSpace(*req.Backend)
		if err := s.dispatch.ValidBackendSetting(r.Context(), sc.Backend); err != nil {
			apiErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.PromptTemplate != nil {
		sc.PromptTemplate = *req.PromptTemplate
	}
	if req.OverlapPolicy != nil {
		sc.OverlapPolicy = strings.TrimSpace(*req.OverlapPolicy)
	}
	if sc.Name == "" || sc.CronExpr == "" || (strings.TrimSpace(sc.PromptTemplate) == "" && sc.AssumedRole != "orchestrator") {
		apiErr(w, http.StatusBadRequest, "name, cron_expr, and prompt_template (optional for orchestrator schedules) are required")
		return
	}
	next, err := scheduler.NextAfter(sc.CronExpr, sc.NthWeekday, sc.Timezone, time.Now().UTC())
	if err != nil {
		apiErr(w, http.StatusBadRequest, "invalid cron: "+err.Error())
		return
	}
	if sc.Enabled {
		sc.NextRunAt = &next
	} else {
		sc.NextRunAt = nil
	}
	updated, err := s.store.UpdateSchedule(r.Context(), sc)
	if err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *UIServer) handleDeleteSchedule(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	sc, err := s.store.GetSchedule(r.Context(), r.PathValue("id"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	if err := c.RequireCap(model.CapScheduleManage, sc.ProjectSlug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	if err := s.store.DeleteSchedule(r.Context(), sc.ID); err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": sc.ID})
}

func (s *UIServer) handleToggleSchedule(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	if err := c.RequireCap(model.CapScheduleManage, ""); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	sc, err := s.store.GetSchedule(r.Context(), r.PathValue("id"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	var nextPtr *time.Time
	if !sc.Enabled {
		if next, err := scheduler.NextAfter(sc.CronExpr, sc.NthWeekday, sc.Timezone, time.Now().UTC()); err == nil {
			nextPtr = &next
		}
	}
	if err := s.store.SetScheduleEnabled(r.Context(), sc.ID, !sc.Enabled, nextPtr); err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": !sc.Enabled})
}

func (s *UIServer) handleRunScheduleNow(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	if err := c.RequireCap(model.CapScheduleManage, ""); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	sc, err := s.store.GetSchedule(r.Context(), r.PathValue("id"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	pid := c.Principal.ID
	run, err := s.scheduler.Trigger(r.Context(), sc, &pid)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func (s *UIServer) handleGetRBAC(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	principals, _ := s.store.ListPrincipals(r.Context())
	roles, _ := s.store.ListVirtualRoles(r.Context())
	bindings, _ := s.store.ListRoleBindings(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"principals": principals,
		"roles":      roles,
		"bindings":   bindings,
	})
}

func (s *UIServer) handleCreatePrincipal(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	if err := c.RequireCap(model.CapProjectManage, ""); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var req model.Principal
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	p, err := s.store.CreatePrincipal(r.Context(), req)
	if err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *UIServer) handleCreateBinding(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	var req struct {
		PrincipalID string  `json:"principal_id"`
		RoleName    string  `json:"role_name"`
		ProjectID   *string `json:"project_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	role, err := s.store.GetVirtualRole(r.Context(), req.RoleName)
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusBadRequest, "unknown role")
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := c.RequireGrantRole(role); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	if role.Special && req.ProjectID != nil {
		apiErr(w, http.StatusBadRequest, "special roles can only be bound globally")
		return
	}
	if err := s.store.BindPrincipalRole(r.Context(), req.PrincipalID, req.RoleName, req.ProjectID); err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"status": "bound"})
}

func (s *UIServer) handleCapacity(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	rep, err := s.dispatch.Capacity(r.Context())
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func validPriority(p string) bool {
	switch p {
	case "low", "medium", "high", "urgent":
		return true
	}
	return false
}

// defaultBrief is the prompt a run on a ticket gets when none is given.
func defaultBrief(t model.Ticket, role string) (string, error) {
	switch role {
	case "", "worker":
		return orchestration.WorkerPrompt(t), nil
	case "reviewer":
		n := workspace.PRNumber(t.PRURL)
		if n == "" {
			return "", fmt.Errorf("%s has no pull request to review", t.Key)
		}
		return orchestration.ReviewPrompt(t, n), nil
	}
	return "", fmt.Errorf("no standard brief for role %q: write a prompt", role)
}

// promptForTicket is defaultBrief plus a delta re-review's context and the
// PR head the reviewer will check out (INFRA-70-D).
func (s *UIServer) promptForTicket(ctx context.Context, t model.Ticket, role string) (string, string, error) {
	if role != "reviewer" {
		p, err := defaultBrief(t, role)
		return p, "", err
	}
	n := workspace.PRNumber(t.PRURL)
	if n == "" {
		return "", "", fmt.Errorf("%s has no pull request to review", t.Key)
	}
	var pr *model.PullRequest
	if got, err := s.store.GetPullRequestForTicket(ctx, t.ID); err == nil {
		pr = &got
	} else if !errors.Is(err, store.ErrNotFound) {
		return "", "", err
	}
	prompt := orchestration.ReviewPrompt(t, n)
	if delta, ok, err := orchestration.DeltaReviewFor(ctx, s.store, t, pr); err != nil {
		return "", "", err
	} else if ok {
		prompt = orchestration.ReviewPrompt(t, n, delta)
	}
	head := ""
	if pr != nil {
		head = pr.HeadSHA
	}
	return prompt, head, nil
}

func (s *UIServer) handleTicketBrief(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	t, err := s.store.GetTicketByKey(r.Context(), r.PathValue("key"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "ticket not found")
		return
	}
	p, _, err := s.promptForTicket(r.Context(), t, r.URL.Query().Get("role"))
	if err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"prompt": p})
}

func (s *UIServer) handleGetRun(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	run, err := s.store.GetRun(r.Context(), r.PathValue("id"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "run not found")
		return
	}
	steering, _ := s.store.ListRunSteering(r.Context(), run.ID)
	children, _ := s.store.ListRunsFiltered(r.Context(), store.RunFilter{ParentID: run.ID, Limit: 50})
	if steering == nil {
		steering = []model.SteeringMessage{}
	}
	if children == nil {
		children = []model.AgentRun{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run, "steering": steering, "children": children})
}

// handleStopRun cancels a queued run outright, and asks the runner to
// interrupt (stop the current turn) or kill (end the run, close its
// terminal) a launched one.
func (s *UIServer) handleStopRun(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	run, err := s.store.GetRun(r.Context(), r.PathValue("id"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "run not found")
		return
	}
	if err := c.RequireCap(model.CapRunStop, run.ProjectSlug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var req struct {
		Kill bool `json:"kill"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req)
	if !run.Status.IsActive() {
		apiErr(w, http.StatusConflict, "the run already ended ("+string(run.Status)+")")
		return
	}
	if run.Status == model.RunQueued {
		if req.Kill {
			if got, err := s.store.CancelQueuedRun(r.Context(), run.ID, "cancelled by "+c.Principal.DisplayName+" before it started"); err == nil {
				writeJSON(w, http.StatusOK, map[string]any{"run": got, "action": "cancelled"})
				return
			} else if !errors.Is(err, store.ErrConflict) {
				apiErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			// Claimed meanwhile: stop it through the runner.
		} else {
			apiErr(w, http.StatusConflict, "the run hasn't started: nothing to interrupt")
			return
		}
	}
	msg, action := "__interrupt__", "interrupt requested"
	if req.Kill {
		msg, action = "__kill__", "stop requested"
	}
	if _, err := s.store.EnqueueSteering(r.Context(), run.ID, "", model.SteerInterrupt, msg); err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"run": run, "action": action})
}

func (s *UIServer) handleSteerRun(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	run, err := s.store.GetRun(r.Context(), r.PathValue("id"))
	if err != nil {
		apiErr(w, http.StatusNotFound, "run not found")
		return
	}
	if err := c.RequireCap(model.CapHerdrSteer, run.ProjectSlug); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var req struct {
		Message string             `json:"message"`
		Mode    model.SteeringMode `json:"mode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" || strings.HasPrefix(req.Message, "__") {
		apiErr(w, http.StatusBadRequest, "message required")
		return
	}
	switch req.Mode {
	case "":
		req.Mode = model.SteerQueue
	case model.SteerQueue, model.SteerInterrupt, model.SteerImmediate:
	default:
		apiErr(w, http.StatusBadRequest, "mode: queue, interrupt or immediate")
		return
	}
	if !run.Status.IsActive() {
		apiErr(w, http.StatusConflict, "the run already ended ("+string(run.Status)+")")
		return
	}
	m, err := s.store.EnqueueSteering(r.Context(), run.ID, "", req.Mode, req.Message)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

// handleSchedulePreview returns a cadence's next five times, for the
// schedule form.
func (s *UIServer) handleSchedulePreview(w http.ResponseWriter, r *http.Request, _ auth.Caller) {
	q := r.URL.Query()
	tz := q.Get("tz")
	if tz == "" {
		tz = "UTC"
	}
	var nth *model.NthWeekday
	if v := q.Get("nth"); v != "" {
		var wd, n int
		if _, err := fmt.Sscanf(v, "%d:%d", &n, &wd); err != nil {
			apiErr(w, http.StatusBadRequest, "nth: <n>:<weekday>")
			return
		}
		nth = &model.NthWeekday{Nth: n, Weekday: wd}
	}
	next := []time.Time{}
	from := time.Now()
	for i := 0; i < 5; i++ {
		t, err := scheduler.NextAfter(q.Get("cron"), nth, tz, from)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"error": err.Error(), "next": next})
			return
		}
		next = append(next, t)
		from = t
	}
	writeJSON(w, http.StatusOK, map[string]any{"next": next})
}

func (s *UIServer) handleDeleteBinding(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	id := r.PathValue("id")
	bindings, err := s.store.ListRoleBindings(r.Context())
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var target *model.PrincipalRoleBinding
	for i := range bindings {
		if bindings[i].ID == id {
			target = &bindings[i]
			break
		}
	}
	if target == nil {
		apiErr(w, http.StatusNotFound, "binding not found")
		return
	}
	role, err := s.store.GetVirtualRole(r.Context(), target.RoleName)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := c.RequireGrantRole(role); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	if target.PrincipalID == c.Principal.ID && (target.RoleName == c.Role.Name || slices.Contains(c.SpecialRoles, target.RoleName)) {
		apiErr(w, http.StatusConflict, "that is the binding you are signed in with: removing it would lock you out")
		return
	}
	b, err := s.store.DeleteRoleBinding(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		apiErr(w, http.StatusNotFound, "binding not found")
		return
	}
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, b)
}
