// Package metrics exposes Prometheus telemetry for the projects control plane
// on the cluster-internal API listener (never the public UI listener).
//
// Why a dedicated registry rather than prometheus.DefaultRegisterer: tests can
// construct isolated instances without colliding on global metric names, and
// the binary exports only the Go/process collectors plus the metrics below.
//
// Label cardinality rules:
//   - HTTP route labels come exclusively from http.ServeMux patterns
//     (never raw URL paths).
//   - GitHub webhook event labels are recorded only after signature
//     verification and normalization against the handled event set.
//   - Run/ticket/PR identifiers never appear as labels.
package metrics

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// ActiveRunStatuses lists every non-terminal agent_runs.status value. Emitting
// each status on every scrape keeps queue graphs continuous at zero.
var ActiveRunStatuses = []string{
	"queued",
	"booting",
	"working",
	"idle",
	"blocked",
	"waiting",
	"waking",
}

// SubscriberCounter is implemented by *events.Hub without importing it.
type SubscriberCounter interface {
	Subscribers() int
}

// Metrics holds all Prometheus collectors for a projects server instance.
type Metrics struct {
	reg *prometheus.Registry

	httpRequestsTotal   *prometheus.CounterVec
	httpRequestDuration *prometheus.HistogramVec
	runOutcomesTotal    *prometheus.CounterVec
	runsClaimedTotal    prometheus.Counter
	githubWebhooksTotal *prometheus.CounterVec
	schedulerTicksTotal *prometheus.CounterVec
	queueScrapeErrors   prometheus.Counter
}

// New builds an isolated registry with Go, process, DB pool, queue/wait,
// event-hub, HTTP, lifecycle, webhook, and scheduler metrics. pool and hub may
// be nil in tests.
func New(pool *pgxpool.Pool, hub SubscriberCounter) *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m := &Metrics{
		reg: reg,
		httpRequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "projects",
			Subsystem: "http",
			Name:      "requests_total",
			Help:      "Total HTTP requests handled by the projects server.",
		}, []string{"server", "method", "route", "status"}),
		httpRequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "projects",
			Subsystem: "http",
			Name:      "request_duration_seconds",
			Help:      "HTTP request latency in seconds, excluding long-lived SSE streams.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"server", "method", "route"}),
		runOutcomesTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "projects",
			Subsystem: "run",
			Name:      "outcomes_total",
			Help:      "Total agent runs closed by the lifecycle service.",
		}, []string{"outcome", "role", "status"}),
		runsClaimedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "projects",
			Subsystem: "runs",
			Name:      "claimed_total",
			Help:      "Total queued agent runs claimed by the runner.",
		}),
		githubWebhooksTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "projects",
			Subsystem: "github_webhooks",
			Name:      "total",
			Help:      "Total GitHub webhook deliveries received by outcome.",
		}, []string{"event", "result"}),
		schedulerTicksTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "projects",
			Subsystem: "scheduler",
			Name:      "ticks_total",
			Help:      "Total scheduler ticks by result (ok, skipped_locked, error).",
		}, []string{"result"}),
		queueScrapeErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "projects",
			Subsystem: "queue",
			Name:      "scrape_errors_total",
			Help:      "Total errors querying run/wait counts during /metrics scrapes.",
		}),
	}

	reg.MustRegister(
		m.httpRequestsTotal,
		m.httpRequestDuration,
		m.runOutcomesTotal,
		m.runsClaimedTotal,
		m.githubWebhooksTotal,
		m.schedulerTicksTotal,
		m.queueScrapeErrors,
	)

	if pool != nil {
		reg.MustRegister(newDBPoolCollector(pool))
		reg.MustRegister(newQueueCollector(pool, m.queueScrapeErrors))
	}

	if hub != nil {
		reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: "projects",
			Subsystem: "event_hub",
			Name:      "subscribers",
			Help:      "Current number of live SSE subscribers on the event hub.",
		}, func() float64 {
			return float64(hub.Subscribers())
		}))
	}

	return m
}

// Handler returns the Prometheus HTTP exposition handler.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

// RecordRunOutcome increments the run close outcome counter. Safe on nil.
func (m *Metrics) RecordRunOutcome(outcome, role, status string) {
	if m == nil {
		return
	}
	if role == "" {
		role = "unknown"
	}
	m.runOutcomesTotal.WithLabelValues(outcome, role, status).Inc()
}

// RecordRunClaimed increments the claimed runs counter. Safe on nil.
func (m *Metrics) RecordRunClaimed() {
	if m == nil {
		return
	}
	m.runsClaimedTotal.Inc()
}

// RecordGitHubWebhook increments the GitHub webhook counter. Safe on nil.
// Callers must pass only bounded, normalized event names (never raw headers).
func (m *Metrics) RecordGitHubWebhook(event, result string) {
	if m == nil {
		return
	}
	if event == "" {
		event = "unknown"
	}
	m.githubWebhooksTotal.WithLabelValues(event, result).Inc()
}

// RecordSchedulerTick increments the scheduler tick counter. Safe on nil.
func (m *Metrics) RecordSchedulerTick(result string) {
	if m == nil {
		return
	}
	m.schedulerTicksTotal.WithLabelValues(result).Inc()
}

// InstrumentMux wraps mux to record request counts and latency using the
// matched ServeMux pattern (never the raw request path). Requests matching
// skipRoutes are served unmeasured (e.g. GET /metrics); requests matching
// skipDurationRoutes count requests without polluting latency histograms
// (e.g. long-lived SSE streams). Safe on nil (returns mux unchanged).
func (m *Metrics) InstrumentMux(server string, mux *http.ServeMux, skipRoutes, skipDurationRoutes []string) http.Handler {
	if m == nil {
		return mux
	}
	skip := make(map[string]struct{}, len(skipRoutes))
	for _, p := range skipRoutes {
		skip[p] = struct{}{}
	}
	skipDur := make(map[string]struct{}, len(skipDurationRoutes))
	for _, p := range skipDurationRoutes {
		skipDur[p] = struct{}{}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		if pattern == "" {
			pattern = "unmatched"
		}
		if _, ok := skip[pattern]; ok {
			mux.ServeHTTP(w, r)
			return
		}
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		mux.ServeHTTP(sw, r)
		m.httpRequestsTotal.WithLabelValues(server, r.Method, pattern, strconv.Itoa(sw.status)).Inc()
		if _, ok := skipDur[pattern]; !ok {
			m.httpRequestDuration.WithLabelValues(server, r.Method, pattern).Observe(time.Since(start).Seconds())
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(b)
}

// Flush preserves http.Flusher for SSE streaming endpoints.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying ResponseWriter.
func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type dbPoolCollector struct {
	pool *pgxpool.Pool

	acquired     *prometheus.Desc
	idle         *prometheus.Desc
	total        *prometheus.Desc
	maxConns     *prometheus.Desc
	constructing *prometheus.Desc
	acquireCount *prometheus.Desc
	acquireDur   *prometheus.Desc
	emptyAcquire *prometheus.Desc
}

func newDBPoolCollector(pool *pgxpool.Pool) *dbPoolCollector {
	return &dbPoolCollector{
		pool: pool,
		acquired: prometheus.NewDesc(
			"projects_db_pool_acquired_conns",
			"Number of currently acquired connections in the pgx pool.",
			nil, nil,
		),
		idle: prometheus.NewDesc(
			"projects_db_pool_idle_conns",
			"Number of currently idle connections in the pgx pool.",
			nil, nil,
		),
		total: prometheus.NewDesc(
			"projects_db_pool_total_conns",
			"Total number of connections in the pgx pool.",
			nil, nil,
		),
		maxConns: prometheus.NewDesc(
			"projects_db_pool_max_conns",
			"Maximum size of the pgx pool.",
			nil, nil,
		),
		constructing: prometheus.NewDesc(
			"projects_db_pool_constructing_conns",
			"Number of connections currently being constructed in the pgx pool.",
			nil, nil,
		),
		acquireCount: prometheus.NewDesc(
			"projects_db_pool_acquire_count_total",
			"Cumulative count of successful connection acquires from the pgx pool.",
			nil, nil,
		),
		acquireDur: prometheus.NewDesc(
			"projects_db_pool_acquire_duration_seconds_total",
			"Total duration in seconds of all connection acquires from the pgx pool.",
			nil, nil,
		),
		emptyAcquire: prometheus.NewDesc(
			"projects_db_pool_empty_acquire_count_total",
			"Cumulative count of connection acquires that waited because the pool was empty.",
			nil, nil,
		),
	}
}

func (c *dbPoolCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.acquired
	ch <- c.idle
	ch <- c.total
	ch <- c.maxConns
	ch <- c.constructing
	ch <- c.acquireCount
	ch <- c.acquireDur
	ch <- c.emptyAcquire
}

func (c *dbPoolCollector) Collect(ch chan<- prometheus.Metric) {
	st := c.pool.Stat()
	ch <- prometheus.MustNewConstMetric(c.acquired, prometheus.GaugeValue, float64(st.AcquiredConns()))
	ch <- prometheus.MustNewConstMetric(c.idle, prometheus.GaugeValue, float64(st.IdleConns()))
	ch <- prometheus.MustNewConstMetric(c.total, prometheus.GaugeValue, float64(st.TotalConns()))
	ch <- prometheus.MustNewConstMetric(c.maxConns, prometheus.GaugeValue, float64(st.MaxConns()))
	ch <- prometheus.MustNewConstMetric(c.constructing, prometheus.GaugeValue, float64(st.ConstructingConns()))
	ch <- prometheus.MustNewConstMetric(c.acquireCount, prometheus.CounterValue, float64(st.AcquireCount()))
	ch <- prometheus.MustNewConstMetric(c.acquireDur, prometheus.CounterValue, st.AcquireDuration().Seconds())
	ch <- prometheus.MustNewConstMetric(c.emptyAcquire, prometheus.CounterValue, float64(st.EmptyAcquireCount()))
}

const queueScrapeTimeout = 3 * time.Second

type queueCollector struct {
	pool   *pgxpool.Pool
	errors prometheus.Counter

	runs       *prometheus.Desc
	openWaits  *prometheus.Desc
	matcherLag *prometheus.Desc
}

func newQueueCollector(pool *pgxpool.Pool, errs prometheus.Counter) *queueCollector {
	return &queueCollector{
		pool:   pool,
		errors: errs,
		runs: prometheus.NewDesc(
			"projects_runs",
			"Current number of active agent runs by status.",
			[]string{"status"}, nil,
		),
		openWaits: prometheus.NewDesc(
			"projects_open_waits",
			"Current number of open run event subscriptions (wait_for_event).",
			nil, nil,
		),
		matcherLag: prometheus.NewDesc(
			"projects_matcher_lag_events",
			"Events logged that the subscription matcher has not processed yet.",
			nil, nil,
		),
	}
}

func (c *queueCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.runs
	ch <- c.openWaits
	ch <- c.matcherLag
}

func (c *queueCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), queueScrapeTimeout)
	defer cancel()

	counts := make(map[string]int, len(ActiveRunStatuses))
	for _, st := range ActiveRunStatuses {
		counts[st] = 0
	}

	rows, err := c.pool.Query(ctx, `
		SELECT status, count(*)
		FROM agent_runs
		WHERE status = ANY($1)
		GROUP BY status
	`, ActiveRunStatuses)
	if err != nil {
		c.errors.Inc()
		return
	}
	for rows.Next() {
		var status string
		var n int
		if scanErr := rows.Scan(&status, &n); scanErr != nil {
			rows.Close()
			c.errors.Inc()
			return
		}
		counts[status] = n
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		rows.Close()
		c.errors.Inc()
		return
	}
	rows.Close()

	var openWaits int
	if err := c.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM event_subscriptions
		WHERE owner_kind = 'run' AND status = 'open'
	`).Scan(&openWaits); err != nil {
		c.errors.Inc()
		return
	}

	for _, st := range ActiveRunStatuses {
		ch <- prometheus.MustNewConstMetric(c.runs, prometheus.GaugeValue, float64(counts[st]), st)
	}
	ch <- prometheus.MustNewConstMetric(c.openWaits, prometheus.GaugeValue, float64(openWaits))

	// The matcher's cursor (consumer "subscriptions") behind the log's head.
	var lag int64
	if err := c.pool.QueryRow(ctx, `
		SELECT GREATEST((SELECT COALESCE(max(seq), 0) FROM events) - COALESCE(
		         (SELECT last_seq FROM event_cursors WHERE consumer = 'subscriptions'), 0), 0)
	`).Scan(&lag); err != nil {
		c.errors.Inc()
		return
	}
	ch <- prometheus.MustNewConstMetric(c.matcherLag, prometheus.GaugeValue, float64(lag))
}

// RegisterMatcherDeadLetters exports the matcher's dead-letter count.
func (m *Metrics) RegisterMatcherDeadLetters(fn func() int64) {
	if m == nil {
		return
	}
	m.reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
		Namespace: "projects",
		Subsystem: "matcher",
		Name:      "dead_letters_total",
		Help:      "Deliveries the subscription matcher skipped after repeated failures.",
	}, func() float64 { return float64(fn()) }))
}
