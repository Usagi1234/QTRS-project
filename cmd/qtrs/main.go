package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/config"
	"qtrs/internal/delivery"
	"qtrs/internal/httpserver"
	"qtrs/internal/intel"
	"qtrs/internal/logging"
	"qtrs/internal/notification"
	qschedule "qtrs/internal/schedule"
	"qtrs/internal/scheduler"
	"qtrs/internal/storage"
	"qtrs/internal/testdb"
)

// Test seams only: production has no CLI/environment override for lifecycle or time authority.
var lifecycleProbeFactory = func() delivery.LifecycleProbe { return &delivery.OSLifecycleProbe{} }
var sessionStoreFactory = func(dir string) *delivery.SessionStore { return &delivery.SessionStore{Dir: dir} }

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	args := os.Args[2:]
	if envFile, rest, err := extractEnvFile(args); err != nil {
		fatal(err)
	} else if envFile != "" {
		if err := loadEnvFile(envFile); err != nil {
			fatal(err)
		}
		args = rest
	}

	switch os.Args[1] {
	case "version":
		fmt.Println("qtrs phase3")
	case "migrate":
		if err := runMigrate(args); err != nil {
			fatal(err)
		}
	case "worker":
		if err := runWorker(args); err != nil {
			fatal(err)
		}
	case "serve":
		if err := runServe(); err != nil {
			fatal(err)
		}
	case "deliver":
		if err := runDeliver(args); err != nil {
			fatal(err)
		}
	case "event-id":
		if err := runEventID(args); err != nil {
			fatal(err)
		}
	case "slot":
		if err := runSlot(args); err != nil {
			fatal(err)
		}
	case "session":
		if err := runSession(args); err != nil {
			fatal(err)
		}
	case "schedule":
		if err := runSchedule(args); err != nil {
			fatal(err)
		}
	case "review-revision":
		if err := runReviewRevision(args); err != nil {
			fatal(err)
		}
	case "notify-dispatch":
		if err := runNotifyDispatch(args); err != nil {
			fatal(err)
		}
	case "notify-acceptance-send":
		if err := runNotifyAcceptanceSend(args); err != nil {
			fatal(err)
		}
	case "doctor":
		code, err := runDoctor()
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
		}
		os.Exit(code)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `qtrs — Quantitative Trading Research System

Usage:
  qtrs version
  qtrs doctor
  qtrs migrate [--test-db]
  qtrs serve
  qtrs worker --mode research|notify
  qtrs deliver --upstream <file> --report-id <id> [--spool-dir DIR] [--base-url URL] [--dry-stage] [--expect-sha256 HEX] [--verdict PATH --verdict-sha256 HEX]
  qtrs deliver --replay --report-id <id> [--spool-dir DIR] [--base-url URL] [--verdict PATH --verdict-sha256 HEX]
  qtrs event-id --upstream <file> [--out <file>]
      (offline DATA_CONTRACT §7.4 derivation: event_id is computed, never producer-authored.
       Without --out it only reports and exits non-zero on any mismatch; --out refuses to overwrite.)
  qtrs slot claim|show|mark-collecting|mark-staged|begin-drain|mark-done|mark-gap|mark-failed [flags]
      (--owner auto|unique-id; --at/--boundary-utc; optional --occurrence-utc for SlotKeyV2+armed session)
      (mark-collecting: single-use consume of a pre-claimed handoff; --owner --fence required)
  qtrs session arm|disarm|show [flags]
      (arm: --anchor-at RFC3339 --interval DUR [--lateness DUR] [--max-items N])
  qtrs schedule --workflow-id ID --asset SYM --interval DUR --secret-file PATH --route-url-file PATH
      --producer-env-file PATH
      [--anchor-at RFC3339] [--lateness DUR] [--max-attempts N] [--consumer-single-use] [--run-id ID]
      (--producer-env-file is required: a signing secret aliasing the producer env file is refused)
      (Owner-started foreground deterministic timer; never a daemon, never auto-started)
  qtrs review-revision --event-id <v1:sha256:...> --status <status> [flags]
  qtrs notify-dispatch [--once]
  qtrs notify-acceptance-send --event-key <canonical> [--insert-fixed]

Common:
  --env-file <path>   load KEY=VALUE (mode 0600, owner=uid, whitelist; no source/eval). --token is rejected.

Environment:
  QTRS_CONFIG, QTRS_ASSETS_CONFIG, DATABASE_URL, TEST_DATABASE_URL, LIVE_TRADING_ENABLED, LOG_LEVEL
  HTTP_ADDR, HTTP_READ_TIMEOUT, HTTP_WRITE_TIMEOUT, HTTP_IDLE_TIMEOUT, HTTP_SHUTDOWN_TIMEOUT
  HTTP_MAX_BODY_BYTES, READY_CHECK_TIMEOUT, QTRS_MIGRATIONS_DIR
  QTRS_AUTH_CREDENTIALS (agent_id:role:token;... — required for serve intel routes)
  QTRS_NOTIFICATION_OUTBOX_ENABLED, QTRS_NOTIFICATION_DISPATCH_ENABLED, DISCORD_WEBHOOK_URL
  QTRS_NOTIFICATION_DISPATCH_ALLOW_EVENT_KEY, QTRS_DISCORD_EXPECTED_CHANNEL_ID
  QTRS_DELIVERY_BASE_URL, QTRS_DELIVERY_TOKEN, QTRS_SPOOL_DIR, QTRS_SLOT_LEDGER_DIR
  QTRS_REVIEWER_BASE_URL, QTRS_REVIEWER_TOKEN

Dispatch defaults OFF. Acceptance send is one-attempt (canonical budget key) and separate from news dispatch.
`)
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	os.Exit(1)
}

func loadConfig() (*config.Config, error) {
	return config.Load(os.Getenv("QTRS_CONFIG"))
}

func migrationsDir() (string, error) {
	if v := os.Getenv("QTRS_MIGRATIONS_DIR"); v != "" {
		return v, nil
	}
	candidates := []string{
		"migrations/sql",
		filepath.Join("..", "..", "migrations", "sql"),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && st.IsDir() {
			abs, err := filepath.Abs(c)
			if err != nil {
				return "", err
			}
			return abs, nil
		}
	}
	return "", fmt.Errorf("migrations directory not found")
}

func runDoctor() (int, error) {
	logger := logging.New(envOr("LOG_LEVEL", "info"))
	failures := 0

	reportTool := func(name string, ok bool, detail string) {
		status := "ok"
		if !ok {
			status = "fail"
			failures++
		}
		logger.Info("doctor check", "check", name, "status", status, "detail", detail)
	}

	if _, err := exec.LookPath("go"); err != nil {
		reportTool("go_cli", false, "go not found on PATH")
	} else if out, err := exec.Command("go", "version").CombinedOutput(); err != nil {
		reportTool("go_cli", false, "go version failed")
	} else {
		reportTool("go_cli", true, sanitizeOutput(string(out)))
	}

	if _, err := exec.LookPath("docker"); err != nil {
		reportTool("docker_cli", false, "docker not found on PATH")
	} else if out, err := exec.Command("docker", "version", "--format", "{{.Client.Version}}").CombinedOutput(); err != nil {
		reportTool("docker_cli", false, "docker version failed")
	} else {
		reportTool("docker_cli", true, sanitizeOutput(string(out)))
	}

	if out, err := exec.Command("docker", "compose", "version").CombinedOutput(); err != nil {
		reportTool("compose_cli", false, "docker compose unavailable")
	} else {
		reportTool("compose_cli", true, sanitizeOutput(string(out)))
	}

	if err := exec.Command("docker", "info").Run(); err != nil {
		reportTool("docker_daemon", false, "docker daemon not reachable")
	} else {
		reportTool("docker_daemon", true, "reachable")
	}

	cfg, err := loadConfig()
	if err != nil {
		reportTool("config", false, "invalid or incomplete configuration")
		return 1, err
	}
	reportTool("config", true, fmt.Sprintf("version=%s path=%s live_trading=%v", cfg.ConfigVersion, cfg.ConfigPath, cfg.LiveTrading.Enabled))
	reportTool("http_config", true, fmt.Sprintf("addr=%s shutdown=%s", cfg.HTTPAddr, cfg.HTTPShutdownTimeout))
	reportTool("database_url_set", cfg.DatabaseURL != "", boolDetail(cfg.DatabaseURL != ""))
	reportTool("test_database_url_set", cfg.TestDatabaseURL != "", boolDetail(cfg.TestDatabaseURL != ""))

	if cfg.DatabaseURL == "" {
		reportTool("database_connectivity", false, "DATABASE_URL not set")
		reportTool("utc_session", false, "skipped")
		reportTool("migrations_current", false, "skipped")
		if failures > 0 {
			return 1, fmt.Errorf("doctor found %d failing checks", failures)
		}
		return 0, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := storage.OpenPool(ctx, cfg.DatabaseURL)
	if err != nil {
		reportTool("database_connectivity", false, "unavailable")
		reportTool("utc_session", false, "skipped")
		reportTool("migrations_current", false, "skipped")
		return 1, err
	}
	defer pool.Close()
	reportTool("database_connectivity", true, "reachable")

	if err := storage.CheckUTCSession(ctx, pool); err != nil {
		reportTool("utc_session", false, "not UTC")
	} else {
		reportTool("utc_session", true, "UTC")
	}

	dir, err := migrationsDir()
	if err != nil {
		reportTool("migrations_current", false, "migrations directory missing")
	} else {
		migrator := &storage.Migrator{Pool: pool, Dir: dir}
		current, err := migrator.IsCurrent(ctx)
		if err != nil {
			reportTool("migrations_current", false, "check failed")
		} else if !current {
			reportTool("migrations_current", false, "pending or mismatched")
		} else {
			reportTool("migrations_current", true, "current")
		}
	}

	if failures > 0 {
		return 1, fmt.Errorf("doctor found %d failing checks", failures)
	}
	return 0, nil
}

func boolDetail(ok bool) string {
	if ok {
		return "set"
	}
	return "missing"
}

func sanitizeOutput(s string) string {
	out := ""
	for _, r := range s {
		if r == '\n' || r == '\r' {
			continue
		}
		out += string(r)
	}
	if len(out) > 120 {
		return out[:120]
	}
	return out
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func runMigrate(args []string) error {
	useTest := false
	for _, a := range args {
		if a == "--test-db" {
			useTest = true
		}
	}

	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	logger := logging.New(cfg.LogLevel)

	dir, err := migrationsDir()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if useTest {
		session, err := testdb.OpenIsolatedSession(ctx, testdb.Config{
			DatabaseURL:      cfg.DatabaseURL,
			TestDatabaseURL:  cfg.TestDatabaseURL,
			ApprovedIdentity: os.Getenv(testdb.ApprovedIdentityEnv),
		})
		if err != nil {
			return err
		}
		defer session.Close()
		if err := storage.CheckUTCSession(ctx, session.Pool); err != nil {
			return err
		}
		if err := testdb.Reauthorize(ctx, session.Pool, session.Approved, session.Fallback); err != nil {
			return err
		}
		migrator := &storage.Migrator{Pool: session.Pool, Dir: dir}
		applied, err := migrator.Up(ctx)
		if err != nil {
			return err
		}
		status, err := migrator.Status(ctx)
		if err != nil {
			return err
		}
		logger.Info("migrate complete",
			"applied_count", len(applied),
			"status_count", len(status),
			"test_db", true,
			"dir", dir,
		)
		return nil
	}

	dsn, err := cfg.DatabaseURLForEnv(false)
	if err != nil {
		return err
	}
	pool, err := storage.OpenPool(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := storage.CheckUTCSession(ctx, pool); err != nil {
		return err
	}
	migrator := &storage.Migrator{Pool: pool, Dir: dir}
	applied, err := migrator.Up(ctx)
	if err != nil {
		return err
	}
	status, err := migrator.Status(ctx)
	if err != nil {
		return err
	}
	logger.Info("migrate complete",
		"applied_count", len(applied),
		"status_count", len(status),
		"test_db", false,
		"dir", dir,
	)
	return nil
}

func runServe() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if err := cfg.RequireDatabaseURL(); err != nil {
		return err
	}
	if err := cfg.RequireAuthCredentials(); err != nil {
		return err
	}
	if cfg.AssetRegistry == nil {
		return fmt.Errorf("assets registry is required for serve")
	}
	logger := logging.New(cfg.LogLevel)

	dir, err := migrationsDir()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := storage.OpenPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := storage.CheckUTCSession(ctx, pool); err != nil {
		return err
	}

	auth := intel.NewAuthenticator(cfg.AuthCredentials)
	outbox := &notification.Outbox{
		Pool:    pool,
		Enabled: cfg.NotificationOutboxEnabled,
	}
	repo := &intel.Repository{Pool: pool, Assets: cfg.AssetRegistry, Outbox: outbox}

	srv := httpserver.New(httpserver.Options{
		Addr:            cfg.HTTPAddr,
		ReadTimeout:     cfg.HTTPReadTimeout,
		WriteTimeout:    cfg.HTTPWriteTimeout,
		IdleTimeout:     cfg.HTTPIdleTimeout,
		ShutdownTimeout: cfg.HTTPShutdownTimeout,
		ReadyTimeout:    cfg.ReadyCheckTimeout,
		MaxBodyBytes:    cfg.HTTPMaxBodyBytes,
		Logger:          logger,
		Pool:            pool,
		MigrationsDir:   dir,
		Auth:            auth,
		Intel:           repo,
	})

	errCh := make(chan error, 1)
	go func() {
		logger.Info("http listening",
			"addr", cfg.HTTPAddr,
			"shutdown_timeout", cfg.HTTPShutdownTimeout.String(),
			"notification_dispatch_enabled", cfg.NotificationDispatchEnabled,
		)
		err := srv.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	// Serve-integrated dispatcher lifecycle; remains disabled unless explicitly enabled.
	if cfg.NotificationDispatchEnabled {
		var transport notification.Transport = &notification.FakeTransport{}
		if strings.TrimSpace(cfg.DiscordWebhookURL) != "" {
			transport = &notification.HTTPDiscordTransport{
				WebhookURL:        cfg.DiscordWebhookURL,
				Wait:              true,
				ExpectedChannelID: cfg.DiscordExpectedChannelID,
			}
			logger.Info("serve dispatcher using HTTP Discord transport")
		} else {
			logger.Info("serve dispatcher using fake Discord transport")
		}
		d := &notification.Dispatcher{
			Outbox: &notification.Outbox{
				Pool:        pool,
				Enabled:     true,
				MaxAttempts: notification.DefaultMaxAttempts,
			},
			Transport:     transport,
			Owner:         "qtrs-serve-notify",
			BatchSize:     1,
			Enabled:       true,
			AllowEventKey: cfg.NotificationDispatchAllowEventKey,
		}
		go func() {
			_ = d.RunLoop(ctx, 5*time.Second)
		}()
	}

	select {
	case <-ctx.Done():
		logger.Info("http shutting down", "reason", "signal")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.HTTPShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	case err := <-errCh:
		return err
	}
}

func runWorker(args []string) error {
	mode := "research"
	for i := 0; i < len(args); i++ {
		if args[i] == "--mode" && i+1 < len(args) {
			mode = args[i+1]
			i++
		}
	}

	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if cfg.LiveTrading.Enabled {
		return fmt.Errorf("refusing to start worker while live trading is enabled")
	}
	logger := logging.New(cfg.LogLevel)

	dsn, err := cfg.DatabaseURLForEnv(false)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := storage.OpenPool(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := storage.CheckUTCSession(ctx, pool); err != nil {
		return err
	}

	if mode == "notify" {
		if !cfg.NotificationDispatchEnabled {
			return fmt.Errorf("notification dispatch disabled (set QTRS_NOTIFICATION_DISPATCH_ENABLED=true after Owner approval)")
		}
		return runNotifyWorker(ctx, cfg, pool, logger)
	}

	w := &scheduler.Worker{
		Pool:   pool,
		Logger: logger,
		Name:   "qtrs-worker",
		Mode:   mode,
	}
	return w.Run(ctx)
}

func runNotifyWorker(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) error {
	var transport notification.Transport = &notification.FakeTransport{}
	if strings.TrimSpace(cfg.DiscordWebhookURL) != "" {
		transport = &notification.HTTPDiscordTransport{
			WebhookURL:        cfg.DiscordWebhookURL,
			Wait:              true,
			ExpectedChannelID: cfg.DiscordExpectedChannelID,
		}
		logger.Info("notify worker using HTTP Discord transport")
	} else {
		logger.Info("notify worker using fake Discord transport")
	}
	d := &notification.Dispatcher{
		Outbox: &notification.Outbox{
			Pool:        pool,
			Enabled:     true,
			MaxAttempts: notification.DefaultMaxAttempts,
		},
		Transport:     transport,
		Owner:         "qtrs-worker-notify",
		BatchSize:     1,
		Enabled:       true,
		AllowEventKey: cfg.NotificationDispatchAllowEventKey,
	}
	return d.RunLoop(ctx, 5*time.Second)
}

func runNotifyDispatch(args []string) error {
	once := false
	for _, a := range args {
		if a == "--once" {
			once = true
		}
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if !cfg.NotificationDispatchEnabled {
		return fmt.Errorf("notification dispatch disabled (set QTRS_NOTIFICATION_DISPATCH_ENABLED=true after Owner approval)")
	}
	if err := cfg.RequireDatabaseURL(); err != nil {
		return err
	}
	logger := logging.New(cfg.LogLevel)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	pool, err := storage.OpenPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := storage.CheckUTCSession(ctx, pool); err != nil {
		return err
	}

	var transport notification.Transport = &notification.FakeTransport{}
	if strings.TrimSpace(cfg.DiscordWebhookURL) != "" {
		transport = &notification.HTTPDiscordTransport{
			WebhookURL:        cfg.DiscordWebhookURL,
			Wait:              true,
			ExpectedChannelID: cfg.DiscordExpectedChannelID,
		}
		logger.Info("notify-dispatch using HTTP Discord transport")
	} else {
		logger.Info("notify-dispatch using fake Discord transport")
	}
	d := &notification.Dispatcher{
		Outbox: &notification.Outbox{
			Pool:        pool,
			Enabled:     true,
			MaxAttempts: notification.DefaultMaxAttempts,
		},
		Transport:     transport,
		Owner:         "qtrs-notify-dispatch",
		BatchSize:     1,
		Enabled:       true,
		AllowEventKey: cfg.NotificationDispatchAllowEventKey,
	}
	if once {
		n, err := d.RunOnce(ctx)
		logger.Info("notify-dispatch once", "claimed", n)
		return err
	}
	return d.RunLoop(ctx, 5*time.Second)
}

func runNotifyAcceptanceSend(args []string) error {
	eventKey := ""
	insertFixed := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--event-key":
			if i+1 < len(args) {
				eventKey = args[i+1]
				i++
			}
		case "--insert-fixed":
			insertFixed = true
		}
	}
	if strings.TrimSpace(eventKey) == "" {
		return fmt.Errorf("--event-key required")
	}
	if eventKey != notification.CanonicalAcceptanceBudgetEventKey {
		return fmt.Errorf("event_key must be canonical budget key %s", notification.CanonicalAcceptanceBudgetEventKey)
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if err := cfg.RequireDatabaseURL(); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.DiscordExpectedChannelID) == "" {
		return fmt.Errorf("QTRS_DISCORD_EXPECTED_CHANNEL_ID required for acceptance send")
	}
	if strings.TrimSpace(cfg.DiscordWebhookURL) == "" {
		return fmt.Errorf("DISCORD_WEBHOOK_URL required for acceptance send")
	}
	logger := logging.New(cfg.LogLevel)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	pool, err := storage.OpenPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := storage.CheckUTCSession(ctx, pool); err != nil {
		return err
	}
	outbox := &notification.Outbox{Pool: pool, Enabled: true}
	if insertFixed {
		payload, err := notification.AcceptancePayload()
		if err != nil {
			return err
		}
		if err := outbox.InsertAcceptancePending(ctx, eventKey, payload); err != nil {
			return err
		}
		logger.Info("acceptance row inserted", "event_key", eventKey, "channel", notification.ChannelDiscordAcceptance)
	}
	transport := &notification.HTTPDiscordTransport{
		WebhookURL:        cfg.DiscordWebhookURL,
		Wait:              true,
		ExpectedChannelID: cfg.DiscordExpectedChannelID,
	}
	outcome, err := notification.RunAcceptanceSend(ctx, outbox, transport, eventKey)
	logger.Info("notify-acceptance-send", "outcome", outcome)
	return err
}

func runDeliver(args []string) (err error) {
	var captured strings.Builder
	defer func() {
		rc := 0
		stderr := ""
		if err != nil {
			rc = 1
			stderr = err.Error()
		}
		appendSanitizedExecLog("deliver", append([]string{"deliver"}, args...), rc, captured.String(), stderr)
	}()
	upstream := ""
	spoolDir := ""
	baseURL := ""
	reportID := ""
	expectSHA := ""
	verdictPath := ""
	verdictSHA := ""
	replay := false
	dryStage := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--upstream":
			if i+1 < len(args) {
				upstream = args[i+1]
				i++
			}
		case "--spool-dir":
			if i+1 < len(args) {
				spoolDir = args[i+1]
				i++
			}
		case "--base-url":
			if i+1 < len(args) {
				baseURL = args[i+1]
				i++
			}
		case "--report-id":
			if i+1 < len(args) {
				reportID = args[i+1]
				i++
			}
		case "--expect-sha256":
			if i+1 < len(args) {
				expectSHA = strings.TrimSpace(args[i+1])
				i++
			}
		case "--verdict":
			if i+1 < len(args) {
				verdictPath = args[i+1]
				i++
			}
		case "--verdict-sha256":
			if i+1 < len(args) {
				verdictSHA = strings.TrimSpace(args[i+1])
				i++
			}
		case "--replay":
			replay = true
		case "--dry-stage":
			dryStage = true
		case "--token":
			return fmt.Errorf("--token rejected: use --env-file / QTRS_DELIVERY_TOKEN only")
		}
	}
	if replay && upstream != "" {
		return fmt.Errorf("--replay and --upstream are mutually exclusive")
	}
	if !replay && upstream == "" {
		return fmt.Errorf("--upstream or --replay required")
	}
	if strings.TrimSpace(reportID) == "" {
		return fmt.Errorf("--report-id required (slot-frozen ULID; no allocation)")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if spoolDir == "" {
		spoolDir = cfg.SpoolDir
	}
	if spoolDir == "" {
		return fmt.Errorf("--spool-dir or QTRS_SPOOL_DIR required")
	}
	if baseURL == "" {
		baseURL = cfg.DeliveryBaseURL
	}
	token := cfg.DeliveryToken
	spool := &delivery.Spool{Dir: spoolDir}
	maxItems := cfg.SessionMaxItems
	if maxItems == 0 {
		maxItems = delivery.CompiledMaxItems
	}
	if _, _, err := delivery.EffectiveCaps(maxItems, delivery.CompiledLateness); err != nil {
		return err
	}
	permits := &delivery.PermitStore{SpoolDir: spoolDir}
	var sessions *delivery.SessionStore
	if cfg.SessionDir != "" {
		sessions = sessionStoreFactory(cfg.SessionDir)
	}
	gate := delivery.GateOpts{
		MaxItems:          maxItems,
		AllowNNDA:         true,
		VerdictPath:       verdictPath,
		VerdictSHA256:     verdictSHA,
		Permits:           permits,
		RequirePermit:     true,
		RequirePayloadSHA: true,
		PermitWant:        delivery.PermitRecord{ReportID: reportID},
		Sessions:          sessions,
		LifecycleProbe:    lifecycleProbeFactory(),
	}

	if replay {
		rec, err := spool.Load(reportID)
		if err != nil {
			return err
		}
		gate.PermitWant.PayloadSHA256 = rec.PayloadSHA256
		client := &delivery.Client{Cfg: delivery.DeliveryConfig{BaseURL: baseURL, Token: token}, Gate: gate}
		out, err := client.DeliverWithRetry(context.Background(), spool, rec.ReportID)
		if err != nil {
			return err
		}
		line := fmt.Sprintf("delivery kind=%s status=%d report_id=%s sha256=%s\n", out.Kind, out.Status, rec.ReportID, rec.PayloadSHA256)
		captured.WriteString(line)
		fmt.Print(line)
		return nil
	}

	raw, err := delivery.ReadUpstreamFile(upstream)
	if err != nil {
		return err
	}
	if expectSHA != "" {
		sum := sha256.Sum256(raw)
		got := hex.EncodeToString(sum[:])
		if got != expectSHA {
			return fmt.Errorf("fixture expect-sha256 mismatch: want=%s got=%s (refuse before Stage)", expectSHA, got)
		}
	}
	assets := cfg.AssetRegistry
	if assets == nil {
		assets, err = delivery.LoadAssetsRegistry(cfg.AssetsPath)
		if err != nil {
			return err
		}
	}
	// Inject frozen report_id; never allocate a new ULID.
	built, err := delivery.BuildCanonicalReport(raw, assets, false)
	if err != nil {
		return err
	}
	if built.Status == "quarantined_local" {
		return fmt.Errorf("local quarantine: %s", built.Reason)
	}
	if built.ReportID == "" {
		// Force report_id into payload when upstream omitted it.
		forced, err := forceReportID(raw, reportID, assets)
		if err != nil {
			return err
		}
		built = forced
	}
	if built.ReportID != reportID {
		return fmt.Errorf("report_id mismatch: flag=%s payload=%s", reportID, built.ReportID)
	}
	// Dry-stage: schema+count+report_id only (no verdict/permit POST gate).
	if dryStage {
		if err := delivery.ValidateFullGate(built.Payload, "", delivery.GateOpts{MaxItems: maxItems, DryStage: true}); err != nil {
			return err
		}
	}
	rec, err := spool.Stage(built.ReportID, built.Payload)
	if err != nil {
		return err
	}
	line := fmt.Sprintf("staged report_id=%s sha256=%s state=%s status=%s\n", rec.ReportID, rec.PayloadSHA256, rec.State, built.Status)
	captured.WriteString(line)
	fmt.Print(line)
	if dryStage {
		return nil
	}
	gate.PermitWant.ReportID = built.ReportID
	gate.PermitWant.PayloadSHA256 = rec.PayloadSHA256
	client := &delivery.Client{Cfg: delivery.DeliveryConfig{BaseURL: baseURL, Token: token}, Gate: gate}
	out, err := client.DeliverWithRetry(context.Background(), spool, built.ReportID)
	if err != nil {
		return err
	}
	line = fmt.Sprintf("delivery kind=%s status=%d\n", out.Kind, out.Status)
	captured.WriteString(line)
	fmt.Print(line)
	return nil
}

func forceReportID(upstream []byte, reportID string, assets *config.AssetRegistry) (*delivery.AdapterResult, error) {
	var loose map[string]any
	if err := json.Unmarshal(upstream, &loose); err != nil {
		return nil, err
	}
	loose["report_id"] = reportID
	raw, err := json.Marshal(loose)
	if err != nil {
		return nil, err
	}
	return delivery.BuildCanonicalReport(raw, assets, false)
}

func extractEnvFile(args []string) (string, []string, error) {
	out := make([]string, 0, len(args))
	envFile := ""
	for i := 0; i < len(args); i++ {
		if args[i] == "--env-file" {
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("--env-file requires a path")
			}
			if envFile != "" {
				return "", nil, fmt.Errorf("duplicate --env-file")
			}
			envFile = args[i+1]
			i++
			continue
		}
		out = append(out, args[i])
	}
	return envFile, out, nil
}

func envFileAllowedKey(k string) bool {
	switch k {
	case "APP_ENV", "LOG_LEVEL", "DATABASE_URL", "HTTP_ADDR", "HTTP_READ_TIMEOUT", "HTTP_WRITE_TIMEOUT",
		"HTTP_IDLE_TIMEOUT", "HTTP_SHUTDOWN_TIMEOUT", "HTTP_MAX_BODY_BYTES", "READY_CHECK_TIMEOUT",
		"QTRS_CONFIG", "QTRS_ASSETS_CONFIG", "QTRS_MIGRATIONS_DIR", "QTRS_AUTH_CREDENTIALS",
		"QTRS_NOTIFICATION_OUTBOX_ENABLED", "QTRS_NOTIFICATION_DISPATCH_ENABLED",
		"QTRS_NOTIFICATION_DISPATCH_ALLOW_EVENT_KEY", "QTRS_DISCORD_EXPECTED_CHANNEL_ID",
		"DISCORD_WEBHOOK_URL", "LIVE_TRADING_ENABLED", "QTRS_SPOOL_DIR", "QTRS_DELIVERY_BASE_URL",
		"QTRS_DELIVERY_TOKEN", "QTRS_SLOT_LEDGER_DIR", "QTRS_SESSION_DIR", "QTRS_SESSION_MAX_ITEMS",
		"QTRS_SESSION_LATENESS", "QTRS_REVIEWER_BASE_URL", "QTRS_REVIEWER_TOKEN",
		"TEST_DATABASE_URL", "QTRS_TEST_DB_APPROVED_IDENTITY":
		return true
	default:
		return false
	}
}

func loadEnvFile(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("env-file must not be a symlink")
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("env-file must be a regular file")
	}
	if st.Mode().Perm() != 0o600 {
		return fmt.Errorf("env-file mode must be 0600")
	}
	if int(st.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
		return fmt.Errorf("env-file owner mismatch")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		if !strings.Contains(trim, "=") {
			return fmt.Errorf("malformed env line")
		}
		key, val, _ := strings.Cut(trim, "=")
		key = strings.TrimSpace(key)
		if key == "" || strings.ContainsAny(key, " \t") {
			return fmt.Errorf("malformed env key")
		}
		if !envFileAllowedKey(key) {
			return fmt.Errorf("env key not whitelisted")
		}
		if strings.ContainsAny(val, "\n`") || strings.Contains(val, "$(") {
			return fmt.Errorf("env value rejected")
		}
		if err := os.Setenv(key, val); err != nil {
			return err
		}
	}
	return nil
}

func runSlot(args []string) (err error) {
	var captured strings.Builder
	defer func() {
		rc := 0
		stderr := ""
		if err != nil {
			rc = 1
			stderr = err.Error()
		}
		sub := "slot"
		if len(args) > 0 {
			sub = "slot " + args[0]
		}
		appendSanitizedExecLog(sub, append([]string{"slot"}, args...), rc, captured.String(), stderr)
	}()
	if len(args) < 1 {
		return fmt.Errorf("slot subcommand required")
	}
	sub := args[0]
	flags := args[1:]
	ledgerDir := ""
	workflowID := ""
	asset := ""
	at := ""
	occurrenceUTC := ""
	owner := ""
	reportID := ""
	payloadSHA := ""
	reason := ""
	evidence := ""
	var fence int64
	haveFence := false
	lease := time.Minute
	for i := 0; i < len(flags); i++ {
		switch flags[i] {
		case "--ledger-dir":
			i++
			ledgerDir = flags[i]
		case "--workflow-id":
			i++
			workflowID = flags[i]
		case "--asset":
			i++
			asset = flags[i]
		case "--at", "--boundary-utc":
			i++
			at = flags[i]
		case "--occurrence-utc":
			i++
			occurrenceUTC = flags[i]
		case "--owner":
			i++
			owner = flags[i]
		case "--fence":
			i++
			v, err := strconv.ParseInt(flags[i], 10, 64)
			if err != nil {
				return fmt.Errorf("invalid --fence")
			}
			fence = v
			haveFence = true
		case "--report-id":
			i++
			reportID = flags[i]
		case "--payload-sha256":
			i++
			payloadSHA = flags[i]
		case "--reason":
			i++
			reason = flags[i]
		case "--evidence":
			i++
			evidence = flags[i]
		case "--lease":
			i++
			d, err := time.ParseDuration(flags[i])
			if err != nil {
				return fmt.Errorf("invalid --lease")
			}
			lease = d
		default:
			return fmt.Errorf("unknown slot flag %s", flags[i])
		}
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if ledgerDir == "" {
		ledgerDir = cfg.SlotLedgerDir
	}
	if ledgerDir == "" {
		return fmt.Errorf("--ledger-dir or QTRS_SLOT_LEDGER_DIR required")
	}
	if workflowID == "" || asset == "" {
		return fmt.Errorf("--workflow-id and --asset required")
	}
	var boundary time.Time
	useOccurrence := strings.TrimSpace(occurrenceUTC) != ""
	switch sub {
	case "claim":
		if useOccurrence {
			t, e := time.Parse(time.RFC3339, occurrenceUTC)
			if e != nil {
				return fmt.Errorf("--occurrence-utc must be RFC3339: %w", e)
			}
			boundary = t.UTC()
		} else if at == "" {
			boundary, err = delivery.BangkokSlotBoundary(time.Now().UTC())
		} else {
			t, e := time.Parse(time.RFC3339, at)
			if e != nil {
				return fmt.Errorf("--at must be RFC3339: %w", e)
			}
			boundary, err = delivery.BangkokSlotBoundary(t)
		}
	default:
		if useOccurrence {
			t, e := time.Parse(time.RFC3339, occurrenceUTC)
			if e != nil {
				return fmt.Errorf("--occurrence-utc must be RFC3339: %w", e)
			}
			boundary = t.UTC()
		} else {
			if at == "" {
				return fmt.Errorf("--at (claim boundary_utc) required")
			}
			boundary, err = time.Parse(time.RFC3339, at)
			if err != nil {
				return fmt.Errorf("--at must be RFC3339 UTC boundary: %w", err)
			}
			boundary = boundary.UTC()
		}
	}
	if err != nil {
		return err
	}
	var key delivery.SlotKey
	if useOccurrence {
		key = delivery.SlotKeyV2(workflowID, asset, boundary)
	} else {
		key = delivery.SlotKey{WorkflowID: workflowID, Asset: asset, BoundaryUTC: boundary}
	}
	ledger := &delivery.SlotLedger{Dir: ledgerDir}
	switch sub {
	case "claim":
		if owner == "" {
			return fmt.Errorf("--owner required (use auto for unique invocation nonce)")
		}
		if owner == "auto" {
			id, err := delivery.NewULID()
			if err != nil {
				return err
			}
			owner = "inv-" + id
		}
		if useOccurrence {
			sessionDir := cfg.SessionDir
			if sessionDir == "" {
				return fmt.Errorf("QTRS_SESSION_DIR required for --occurrence-utc claim")
			}
			spoolDir := cfg.SpoolDir
			if spoolDir == "" {
				return fmt.Errorf("QTRS_SPOOL_DIR required to issue permit on occurrence claim")
			}
			store := sessionStoreFactory(sessionDir)
			rec, _, err := store.ClaimOccurrence(delivery.OccurrenceClaimOptions{
				Probe:      lifecycleProbeFactory(),
				CallerUTC:  boundary,
				WorkflowID: workflowID,
				Asset:      asset,
				Owner:      owner,
				Lease:      lease,
				Ledger:     ledger,
				Permits:    &delivery.PermitStore{SpoolDir: spoolDir, Now: store.Now},
			})
			if err != nil {
				return err
			}
			return printSlotJSON(rec)
		}
		rec, err := ledger.Claim(key, owner, lease)
		if err != nil {
			return err
		}
		return printSlotJSON(rec)
	case "show":
		rec, err := ledger.Load(key)
		if err != nil {
			return err
		}
		return printSlotJSON(rec)
	case "mark-collecting":
		// Stage 1b single-use consume, with the authority gate a FIRST consume requires.
		//
		// This is the graph verifier's single state-touching action: it validates, then
		// consumes atomically, then re-validates. The earlier note that it must be called
		// "as its FIRST action, before any other check" is SUPERSEDED and was wrong -
		// epoch, armed state and live lifecycle must be established BEFORE the ledger
		// transition, not after it.
		//
		// LINEARIZATION, stated honestly and NOT claimed to be atomic with the session:
		// the three steps acquire their locks SEQUENTIALLY and never nested (permit then
		// session, released; then the slot lock; then permit then session again), so no
		// cross-store lock nesting and no lock-order inversion against mark-staged is
		// introduced. The consequence is a point-in-time limit: a Stop or an OpenBot
		// restart that lands AFTER the final validation cannot be detected here.
		//   - pre-validation refusal  => no ledger consume and no permit write at all
		//                                (a lifecycle denial may itself persist a disarm,
		//                                which is the authority's own protective write).
		//   - post-consume refusal    => the occurrence is DELIBERATELY LEFT in collecting
		//                                for Owner recovery. Nothing is undone, no
		//                                mark-failed, no re-claim, and no collection may
		//                                proceed.
		if owner == "" || !haveFence {
			return fmt.Errorf("--owner --fence required (lease owner and collection fence from the claim)")
		}
		if !useOccurrence {
			return fmt.Errorf("--occurrence-utc required (SlotKeyV2 handoff consume)")
		}
		if reportID == "" {
			return fmt.Errorf("--report-id required (handoff identity cross-check; a consume without it is not single-use)")
		}
		if cfg.SpoolDir == "" {
			return fmt.Errorf("QTRS_SPOOL_DIR required for handoff permit validation")
		}
		if cfg.SessionDir == "" {
			return fmt.Errorf("QTRS_SESSION_DIR required for handoff permit validation")
		}
		ps := &delivery.PermitStore{SpoolDir: cfg.SpoolDir}
		issued, err := ps.Load(reportID)
		if err != nil {
			return fmt.Errorf("handoff permit required (fail closed): %w", err)
		}
		// Cross-check the CALLER's asserted identity (from the signed handoff) against the
		// permit the claim issued. The permit supplies session_id, epoch and the lifecycle
		// token; the caller must already agree on occurrence and fence.
		if issued.FenceToken != fence {
			return fmt.Errorf("handoff fence mismatch: permit=%d flag=%d", issued.FenceToken, fence)
		}
		if !issued.OccurrenceUTC.UTC().Equal(key.BoundaryUTC.UTC()) {
			return fmt.Errorf("handoff occurrence mismatch: permit=%s flag=%s",
				issued.OccurrenceUTC.UTC().Format(time.RFC3339), key.BoundaryUTC.UTC().Format(time.RFC3339))
		}
		want := delivery.PermitRecord{
			ReportID:       reportID,
			SessionID:      issued.SessionID,
			OccurrenceUTC:  issued.OccurrenceUTC,
			FenceToken:     fence,
			LifecycleToken: issued.LifecycleToken,
			Epoch:          issued.Epoch,
		}
		validation := delivery.PermitValidation{
			Sessions:     sessionStoreFactory(cfg.SessionDir),
			Probe:        lifecycleProbeFactory(),
			RequireArmed: true, // a first consume gets NO Stop-finish exception
		}
		if _, err := ps.RequirePermit(want, false, validation); err != nil {
			return fmt.Errorf("handoff pre-consume validation (nothing consumed): %w", err)
		}
		rec, err := ledger.MarkCollecting(key, owner, fence, reportID)
		if err != nil {
			return err
		}
		if _, err := ps.RequirePermit(want, false, validation); err != nil {
			return fmt.Errorf("handoff post-consume re-validation failed; occurrence left in collecting for Owner recovery, nothing undone, no collection may proceed: %w", err)
		}
		return printSlotJSONCaptured(&captured, rec)
	case "mark-staged":
		if owner == "" || !haveFence || reportID == "" {
			return fmt.Errorf("--owner --fence --report-id required (collection fence)")
		}
		payloadSHA = strings.TrimSpace(payloadSHA)
		if payloadSHA == "" {
			return fmt.Errorf("--payload-sha256 required (non-empty; must match spool Stage pending)")
		}
		spoolDir := cfg.SpoolDir
		if spoolDir == "" {
			return fmt.Errorf("QTRS_SPOOL_DIR required for mark-staged spool binding")
		}
		spool := &delivery.Spool{Dir: spoolDir}
		srec, err := spool.Load(reportID)
		if err != nil {
			return fmt.Errorf("mark-staged spool missing for report_id=%s: %w", reportID, err)
		}
		if srec.State != delivery.SpoolPending {
			return fmt.Errorf("mark-staged spool state %s not pending", srec.State)
		}
		if strings.TrimSpace(srec.PayloadSHA256) != payloadSHA {
			return fmt.Errorf("mark-staged spool sha mismatch: flag=%s spool=%s", payloadSHA, srec.PayloadSHA256)
		}
		// F-1: mark-staged ALWAYS requires permit; L-2: live session/expiry/lifecycle before bind.
		// F-3: payload sha bound once at mark-staged (requirePayloadBound=false until BindPayloadSHA).
		ps := &delivery.PermitStore{SpoolDir: spoolDir}
		issued, err := ps.Load(reportID)
		if err != nil {
			return fmt.Errorf("mark-staged permit required: %w", err)
		}
		sessionDir := cfg.SessionDir
		if sessionDir == "" {
			return fmt.Errorf("QTRS_SESSION_DIR required for mark-staged permit validation")
		}
		want := delivery.PermitRecord{
			ReportID:       reportID,
			SessionID:      issued.SessionID,
			OccurrenceUTC:  issued.OccurrenceUTC,
			FenceToken:     issued.FenceToken,
			LifecycleToken: issued.LifecycleToken,
			Epoch:          issued.Epoch,
		}
		if _, err := ps.RequirePermit(want, false, delivery.PermitValidation{
			Sessions: sessionStoreFactory(sessionDir),
			Probe:    lifecycleProbeFactory(),
		}); err != nil {
			return fmt.Errorf("mark-staged permit validation: %w", err)
		}
		if _, err := ps.BindPayloadSHA(reportID, payloadSHA); err != nil {
			return err
		}
		if err := ledger.MarkStagedPayload(key, owner, fence, reportID, payloadSHA); err != nil {
			return err
		}
		rec, err := ledger.Load(key)
		if err != nil {
			return err
		}
		return printSlotJSONCaptured(&captured, rec)
	case "begin-drain":
		if owner == "" {
			return fmt.Errorf("--owner required")
		}
		pre, err := ledger.Load(key)
		if err != nil {
			return err
		}
		if strings.TrimSpace(pre.PayloadSHA256) == "" {
			return fmt.Errorf("begin-drain refused: missing payload_sha256 binding")
		}
		spoolDir := cfg.SpoolDir
		if spoolDir == "" {
			return fmt.Errorf("QTRS_SPOOL_DIR required for begin-drain spool binding")
		}
		spool := &delivery.Spool{Dir: spoolDir}
		srec, err := spool.Load(pre.ReportID)
		if err != nil {
			return fmt.Errorf("begin-drain spool missing for report_id=%s: %w", pre.ReportID, err)
		}
		if strings.TrimSpace(srec.PayloadSHA256) != strings.TrimSpace(pre.PayloadSHA256) {
			return fmt.Errorf("begin-drain spool sha mismatch: slot=%s spool=%s", pre.PayloadSHA256, srec.PayloadSHA256)
		}
		ps := &delivery.PermitStore{SpoolDir: spoolDir}
		issued, err := ps.Load(pre.ReportID)
		if err != nil {
			return fmt.Errorf("begin-drain permit required: %w", err)
		}
		sessionDir := cfg.SessionDir
		if sessionDir == "" {
			return fmt.Errorf("QTRS_SESSION_DIR required for begin-drain permit validation")
		}
		if _, err := ps.RequirePermit(delivery.PermitRecord{
			ReportID:       pre.ReportID,
			PayloadSHA256:  pre.PayloadSHA256,
			SessionID:      issued.SessionID,
			OccurrenceUTC:  issued.OccurrenceUTC,
			FenceToken:     issued.FenceToken,
			LifecycleToken: issued.LifecycleToken,
			Epoch:          issued.Epoch,
		}, true, delivery.PermitValidation{
			Sessions: sessionStoreFactory(sessionDir),
			Probe:    lifecycleProbeFactory(),
		}); err != nil {
			return fmt.Errorf("begin-drain permit validation: %w", err)
		}
		rec, err := ledger.BeginDrain(key, owner)
		if err != nil {
			return err
		}
		// Returned fence_token is the drain fence (distinct from collection fence).
		return printSlotJSONCaptured(&captured, rec)
	case "mark-done":
		if owner == "" || !haveFence {
			return fmt.Errorf("--owner --fence required (drain fence from begin-drain)")
		}
		if err := ledger.MarkDone(key, owner, fence); err != nil {
			return err
		}
		rec, err := ledger.Load(key)
		if err != nil {
			return err
		}
		return printSlotJSON(rec)
	case "mark-failed":
		if owner == "" || !haveFence || reason == "" {
			return fmt.Errorf("--owner --fence --reason required (verified stopped collection only)")
		}
		if strings.TrimSpace(evidence) == "" {
			return fmt.Errorf("--evidence required (non-blank)")
		}
		if err := ledger.MarkFailed(key, owner, fence, reason, evidence); err != nil {
			return err
		}
		rec, err := ledger.Load(key)
		if err != nil {
			return err
		}
		return printSlotJSONCaptured(&captured, rec)
	case "mark-gap":
		if err := ledger.MarkGap(key); err != nil {
			return err
		}
		rec, err := ledger.Load(key)
		if err != nil {
			return err
		}
		return printSlotJSON(rec)
	default:
		return fmt.Errorf("unknown slot subcommand %s", sub)
	}
}

func runSession(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("session subcommand required: arm|disarm|show")
	}
	sub := args[0]
	flags := args[1:]
	anchorAt := ""
	interval := ""
	lateness := ""
	maxItems := 0
	sessionID := ""
	for i := 0; i < len(flags); i++ {
		switch flags[i] {
		case "--anchor-at":
			i++
			anchorAt = flags[i]
		case "--interval":
			i++
			interval = flags[i]
		case "--lateness":
			i++
			lateness = flags[i]
		case "--max-items":
			i++
			n, err := strconv.Atoi(flags[i])
			if err != nil {
				return fmt.Errorf("invalid --max-items")
			}
			maxItems = n
		case "--session-id":
			i++
			sessionID = flags[i]
		default:
			return fmt.Errorf("unknown session flag %s", flags[i])
		}
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if err := delivery.RefuseRaiseConfig(maxItems, 0, os.Getenv("QTRS_PRECHECK_MODE")); err != nil && maxItems > 0 {
		return err
	}
	sessionDir := cfg.SessionDir
	if sessionDir == "" {
		return fmt.Errorf("QTRS_SESSION_DIR required")
	}
	if cfg.SessionMaxItems > delivery.CompiledMaxItems {
		return delivery.RefuseRaiseConfig(cfg.SessionMaxItems, 0, "")
	}
	store := sessionStoreFactory(sessionDir)
	switch sub {
	case "arm":
		if anchorAt == "" || interval == "" {
			return fmt.Errorf("--anchor-at and --interval required")
		}
		at, err := time.Parse(time.RFC3339, anchorAt)
		if err != nil {
			return fmt.Errorf("--anchor-at must be RFC3339: %w", err)
		}
		iv, err := time.ParseDuration(interval)
		if err != nil {
			return fmt.Errorf("invalid --interval")
		}
		var late time.Duration
		if lateness != "" {
			late, err = time.ParseDuration(lateness)
			if err != nil {
				return fmt.Errorf("invalid --lateness")
			}
		} else if cfg.SessionLateness != "" {
			late, err = time.ParseDuration(cfg.SessionLateness)
			if err != nil {
				return fmt.Errorf("QTRS_SESSION_LATENESS: %w", err)
			}
		} else {
			late = delivery.CompiledLateness
		}
		if maxItems == 0 {
			maxItems = cfg.SessionMaxItems
		}
		if maxItems == 0 {
			maxItems = delivery.CompiledMaxItems
		}
		tok, ok, err := delivery.EvaluateLifecycle(lifecycleProbeFactory(), "")
		if err != nil {
			return fmt.Errorf("lifecycle snapshot failed: %w", err)
		}
		if !ok || tok == "" {
			return fmt.Errorf("lifecycle snapshot empty")
		}
		rec, err := store.Arm(delivery.ArmOptions{
			SessionID:      sessionID,
			AnchorAt:       at,
			Interval:       iv,
			Lateness:       late,
			MaxItems:       maxItems,
			LifecycleToken: tok,
		})
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(rec)
	case "disarm":
		rec, err := store.Disarm()
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(rec)
	case "show":
		rec, err := store.Load()
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(rec)
	default:
		return fmt.Errorf("unknown session subcommand %s", sub)
	}
}

func printSlotJSON(rec *delivery.SlotRecord) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	return enc.Encode(rec)
}

var eventIDPattern = regexp.MustCompile(`^v1:sha256:[0-9a-f]{64}$`)

func printRevisionResult(ok bool, failureClass string, results any, errMsg string) {
	out := map[string]any{
		"revision_ok": ok,
	}
	if results != nil {
		out["results_json"] = results
	}
	if failureClass != "" {
		out["failure_class"] = failureClass
	}
	if errMsg != "" {
		out["error"] = redactRevisionError(errMsg)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(out)
}

func redactRevisionError(s string) string {
	s = notification.RedactSecrets(s)
	// Never echo bearer material if a caller somehow included it.
	s = regexp.MustCompile(`(?i)Bearer\s+\S+`).ReplaceAllString(s, "Bearer [REDACTED]")
	return s
}

// validateReviewerOrigin requires scheme+host only (optional port); no userinfo/path/query/fragment.
func validateReviewerOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("QTRS_REVIEWER_BASE_URL required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid reviewer base URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("reviewer base URL scheme must be http or https")
	}
	if u.Host == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("reviewer base URL must be origin-only")
	}
	path := u.EscapedPath()
	if path != "" && path != "/" {
		return "", fmt.Errorf("reviewer base URL must be origin-only (no path)")
	}
	return u.Scheme + "://" + u.Host, nil
}

func runReviewRevision(args []string) error {
	eventID := ""
	status := ""
	qualifier := ""
	haveQual := false
	featureReady := false
	haveFR := false
	reviewedAt := ""
	clusterID := ""
	haveCluster := false
	backfill := false
	haveBackfill := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--event-id":
			i++
			eventID = args[i]
		case "--status":
			i++
			status = args[i]
		case "--qualifier":
			i++
			qualifier = args[i]
			haveQual = true
		case "--feature-ready":
			i++
			v, err := strconv.ParseBool(args[i])
			if err != nil {
				printRevisionResult(false, "invalid_flag", nil, "invalid --feature-ready")
				return fmt.Errorf("invalid --feature-ready")
			}
			featureReady = v
			haveFR = true
		case "--reviewed-at":
			i++
			reviewedAt = args[i]
		case "--event-cluster-id":
			i++
			clusterID = args[i]
			haveCluster = true
		case "--backfill-excluded":
			i++
			v, err := strconv.ParseBool(args[i])
			if err != nil {
				printRevisionResult(false, "invalid_flag", nil, "invalid --backfill-excluded")
				return fmt.Errorf("invalid --backfill-excluded")
			}
			backfill = v
			haveBackfill = true
		case "--token":
			printRevisionResult(false, "token_rejected", nil, "--token rejected")
			return fmt.Errorf("--token rejected: use --env-file / QTRS_REVIEWER_TOKEN only")
		default:
			printRevisionResult(false, "unknown_flag", nil, args[i])
			return fmt.Errorf("unknown review-revision flag %s", args[i])
		}
	}
	if eventID == "" || status == "" || !haveFR {
		printRevisionResult(false, "missing_required", nil, "--event-id --status --feature-ready required")
		return fmt.Errorf("--event-id --status --feature-ready required")
	}
	if !eventIDPattern.MatchString(eventID) {
		printRevisionResult(false, "invalid_event_id", nil, "event_id must match v1:sha256:<64 lowercase hex>")
		return fmt.Errorf("invalid event_id")
	}
	cfg, err := loadConfig()
	if err != nil {
		printRevisionResult(false, "config_error", nil, err.Error())
		return err
	}
	if strings.TrimSpace(cfg.ReviewerToken) == "" {
		printRevisionResult(false, "missing_token", nil, "QTRS_REVIEWER_TOKEN required")
		return fmt.Errorf("QTRS_REVIEWER_TOKEN required")
	}
	origin, err := validateReviewerOrigin(cfg.ReviewerBaseURL)
	if err != nil {
		printRevisionResult(false, "invalid_base_url", nil, err.Error())
		return err
	}
	revURL := origin + "/v1/intel/items/" + url.PathEscape(eventID) + "/revisions"
	body := map[string]any{
		"verification_status": status,
		"feature_ready":       featureReady,
	}
	if haveQual {
		body["verification_qualifier"] = qualifier
	}
	if reviewedAt != "" {
		body["reviewed_at"] = reviewedAt
	} else {
		body["reviewed_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if haveCluster {
		body["event_cluster_id"] = clusterID
	}
	if haveBackfill {
		body["backfill_excluded"] = backfill
	}
	raw, err := json.Marshal(body)
	if err != nil {
		printRevisionResult(false, "encode_error", nil, "body encode failed")
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, revURL, bytes.NewReader(raw))
	if err != nil {
		printRevisionResult(false, "request_error", nil, "request build failed")
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.ReviewerToken)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		class := "transport_error"
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "deadline exceeded") || strings.Contains(err.Error(), "Client.Timeout") {
			class = "timeout"
		}
		printRevisionResult(false, class, nil, err.Error())
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	result := []map[string]any{{
		"event_id":    eventID,
		"http_status": resp.StatusCode,
	}}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		printRevisionResult(false, "http_error", result, fmt.Sprintf("status=%d", resp.StatusCode))
		return fmt.Errorf("review-revision failed: status=%d", resp.StatusCode)
	}
	_ = respBody
	printRevisionResult(true, "", result, "")
	return nil
}

func printSlotJSONCaptured(captured *strings.Builder, rec *delivery.SlotRecord) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if captured != nil {
		captured.Write(b)
	}
	_, err = os.Stdout.Write(b)
	return err
}

// appendSanitizedExecLog best-effort evidence (NOT a hard gate).
// Path: <parent(QTRS_SPOOL_DIR)>/logs/qtrs-exec.jsonl mode 0600.
// Fields: ts, verb, argv (--env-file value redacted "***"), rc, stdout, stderr (truncated).
// Never logs tokens/DSNs/env-file contents/payload bodies.
// Attempts Sync after write; I/O errors ignored and must not change command rc/err.
// Scope: deliver and slot subcommands only (not migrate/serve/worker/notify).
func appendSanitizedExecLog(verb string, argv []string, rc int, stdout, stderr string) {
	cfg, err := loadConfig()
	if err != nil || cfg.SpoolDir == "" {
		return
	}
	dir := filepath.Join(filepath.Dir(cfg.SpoolDir), "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	safe := make([]string, 0, len(argv))
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--env-file" && i+1 < len(argv) {
			safe = append(safe, a, "***")
			i++
			continue
		}
		safe = append(safe, a)
	}
	trunc := func(s string) string {
		if len(s) > 400 {
			return s[:400] + "…(cut)"
		}
		return s
	}
	line, err := json.Marshal(map[string]any{
		"ts":     time.Now().UTC().Format(time.RFC3339Nano),
		"verb":   verb,
		"argv":   safe,
		"rc":     rc,
		"stdout": trunc(stdout),
		"stderr": trunc(stderr),
	})
	if err != nil {
		return
	}
	path := filepath.Join(dir, "qtrs-exec.jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return
	}
	_ = f.Sync()
	_ = f.Close()
}

// runSchedule is the Owner-started, foreground deterministic occurrence timer.
//
// It is deliberately NOT a daemon, NOT a LaunchAgent and NOT auto-started: that is what
// preserves "reboot requires a manual Start". No model is involved in timekeeping,
// waiting or status. The route URL and the signing secret are read from files (never
// from argv), the secret file must be 0600 and scheduler-only, and the scheduler never
// creates either file.
func runSchedule(args []string) error {
	workflowID := ""
	asset := ""
	anchorAt := ""
	interval := 4 * time.Hour
	lateness := delivery.CompiledLateness
	secretFile := ""
	routeURLFile := ""
	producerEnvFile := ""
	runID := ""
	maxAttempts := 3
	consumerSingleUse := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--workflow-id":
			i++
			workflowID = args[i]
		case "--asset":
			i++
			asset = args[i]
		case "--anchor-at":
			i++
			anchorAt = args[i]
		case "--interval":
			i++
			d, err := time.ParseDuration(args[i])
			if err != nil {
				return fmt.Errorf("invalid --interval")
			}
			interval = d
		case "--lateness":
			i++
			d, err := time.ParseDuration(args[i])
			if err != nil {
				return fmt.Errorf("invalid --lateness")
			}
			lateness = d
		case "--secret-file":
			i++
			secretFile = args[i]
		case "--producer-env-file":
			i++
			// Metadata-only exclusion: the scheduler refuses a signing secret that
			// resolves to this file or any alias of it. Its contents are never read.
			producerEnvFile = args[i]
		case "--route-url-file":
			i++
			routeURLFile = args[i]
		case "--run-id":
			i++
			runID = args[i]
		case "--max-attempts":
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil {
				return fmt.Errorf("invalid --max-attempts")
			}
			maxAttempts = n
		case "--consumer-single-use":
			consumerSingleUse = true
		default:
			return fmt.Errorf("unknown schedule flag %s", args[i])
		}
	}
	if workflowID == "" || asset == "" {
		return fmt.Errorf("--workflow-id and --asset required")
	}
	if strings.TrimSpace(secretFile) == "" || strings.TrimSpace(routeURLFile) == "" {
		return fmt.Errorf("--secret-file and --route-url-file required (fail closed; the scheduler creates neither)")
	}
	// The producer-env exclusion is MANDATORY and is checked before the signing secret is
	// read and before any lock, claim or network action: a scheduler run must always
	// declare the producer CLI env file so a secret that aliases it can be refused. No
	// producer path is hardcoded or defaulted anywhere - the value is supplied per
	// installation, and a blank value is a fail-closed error rather than "no exclusion".
	if strings.TrimSpace(producerEnvFile) == "" {
		return fmt.Errorf("--producer-env-file required (fail closed): the scheduler-only signing secret must be checked against the producer CLI env file, and no producer path is assumed by default")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if cfg.SessionDir == "" {
		return fmt.Errorf("QTRS_SESSION_DIR required")
	}
	if cfg.SlotLedgerDir == "" {
		return fmt.Errorf("QTRS_SLOT_LEDGER_DIR required")
	}
	if cfg.SpoolDir == "" {
		return fmt.Errorf("QTRS_SPOOL_DIR required (permits are issued at claim time)")
	}
	anchor := time.Now().UTC().Truncate(time.Minute)
	if anchorAt != "" {
		at, perr := time.Parse(time.RFC3339, anchorAt)
		if perr != nil {
			return fmt.Errorf("--anchor-at must be RFC3339: %w", perr)
		}
		anchor = at.UTC()
	}
	secret, err := qschedule.LoadSecret(secretFile, producerEnvFile)
	if err != nil {
		return err
	}
	rawURL, err := os.ReadFile(routeURLFile)
	if err != nil {
		return fmt.Errorf("route url file unreadable (fail closed): %w", err)
	}
	routeURL := strings.TrimSpace(string(rawURL))
	if routeURL == "" {
		return fmt.Errorf("route url file is empty (fail closed)")
	}
	if runID == "" {
		id, idErr := delivery.NewULID()
		if idErr != nil {
			return idErr
		}
		runID = "sched-" + id
	}

	lock, err := qschedule.AcquireSingleton(cfg.SessionDir, qschedule.SingletonDiagnostics{SchedulerID: runID})
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	store := sessionStoreFactory(cfg.SessionDir)
	ledger := &delivery.SlotLedger{Dir: cfg.SlotLedgerDir}
	loop := &qschedule.Loop{
		Clock:  delivery.SystemClock{},
		Waiter: qschedule.RealWaiter{},
		Port: &qschedule.DeliveryPort{
			Sessions:   store,
			Ledger:     ledger,
			Permits:    &delivery.PermitStore{SpoolDir: cfg.SpoolDir, Now: store.Now},
			Probe:      lifecycleProbeFactory(),
			WorkflowID: workflowID,
			Asset:      asset,
			Lease:      time.Minute,
		},
		Sender: &qschedule.HTTPSender{},
		Out:    os.Stdout,
		Opts: qschedule.Options{
			Anchor:            anchor,
			Interval:          interval,
			Lateness:          lateness,
			WorkflowID:        workflowID,
			Asset:             asset,
			RouteURL:          routeURL,
			Secret:            secret,
			RunID:             runID,
			MaxAttempts:       maxAttempts,
			ConsumerSingleUse: consumerSingleUse,
		},
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return loop.Run(ctx)
}
