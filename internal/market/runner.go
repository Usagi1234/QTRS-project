package market

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// BoundedRunner executes ONE fixed, Owner-chosen UTC window for all four
// series, under hard resource ceilings, with every row, bar, gap and
// checkpoint provably inside that window.
//
// It exists because the general Collector derives its start from "now minus
// days" and may advance past it from a stored watermark, so it cannot enforce
// one chosen midnight-to-midnight day (review finding NMD-02). The runner
// reuses everything else: the same venue client, the same aggregation, the
// same store writers, the same identity and precision rules.
//
// Modes:
//
//	ModePlan    — no network, no writes: validate the window, the limits and
//	              the budget, and report what a run would do.
//	ModeExecute — fetch and (when authorized) write the window once.
//	ModeReplay  — re-read the SAME completed window once more, expecting all
//	              duplicates, with no watermark movement in either direction.
type RunnerMode string

const (
	ModePlan    RunnerMode = "plan"
	ModeExecute RunnerMode = "execute"
	ModeReplay  RunnerMode = "replay"
)

var (
	// ErrRunnerConfig is returned for an unusable runner configuration.
	ErrRunnerConfig = errors.New("market: bounded runner configuration is invalid")
	// ErrReplayNotPermitted is returned when a permit forbids replay.
	ErrReplayNotPermitted = errors.New("market: replay is not permitted for this run")
	// ErrStreamUnavailable reports, as a structured result rather than a
	// silent drop, that the venue could not serve part of the window.
	ErrStreamUnavailable = errors.New("market: venue could not serve the requested window")
)

// Availability records, per stream, what the venue actually served. It is the
// honest replacement for silently swallowing an empty batch (NMD-07).
type Availability struct {
	Stream StreamKind `json:"stream"`
	// Expected is the number of windows the API's own semantics imply for the
	// interval: 1m bars for candles, period-sized windows for open interest.
	// Funding has NO expected count, because the venue decides when it
	// settles; absence is therefore never reported as a gap.
	Expected int `json:"expected_windows"`
	// Present is how many of those the venue served.
	Present int `json:"present"`
	// Missing lists the window opens the venue did not serve.
	Missing []time.Time `json:"missing_window_opens,omitempty"`
	// Refused records windows the venue explicitly rejected (for example an
	// out-of-retention open-interest window).
	Refused []FixedWindow `json:"refused_windows,omitempty"`
	// GapsPersisted is how many gap rows were written. It is 0 when writes
	// are not authorized, in which case Unavailability is returned instead.
	GapsPersisted int `json:"gaps_persisted"`
	// GapsResolved is how many previously recorded gaps this run filled and
	// marked resolved.
	GapsResolved int `json:"gaps_resolved"`
	// Complete is true only when Expected > 0 and nothing is missing.
	Complete bool `json:"complete"`
	// Note explains a partial or unavailable result.
	Note string `json:"note,omitempty"`
}

// RunnerResult is the full bounded-run report.
type RunnerResult struct {
	Mode             RunnerMode     `json:"mode"`
	RunID            string         `json:"run_id"`
	Window           string         `json:"window"`
	TargetClass      TargetClass    `json:"target_class"`
	WritesAuthorized bool           `json:"writes_authorized"`
	Streams          []StreamStats  `json:"streams"`
	Availability     []Availability `json:"availability"`
	Ledger           map[string]any `json:"resource_accounting"`
	// JournalPath is the durable usage record (path only, no secrets inside).
	JournalPath string `json:"journal_path,omitempty"`
	// JournalFirstUse is true when this process created the record.
	JournalFirstUse bool `json:"journal_first_use"`
	// JournalDurabilityFailed reports a latched journal write/fsync/close
	// failure. A run with this set is never COMPLETED.
	JournalDurabilityFailed bool `json:"journal_durability_failed"`
	// JournalInFlight reports durable reservations still recorded as in
	// flight, which means manual recovery is required.
	JournalInFlight bool `json:"journal_in_flight"`
	// CoverageComplete is true only when EVERY enabled stream reported a
	// complete window. Review finding BR-08: an overall COMPLETED outcome
	// describes execution, never source coverage.
	CoverageComplete bool     `json:"coverage_complete"`
	StartedUTC       string   `json:"started_utc"`
	EndedUTC         string   `json:"ended_utc"`
	Outcome          string   `json:"outcome"`
	StopCause        string   `json:"stop_cause,omitempty"`
	Notes            []string `json:"notes"`
}

// RunnerConfig is everything the runner needs. Nothing here can authorize a
// write: that is the permit's job, and the permit is validated by the Store.
type RunnerConfig struct {
	Mode   RunnerMode
	Window FixedWindow
	RunID  string

	Cfg    *FuturesConfig
	Client VenueClient
	Sink   BatchSink

	// Budget ceilings. In execute and replay mode every ceiling must be set.
	Budget Budget
	// PriorUsage carries what an earlier attempt of the SAME run and window
	// consumed. It is OPTIONAL and advisory only: the durable journal is the
	// authority, and a usage file can never grant credit (review finding
	// BR-01).
	PriorUsage *Usage
	// JournalDir is the owner-only directory holding the durable run journal.
	// Execute and replay modes REQUIRE it: usage is persisted there before any
	// irreversible work, and a crash-suspect record fails closed.
	JournalDir string
	// Identity binds the journal and the permit to this run.
	Permit *ExecutionPermit

	// KlineLimit and OpenInterestLimit are per-endpoint, because the
	// endpoints do not share a maximum.
	KlineLimit        int
	OpenInterestLimit int
	FundingLimit      int

	Now   func() time.Time
	Sleep func(context.Context, time.Duration) error
	Logf  func(string, ...any)
}

// BoundedRunner is stateless between runs; construct one per run.
type BoundedRunner struct {
	cfg      RunnerConfig
	journal  *Journal
	firstUse bool
	ledger   *Ledger
	avail    map[StreamKind]*Availability
	// refused records window opens the venue explicitly rejected, per stream,
	// so they are recorded once with the specific reason and are not also
	// reported as ordinary missing bars.
	refused map[StreamKind]map[int64]bool
}

// NewBoundedRunner validates everything that can be validated without the
// network or the database.
func NewBoundedRunner(cfg RunnerConfig) (*BoundedRunner, error) {
	if cfg.Cfg == nil {
		return nil, fmt.Errorf("%w: configuration is required", ErrRunnerConfig)
	}
	if err := cfg.Cfg.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.RunID) == "" {
		return nil, fmt.Errorf("%w: run identifier is required", ErrRunnerConfig)
	}
	switch cfg.Mode {
	case ModePlan, ModeExecute, ModeReplay:
	default:
		return nil, fmt.Errorf("%w: unknown mode %q", ErrRunnerConfig, cfg.Mode)
	}
	if cfg.Mode != ModePlan && cfg.Client == nil {
		return nil, fmt.Errorf("%w: a venue client is required", ErrRunnerConfig)
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.KlineLimit <= 0 {
		cfg.KlineLimit = cfg.Cfg.Backfill.BatchLimit
	}
	if cfg.OpenInterestLimit <= 0 {
		// Never inherited from the kline batch limit.
		spec, err := EndpointSpecFor(PathOpenInterestHist)
		if err != nil {
			return nil, err
		}
		cfg.OpenInterestLimit = spec.MaxLimit
	}
	if cfg.FundingLimit <= 0 {
		cfg.FundingLimit = 1000
	}
	for path, limit := range map[string]int{
		PathKlines:           cfg.KlineLimit,
		PathMarkPriceKlines:  cfg.KlineLimit,
		PathFundingRate:      cfg.FundingLimit,
		PathOpenInterestHist: cfg.OpenInterestLimit,
	} {
		if err := ValidateLimit(path, limit); err != nil {
			return nil, err
		}
	}

	// The window must be a closed, complete, aligned interval, no longer than
	// one UTC day for anything this build can execute.
	lim := WindowLimits{
		Coarsest:       coarsestOf(cfg.Cfg),
		Max:            MaxSmallBackfillWindow,
		Now:            cfg.Now(),
		FinalityMargin: cfg.Cfg.Cadence.FinalityMargin,
	}
	if err := cfg.Window.Validate(lim); err != nil {
		return nil, err
	}

	r := &BoundedRunner{cfg: cfg, avail: map[StreamKind]*Availability{},
		refused: map[StreamKind]map[int64]bool{}}
	if cfg.Mode == ModePlan {
		return r, nil
	}

	if err := cfg.Budget.Validate(); err != nil {
		return nil, err
	}
	// Durable accounting BEFORE any irreversible work (review finding BR-01).
	if strings.TrimSpace(cfg.JournalDir) == "" {
		return nil, ErrJournalRequired
	}
	identity := RunIdentity{
		RunID: cfg.RunID, Window: cfg.Window, Budget: cfg.Budget,
		Streams: enabledStreams(cfg.Cfg),
	}
	if cfg.Permit != nil {
		identity.ApprovalID = cfg.Permit.ApprovalID
		identity.TargetFingerprint = cfg.Permit.TargetFingerprint
		identity.ConfigSHA256 = cfg.Permit.ConfigSHA256
		identity.MigrationSHA256 = cfg.Permit.MigrationSHA256
		if !cfg.Permit.ReplayAllowed && cfg.Mode == ModeReplay {
			return nil, ErrReplayNotPermitted
		}
		// Reconcile the ACTUAL runtime choices with the manifest before any
		// work, not only later at the write boundary (review finding BR-03).
		if err := reconcileRuntimeToPermit(cfg); err != nil {
			return nil, err
		}
	}
	phase := PhaseExecute
	if cfg.Mode == ModeReplay {
		phase = PhaseReplay
	}
	journal, firstUse, err := OpenJournal(cfg.JournalDir, identity, phase, time.Now())
	if err != nil {
		return nil, err
	}
	r.journal = journal
	r.firstUse = firstUse

	// The journal is the authority. A supplied usage file may only agree with
	// it; it can never grant credit or replace it.
	prior := journal.RestoredUsage(cfg.RunID, cfg.Window.String())
	if cfg.PriorUsage != nil {
		if cfg.PriorUsage.RunID != cfg.RunID || cfg.PriorUsage.Window != cfg.Window.String() {
			_ = journal.Release()
			return nil, fmt.Errorf("%w: supplied usage belongs to another run or window",
				ErrAmbiguousContinuation)
		}
		if usageExceeds(*cfg.PriorUsage, *prior) {
			_ = journal.Release()
			return nil, fmt.Errorf("%w: supplied usage claims more than the durable journal records",
				ErrAmbiguousContinuation)
		}
	}
	ledger, err := NewLedger(cfg.Budget, cfg.RunID, cfg.Window, prior, time.Now())
	if err != nil {
		_ = journal.Release()
		return nil, err
	}
	ledger.AttachJournal(journal)
	r.ledger = ledger
	return r, nil
}

// reconcileRuntimeToPermit refuses a run whose actual configured streams or
// aggregate choice differ from the approved manifest, and whose budget is not
// the approved one.
func reconcileRuntimeToPermit(cfg RunnerConfig) error {
	p := cfg.Permit
	for _, s := range enabledStreams(cfg.Cfg) {
		if !p.CoversStream(s) {
			return fmt.Errorf("%w: configuration enables stream %q, which the permit does not cover",
				ErrPermitMismatch, s)
		}
	}
	for _, s := range p.Streams {
		if !streamEnabled(cfg.Cfg, s) {
			return fmt.Errorf("%w: the permit covers stream %q, which the configuration does not enable",
				ErrPermitMismatch, s)
		}
	}
	if cfg.Cfg.Collection.PersistAggregates != p.PersistAggregates {
		return fmt.Errorf("%w: configuration persist_aggregates=%t, permit=%t",
			ErrPermitMismatch, cfg.Cfg.Collection.PersistAggregates, p.PersistAggregates)
	}
	if BudgetFingerprint(cfg.Budget) != BudgetFingerprint(p.Budget) {
		return fmt.Errorf("%w: the budget in force is not the approved one", ErrPermitMismatch)
	}
	return nil
}

func streamEnabled(cfg *FuturesConfig, s StreamKind) bool {
	switch s {
	case StreamTradeCandles:
		return cfg.Collection.TradeCandles
	case StreamMarkCandles:
		return cfg.Collection.MarkCandles
	case StreamFunding:
		return cfg.Collection.FundingEvents
	case StreamOpenInterest:
		return cfg.Collection.OpenInterest
	}
	return false
}

// enabledStreams lists the streams the configuration turns on, so the journal
// identity reflects what the run may touch.
func enabledStreams(cfg *FuturesConfig) []StreamKind {
	var out []StreamKind
	if cfg.Collection.TradeCandles {
		out = append(out, StreamTradeCandles)
	}
	if cfg.Collection.MarkCandles {
		out = append(out, StreamMarkCandles)
	}
	if cfg.Collection.FundingEvents {
		out = append(out, StreamFunding)
	}
	if cfg.Collection.OpenInterest {
		out = append(out, StreamOpenInterest)
	}
	return out
}

// usageExceeds reports whether a is larger than b in any dimension.
func usageExceeds(a, b Usage) bool {
	return a.LogicalCalls > b.LogicalCalls || a.HTTPAttempts > b.HTTPAttempts ||
		a.Retries > b.Retries || a.ReservedWeight > b.ReservedWeight ||
		a.DataRows > b.DataRows || a.RevisionRows > b.RevisionRows ||
		a.MetadataRows > b.MetadataRows || a.Queries > b.Queries ||
		a.EstimatedBytes > b.EstimatedBytes || a.Elapsed > b.Elapsed
}

// Ledger exposes the budget in force, so the store can be bound to it.
func (r *BoundedRunner) Ledger() *Ledger { return r.ledger }

// Journal exposes the durable record, for the receipt (path only).
func (r *BoundedRunner) Journal() *Journal { return r.journal }

// FirstUse reports whether this process created the journal record.
func (r *BoundedRunner) FirstUse() bool { return r.firstUse }

// Finish closes the journal cleanly, so the same run cannot execute twice, and
// releases the single-writer lock. Always call it from a defer.
func (r *BoundedRunner) Finish(completed bool) error {
	if r.journal == nil {
		return nil
	}
	// A latched durability failure means the phase may NOT be marked clean.
	if derr := r.ledger.DurabilityError(); derr != nil {
		relErr := r.journal.Release()
		if relErr != nil {
			return relErr
		}
		return derr
	}
	var closeErr error
	if completed {
		closeErr = r.journal.Close(r.ledger.Snapshot().Elapsed, time.Now())
	}
	relErr := r.journal.Release()
	if closeErr != nil {
		return closeErr
	}
	return relErr
}

func coarsestOf(cfg *FuturesConfig) Timeframe {
	out := TF1m
	for _, code := range cfg.Collection.AggregateTimeframes {
		if tf, err := ParseTimeframe(code); err == nil && tf.Duration > out.Duration {
			out = tf
		}
	}
	return out
}

// Plan reports what a run would do, without any network or database access.
func (r *BoundedRunner) Plan() RunnerResult {
	res := RunnerResult{
		Mode: ModePlan, RunID: r.cfg.RunID, Window: r.cfg.Window.String(),
		StartedUTC: r.cfg.Now().Format(time.RFC3339Nano),
		Outcome:    "PLAN_ONLY",
		Notes: []string{
			"No network call and no database statement was issued by this plan.",
			BudgetContract,
		},
	}
	est := r.EstimateRows()
	res.Ledger = map[string]any{"estimated_rows": est}
	res.EndedUTC = r.cfg.Now().Format(time.RFC3339Nano)
	return res
}

// WindowRowEstimate is the per-window row arithmetic, reconciled against all
// ten persisted tables (review finding NMD-03).
type WindowRowEstimate struct {
	TradeCandles1m         int            `json:"trade_candles_1m"`
	MarkCandles1m          int            `json:"mark_candles_1m"`
	OpenInterestMax        int            `json:"open_interest_observations_upper_bound"`
	CandleAggregates       int            `json:"candle_aggregates_both_series"`
	OIAggregates           int            `json:"open_interest_aggregates"`
	PerTimeframe           map[string]int `json:"candle_aggregates_per_timeframe_per_series"`
	LogicalDataRowsMax     int            `json:"logical_data_rows_upper_bound"`
	FundingEvents          string         `json:"funding_events"`
	SeriesIdentities       int            `json:"series_identity_rows"`
	WatermarkRows          int            `json:"watermark_rows_upper_bound"`
	WatermarkNote          string         `json:"watermark_note"`
	NominalLogicalRequests int            `json:"nominal_first_pass_logical_requests"`
	ModelReservedWeight    int            `json:"model_reserved_weight_unverified_table"`
	WeightModelNote        string         `json:"weight_model_note"`
	// MaxPlannedBatchRows is the largest single-batch reservation this plan
	// will request, so max_batch_rows can be set feasibly (review finding
	// BR-08: a 1440-row batch did not fit the proposed 1500 cap).
	MaxPlannedBatchRows int    `json:"max_planned_batch_rows"`
	MetadataNote        string `json:"metadata_note"`
}

// largestBatchPlan is the biggest reservation one batch can ask for: its data
// rows plus the fixed metadata rows (identity, watermark, audit).
func (e WindowRowEstimate) largestBatchPlan(klineLimit, barsInWindow int) int {
	rows := klineLimit
	if barsInWindow > 0 && barsInWindow < rows {
		rows = barsInWindow
	}
	if rows <= 0 {
		rows = barsInWindow
	}
	return rows + 3
}

// nominalRequestModel computes the first-pass logical request count for the
// window and the weight the recorded table would pre-charge for it. Both are
// derived from the configured limits, never hardcoded (review finding BR-08).
func (r *BoundedRunner) nominalRequestModel() (requests, weight int) {
	w := r.cfg.Window
	cfg := r.cfg.Cfg
	add := func(path string, n, limit int) {
		if n <= 0 {
			return
		}
		requests += n
		if per, _, err := WeightFor(path, limit); err == nil {
			weight += n * per
		}
	}
	if cfg.Collection.TradeCandles {
		add(PathKlines, chunkCount(w.ExpectedBars(TF1m), r.cfg.KlineLimit), r.cfg.KlineLimit)
	}
	if cfg.Collection.MarkCandles {
		add(PathMarkPriceKlines, chunkCount(w.ExpectedBars(TF1m), r.cfg.KlineLimit), r.cfg.KlineLimit)
	}
	if cfg.Collection.OpenInterest {
		if tf, err := ParseTimeframe(cfg.Backfill.OpenInterestPeriod); err == nil {
			add(PathOpenInterestHist, chunkCount(w.ExpectedBars(tf), r.cfg.OpenInterestLimit), r.cfg.OpenInterestLimit)
		}
	}
	if cfg.Collection.FundingEvents {
		add(PathFundingRate, 1, r.cfg.FundingLimit)
	}
	return requests, weight
}

func chunkCount(items, perChunk int) int {
	if items <= 0 || perChunk <= 0 {
		return 0
	}
	n := items / perChunk
	if items%perChunk != 0 {
		n++
	}
	return n
}

// EstimateRows computes the row arithmetic for the configured window.
func (r *BoundedRunner) EstimateRows() WindowRowEstimate {
	w := r.cfg.Window
	cfg := r.cfg.Cfg
	est := WindowRowEstimate{PerTimeframe: map[string]int{}}

	if cfg.Collection.TradeCandles {
		est.TradeCandles1m = w.ExpectedBars(TF1m)
	}
	if cfg.Collection.MarkCandles {
		est.MarkCandles1m = w.ExpectedBars(TF1m)
	}
	if cfg.Collection.OpenInterest {
		if tf, err := ParseTimeframe(cfg.Backfill.OpenInterestPeriod); err == nil {
			est.OpenInterestMax = w.ExpectedBars(tf)
		}
	}
	seriesKinds := 0
	if cfg.Collection.TradeCandles {
		seriesKinds++
	}
	if cfg.Collection.MarkCandles {
		seriesKinds++
	}
	if cfg.Collection.PersistAggregates {
		for _, code := range cfg.Collection.AggregateTimeframes {
			tf, err := ParseTimeframe(code)
			if err != nil {
				continue
			}
			n := w.ExpectedBars(tf)
			est.PerTimeframe[code] = n
			est.CandleAggregates += n * seriesKinds
			// Open interest is aggregated to the same timeframes, for the one
			// unit the collector currently emits.
			if cfg.Collection.OpenInterest {
				est.OIAggregates += n
			}
		}
	}
	est.LogicalDataRowsMax = est.TradeCandles1m + est.MarkCandles1m + est.OpenInterestMax +
		est.CandleAggregates + est.OIAggregates
	est.FundingEvents = "UNKNOWN: taken from actual venue events; absence is not a gap and no schedule is assumed"
	// Two native identities plus one per aggregate timeframe per kind.
	est.SeriesIdentities = seriesKinds * (1 + len(cfg.Collection.AggregateTimeframes))
	// Watermark rows: one per (series, stream). Every persisted candle series
	// has its own watermark, and funding and open interest each add one on the
	// anchor series when that stream is enabled (review finding BR-08). For
	// the full two-series case with four derived timeframes this is
	// 10 + 1 + 1 = 12, and it shrinks with the configured subsets. A funding
	// watermark appears only once an actual event is stored.
	est.WatermarkRows = seriesKinds
	if cfg.Collection.PersistAggregates {
		est.WatermarkRows = seriesKinds * (1 + len(cfg.Collection.AggregateTimeframes))
	}
	if cfg.Collection.FundingEvents {
		est.WatermarkRows++
	}
	if cfg.Collection.OpenInterest {
		est.WatermarkRows++
	}
	est.WatermarkNote = "One watermark per (series, stream). The funding watermark materializes only " +
		"when an actual funding event is stored, so this is an upper bound."

	// Nominal first-pass request and model-weight arithmetic, derived from the
	// configured limits rather than hardcoded (review finding BR-08).
	est.NominalLogicalRequests, est.ModelReservedWeight = r.nominalRequestModel()
	est.WeightModelNote = "Logical first-pass requests and the weight the recorded (UNVERIFIED) table " +
		"would pre-charge at worst case. Retries, preflights and replay traffic are additional, and " +
		"neither figure is a measured venue cost or a headroom guarantee."
	est.MaxPlannedBatchRows = est.largestBatchPlan(r.cfg.KlineLimit, w.ExpectedBars(TF1m))
	est.MetadataNote = "Identity, watermark, audit (one per applied batch, including derived-aggregate batches), " +
		"gap and correction rows are counted separately from logical data rows and are NOT bounded by one audit " +
		"row per HTTP request."
	return est
}

// Run executes the window once in execute or replay mode.
func (r *BoundedRunner) Run(ctx context.Context) (RunnerResult, error) {
	if r.cfg.Mode == ModePlan {
		return r.Plan(), nil
	}
	res := RunnerResult{
		Mode: r.cfg.Mode, RunID: r.cfg.RunID, Window: r.cfg.Window.String(),
		StartedUTC: r.cfg.Now().Format(time.RFC3339Nano),
		Outcome:    "FAIL",
		Notes:      []string{BudgetContract},
	}
	if r.cfg.Sink == nil {
		res.Outcome = "REFUSED_NO_SINK"
		res.StopCause = SafeErrorMessage(ErrCollectorNoSink)
		return res, ErrCollectorNoSink
	}

	// A whole-run deadline from the REMAINING cumulative allowance, so a
	// restart cannot restart the clock (review finding BR-04). It is applied
	// BEFORE the authorization proof, which runs inside this context.
	remaining := r.ledger.Remaining(time.Now())
	if remaining <= 0 {
		res.Outcome = "STOPPED"
		res.StopCause = SafeErrorMessage(fmt.Errorf("%w: wall_clock allowance already spent", ErrBudgetExceeded))
		return res, fmt.Errorf("%w: wall_clock allowance already spent", ErrBudgetExceeded)
	}
	runCtx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()

	// Attach the ledger to the HTTP client BEFORE any request can be issued,
	// so attempts, retries and weight are charged at the transport.
	r.instrumentClient()

	writeErr := r.cfg.Sink.WritesAuthorized(runCtx)
	res.WritesAuthorized = writeErr == nil
	if store, ok := r.cfg.Sink.(*Store); ok {
		res.TargetClass = store.TargetClass()
	}

	var firstErr error
	note := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if r.cfg.Cfg.Collection.TradeCandles {
		st, err := r.runCandleStream(runCtx, SeriesKindTrade)
		res.Streams = append(res.Streams, st)
		note(err)
	}
	if r.cfg.Cfg.Collection.MarkCandles && !stopRun(firstErr) {
		st, err := r.runCandleStream(runCtx, SeriesKindMark)
		res.Streams = append(res.Streams, st)
		note(err)
	}
	if r.cfg.Cfg.Collection.OpenInterest && !stopRun(firstErr) {
		st, err := r.runOpenInterest(runCtx)
		res.Streams = append(res.Streams, st)
		note(err)
	}
	if r.cfg.Cfg.Collection.FundingEvents && !stopRun(firstErr) {
		st, err := r.runFunding(runCtx)
		res.Streams = append(res.Streams, st)
		note(err)
	}

	for _, s := range []StreamKind{StreamTradeCandles, StreamMarkCandles, StreamOpenInterest, StreamFunding} {
		if a, ok := r.avail[s]; ok {
			res.Availability = append(res.Availability, *a)
		}
	}
	res.Ledger = r.ledger.Report()
	if r.journal != nil {
		res.JournalPath = r.journal.Path()
		res.JournalFirstUse = r.firstUse
	}
	res.CoverageComplete = len(res.Availability) > 0
	for _, a := range res.Availability {
		if !a.Complete {
			res.CoverageComplete = false
		}
	}
	res.Notes = append(res.Notes,
		"Outcome describes EXECUTION. Source coverage is reported separately per stream in "+
			"availability and summarized by coverage_complete; a COMPLETED run can still have "+
			"partial coverage.")
	res.EndedUTC = r.cfg.Now().Format(time.RFC3339Nano)
	// Durable accounting must be intact before anything is called completed
	// (review finding BR-01: settlement failures were discarded).
	if derr := r.ledger.DurabilityError(); derr != nil {
		if firstErr == nil {
			firstErr = derr
		}
		rec := r.journal.Record()
		res.JournalDurabilityFailed = true
		res.JournalInFlight = !rec.InFlight.isZero()
	}
	switch {
	case firstErr != nil:
		res.Outcome = "STOPPED"
		res.StopCause = SafeErrorMessage(firstErr)
	case !res.WritesAuthorized:
		res.Outcome = "FETCH_ONLY_WRITES_NOT_AUTHORIZED"
		res.Notes = append(res.Notes, "writes were not authorized: "+SafeErrorMessage(writeErr))
	default:
		res.Outcome = "COMPLETED"
	}
	return res, firstErr
}

// instrumentClient attaches the ledger to the HTTP client so attempts,
// retries and weight headers are counted where they actually happen.
func (r *BoundedRunner) instrumentClient() {
	pc, ok := r.cfg.Client.(*PublicClient)
	if !ok {
		return
	}
	pc.OnAttempt = func(path string, limit int, _ int, isRetry bool) error {
		if err := r.ledger.CheckDeadline(time.Now()); err != nil {
			return err
		}
		// Attempt, retry bucket and WEIGHT are reserved together, at the
		// moment the request is about to be issued.
		return r.ledger.ReserveAttempt(path, limit, isRetry)
	}
	pc.OnWeightHeaders = func(_ string, headers map[string]string) error {
		return r.ledger.ObserveWeightHeaders(headers)
	}
	pc.RetryDelay = func(_ string, serverHint, localBackoff time.Duration) (time.Duration, error) {
		return r.ledger.RetryDelay(serverHint, localBackoff, r.cfg.Now())
	}
}

// markRefused remembers every window open inside a refused chunk.
func (r *BoundedRunner) markRefused(stream StreamKind, chunk FixedWindow, tf Timeframe) {
	m, ok := r.refused[stream]
	if !ok {
		m = map[int64]bool{}
		r.refused[stream] = m
	}
	for t := chunk.Start; t.Before(chunk.EndExclusive); t = t.Add(tf.Duration) {
		m[t.UTC().UnixMilli()] = true
	}
}

func (r *BoundedRunner) wasRefused(stream StreamKind, open time.Time) bool {
	m, ok := r.refused[stream]
	return ok && m[open.UTC().UnixMilli()]
}

func (r *BoundedRunner) availFor(s StreamKind, expected int) *Availability {
	if a, ok := r.avail[s]; ok {
		return a
	}
	a := &Availability{Stream: s, Expected: expected}
	r.avail[s] = a
	return a
}

// runCandleStream fetches one native 1m candle series across the window in
// window-bounded chunks, aggregates complete derived windows, and records
// every missing or refused window explicitly.
func (r *BoundedRunner) runCandleStream(ctx context.Context, kind SeriesKind) (StreamStats, error) {
	stream := StreamTradeCandles
	path := PathKlines
	if kind == SeriesKindMark {
		stream = StreamMarkCandles
		path = PathMarkPriceKlines
	}
	st := StreamStats{Stream: stream, Timeframe: TF1m.Code}
	w := r.cfg.Window
	avail := r.availFor(stream, w.ExpectedBars(TF1m))

	id, err := r.cfg.Cfg.SeriesFor(kind, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		return st, err
	}

	presentOpens := map[int64]bool{}
	var trade []TradeCandle
	var mark []MarkCandle

	for _, chunk := range w.Subdivide(TF1m, r.cfg.KlineLimit) {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		if err := r.ledger.CheckDeadline(time.Now()); err != nil {
			return st, err
		}
		if _, _, err := r.ledger.ReserveCall(path, r.cfg.KlineLimit); err != nil {
			return st, err
		}
		st.Requests++

		// Request bounds never exceed the window: end is the inclusive last
		// millisecond of the chunk, which is inside it.
		startMs := chunk.Start.UnixMilli()
		endMs := chunk.EndExclusive.UnixMilli() - 1

		if kind == SeriesKindTrade {
			rows, ferr := r.cfg.Client.TradeKlines(ctx, TF1m, startMs, endMs, r.cfg.KlineLimit)
			if ferr != nil {
				if handled, herr := r.handleFetchFailure(ctx, ferr, stream, id, chunk, avail, &st); handled {
					if herr != nil {
						return st, herr
					}
					continue
				}
				return st, ferr
			}
			kept, skipped := r.keepTradeInWindow(rows, id, presentOpens)
			trade = append(trade, kept...)
			st.Fetched += len(rows)
			avail.Present += len(kept)
			if skipped > 0 {
				avail.Note = fmt.Sprintf("%d venue row(s) outside the approved window were discarded, not stored", skipped)
			}
		} else {
			rows, ferr := r.cfg.Client.MarkPriceKlines(ctx, TF1m, startMs, endMs, r.cfg.KlineLimit)
			if ferr != nil {
				if handled, herr := r.handleFetchFailure(ctx, ferr, stream, id, chunk, avail, &st); handled {
					if herr != nil {
						return st, herr
					}
					continue
				}
				return st, ferr
			}
			kept, skipped := r.keepMarkInWindow(rows, id, presentOpens)
			mark = append(mark, kept...)
			st.Fetched += len(rows)
			avail.Present += len(kept)
			if skipped > 0 {
				avail.Note = fmt.Sprintf("%d venue row(s) outside the approved window were discarded, not stored", skipped)
			}
		}
		if err := r.spacing(ctx); err != nil {
			return st, err
		}
	}

	// Missing windows are enumerated against the API's own 1m semantics.
	missing := r.missingOpens(presentOpens, TF1m)
	avail.Missing = missing
	avail.Complete = len(missing) == 0 && avail.Expected > 0

	gaps := r.gapsFor(id, r.excludeRefused(stream, missing), TF1m)
	if len(trade) == 0 && len(mark) == 0 {
		// Nothing served. This is reported, never dropped quietly.
		return r.recordEmptyStream(ctx, stream, id, gaps, avail, st)
	}

	// Native batch, then derived aggregates, each atomic with its budget.
	if kind == SeriesKindTrade {
		sort.Slice(trade, func(i, j int) bool { return trade[i].OpenTime.Before(trade[j].OpenTime) })
		if err := r.applyTrade(ctx, id, trade, gaps, openSetToTimes(presentOpens), &st); err != nil {
			return st, err
		}
		if err := r.applyTradeAggregates(ctx, trade, &st); err != nil {
			return st, err
		}
	} else {
		sort.Slice(mark, func(i, j int) bool { return mark[i].OpenTime.Before(mark[j].OpenTime) })
		if err := r.applyMark(ctx, id, mark, gaps, openSetToTimes(presentOpens), &st); err != nil {
			return st, err
		}
		if err := r.applyMarkAggregates(ctx, mark, &st); err != nil {
			return st, err
		}
	}
	avail.GapsPersisted += st.GapsRecorded
	avail.GapsResolved += st.GapsResolved
	return st, nil
}

// handleFetchFailure converts a venue refusal into structured unavailability
// plus, when writes are authorized, persisted gap rows. It returns handled=true
// when the run may continue with the next chunk.
func (r *BoundedRunner) handleFetchFailure(ctx context.Context, ferr error, stream StreamKind,
	id SeriesIdentity, chunk FixedWindow, avail *Availability, st *StreamStats) (bool, error) {
	if !errors.Is(ferr, ErrWindowRejected) {
		return false, nil
	}
	st.WindowUnavailable = true
	avail.Refused = append(avail.Refused, chunk)
	avail.Note = "venue refused part of the window; see refused_windows"
	r.markRefused(stream, chunk, TF1m)
	r.cfg.Logf("stream=%s window refused %s", stream, chunk)

	// Enumerate the refused chunk's windows as gaps, and persist them when we
	// may write. A refusal is never silently forgotten (review finding NMD-07).
	tf := TF1m
	var gaps []Gap
	for t := chunk.Start; t.Before(chunk.EndExclusive); t = t.Add(tf.Duration) {
		closeExcl, err := CloseExclusive(t, tf)
		if err != nil {
			continue
		}
		gaps = append(gaps, Gap{
			Series: id, WindowOpen: t, WindowCloseExclusive: closeExcl,
			Reason: GapVenueHistoryUnavailable, ExpectedBars: 1, PresentBars: 0,
		})
	}
	if err := r.cfg.Sink.WritesAuthorized(ctx); err != nil {
		avail.Note += "; writes not authorized, so the gaps are reported but not persisted"
		return true, nil
	}
	n, err := r.persistGapsOnly(ctx, id, stream, gaps)
	if err != nil {
		return true, err
	}
	st.GapsRecorded += n
	avail.GapsPersisted += n
	return true, nil
}

// recordEmptyStream handles a stream where the venue served nothing at all.
func (r *BoundedRunner) recordEmptyStream(ctx context.Context, stream StreamKind, id SeriesIdentity,
	gaps []Gap, avail *Availability, st StreamStats) (StreamStats, error) {
	avail.Complete = false
	if avail.Note == "" {
		avail.Note = "venue served no row for the approved window"
	}
	if err := r.cfg.Sink.WritesAuthorized(ctx); err != nil {
		// Structured unavailability instead of a silent empty-batch drop.
		return st, fmt.Errorf("%w: stream=%s window=%s expected=%d present=0",
			ErrStreamUnavailable, stream, r.cfg.Window, avail.Expected)
	}
	n, err := r.persistGapsOnly(ctx, id, stream, gaps)
	if err != nil {
		return st, err
	}
	st.GapsRecorded += n
	avail.GapsPersisted += n
	return st, fmt.Errorf("%w: stream=%s expected=%d present=0, %d gap row(s) persisted",
		ErrStreamUnavailable, stream, avail.Expected, n)
}

// persistGapsOnly writes gap rows without any data row. The store refuses an
// empty batch, so the gap-only path uses a dedicated store method instead of
// swallowing ErrEmptyBatch.
func (r *BoundedRunner) persistGapsOnly(ctx context.Context, id SeriesIdentity, stream StreamKind, gaps []Gap) (int, error) {
	if len(gaps) == 0 {
		return 0, nil
	}
	plan := DBPlan{MetadataRows: len(gaps) + 2, Queries: len(gaps)*2 + 8}
	rsv, err := r.ledger.ReserveDB(plan)
	if err != nil {
		return 0, err
	}
	n, err := r.cfg.Sink.RecordGapsOnly(ctx, GapOnlyBatch{
		ID:      r.gapBatchID(stream),
		Series:  id,
		Stream:  stream,
		Window:  r.cfg.Window,
		Gaps:    gaps,
		Reserve: rsv,
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (r *BoundedRunner) gapBatchID(stream StreamKind) string {
	return BatchIDFor(r.cfg.RunID, "gap-"+string(stream), "window", r.cfg.Window.Start.Unix(), false)
}

func (r *BoundedRunner) batchID(kind string, tf string, from time.Time) string {
	return BatchIDFor(r.cfg.RunID, kind, tf, from.UTC().Unix(), r.cfg.Mode == ModeReplay)
}

// keepTradeInWindow enforces that no incoming record escapes the window.
func (r *BoundedRunner) keepTradeInWindow(rows []TradeCandle, id SeriesIdentity, present map[int64]bool) ([]TradeCandle, int) {
	var out []TradeCandle
	skipped := 0
	for _, c := range rows {
		if err := r.cfg.Window.RequireBar("trade candle", c.OpenTime, c.CloseTimeExclusive); err != nil {
			skipped++
			continue
		}
		if present[c.OpenTime.UTC().UnixMilli()] {
			skipped++
			continue
		}
		c.Series = id
		c.IsFinal = true
		present[c.OpenTime.UTC().UnixMilli()] = true
		out = append(out, c)
	}
	return out, skipped
}

func (r *BoundedRunner) keepMarkInWindow(rows []MarkCandle, id SeriesIdentity, present map[int64]bool) ([]MarkCandle, int) {
	var out []MarkCandle
	skipped := 0
	for _, c := range rows {
		if err := r.cfg.Window.RequireBar("mark candle", c.OpenTime, c.CloseTimeExclusive); err != nil {
			skipped++
			continue
		}
		if present[c.OpenTime.UTC().UnixMilli()] {
			skipped++
			continue
		}
		c.Series = id
		c.IsFinal = true
		present[c.OpenTime.UTC().UnixMilli()] = true
		out = append(out, c)
	}
	return out, skipped
}

func (r *BoundedRunner) missingOpens(present map[int64]bool, tf Timeframe) []time.Time {
	var out []time.Time
	for t := r.cfg.Window.Start; t.Before(r.cfg.Window.EndExclusive); t = t.Add(tf.Duration) {
		if !present[t.UTC().UnixMilli()] {
			out = append(out, t.UTC())
		}
	}
	return out
}

// excludeRefused drops opens already recorded with the venue-refusal reason.
func (r *BoundedRunner) excludeRefused(stream StreamKind, opens []time.Time) []time.Time {
	var out []time.Time
	for _, t := range opens {
		if r.wasRefused(stream, t) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (r *BoundedRunner) gapsFor(id SeriesIdentity, missing []time.Time, tf Timeframe) []Gap {
	var out []Gap
	for _, open := range missing {
		closeExcl, err := CloseExclusive(open, tf)
		if err != nil {
			continue
		}
		out = append(out, Gap{
			Series: id, WindowOpen: open, WindowCloseExclusive: closeExcl,
			Reason: GapMissingBars, ExpectedBars: 1, PresentBars: 0,
		})
	}
	return out
}

// applyTrade writes the native batch atomically with its budget reservation.
func (r *BoundedRunner) applyTrade(ctx context.Context, id SeriesIdentity, candles []TradeCandle, gaps []Gap, resolveOpens []time.Time, st *StreamStats) error {
	if err := r.cfg.Sink.WritesAuthorized(ctx); err != nil {
		return nil // fetch-only run: nothing is written and nothing is claimed
	}
	b := Batch{
		ID: r.batchID("trade", TF1m.Code, candles[0].OpenTime), Series: id, Stream: StreamTradeCandles,
		FromOpen: candles[0].OpenTime, ToCloseExclusive: candles[len(candles)-1].CloseTimeExclusive,
		RowCount: len(candles), Replay: r.cfg.Mode == ModeReplay,
		ResolveGapOpens: resolveOpens,
	}
	return r.applyWithBudget(ctx, &b,
		DBPlan{DataRows: len(candles), MetadataRows: len(gaps) + 3,
			Queries: len(candles)*4 + len(gaps) + 8}, st,
		func() (ApplyResult, error) {
			return r.cfg.Sink.ApplyTradeBatch(ctx, b, candles, gaps, r.cfg.Client.WeightHeaders())
		})
}

func (r *BoundedRunner) applyMark(ctx context.Context, id SeriesIdentity, candles []MarkCandle, gaps []Gap, resolveOpens []time.Time, st *StreamStats) error {
	if err := r.cfg.Sink.WritesAuthorized(ctx); err != nil {
		return nil
	}
	b := Batch{
		ID: r.batchID("mark", TF1m.Code, candles[0].OpenTime), Series: id, Stream: StreamMarkCandles,
		FromOpen: candles[0].OpenTime, ToCloseExclusive: candles[len(candles)-1].CloseTimeExclusive,
		RowCount: len(candles), Replay: r.cfg.Mode == ModeReplay,
		ResolveGapOpens: resolveOpens,
	}
	return r.applyWithBudget(ctx, &b,
		DBPlan{DataRows: len(candles), MetadataRows: len(gaps) + 3,
			Queries: len(candles)*4 + len(gaps) + 8}, st,
		func() (ApplyResult, error) {
			return r.cfg.Sink.ApplyMarkBatch(ctx, b, candles, gaps, r.cfg.Client.WeightHeaders())
		})
}

func (r *BoundedRunner) applyTradeAggregates(ctx context.Context, src []TradeCandle, st *StreamStats) error {
	if !r.cfg.Cfg.Collection.PersistAggregates {
		return nil
	}
	if err := r.cfg.Sink.WritesAuthorized(ctx); err != nil {
		return nil
	}
	for _, code := range r.cfg.Cfg.Collection.AggregateTimeframes {
		tf, err := ParseTimeframe(code)
		if err != nil {
			return err
		}
		derived, gaps, err := AggregateTradeCandles(src, tf, r.cfg.Window.EndExclusive)
		if err != nil {
			return err
		}
		derived = r.keepDerivedTradeInWindow(derived)
		if len(derived) == 0 {
			continue
		}
		b := Batch{
			ID: r.batchID("trade-agg", code, derived[0].OpenTime), Series: derived[0].Series,
			Stream: StreamTradeCandles, FromOpen: derived[0].OpenTime,
			ToCloseExclusive: derived[len(derived)-1].CloseTimeExclusive, RowCount: len(derived),
			Replay: r.cfg.Mode == ModeReplay,
		}
		if err := r.applyWithBudget(ctx, &b,
			DBPlan{DataRows: len(derived), MetadataRows: len(gaps) + 3,
				Queries: len(derived)*4 + len(gaps) + 8}, st,
			func() (ApplyResult, error) {
				return r.cfg.Sink.ApplyTradeBatch(ctx, b, derived, gaps, r.cfg.Client.WeightHeaders())
			}); err != nil {
			return err
		}
	}
	return nil
}

func (r *BoundedRunner) applyMarkAggregates(ctx context.Context, src []MarkCandle, st *StreamStats) error {
	if !r.cfg.Cfg.Collection.PersistAggregates {
		return nil
	}
	if err := r.cfg.Sink.WritesAuthorized(ctx); err != nil {
		return nil
	}
	for _, code := range r.cfg.Cfg.Collection.AggregateTimeframes {
		tf, err := ParseTimeframe(code)
		if err != nil {
			return err
		}
		derived, gaps, err := AggregateMarkCandles(src, tf, r.cfg.Window.EndExclusive)
		if err != nil {
			return err
		}
		var kept []MarkCandle
		for _, c := range derived {
			if r.cfg.Window.ContainsBar(c.OpenTime, c.CloseTimeExclusive) {
				kept = append(kept, c)
			}
		}
		if len(kept) == 0 {
			continue
		}
		b := Batch{
			ID: r.batchID("mark-agg", code, kept[0].OpenTime), Series: kept[0].Series,
			Stream: StreamMarkCandles, FromOpen: kept[0].OpenTime,
			ToCloseExclusive: kept[len(kept)-1].CloseTimeExclusive, RowCount: len(kept),
			Replay: r.cfg.Mode == ModeReplay,
		}
		if err := r.applyWithBudget(ctx, &b,
			DBPlan{DataRows: len(kept), MetadataRows: len(gaps) + 3,
				Queries: len(kept)*4 + len(gaps) + 8}, st,
			func() (ApplyResult, error) {
				return r.cfg.Sink.ApplyMarkBatch(ctx, b, kept, gaps, r.cfg.Client.WeightHeaders())
			}); err != nil {
			return err
		}
	}
	return nil
}

func (r *BoundedRunner) keepDerivedTradeInWindow(in []TradeCandle) []TradeCandle {
	var out []TradeCandle
	for _, c := range in {
		if r.cfg.Window.ContainsBar(c.OpenTime, c.CloseTimeExclusive) {
			out = append(out, c)
		}
	}
	return out
}

// applyWithBudget reserves the DB plan, applies the batch, and commits or
// releases the reservation so the ledger matches what the transaction did.
func (r *BoundedRunner) applyWithBudget(ctx context.Context, b *Batch, plan DBPlan, st *StreamStats,
	apply func() (ApplyResult, error)) error {
	if err := r.cfg.Window.RequireCheckpoint(b.ToCloseExclusive); err != nil {
		return err
	}
	rsv, err := r.ledger.ReserveDB(plan)
	if err != nil {
		return err
	}
	// The store settles this reservation itself, inside the transaction,
	// against the ACTUAL effect (review finding BR-02).
	b.Reserve = rsv
	out, err := apply()
	if err != nil {
		return err
	}
	st.GapsResolved += out.GapsResolved
	st.Inserted += out.Inserted
	st.Duplicates += out.Duplicates
	st.Corrections += out.Corrections
	st.GapsRecorded += out.GapsRecorded
	st.Batches++
	if !out.Watermark.LastCompleteCloseExclusive.IsZero() {
		if err := r.cfg.Window.RequireCheckpoint(out.Watermark.LastCompleteCloseExclusive); err != nil {
			return err
		}
		st.Watermark = out.Watermark.LastCompleteCloseExclusive
	}
	return nil
}

// openSetToTimes converts a presence set into a sorted slice of window opens,
// which the repairing batch resolves inside its own transaction.
func openSetToTimes(present map[int64]bool) []time.Time {
	out := make([]time.Time, 0, len(present))
	for ms := range present {
		out = append(out, time.UnixMilli(ms).UTC())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

// runOpenInterest collects the window's open interest, enumerating the
// expected period windows (which the API's fixed period justifies) and
// recording every missing one.
func (r *BoundedRunner) runOpenInterest(ctx context.Context) (StreamStats, error) {
	period := r.cfg.Cfg.Backfill.OpenInterestPeriod
	ptf, err := ParseTimeframe(period)
	if err != nil {
		return StreamStats{Stream: StreamOpenInterest}, err
	}
	st := StreamStats{Stream: StreamOpenInterest, Timeframe: period}
	w := r.cfg.Window
	avail := r.availFor(StreamOpenInterest, w.ExpectedBars(ptf))
	anchor, err := r.cfg.Cfg.SeriesFor(SeriesKindTrade, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		return st, err
	}

	present := map[int64]bool{}
	var obs []OpenInterestObservation

	for _, chunk := range w.Subdivide(ptf, r.cfg.OpenInterestLimit) {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		if _, _, err := r.ledger.ReserveCall(PathOpenInterestHist, r.cfg.OpenInterestLimit); err != nil {
			return st, err
		}
		st.Requests++
		rows, ferr := r.cfg.Client.OpenInterestHist(ctx, period,
			chunk.Start.UnixMilli(), chunk.EndExclusive.UnixMilli()-1, r.cfg.OpenInterestLimit)
		if ferr != nil {
			if errors.Is(ferr, ErrWindowRejected) {
				st.WindowUnavailable = true
				avail.Refused = append(avail.Refused, chunk)
				avail.Note = "venue refused part of the open-interest window (retention); see refused_windows"
				r.markRefused(StreamOpenInterest, chunk, ptf)
				var gaps []Gap
				for t := chunk.Start; t.Before(chunk.EndExclusive); t = t.Add(ptf.Duration) {
					closeExcl, cerr := CloseExclusive(t, ptf)
					if cerr != nil {
						continue
					}
					gaps = append(gaps, Gap{
						Series: withTimeframe(anchor, period), WindowOpen: t, WindowCloseExclusive: closeExcl,
						Reason: GapVenueHistoryUnavailable, ExpectedBars: 1, PresentBars: 0,
					})
				}
				if err := r.cfg.Sink.WritesAuthorized(ctx); err == nil {
					n, perr := r.persistGapsOnly(ctx, anchor, StreamOpenInterest, gaps)
					if perr != nil {
						return st, perr
					}
					st.GapsRecorded += n
					avail.GapsPersisted += n
				} else {
					avail.Note += "; writes not authorized, so the gaps are reported but not persisted"
				}
				if err := r.spacing(ctx); err != nil {
					return st, err
				}
				continue
			}
			return st, ferr
		}
		st.Fetched += len(rows)
		for _, o := range rows {
			if err := w.RequireInstant("open interest observation", o.ObservedEventAt); err != nil {
				continue
			}
			key := AlignUTC(o.ObservedEventAt, ptf).UnixMilli()
			if present[key] {
				continue
			}
			present[key] = true
			obs = append(obs, o)
		}
		if err := r.spacing(ctx); err != nil {
			return st, err
		}
	}
	avail.Present = len(obs)
	missing := r.missingOpens(present, ptf)
	avail.Missing = missing
	avail.Complete = len(missing) == 0 && avail.Expected > 0

	if len(obs) == 0 {
		var gaps []Gap
		for _, open := range r.excludeRefused(StreamOpenInterest, missing) {
			closeExcl, err := CloseExclusive(open, ptf)
			if err != nil {
				continue
			}
			gaps = append(gaps, Gap{
				Series: withTimeframe(anchor, period), WindowOpen: open, WindowCloseExclusive: closeExcl,
				Reason: GapMissingBars, ExpectedBars: 1, PresentBars: 0,
			})
		}
		return r.recordEmptyStream(ctx, StreamOpenInterest, anchor, gaps, avail, st)
	}

	sort.Slice(obs, func(i, j int) bool { return obs[i].ObservedEventAt.Before(obs[j].ObservedEventAt) })
	var aggs []OpenInterestAggregate
	if r.cfg.Cfg.Collection.PersistAggregates {
		for _, code := range r.cfg.Cfg.Collection.AggregateTimeframes {
			atf, err := ParseTimeframe(code)
			if err != nil {
				return st, err
			}
			derived, _, err := AggregateOpenInterest(obs, atf, w.EndExclusive)
			if err != nil {
				return st, err
			}
			for _, a := range derived {
				if w.ContainsBar(a.WindowOpen, a.WindowCloseExclusive) {
					aggs = append(aggs, a)
				}
			}
		}
	}
	// Missing observations inside a served window are still recorded.
	var gaps []Gap
	for _, open := range r.excludeRefused(StreamOpenInterest, missing) {
		closeExcl, err := CloseExclusive(open, ptf)
		if err != nil {
			continue
		}
		gaps = append(gaps, Gap{
			Series: withTimeframe(anchor, period), WindowOpen: open, WindowCloseExclusive: closeExcl,
			Reason: GapMissingBars, ExpectedBars: 1, PresentBars: 0,
		})
	}

	if err := r.cfg.Sink.WritesAuthorized(ctx); err != nil {
		return st, nil
	}
	// Successful open-interest ingest resolves its OWN old gaps, scoped to the
	// venue period, never to the anchor's 1m timeframe (review finding BR-07).
	oiResolve := openSetToTimes(present)
	b := Batch{
		ID: r.batchID("oi", period, obs[0].ObservedEventAt), Series: anchor, Stream: StreamOpenInterest,
		FromOpen: obs[0].ObservedEventAt, ToCloseExclusive: minTime(
			obs[len(obs)-1].ObservedEventAt.Add(ptf.Duration), w.EndExclusive),
		RowCount: len(obs) + len(aggs), Replay: r.cfg.Mode == ModeReplay,
		ResolveGapOpens: oiResolve, OpenInterestPeriod: period,
	}
	if err := r.applyWithBudget(ctx, &b,
		DBPlan{DataRows: len(obs) + len(aggs),
			MetadataRows: len(gaps) + 3,
			Queries:      (len(obs)+len(aggs))*4 + len(gaps) + 8}, &st,
		func() (ApplyResult, error) {
			return r.cfg.Sink.ApplyOpenInterestBatch(ctx, b, obs, aggs, gaps, r.cfg.Client.WeightHeaders())
		}); err != nil {
		return st, err
	}
	avail.GapsPersisted += st.GapsRecorded
	avail.GapsResolved += st.GapsResolved
	return st, nil
}

// runFunding collects actual funding events. Absence is NOT a gap: the venue
// decides when funding settles, so no expected count exists.
func (r *BoundedRunner) runFunding(ctx context.Context) (StreamStats, error) {
	st := StreamStats{Stream: StreamFunding}
	w := r.cfg.Window
	avail := r.availFor(StreamFunding, 0)
	avail.Note = "funding has no expected window count: absence is not a gap and no settlement schedule is assumed"

	anchor, err := r.cfg.Cfg.SeriesFor(SeriesKindTrade, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		return st, err
	}
	if _, _, err := r.ledger.ReserveCall(PathFundingRate, r.cfg.FundingLimit); err != nil {
		return st, err
	}
	st.Requests++
	events, ferr := r.cfg.Client.FundingRates(ctx, w.Start.UnixMilli(), w.EndExclusive.UnixMilli()-1, r.cfg.FundingLimit)
	if ferr != nil {
		if errors.Is(ferr, ErrWindowRejected) {
			st.WindowUnavailable = true
			avail.Refused = append(avail.Refused, w)
			avail.Note += "; the venue refused the window, which is recorded as unavailability, not as a gap"
			return st, nil
		}
		return st, ferr
	}
	st.Fetched += len(events)
	fundingPageFull := len(events) >= r.cfg.FundingLimit
	if fundingPageFull {
		// A full page may be truncated and this endpoint's pagination
		// behaviour was not established, so completeness stays UNKNOWN.
		avail.Note += fmt.Sprintf("; the venue returned a FULL page (%d = requested limit), so truncation "+
			"cannot be excluded and funding completeness for this window is UNKNOWN", len(events))
		avail.Complete = false
	}

	var kept []FundingEvent
	for _, e := range events {
		if err := w.RequireInstant("funding event", e.FundingTime); err != nil {
			continue
		}
		kept = append(kept, e)
	}
	kept = ObserveFundingIntervals(kept)
	avail.Present = len(kept)
	// Completeness is defined by the venue, EXCEPT when the page came back
	// full: then truncation cannot be excluded and coverage stays UNKNOWN
	// (review finding BR-08: this line unconditionally set Complete=true and
	// overwrote the full-page finding).
	if !fundingPageFull {
		avail.Complete = true
	}
	if len(kept) == 0 {
		avail.Note += "; no settlement occurred inside this window according to the venue"
		return st, nil
	}
	if err := r.cfg.Sink.WritesAuthorized(ctx); err != nil {
		return st, nil
	}
	b := Batch{
		ID: r.batchID("funding", "event", kept[0].FundingTime), Series: anchor, Stream: StreamFunding,
		FromOpen:         kept[0].FundingTime,
		ToCloseExclusive: minTime(kept[len(kept)-1].FundingTime.Add(time.Millisecond), w.EndExclusive),
		RowCount:         len(kept), Replay: r.cfg.Mode == ModeReplay,
	}
	if err := r.applyWithBudget(ctx, &b,
		DBPlan{DataRows: len(kept), MetadataRows: 3,
			Queries: len(kept)*4 + 8}, &st,
		func() (ApplyResult, error) {
			return r.cfg.Sink.ApplyFundingBatch(ctx, b, kept, r.cfg.Client.WeightHeaders())
		}); err != nil {
		return st, err
	}
	return st, nil
}

func (r *BoundedRunner) spacing(ctx context.Context) error {
	wait := time.Duration(r.cfg.Cfg.Backfill.RequestSpacingMS) * time.Millisecond
	if rpm := r.cfg.Cfg.Cadence.MaxRequestsPerMinute; rpm > 0 {
		if paced := time.Minute / time.Duration(rpm); paced > wait {
			wait = paced
		}
	}
	if wait <= 0 {
		return nil
	}
	return r.cfg.Sleep(ctx, wait)
}

// Usage exposes the ledger for a continuation record.
func (r *BoundedRunner) Usage() *Usage {
	if r.ledger == nil {
		return nil
	}
	u := r.ledger.Snapshot()
	return &u
}
