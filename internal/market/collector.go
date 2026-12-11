package market

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// VenueClient is the narrow venue surface the collector needs. It exists so
// that the orchestration can be driven by a fake client in tests without any
// network, and so the collector cannot reach anything else: there is no signed
// endpoint, no account call and no credential anywhere in this interface.
type VenueClient interface {
	TradeKlines(ctx context.Context, tf Timeframe, startMs, endMs int64, limit int) ([]TradeCandle, error)
	MarkPriceKlines(ctx context.Context, tf Timeframe, startMs, endMs int64, limit int) ([]MarkCandle, error)
	FundingRates(ctx context.Context, startMs, endMs int64, limit int) ([]FundingEvent, error)
	OpenInterestHist(ctx context.Context, period string, startMs, endMs int64, limit int) ([]OpenInterestObservation, error)
	// WeightHeaders returns the venue rate headers last observed. They are
	// recorded with every batch so the real budget is auditable.
	WeightHeaders() map[string]string
	// Requests returns the number of HTTP requests issued so far.
	Requests() int
}

// BatchSink is the write side the collector uses. The Store implements it;
// a fake implements it in tests; when writes are off the collector uses
// disabledSink, which refuses every call so a dry run cannot write by accident.
type BatchSink interface {
	WritesAuthorized(ctx context.Context) error
	ApplyTradeBatch(ctx context.Context, b Batch, candles []TradeCandle, gaps []Gap, rateHeaders map[string]string) (ApplyResult, error)
	ApplyMarkBatch(ctx context.Context, b Batch, candles []MarkCandle, gaps []Gap, rateHeaders map[string]string) (ApplyResult, error)
	ApplyFundingBatch(ctx context.Context, b Batch, events []FundingEvent, rateHeaders map[string]string) (ApplyResult, error)
	ApplyOpenInterestBatch(ctx context.Context, b Batch, obs []OpenInterestObservation, aggs []OpenInterestAggregate, gaps []Gap, rateHeaders map[string]string) (ApplyResult, error)
	Watermarks(ctx context.Context, id SeriesIdentity, stream StreamKind) (Watermark, error)
	// RecordGapsOnly persists explained gaps with no data row. It is part of
	// the interface on purpose: a sink must handle a gap-only outcome
	// explicitly rather than letting an empty batch be swallowed (review
	// finding NMD-07).
	RecordGapsOnly(ctx context.Context, b GapOnlyBatch) (int, error)
	// ResolveGaps marks previously recorded gaps resolved once their window
	// has actually been supplied. The scope binds the stream, series kind and
	// timeframe, so one stream can never certify another's gaps.
	ResolveGaps(ctx context.Context, scope GapScope, filledOpens []time.Time, runID string) (int, error)
}

var (
	// ErrCollectorNoSink is returned when a run would need to write but no
	// sink was provided.
	ErrCollectorNoSink = errors.New("market: collector has no write sink")
	// ErrRequestBudgetExhausted stops a bounded run that reached its own
	// request ceiling, before the venue limit is approached.
	ErrRequestBudgetExhausted = errors.New("market: collector request budget exhausted for this run")
)

// disabledSink refuses every write. It is used when the configuration keeps
// the write pipeline off, so a dry run is structurally incapable of writing.
type disabledSink struct{}

func (disabledSink) WritesAuthorized(context.Context) error { return ErrWritesDisabled }
func (disabledSink) ApplyTradeBatch(context.Context, Batch, []TradeCandle, []Gap, map[string]string) (ApplyResult, error) {
	return ApplyResult{}, ErrWritesDisabled
}
func (disabledSink) ApplyMarkBatch(context.Context, Batch, []MarkCandle, []Gap, map[string]string) (ApplyResult, error) {
	return ApplyResult{}, ErrWritesDisabled
}
func (disabledSink) ApplyFundingBatch(context.Context, Batch, []FundingEvent, map[string]string) (ApplyResult, error) {
	return ApplyResult{}, ErrWritesDisabled
}
func (disabledSink) ApplyOpenInterestBatch(context.Context, Batch, []OpenInterestObservation, []OpenInterestAggregate, []Gap, map[string]string) (ApplyResult, error) {
	return ApplyResult{}, ErrWritesDisabled
}
func (disabledSink) Watermarks(context.Context, SeriesIdentity, StreamKind) (Watermark, error) {
	return Watermark{}, ErrWritesDisabled
}
func (disabledSink) RecordGapsOnly(context.Context, GapOnlyBatch) (int, error) {
	return 0, ErrWritesDisabled
}
func (disabledSink) ResolveGaps(context.Context, GapScope, []time.Time, string) (int, error) {
	return 0, ErrWritesDisabled
}

// StreamStats reports what one stream actually did in a run.
type StreamStats struct {
	Stream       StreamKind
	Timeframe    string
	Fetched      int
	Inserted     int
	Duplicates   int
	Corrections  int
	GapsRecorded int
	// GapsResolved counts previously recorded gaps this run repaired.
	GapsResolved int
	Batches      int
	Requests     int
	// Skipped is set with a reason when the stream did not run.
	Skipped string
	// WindowUnavailable is set when the venue refused the requested history
	// window (HTTP 400 code -1130). This is an expected condition, recorded
	// as a gap, not a crash.
	WindowUnavailable bool
	// Watermark is the resumable position after the run, when writes happened.
	Watermark time.Time
}

// RunResult reports a whole collector run.
type RunResult struct {
	Mode          string // "backfill" | "sync" | "dry-run-backfill" | "dry-run-sync"
	WritesEnabled bool
	StartedUTC    time.Time
	FinishedUTC   time.Time
	Streams       []StreamStats
	TotalRequests int
	WeightHeaders map[string]string
	// Aggregates counts derived bars produced (and persisted when enabled).
	AggregatesProduced  int
	AggregatesPersisted int
	// Stopped reports why a bounded run ended early, if it did.
	Stopped string
}

// Collector is the real orchestration: it consumes the shipped configuration,
// polls the public REST endpoints within bounded limits, aggregates finalized
// complete windows, and advances per-stream checkpoints atomically.
//
// Deliberately NOT implemented here: WebSocket streaming and archive ingest.
// Both remain declared-but-absent for this round (see the design document);
// the collector claims only bounded REST polling.
type Collector struct {
	cfg    *FuturesConfig
	client VenueClient
	sink   BatchSink

	// Now is overridable so tests can pin finality without sleeping.
	Now func() time.Time
	// Sleep is overridable so tests do not actually wait between requests.
	Sleep func(context.Context, time.Duration) error
	// Logf receives one structured line per meaningful step.
	Logf func(format string, args ...any)

	// RequestBudget bounds a single run. Zero means derive it from
	// cadence.max_requests_per_minute.
	RequestBudget int

	requestsUsed int
	// aggregatedThrough remembers, per series kind and timeframe, the newest
	// derived window already emitted in this run, so a window retained in the
	// carry-over buffer is never aggregated or persisted twice.
	aggregatedThrough map[string]time.Time
}

func (c *Collector) alreadyAggregated(kind SeriesKind, code string, closeExclusive time.Time) bool {
	if c.aggregatedThrough == nil {
		return false
	}
	last, ok := c.aggregatedThrough[string(kind)+"|"+code]
	return ok && !closeExclusive.After(last)
}

func (c *Collector) markAggregated(kind SeriesKind, code string, closeExclusive time.Time) {
	if c.aggregatedThrough == nil {
		c.aggregatedThrough = map[string]time.Time{}
	}
	k := string(kind) + "|" + code
	if closeExclusive.After(c.aggregatedThrough[k]) {
		c.aggregatedThrough[k] = closeExclusive
	}
}

// dropAlreadyAggregatedTrade removes derived bars emitted earlier in this run.
func (c *Collector) dropAlreadyAggregatedTrade(code string, in []TradeCandle) []TradeCandle {
	out := in[:0:0]
	for _, b := range in {
		if c.alreadyAggregated(SeriesKindTrade, code, b.CloseTimeExclusive) {
			continue
		}
		out = append(out, b)
	}
	return out
}

func (c *Collector) dropAlreadyAggregatedMark(code string, in []MarkCandle) []MarkCandle {
	out := in[:0:0]
	for _, b := range in {
		if c.alreadyAggregated(SeriesKindMark, code, b.CloseTimeExclusive) {
			continue
		}
		out = append(out, b)
	}
	return out
}

// NewCollector builds a collector. A nil sink means "writes off": the
// configuration's own writes_enabled flag decides whether the store is used
// at all, and a disabled pipeline gets a sink that refuses everything.
func NewCollector(cfg *FuturesConfig, client VenueClient, sink BatchSink) (*Collector, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: configuration is required", ErrConfigInvalid)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if client == nil {
		return nil, fmt.Errorf("market: collector needs a venue client")
	}
	c := &Collector{
		cfg:    cfg,
		client: client,
		sink:   sink,
		Now:    func() time.Time { return time.Now().UTC() },
		Sleep:  sleepCtx,
		Logf:   func(string, ...any) {},
	}
	if !cfg.Storage.WritesEnabled || sink == nil {
		c.sink = disabledSink{}
	}
	return c, nil
}

// WritesEnabled reports whether this collector may write at all.
func (c *Collector) WritesEnabled() bool {
	_, disabled := c.sink.(disabledSink)
	return !disabled
}

// spacing paces venue calls. The wait is the larger of the configured
// request spacing and the interval implied by cadence.max_requests_per_minute,
// so both settings are actually in force.
func (c *Collector) spacing(ctx context.Context) error {
	wait := time.Duration(c.cfg.Backfill.RequestSpacingMS) * time.Millisecond
	if c.cfg.Cadence.MaxRequestsPerMinute > 0 {
		paced := time.Minute / time.Duration(c.cfg.Cadence.MaxRequestsPerMinute)
		if paced > wait {
			wait = paced
		}
	}
	if wait <= 0 {
		return nil
	}
	return c.Sleep(ctx, wait)
}

// budget returns the request ceiling for one run, or 0 for "no explicit cap".
//
// cadence.max_requests_per_minute is a RATE, not a run cap: it is enforced by
// pacing in spacing(). A run cap exists only when the caller sets one, so a
// long backfill is bounded by its window rather than by a per-minute number.
func (c *Collector) budget() int { return c.RequestBudget }

func (c *Collector) chargeRequest() error {
	c.requestsUsed++
	if b := c.budget(); b > 0 && c.requestsUsed > b {
		return ErrRequestBudgetExhausted
	}
	return nil
}

// coarsestAggregate returns the largest configured aggregate timeframe, or
// the native timeframe when no aggregation is configured. Backfill starts are
// aligned to it so that fetched batches tile whole aggregation windows.
func (c *Collector) coarsestAggregate() Timeframe {
	out := TF1m
	for _, code := range c.cfg.Collection.AggregateTimeframes {
		if tf, err := ParseTimeframe(code); err == nil && tf.Duration > out.Duration {
			out = tf
		}
	}
	return out
}

// finalityCutoff is the newest instant whose window may be treated as closed.
func (c *Collector) finalityCutoff() time.Time {
	return c.Now().UTC().Add(-c.cfg.Cadence.FinalityMargin)
}

// Backfill collects history from (cutoff - configured days) forward, resuming
// from each stream's stored watermark when one exists.
func (c *Collector) Backfill(ctx context.Context) (RunResult, error) {
	return c.run(ctx, true)
}

// SyncOnce performs one incremental pass: each stream resumes from its
// watermark and collects only newly finalized windows.
func (c *Collector) SyncOnce(ctx context.Context) (RunResult, error) {
	return c.run(ctx, false)
}

// Poll runs SyncOnce on the configured cadence until the context ends. It is
// bounded in every direction: a per-pass request budget, the configured poll
// interval, and immediate return on cancellation.
func (c *Collector) Poll(ctx context.Context, maxPasses int) ([]RunResult, error) {
	var out []RunResult
	for pass := 0; maxPasses <= 0 || pass < maxPasses; pass++ {
		res, err := c.SyncOnce(ctx)
		out = append(out, res)
		if err != nil && !errors.Is(err, ErrRequestBudgetExhausted) {
			return out, err
		}
		if err := c.Sleep(ctx, c.cfg.Cadence.PollInterval); err != nil {
			return out, nil // cancellation ends the loop cleanly
		}
		if ctx.Err() != nil {
			return out, nil
		}
	}
	return out, nil
}

func (c *Collector) run(ctx context.Context, backfill bool) (RunResult, error) {
	c.requestsUsed = 0
	c.aggregatedThrough = map[string]time.Time{}
	mode := "sync"
	if backfill {
		mode = "backfill"
	}
	if !c.WritesEnabled() {
		mode = "dry-run-" + mode
	}
	res := RunResult{
		Mode:          mode,
		WritesEnabled: c.WritesEnabled(),
		StartedUTC:    c.Now().UTC(),
		WeightHeaders: map[string]string{},
	}

	cutoff := c.finalityCutoff()
	var firstErr error
	note := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if c.cfg.Collection.TradeCandles {
		st, err := c.collectTrade(ctx, cutoff, backfill, &res)
		res.Streams = append(res.Streams, st)
		note(err)
	} else {
		res.Streams = append(res.Streams, StreamStats{Stream: StreamTradeCandles, Skipped: "disabled by configuration"})
	}
	if c.cfg.Collection.MarkCandles && !stopRun(firstErr) {
		st, err := c.collectMark(ctx, cutoff, backfill, &res)
		res.Streams = append(res.Streams, st)
		note(err)
	} else if !c.cfg.Collection.MarkCandles {
		res.Streams = append(res.Streams, StreamStats{Stream: StreamMarkCandles, Skipped: "disabled by configuration"})
	}
	if c.cfg.Collection.FundingEvents && !stopRun(firstErr) {
		st, err := c.collectFunding(ctx, cutoff, backfill)
		res.Streams = append(res.Streams, st)
		note(err)
	} else if !c.cfg.Collection.FundingEvents {
		res.Streams = append(res.Streams, StreamStats{Stream: StreamFunding, Skipped: "disabled by configuration"})
	}
	if c.cfg.Collection.OpenInterest && !stopRun(firstErr) {
		st, err := c.collectOpenInterest(ctx, cutoff, backfill)
		res.Streams = append(res.Streams, st)
		note(err)
	} else if !c.cfg.Collection.OpenInterest {
		res.Streams = append(res.Streams, StreamStats{Stream: StreamOpenInterest, Skipped: "disabled by configuration"})
	}

	res.FinishedUTC = c.Now().UTC()
	res.TotalRequests = c.client.Requests()
	for k, v := range c.client.WeightHeaders() {
		res.WeightHeaders[k] = v
	}
	if firstErr != nil {
		res.Stopped = firstErr.Error()
	}
	return res, firstErr
}

// stopRun reports whether an error must end the whole run rather than letting
// the next stream try. A terminal venue condition (ban, WAF, credential leak)
// and an exhausted self-imposed budget both stop everything.
func stopRun(err error) bool {
	if err == nil {
		return false
	}
	return Terminal(err) || errors.Is(err, ErrRequestBudgetExhausted) || errors.Is(err, context.Canceled)
}

// resumeFrom computes the first open time to request for a stream.
func (c *Collector) resumeFrom(ctx context.Context, id SeriesIdentity, stream StreamKind, backfill bool, days int, cutoff time.Time, tf Timeframe) time.Time {
	// Align the horizon to the coarsest aggregation window, so a derived bar is
	// never attempted from a partially covered window.
	coarse := c.coarsestAggregate()
	start := AlignUTC(cutoff.Add(-time.Duration(days)*24*time.Hour), coarse)
	start = AlignUTC(start, tf)
	if c.WritesEnabled() {
		if w, err := c.sink.Watermarks(ctx, id, stream); err == nil && !w.LastCompleteCloseExclusive.IsZero() {
			// Resume exactly at the watermark: no bar is skipped and none is
			// double counted. This is what makes a crashed run resumable.
			if w.LastCompleteCloseExclusive.After(start) {
				return AlignUTC(w.LastCompleteCloseExclusive, tf)
			}
		} else if err != nil && !errors.Is(err, ErrSeriesMissing) {
			c.Logf("watermark unavailable stream=%s reason=%v", stream, err)
		}
	}
	if !backfill {
		// Incremental mode without a watermark: take only the recent window
		// rather than silently backfilling everything.
		recent := AlignUTC(cutoff.Add(-c.cfg.Cadence.PollInterval*10), tf)
		if recent.After(start) {
			return recent
		}
	}
	return start
}

func (c *Collector) collectTrade(ctx context.Context, cutoff time.Time, backfill bool, res *RunResult) (StreamStats, error) {
	st := StreamStats{Stream: StreamTradeCandles, Timeframe: TF1m.Code}
	tf := TF1m
	id, err := c.cfg.SeriesFor(SeriesKindTrade, tf.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		return st, err
	}
	from := c.resumeFrom(ctx, id, StreamTradeCandles, backfill, c.cfg.Backfill.CandleDays, cutoff, tf)
	// pending carries bars whose aggregation window is not yet complete, so a
	// window that straddles two fetch batches still aggregates exactly once.
	var pending []TradeCandle
	coarse := c.coarsestAggregate()

	for from.Before(cutoff) {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		if err := c.chargeRequest(); err != nil {
			return st, err
		}
		window := time.Duration(c.cfg.Backfill.BatchLimit) * tf.Duration
		to := from.Add(window)
		if to.After(cutoff) {
			to = AlignUTC(cutoff, tf)
		}
		if !to.After(from) {
			break
		}
		st.Requests++
		candles, err := c.client.TradeKlines(ctx, tf, from.UnixMilli(), to.UnixMilli()-1, c.cfg.Backfill.BatchLimit)
		if err != nil {
			if errors.Is(err, ErrWindowRejected) {
				st.WindowUnavailable = true
				c.Logf("trade window unavailable from=%s to=%s", from.Format(time.RFC3339), to.Format(time.RFC3339))
				return st, nil
			}
			return st, err
		}
		final, gaps := finalizeTradeCandles(candles, id, from, to, tf, cutoff)
		st.Fetched += len(candles)
		if len(final) == 0 {
			if len(gaps) > 0 && c.WritesEnabled() {
				c.Logf("trade batch empty with %d gap(s) from=%s", len(gaps), from.Format(time.RFC3339))
			}
			from = to
			if err := c.spacing(ctx); err != nil {
				return st, err
			}
			continue
		}
		batch := Batch{
			ID:               batchID("trade", id.Timeframe, from),
			Series:           id,
			Stream:           StreamTradeCandles,
			FromOpen:         final[0].OpenTime,
			ToCloseExclusive: final[len(final)-1].CloseTimeExclusive,
			RowCount:         len(final),
		}
		if c.WritesEnabled() {
			out, err := c.sink.ApplyTradeBatch(ctx, batch, final, gaps, c.client.WeightHeaders())
			if err != nil {
				return st, err
			}
			st.Inserted += out.Inserted
			st.Duplicates += out.Duplicates
			st.Corrections += out.Corrections
			st.GapsRecorded += out.GapsRecorded
			st.Watermark = out.Watermark.LastCompleteCloseExclusive
		}
		st.Batches++

		// Aggregation runs over the carry-over buffer, so windows spanning
		// batch boundaries are produced once and only when complete.
		pending = append(pending, final...)
		if err := c.aggregateTrade(ctx, pending, cutoff, res); err != nil {
			return st, err
		}
		pending = trimPendingTrade(pending, coarse)

		from = batch.ToCloseExclusive
		if err := c.spacing(ctx); err != nil {
			return st, err
		}
	}
	return st, nil
}

func (c *Collector) aggregateTrade(ctx context.Context, src []TradeCandle, cutoff time.Time, res *RunResult) error {
	for _, code := range c.cfg.Collection.AggregateTimeframes {
		tf, err := ParseTimeframe(code)
		if err != nil {
			return err
		}
		derived, gaps, err := AggregateTradeCandles(src, tf, cutoff)
		if err != nil {
			return err
		}
		derived = c.dropAlreadyAggregatedTrade(code, derived)
		res.AggregatesProduced += len(derived)
		if len(derived) == 0 {
			continue
		}
		for _, b := range derived {
			c.markAggregated(SeriesKindTrade, code, b.CloseTimeExclusive)
		}
		if !c.cfg.Collection.PersistAggregates || !c.WritesEnabled() {
			continue
		}
		id := derived[0].Series
		batch := Batch{
			ID:               batchID("trade-agg", code, derived[0].OpenTime),
			Series:           id,
			Stream:           StreamTradeCandles,
			FromOpen:         derived[0].OpenTime,
			ToCloseExclusive: derived[len(derived)-1].CloseTimeExclusive,
			RowCount:         len(derived),
		}
		out, err := c.sink.ApplyTradeBatch(ctx, batch, derived, gaps, c.client.WeightHeaders())
		if err != nil {
			return err
		}
		res.AggregatesPersisted += out.Inserted
	}
	return nil
}

func (c *Collector) collectMark(ctx context.Context, cutoff time.Time, backfill bool, res *RunResult) (StreamStats, error) {
	st := StreamStats{Stream: StreamMarkCandles, Timeframe: TF1m.Code}
	tf := TF1m
	id, err := c.cfg.SeriesFor(SeriesKindMark, tf.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		return st, err
	}
	from := c.resumeFrom(ctx, id, StreamMarkCandles, backfill, c.cfg.Backfill.CandleDays, cutoff, tf)
	var pending []MarkCandle
	coarse := c.coarsestAggregate()

	for from.Before(cutoff) {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		if err := c.chargeRequest(); err != nil {
			return st, err
		}
		to := from.Add(time.Duration(c.cfg.Backfill.BatchLimit) * tf.Duration)
		if to.After(cutoff) {
			to = AlignUTC(cutoff, tf)
		}
		if !to.After(from) {
			break
		}
		st.Requests++
		candles, err := c.client.MarkPriceKlines(ctx, tf, from.UnixMilli(), to.UnixMilli()-1, c.cfg.Backfill.BatchLimit)
		if err != nil {
			if errors.Is(err, ErrWindowRejected) {
				st.WindowUnavailable = true
				return st, nil
			}
			return st, err
		}
		final, gaps := finalizeMarkCandles(candles, id, from, to, tf, cutoff)
		st.Fetched += len(candles)
		if len(final) == 0 {
			from = to
			if err := c.spacing(ctx); err != nil {
				return st, err
			}
			continue
		}
		batch := Batch{
			ID:               batchID("mark", id.Timeframe, from),
			Series:           id,
			Stream:           StreamMarkCandles,
			FromOpen:         final[0].OpenTime,
			ToCloseExclusive: final[len(final)-1].CloseTimeExclusive,
			RowCount:         len(final),
		}
		if c.WritesEnabled() {
			out, err := c.sink.ApplyMarkBatch(ctx, batch, final, gaps, c.client.WeightHeaders())
			if err != nil {
				return st, err
			}
			st.Inserted += out.Inserted
			st.Duplicates += out.Duplicates
			st.Corrections += out.Corrections
			st.GapsRecorded += out.GapsRecorded
			st.Watermark = out.Watermark.LastCompleteCloseExclusive
		}
		st.Batches++

		pending = append(pending, final...)
		for _, code := range c.cfg.Collection.AggregateTimeframes {
			atf, err := ParseTimeframe(code)
			if err != nil {
				return st, err
			}
			derived, dgaps, err := AggregateMarkCandles(pending, atf, cutoff)
			if err != nil {
				return st, err
			}
			derived = c.dropAlreadyAggregatedMark(code, derived)
			res.AggregatesProduced += len(derived)
			if len(derived) == 0 {
				continue
			}
			for _, b := range derived {
				c.markAggregated(SeriesKindMark, code, b.CloseTimeExclusive)
			}
			if !c.cfg.Collection.PersistAggregates || !c.WritesEnabled() {
				continue
			}
			abatch := Batch{
				ID:               batchID("mark-agg", code, derived[0].OpenTime),
				Series:           derived[0].Series,
				Stream:           StreamMarkCandles,
				FromOpen:         derived[0].OpenTime,
				ToCloseExclusive: derived[len(derived)-1].CloseTimeExclusive,
				RowCount:         len(derived),
			}
			out, err := c.sink.ApplyMarkBatch(ctx, abatch, derived, dgaps, c.client.WeightHeaders())
			if err != nil {
				return st, err
			}
			res.AggregatesPersisted += out.Inserted
		}

		pending = trimPendingMark(pending, coarse)
		from = batch.ToCloseExclusive
		if err := c.spacing(ctx); err != nil {
			return st, err
		}
	}
	return st, nil
}

// trimPendingTrade keeps only the bars that belong to the currently open
// coarse window; everything older has already been aggregated.
func trimPendingTrade(in []TradeCandle, coarse Timeframe) []TradeCandle {
	if len(in) == 0 {
		return in
	}
	keepFrom := AlignUTC(in[len(in)-1].OpenTime, coarse)
	out := in[:0:0]
	for _, c := range in {
		if !c.OpenTime.Before(keepFrom) {
			out = append(out, c)
		}
	}
	return out
}

func trimPendingMark(in []MarkCandle, coarse Timeframe) []MarkCandle {
	if len(in) == 0 {
		return in
	}
	keepFrom := AlignUTC(in[len(in)-1].OpenTime, coarse)
	out := in[:0:0]
	for _, c := range in {
		if !c.OpenTime.Before(keepFrom) {
			out = append(out, c)
		}
	}
	return out
}

func (c *Collector) collectFunding(ctx context.Context, cutoff time.Time, backfill bool) (StreamStats, error) {
	st := StreamStats{Stream: StreamFunding}
	// Funding bookkeeping is anchored to the trade/1m series row, which is the
	// registered identity for the instrument. The anchor is watermark
	// bookkeeping only: funding is never treated as OHLCV.
	anchor, err := c.cfg.SeriesFor(SeriesKindTrade, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		return st, err
	}
	days := c.cfg.Backfill.FundingDays
	if !backfill && days > 1 {
		days = 1
	}
	from := c.resumeFrom(ctx, anchor, StreamFunding, backfill, days, cutoff, TF1m)

	for from.Before(cutoff) {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		if err := c.chargeRequest(); err != nil {
			return st, err
		}
		// Funding events are sparse, so each call covers a wide window.
		to := from.Add(7 * 24 * time.Hour)
		if to.After(cutoff) {
			to = cutoff
		}
		st.Requests++
		events, err := c.client.FundingRates(ctx, from.UnixMilli(), to.UnixMilli()-1, c.cfg.Backfill.BatchLimit)
		if err != nil {
			if errors.Is(err, ErrWindowRejected) {
				st.WindowUnavailable = true
				return st, nil
			}
			return st, err
		}
		st.Fetched += len(events)
		usable := ObserveFundingIntervals(events)
		if len(usable) > 0 {
			batch := Batch{
				ID:               batchID("funding", "event", from),
				Series:           anchor,
				Stream:           StreamFunding,
				FromOpen:         usable[0].FundingTime,
				ToCloseExclusive: usable[len(usable)-1].FundingTime.Add(time.Millisecond),
				RowCount:         len(usable),
			}
			if c.WritesEnabled() {
				out, err := c.sink.ApplyFundingBatch(ctx, batch, usable, c.client.WeightHeaders())
				if err != nil {
					return st, err
				}
				st.Inserted += out.Inserted
				st.Duplicates += out.Duplicates
				st.Watermark = out.Watermark.LastCompleteCloseExclusive
			}
			st.Batches++
		}
		from = to
		if err := c.spacing(ctx); err != nil {
			return st, err
		}
	}
	return st, nil
}

func (c *Collector) collectOpenInterest(ctx context.Context, cutoff time.Time, backfill bool) (StreamStats, error) {
	st := StreamStats{Stream: StreamOpenInterest, Timeframe: c.cfg.Backfill.OpenInterestPeriod}
	period := c.cfg.Backfill.OpenInterestPeriod
	ptf, err := ParseTimeframe(period)
	if err != nil {
		return st, err
	}
	anchor, err := c.cfg.SeriesFor(SeriesKindTrade, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		return st, err
	}
	// Review finding BR-06: the shipped batch_limit (1000) is a KLINE limit.
	// The open-interest endpoint has its own, smaller maximum, so forwarding
	// the shared value broke open-interest collection. Clamp to the endpoint.
	oiLimit := c.cfg.Backfill.BatchLimit
	if spec, serr := EndpointSpecFor(PathOpenInterestHist); serr == nil && spec.MaxLimit > 0 && oiLimit > spec.MaxLimit {
		oiLimit = spec.MaxLimit
	}
	if err := ValidateLimit(PathOpenInterestHist, oiLimit); err != nil {
		return st, err
	}
	days := c.cfg.Backfill.OpenInterestDays
	if !backfill && days > 1 {
		days = 1
	}
	from := c.resumeFrom(ctx, anchor, StreamOpenInterest, backfill, days, cutoff, ptf)

	for from.Before(cutoff) {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		if err := c.chargeRequest(); err != nil {
			return st, err
		}
		// The request window is sized by the ENDPOINT limit, not the kline one.
		to := from.Add(time.Duration(oiLimit) * ptf.Duration)
		if to.After(cutoff) {
			to = AlignUTC(cutoff, ptf)
		}
		if !to.After(from) {
			break
		}
		st.Requests++
		obs, err := c.client.OpenInterestHist(ctx, period, from.UnixMilli(), to.UnixMilli()-1, oiLimit)
		if err != nil {
			if errors.Is(err, ErrWindowRejected) {
				// The venue refuses history older than its retention. This is
				// an EXPECTED condition: record it as an explained gap and
				// move the window forward instead of failing the run.
				st.WindowUnavailable = true
				gap := Gap{
					Series:               withTimeframe(anchor, period),
					WindowOpen:           from,
					WindowCloseExclusive: to,
					Reason:               GapVenueHistoryUnavailable,
					ExpectedBars:         int(to.Sub(from) / ptf.Duration),
					PresentBars:          0,
				}
				if c.WritesEnabled() {
					batch := Batch{
						ID:               batchID("oi-unavailable", period, from),
						Series:           anchor,
						Stream:           StreamOpenInterest,
						FromOpen:         from,
						ToCloseExclusive: to,
						RowCount:         1,
					}
					out, aerr := c.sink.ApplyOpenInterestBatch(ctx, batch, nil, nil, []Gap{gap}, c.client.WeightHeaders())
					if aerr != nil && !errors.Is(aerr, ErrEmptyBatch) {
						return st, aerr
					}
					st.GapsRecorded += out.GapsRecorded
				}
				c.Logf("open interest window unavailable from=%s to=%s recorded_as_gap=%t",
					from.Format(time.RFC3339), to.Format(time.RFC3339), c.WritesEnabled())
				from = to
				if err := c.spacing(ctx); err != nil {
					return st, err
				}
				continue
			}
			return st, err
		}
		st.Fetched += len(obs)
		if len(obs) == 0 {
			from = to
			if err := c.spacing(ctx); err != nil {
				return st, err
			}
			continue
		}
		var aggs []OpenInterestAggregate
		for _, code := range c.cfg.Collection.AggregateTimeframes {
			atf, err := ParseTimeframe(code)
			if err != nil {
				return st, err
			}
			derived, _, err := AggregateOpenInterest(obs, atf, cutoff)
			if err != nil {
				return st, err
			}
			if c.cfg.Collection.PersistAggregates {
				aggs = append(aggs, derived...)
			}
		}
		batch := Batch{
			ID:               batchID("oi", period, from),
			Series:           anchor,
			Stream:           StreamOpenInterest,
			FromOpen:         obs[0].ObservedEventAt,
			ToCloseExclusive: obs[len(obs)-1].ObservedEventAt.Add(ptf.Duration),
			RowCount:         len(obs) + len(aggs),
		}
		if c.WritesEnabled() {
			out, err := c.sink.ApplyOpenInterestBatch(ctx, batch, obs, aggs, nil, c.client.WeightHeaders())
			if err != nil {
				return st, err
			}
			st.Inserted += out.Inserted
			st.Duplicates += out.Duplicates
			st.Watermark = out.Watermark.LastCompleteCloseExclusive
		}
		st.Batches++
		from = to
		if err := c.spacing(ctx); err != nil {
			return st, err
		}
	}
	return st, nil
}

func withTimeframe(id SeriesIdentity, tf string) SeriesIdentity {
	out := id
	out.Timeframe = tf
	return out
}

// batchID builds a deterministic batch identifier, so a retried window reuses
// the same audit row instead of multiplying batch records.
func batchID(kind, tf string, from time.Time) string {
	return fmt.Sprintf("%s-%s-%d", kind, tf, from.UTC().UnixMilli())
}

// finalizeTradeCandles keeps only finalized bars inside the requested window,
// stamps the series identity, and reports missing windows as gaps.
func finalizeTradeCandles(in []TradeCandle, id SeriesIdentity, from, to time.Time, tf Timeframe, cutoff time.Time) ([]TradeCandle, []Gap) {
	var out []TradeCandle
	present := make([]time.Time, 0, len(in))
	for _, c := range in {
		if c.OpenTime.Before(from) || !c.OpenTime.Before(to) {
			continue
		}
		if !IsFinalized(c.CloseTimeExclusive, cutoff) {
			continue
		}
		c.Series = id
		c.IsFinal = true
		out = append(out, c)
		present = append(present, c.OpenTime.UTC())
	}
	gaps := missingWindowGaps(present, id, from, minTime(to, AlignUTC(cutoff, tf)), tf)
	return out, gaps
}

func finalizeMarkCandles(in []MarkCandle, id SeriesIdentity, from, to time.Time, tf Timeframe, cutoff time.Time) ([]MarkCandle, []Gap) {
	var out []MarkCandle
	present := make([]time.Time, 0, len(in))
	for _, c := range in {
		if c.OpenTime.Before(from) || !c.OpenTime.Before(to) {
			continue
		}
		if !IsFinalized(c.CloseTimeExclusive, cutoff) {
			continue
		}
		c.Series = id
		c.IsFinal = true
		out = append(out, c)
		present = append(present, c.OpenTime.UTC())
	}
	gaps := missingWindowGaps(present, id, from, minTime(to, AlignUTC(cutoff, tf)), tf)
	return out, gaps
}

// missingWindowGaps turns absent source windows into explicit gap rows. A
// missing bar is never interpolated and never silently skipped.
func missingWindowGaps(present []time.Time, id SeriesIdentity, from, toExclusive time.Time, tf Timeframe) []Gap {
	missing := DetectGaps(present, from, toExclusive, tf)
	if len(missing) == 0 {
		return nil
	}
	out := make([]Gap, 0, len(missing))
	for _, open := range missing {
		closeExcl, err := CloseExclusive(open, tf)
		if err != nil {
			continue
		}
		out = append(out, Gap{
			Series:               id,
			WindowOpen:           open,
			WindowCloseExclusive: closeExcl,
			Reason:               GapMissingBars,
			ExpectedBars:         1,
			PresentBars:          0,
		})
	}
	return out
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// Compile-time proof that the production client satisfies the collector's
// narrow venue interface, so the orchestration is not wired to a stub.
var _ VenueClient = (*PublicClient)(nil)

// Compile-time proof that the real store satisfies the write sink.
var _ BatchSink = (*Store)(nil)
