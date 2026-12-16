package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"shamrock.systems/projects/internal/api"
	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/discord"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/runner"
	"shamrock.systems/projects/internal/scheduler"
	"shamrock.systems/projects/internal/store"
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
		cfg := config.LoadRunner()
		bridge := &mcp.StdioBridge{
			ProjectsAPIURL:    cfg.ProjectsAPIURL,
			KeycloakTokenURL:  cfg.KeycloakTokenURL,
			KeycloakTokenPath: cfg.KeycloakTokenPath,
			DefaultRole:       "worker",
			HTTPClient:        &http.Client{Timeout: 60 * time.Second},
		}
		if err := bridge.Run(ctx, os.Stdin, os.Stdout); err != nil {
			slog.Error("mcp-stdio failed", "err", err)
			os.Exit(1)
		}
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

	bot := discord.New(cfg, st)
	go bot.Start(ctx)

	sched := scheduler.New(st)
	go sched.Start(ctx)

	mcpSrv := mcp.NewServer(st, bot, cfg.PublicURL)
	internalSrv := api.NewInternalServer(st, workloadVerify, signer, mcpSrv)
	uiSrv := api.NewUIServer(st, oidcWeb, bot, sched, cfg.Issuer, cfg.PublicURL)

	errs := make(chan error, 2)
	uiHTTP := &http.Server{Addr: cfg.UIListen, Handler: uiSrv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	intHTTP := &http.Server{Addr: cfg.APIListen, Handler: internalSrv.Handler(), ReadHeaderTimeout: 10 * time.Second}

	go func() { errs <- uiHTTP.ListenAndServe() }()
	go func() { errs <- intHTTP.ListenAndServe() }()

	slog.Info("projects control plane listening", "ui", cfg.UIListen, "api", cfg.APIListen, "public", cfg.PublicURL)
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = uiHTTP.Shutdown(shutCtx)
		_ = intHTTP.Shutdown(shutCtx)
	case err := <-errs:
		slog.Error("http server exited", "err", err)
		os.Exit(1)
	}
}
