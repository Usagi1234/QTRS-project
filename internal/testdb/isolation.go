// Package testdb provides the shared disposable-target isolation guard used by
// configuration checks, migrate --test-db, Makefile integration entry points,
// and storage/intel/HTTP test helpers.
package testdb

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// ApprovedIdentityEnv names the explicit disposable-target approval.
	// Format: host:port/database/user (loopback hosts normalized to 127.0.0.1).
	ApprovedIdentityEnv = "QTRS_TEST_DB_APPROVED_IDENTITY"

	// MarkerSchema is the provisioning-owned schema outside application DDL.
	MarkerSchema = "qtrs_isolation"
	// MarkerTable is the singleton disposable-authorization marker table.
	MarkerTable = "disposable_marker"
	// MarkerVersion is the required marker_version value.
	MarkerVersion = "qtrs-disposable-v1"

	// AdvisoryLockKey serializes destructive test/migration work on one DB.
	// Stable across packages and processes; not derived from session GUCs.
	AdvisoryLockKey int64 = 0x5154525350320002
)

// Identity is an explicit approved disposable PostgreSQL target.
type Identity struct {
	Host     string
	Port     string
	Database string
	User     string
}

// ParseIdentity parses host:port/database/user.
func ParseIdentity(raw string) (Identity, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Identity{}, fmt.Errorf("%s is not set", ApprovedIdentityEnv)
	}
	slash := strings.IndexByte(trimmed, '/')
	if slash <= 0 || slash == len(trimmed)-1 {
		return Identity{}, fmt.Errorf("%s must be host:port/database/user", ApprovedIdentityEnv)
	}
	hostPort := trimmed[:slash]
	rest := trimmed[slash+1:]
	db, user, ok := strings.Cut(rest, "/")
	if !ok || strings.TrimSpace(db) == "" || strings.TrimSpace(user) == "" || strings.Contains(user, "/") {
		return Identity{}, fmt.Errorf("%s must be host:port/database/user", ApprovedIdentityEnv)
	}
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return Identity{}, fmt.Errorf("%s must be host:port/database/user", ApprovedIdentityEnv)
	}
	if strings.TrimSpace(host) == "" || strings.TrimSpace(port) == "" {
		return Identity{}, fmt.Errorf("%s must be host:port/database/user", ApprovedIdentityEnv)
	}
	return Identity{
		Host:     normalizeHost(host),
		Port:     strings.TrimSpace(port),
		Database: strings.TrimSpace(db),
		User:     strings.TrimSpace(user),
	}, nil
}

func (id Identity) String() string {
	return fmt.Sprintf("%s:%s/%s/%s", id.Host, id.Port, id.Database, id.User)
}

// Equal reports normalized identity equality.
func (id Identity) Equal(other Identity) bool {
	return id.Host == other.Host && id.Port == other.Port &&
		strings.EqualFold(id.Database, other.Database) && id.User == other.User
}

// DSNTarget is a parsed PostgreSQL DSN identity used for non-mutating checks.
type DSNTarget struct {
	Host     string
	Port     string
	Database string
	User     string
}

// ParseDSNTarget parses a PostgreSQL URL or keyword/DSN into a normalized target.
// Rejects multi-host / TLS-fallback DSNs (len(Fallbacks)>0), any TLSConfig, and
// unix-socket hosts. Disposable targets must use sslmode=disable over TCP.
func ParseDSNTarget(dsn string) (DSNTarget, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return DSNTarget{}, fmt.Errorf("database DSN is empty")
	}
	cfg, err := pgx.ParseConfig(trimmed)
	if err != nil {
		return DSNTarget{}, fmt.Errorf("malformed database DSN")
	}
	if len(cfg.Fallbacks) > 0 {
		return DSNTarget{}, fmt.Errorf("database DSN rejects fallback/multi-host targets")
	}
	if cfg.TLSConfig != nil {
		return DSNTarget{}, fmt.Errorf("database DSN requires sslmode=disable (no TLS config)")
	}
	host := strings.TrimSpace(cfg.Host)
	if host == "" {
		return DSNTarget{}, fmt.Errorf("malformed database DSN: missing host")
	}
	if strings.HasPrefix(host, "/") {
		return DSNTarget{}, fmt.Errorf("database DSN rejects unix-socket hosts")
	}
	port := ""
	if cfg.Port != 0 {
		port = fmt.Sprintf("%d", cfg.Port)
	}
	dbName := strings.TrimSpace(cfg.Database)
	if dbName == "" {
		return DSNTarget{}, fmt.Errorf("malformed database DSN: missing database name")
	}
	if port == "" || port == "0" {
		port = "5432"
	}
	return DSNTarget{
		Host:     normalizeHost(host),
		Port:     port,
		Database: dbName,
		User:     strings.TrimSpace(cfg.User),
	}, nil
}

func (t DSNTarget) AsIdentity() Identity {
	return Identity{Host: t.Host, Port: t.Port, Database: t.Database, User: t.User}
}

func (t DSNTarget) SameTarget(other DSNTarget) bool {
	return t.Host == other.Host && t.Port == other.Port && strings.EqualFold(t.Database, other.Database)
}

// Config holds the DSN pair plus explicit disposable-target approval.
type Config struct {
	DatabaseURL      string
	TestDatabaseURL  string
	ApprovedIdentity string
}

// FromEnv loads isolation inputs from the process environment.
func FromEnv() Config {
	return Config{
		DatabaseURL:      os.Getenv("DATABASE_URL"),
		TestDatabaseURL:  os.Getenv("TEST_DATABASE_URL"),
		ApprovedIdentity: os.Getenv(ApprovedIdentityEnv),
	}
}

// IsReservedDatabaseName rejects maintenance and template database names.
func IsReservedDatabaseName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "postgres", "template0", "template1":
		return true
	default:
		return false
	}
}

// ProveNonMutating rejects unsafe or unapproved targets without connecting.
// Matching environment identity is a necessary filter only; it is never write
// authorization by itself (see AuthorizeConnected + marker checks).
func ProveNonMutating(cfg Config) error {
	if strings.TrimSpace(cfg.TestDatabaseURL) == "" {
		return fmt.Errorf("TEST_DATABASE_URL is not set")
	}
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return fmt.Errorf("DATABASE_URL is not set; development target required to prove separation")
	}
	approved, err := ParseIdentity(cfg.ApprovedIdentity)
	if err != nil {
		return err
	}
	testTarget, err := ParseDSNTarget(cfg.TestDatabaseURL)
	if err != nil {
		return fmt.Errorf("TEST_DATABASE_URL: %w", err)
	}
	devTarget, err := ParseDSNTarget(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("DATABASE_URL: %w", err)
	}
	if IsReservedDatabaseName(testTarget.Database) {
		return fmt.Errorf("TEST_DATABASE_URL rejects reserved database name %q", testTarget.Database)
	}
	if IsReservedDatabaseName(approved.Database) {
		return fmt.Errorf("%s rejects reserved database name %q", ApprovedIdentityEnv, approved.Database)
	}
	if testTarget.SameTarget(devTarget) || strings.EqualFold(testTarget.Database, devTarget.Database) {
		return fmt.Errorf("TEST_DATABASE_URL must not target the development database %q", devTarget.Database)
	}
	if strings.EqualFold(testTarget.Database, "qtrs_dev") {
		return fmt.Errorf("TEST_DATABASE_URL must not target the development database")
	}
	if looksProductionName(testTarget.Database) {
		return fmt.Errorf("TEST_DATABASE_URL rejects production-like database name %q", testTarget.Database)
	}
	if !testTarget.AsIdentity().Equal(approved) {
		return fmt.Errorf("TEST_DATABASE_URL does not match %s approved disposable identity", ApprovedIdentityEnv)
	}
	return nil
}

func looksProductionName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case n == "prod", n == "production", n == "qtrs_prod", n == "qtrs_production":
		return true
	case strings.HasSuffix(n, "_prod"), strings.HasSuffix(n, "_production"):
		return true
	case strings.Contains(n, "production"):
		return true
	default:
		return false
	}
}

// ConnectedIdentity is the live database/user after connect (endpoint is separate).
type ConnectedIdentity struct {
	Database string
	User     string
}

// ReadConnectedIdentity queries the live connection for database/user.
// inet_server_* may appear in diagnostics elsewhere but never authorizes endpoint.
func ReadConnectedIdentity(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (ConnectedIdentity, error) {
	var dbName, userName string
	err := q.QueryRow(ctx, `SELECT current_database(), current_user`).Scan(&dbName, &userName)
	if err != nil {
		return ConnectedIdentity{}, fmt.Errorf("connected identity query failed: %w", err)
	}
	return ConnectedIdentity{
		Database: strings.TrimSpace(dbName),
		User:     strings.TrimSpace(userName),
	}, nil
}

// assertTCPRemoteAddr requires a TCP peer equal to the approved host:port.
// No DSN host/port fallback: missing/non-TCP addresses fail closed.
func assertTCPRemoteAddr(addr net.Addr, approved Identity) error {
	if addr == nil {
		return fmt.Errorf("live TCP RemoteAddr missing; refusing authorization")
	}
	network := strings.ToLower(addr.Network())
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return fmt.Errorf("live RemoteAddr network %q is not TCP; refusing authorization", addr.Network())
	}
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp == nil {
		return fmt.Errorf("live RemoteAddr is not *net.TCPAddr; refusing authorization")
	}
	host := normalizeHost(tcp.IP.String())
	port := fmt.Sprintf("%d", tcp.Port)
	if host != approved.Host || port != approved.Port {
		return fmt.Errorf("live TCP endpoint %s:%s does not match approved %s:%s", host, port, approved.Host, approved.Port)
	}
	return nil
}

// verifyLiveTCPRemoteAddr reads conn.PgConn().Conn().RemoteAddr() and compares
// to the approved endpoint. Nil PgConn/Conn/addr fails closed (no DSN fallback).
func verifyLiveTCPRemoteAddr(conn *pgx.Conn, approved Identity) error {
	if conn == nil {
		return fmt.Errorf("nil pgx connection; refusing authorization")
	}
	pgConn := conn.PgConn()
	if pgConn == nil {
		return fmt.Errorf("nil PgConn; refusing authorization")
	}
	netConn := pgConn.Conn()
	if netConn == nil {
		return fmt.Errorf("nil net.Conn; refusing authorization")
	}
	return assertTCPRemoteAddr(netConn.RemoteAddr(), approved)
}

// VerifyConnected compares live database/user with the approved disposable identity.
// Endpoint authorization is performed separately via verifyLiveTCPRemoteAddr.
func VerifyConnected(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, approved Identity) error {
	got, err := ReadConnectedIdentity(ctx, q)
	if err != nil {
		return err
	}
	if IsReservedDatabaseName(got.Database) {
		return fmt.Errorf("connected database %q is reserved", got.Database)
	}
	if !strings.EqualFold(got.Database, approved.Database) {
		return fmt.Errorf("connected database %q does not match approved %q", got.Database, approved.Database)
	}
	if got.User != approved.User {
		return fmt.Errorf("connected role %q does not match approved %q", got.User, approved.User)
	}
	return nil
}

// AuthorizeConnected enforces database-side disposable authorization.
// Environment identity alone is insufficient: reserved/template databases, missing
// or untrusted markers, and runner-owned/writable markers all fail closed.
// Live TCP RemoteAddr must match the approved endpoint; dsnFallback is retained for
// call-site compatibility and must not authorize host/port.
func AuthorizeConnected(ctx context.Context, conn *pgx.Conn, approved Identity, dsnFallback DSNTarget) error {
	_ = dsnFallback // intentionally unused for endpoint authorization (no DSN tautology)
	if err := verifyLiveTCPRemoteAddr(conn, approved); err != nil {
		// inet_server_* is intentionally not consulted for authorization (diagnostic-only residual).
		return err
	}
	if err := VerifyConnected(ctx, conn, approved); err != nil {
		return err
	}

	var isTemplate bool
	if err := conn.QueryRow(ctx, `
SELECT d.datistemplate
FROM pg_catalog.pg_database d
WHERE d.datname = current_database()
`).Scan(&isTemplate); err != nil {
		return fmt.Errorf("template flag query failed: %w", err)
	}
	if isTemplate {
		return fmt.Errorf("connected database is a template database")
	}

	var (
		markerDB    string
		markerRole  string
		markerVer   string
		schemaOwner string
		tableOwner  string
		canInsert   bool
		canUpdate   bool
		canDelete   bool
		canTruncate bool
	)
	err := conn.QueryRow(ctx, `
SELECT
  m.database_name::text,
  m.approved_role::text,
  m.marker_version::text,
  pg_catalog.pg_get_userbyid(ns.nspowner)::text,
  pg_catalog.pg_get_userbyid(c.relowner)::text,
  pg_catalog.has_table_privilege(current_user, 'qtrs_isolation.disposable_marker', 'INSERT'),
  pg_catalog.has_table_privilege(current_user, 'qtrs_isolation.disposable_marker', 'UPDATE'),
  pg_catalog.has_table_privilege(current_user, 'qtrs_isolation.disposable_marker', 'DELETE'),
  pg_catalog.has_table_privilege(current_user, 'qtrs_isolation.disposable_marker', 'TRUNCATE')
FROM qtrs_isolation.disposable_marker m
CROSS JOIN pg_catalog.pg_namespace ns
JOIN pg_catalog.pg_class c
  ON c.relnamespace = ns.oid AND c.relname = 'disposable_marker'
WHERE ns.nspname = 'qtrs_isolation'
  AND m.singleton
`).Scan(
		&markerDB, &markerRole, &markerVer,
		&schemaOwner, &tableOwner,
		&canInsert, &canUpdate, &canDelete, &canTruncate,
	)
	if err != nil {
		return fmt.Errorf("trusted disposable marker missing or inaccessible: %w", err)
	}
	if markerVer != MarkerVersion {
		return fmt.Errorf("trusted disposable marker version %q rejected", markerVer)
	}
	if !strings.EqualFold(markerDB, approved.Database) {
		return fmt.Errorf("trusted disposable marker database %q does not match approved %q", markerDB, approved.Database)
	}
	if markerRole != approved.User {
		return fmt.Errorf("trusted disposable marker role %q does not match approved %q", markerRole, approved.User)
	}
	var currentUser string
	if err := conn.QueryRow(ctx, `SELECT current_user`).Scan(&currentUser); err != nil {
		return fmt.Errorf("current_user query failed: %w", err)
	}
	if schemaOwner == currentUser || tableOwner == currentUser {
		return fmt.Errorf("trusted disposable marker must not be owned by the runner role %q", currentUser)
	}
	if canInsert || canUpdate || canDelete || canTruncate {
		return fmt.Errorf("runner role %q must not hold write privileges on the trusted disposable marker", currentUser)
	}

	var isSuper, createDB, createRole bool
	if err := conn.QueryRow(ctx, `
SELECT r.rolsuper, r.rolcreatedb, r.rolcreaterole
FROM pg_catalog.pg_roles r
WHERE r.rolname = current_user
`).Scan(&isSuper, &createDB, &createRole); err != nil {
		return fmt.Errorf("role privilege query failed: %w", err)
	}
	if isSuper || createDB || createRole {
		return fmt.Errorf("runner role %q must not hold superuser/CREATEDB/CREATEROLE", currentUser)
	}
	return nil
}

// Session holds an authorized pool plus a dedicated advisory-lock connection.
type Session struct {
	Pool     *pgxpool.Pool
	Approved Identity
	Fallback DSNTarget
	lockConn *pgx.Conn
}

// Close releases the advisory lock and closes pool/lock connections.
func (s *Session) Close() {
	if s == nil {
		return
	}
	if s.lockConn != nil {
		_, _ = s.lockConn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, AdvisoryLockKey)
		_ = s.lockConn.Close(context.Background())
		s.lockConn = nil
	}
	if s.Pool != nil {
		s.Pool.Close()
		s.Pool = nil
	}
}

// OpenIsolatedSession proves non-mutating isolation, opens a pool, authorizes the
// connected target with the provisioning-owned marker, then acquires the shared
// database-scoped advisory lock on a dedicated connection before returning.
func OpenIsolatedSession(ctx context.Context, cfg Config) (*Session, error) {
	if err := ProveNonMutating(cfg); err != nil {
		return nil, err
	}
	approved, err := ParseIdentity(cfg.ApprovedIdentity)
	if err != nil {
		return nil, err
	}
	testTarget, err := ParseDSNTarget(cfg.TestDatabaseURL)
	if err != nil {
		return nil, err
	}
	poolCfg, err := pgxpool.ParseConfig(cfg.TestDatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("TEST_DATABASE_URL: malformed pool config")
	}
	poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if err := AuthorizeConnected(ctx, conn, approved, testTarget); err != nil {
			return err
		}
		_, err := conn.Exec(ctx, "SET TIME ZONE 'UTC'")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if err := AuthorizeConnected(ctx, conn.Conn(), approved, testTarget); err != nil {
		conn.Release()
		pool.Close()
		return nil, err
	}
	conn.Release()

	lockConn, err := pgx.Connect(ctx, cfg.TestDatabaseURL)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("advisory lock connection failed: %w", err)
	}
	if err := AuthorizeConnected(ctx, lockConn, approved, testTarget); err != nil {
		_ = lockConn.Close(ctx)
		pool.Close()
		return nil, err
	}
	var locked bool
	if err := lockConn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, AdvisoryLockKey).Scan(&locked); err != nil {
		_ = lockConn.Close(ctx)
		pool.Close()
		return nil, fmt.Errorf("advisory lock acquire failed: %w", err)
	}
	if !locked {
		_ = lockConn.Close(ctx)
		pool.Close()
		return nil, fmt.Errorf("advisory lock busy; refusing unprotected mutation of disposable database")
	}
	return &Session{Pool: pool, Approved: approved, Fallback: testTarget, lockConn: lockConn}, nil
}

// MustOpenIsolatedSessionForTest skips when configuration is incomplete; fatals on
// unsafe configuration or authorization failure.
func MustOpenIsolatedSessionForTest(tb interface {
	Helper()
	Fatalf(string, ...any)
	Skip(args ...any)
	Cleanup(func())
}, timeout time.Duration) (context.Context, *Session) {
	tb.Helper()
	cfg := FromEnv()
	if strings.TrimSpace(cfg.TestDatabaseURL) == "" ||
		strings.TrimSpace(cfg.DatabaseURL) == "" ||
		strings.TrimSpace(cfg.ApprovedIdentity) == "" {
		tb.Skip("integration isolation incomplete: require DATABASE_URL, TEST_DATABASE_URL, and " + ApprovedIdentityEnv)
	}
	if err := ProveNonMutating(cfg); err != nil {
		tb.Fatalf("test database isolation: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	session, err := OpenIsolatedSession(ctx, cfg)
	if err != nil {
		cancel()
		tb.Fatalf("isolated session: %v", err)
	}
	tb.Cleanup(func() {
		session.Close()
		cancel()
	})
	return ctx, session
}

// MustOpenIsolatedPoolForTest preserves the prior helper shape for call sites that
// still expect (ctx, cancel, pool). Prefer MustOpenIsolatedSessionForTest.
func MustOpenIsolatedPoolForTest(tb interface {
	Helper()
	Fatalf(string, ...any)
	Skip(args ...any)
	Cleanup(func())
}, timeout time.Duration) (context.Context, context.CancelFunc, *pgxpool.Pool) {
	tb.Helper()
	ctx, session := MustOpenIsolatedSessionForTest(tb, timeout)
	cancel := func() {}
	return ctx, cancel, session.Pool
}

// Reauthorize acquires a connection and re-runs AuthorizeConnected.
func Reauthorize(ctx context.Context, pool *pgxpool.Pool, approved Identity, dsnFallback DSNTarget) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	return AuthorizeConnected(ctx, conn.Conn(), approved, dsnFallback)
}

// TruncateIntelTables runs TRUNCATE only after re-verifying disposable authorization.
func TruncateIntelTables(ctx context.Context, pool *pgxpool.Pool, approved Identity, dsnFallback DSNTarget) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if err := AuthorizeConnected(ctx, conn.Conn(), approved, dsnFallback); err != nil {
		return fmt.Errorf("refusing TRUNCATE: %w", err)
	}
	_, err = conn.Exec(ctx, `
TRUNCATE openbot_intel_item_report_links, openbot_intel_items, openbot_intel_reports, openbot_intel_raw_reports
RESTART IDENTITY CASCADE`)
	return err
}

func normalizeHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	switch h {
	case "localhost", "127.0.0.1", "::1", "0:0:0:0:0:0:0:1":
		return "127.0.0.1"
	default:
		return h
	}
}
