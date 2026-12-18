package events

// Hub is the in-process pub/sub that feeds the web UI's live tail
// (INFRA-37-I). It is deliberately not durable: subscribers are SSE streams
// that remember their own cursor (seq) and re-read the log with ListEvents
// whenever the hub says something new committed, so a dropped signal costs
// at most one poll interval, never an event.
//
// Why its own LISTEN connection rather than sharing the subscriptions
// matcher's: the matcher is the durable consumer and must not be slowed or
// coupled to browser tabs; one extra Postgres connection is cheap at one
// replica. Why signals and not the events themselves: each stream has its
// own filter and RBAC scope, and the store's ListEvents already applies both,
// so the hub only says "look again".

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Hub fans NOTIFY events out to live subscribers. The zero value is not
// usable; call NewHub.
type Hub struct {
	pool *pgxpool.Pool

	mu   sync.Mutex
	subs map[chan struct{}]struct{}
	done chan struct{}
	once sync.Once
}

// NewHub returns a hub that LISTENs through pool's connection config once Run
// starts. pool may be nil in tests; Broadcast still works.
func NewHub(pool *pgxpool.Pool) *Hub {
	return &Hub{pool: pool, subs: map[chan struct{}]struct{}{}, done: make(chan struct{})}
}

// Subscribe registers a subscriber. The channel has a buffer of one and
// receives a signal after each committed event (signals coalesce); call the
// returned func to unsubscribe.
func (h *Hub) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

// Subscribers is the number of live subscribers.
func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Broadcast signals every subscriber without blocking.
func (h *Hub) Broadcast() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Done is closed when Run returns (the service is shutting down), so
// long-lived streams end and http.Server.Shutdown does not wait on them.
func (h *Hub) Done() <-chan struct{} { return h.done }

// Close marks the hub done. Run calls it on return; tests may call it.
func (h *Hub) Close() { h.once.Do(func() { close(h.done) }) }

// Run LISTENs on NotifyChannel and broadcasts each notification until ctx is
// cancelled, reconnecting after errors (subscribers poll in the gap).
func (h *Hub) Run(ctx context.Context) {
	defer h.Close()
	if h.pool == nil {
		<-ctx.Done()
		return
	}
	for ctx.Err() == nil {
		conn, err := pgx.ConnectConfig(ctx, h.pool.Config().ConnConfig.Copy())
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("events: hub listen connect failed", "err", err)
			}
			if !sleep(ctx, 2*time.Second) {
				return
			}
			continue
		}
		if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{NotifyChannel}.Sanitize()); err != nil {
			closeQuietly(conn)
			if ctx.Err() == nil {
				slog.Warn("events: hub listen failed", "err", err)
			}
			if !sleep(ctx, 2*time.Second) {
				return
			}
			continue
		}
		// Anything committed while disconnected: let streams re-read.
		h.Broadcast()
		for ctx.Err() == nil {
			if _, err := conn.WaitForNotification(ctx); err != nil {
				if ctx.Err() == nil {
					slog.Warn("events: hub listen connection lost", "err", err)
				}
				break
			}
			h.Broadcast()
		}
		closeQuietly(conn)
		if !sleep(ctx, time.Second) {
			return
		}
	}
}

func closeQuietly(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = conn.Close(ctx)
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
