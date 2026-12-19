package store

// Provider usage reports, persisted so capacity survives a restart.

import (
	"context"
	"encoding/json"

	"shamrock.systems/projects/internal/catalog"
)

// SaveUsage stores the runner's quota probes.
func (s *Store) SaveUsage(ctx context.Context, reports []catalog.ProviderUsage) error {
	for _, u := range reports {
		if u.Provider == "" {
			continue
		}
		raw, _ := json.Marshal(u)
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO provider_usage (provider, report, fetched_at) VALUES ($1, $2::jsonb, $3)
			ON CONFLICT (provider) DO UPDATE SET report = EXCLUDED.report, fetched_at = EXCLUDED.fetched_at
		`, u.Provider, string(raw), u.FetchedAt); err != nil {
			return err
		}
	}
	return nil
}

// LoadUsage returns the latest probe per provider.
func (s *Store) LoadUsage(ctx context.Context) (map[string]*catalog.ProviderUsage, error) {
	rows, err := s.pool.Query(ctx, `SELECT report FROM provider_usage`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*catalog.ProviderUsage{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var u catalog.ProviderUsage
		if json.Unmarshal(raw, &u) == nil && u.Provider != "" {
			out[u.Provider] = &u
		}
	}
	return out, rows.Err()
}
