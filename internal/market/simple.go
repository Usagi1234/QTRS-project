package market

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"
)

// Simple REST backfill (subtask QTRS-P4-001/SIMPLE-REST/r1).
//
// This is a REPLACEMENT for the bounded runner, not a repair of it. The Owner
// cancelled the persistent approval ledger, the custom permit file, the
// cross-run budget, the complex journal and the replay authorization. Nothing
// here claims that the bounded runner's review findings were fixed: that
// contract is withdrawn, its source is frozen in the Developer archive, and
// its execute/replay entrypoint fails closed.
//
// What this path is:
//
//   - one operator-run command over ONE explicit UTC window;
//   - offline plan by default: no database, no network;
//   - `--execute` is operator INTENT, never evidence of Owner approval. The
//     operational approval gate (DataWrites) stays entirely outside this CLI;
//   - per-run, in-memory limits only. There is no cross-run quota and no
//     promise about cumulative cost or durability across manual invocations;
//   - a rerun is the SAME command with the SAME window. There is no replay
//     mode, no run identity lifecycle and no authorization state.
type SimpleBackfillConfig struct {
	ConfigVersion string `yaml:"config_version"`

	Identity struct {
		Exchange     string `yaml:"exchange"`
		MarketType   string `yaml:"market_type"`
		Symbol       string `yaml:"symbol"`
		ContractType string `yaml:"contract_type"`
		Environment  string `yaml:"environment"`
	} `yaml:"identity"`

	Streams struct {
		Trade1m      bool `yaml:"trade_1m"`
		Mark1m       bool `yaml:"mark_1m"`
		Funding      bool `yaml:"funding_events"`
		OpenInterest bool `yaml:"open_interest"`
	} `yaml:"streams"`

	Aggregation struct {
		Timeframes        []string `yaml:"timeframes"`
		PersistAggregates bool     `yaml:"persist_aggregates"`
	} `yaml:"aggregation"`

	// Target is a static ALLOWLIST of identity components. It deliberately
	// holds no DSN and no credential: the DSN is supplied at invocation from
	// a secure file and must match this allowlist exactly.
	Target struct {
		Host                 string `yaml:"host"`
		Port                 int    `yaml:"port"`
		Database             string `yaml:"database"`
		Role                 string `yaml:"role"`
		RequireNeonDirectTLS bool   `yaml:"require_neon_direct_tls"`
	} `yaml:"target"`

	Limits struct {
		// MaxDataRowsPerRun is the single row cap. See SimpleRowCount for
		// exactly what it counts.
		MaxDataRowsPerRun int `yaml:"max_data_rows_per_run"`
		MaxAttempts       int `yaml:"max_http_attempts"`
		MaxRetries        int `yaml:"max_http_retries"`
		MaxPages          int `yaml:"max_pages_per_stream"`
		KlineLimit        int `yaml:"kline_limit"`
		OpenInterestLimit int `yaml:"open_interest_limit"`
		FundingLimit      int `yaml:"funding_limit"`

		MinRequestSpacing time.Duration `yaml:"min_request_spacing"`
		ConnectTimeout    time.Duration `yaml:"connect_timeout"`
		StatementTimeout  time.Duration `yaml:"statement_timeout"`
		LockWaitTimeout   time.Duration `yaml:"lock_wait_timeout"`
		WholeRunTimeout   time.Duration `yaml:"whole_run_timeout"`
		CleanupTimeout    time.Duration `yaml:"cleanup_timeout"`
	} `yaml:"limits"`

	OpenInterestPeriod string `yaml:"open_interest_period"`

	Path string `yaml:"-"`
	// SourceSHA256 is the hash of the exact bytes this configuration was
	// parsed from. It is provenance for the report, NOT authority.
	SourceSHA256 string `yaml:"-"`
}

var (
	// ErrSimpleConfigInvalid is returned for an unusable configuration.
	ErrSimpleConfigInvalid = errors.New("market: simple backfill configuration is invalid")
	// ErrTargetNotAllowlisted is returned when the supplied DSN does not match
	// the configured allowlist exactly.
	ErrTargetNotAllowlisted = errors.New("market: target is not the configured allowlisted identity")
	// ErrRowCapExceeded is returned when a batch would push the run past its
	// row cap. The whole batch is rolled back.
	ErrRowCapExceeded = errors.New("market: run row cap would be exceeded; the whole batch is rolled back")
	// ErrAttemptCapExceeded is returned when the HTTP attempt or retry cap is
	// spent.
	ErrAttemptCapExceeded = errors.New("market: HTTP attempt or retry cap is spent")
	// ErrUnknownCommitOutcome is returned when the commit acknowledgement was
	// lost. The run STOPS, partial data is retained, and nothing is retried.
	ErrUnknownCommitOutcome = errors.New("market: commit acknowledgement lost; commit outcome is UNKNOWN, run stopped, partial data retained")
	// ErrSessionIdentityMismatch is returned when the connected database or
	// role is not exactly the allowlisted one.
	ErrSessionIdentityMismatch = errors.New("market: connected database or role is not exactly the allowlisted identity")
	// ErrSessionTimeZone is returned when the session time zone is not UTC.
	ErrSessionTimeZone = errors.New("market: session time zone is not UTC")
	// ErrSchemaNotApproved is returned when migration 0004 is absent or has a
	// different checksum.
	ErrSchemaNotApproved = errors.New("market: approved market schema is not applied on this target")
	// ErrWriterLockBusy is returned when another cooperating writer holds the
	// lock.
	ErrWriterLockBusy = errors.New("market: another cooperating writer holds the simple-backfill lock")
)

// MarketMigrationSHA256 is the SHA-256 of migrations/sql/0004_market_data.sql
// as applied. The file is immutable: this constant is compared against the
// checksum recorded in schema_migrations, READ-ONLY, and a difference stops
// the run instead of migrating anything.
const MarketMigrationSHA256 = "fc6c4803dd361a097b7f6148c78109280f9a1db6144bb27237e5b3379475bdf0"

// MarketMigrationVersion is the version string recorded in schema_migrations.
const MarketMigrationVersion = "0004_market_data.sql"

// simpleWriterLockKey serializes cooperating simple-backfill writers. It is
// its own namespace, distinct from the isolation guard and the retired bounded
// key.
const simpleWriterLockKey int64 = 0x5351524200000001 // "SQRB" + 1

// LoadSimpleBackfillConfig reads the configuration ONCE and returns it with
// the hash of those exact bytes.
func LoadSimpleBackfillConfig(path string) (*SimpleBackfillConfig, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("%w: cannot read %s", ErrSimpleConfigInvalid, path)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	var cfg SimpleBackfillConfig
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, digest, fmt.Errorf("%w: %s is not a valid simple-backfill configuration", ErrSimpleConfigInvalid, path)
	}
	cfg.Path = path
	cfg.SourceSHA256 = digest
	if err := cfg.Validate(); err != nil {
		return nil, digest, err
	}
	return &cfg, digest, nil
}

// Validate enforces scope and positive caps. It never adjusts a value.
func (c *SimpleBackfillConfig) Validate() error {
	if strings.TrimSpace(c.ConfigVersion) == "" {
		return fmt.Errorf("%w: config_version is required", ErrSimpleConfigInvalid)
	}
	if c.Identity.Exchange != string(ExchangeBinance) ||
		c.Identity.MarketType != string(MarketTypeUSDMFutures) ||
		c.Identity.ContractType != string(ActiveContractType()) ||
		c.Identity.Environment != string(EnvironmentProductionPublic) {
		return fmt.Errorf("%w: identity is outside the approved scope", ErrSimpleConfigInvalid)
	}
	if err := RequireSymbolInScope(c.Identity.Symbol); err != nil {
		return fmt.Errorf("%w: %v", ErrSimpleConfigInvalid, err)
	}
	if !c.Streams.Trade1m && !c.Streams.Mark1m && !c.Streams.Funding && !c.Streams.OpenInterest {
		return fmt.Errorf("%w: every stream is disabled", ErrSimpleConfigInvalid)
	}
	for _, code := range c.Aggregation.Timeframes {
		tf, err := ParseTimeframe(code)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSimpleConfigInvalid, err)
		}
		if tf.Code == TF1m.Code {
			return fmt.Errorf("%w: 1m is the native series, not an aggregate", ErrSimpleConfigInvalid)
		}
	}
	if c.Streams.OpenInterest {
		if _, err := ParseTimeframe(c.OpenInterestPeriod); err != nil {
			return fmt.Errorf("%w: open_interest_period: %v", ErrSimpleConfigInvalid, err)
		}
	}
	// Target allowlist: present, and never a DSN.
	if strings.TrimSpace(c.Target.Host) == "" || c.Target.Port <= 0 ||
		strings.TrimSpace(c.Target.Database) == "" || strings.TrimSpace(c.Target.Role) == "" {
		return fmt.Errorf("%w: target host, port, database and role are all required", ErrSimpleConfigInvalid)
	}
	if strings.Contains(c.Target.Host, "://") || strings.Contains(c.Target.Host, "@") {
		return fmt.Errorf("%w: target.host must be a host name, never a DSN", ErrSimpleConfigInvalid)
	}
	// Every cap must be positive: a zero cap is invalid, never "unlimited".
	for name, v := range map[string]int{
		"max_data_rows_per_run": c.Limits.MaxDataRowsPerRun,
		"max_http_attempts":     c.Limits.MaxAttempts,
		"max_pages_per_stream":  c.Limits.MaxPages,
		"kline_limit":           c.Limits.KlineLimit,
		"funding_limit":         c.Limits.FundingLimit,
	} {
		if v <= 0 {
			return fmt.Errorf("%w: %s must be positive", ErrSimpleConfigInvalid, name)
		}
	}
	if c.Limits.MaxRetries < 0 {
		return fmt.Errorf("%w: max_http_retries must not be negative", ErrSimpleConfigInvalid)
	}
	if c.Streams.OpenInterest && c.Limits.OpenInterestLimit <= 0 {
		return fmt.Errorf("%w: open_interest_limit must be positive", ErrSimpleConfigInvalid)
	}
	for name, d := range map[string]time.Duration{
		"connect_timeout":   c.Limits.ConnectTimeout,
		"statement_timeout": c.Limits.StatementTimeout,
		"lock_wait_timeout": c.Limits.LockWaitTimeout,
		"whole_run_timeout": c.Limits.WholeRunTimeout,
		"cleanup_timeout":   c.Limits.CleanupTimeout,
	} {
		if d <= 0 {
			return fmt.Errorf("%w: %s must be positive", ErrSimpleConfigInvalid, name)
		}
	}
	if c.Limits.MinRequestSpacing < 0 {
		return fmt.Errorf("%w: min_request_spacing must not be negative", ErrSimpleConfigInvalid)
	}
	// Endpoint-specific maxima, never inherited across endpoints.
	if err := ValidateLimit(PathKlines, c.Limits.KlineLimit); err != nil {
		return fmt.Errorf("%w: %v", ErrSimpleConfigInvalid, err)
	}
	if err := ValidateLimit(PathFundingRate, c.Limits.FundingLimit); err != nil {
		return fmt.Errorf("%w: %v", ErrSimpleConfigInvalid, err)
	}
	if c.Streams.OpenInterest {
		if err := ValidateLimit(PathOpenInterestHist, c.Limits.OpenInterestLimit); err != nil {
			return fmt.Errorf("%w: %v", ErrSimpleConfigInvalid, err)
		}
	}
	return nil
}

// Fingerprint renders the allowlisted identity as host:port/database/role.
func (c *SimpleBackfillConfig) Fingerprint() string {
	return TargetFingerprintOf(c.Target.Host, uint16(c.Target.Port), c.Target.Database, c.Target.Role)
}

// SeriesFor builds a validated identity from this configuration.
func (c *SimpleBackfillConfig) SeriesFor(kind SeriesKind, timeframe string, prov Provenance) (SeriesIdentity, error) {
	id := SeriesIdentity{
		Exchange: Exchange(c.Identity.Exchange), MarketType: MarketType(c.Identity.MarketType),
		Symbol: c.Identity.Symbol, ContractType: ContractType(c.Identity.ContractType),
		SeriesKind: kind, Timeframe: timeframe,
		Environment: Environment(c.Identity.Environment), SourceKind: SourceRESTPublic, Provenance: prov,
	}
	if err := id.Validate(); err != nil {
		return SeriesIdentity{}, err
	}
	return id, nil
}

// SimpleRowCount is the ONE row cap counter.
//
// It counts each NEW market record exactly once, across trade candles, mark
// candles, funding events, open-interest observations and derived aggregates,
// plus correction revision inserts. Initial inserts and revisions are
// DISJOINT sets, so a correction is one row, never two. Duplicates count
// zero, because they write nothing.
//
// Metadata rows — identity, batch audit, checkpoint, gap and correction-audit
// rows — are reported SEPARATELY. They are bounded by the explicit window, the
// batch and page sizes and the attempt caps, and this type makes no claim to
// be a hard governance cap over them.
type SimpleRowCount struct {
	NewRecords  int `json:"new_records"`
	Corrections int `json:"correction_revisions"`
	Duplicates  int `json:"duplicates_no_rows_written"`

	// Metadata counters, reported but NOT part of the cap.
	IdentityRows    int `json:"metadata_identity_rows"`
	AuditRows       int `json:"metadata_audit_rows"`
	CheckpointRows  int `json:"metadata_checkpoint_rows"`
	GapRows         int `json:"metadata_gap_rows"`
	GapResolutions  int `json:"metadata_gap_resolutions"`
	CorrectionAudit int `json:"metadata_correction_audit_rows"`
}

// Capped is the number counted against max_data_rows_per_run.
func (c SimpleRowCount) Capped() int { return c.NewRecords + c.Corrections }

// MetadataTotal is the separate metadata figure.
func (c SimpleRowCount) MetadataTotal() int {
	return c.IdentityRows + c.AuditRows + c.CheckpointRows + c.GapRows + c.GapResolutions + c.CorrectionAudit
}

func (c *SimpleRowCount) add(o SimpleRowCount) {
	c.NewRecords += o.NewRecords
	c.Corrections += o.Corrections
	c.Duplicates += o.Duplicates
	c.IdentityRows += o.IdentityRows
	c.AuditRows += o.AuditRows
	c.CheckpointRows += o.CheckpointRows
	c.GapRows += o.GapRows
	c.GapResolutions += o.GapResolutions
	c.CorrectionAudit += o.CorrectionAudit
}

// SimpleStreamReport is what one stream actually did.
type SimpleStreamReport struct {
	Stream StreamKind `json:"stream"`
	// Pages is the number of venue pages read.
	Pages int `json:"pages"`
	// Fetched is rows returned by the venue, before window filtering.
	Fetched int `json:"fetched"`
	// Stored is rows that reached the database as new records or revisions.
	Stored SimpleRowCount `json:"stored"`
	// ExpectedWindows is what the API's own semantics imply, or 0 for funding
	// where the venue decides and absence is NOT a gap.
	ExpectedWindows int `json:"expected_windows"`
	Present         int `json:"present"`
	MissingWindows  int `json:"missing_windows"`
	// Coverage is COMPLETE, PARTIAL, UNAVAILABLE or UNKNOWN. Execution
	// success never implies COMPLETE.
	Coverage string `json:"coverage"`
	// Admission reports what happened to the rows the venue returned: how many
	// were admitted, and how many were DISCARDED as out-of-window, duplicate
	// keys, misaligned, non-final or out of scope. A discard is explicit here,
	// never silent.
	Admission SourceAdmission `json:"source_admission"`
	Note      string          `json:"note,omitempty"`
}

// SimpleHTTPUsage counts transport work. Attempts are charged BEFORE each Do.
type SimpleHTTPUsage struct {
	Attempts         int               `json:"http_attempts"`
	Retries          int               `json:"http_retries"`
	SpacingWaits     int               `json:"pre_do_spacing_waits"`
	ModelWeight      int               `json:"model_weight_not_measured_venue_cost"`
	ObservedIPHeader map[string]string `json:"observed_ip_cumulative_headers"`
	Note             string            `json:"note"`
}

// SimpleReport is the whole run report.
type SimpleReport struct {
	Tool          string `json:"tool"`
	Subtask       string `json:"subtask"`
	Mode          string `json:"mode"`
	ConfigPath    string `json:"config_path"`
	ConfigSHA256  string `json:"config_sha256_provenance_not_authority"`
	WindowStart   string `json:"window_start_utc"`
	WindowEndExcl string `json:"window_end_exclusive_utc"`
	TargetAllowed string `json:"target_allowlisted_fingerprint"`

	ExecuteRequested bool `json:"execute_requested_operator_intent"`
	// OwnerApprovalAssumption states plainly that --execute is not approval.
	OwnerApprovalAssumption string `json:"owner_approval_assumption"`

	Plan       *SimplePlan          `json:"plan,omitempty"`
	Streams    []SimpleStreamReport `json:"streams,omitempty"`
	Totals     SimpleRowCount       `json:"totals,omitempty"`
	HTTP       SimpleHTTPUsage      `json:"http_usage"`
	Session    map[string]string    `json:"session_facts,omitempty"`
	Cleanup    map[string]string    `json:"cleanup_results,omitempty"`
	StartedUTC string               `json:"started_utc"`
	EndedUTC   string               `json:"ended_utc"`
	Outcome    string               `json:"outcome"`
	StopCause  string               `json:"stop_cause,omitempty"`
	Limits     map[string]any       `json:"limits_in_force"`
	Notes      []string             `json:"notes"`
	Unknowns   []string             `json:"unknowns,omitempty"`
}

// SimplePlan is the offline arithmetic for the window.
type SimplePlan struct {
	Trade1m            int            `json:"trade_candles_1m"`
	Mark1m             int            `json:"mark_candles_1m"`
	OpenInterestMax    int            `json:"open_interest_observations_upper_bound"`
	CandleAggregates   int            `json:"candle_aggregates"`
	OIAggregates       int            `json:"open_interest_aggregates"`
	LogicalRowsMax     int            `json:"logical_data_rows_upper_bound"`
	Funding            string         `json:"funding_events"`
	SeriesIdentities   int            `json:"series_identity_rows"`
	WatermarksUpTo     int            `json:"watermark_rows_upper_bound"`
	PerTimeframe       map[string]int `json:"aggregates_per_timeframe"`
	NominalRequests    int            `json:"nominal_first_pass_requests"`
	ModelWeight        int            `json:"model_weight_unverified_table"`
	CoverageDisclaimer string         `json:"coverage_disclaimer"`
}

// SimpleBackfill is the engine. One instance per invocation; it holds only
// in-memory, per-run state.
type SimpleBackfill struct {
	cfg    *SimpleBackfillConfig
	window FixedWindow

	client VenueClient
	now    func() time.Time
	sleep  func(context.Context, time.Duration) error
	logf   func(string, ...any)

	http   SimpleHTTPUsage
	totals SimpleRowCount

	// lastDoAt is when the previous transport Do started, used by the common
	// pre-Do spacing boundary.
	lastDoAt time.Time

	// noSession records that the engine was driven WITHOUT a proven database
	// session, so nothing could be written. The CLI never does this; it exists
	// only so an offline harness can exercise the fetch and validation path.
	noSession bool

	// txProbe is a TEST-ONLY seam that runs inside a batch transaction, right
	// after its statement bound is installed. It is unexported and never set
	// by any production path; it exists so a test can observe the in-
	// transaction settings and prove that a slow statement is actually killed.
	txProbe func(context.Context, pgx.Tx) error

	// commitFault is a TEST-ONLY fake mechanism for a LOST COMMIT
	// ACKNOWLEDGEMENT. It is unexported and is never set by any production
	// path: the CLI cannot reach it. When set, the transaction is really
	// committed and only the acknowledgement is replaced, which is exactly the
	// situation the engine must classify as UNKNOWN. No fault is ever injected
	// into a real Neon connection.
	commitFault func() error
}

// NewSimpleBackfill validates everything that can be checked offline.
func NewSimpleBackfill(cfg *SimpleBackfillConfig, window FixedWindow, now func() time.Time) (*SimpleBackfill, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: configuration is required", ErrSimpleConfigInvalid)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	coarsest := TF1m
	for _, code := range cfg.Aggregation.Timeframes {
		if tf, err := ParseTimeframe(code); err == nil && tf.Duration > coarsest.Duration {
			coarsest = tf
		}
	}
	if err := window.Validate(WindowLimits{
		Coarsest: coarsest, Max: MaxSmallBackfillWindow,
		Now: now(), FinalityMargin: time.Minute,
	}); err != nil {
		return nil, err
	}
	return &SimpleBackfill{
		cfg: cfg, window: window, now: now,
		sleep: sleepCtx,
		logf:  func(string, ...any) {},
		http: SimpleHTTPUsage{ObservedIPHeader: map[string]string{},
			Note: "Attempts are charged before every HTTP Do, including retries. Model weight comes from the " +
				"recorded UNVERIFIED endpoint table and is NOT a measured venue cost: unverified endpoints are " +
				"pre-charged at their highest tier. The X-MBX-USED-WEIGHT headers are IP-cumulative observations, " +
				"never this run's own cost."},
	}, nil
}

// SetClient attaches the venue client (the real public client, or a fake).
func (s *SimpleBackfill) SetClient(c VenueClient) { s.client = c }

// SetSleep overrides pacing waits, for tests.
func (s *SimpleBackfill) SetSleep(f func(context.Context, time.Duration) error) { s.sleep = f }

// SetLogf attaches a log sink.
func (s *SimpleBackfill) SetLogf(f func(string, ...any)) { s.logf = f }

// Plan computes the offline arithmetic. It performs no network call and no
// database access at all.
func (s *SimpleBackfill) Plan() SimplePlan {
	p := SimplePlan{PerTimeframe: map[string]int{}, Funding: "UNKNOWN: actual venue events only; absence is not a gap"}
	bars := s.window.ExpectedBars(TF1m)
	kinds := 0
	if s.cfg.Streams.Trade1m {
		p.Trade1m = bars
		kinds++
	}
	if s.cfg.Streams.Mark1m {
		p.Mark1m = bars
		kinds++
	}
	if s.cfg.Streams.OpenInterest {
		if tf, err := ParseTimeframe(s.cfg.OpenInterestPeriod); err == nil {
			p.OpenInterestMax = s.window.ExpectedBars(tf)
		}
	}
	if s.cfg.Aggregation.PersistAggregates {
		for _, code := range s.cfg.Aggregation.Timeframes {
			tf, err := ParseTimeframe(code)
			if err != nil {
				continue
			}
			n := s.window.ExpectedBars(tf)
			p.PerTimeframe[code] = n
			p.CandleAggregates += n * kinds
			if s.cfg.Streams.OpenInterest {
				p.OIAggregates += n
			}
		}
	}
	p.LogicalRowsMax = p.Trade1m + p.Mark1m + p.OpenInterestMax + p.CandleAggregates + p.OIAggregates
	p.SeriesIdentities = kinds * (1 + len(s.cfg.Aggregation.Timeframes))
	p.WatermarksUpTo = p.SeriesIdentities
	if s.cfg.Streams.Funding {
		p.WatermarksUpTo++
	}
	if s.cfg.Streams.OpenInterest {
		p.WatermarksUpTo++
	}
	p.NominalRequests, p.ModelWeight = s.requestModel()
	p.CoverageDisclaimer = "Upper bounds from window arithmetic. Source coverage is NOT guaranteed: the venue " +
		"decides what it serves, funding has no expected count, and execution success never means complete coverage."
	return p
}

func (s *SimpleBackfill) requestModel() (requests, weight int) {
	add := func(path string, n, limit int) {
		if n <= 0 {
			return
		}
		requests += n
		if per, _, err := WeightFor(path, limit); err == nil {
			weight += n * per
		}
	}
	bars := s.window.ExpectedBars(TF1m)
	if s.cfg.Streams.Trade1m {
		add(PathKlines, chunkCount(bars, s.cfg.Limits.KlineLimit), s.cfg.Limits.KlineLimit)
	}
	if s.cfg.Streams.Mark1m {
		add(PathMarkPriceKlines, chunkCount(bars, s.cfg.Limits.KlineLimit), s.cfg.Limits.KlineLimit)
	}
	if s.cfg.Streams.OpenInterest {
		if tf, err := ParseTimeframe(s.cfg.OpenInterestPeriod); err == nil {
			add(PathOpenInterestHist, chunkCount(s.window.ExpectedBars(tf), s.cfg.Limits.OpenInterestLimit),
				s.cfg.Limits.OpenInterestLimit)
		}
	}
	if s.cfg.Streams.Funding {
		add(PathFundingRate, 1, s.cfg.Limits.FundingLimit)
	}
	return requests, weight
}

// LimitsInForce renders the caps for the report.
func (s *SimpleBackfill) LimitsInForce() map[string]any {
	return map[string]any{
		"max_data_rows_per_run": s.cfg.Limits.MaxDataRowsPerRun,
		"row_cap_counts":        "each NEW market record once (trade, mark, funding, open interest, derived aggregates) PLUS correction revision inserts; duplicates count 0; a correction is ONE row",
		"metadata_rows":         "reported separately; bounded by the window, batch and page sizes and the attempt caps; NOT a hard governance cap",
		"max_http_attempts":     s.cfg.Limits.MaxAttempts,
		"max_http_retries":      s.cfg.Limits.MaxRetries,
		"max_pages_per_stream":  s.cfg.Limits.MaxPages,
		"kline_limit":           s.cfg.Limits.KlineLimit,
		"open_interest_limit":   s.cfg.Limits.OpenInterestLimit,
		"funding_limit":         s.cfg.Limits.FundingLimit,
		"min_request_spacing":   s.cfg.Limits.MinRequestSpacing.String(),
		"connect_timeout":       s.cfg.Limits.ConnectTimeout.String(),
		"statement_timeout":     s.cfg.Limits.StatementTimeout.String(),
		"lock_wait_timeout":     s.cfg.Limits.LockWaitTimeout.String(),
		"whole_run_timeout":     s.cfg.Limits.WholeRunTimeout.String(),
		"cleanup_timeout":       s.cfg.Limits.CleanupTimeout.String(),
		"per_run_only":          true,
		"cross_run_quota":       "NONE: limits are per invocation and in memory only. No cumulative cost or durability is promised across manual invocations.",
		"byte_wal_cloud_quotas": "NONE: relation, index and WAL growth are not capped here. They are observed only in a later approved run; otherwise UNKNOWN.",
	}
}

// --- HTTP accounting and pacing -------------------------------------------

// chargeAttempt is called BEFORE every transport attempt, including retries.
func (s *SimpleBackfill) chargeAttempt(path string, limit int, isRetry bool) error {
	if s.http.Attempts+1 > s.cfg.Limits.MaxAttempts {
		return fmt.Errorf("%w: max_http_attempts %d", ErrAttemptCapExceeded, s.cfg.Limits.MaxAttempts)
	}
	if isRetry && s.http.Retries+1 > s.cfg.Limits.MaxRetries {
		return fmt.Errorf("%w: max_http_retries %d", ErrAttemptCapExceeded, s.cfg.Limits.MaxRetries)
	}
	w, _, err := WeightFor(path, limit)
	if err != nil {
		return err
	}
	s.http.Attempts++
	if isRetry {
		s.http.Retries++
	}
	s.http.ModelWeight += w
	return nil
}

// Instrument wires the per-run accounting into the venue client: attempts are
// charged BEFORE every transport Do, weight headers are recorded as
// IP-cumulative observations, and a Retry-After hint is either waited in FULL
// or refused when the remaining run time cannot cover it.
func (s *SimpleBackfill) Instrument(ctx context.Context) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = s.now().Add(s.cfg.Limits.WholeRunTimeout)
	}
	s.instrument(ctx, deadline)
}

// instrument wires the accounting into the real public client.
func (s *SimpleBackfill) instrument(ctx context.Context, deadline time.Time) {
	pc, ok := s.client.(*PublicClient)
	if !ok {
		return
	}
	// SRT-06: the attempt cap is charged first, so a refused attempt never
	// sleeps, and the minimum spacing is then enforced at this COMMON pre-Do
	// boundary. Because every request — first call, retry, and the first call
	// of the next stream — passes through here, a stream transition can no
	// longer skip the spacing, and there is no second outer sleep to double it.
	pc.OnAttempt = func(path string, limit int, _ int, isRetry bool) error {
		if err := s.chargeAttempt(path, limit, isRetry); err != nil {
			return err
		}
		return s.spaceBeforeDo(ctx)
	}
	pc.OnWeightHeaders = func(_ string, headers map[string]string) error {
		for k, v := range headers {
			s.http.ObservedIPHeader[k] = v
		}
		return nil
	}
	pc.RetryDelay = func(_ string, serverHint, localBackoff time.Duration) (time.Duration, error) {
		wait := localBackoff
		if serverHint > wait {
			wait = serverHint
		}
		// Wait the FULL requested delay, or stop: never retry earlier.
		if remaining := time.Until(deadline); wait >= remaining {
			return 0, fmt.Errorf("%w: server asked for %s, only %s remains",
				ErrRetryHintBeyondDeadline, wait, remaining)
		}
		return wait, nil
	}
}

// spaceBeforeDo enforces the configured minimum spacing immediately before a
// transport Do. It waits only for the time that is actually still missing
// since the previous Do, never before the first one, and the wait is
// cancelable through the run context.
func (s *SimpleBackfill) spaceBeforeDo(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	min := s.cfg.Limits.MinRequestSpacing
	if min <= 0 {
		s.lastDoAt = time.Now()
		return nil
	}
	if !s.lastDoAt.IsZero() {
		if elapsed := time.Since(s.lastDoAt); elapsed < min {
			s.http.SpacingWaits++
			if err := s.sleep(ctx, min-elapsed); err != nil {
				return err
			}
		}
	}
	s.lastDoAt = time.Now()
	return nil
}

// opBound is the per-operation CLIENT deadline. It is the statement bound plus
// a small grace, so the server-side statement_timeout normally fires first and
// reports a precise error, while nothing — BEGIN, COMMIT, row iteration — can
// hang unbounded if the server never answers.
func (s *SimpleBackfill) opBound() time.Duration {
	return s.cfg.Limits.StatementTimeout + time.Second
}

func (s *SimpleBackfill) coarsest() Timeframe {
	out := TF1m
	for _, code := range s.cfg.Aggregation.Timeframes {
		if tf, err := ParseTimeframe(code); err == nil && tf.Duration > out.Duration {
			out = tf
		}
	}
	return out
}

// coverageOf classifies a stream's source coverage honestly.
func coverageOf(expected, present, missing int, refused bool, unknown bool) string {
	switch {
	case unknown:
		return "UNKNOWN"
	case refused && present == 0:
		return "UNAVAILABLE"
	case expected == 0:
		// Funding: the venue decides, so completeness is not ours to claim.
		return "UNKNOWN"
	case missing == 0 && present > 0:
		return "COMPLETE"
	case present == 0:
		return "UNAVAILABLE"
	default:
		return "PARTIAL"
	}
}

// --- session and schema proof ---------------------------------------------

// SimpleSession is one proven connection: identity, time zone, schema and the
// cooperating-writer lock are all verified on it, and every transaction runs
// on it.
type SimpleSession struct {
	conn    *pgx.Conn
	cfg     *SimpleBackfillConfig
	facts   map[string]string
	hasLock bool
}

// Facts returns the verified session facts for the report.
func (s *SimpleSession) Facts() map[string]string { return s.facts }

// ProveSession verifies the connected identity exactly, pins the session time
// zone to UTC, validates the approved schema READ-ONLY and takes the
// cooperating-writer lock. Every step is bounded by ctx.
func ProveSession(ctx context.Context, conn *pgx.Conn, cfg *SimpleBackfillConfig, migrationSHA string) (*SimpleSession, error) {
	s := &SimpleSession{conn: conn, cfg: cfg, facts: map[string]string{}}
	// SRT-05: every step below carries its OWN client deadline, including the
	// row scan, so no proof step can hang on a server that never answers. The
	// whole-run context remains in force as the outer bound.
	op := cfg.Limits.StatementTimeout + time.Second
	if _, err := statementBoundMS(cfg.Limits.StatementTimeout); err != nil {
		return nil, err
	}

	var db, role string
	if err := withOp(ctx, op, func(c context.Context) error {
		return conn.QueryRow(c, `SELECT current_database(), current_user`).Scan(&db, &role)
	}); err != nil {
		return nil, fmt.Errorf("session identity: %w", sanitizedDBError(err))
	}
	// EXACT comparison: a database or role identity is case-sensitive.
	if db != cfg.Target.Database || role != cfg.Target.Role {
		return nil, ErrSessionIdentityMismatch
	}
	s.facts["connected_identity_matches_allowlist"] = "true"

	if err := withOp(ctx, op, func(c context.Context) error {
		_, e := conn.Exec(c, `SET SESSION TIME ZONE 'UTC'`)
		return e
	}); err != nil {
		return nil, fmt.Errorf("set session time zone: %w", sanitizedDBError(err))
	}
	var tz string
	if err := withOp(ctx, op, func(c context.Context) error {
		return conn.QueryRow(c, `SHOW timezone`).Scan(&tz)
	}); err != nil {
		return nil, fmt.Errorf("show timezone: %w", sanitizedDBError(err))
	}
	if tz != "UTC" {
		return nil, fmt.Errorf("%w: %s", ErrSessionTimeZone, tz)
	}
	s.facts["session_timezone"] = tz

	// Schema proof: READ-ONLY. No migrator, no ensureTable, no DDL.
	var checksum string
	err := withOp(ctx, op, func(c context.Context) error {
		return conn.QueryRow(c,
			`SELECT checksum FROM schema_migrations WHERE version = $1`, MarketMigrationVersion).Scan(&checksum)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: 0004_market_data.sql is absent", ErrSchemaNotApproved)
	}
	if err != nil {
		return nil, fmt.Errorf("read schema state: %w", sanitizedDBError(err))
	}
	if !strings.EqualFold(checksum, migrationSHA) {
		return nil, fmt.Errorf("%w: applied checksum differs from the approved migration", ErrSchemaNotApproved)
	}
	s.facts["migration_0004_checksum_matches"] = "true"
	var tables int
	if err := withOp(ctx, op, func(c context.Context) error {
		return conn.QueryRow(c,
			`SELECT count(*) FROM pg_tables WHERE schemaname='public' AND tablename = ANY($1)`,
			expectedMarketTables).Scan(&tables)
	}); err != nil {
		return nil, fmt.Errorf("inspect tables: %w", sanitizedDBError(err))
	}
	if tables != len(expectedMarketTables) {
		return nil, fmt.Errorf("%w: %d of %d market tables present", ErrSchemaNotApproved, tables, len(expectedMarketTables))
	}
	s.facts["market_tables_present"] = fmt.Sprintf("%d", tables)

	// Cooperating single-writer lock, with a bounded wait.
	lockCtx, cancel := context.WithTimeout(ctx, cfg.Limits.LockWaitTimeout)
	defer cancel()
	var locked bool
	if err := conn.QueryRow(lockCtx, `SELECT pg_try_advisory_lock($1)`, simpleWriterLockKey).Scan(&locked); err != nil {
		return nil, fmt.Errorf("writer lock: %w", sanitizedDBError(err))
	}
	if !locked {
		return nil, ErrWriterLockBusy
	}
	s.hasLock = true
	s.facts["cooperating_writer_lock"] = "held"
	return s, nil
}

// Cleanup releases the lock on a SEPARATE short context, so an expired run
// still unlocks. It returns what actually happened, and the caller must only
// declare success after reading it.
func (s *SimpleSession) Cleanup(timeout time.Duration) map[string]string {
	out := map[string]string{}
	if s == nil || s.conn == nil {
		out["cleanup"] = "nothing to release"
		return out
	}
	// Each cleanup step gets its OWN short context on the SAME connection, so
	// an expired run still releases and a slow unlock cannot eat the close.
	step := func(fn func(context.Context) error) error {
		c, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return fn(c)
	}
	if s.hasLock {
		var released bool
		if err := step(func(c context.Context) error {
			return s.conn.QueryRow(c, `SELECT pg_advisory_unlock($1)`, simpleWriterLockKey).Scan(&released)
		}); err != nil {
			out["advisory_unlock"] = "FAILED: " + SafeErrorMessage(err)
		} else if !released {
			out["advisory_unlock"] = "FAILED: the lock was not held by this session"
		} else {
			out["advisory_unlock"] = "released"
			s.hasLock = false
		}
	} else {
		out["advisory_unlock"] = "not held"
	}
	if err := step(func(c context.Context) error { return s.conn.Close(c) }); err != nil {
		out["connection_close"] = "FAILED: " + SafeErrorMessage(err)
	} else {
		out["connection_close"] = "closed"
	}
	return out
}

// CleanupOK reports whether every cleanup step succeeded.
func CleanupOK(results map[string]string) bool {
	for _, v := range results {
		if strings.HasPrefix(v, "FAILED") {
			return false
		}
	}
	return true
}

// --- the write path --------------------------------------------------------

// simpleBatch is one transaction's worth of work.
type simpleBatch struct {
	id     string
	series SeriesIdentity
	stream StreamKind
	period string
	// fromOpen and toClose are the PAGE window, recorded on the batch audit
	// row so that a page which produced only gaps is still traceable.
	fromOpen time.Time
	toClose  time.Time
	// verifiedClose is VERIFIED progress, and the only thing a checkpoint may
	// be advanced to. It stays zero when nothing was verified, so a gap-only
	// or refused page never moves a watermark.
	verifiedClose time.Time

	trade   []TradeCandle
	mark    []MarkCandle
	funding []FundingEvent
	oi      []OpenInterestObservation
	oiAggs  []OpenInterestAggregate

	gaps        []Gap
	resolveOpen []time.Time
}

// writeBatch runs ONE transaction on the proven connection.
//
// The actual effect is determined INSIDE the transaction, before COMMIT. If
// the running total would exceed the row cap, the ENTIRE batch — its data
// rows, its metadata, its checkpoint and its gap resolutions — is rolled back,
// and earlier committed batches are kept.
func (s *SimpleBackfill) writeBatch(ctx context.Context, sess *SimpleSession, b simpleBatch) (SimpleRowCount, error) {
	var eff SimpleRowCount

	// SRT-02: every record is validated against its own rules, the batch scope
	// and the EXPLICIT window before a single row is written. Nothing from this
	// batch is persisted if any record fails.
	if err := s.admit(b); err != nil {
		return eff, err
	}
	if sess == nil || sess.conn == nil {
		// Validation above still ran; there is simply no proven connection to
		// write through. This is reported, never counted as stored rows.
		s.noSession = true
		return eff, nil
	}
	// SRT-05: the server-side bound must be expressible in whole milliseconds,
	// because PostgreSQL reads 0 as UNLIMITED.
	boundMS, err := statementBoundMS(s.cfg.Limits.StatementTimeout)
	if err != nil {
		return eff, err
	}
	op := s.opBound()

	// SRT-05: BEGIN carries its own client deadline; SET LOCAL cannot bound it.
	var tx pgx.Tx
	if err := withOp(ctx, op, func(c context.Context) error {
		var berr error
		tx, berr = sess.conn.Begin(c)
		return berr
	}); err != nil {
		return eff, fmt.Errorf("begin: %w", sanitizedDBError(err))
	}
	committed := false
	defer func() {
		if !committed {
			// Rollback on a short, independent context so an expired run
			// still rolls back.
			rctx, cancel := context.WithTimeout(context.Background(), s.cfg.Limits.CleanupTimeout)
			defer cancel()
			_ = tx.Rollback(rctx)
		}
	}()

	// Per-transaction statement bound; never a persistent role change. It is an
	// ADDITIONAL defence, not the only bound: each operation below also carries
	// its own client deadline.
	if err := withOp(ctx, op, func(c context.Context) error {
		_, e := tx.Exec(c, fmt.Sprintf(`SET LOCAL statement_timeout = %d`, boundMS))
		return e
	}); err != nil {
		return eff, fmt.Errorf("set local statement_timeout: %w", sanitizedDBError(err))
	}

	if s.txProbe != nil {
		if err := s.txProbe(ctx, tx); err != nil {
			return eff, err
		}
	}

	var (
		existed  bool
		seriesID int64
	)
	if err := withOp(ctx, op, func(c context.Context) error {
		var e error
		existed, e = seriesExistsTx(c, tx, b.series)
		return e
	}); err != nil {
		return eff, err
	}
	if err := withOp(ctx, op, func(c context.Context) error {
		var e error
		seriesID, e = seriesIDTx(c, tx, b.series, true)
		return e
	}); err != nil {
		return eff, err
	}
	if !existed {
		eff.IdentityRows++
	}

	for _, c := range b.trade {
		var ins, dup, corr int
		if err := withOp(ctx, op, func(cx context.Context) error {
			var e error
			ins, dup, corr, e = upsertTradeCandle(cx, tx, seriesID, c, b.id)
			return e
		}); err != nil {
			return eff, err
		}
		eff.NewRecords += ins - corr // a correction is counted once, as a revision
		eff.Corrections += corr
		eff.CorrectionAudit += corr
		eff.Duplicates += dup
	}
	for _, c := range b.mark {
		var ins, dup, corr int
		if err := withOp(ctx, op, func(cx context.Context) error {
			var e error
			ins, dup, corr, e = upsertMarkCandle(cx, tx, seriesID, c, b.id)
			return e
		}); err != nil {
			return eff, err
		}
		eff.NewRecords += ins - corr
		eff.Corrections += corr
		eff.CorrectionAudit += corr
		eff.Duplicates += dup
	}
	// SRT-04: a changed settled funding value is NOT an unchanged duplicate. An
	// identical event is a NO-OP; a changed one becomes an append-only revision
	// on the approved table's existing revision columns. There is no
	// correction-audit table for funding, so CorrectionAudit is NOT incremented
	// here: the superseded revision itself is the preserved history.
	for _, e := range b.funding {
		var ins, dup, corr int
		if err := withOp(ctx, op, func(cx context.Context) error {
			var er error
			ins, dup, corr, er = upsertFundingEventRevisioned(cx, tx, e, b.id)
			return er
		}); err != nil {
			return eff, err
		}
		eff.NewRecords += ins - corr
		eff.Corrections += corr
		eff.Duplicates += dup
	}
	for _, o := range b.oi {
		var ins, dup, corr int
		if err := withOp(ctx, op, func(cx context.Context) error {
			var e error
			ins, dup, corr, e = upsertOIObservationRevisioned(cx, tx, o, b.id)
			return e
		}); err != nil {
			return eff, err
		}
		eff.NewRecords += ins - corr
		eff.Corrections += corr
		eff.Duplicates += dup
	}
	// SRT-04: the approved aggregates table has no revision column, so a
	// changed derived value fails CLOSED instead of overwriting or being
	// miscounted as a duplicate.
	for _, a := range b.oiAggs {
		var ins, dup int
		if err := withOp(ctx, op, func(c context.Context) error {
			var e error
			ins, dup, e = upsertOIAggregateChecked(c, tx, a)
			return e
		}); err != nil {
			return eff, err
		}
		eff.NewRecords += ins
		eff.Duplicates += dup
	}
	for _, g := range b.gaps {
		var n int
		if err := withOp(ctx, op, func(c context.Context) error {
			var e error
			n, e = recordGapTx(c, tx, seriesID, Batch{ID: b.id, Series: b.series, Stream: b.stream}, g)
			return e
		}); err != nil {
			return eff, err
		}
		eff.GapRows += n
	}
	// Gap repair, in the SAME transaction as the data that proves it, scoped
	// to this stream, kind and frame. Only the windows ACTUALLY supplied by
	// this batch are resolved; no gap row is ever deleted.
	if len(b.resolveOpen) > 0 {
		var n int
		if err := withOp(ctx, op, func(c context.Context) error {
			var e error
			n, e = resolveGapsTx(c, tx, seriesID, Batch{
				ID: b.id, Series: b.series, Stream: b.stream, OpenInterestPeriod: b.period,
			}, b.resolveOpen)
			return e
		}); err != nil {
			return eff, err
		}
		eff.GapResolutions += n
	}

	// --- the row cap decision, inside the transaction ---
	if total := s.totals.Capped() + eff.Capped(); total > s.cfg.Limits.MaxDataRowsPerRun {
		return SimpleRowCount{}, fmt.Errorf("%w: this batch would bring the run to %d rows, cap is %d",
			ErrRowCapExceeded, total, s.cfg.Limits.MaxDataRowsPerRun)
	}

	if err := withOp(ctx, op, func(c context.Context) error {
		return recordBatchTx(c, tx, seriesID, Batch{
			ID: b.id, Series: b.series, Stream: b.stream,
			FromOpen: b.fromOpen, ToCloseExclusive: b.toClose, RowCount: eff.Capped(),
		}, s.http.ObservedIPHeader, s.now())
	}); err != nil {
		return eff, err
	}
	eff.AuditRows++

	// Checkpoint = max(existing, verified progress). advanceWatermarkTx only
	// moves forward, and an overlapping rerun is accepted as a no-op.
	if !b.verifiedClose.IsZero() {
		werr := withOp(ctx, op, func(c context.Context) error {
			return advanceWatermarkTx(c, tx, seriesID, b.stream, Watermark{
				Series: b.series, Stream: b.stream,
				LastCompleteCloseExclusive: b.verifiedClose, LastBatchID: b.id,
			})
		})
		if werr != nil && !errors.Is(werr, ErrWatermarkBackwards) {
			return eff, werr
		} else if werr == nil {
			eff.CheckpointRows++
		}
	}

	// SRT-05: COMMIT carries its own client deadline too; SET LOCAL
	// statement_timeout does not bound the commit round trip.
	var cerr error
	func() {
		cctx, ccancel := context.WithTimeout(ctx, op)
		defer ccancel()
		cerr = tx.Commit(cctx)
	}()
	if s.commitFault != nil {
		if fault := s.commitFault(); fault != nil {
			// The commit above really happened; only its acknowledgement is
			// being simulated as lost.
			cerr = fault
		}
	}
	if err := cerr; err != nil {
		// A lost acknowledgement is UNKNOWN, not a failure to retry blindly.
		if isLostAckError(err) {
			return eff, fmt.Errorf("%w (batch %s)", ErrUnknownCommitOutcome, b.id)
		}
		return eff, fmt.Errorf("commit: %w", sanitizedDBError(err))
	}
	committed = true
	s.totals.add(eff)
	return eff, nil
}

// isLostAckError lives in simple_write.go: review round r2 (SRT-07) replaced
// the message-substring allowlist with typed errors.Is/As classification.

// RerunContract documents what a rerun is, in one place.
const RerunContract = "A rerun is the SAME command with the SAME --from/--to. There is no replay mode, no run " +
	"identity lifecycle and no authorization state. Unchanged records are a NO-OP, a changed payload becomes an " +
	"append-only correction revision, and the checkpoint is max(existing, verified progress) so it never moves " +
	"backwards. An overlapping rerun is accepted, and a needed gap repair is never skipped because an older " +
	"watermark already sits at the end of the window. A crashed transaction rolls back; earlier commits are kept; " +
	"a lost commit acknowledgement is reported UNKNOWN and nothing is retried blindly."

// sortedOpens turns a presence set into ordered window opens.
func sortedOpens(present map[int64]bool) []time.Time {
	out := make([]time.Time, 0, len(present))
	for ms := range present {
		out = append(out, time.UnixMilli(ms).UTC())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}
