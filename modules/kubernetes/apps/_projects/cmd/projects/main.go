package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"shamrock.systems/projects/internal/api"
	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/ci"
	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/discord"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/metrics"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/runner"
	"shamrock.systems/projects/internal/runner/observe"
	"shamrock.systems/projects/internal/scheduler"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

func lastSegment(u string) string {
	i := strings.LastIndex(u, "/")
	if i < 0 {
		return u
	}
	return u[i+1:]
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	subcmd := "serve"
	if len(os.Args) > 1 {
		subcmd = os.Args[1]
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch subcmd {
	case "serve":
		runServe(ctx)
	case "runner":
		cfg := config.LoadRunner()
		r := runner.New(cfg)
		if err := r.Run(ctx); err != nil {
			slog.Error("runner failed", "err", err)
			os.Exit(1)
		}
	case "mcp-stdio":
		if err := newBridge().Run(ctx, os.Stdin, os.Stdout); err != nil {
			slog.Error("mcp-stdio failed", "err", err)
			os.Exit(1)
		}
	case "mcp-call":
		os.Exit(mcpCall(ctx, os.Args[2:]))
	case "finish-run":
		os.Exit(finishRun(ctx, os.Args[2:]))
	case "agy-statusline":
		os.Exit(agyStatusline(os.Args[2:]))
	default:
		slog.Error("unknown subcommand", "cmd", subcmd)
		os.Exit(2)
	}
}

func runServe(ctx context.Context) {
	cfg := config.LoadServer()
	if cfg.DatabaseURL == "" {
		slog.Error("DATABASE_URL is required")
		os.Exit(1)
	}

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("database connection failed", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		slog.Error("database migration failed", "err", err)
		os.Exit(1)
	}

	var opDiscord string
	if len(cfg.DiscordOperatorIDs) > 0 {
		opDiscord = cfg.DiscordOperatorIDs[0]
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{
		Issuer:          cfg.Issuer,
		OperatorSub:     cfg.OperatorSub,
		OperatorDiscord: opDiscord,
	}); err != nil {
		slog.Error("seed defaults failed", "err", err)
		os.Exit(1)
	}

	hmacKey, err := db.EnsureAppSecret(ctx, pool, "sts_hmac_key")
	if err != nil {
		slog.Error("ensure hmac secret failed", "err", err)
		os.Exit(1)
	}
	signer := auth.NewTokenSigner(hmacKey)
	st := store.New(pool)

	httpClient := &http.Client{Timeout: 30 * time.Second}
	oidcCtx := oidc.ClientContext(ctx, httpClient)
	realmURL := cfg.KeycloakInternal + "/realms/" + lastSegment(cfg.Issuer)
	kcProvider := (&oidc.ProviderConfig{
		IssuerURL:  cfg.Issuer,
		AuthURL:    cfg.Issuer + "/protocol/openid-connect/auth",
		TokenURL:   realmURL + "/protocol/openid-connect/token",
		JWKSURL:    realmURL + "/protocol/openid-connect/certs",
		Algorithms: []string{oidc.RS256},
	}).NewProvider(oidcCtx)

	idVerify := kcProvider.Verifier(&oidc.Config{ClientID: cfg.ClientID})
	workloadVerify := auth.NewMultiOIDCVerifier(map[string]*oidc.IDTokenVerifier{
		cfg.Issuer: kcProvider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
	})

	oidcWeb := auth.NewOIDCWeb(
		cfg.PublicURL,
		cfg.ClientID,
		cfg.ClientSecretFile,
		kcProvider.Endpoint().AuthURL,
		kcProvider.Endpoint().TokenURL,
		idVerify,
		signer,
	)

	var cat *catalog.Catalog
	if cfg.ModelCatalog != "" {
		if cat, err = catalog.Parse([]byte(cfg.ModelCatalog)); err != nil {
			slog.Error("model catalog", "err", err)
			os.Exit(1)
		}
	} else {
		slog.Warn("no model catalog (PROJECTS_MODEL_CATALOG): runs need explicit backend specs")
	}
	dp := dispatch.New(st, cat)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	bot := discord.New(cfg, st)
	bot.Dispatch = dp

	sched := scheduler.New(st, dp)
	sched.MaxDispatchesPerPass = cfg.OrchestratorMaxDispatches
	sched.MaxConflictFixesPerPass = cfg.OrchestratorMaxConflictFixes

	lc := lifecycle.New(st, bot)
	st.StackedDispatch = cfg.StackedDispatch
	st.SetTicketNoteHook(func(ctx context.Context, ticketID, ticketKey, content string) {
		lc.Note(ctx, model.Ticket{ID: ticketID, Key: ticketKey}, content)
	})

	reactor := orchestration.NewReactor(st, dp)
	reactor.MaxDispatchesPerPass = cfg.OrchestratorMaxDispatches
	reactor.MaxConflictFixesPerPass = cfg.OrchestratorMaxConflictFixes
	matcherAction := orchestration.NewTriggerAction(st, subscriptions.WakeAction{}, time.Now)
	matcherAction.Rules = orchestration.NewRuleAction(st, dp)
	matcherAction.MaxDispatchesPerPass = cfg.OrchestratorMaxDispatches
	matcherAction.MaxConflictFixesPerPass = cfg.OrchestratorMaxConflictFixes

	var workers sync.WaitGroup
	startWorker := func(fn func(context.Context)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			fn(runCtx)
		}()
	}
	startWorker(bot.Start)
	startWorker(sched.Start)
	startWorker(lc.Sweep)
	startWorker(reactor.Run)
	startWorker(subscriptions.NewMatcher(pool, matcherAction).Run)
	// The web UI's live event tail (INFRA-37-I); not durable, see events.Hub.
	eventHub := events.NewHub(pool)
	startWorker(eventHub.Run)

	m := metrics.New(pool, eventHub)
	sched.SetMetrics(m)
	lc.SetMetrics(m)

	mcpSrv := mcp.NewServer(st, bot, lc, dp, cfg.PublicURL)
	mcpSrv.ReviewStaleAfter = cfg.ReviewStaleAfter
	mcpSrv.ConflictSettleAfter = cfg.ConflictSettleAfter
	mcpSrv.MaxDispatchesPerPass = cfg.OrchestratorMaxDispatches
	mcpSrv.MaxConflictFixesPerPass = cfg.OrchestratorMaxConflictFixes
	mcpSrv.CIEventStaleAfter = cfg.CIEventStaleAfter
	internalSrv := api.NewInternalServer(st, workloadVerify, signer, mcpSrv, lc, dp, bot)
	internalSrv.SetMetrics(m)
	uiSrv := api.NewUIServer(st, oidcWeb, bot, sched, dp, cfg.Issuer, cfg.PublicURL)
	uiSrv.SetMetrics(m)
	uiSrv.MaxDispatchesPerPass = cfg.OrchestratorMaxDispatches
	uiSrv.SetEventHub(eventHub)
	uiSrv.ConfigureCINotes(lc)
	uiSrv.MaxConflictFixesPerPass = cfg.OrchestratorMaxConflictFixes
	// The GitHub webhook secret is read from its mounted file; nothing about
	// it (only the path on error) is logged, and an absent/empty file leaves
	// POST /webhooks/github answering 404. The runner recovery targets use
	// the same configured flag so they return no targets while the webhook
	// is unconfigured.
	webhookConfigured := false
	if secret, err := api.LoadWebhookSecret(cfg.GitHubWebhookSecretFile); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("github webhook disabled: secret file unreadable", "path", cfg.GitHubWebhookSecretFile, "err", err)
		}
	} else if len(secret) > 0 {
		uiSrv.ConfigureGitHubWebhook(secret, cfg.GitHubOperatorLogin)
		webhookConfigured = true
		slog.Info("github webhook enabled")
	}
	// Main-branch CI state from push/check webhooks (INFRA-134). The
	// reducer runs in the webhook's event transaction; the reconciler
	// confirms failures and applies the stuck rules every interval. With
	// no PROJECTS_CI_APP_ID both stay off.
	ciReducer := ci.New(ci.Config{
		AppID:             cfg.CIAppID,
		FailureConfirm:    cfg.CIFailureConfirm,
		NoChecksAfter:     cfg.CINoChecksAfter,
		BuildStuckAfter:   cfg.CIBuildStuckAfter,
		EffectsStuckAfter: cfg.CIEffectsStuckAfter,
		ReconcileInterval: cfg.CIReconcileInterval,
		HistoryRetention:  cfg.CIHistoryRetention,
		MaxRunsPerHead:    cfg.CIMaxRunsPerHead,
	})
	if ciReducer.Enabled() {
		uiSrv.ConfigureCI(ciReducer)
		startWorker((&ci.Reconciler{Pool: pool, Reducer: ciReducer, Notifier: lc}).Run)
		slog.Info("main CI state enabled", "app_id", cfg.CIAppID)
	} else {
		slog.Warn("main CI state disabled: PROJECTS_CI_APP_ID not set")
	}
	internalSrv.ConfigureWebhookRecovery(webhookConfigured, cfg.PublicURL, cfg.WebhookRecoveryMaxAttempts)
	internalSrv.ConfigureAutoMergeArming(cfg.ArmAutoMerge)
	if cfg.ArmAutoMerge {
		slog.Info("merge-queue auto-merge arming enabled")
	}

	errs := make(chan error, 2)
	uiHTTP := &http.Server{Addr: cfg.UIListen, Handler: uiSrv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	intHTTP := &http.Server{Addr: cfg.APIListen, Handler: internalSrv.Handler(), ReadHeaderTimeout: 10 * time.Second}

	serve := func(name string, srv *http.Server) {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("%s server: %w", name, err)
			return
		}
		errs <- nil
	}
	go serve("ui", uiHTTP)
	go serve("api", intHTTP)

	slog.Info("projects control plane listening", "ui", cfg.UIListen, "api", cfg.APIListen, "public", cfg.PublicURL)
	var serveErr error
	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case serveErr = <-errs:
		if serveErr != nil {
			slog.Error("http server exited", "err", serveErr)
		}
	}
	cancelRun()

	// The pod's termination grace is 30s; stop taking requests, let in-flight
	// handlers finish, and drain the background loops within 20s so the
	// process still exits cleanly before kubelet sends SIGKILL.
	const shutdownGrace = 20 * time.Second
	shutCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancelShutdown()

	workersDone := make(chan struct{})
	go func() {
		workers.Wait()
		close(workersDone)
	}()

	var shutWG sync.WaitGroup
	shutErrs := make(chan error, 2)
	for _, srv := range []*http.Server{uiHTTP, intHTTP} {
		shutWG.Add(1)
		go func(srv *http.Server) {
			defer shutWG.Done()
			if err := srv.Shutdown(shutCtx); err != nil {
				shutErrs <- fmt.Errorf("%s shutdown: %w", srv.Addr, err)
			}
		}(srv)
	}
	shutWG.Wait()
	close(shutErrs)
	failed := serveErr != nil
	for err := range shutErrs {
		slog.Error("http server shutdown failed", "err", err)
		failed = true
	}

	select {
	case <-workersDone:
	case <-shutCtx.Done():
		select {
		case <-workersDone:
		default:
			slog.Error("background workers did not stop before shutdown grace", "grace", shutdownGrace)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}

func newBridge() *mcp.StdioBridge {
	cfg := config.LoadRunner()
	// mcp-call and finish-run both go through CallTool, which retries
	// transient failures within RetryBudget and caps each attempt at
	// AttemptTimeout; finish_run still arrives across a brief Projects API
	// restart, and past the budget the runner watchdog closes the run.
	return &mcp.StdioBridge{
		ProjectsAPIURL:    cfg.ProjectsAPIURL,
		KeycloakTokenURL:  cfg.KeycloakTokenURL,
		KeycloakTokenPath: cfg.KeycloakTokenPath,
		DefaultRole:       "worker",
		HTTPClient:        &http.Client{Timeout: mcp.DefaultAttemptTimeout},
		RetryBudget:       mcp.DefaultRetryBudget,
		AttemptTimeout:    mcp.DefaultAttemptTimeout,
	}
}

// mcpCall: `projects mcp-call <tool> [json-args | -]`, one tool call from a
// shell, for agents whose harness can't reach the MCP tools.
func mcpCall(ctx context.Context, args []string) int {
	if len(args) < 1 || len(args) > 2 {
		fmt.Fprintln(os.Stderr, "usage: mcp-call <tool> [json-arguments | - (read stdin)]")
		return 2
	}
	var raw []byte
	if len(args) == 2 {
		if args[1] == "-" {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			raw = b
		} else {
			raw = []byte(args[1])
		}
	}
	if err := newBridge().CallTool(ctx, args[0], raw, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}

// agyStatusline: `projects agy-statusline <run-id>`, the per-session agy
// statusLine command. It writes the JSON payload from stdin to
// $XDG_RUNTIME_DIR/projects-runner/<run>.agy.json (throttled, 0600) and
// prints nothing, so with stack_with_default the default status line stays.
// It always exits 0 on a runtime error so agy doesn't disable the status line
// (and never fails a run).
func agyStatusline(args []string) int {
	if len(args) != 1 || args[0] == "" {
		fmt.Fprintln(os.Stderr, "usage: agy-statusline <run-id>")
		return 2
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, observe.AgyStatusLineMaxBytes+1))
	if err != nil || len(raw) > observe.AgyStatusLineMaxBytes {
		return 0
	}
	_, _ = observe.WriteAgyStatusLine(args[0], raw, time.Now())
	return 0
}

// finishRun: `projects finish-run --outcome X [--pr-url U] [--summary S]`,
// the summary read from stdin when --summary is absent. The shell fallback
// for the finish_run tool, easier to quote than its JSON.
func finishRun(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("finish-run", flag.ContinueOnError)
	outcome := fs.String("outcome", "", "pr_opened | done | no_change | needs_info | blocked | failed")
	prURL := fs.String("pr-url", "", "pull request URL (required for pr_opened)")
	summary := fs.String("summary", "", "summary (default: read stdin)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *outcome == "" {
		fmt.Fprintln(os.Stderr, "usage: finish-run --outcome <outcome> [--pr-url URL] [--summary TEXT | < summary.md]")
		return 2
	}
	text := *summary
	if text == "" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		text = string(b)
	}
	raw, _ := json.Marshal(map[string]string{"outcome": *outcome, "summary": text, "pr_url": *prURL})
	if err := newBridge().CallTool(ctx, "finish_run", raw, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}
