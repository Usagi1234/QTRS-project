package httpserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/intel"
	"qtrs/internal/storage"
)

// ReadyChecker decides whether the process can accept traffic.
type ReadyChecker func(ctx context.Context) error

// Options configures the HTTP service surface.
type Options struct {
	Addr            string
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	ReadyTimeout    time.Duration
	MaxBodyBytes    int64
	Logger          *slog.Logger
	Pool            *pgxpool.Pool
	MigrationsDir   string
	Ready           ReadyChecker
	Auth            *intel.Authenticator
	Intel           *intel.Repository
}

// Server is the QTRS HTTP service.
type Server struct {
	addr            string
	readTimeout     time.Duration
	writeTimeout    time.Duration
	idleTimeout     time.Duration
	shutdownTimeout time.Duration
	readyTimeout    time.Duration
	maxBodyBytes    int64
	logger          *slog.Logger
	pool            *pgxpool.Pool
	migrationsDir   string
	readyCheck      ReadyChecker
	auth            *intel.Authenticator
	intel           *intel.Repository

	ready atomic.Bool
	http  *http.Server
}

// New constructs a Server with defaults for unset durations.
func New(opts Options) *Server {
	s := &Server{
		addr:            opts.Addr,
		readTimeout:     opts.ReadTimeout,
		writeTimeout:    opts.WriteTimeout,
		idleTimeout:     opts.IdleTimeout,
		shutdownTimeout: opts.ShutdownTimeout,
		readyTimeout:    opts.ReadyTimeout,
		maxBodyBytes:    opts.MaxBodyBytes,
		logger:          opts.Logger,
		pool:            opts.Pool,
		migrationsDir:   opts.MigrationsDir,
		readyCheck:      opts.Ready,
		auth:            opts.Auth,
		intel:           opts.Intel,
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	if s.readTimeout <= 0 {
		s.readTimeout = 10 * time.Second
	}
	if s.writeTimeout <= 0 {
		s.writeTimeout = 10 * time.Second
	}
	if s.idleTimeout <= 0 {
		s.idleTimeout = 60 * time.Second
	}
	if s.shutdownTimeout <= 0 {
		s.shutdownTimeout = 15 * time.Second
	}
	if s.readyTimeout <= 0 {
		s.readyTimeout = 2 * time.Second
	}
	if s.maxBodyBytes <= 0 {
		s.maxBodyBytes = intel.MaxBodyBytesDefault
	}
	if s.readyCheck == nil {
		s.readyCheck = s.defaultReady
	}
	s.ready.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("POST /v1/intel/reports", s.handleIntelReports)
	mux.HandleFunc("POST /v1/intel/items/{event_id}/revisions", s.handleIntelRevision)

	s.http = &http.Server{
		Addr:         s.addr,
		Handler:      s.middleware(mux),
		ReadTimeout:  s.readTimeout,
		WriteTimeout: s.writeTimeout,
		IdleTimeout:  s.idleTimeout,
	}
	return s
}

// MarkNotReady flips readiness off (used during graceful shutdown).
func (s *Server) MarkNotReady() {
	s.ready.Store(false)
}

// ListenAndServe starts the HTTP listener.
func (s *Server) ListenAndServe() error {
	return s.http.ListenAndServe()
}

// Shutdown drains in-flight requests within ShutdownTimeout.
func (s *Server) Shutdown(ctx context.Context) error {
	s.MarkNotReady()
	shutdownCtx, cancel := context.WithTimeout(ctx, s.shutdownTimeout)
	defer cancel()
	return s.http.Shutdown(shutdownCtx)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
	})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if !s.ready.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "not_ready",
			"reason": "shutting_down",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.readyTimeout)
	defer cancel()
	if err := s.readyCheck(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "not_ready",
			"reason": "dependency_unavailable",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ready",
	})
}

func (s *Server) defaultReady(ctx context.Context) error {
	if s.pool == nil {
		return errNotReady("database pool missing")
	}
	if err := storage.PingBounded(ctx, s.pool); err != nil {
		return err
	}
	if err := storage.CheckUTCSession(ctx, s.pool); err != nil {
		return err
	}
	if s.migrationsDir == "" {
		return errNotReady("migrations dir missing")
	}
	migrator := &storage.Migrator{Pool: s.pool, Dir: s.migrationsDir}
	current, err := migrator.IsCurrent(ctx)
	if err != nil {
		return err
	}
	if !current {
		return errNotReady("migrations not current")
	}
	return nil
}

type readyError struct{ msg string }

func (e readyError) Error() string { return e.msg }

func errNotReady(msg string) error { return readyError{msg: msg} }

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now().UTC()
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("http panic recovered",
					"method", r.Method,
					"path", r.URL.Path,
					"duration_ms", time.Since(start).Milliseconds(),
					"panic", true,
					"stack_present", len(debug.Stack()) > 0,
				)
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"status": "error",
					"reason": "internal_error",
				})
			}
		}()

		rw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rw, r)
		s.logger.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rw.status,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(statusCode int) {
	w.status = statusCode
	w.ResponseWriter.WriteHeader(statusCode)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
