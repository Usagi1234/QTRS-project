package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"qtrs/internal/testdb"
)

// Acceptance tests for the REPLACEMENT command, driven through the ACTUAL
// compiled binary (subtask QTRS-P4-001/SIMPLE-REST/r1).
//
// The venue is a LOOPBACK stub, so no public, Demo or external network call
// happens. The write target is the approved LOCAL disposable database only;
// Neon is never contacted, no migration is applied and no DDL is issued. Each
// test removes exactly the rows of its own synthetic window.

// cliSimpleWindow is a long-past 4h window that no approved backfill will ever
// cover, so these rows can only ever come from this test.
const (
	cliFromUTC = "1998-04-13T00:00:00Z"
	cliToUTC   = "1998-04-13T04:00:00Z"
)

// venueStub serves Binance-shaped public payloads on loopback.
func venueStub(t *testing.T, bars int, oiEvery time.Duration, fundingEvents int) *httptest.Server {
	t.Helper()
	from, err := time.Parse(time.RFC3339, cliFromUTC)
	if err != nil {
		t.Fatal(err)
	}
	to, _ := time.Parse(time.RFC3339, cliToUTC)

	klines := func(w http.ResponseWriter, r *http.Request, mark bool) {
		startMs, endMs := msParam(r, "startTime"), msParam(r, "endTime")
		var rows [][]any
		for i := 0; i < bars; i++ {
			open := from.Add(time.Duration(i) * time.Minute)
			if open.UnixMilli() < startMs || open.UnixMilli() > endMs {
				continue
			}
			px := 60000 + i
			if mark {
				px = 60100 + i
			}
			rows = append(rows, []any{
				open.UnixMilli(),
				fmt.Sprintf("%d.10", px), fmt.Sprintf("%d.90", px),
				fmt.Sprintf("%d.00", px), fmt.Sprintf("%d.50", px),
				"0.001", open.Add(time.Minute).UnixMilli() - 1,
				"60.0", 7, "0.0005", "30.0", "0",
			})
		}
		writeJSON(w, rows)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/fapi/v1/klines", func(w http.ResponseWriter, r *http.Request) { klines(w, r, false) })
	mux.HandleFunc("/fapi/v1/markPriceKlines", func(w http.ResponseWriter, r *http.Request) { klines(w, r, true) })
	mux.HandleFunc("/fapi/v1/fundingRate", func(w http.ResponseWriter, r *http.Request) {
		type ev struct {
			Symbol      string `json:"symbol"`
			FundingTime int64  `json:"fundingTime"`
			FundingRate string `json:"fundingRate"`
			MarkPrice   string `json:"markPrice"`
		}
		out := []ev{}
		for i := 0; i < fundingEvents; i++ {
			at := from.Add(time.Duration(i+1) * time.Hour)
			if !at.Before(to) {
				break
			}
			out = append(out, ev{"XAUUSDT", at.UnixMilli(), "0.00010000", "60000.50"})
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("/futures/data/openInterestHist", func(w http.ResponseWriter, r *http.Request) {
		startMs, endMs := msParam(r, "startTime"), msParam(r, "endTime")
		type obs struct {
			Symbol               string `json:"symbol"`
			SumOpenInterest      string `json:"sumOpenInterest"`
			SumOpenInterestValue string `json:"sumOpenInterestValue"`
			Timestamp            int64  `json:"timestamp"`
		}
		out := []obs{}
		i := 0
		for at := from; at.Before(to); at = at.Add(oiEvery) {
			if at.UnixMilli() >= startMs && at.UnixMilli() <= endMs {
				out = append(out, obs{"XAUUSDT", fmt.Sprintf("1000.%03d", i),
					fmt.Sprintf("60000%03d.0", i), at.UnixMilli()})
			}
			i++
		}
		writeJSON(w, out)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func msParam(r *http.Request, key string) int64 {
	var v int64
	_, _ = fmt.Sscanf(r.URL.Query().Get(key), "%d", &v)
	return v
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-MBX-USED-WEIGHT-1M", "7")
	body, _ := json.Marshal(v)
	_, _ = w.Write(body)
}

// cliBaselineIDs are the identity rows that existed BEFORE these tests ran.
// Cleanup never deletes one of them.
var cliBaselineIDs []int64

// cliSimpleClearance returns the approved local DSN, or skips.
//
// ADOPTED from the independent Reviewer safety overlay
// (simple-rest-r1-review/cli_simple_test_overlay.go, SRT-09), assertions
// unchanged: the ORIGINAL internal/testdb isolation guard and its advisory
// marker apply to the CLI helpers too, the fixture precondition is that every
// market table is EMPTY, the six retained identities are snapshotted, and the
// applied 0004 checksum is asserted READ-ONLY.
func cliSimpleClearance(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" || os.Getenv("QTRS_TEST_DB_APPROVED_IDENTITY") == "" {
		t.Skip("disposable-target clearance not present: set TEST_DATABASE_URL and QTRS_TEST_DB_APPROVED_IDENTITY")
	}
	ctx, cancel, pool := testdb.MustOpenIsolatedPoolForTest(t, 90*time.Second)
	t.Cleanup(cancel)
	t.Cleanup(pool.Close)
	for _, name := range []string{
		"market_trade_candles", "market_mark_candles", "market_funding_events",
		"market_open_interest_observations", "market_open_interest_aggregates",
		"market_candle_corrections", "market_gaps", "market_ingest_batches",
		"market_sync_watermarks",
	} {
		var n int
		if e := pool.QueryRow(ctx, "SELECT count(*) FROM "+name).Scan(&n); e != nil || n != 0 {
			t.Fatalf("CLI fixture precondition non-empty in %s (n=%d err=%v); no cleanup or mutation authorized",
				name, n, e)
		}
	}
	if e := pool.QueryRow(ctx,
		"SELECT array_agg(series_id ORDER BY series_id) FROM market_series").Scan(&cliBaselineIDs); e != nil ||
		len(cliBaselineIDs) != 6 {
		t.Fatalf("CLI expected six retained identities, got %d (err=%v)", len(cliBaselineIDs), e)
	}
	var sha string
	if e := pool.QueryRow(ctx,
		"SELECT checksum FROM schema_migrations WHERE version='0004_market_data.sql'").Scan(&sha); e != nil ||
		sha != "fc6c4803dd361a097b7f6148c78109280f9a1db6144bb27237e5b3379475bdf0" {
		t.Fatalf("CLI existing schema is not the approved 0004 (err=%v)", e)
	}
	return dsn
}

// writeSimpleConfig writes a configuration whose allowlist is exactly the
// approved local target. It contains NO DSN and no credential.
func writeSimpleConfig(t *testing.T, dsn string, extra string) string {
	t.Helper()
	cc, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Skip("TEST_DATABASE_URL is not a parseable DSN")
	}
	body := fmt.Sprintf(`config_version: "cli-acceptance"
identity:
  exchange: binance
  market_type: futures_usdm
  symbol: XAUUSDT
  contract_type: TRADIFI_PERPETUAL
  environment: production_public
streams:
  trade_1m: true
  mark_1m: true
  funding_events: true
  open_interest: true
aggregation:
  timeframes: ["5m", "15m", "1h", "4h"]
  persist_aggregates: true
target:
  host: %s
  port: %d
  database: %s
  role: %s
  require_neon_direct_tls: false
limits:
  max_data_rows_per_run: %s
  max_http_attempts: 64
  max_http_retries: 8
  max_pages_per_stream: 64
  kline_limit: 100
  open_interest_limit: 50
  funding_limit: 1000
  min_request_spacing: 0s
  connect_timeout: 15s
  statement_timeout: 30s
  lock_wait_timeout: 10s
  whole_run_timeout: 5m
  cleanup_timeout: 10s
open_interest_period: "5m"
`, cc.Host, cc.Port, cc.Database, cc.User, extra)
	path := filepath.Join(t.TempDir(), "simple.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeDSNFile hands the CLI its target DSN.
//
// ADOPTED from the independent Reviewer safety overlay (SRT-09): the REAL
// approved DSN is never copied into a temporary file. It is passed through an
// ANONYMOUS PIPE instead, which runCLI substitutes for this sentinel, so the
// secret exists only in memory and in the child's file descriptor 3. Synthetic
// non-secret DSNs used by refusal probes still go through a 0600 temp file.
const cliDSNPipeSentinel = "__CLI_DSN_PIPE__"

func writeDSNFile(t *testing.T, dsn string) string {
	if dsn != "" && dsn == strings.TrimSpace(os.Getenv("TEST_DATABASE_URL")) {
		return cliDSNPipeSentinel
	}
	t.Helper()
	path := filepath.Join(t.TempDir(), "dsn")
	if err := os.WriteFile(path, []byte(dsn+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// cliCleanWindow removes exactly this test's own synthetic window. The six
// pre-existing series identities and the four applied migrations are never
// touched, and no TRUNCATE or DROP is issued.
func cliCleanWindow(t *testing.T, dsn string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("cleanup connect: %v", err)
	}
	defer conn.Close(ctx)
	from, _ := time.Parse(time.RFC3339, cliFromUTC)
	to := from.Add(4 * time.Hour)
	for _, stmt := range []string{
		`DELETE FROM market_candle_corrections WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		`DELETE FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		`DELETE FROM market_mark_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		`DELETE FROM market_funding_events WHERE funding_time_utc >= $1 AND funding_time_utc < $2`,
		`DELETE FROM market_open_interest_observations WHERE observed_event_at_utc >= $1 AND observed_event_at_utc < $2`,
		`DELETE FROM market_open_interest_aggregates WHERE window_open_utc >= $1 AND window_open_utc < $2`,
		`DELETE FROM market_gaps WHERE window_open_utc >= $1 AND window_open_utc < $2`,
		`DELETE FROM market_ingest_batches WHERE from_open_utc >= $1 AND from_open_utc < $2`,
		// The window end is INCLUSIVE here: a checkpoint legitimately sits at
		// the exclusive end of the window it covers.
		`DELETE FROM market_sync_watermarks WHERE last_complete_close_exclusive_utc >= $1 AND last_complete_close_exclusive_utc <= $2`,
	} {
		if _, err := conn.Exec(ctx, stmt, from, to); err != nil {
			t.Errorf("cleanup failed (nothing widened): %v", err)
			return
		}
	}
	// Identity rows this test created, and ONLY those.
	//
	// ADOPTED from the independent Reviewer safety overlay (SRT-09): the
	// removal is restricted to IDs that are NOT in the six-ID snapshot taken
	// under the original guard, and a row is removed only when nothing
	// references it. The historical created_at cutoff of r1 is gone, because a
	// date is not proof of ownership.
	if len(cliBaselineIDs) != 6 {
		t.Fatal("no protected baseline identity snapshot: cleanup is not authorized")
	}
	if _, err := conn.Exec(ctx,
		`DELETE FROM market_series s
		 WHERE NOT (s.series_id = ANY($1))
		   AND NOT EXISTS (SELECT 1 FROM market_trade_candles x WHERE x.series_id = s.series_id)
		   AND NOT EXISTS (SELECT 1 FROM market_mark_candles x WHERE x.series_id = s.series_id)
		   AND NOT EXISTS (SELECT 1 FROM market_gaps x WHERE x.series_id = s.series_id)
		   AND NOT EXISTS (SELECT 1 FROM market_ingest_batches x WHERE x.series_id = s.series_id)
		   AND NOT EXISTS (SELECT 1 FROM market_sync_watermarks x WHERE x.series_id = s.series_id)`,
		cliBaselineIDs); err != nil {
		t.Errorf("cleanup of this run's own identity rows failed (nothing widened): %v", err)
	}
}

func cliCount(t *testing.T, dsn, sql string, args ...any) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("verify connect: %v", err)
	}
	defer conn.Close(ctx)
	var n int
	if err := conn.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("verify query: %v", err)
	}
	return n
}

type simpleCLIReport struct {
	Mode       string `json:"mode"`
	Outcome    string `json:"outcome"`
	StopCause  string `json:"stop_cause"`
	ConfigSHA  string `json:"config_sha256_provenance_not_authority"`
	Approval   string `json:"owner_approval_assumption"`
	WindowFrom string `json:"window_start_utc"`
	WindowTo   string `json:"window_end_exclusive_utc"`
	Totals     struct {
		New         int `json:"new_records"`
		Corrections int `json:"correction_revisions"`
		Duplicates  int `json:"duplicates_no_rows_written"`
		Identity    int `json:"metadata_identity_rows"`
		Audit       int `json:"metadata_audit_rows"`
		Checkpoint  int `json:"metadata_checkpoint_rows"`
	} `json:"totals"`
	Streams []struct {
		Stream   string `json:"stream"`
		Pages    int    `json:"pages"`
		Fetched  int    `json:"fetched"`
		Coverage string `json:"coverage"`
		Note     string `json:"note"`
	} `json:"streams"`
	HTTP struct {
		Attempts int `json:"http_attempts"`
		Retries  int `json:"http_retries"`
	} `json:"http_usage"`
	Session map[string]string `json:"session_facts"`
	Cleanup map[string]string `json:"cleanup_results"`
	Plan    *struct {
		LogicalRows int `json:"logical_data_rows_upper_bound"`
		Identities  int `json:"series_identity_rows"`
		Watermarks  int `json:"watermark_rows_upper_bound"`
	} `json:"plan"`
}

func parseSimpleReport(t *testing.T, out string) simpleCLIReport {
	t.Helper()
	var rep simpleCLIReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("report is not the expected JSON: %v\n%s", err, out)
	}
	return rep
}

func TestSimpleCLIDefaultIsAnOfflinePlanWithNoDatabaseOrNetwork(t *testing.T) {
	bin := buildCLI(t)
	got := runCLI(t, bin, "simple-backfill",
		"-config", "configs/market_simple_backfill.example.yaml",
		"-from", cliFromUTC, "-to", cliToUTC)
	if got.code != 0 {
		t.Fatalf("plan failed: code=%d stderr=%q", got.code, got.stderr)
	}
	rep := parseSimpleReport(t, got.stdout)
	if rep.Mode != "offline-plan" || rep.Outcome != "PLAN_ONLY" {
		t.Fatalf("report = %+v", rep)
	}
	if rep.Plan == nil || rep.Plan.LogicalRows != 735 {
		t.Fatalf("plan arithmetic for a 4h window = %+v", rep.Plan)
	}
	if len(rep.ConfigSHA) != 64 {
		t.Fatalf("configuration hash = %q", rep.ConfigSHA)
	}
	if !strings.Contains(rep.Approval, "not evidence of Owner approval") {
		t.Fatalf("the report does not state the approval assumption: %q", rep.Approval)
	}
	if rep.Session != nil || rep.Cleanup != nil {
		t.Fatal("the offline plan reported session or cleanup facts, so it touched a database")
	}
	if rep.HTTP.Attempts != 0 {
		t.Fatal("the offline plan issued an HTTP attempt")
	}

	// A plan must not even read a target secret.
	withDSN := runCLI(t, bin, "simple-backfill",
		"-config", "configs/market_simple_backfill.example.yaml",
		"-from", cliFromUTC, "-to", cliToUTC, "-dsn-file", "/nonexistent/never-read")
	if withDSN.code == 0 {
		t.Fatal("a plan with -dsn-file must be refused rather than reading a secret")
	}
}

func TestSimpleCLIRefusesBadInvocationsBeforeAnyDial(t *testing.T) {
	bin := buildCLI(t)
	cfg := "configs/market_simple_backfill.example.yaml"
	// A DSN file that would be fatal if it were ever read: the refusals below
	// must all happen before it is opened.
	cases := map[string][]string{
		"no window":            {"simple-backfill", "-config", cfg},
		"missing -to":          {"simple-backfill", "-config", cfg, "-from", cliFromUTC},
		"malformed date":       {"simple-backfill", "-config", cfg, "-from", "CANARY-99-99", "-to", cliToUTC},
		"unaligned window":     {"simple-backfill", "-config", cfg, "-from", "2020-01-01T00:01:00Z", "-to", "2020-01-01T04:01:00Z"},
		"window not elapsed":   {"simple-backfill", "-config", cfg, "-from", "2099-01-01T00:00:00Z", "-to", "2099-01-01T04:00:00Z"},
		"window too long":      {"simple-backfill", "-config", cfg, "-from", "2020-01-01T00:00:00Z", "-to", "2020-01-03T00:00:00Z"},
		"unknown flag":         {"simple-backfill", "-config", cfg, "-not-a-flag=CANARYVALUE"},
		"positional argument":  {"simple-backfill", "-config", cfg, "-from", cliFromUTC, "-to", cliToUTC, "extra"},
		"absent configuration": {"simple-backfill", "-config", "configs/does-not-exist.yaml", "-from", cliFromUTC, "-to", cliToUTC},
		"execute without DSN":  {"simple-backfill", "-config", cfg, "-from", cliFromUTC, "-to", cliToUTC, "-execute"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			got := runCLI(t, bin, args...)
			if got.code == 0 {
				t.Fatalf("%s was accepted", name)
			}
			if strings.Contains(got.stdout+got.stderr, "CANARY") {
				t.Fatalf("%s echoed its canary: %q", name, got.stdout+got.stderr)
			}
			if strings.Contains(got.stdout+got.stderr, "session_facts") {
				t.Fatalf("%s got as far as a session: %q", name, got.stdout)
			}
		})
	}

	// A caps violation is refused before any dial as well.
	dsn := writeDSNFile(t, "postgres://u:p@127.0.0.1:5433/db?sslmode=disable")
	badCaps := writeSimpleConfig(t, "postgres://u:p@127.0.0.1:5433/db?sslmode=disable", "0")
	got := runCLI(t, bin, "simple-backfill", "-config", badCaps,
		"-from", cliFromUTC, "-to", cliToUTC, "-execute", "-dsn-file", dsn)
	if got.code == 0 {
		t.Fatal("a zero row cap must be refused")
	}
	if strings.Contains(got.stdout, "session_facts") {
		t.Fatal("the caps refusal happened after connecting")
	}
}

func TestSimpleCLIRefusesATargetThatIsNotAllowlisted(t *testing.T) {
	bin := buildCLI(t)
	// The configuration allowlists the local disposable identity; the DSN
	// supplied is a different one. No dial may happen.
	cfg := writeSimpleConfig(t, "postgres://qtrs_p4_test_runner_r2:p@127.0.0.1:5433/qtrs_p4_test_disposable_r2", "5000")
	dsn := writeDSNFile(t, "postgres://other_role:CANARYPASS@127.0.0.1:5433/other_db?sslmode=disable")
	got := runCLI(t, bin, "simple-backfill", "-config", cfg,
		"-from", cliFromUTC, "-to", cliToUTC, "-execute", "-dsn-file", dsn)
	if got.code == 0 {
		t.Fatal("a non-allowlisted target must be refused")
	}
	if !strings.Contains(got.stdout, "REFUSED_TARGET_STATIC") {
		t.Fatalf("outcome was not the static target refusal: %q", got.stdout)
	}
	for _, needle := range []string{"CANARYPASS", "other_role", "other_db", "postgres://"} {
		if strings.Contains(got.stdout+got.stderr, needle) {
			t.Fatalf("the refusal echoed %q", needle)
		}
	}
	if strings.Contains(got.stdout, `"connected_identity_matches_allowlist"`) {
		t.Fatal("the refusal happened after a connection")
	}
}

func TestSimpleCLIExecutesAndRerunsAgainstTheApprovedLocalTarget(t *testing.T) {
	dsn := cliSimpleClearance(t)
	bin := buildCLI(t)
	stub := venueStub(t, 240, 5*time.Minute, 1)
	cfgPath := writeSimpleConfig(t, dsn, "5000")
	dsnFile := writeDSNFile(t, dsn)

	cliCleanWindow(t, dsn)
	t.Cleanup(func() { cliCleanWindow(t, dsn) })

	// ---- first run: a real local execute through the built CLI ----
	got := runCLI(t, bin, "simple-backfill", "-config", cfgPath,
		"-from", cliFromUTC, "-to", cliToUTC, "-execute",
		"-dsn-file", dsnFile, "-venue-base", stub.URL)
	if got.code != 0 {
		t.Fatalf("execute failed: code=%d stderr=%q stdout=%q", got.code, got.stderr, got.stdout)
	}
	rep := parseSimpleReport(t, got.stdout)
	if rep.Outcome != "COMPLETED" {
		t.Fatalf("outcome = %q cause=%q", rep.Outcome, rep.StopCause)
	}
	// Success is only declared after cleanup actually succeeded.
	if rep.Cleanup["advisory_unlock"] != "released" || rep.Cleanup["connection_close"] != "closed" {
		t.Fatalf("cleanup results = %v", rep.Cleanup)
	}
	for _, k := range []string{
		"connected_identity_matches_allowlist", "session_timezone",
		"migration_0004_checksum_matches", "cooperating_writer_lock",
	} {
		if rep.Session[k] == "" {
			t.Fatalf("session fact %q missing: %v", k, rep.Session)
		}
	}
	if rep.Session["session_timezone"] != "UTC" {
		t.Fatalf("session timezone = %q", rep.Session["session_timezone"])
	}
	want := 240 + 240 + 48 + 1 + (69 * 2) + 69
	if rep.Totals.New != want {
		t.Fatalf("new records = %d, want %d", rep.Totals.New, want)
	}
	if rep.Totals.Duplicates != 0 || rep.Totals.Corrections != 0 {
		t.Fatalf("first run totals = %+v", rep.Totals)
	}
	if rep.HTTP.Attempts == 0 {
		t.Fatal("no HTTP attempt was charged for a run that fetched data")
	}
	// Funding coverage stays UNKNOWN even on a fully successful run.
	for _, s := range rep.Streams {
		if s.Stream == "funding_events" && s.Coverage != "UNKNOWN" {
			t.Fatalf("funding coverage = %q, want UNKNOWN", s.Coverage)
		}
	}

	from, _ := time.Parse(time.RFC3339, cliFromUTC)
	to := from.Add(4 * time.Hour)
	trade := cliCount(t, dsn,
		`SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id = c.series_id
		 WHERE s.timeframe='1m' AND c.open_time_utc >= $1 AND c.open_time_utc < $2`, from, to)
	if trade != 240 {
		t.Fatalf("1m trade rows in the window = %d, want 240", trade)
	}

	// ---- NORMAL RERUN: the same command, the same window ----
	again := runCLI(t, bin, "simple-backfill", "-config", cfgPath,
		"-from", cliFromUTC, "-to", cliToUTC, "-execute",
		"-dsn-file", dsnFile, "-venue-base", stub.URL)
	if again.code != 0 {
		t.Fatalf("rerun failed: code=%d stderr=%q", again.code, again.stderr)
	}
	rep2 := parseSimpleReport(t, again.stdout)
	if rep2.Outcome != "COMPLETED" {
		t.Fatalf("rerun outcome = %q cause=%q", rep2.Outcome, rep2.StopCause)
	}
	if rep2.Totals.New != 0 || rep2.Totals.Corrections != 0 {
		t.Fatalf("rerun wrote rows: %+v", rep2.Totals)
	}
	if rep2.Totals.Duplicates == 0 {
		t.Fatal("rerun reported no duplicates, so it did not re-check the window")
	}
	if rep2.Totals.Identity != 0 {
		t.Fatalf("rerun created %d identity row(s)", rep2.Totals.Identity)
	}
	if trade2 := cliCount(t, dsn,
		`SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id = c.series_id
		 WHERE s.timeframe='1m' AND c.open_time_utc >= $1 AND c.open_time_utc < $2`, from, to); trade2 != 240 {
		t.Fatalf("rerun changed the row count to %d", trade2)
	}
}

func TestSimpleCLIRowCapStopsTheRunAndKeepsEarlierCommits(t *testing.T) {
	dsn := cliSimpleClearance(t)
	bin := buildCLI(t)
	stub := venueStub(t, 240, 5*time.Minute, 1)
	// Only the first 100-bar page fits under the cap.
	cfgPath := writeSimpleConfig(t, dsn, "150")
	dsnFile := writeDSNFile(t, dsn)

	cliCleanWindow(t, dsn)
	t.Cleanup(func() { cliCleanWindow(t, dsn) })

	got := runCLI(t, bin, "simple-backfill", "-config", cfgPath,
		"-from", cliFromUTC, "-to", cliToUTC, "-execute",
		"-dsn-file", dsnFile, "-venue-base", stub.URL)
	if got.code == 0 {
		t.Fatal("exceeding the row cap must not report success")
	}
	rep := parseSimpleReport(t, got.stdout)
	if !strings.Contains(rep.Outcome, "STOPPED") {
		t.Fatalf("outcome = %q", rep.Outcome)
	}
	// Cleanup still ran, and the earlier commit survived.
	if rep.Cleanup["advisory_unlock"] != "released" {
		t.Fatalf("cleanup results = %v", rep.Cleanup)
	}
	from, _ := time.Parse(time.RFC3339, cliFromUTC)
	to := from.Add(4 * time.Hour)
	rows := cliCount(t, dsn,
		`SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id = c.series_id
		 WHERE s.timeframe='1m' AND c.open_time_utc >= $1 AND c.open_time_utc < $2`, from, to)
	if rows != 100 {
		t.Fatalf("rows after the cap = %d, want the 100 from the single committed batch", rows)
	}
}

func TestSimpleCLIWholeRunTimeoutStopsBeforeSuccess(t *testing.T) {
	dsn := cliSimpleClearance(t)
	bin := buildCLI(t)
	stub := venueStub(t, 240, 5*time.Minute, 1)
	cfgPath := writeSimpleConfig(t, dsn, "5000")
	// Replace the whole-run bound with one that cannot possibly be met.
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	tight := strings.Replace(string(raw), "whole_run_timeout: 5m", "whole_run_timeout: 1ms", 1)
	tightPath := filepath.Join(t.TempDir(), "tight.yaml")
	if err := os.WriteFile(tightPath, []byte(tight), 0o600); err != nil {
		t.Fatal(err)
	}
	dsnFile := writeDSNFile(t, dsn)
	cliCleanWindow(t, dsn)
	t.Cleanup(func() { cliCleanWindow(t, dsn) })

	got := runCLI(t, bin, "simple-backfill", "-config", tightPath,
		"-from", cliFromUTC, "-to", cliToUTC, "-execute",
		"-dsn-file", dsnFile, "-venue-base", stub.URL)
	if got.code == 0 {
		t.Fatal("a 1ms whole-run bound must not report success")
	}
	if strings.Contains(got.stdout, `"outcome": "COMPLETED"`) {
		t.Fatalf("an expired run reported COMPLETED: %q", got.stdout)
	}
	from, _ := time.Parse(time.RFC3339, cliFromUTC)
	rows := cliCount(t, dsn,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		from, from.Add(4*time.Hour))
	if rows != 0 {
		t.Fatalf("an expired run left %d row(s)", rows)
	}
}

func TestSimpleCLIUsageDocumentsTheReplacement(t *testing.T) {
	bin := buildCLI(t)
	help := runCLI(t, bin, "help")
	for _, needle := range []string{
		"simple-backfill", "OFFLINE PLAN", "NOT Owner approval", "RETIRED by Owner decision",
	} {
		if !strings.Contains(help.stdout, needle) {
			t.Fatalf("usage does not state %q", needle)
		}
	}
}

// TestAdoptedReviewerSimpleCLIInvalidVenueMustFailBeforeSession is ADOPTED
// from the independent Reviewer harness
// (simple-rest-r1-review/cli_boundary_test.go, SRT-08), assertion unchanged: a
// non-loopback -venue-base must be refused BEFORE any database connection or
// session proof. r1 refused it only after connecting and proving the session.
func TestAdoptedReviewerSimpleCLIInvalidVenueMustFailBeforeSession(t *testing.T) {
	dsn := cliSimpleClearance(t)
	bin := buildCLI(t)
	cfg := writeSimpleConfig(t, dsn, "5000")
	secret := writeDSNFile(t, dsn)
	got := runCLI(t, bin, "simple-backfill", "-config", cfg,
		"-from", cliFromUTC, "-to", cliToUTC, "-execute", "-dsn-file", secret,
		"-venue-base", "https://nonloopback.invalid")
	if got.code == 0 {
		t.Fatal("invalid venue accepted")
	}
	if strings.TrimSpace(got.stdout) != "" {
		rep := parseSimpleReport(t, got.stdout)
		if rep.Session["connected_identity_matches_allowlist"] == "true" {
			t.Fatalf("invalid venue invocation rejected only after a real local connection and session proof; outcome=%s",
				rep.Outcome)
		}
	}
	// The refusal happens before anything is written, so the database is
	// untouched: no new identity row and no audit row exist.
	if n := cliCount(t, dsn, `SELECT count(*) FROM market_ingest_batches`); n != 0 {
		t.Fatalf("%d audit row(s) written by a refused invocation", n)
	}
	if n := cliCount(t, dsn, `SELECT count(*) FROM market_series`); n != 6 {
		t.Fatalf("identity rows = %d, want the six retained ones", n)
	}
}

// TestSimpleCLIInvalidVenueIsRefusedInTheOfflinePlanToo proves the whole
// invocation is validated even when no target secret is involved (SRT-08).
func TestSimpleCLIInvalidVenueIsRefusedInTheOfflinePlanToo(t *testing.T) {
	bin := buildCLI(t)
	got := runCLI(t, bin, "simple-backfill",
		"-config", "configs/market_simple_backfill.example.yaml",
		"-from", cliFromUTC, "-to", cliToUTC,
		"-venue-base", "https://CANARY_INVALID_BASE.example")
	if got.code == 0 {
		t.Fatalf("an offline plan accepted a non-loopback venue base: %s", got.stdout)
	}
	if strings.Contains(got.stdout, "logical_data_rows_upper_bound") {
		t.Fatal("the plan was produced despite an invalid invocation")
	}
}

// TestSimpleCLIRetiredModeIsNotEchoedBack proves the retired bounded verb
// renders a FIXED vetted error class instead of echoing the supplied mode
// string back to the operator's terminal (SRT-08).
func TestSimpleCLIRetiredModeIsNotEchoedBack(t *testing.T) {
	bin := buildCLI(t)
	got := runCLI(t, bin, "bounded-backfill", "-mode", "CANARY_MODE_DO_NOT_ECHO",
		"-config", "configs/market_backfill_1day.example.yaml",
		"-from", cliFromUTC, "-to", cliToUTC, "-run-id", "canary")
	if got.code == 0 {
		t.Fatal("an unknown retired mode was accepted")
	}
	if strings.Contains(got.stdout, "CANARY_MODE_DO_NOT_ECHO") ||
		strings.Contains(got.stderr, "CANARY_MODE_DO_NOT_ECHO") {
		t.Fatalf("the supplied mode was echoed back: %s%s", got.stdout, got.stderr)
	}
	if !strings.Contains(got.stderr, "RETIRED") {
		t.Fatalf("the refusal did not state the retirement: %s", got.stderr)
	}
}
