-- Catalog overrides (INFRA-43, part of INFRA-33): the operator's live
-- changes to the model catalog. Nix (PROJECTS_MODEL_CATALOG) describes the
-- defaults; these rows win over them and are re-read on every dispatch
-- (internal/catalog/overrides.go, dispatch.Dispatcher.effective).
--
-- NULL in a value column means "use the Nix default", so a legitimate 0
-- (pace_slack_pct = 0) is not mistaken for unset. There is no history
-- table: updated_by/updated_at are enough (operator, 2026-12-17).
--
-- 008 is taken by INFRA-39; migrations are applied by name in order, so
-- either may land first.

-- One row at most: the policy knobs.
CREATE TABLE IF NOT EXISTS catalog_policy_override (
  id BOOLEAN PRIMARY KEY DEFAULT true CHECK (id),
  reserve_5h_pct DOUBLE PRECISION CHECK (reserve_5h_pct > 0 AND reserve_5h_pct <= 100),
  pace_slack_pct DOUBLE PRECISION CHECK (pace_slack_pct >= 0 AND pace_slack_pct <= 100),
  reviewer_min_tier INT CHECK (reviewer_min_tier >= 1),
  trivial_max_tier INT CHECK (trivial_max_tier >= 1),
  orchestrator TEXT CHECK (orchestrator <> ''),
  updated_by TEXT REFERENCES principals(id) ON DELETE SET NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Per model: tier and concurrency. No foreign key: models live in Nix, and
-- a row for a model Nix no longer lists is skipped with a warning.
-- max_concurrent >= 1: 0 means unlimited in Nix, which an override may not
-- set.
CREATE TABLE IF NOT EXISTS catalog_model_override (
  model_id TEXT PRIMARY KEY CHECK (model_id <> ''),
  tier INT CHECK (tier >= 1),
  max_concurrent INT CHECK (max_concurrent >= 1),
  updated_by TEXT REFERENCES principals(id) ON DELETE SET NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Special (additive) roles for the budget role (INFRA-44), which seeds it:
-- a special role is never a session's primary role; its capabilities are
-- added to it. Here because this migration may land first.
ALTER TABLE virtual_roles ADD COLUMN IF NOT EXISTS special BOOLEAN NOT NULL DEFAULT false;
