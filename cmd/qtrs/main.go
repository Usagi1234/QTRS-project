package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"qtrs/internal/config"
	"qtrs/internal/httpserver"
	"qtrs/internal/intel"
	"qtrs/internal/logging"
	"qtrs/internal/scheduler"
	"qtrs/internal/storage"
	"qtrs/internal/testdb"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "version":
		fmt.Println("qtrs phase1")
	case "migrate":
		if err := runMigrate(os.Args[2:]); err != nil {
			fatal(err)
		}
	case "worker":
		if err := runWorker(os.Args[2:]); err != nil {
			fatal(err)
		}
	case "serve":
		if err := runServe(); err != nil {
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
  qtrs worker --mode research

Environment:
  QTRS_CONFIG, QTRS_ASSETS_CONFIG, DATABASE_URL, TEST_DATABASE_URL, LIVE_TRADING_ENABLED, LOG_LEVEL
  HTTP_ADDR, HTTP_READ_TIMEOUT, HTTP_WRITE_TIMEOUT, HTTP_IDLE_TIMEOUT, HTTP_SHUTDOWN_TIMEOUT
  HTTP_MAX_BODY_BYTES, READY_CHECK_TIMEOUT, QTRS_MIGRATIONS_DIR
  QTRS_AUTH_CREDENTIALS (agent_id:role:token;... — required for serve intel routes)

Note: the Go process does not load .env automatically. Export variables before running.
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
	repo := &intel.Repository{Pool: pool, Assets: cfg.AssetRegistry}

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
		)
		err := srv.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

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

	w := &scheduler.Worker{
		Pool:   pool,
		Logger: logger,
		Name:   "qtrs-worker",
		Mode:   mode,
	}
	return w.Run(ctx)
}
