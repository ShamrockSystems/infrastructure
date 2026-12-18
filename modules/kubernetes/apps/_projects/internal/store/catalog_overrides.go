package store

// Catalog overrides (migration 009): the policy row and the per-model rows
// the Dispatcher lays over the Nix catalog on every call. The store keeps
// what it is given; checking it against the catalog is catalog.Validate's
// job (the API's, before saving), and the tables' CHECKs are the backstop.
//
// A model's disabled flag needs no new migration: catalog model ids cannot
// contain ':' (catalog.Parse rejects one), so metadata-only rows keyed
// ":disabled:<id>" or ":enabled:<id>" carry an explicit disabled true/false
// beside the model's normal tier/max_concurrent row. Load merges them (the
// newest updated_at supplies updated_by/at); Replace writes and drops the
// same reserved keys, so unchanged rows keep their author and explicit
// false round-trips.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/catalog"
)

const (
	disabledModelPrefix = ":disabled:"
	enabledModelPrefix  = ":enabled:"
)

// LoadCatalogOverrides reads the whole override document. With nothing
// saved it is the zero Overrides.
func (s *Store) LoadCatalogOverrides(ctx context.Context) (catalog.Overrides, error) {
	var o catalog.Overrides
	var by *string
	var at time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT reserve_5h_pct, pace_slack_pct, reviewer_min_tier, trivial_max_tier, orchestrator, updated_by, updated_at
		FROM catalog_policy_override WHERE id
	`).Scan(&o.Policy.Reserve5hPct, &o.Policy.PaceSlackPct, &o.Policy.ReviewerMinTier, &o.Policy.TrivialMaxTier, &o.Policy.Orchestrator, &by, &at)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return catalog.Overrides{}, err
	default:
		if by != nil {
			o.Policy.UpdatedBy = *by
		}
		o.Policy.UpdatedAt = &at
	}

	rows, err := s.pool.Query(ctx, `SELECT model_id, tier, max_concurrent, updated_by, updated_at FROM catalog_model_override ORDER BY model_id`)
	if err != nil {
		return catalog.Overrides{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var tier, maxConcurrent *int
		var by *string
		var at time.Time
		if err := rows.Scan(&key, &tier, &maxConcurrent, &by, &at); err != nil {
			return catalog.Overrides{}, err
		}
		id := key
		var disabled *bool
		switch {
		case strings.HasPrefix(key, disabledModelPrefix):
			id = strings.TrimPrefix(key, disabledModelPrefix)
			v := true
			disabled = &v
		case strings.HasPrefix(key, enabledModelPrefix):
			id = strings.TrimPrefix(key, enabledModelPrefix)
			v := false
			disabled = &v
		}
		m := o.Models[id]
		if disabled != nil {
			m.Disabled = disabled
		} else {
			m.Tier = tier
			m.MaxConcurrent = maxConcurrent
		}
		if m.UpdatedAt == nil || at.After(*m.UpdatedAt) {
			m.UpdatedAt = &at
			if by != nil {
				m.UpdatedBy = *by
			} else {
				m.UpdatedBy = ""
			}
		}
		if o.Models == nil {
			o.Models = map[string]catalog.ModelOverride{}
		}
		o.Models[id] = m
	}
	return o, rows.Err()
}

// ReplaceCatalogOverrides makes the saved overrides exactly o, in one
// transaction: a nil field clears that override, and a model absent from
// o (or with nothing set) loses its row. Rows whose values change record
// by (a principal id; "" for none) and the time; unchanged rows keep who
// last changed them. Its UpdatedBy/UpdatedAt fields are ignored.
func (s *Store) ReplaceCatalogOverrides(ctx context.Context, o catalog.Overrides, by string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// The policy row first: its upsert locks the singleton, so concurrent
	// replaces apply one after the other.
	p := o.Policy
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_policy_override AS c (id, reserve_5h_pct, pace_slack_pct, reviewer_min_tier, trivial_max_tier, orchestrator, updated_by, updated_at)
		VALUES (true, $1, $2, $3, $4, $5, NULLIF($6, ''), now())
		ON CONFLICT (id) DO UPDATE SET
		  reserve_5h_pct = EXCLUDED.reserve_5h_pct,
		  pace_slack_pct = EXCLUDED.pace_slack_pct,
		  reviewer_min_tier = EXCLUDED.reviewer_min_tier,
		  trivial_max_tier = EXCLUDED.trivial_max_tier,
		  orchestrator = EXCLUDED.orchestrator,
		  updated_by = EXCLUDED.updated_by,
		  updated_at = EXCLUDED.updated_at
		WHERE (c.reserve_5h_pct, c.pace_slack_pct, c.reviewer_min_tier, c.trivial_max_tier, c.orchestrator)
		  IS DISTINCT FROM (EXCLUDED.reserve_5h_pct, EXCLUDED.pace_slack_pct, EXCLUDED.reviewer_min_tier, EXCLUDED.trivial_max_tier, EXCLUDED.orchestrator)
	`, p.Reserve5hPct, p.PaceSlackPct, p.ReviewerMinTier, p.TrivialMaxTier, p.Orchestrator, by); err != nil {
		return err
	}
	keep := []string{}
	for id, m := range o.Models {
		if !m.IsSet() {
			continue
		}
		if m.Tier != nil || m.MaxConcurrent != nil {
			keep = append(keep, id)
			if _, err := tx.Exec(ctx, `
				INSERT INTO catalog_model_override AS c (model_id, tier, max_concurrent, updated_by, updated_at)
				VALUES ($1, $2, $3, NULLIF($4, ''), now())
				ON CONFLICT (model_id) DO UPDATE SET
				  tier = EXCLUDED.tier,
				  max_concurrent = EXCLUDED.max_concurrent,
				  updated_by = EXCLUDED.updated_by,
				  updated_at = EXCLUDED.updated_at
				WHERE (c.tier, c.max_concurrent) IS DISTINCT FROM (EXCLUDED.tier, EXCLUDED.max_concurrent)
			`, id, m.Tier, m.MaxConcurrent, by); err != nil {
				return err
			}
		}
		if m.Disabled != nil {
			key := enabledModelPrefix + id
			if *m.Disabled {
				key = disabledModelPrefix + id
			}
			keep = append(keep, key)
			if _, err := tx.Exec(ctx, `
				INSERT INTO catalog_model_override AS c (model_id, tier, max_concurrent, updated_by, updated_at)
				VALUES ($1, NULL, NULL, NULLIF($2, ''), now())
				ON CONFLICT (model_id) DO NOTHING
			`, key, by); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM catalog_model_override WHERE NOT (model_id = ANY($1))`, keep); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ResetCatalogOverrides drops every override, back to the Nix defaults.
// The policy row stays, all NULL, to record who reset it and when (even
// if only model rows were set).
func (s *Store) ResetCatalogOverrides(ctx context.Context, by string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_policy_override (id, updated_by, updated_at) VALUES (true, NULLIF($1, ''), now())
		ON CONFLICT (id) DO UPDATE SET
		  reserve_5h_pct = NULL, pace_slack_pct = NULL, reviewer_min_tier = NULL, trivial_max_tier = NULL, orchestrator = NULL,
		  updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at
	`, by); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM catalog_model_override`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
