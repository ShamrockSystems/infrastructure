package api

// Model catalog budget API: read the Nix defaults and live overrides, and
// replace or reset the override document. Writes need budget:manage and
// CSRF (the routes use requireSession(true)); reads need only a session.
// Validation is against the Nix catalog (catalog.Validate), and the store
// records who changed what so the page can show updated_by/updated_at.
// There is no audit history (operator, 2026-12-17).

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/model"
)

// catalogOverrideStore is the part of *store.Store the catalog API uses;
// an interface so handler tests need no database.
type catalogOverrideStore interface {
	LoadCatalogOverrides(context.Context) (catalog.Overrides, error)
	ReplaceCatalogOverrides(context.Context, catalog.Overrides, string) error
	ResetCatalogOverrides(context.Context, string) error
}

type CatalogDefaults struct {
	Policy catalog.Policy  `json:"policy"`
	Models []catalog.Model `json:"models"`
}

type CatalogEffective struct {
	Policy catalog.Policy  `json:"policy"`
	Models []catalog.Model `json:"models"`
}

type CatalogView struct {
	Defaults  CatalogDefaults   `json:"defaults"`
	Overrides catalog.Overrides `json:"overrides"`
	Effective CatalogEffective  `json:"effective"`
	Tiers     map[int]string    `json:"tiers"`
	Warnings  []string          `json:"warnings"`
	CanEdit   bool              `json:"can_edit"`
}

func (s *UIServer) overrideStore() catalogOverrideStore {
	if s.catalogStore != nil {
		return s.catalogStore
	}
	if s.store != nil {
		return s.store
	}
	return nil
}

func (s *UIServer) catalogView(ctx context.Context, c auth.Caller) (CatalogView, error) {
	st := s.overrideStore()
	if st == nil {
		return CatalogView{}, errors.New("catalog store unavailable")
	}
	o, err := st.LoadCatalogOverrides(ctx)
	if err != nil {
		return CatalogView{}, err
	}
	var base *catalog.Catalog
	if s.dispatch != nil {
		base = s.dispatch.Catalog()
	}
	effective, warnings := base.Apply(o)
	v := CatalogView{
		Overrides: o,
		Tiers:     map[int]string{},
		Warnings:  warnings,
		CanEdit:   c.HasCap(model.CapBudgetManage),
		Defaults:  CatalogDefaults{Models: []catalog.Model{}},
		Effective: CatalogEffective{Models: []catalog.Model{}},
	}
	if v.Warnings == nil {
		v.Warnings = []string{}
	}
	if base != nil {
		v.Defaults.Policy = base.Policy
		v.Defaults.Models = append(v.Defaults.Models, base.Models...)
		if base.Tiers != nil {
			v.Tiers = base.Tiers
		}
	}
	if effective != nil {
		v.Effective.Policy = effective.Policy
		if effective.Models != nil {
			v.Effective.Models = effective.Models
		}
	}
	return v, nil
}

// recordCatalogCapacity emits capacity.changed when saving or resetting
// overrides changes which tiers have budget (for example, disabling a
// model), so capacity-deferred orchestrator passes wake without waiting
// for the runner's next usage report.
func (s *UIServer) recordCatalogCapacity(ctx context.Context) {
	if s.dispatch == nil || s.store == nil {
		return
	}
	tiers, err := s.dispatch.TiersWithBudget(ctx)
	if err != nil {
		slog.Warn("catalog: computing tiers with budget failed", "err", err)
		return
	}
	if n, err := s.store.RecordCapacity(ctx, tiers); err != nil {
		slog.Warn("catalog: recording capacity.changed failed", "err", err)
	} else if n > 0 {
		slog.Info("catalog: capacity changed", "tiers_available", tiers, "projects", n)
	}
}

func (s *UIServer) handleGetCatalog(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	view, err := s.catalogView(r.Context(), c)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, "load catalog overrides: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *UIServer) handlePutCatalogOverrides(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	if err := c.RequireCap(model.CapBudgetManage, ""); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	var o catalog.Overrides
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<17)).Decode(&o); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	var base *catalog.Catalog
	if s.dispatch != nil {
		base = s.dispatch.Catalog()
	}
	if err := base.Validate(o); err != nil {
		apiErr(w, http.StatusBadRequest, err.Error())
		return
	}
	st := s.overrideStore()
	if st == nil {
		apiErr(w, http.StatusInternalServerError, "catalog store unavailable")
		return
	}
	if err := st.ReplaceCatalogOverrides(r.Context(), o, c.Principal.ID); err != nil {
		apiErr(w, http.StatusInternalServerError, "save catalog overrides: "+err.Error())
		return
	}
	s.recordCatalogCapacity(r.Context())
	view, err := s.catalogView(r.Context(), c)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, "load catalog overrides: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *UIServer) handleDeleteCatalogOverrides(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	if err := c.RequireCap(model.CapBudgetManage, ""); err != nil {
		apiErr(w, http.StatusForbidden, err.Error())
		return
	}
	st := s.overrideStore()
	if st == nil {
		apiErr(w, http.StatusInternalServerError, "catalog store unavailable")
		return
	}
	if err := st.ResetCatalogOverrides(r.Context(), c.Principal.ID); err != nil {
		apiErr(w, http.StatusInternalServerError, "reset catalog overrides: "+err.Error())
		return
	}
	s.recordCatalogCapacity(r.Context())
	view, err := s.catalogView(r.Context(), c)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, "load catalog overrides: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, view)
}
