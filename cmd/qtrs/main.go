package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"qtrs/internal/config"
	"qtrs/internal/logging"
	"qtrs/internal/scheduler"
	"qtrs/internal/storage"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "version":
		fmt.Println("qtrs phase0")
	case "migrate":
		if err := runMigrate(os.Args[2:]); err != nil {
			fatal(err)
		}
	case "worker":
		if err := runWorker(os.Args[2:]); err != nil {
			fatal(err)
		}
	case "doctor":
		if err := runDoctor(); err != nil {
			fatal(err)
		}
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
  qtrs worker --mode research

Environment:
  QTRS_CONFIG, DATABASE_URL, TEST_DATABASE_URL, LIVE_TRADING_ENABLED, LOG_LEVEL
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

func runDoctor() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	logger := logging.New(cfg.LogLevel)
	logger.Info("doctor ok",
		"config_version", cfg.ConfigVersion,
		"config_path", cfg.ConfigPath,
		"live_trading_enabled", cfg.LiveTrading.Enabled,
		"storage_timezone", config.StorageTimezone,
		"report_timezone", config.ReportTimezone,
		"database_url_set", cfg.DatabaseURL != "",
		"test_database_url_set", cfg.TestDatabaseURL != "",
	)
	return nil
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

	dsn, err := cfg.DatabaseURLForEnv(useTest)
	if err != nil {
		return err
	}
	dir, err := migrationsDir()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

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
		"applied", applied,
		"status", status,
		"test_db", useTest,
		"dir", dir,
	)
	return nil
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
