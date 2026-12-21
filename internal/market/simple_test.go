package market

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Offline tests for the REPLACEMENT simple REST backfill path
// (QTRS-P4-001/SIMPLE-REST/r1).
//
// Nothing here opens a socket or contacts a database: these are the checks
// that must happen BEFORE any dial, plus the pure arithmetic and the counter
// semantics.

func simpleTestConfig() *SimpleBackfillConfig {
	c := &SimpleBackfillConfig{ConfigVersion: "test"}
	c.Identity.Exchange = string(ExchangeBinance)
	c.Identity.MarketType = string(MarketTypeUSDMFutures)
	c.Identity.Symbol = ActiveSymbol()
	c.Identity.ContractType = string(ActiveContractType())
	c.Identity.Environment = string(EnvironmentProductionPublic)
	c.Streams.Trade1m, c.Streams.Mark1m, c.Streams.Funding, c.Streams.OpenInterest = true, true, true, true
	c.Aggregation.Timeframes = []string{"5m", "15m", "1h", "4h"}
	c.Aggregation.PersistAggregates = true
	c.Target.Host, c.Target.Port = "127.0.0.1", 5433
	c.Target.Database, c.Target.Role = "qtrs_p4_test_disposable_r2", "qtrs_p4_test_runner_r2"
	c.Limits.MaxDataRowsPerRun = 5000
	c.Limits.MaxAttempts, c.Limits.MaxRetries, c.Limits.MaxPages = 64, 8, 64
	c.Limits.KlineLimit, c.Limits.OpenInterestLimit, c.Limits.FundingLimit = 500, 500, 1000
	c.Limits.MinRequestSpacing = 0
	c.Limits.ConnectTimeout, c.Limits.StatementTimeout = 15*time.Second, 30*time.Second
	c.Limits.LockWaitTimeout, c.Limits.WholeRunTimeout = 10*time.Second, 15*time.Minute
	c.Limits.CleanupTimeout = 10 * time.Second
	c.OpenInterestPeriod = "5m"
	return c
}

func TestSimpleConfigRefusesUnusableValues(t *testing.T) {
	base := simpleTestConfig()
	if err := base.Validate(); err != nil {
		t.Fatalf("the baseline configuration must be valid: %v", err)
	}
	cases := map[string]func(*SimpleBackfillConfig){
		"zero row cap is not unlimited":  func(c *SimpleBackfillConfig) { c.Limits.MaxDataRowsPerRun = 0 },
		"negative row cap":               func(c *SimpleBackfillConfig) { c.Limits.MaxDataRowsPerRun = -1 },
		"zero attempts":                  func(c *SimpleBackfillConfig) { c.Limits.MaxAttempts = 0 },
		"negative retries":               func(c *SimpleBackfillConfig) { c.Limits.MaxRetries = -1 },
		"zero pages":                     func(c *SimpleBackfillConfig) { c.Limits.MaxPages = 0 },
		"zero whole run timeout":         func(c *SimpleBackfillConfig) { c.Limits.WholeRunTimeout = 0 },
		"zero statement timeout":         func(c *SimpleBackfillConfig) { c.Limits.StatementTimeout = 0 },
		"zero lock wait timeout":         func(c *SimpleBackfillConfig) { c.Limits.LockWaitTimeout = 0 },
		"zero cleanup timeout":           func(c *SimpleBackfillConfig) { c.Limits.CleanupTimeout = 0 },
		"zero connect timeout":           func(c *SimpleBackfillConfig) { c.Limits.ConnectTimeout = 0 },
		"negative spacing":               func(c *SimpleBackfillConfig) { c.Limits.MinRequestSpacing = -time.Second },
		"kline limit above the maximum":  func(c *SimpleBackfillConfig) { c.Limits.KlineLimit = 1501 },
		"oi limit above ITS own maximum": func(c *SimpleBackfillConfig) { c.Limits.OpenInterestLimit = 1000 },
		"funding limit above maximum":    func(c *SimpleBackfillConfig) { c.Limits.FundingLimit = 1001 },
		"wrong exchange":                 func(c *SimpleBackfillConfig) { c.Identity.Exchange = "bybit" },
		"wrong market type":              func(c *SimpleBackfillConfig) { c.Identity.MarketType = "coinm_futures" },
		"wrong contract type":            func(c *SimpleBackfillConfig) { c.Identity.ContractType = "CURRENT_QUARTER" },
		"wrong environment":              func(c *SimpleBackfillConfig) { c.Identity.Environment = "demo" },
		"symbol outside scope":           func(c *SimpleBackfillConfig) { c.Identity.Symbol = "ETHUSDT" },
		"every stream disabled": func(c *SimpleBackfillConfig) {
			c.Streams.Trade1m, c.Streams.Mark1m, c.Streams.Funding, c.Streams.OpenInterest = false, false, false, false
		},
		"1m listed as an aggregate":      func(c *SimpleBackfillConfig) { c.Aggregation.Timeframes = []string{"1m"} },
		"unknown timeframe":              func(c *SimpleBackfillConfig) { c.Aggregation.Timeframes = []string{"7m"} },
		"missing target host":            func(c *SimpleBackfillConfig) { c.Target.Host = "" },
		"missing target port":            func(c *SimpleBackfillConfig) { c.Target.Port = 0 },
		"missing target database":        func(c *SimpleBackfillConfig) { c.Target.Database = "" },
		"missing target role":            func(c *SimpleBackfillConfig) { c.Target.Role = "" },
		"a DSN in the host field":        func(c *SimpleBackfillConfig) { c.Target.Host = "postgres://u:p@h:5432/d" },
		"credentials smuggled in a host": func(c *SimpleBackfillConfig) { c.Target.Host = "user:secret@host" },
		"unknown open interest period":   func(c *SimpleBackfillConfig) { c.OpenInterestPeriod = "7m" },
		"missing config version":         func(c *SimpleBackfillConfig) { c.ConfigVersion = "" },
		"zero oi limit with oi enabled":  func(c *SimpleBackfillConfig) { c.Limits.OpenInterestLimit = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := simpleTestConfig()
			mutate(c)
			err := c.Validate()
			if err == nil {
				t.Fatalf("%s was accepted", name)
			}
			if !errors.Is(err, ErrSimpleConfigInvalid) {
				t.Fatalf("%s: error = %v, want ErrSimpleConfigInvalid", name, err)
			}
		})
	}
}

func TestSimpleConfigLoadHashesTheExactBytesItParsed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.yaml")
	body := []byte("config_version: \"x\"\nunknown_key: 1\n")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	// An unknown key is refused rather than silently ignored, and the hash of
	// the bytes that were parsed is still reported as provenance.
	_, digest, err := LoadSimpleBackfillConfig(path)
	if err == nil {
		t.Fatal("an unknown configuration key must be refused")
	}
	if len(digest) != 64 {
		t.Fatalf("hash = %q, want the sha256 of the exact bytes read", digest)
	}
}

func TestSimplePlanIsPureOfflineArithmetic(t *testing.T) {
	cfg := simpleTestConfig()
	w := FixedWindow{
		Start:        time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
		EndExclusive: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
	}
	eng, err := NewSimpleBackfill(cfg, w, func() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	p := eng.Plan()
	if p.Trade1m != 1440 || p.Mark1m != 1440 || p.OpenInterestMax != 288 {
		t.Fatalf("native counts = %+v", p)
	}
	if p.CandleAggregates != 828 || p.OIAggregates != 414 {
		t.Fatalf("aggregate counts = %+v", p)
	}
	if p.LogicalRowsMax != 4410 {
		t.Fatalf("logical upper bound = %d, want 4410", p.LogicalRowsMax)
	}
	if p.SeriesIdentities != 10 || p.WatermarksUpTo != 12 {
		t.Fatalf("identities=%d watermarks=%d, want 10 and 12", p.SeriesIdentities, p.WatermarksUpTo)
	}
	if !strings.Contains(p.Funding, "UNKNOWN") {
		t.Fatalf("funding must stay UNKNOWN in the plan, got %q", p.Funding)
	}
	if !strings.Contains(p.CoverageDisclaimer, "NOT guaranteed") {
		t.Fatalf("the plan must not promise coverage: %q", p.CoverageDisclaimer)
	}
	// No client was ever attached, so the plan provably performed no fetch.
	if eng.HTTPUsage().Attempts != 0 {
		t.Fatal("the offline plan charged an HTTP attempt")
	}
}

func TestSimpleWindowMustBeAlignedElapsedAndWithinTheMaximum(t *testing.T) {
	cfg := simpleTestConfig()
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	nowf := func() time.Time { return now }
	cases := map[string]FixedWindow{
		"not 4h aligned": {Start: time.Date(2026, 12, 9, 0, 1, 0, 0, time.UTC),
			EndExclusive: time.Date(2026, 12, 10, 0, 1, 0, 0, time.UTC)},
		"longer than one day": {Start: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
			EndExclusive: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)},
		"not yet elapsed": {Start: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
			EndExclusive: time.Date(2099, 1, 2, 0, 0, 0, 0, time.UTC)},
		"inverted": {Start: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			EndExclusive: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)},
	}
	for name, w := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewSimpleBackfill(cfg, w, nowf); err == nil {
				t.Fatalf("%s was accepted", name)
			}
		})
	}
}

func TestSimpleRowCapCountsEachRecordOnceAndSeparatesMetadata(t *testing.T) {
	c := SimpleRowCount{NewRecords: 10, Corrections: 3, Duplicates: 5}
	c.IdentityRows, c.AuditRows, c.CheckpointRows = 1, 2, 2
	c.GapRows, c.GapResolutions, c.CorrectionAudit = 4, 1, 3
	if c.Capped() != 13 {
		t.Fatalf("capped = %d, want 13 (10 new + 3 revisions, duplicates count 0)", c.Capped())
	}
	if c.MetadataTotal() != 13 {
		t.Fatalf("metadata total = %d, want 13 reported separately", c.MetadataTotal())
	}
	// A correction is ONE row, never two: the revision is not also counted as
	// a new record.
	if c.NewRecords+c.Corrections != c.Capped() {
		t.Fatal("corrections are being double counted")
	}
}

func TestSimpleLimitsReportIsExplicitAboutWhatIsNotCapped(t *testing.T) {
	cfg := simpleTestConfig()
	w := FixedWindow{
		Start:        time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
		EndExclusive: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
	}
	eng, err := NewSimpleBackfill(cfg, w, func() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	lim := eng.LimitsInForce()
	for _, key := range []string{"cross_run_quota", "byte_wal_cloud_quotas", "metadata_rows", "row_cap_counts"} {
		v, ok := lim[key].(string)
		if !ok || v == "" {
			t.Fatalf("%s is not stated in the limits report", key)
		}
	}
	if !strings.Contains(lim["cross_run_quota"].(string), "NONE") {
		t.Fatal("the report must state that there is no cross-run quota")
	}
	if lim["per_run_only"] != true {
		t.Fatal("limits must be declared per-run")
	}
}

func TestSimpleAttemptsAreChargedBeforeEveryAttemptIncludingRetries(t *testing.T) {
	cfg := simpleTestConfig()
	cfg.Limits.MaxAttempts = 3
	cfg.Limits.MaxRetries = 1
	w := FixedWindow{
		Start:        time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
		EndExclusive: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
	}
	eng, err := NewSimpleBackfill(cfg, w, func() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.chargeAttempt(PathKlines, 500, false); err != nil {
		t.Fatal(err)
	}
	if err := eng.chargeAttempt(PathKlines, 500, true); err != nil {
		t.Fatal(err)
	}
	// The retry cap is spent even though the attempt cap is not.
	if err := eng.chargeAttempt(PathKlines, 500, true); !errors.Is(err, ErrAttemptCapExceeded) {
		t.Fatalf("second retry error = %v, want ErrAttemptCapExceeded", err)
	}
	if err := eng.chargeAttempt(PathKlines, 500, false); err != nil {
		t.Fatal(err)
	}
	// The attempt cap now stops everything.
	if err := eng.chargeAttempt(PathKlines, 500, false); !errors.Is(err, ErrAttemptCapExceeded) {
		t.Fatalf("fourth attempt error = %v, want ErrAttemptCapExceeded", err)
	}
	u := eng.HTTPUsage()
	if u.Attempts != 3 || u.Retries != 1 {
		t.Fatalf("usage = %+v, want 3 attempts and 1 retry", u)
	}
	// The kline endpoint's tier table is UNVERIFIED, so every attempt is
	// pre-charged at the HIGHEST tier (10), never at the optimistic 500-row
	// tier. The figure is a model weight, not a measured venue cost.
	if u.ModelWeight != 30 {
		t.Fatalf("model weight = %d, want 30 (three attempts pre-charged at the worst-case tier)", u.ModelWeight)
	}
	if !strings.Contains(u.Note, "NOT a measured venue cost") {
		t.Fatalf("usage note must not present the model weight as a real cost: %q", u.Note)
	}
}

func TestSimpleRetryAfterIsWaitedInFullOrStops(t *testing.T) {
	cfg := simpleTestConfig()
	w := FixedWindow{
		Start:        time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
		EndExclusive: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
	}
	eng, err := NewSimpleBackfill(cfg, w, func() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	pc := NewPublicClient()
	eng.SetClient(pc)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	eng.Instrument(ctx)

	// A hint that fits is waited in FULL, never shortened.
	got, err := pc.RetryDelay(PathKlines, 500*time.Millisecond, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if got != 500*time.Millisecond {
		t.Fatalf("wait = %s, want the full server hint of 500ms", got)
	}
	// A hint longer than the remaining run time stops the run instead.
	if _, err := pc.RetryDelay(PathKlines, time.Hour, time.Second); err == nil {
		t.Fatal("a hint beyond the deadline must stop the run, not be truncated")
	}
}

func TestPrevalidateSimpleTargetRefusesAnythingButTheAllowlistedIdentity(t *testing.T) {
	cfg := simpleTestConfig()
	const canaryUser, canaryPass, canaryHost = "canaryrole", "s3cr3tCANARY", "canary.example.invalid"
	cases := map[string]string{
		"different host":     "postgres://" + canaryUser + ":" + canaryPass + "@" + canaryHost + ":5433/qtrs_p4_test_disposable_r2",
		"different port":     "postgres://qtrs_p4_test_runner_r2:" + canaryPass + "@127.0.0.1:5432/qtrs_p4_test_disposable_r2",
		"different database": "postgres://qtrs_p4_test_runner_r2:" + canaryPass + "@127.0.0.1:5433/other_db",
		"different role":     "postgres://other_role:" + canaryPass + "@127.0.0.1:5433/qtrs_p4_test_disposable_r2",
		"no explicit port":   "postgres://qtrs_p4_test_runner_r2:" + canaryPass + "@127.0.0.1/qtrs_p4_test_disposable_r2",
		"not a DSN":          "this is not a dsn at all",
	}
	for name, dsn := range cases {
		t.Run(name, func(t *testing.T) {
			_, effective, err := PrevalidateSimpleTarget(dsn, cfg)
			if err == nil {
				t.Fatalf("%s was accepted", name)
			}
			if effective != "" {
				t.Fatal("a refused target must not yield a connection string")
			}
			msg := err.Error()
			for _, secret := range []string{canaryPass, canaryUser, canaryHost, "postgres://"} {
				if strings.Contains(msg, secret) {
					t.Fatalf("the refusal echoed %q: %q", secret, msg)
				}
			}
		})
	}

	// The exact allowlisted identity is accepted, with no host synthesis.
	ok := "postgres://qtrs_p4_test_runner_r2:pw@127.0.0.1:5433/qtrs_p4_test_disposable_r2?sslmode=disable"
	facts, effective, err := PrevalidateSimpleTarget(ok, cfg)
	if err != nil {
		t.Fatalf("the allowlisted identity was refused: %v", err)
	}
	if !facts.MatchesAllowlist || effective == "" {
		t.Fatalf("facts = %+v", facts)
	}
}

func TestPrevalidateSimpleTargetRefusesNeonPoolerAndInsecureTLS(t *testing.T) {
	cfg := simpleTestConfig()
	cfg.Target.Host = "ep-example-123456.us-east-2.aws.neon.tech"
	cfg.Target.Port = 5432
	cfg.Target.Database, cfg.Target.Role = "neondb", "neondb_owner"
	cfg.Target.RequireNeonDirectTLS = true

	pooler := "postgres://neondb_owner:pw@ep-example-123456-pooler.us-east-2.aws.neon.tech:5432/neondb?sslmode=verify-full"
	if _, _, err := PrevalidateSimpleTarget(pooler, cfg); err == nil {
		t.Fatal("a pooler endpoint must be refused")
	}

	insecure := "postgres://neondb_owner:pw@ep-example-123456.us-east-2.aws.neon.tech:5432/neondb?sslmode=disable"
	if _, _, err := PrevalidateSimpleTarget(insecure, cfg); err == nil {
		t.Fatal("an insecure TLS mode must be refused")
	}

	// A weaker-but-not-insecure mode is STRENGTHENED to verify-full on the
	// connection; nothing on disk is rewritten.
	weaker := "postgres://neondb_owner:pw@ep-example-123456.us-east-2.aws.neon.tech:5432/neondb?sslmode=require"
	facts, effective, err := PrevalidateSimpleTarget(weaker, cfg)
	if err != nil {
		t.Fatalf("a verifiable Neon direct endpoint was refused: %v", err)
	}
	if !facts.TLSVerifyFull || !facts.HostnameVerified || !facts.IsNeonDirect {
		t.Fatalf("facts = %+v", facts)
	}
	if !strings.Contains(effective, "sslmode=verify-full") || strings.Contains(effective, "sslmode=require") {
		t.Fatalf("effective DSN did not enforce verify-full")
	}
}

func TestLoopbackVenueClientRefusesAnyNonLoopbackBase(t *testing.T) {
	for _, base := range []string{
		"https://fapi.binance.com", "http://example.invalid", "http://10.0.0.1:8080", "http://169.254.169.254",
	} {
		if _, err := NewLoopbackVenueClient(base); err == nil {
			t.Fatalf("%s was accepted as a venue stub", base)
		}
	}
	if _, err := NewLoopbackVenueClient("http://127.0.0.1:1/"); err != nil {
		t.Fatalf("a loopback stub was refused: %v", err)
	}
}

func TestLostCommitAckIsClassifiedUnknownNotFailed(t *testing.T) {
	unknown := []error{
		context.DeadlineExceeded,
		context.Canceled,
		errors.New("write tcp 127.0.0.1:5433: connection reset by peer"),
		errors.New("unexpected EOF"),
		errors.New("conn closed"),
		&net.OpError{Op: "write", Err: errors.New("broken pipe")},
	}
	for _, err := range unknown {
		if !isLostAckError(err) {
			t.Fatalf("%v must be classified as an UNKNOWN commit outcome", err)
		}
	}
	// Review round r2 (SRT-07): a PROVEN failure is an explicit PostgreSQL
	// rejection, identified by its TYPE with errors.As, never by matching
	// message text. An opaque message is classified UNKNOWN, conservatively.
	known := []error{
		&pgconn.PgError{Code: "23505", Message: "duplicate key value violates unique constraint"},
		&pgconn.PgError{Code: "42501", Message: "permission denied for table market_trade_candles"},
		nil,
	}
	for _, err := range known {
		if isLostAckError(err) {
			t.Fatalf("%v must NOT be classified as an unknown commit outcome", err)
		}
	}
}

func TestCoverageClassificationNeverClaimsCompleteWithoutEvidence(t *testing.T) {
	// Funding has no expected count, so it can never be called COMPLETE.
	if got := coverageOf(0, 3, 0, false, false); got != "UNKNOWN" {
		t.Fatalf("funding coverage = %q, want UNKNOWN", got)
	}
	if got := coverageOf(1440, 1440, 0, false, false); got != "COMPLETE" {
		t.Fatalf("full coverage = %q", got)
	}
	if got := coverageOf(1440, 1200, 240, false, false); got != "PARTIAL" {
		t.Fatalf("partial coverage = %q", got)
	}
	if got := coverageOf(288, 0, 288, true, false); got != "UNAVAILABLE" {
		t.Fatalf("refused coverage = %q", got)
	}
	if got := coverageOf(1440, 100, 1340, false, true); got != "UNKNOWN" {
		t.Fatalf("truncated coverage = %q", got)
	}
}

func TestRerunContractIsDocumentedInCode(t *testing.T) {
	for _, needle := range []string{
		"SAME command", "no replay mode", "NO-OP", "append-only", "max(existing",
		"never moves", "earlier commits are kept", "UNKNOWN",
	} {
		if !strings.Contains(RerunContract, needle) {
			t.Fatalf("the rerun contract does not state %q", needle)
		}
	}
}
