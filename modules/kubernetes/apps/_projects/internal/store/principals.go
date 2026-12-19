package store

// Principals, virtual roles and role bindings, and STS sessions.

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/model"
)

// ── Principals & Roles ───────────────────────────────────────────────────────

func (s *Store) ResolveWorkloadPrincipal(ctx context.Context, issuer, subject, azp string) (model.Principal, error) {
	var p model.Principal
	err := s.pool.QueryRow(ctx, `
		SELECT id, kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier, created_at
		FROM principals
		WHERE issuer = $1 AND kind = 'workload' AND (subject = $2 OR ($3 <> '' AND azp = $3))
		ORDER BY (subject = $2) DESC
		LIMIT 1
	`, issuer, subject, azp).Scan(&p.ID, &p.Kind, &p.Issuer, &p.Subject, &p.Azp, &p.DiscordActorID, &p.DisplayName, &p.TrustTier, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Principal{}, ErrNotFound
	}
	return p, err
}

func (s *Store) GetPrincipalByID(ctx context.Context, id string) (model.Principal, error) {
	var p model.Principal
	err := s.pool.QueryRow(ctx, `
		SELECT id, kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier, created_at
		FROM principals WHERE id = $1
	`, id).Scan(&p.ID, &p.Kind, &p.Issuer, &p.Subject, &p.Azp, &p.DiscordActorID, &p.DisplayName, &p.TrustTier, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Principal{}, ErrNotFound
	}
	return p, err
}

func (s *Store) GetPrincipalByDiscordID(ctx context.Context, discordID string) (model.Principal, error) {
	var p model.Principal
	err := s.pool.QueryRow(ctx, `
		SELECT id, kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier, created_at
		FROM principals WHERE discord_actor_id = $1 LIMIT 1
	`, discordID).Scan(&p.ID, &p.Kind, &p.Issuer, &p.Subject, &p.Azp, &p.DiscordActorID, &p.DisplayName, &p.TrustTier, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Principal{}, ErrNotFound
	}
	return p, err
}

func (s *Store) UpsertHumanPrincipal(ctx context.Context, issuer, subject, displayName string) (model.Principal, error) {
	var p model.Principal
	err := s.pool.QueryRow(ctx, `
		INSERT INTO principals (kind, issuer, subject, display_name, trust_tier)
		VALUES ('human', $1, $2, $3, 'internal')
		ON CONFLICT (issuer, subject) DO UPDATE SET
			display_name = CASE WHEN EXCLUDED.display_name <> '' THEN EXCLUDED.display_name ELSE principals.display_name END
		RETURNING id, kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier, created_at
	`, issuer, subject, displayName).Scan(&p.ID, &p.Kind, &p.Issuer, &p.Subject, &p.Azp, &p.DiscordActorID, &p.DisplayName, &p.TrustTier, &p.CreatedAt)
	return p, err
}

func (s *Store) ListPrincipals(ctx context.Context) ([]model.Principal, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier, created_at
		FROM principals ORDER BY trust_tier, display_name
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Principal
	for rows.Next() {
		var p model.Principal
		if err := rows.Scan(&p.ID, &p.Kind, &p.Issuer, &p.Subject, &p.Azp, &p.DiscordActorID, &p.DisplayName, &p.TrustTier, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CreatePrincipal(ctx context.Context, p model.Principal) (model.Principal, error) {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO principals (kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, created_at
	`, p.Kind, p.Issuer, p.Subject, p.Azp, p.DiscordActorID, p.DisplayName, p.TrustTier).Scan(&p.ID, &p.CreatedAt)
	return p, err
}

func (s *Store) BindPrincipalRole(ctx context.Context, principalID, roleName string, projectID *string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO principal_role_bindings (principal_id, role_name, project_id)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, principalID, roleName, projectID)
	return err
}

func (s *Store) ListRoleBindings(ctx context.Context) ([]model.PrincipalRoleBinding, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, principal_id, role_name, project_id, created_at FROM principal_role_bindings ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.PrincipalRoleBinding
	for rows.Next() {
		var b model.PrincipalRoleBinding
		if err := rows.Scan(&b.ID, &b.PrincipalID, &b.RoleName, &b.ProjectID, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func scanVirtualRole(row rowScanner) (model.VirtualRole, error) {
	var r model.VirtualRole
	var caps, createSt, trans []byte
	if err := row.Scan(&r.Name, &r.Description, &caps, &createSt, &trans,
		&r.RequireSwarmEligible, &r.RequirePRForReview, &r.MaxTTLSeconds, &r.PingCooldownSeconds, &r.Special); err != nil {
		return model.VirtualRole{}, err
	}
	_ = json.Unmarshal(caps, &r.Capabilities)
	_ = json.Unmarshal(createSt, &r.AllowedCreateStatuses)
	_ = json.Unmarshal(trans, &r.AllowedTransitions)
	return r, nil
}

func (s *Store) GetVirtualRole(ctx context.Context, name string) (model.VirtualRole, error) {
	r, err := scanVirtualRole(s.pool.QueryRow(ctx, `
		SELECT name, description, capabilities, allowed_create_statuses, allowed_transitions,
		       require_swarm_eligible, require_pr_for_review, max_ttl_seconds, ping_cooldown_seconds, special
		FROM virtual_roles WHERE name = $1
	`, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return model.VirtualRole{}, ErrNotFound
	}
	return r, err
}

// ListGlobalSpecialRoles returns the special roles bound globally to a
// principal. Their capabilities are additive: the web session unions them
// into the caller's primary role, and they are never assumed via STS.
func (s *Store) ListGlobalSpecialRoles(ctx context.Context, principalID string) ([]model.VirtualRole, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT vr.name, vr.description, vr.capabilities, vr.allowed_create_statuses, vr.allowed_transitions,
		       vr.require_swarm_eligible, vr.require_pr_for_review, vr.max_ttl_seconds, vr.ping_cooldown_seconds, vr.special
		FROM principal_role_bindings b
		JOIN virtual_roles vr ON vr.name = b.role_name
		WHERE b.principal_id = $1 AND b.project_id IS NULL AND vr.special
		ORDER BY vr.name
	`, principalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.VirtualRole{}
	for rows.Next() {
		r, err := scanVirtualRole(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ListVirtualRoles(ctx context.Context) ([]model.VirtualRole, error) {
	rows, err := s.pool.Query(ctx, `SELECT name FROM virtual_roles ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	var out []model.VirtualRole
	for _, n := range names {
		r, err := s.GetVirtualRole(ctx, n)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Store) CanAssumeRole(ctx context.Context, principalID, roleName string, projectSlugs []string) (bool, error) {
	var global bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM principal_role_bindings b
			JOIN virtual_roles vr ON vr.name = b.role_name
			WHERE b.principal_id = $1 AND b.role_name = $2 AND b.project_id IS NULL AND NOT vr.special
		)
	`, principalID, roleName).Scan(&global); err != nil {
		return false, err
	}
	if global {
		return true, nil
	}
	if len(projectSlugs) == 0 {
		return false, nil
	}
	var count int
	if err := s.pool.QueryRow(ctx, `
		SELECT count(DISTINCT p.slug)
		FROM principal_role_bindings b
		JOIN virtual_roles vr ON vr.name = b.role_name AND NOT vr.special
		JOIN projects p ON p.id = b.project_id
		WHERE b.principal_id = $1 AND b.role_name = $2 AND p.slug = ANY($3)
	`, principalID, roleName, projectSlugs).Scan(&count); err != nil {
		return false, err
	}
	return count == len(projectSlugs), nil
}

func (s *Store) HighestHumanRole(ctx context.Context, principalID string) (model.VirtualRole, error) {
	var roleName string
	err := s.pool.QueryRow(ctx, `
		SELECT b.role_name
		FROM principal_role_bindings b
		JOIN virtual_roles vr ON vr.name = b.role_name
		WHERE b.principal_id = $1 AND b.project_id IS NULL AND NOT vr.special
		ORDER BY CASE b.role_name
			WHEN 'operator' THEN 1
			WHEN 'orchestrator' THEN 2
			WHEN 'worker' THEN 3
			ELSE 10
		END
		LIMIT 1
	`, principalID).Scan(&roleName)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.VirtualRole{}, ErrNotFound
	}
	if err != nil {
		return model.VirtualRole{}, err
	}
	return s.GetVirtualRole(ctx, roleName)
}

func (s *Store) CreateSTSSession(ctx context.Context, sess model.STSSession) (model.STSSession, error) {
	scopeJSON, _ := json.Marshal(sess.ProjectScope)
	err := s.pool.QueryRow(ctx, `
		INSERT INTO sts_sessions (principal_id, assumed_role, project_scope, session_ref, expires_at)
		VALUES ($1, $2, $3::jsonb, $4, $5)
		RETURNING id, created_at
	`, sess.PrincipalID, sess.AssumedRole, string(scopeJSON), sess.SessionRef, sess.ExpiresAt).Scan(&sess.ID, &sess.CreatedAt)
	return sess, err
}

func (s *Store) GetActiveSTSSession(ctx context.Context, id string) (model.STSSession, error) {
	var sess model.STSSession
	var scope []byte
	err := s.pool.QueryRow(ctx, `
		SELECT id, principal_id, assumed_role, project_scope, session_ref, expires_at, revoked_at, created_at
		FROM sts_sessions
		WHERE id = $1 AND revoked_at IS NULL AND expires_at > now()
	`, id).Scan(&sess.ID, &sess.PrincipalID, &sess.AssumedRole, &scope, &sess.SessionRef, &sess.ExpiresAt, &sess.RevokedAt, &sess.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.STSSession{}, ErrNotFound
	}
	if err != nil {
		return model.STSSession{}, err
	}
	_ = json.Unmarshal(scope, &sess.ProjectScope)
	return sess, nil
}

func (s *Store) DeleteRoleBinding(ctx context.Context, id string) (model.PrincipalRoleBinding, error) {
	var b model.PrincipalRoleBinding
	err := s.pool.QueryRow(ctx, `
		DELETE FROM principal_role_bindings WHERE id = $1
		RETURNING id, principal_id, role_name, project_id, created_at
	`, id).Scan(&b.ID, &b.PrincipalID, &b.RoleName, &b.ProjectID, &b.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}
