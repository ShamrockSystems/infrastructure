package store

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound         = errors.New("not found")
	ErrConflict         = errors.New("conflict")
	ErrActivityTooLarge = errors.New("activity snapshot exceeds 32 KiB")
)

type Store struct {
	pool *pgxpool.Pool

	runsChangedMu sync.RWMutex
	runsChanged   func()

	ticketsChangedMu sync.RWMutex
	ticketsChanged   func(ticketID string)

	projectsChangedMu sync.RWMutex
	projectsChanged   func(projectID string)

	// CI-main ticket caps (INFRA-71-C); zero uses the defaults in
	// ci_tickets.go (3 per rolling 24h, 7-day wontfix coverage, 1 per
	// orchestrator pass).
	MaxCIMainPer24h       int
	CIMainWontfixCoverage time.Duration
	MaxCIPerPass          int
}

// querier is what the shared query helpers need from *pgxpool.Pool and pgx.Tx,
// so the same SQL runs inside or outside a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// SetRunsChangedHook installs a callback run after any run is created or
// changes status (the Discord bot uses it to refresh its presence from live
// state). It must return quickly: it is called on the database call path.
// Pass nil to clear it.
func (s *Store) SetRunsChangedHook(fn func()) {
	s.runsChangedMu.Lock()
	s.runsChanged = fn
	s.runsChangedMu.Unlock()
}

func (s *Store) notifyRunsChanged() {
	s.runsChangedMu.RLock()
	fn := s.runsChanged
	s.runsChangedMu.RUnlock()
	if fn != nil {
		fn()
	}
}

// SetTicketsChangedHook installs a callback run with the ticket's id after a
// ticket is created, transitioned or updated and the transaction committed
// (the Discord bot uses it to reconcile the ticket's thread). Like
// SetRunsChangedHook it must return quickly: it is called on the database
// call path. Pass nil to clear it.
func (s *Store) SetTicketsChangedHook(fn func(ticketID string)) {
	s.ticketsChangedMu.Lock()
	s.ticketsChanged = fn
	s.ticketsChangedMu.Unlock()
}

func (s *Store) notifyTicketsChanged(ticketID string) {
	s.ticketsChangedMu.RLock()
	fn := s.ticketsChanged
	s.ticketsChangedMu.RUnlock()
	if fn != nil {
		fn(ticketID)
	}
}

// SetProjectsChangedHook installs a callback run with the project's id after
// a project is created or archived (the Discord bot ensures its board
// channel, or makes an archived project's board read-only). It must return
// quickly. Pass nil to clear it.
func (s *Store) SetProjectsChangedHook(fn func(projectID string)) {
	s.projectsChangedMu.Lock()
	s.projectsChanged = fn
	s.projectsChangedMu.Unlock()
}

func (s *Store) notifyProjectsChanged(projectID string) {
	s.projectsChangedMu.RLock()
	fn := s.projectsChanged
	s.projectsChangedMu.RUnlock()
	if fn != nil {
		fn(projectID)
	}
}

type rowScanner interface {
	Scan(dest ...any) error
}
