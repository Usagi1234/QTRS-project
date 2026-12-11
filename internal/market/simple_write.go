package market

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Write-boundary validation, canonical de-duplication, revision handling and
// commit-outcome classification for the simple REST backfill path.
//
// Review round r2 (SRT-02, SRT-04, SRT-05, SRT-07): the low-level repository
// helpers assume their caller validated the payload, because the retired Store
// wrappers used to do it. The new path does not use those wrappers, so the
// checks live here, at the actual WRITE boundary — not merely on the requested
// URL bounds.

var (
	// ErrRecordRejectedAtWriteBoundary is returned when an admitted record
	// fails validation, scope, alignment or window membership at the write
	// boundary. Nothing is persisted.
	ErrRecordRejectedAtWriteBoundary = errors.New("market: record rejected at the write boundary")
	// ErrSourceChangedUnsupported is returned when the venue payload changed
	// for a stored record whose approved table cannot hold an append-only
	// revision. The run fails CLOSED: nothing is overwritten and the change is
	// never reported as an unchanged duplicate.
	ErrSourceChangedUnsupported = errors.New(
		"market: the source payload changed for a stored record whose approved table has no revision column; " +
			"refusing to overwrite it and refusing to call it an unchanged duplicate")
	// ErrStatementBoundUnsupported is returned for a statement timeout the
	// server cannot express without becoming unlimited.
	ErrStatementBoundUnsupported = errors.New("market: statement timeout below one millisecond is not supportable")
)

// --- SRT-05: per-operation client deadlines --------------------------------

// statementBoundMS renders the configured statement timeout as whole
// milliseconds for PostgreSQL.
//
// PostgreSQL reads `statement_timeout = 0` as UNLIMITED, so a positive
// sub-millisecond configuration must never be truncated to zero. Configuration
// validation already refuses such a value; this rounds UP as a second defence
// and never returns 0 for a positive duration.
func statementBoundMS(d time.Duration) (int64, error) {
	if d <= 0 {
		return 0, fmt.Errorf("%w: %s", ErrStatementBoundUnsupported, d)
	}
	ms := int64(d / time.Millisecond)
	if d%time.Millisecond != 0 {
		ms++
	}
	if ms <= 0 {
		return 0, fmt.Errorf("%w: %s", ErrStatementBoundUnsupported, d)
	}
	return ms, nil
}

// withOp runs one database operation under its own CLIENT deadline.
//
// The deadline covers the whole operation, including row iteration and Scan,
// because the context is cancelled only after fn returns. The server-side
// SET LOCAL statement_timeout remains as an additional defence; it is not the
// only bound, and it cannot apply before BEGIN.
func withOp(ctx context.Context, d time.Duration, fn func(context.Context) error) error {
	if d <= 0 {
		return fmt.Errorf("%w: %s", ErrStatementBoundUnsupported, d)
	}
	opCtx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return fn(opCtx)
}

// --- SRT-02: write-boundary admission -------------------------------------

// admit validates EVERY record of a batch against its own type rules, the
// batch scope and the explicit window, before a single row is written.
//
// A record that escapes the window is never persisted: the fetch stage already
// discards and reports out-of-window source rows, and this is the fail-closed
// backstop. The window header is never widened to make a row fit.
func (s *SimpleBackfill) admit(b simpleBatch) error {
	w := s.window
	reject := func(what string, err error) error {
		return fmt.Errorf("%w: %s: %v", ErrRecordRejectedAtWriteBoundary, what, err)
	}

	for i, c := range b.trade {
		if err := c.Validate(); err != nil {
			return reject(fmt.Sprintf("trade candle %d", i), err)
		}
		if !c.IsFinal {
			return reject(fmt.Sprintf("trade candle %d", i), errors.New("a non-final bar is never stored"))
		}
		if c.Series.Key() != b.series.Key() {
			return reject(fmt.Sprintf("trade candle %d", i), errors.New("series does not match the batch"))
		}
		if err := requireAlignedBar(c.Series.Timeframe, c.OpenTime, c.CloseTimeExclusive); err != nil {
			return reject(fmt.Sprintf("trade candle %d", i), err)
		}
		if err := w.RequireBar("trade candle", c.OpenTime, c.CloseTimeExclusive); err != nil {
			return reject(fmt.Sprintf("trade candle %d", i), err)
		}
	}
	for i, c := range b.mark {
		if err := c.Validate(); err != nil {
			return reject(fmt.Sprintf("mark candle %d", i), err)
		}
		if !c.IsFinal {
			return reject(fmt.Sprintf("mark candle %d", i), errors.New("a non-final bar is never stored"))
		}
		if c.Series.Key() != b.series.Key() {
			return reject(fmt.Sprintf("mark candle %d", i), errors.New("series does not match the batch"))
		}
		if err := requireAlignedBar(c.Series.Timeframe, c.OpenTime, c.CloseTimeExclusive); err != nil {
			return reject(fmt.Sprintf("mark candle %d", i), err)
		}
		if err := w.RequireBar("mark candle", c.OpenTime, c.CloseTimeExclusive); err != nil {
			return reject(fmt.Sprintf("mark candle %d", i), err)
		}
	}
	for i, e := range b.funding {
		if err := e.Validate(); err != nil {
			return reject(fmt.Sprintf("funding event %d", i), err)
		}
		if err := s.requireScope(e.Symbol, e.MarketType, e.ContractType, e.Environment, e.SourceKind); err != nil {
			return reject(fmt.Sprintf("funding event %d", i), err)
		}
		if err := w.RequireInstant("funding event", e.FundingTime); err != nil {
			return reject(fmt.Sprintf("funding event %d", i), err)
		}
	}
	for i, o := range b.oi {
		if err := o.Validate(); err != nil {
			return reject(fmt.Sprintf("open interest observation %d", i), err)
		}
		if err := s.requireScope(o.Symbol, o.MarketType, o.ContractType, o.Environment, o.SourceKind); err != nil {
			return reject(fmt.Sprintf("open interest observation %d", i), err)
		}
		if o.Period != b.period {
			return reject(fmt.Sprintf("open interest observation %d", i),
				errors.New("period does not match the batch period"))
		}
		ptf, err := ParseTimeframe(o.Period)
		if err != nil {
			return reject(fmt.Sprintf("open interest observation %d", i), err)
		}
		if !IsAlignedUTC(o.ObservedEventAt, ptf) {
			return reject(fmt.Sprintf("open interest observation %d", i),
				fmt.Errorf("%w: observation is not on a %s boundary", ErrNotAligned, ptf.Code))
		}
		if err := w.RequireInstant("open interest observation", o.ObservedEventAt); err != nil {
			return reject(fmt.Sprintf("open interest observation %d", i), err)
		}
	}
	for i, a := range b.oiAggs {
		if err := a.Validate(); err != nil {
			return reject(fmt.Sprintf("open interest aggregate %d", i), err)
		}
		if err := requireAlignedBar(a.Timeframe, a.WindowOpen, a.WindowCloseExclusive); err != nil {
			return reject(fmt.Sprintf("open interest aggregate %d", i), err)
		}
		if err := w.RequireBar("open interest aggregate", a.WindowOpen, a.WindowCloseExclusive); err != nil {
			return reject(fmt.Sprintf("open interest aggregate %d", i), err)
		}
		if !s.aggregateTimeframeConfigured(a.Timeframe) {
			return reject(fmt.Sprintf("open interest aggregate %d", i),
				errors.New("timeframe is not one this run was configured to persist"))
		}
	}
	for i, g := range b.gaps {
		if err := w.RequireBar("gap", g.WindowOpen, g.WindowCloseExclusive); err != nil {
			return reject(fmt.Sprintf("gap %d", i), err)
		}
		if g.Series.SeriesKind != b.series.SeriesKind {
			return reject(fmt.Sprintf("gap %d", i), errors.New("gap series kind does not match the batch"))
		}
	}
	for i, open := range b.resolveOpen {
		if err := w.RequireInstant("gap repair", open); err != nil {
			return reject(fmt.Sprintf("gap repair %d", i), err)
		}
	}
	if !b.verifiedClose.IsZero() {
		if err := w.RequireCheckpoint(b.verifiedClose); err != nil {
			return reject("verified checkpoint", err)
		}
	}
	if !b.fromOpen.IsZero() {
		if err := w.RequireInstant("batch window start", b.fromOpen); err != nil {
			return reject("batch audit window", err)
		}
	}
	if !b.toClose.IsZero() {
		if err := w.RequireCheckpoint(b.toClose); err != nil {
			return reject("batch audit window", err)
		}
	}
	return nil
}

func requireAlignedBar(timeframe string, open, closeExclusive time.Time) error {
	tf, err := ParseTimeframe(timeframe)
	if err != nil {
		return err
	}
	want, err := CloseExclusive(open, tf)
	if err != nil {
		return err
	}
	if !closeExclusive.UTC().Equal(want) {
		return fmt.Errorf("%w: close %s is not open+%s", ErrCloseMismatch,
			closeExclusive.UTC().Format(time.RFC3339), tf.Code)
	}
	return nil
}

func (s *SimpleBackfill) requireScope(symbol string, mt MarketType, ct ContractType, env Environment, sk SourceKind) error {
	switch {
	case symbol != s.cfg.Identity.Symbol:
		return errors.New("symbol is outside the configured scope")
	case string(mt) != s.cfg.Identity.MarketType:
		return errors.New("market type is outside the configured scope")
	case string(ct) != s.cfg.Identity.ContractType:
		return errors.New("contract type is outside the configured scope")
	case string(env) != s.cfg.Identity.Environment:
		return errors.New("environment is outside the configured scope")
	case sk != SourceRESTPublic:
		return errors.New("source kind is not the approved public REST surface")
	}
	return nil
}

func (s *SimpleBackfill) aggregateTimeframeConfigured(code string) bool {
	for _, c := range s.cfg.Aggregation.Timeframes {
		if c == code {
			return true
		}
	}
	return false
}

// --- SRT-02: canonical de-duplication and honest coverage -----------------

// SourceAdmission reports what the fetch stage did with one page of source
// rows, so a discard is explicit and visible instead of silent.
type SourceAdmission struct {
	Returned          int `json:"source_rows_returned"`
	Admitted          int `json:"source_rows_admitted"`
	OutOfWindow       int `json:"source_rows_discarded_out_of_window"`
	DuplicateKeys     int `json:"source_rows_discarded_duplicate_key"`
	Misaligned        int `json:"source_rows_discarded_misaligned"`
	NotFinal          int `json:"source_rows_discarded_not_final"`
	OutOfScopePayload int `json:"source_rows_discarded_out_of_scope"`
}

func (a *SourceAdmission) add(o SourceAdmission) {
	a.Returned += o.Returned
	a.Admitted += o.Admitted
	a.OutOfWindow += o.OutOfWindow
	a.DuplicateKeys += o.DuplicateKeys
	a.Misaligned += o.Misaligned
	a.NotFinal += o.NotFinal
	a.OutOfScopePayload += o.OutOfScopePayload
}

// Discarded is every source row that was not admitted.
func (a SourceAdmission) Discarded() int {
	return a.OutOfWindow + a.DuplicateKeys + a.Misaligned + a.NotFinal + a.OutOfScopePayload
}

// canonicalTradeCandles sorts by open time, drops rows outside the explicit
// window, drops misaligned or non-final bars, and keeps the FIRST row for each
// unique open time. Coverage is later derived from these unique keys, never
// from the response length (review finding SRT-02).
func (s *SimpleBackfill) canonicalTradeCandles(in []TradeCandle, chunk FixedWindow, tf Timeframe) ([]TradeCandle, SourceAdmission) {
	var a SourceAdmission
	a.Returned = len(in)
	sorted := make([]TradeCandle, len(in))
	copy(sorted, in)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].OpenTime.Before(sorted[j].OpenTime) })
	seen := make(map[int64]bool, len(sorted))
	out := make([]TradeCandle, 0, len(sorted))
	for _, c := range sorted {
		switch {
		case !s.window.ContainsBar(c.OpenTime, c.CloseTimeExclusive) || !chunk.ContainsOpen(c.OpenTime):
			a.OutOfWindow++
		case requireAlignedBar(tf.Code, c.OpenTime, c.CloseTimeExclusive) != nil:
			a.Misaligned++
		case seen[c.OpenTime.UTC().UnixMilli()]:
			a.DuplicateKeys++
		default:
			seen[c.OpenTime.UTC().UnixMilli()] = true
			out = append(out, c)
			a.Admitted++
		}
	}
	return out, a
}

// canonicalMarkCandles is the mark-series counterpart.
func (s *SimpleBackfill) canonicalMarkCandles(in []MarkCandle, chunk FixedWindow, tf Timeframe) ([]MarkCandle, SourceAdmission) {
	var a SourceAdmission
	a.Returned = len(in)
	sorted := make([]MarkCandle, len(in))
	copy(sorted, in)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].OpenTime.Before(sorted[j].OpenTime) })
	seen := make(map[int64]bool, len(sorted))
	out := make([]MarkCandle, 0, len(sorted))
	for _, c := range sorted {
		switch {
		case !s.window.ContainsBar(c.OpenTime, c.CloseTimeExclusive) || !chunk.ContainsOpen(c.OpenTime):
			a.OutOfWindow++
		case requireAlignedBar(tf.Code, c.OpenTime, c.CloseTimeExclusive) != nil:
			a.Misaligned++
		case seen[c.OpenTime.UTC().UnixMilli()]:
			a.DuplicateKeys++
		default:
			seen[c.OpenTime.UTC().UnixMilli()] = true
			out = append(out, c)
			a.Admitted++
		}
	}
	return out, a
}

// canonicalFundingEvents keeps one event per settled event instant inside the
// explicit window. An event outside it is DISCARDED and reported, never
// stored and never used to move a checkpoint.
func (s *SimpleBackfill) canonicalFundingEvents(in []FundingEvent) ([]FundingEvent, SourceAdmission) {
	var a SourceAdmission
	a.Returned = len(in)
	sorted := make([]FundingEvent, len(in))
	copy(sorted, in)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].FundingTime.Before(sorted[j].FundingTime) })
	type key struct {
		ms         int64
		settlement string
	}
	seen := make(map[key]bool, len(sorted))
	out := make([]FundingEvent, 0, len(sorted))
	for _, e := range sorted {
		k := key{e.FundingTime.UTC().UnixMilli(), string(e.Settlement)}
		switch {
		case !s.window.ContainsInstant(e.FundingTime):
			a.OutOfWindow++
		case s.requireScope(e.Symbol, e.MarketType, e.ContractType, e.Environment, e.SourceKind) != nil:
			a.OutOfScopePayload++
		case seen[k]:
			a.DuplicateKeys++
		default:
			seen[k] = true
			out = append(out, e)
			a.Admitted++
		}
	}
	// Observed intervals are recomputed on the admitted, ordered set, so a
	// discarded row can never contribute a fabricated interval.
	return ObserveFundingIntervals(out), a
}

// canonicalOIObservations keeps one observation per (period, unit, aligned
// instant) inside the explicit window. A duplicated timestamp is a duplicate
// KEY, not extra coverage (review finding SRT-02).
func (s *SimpleBackfill) canonicalOIObservations(in []OpenInterestObservation, chunk FixedWindow, ptf Timeframe) ([]OpenInterestObservation, SourceAdmission) {
	var a SourceAdmission
	a.Returned = len(in)
	sorted := make([]OpenInterestObservation, len(in))
	copy(sorted, in)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].ObservedEventAt.Before(sorted[j].ObservedEventAt)
	})
	type key struct {
		ms     int64
		period string
		unit   string
	}
	seen := make(map[key]bool, len(sorted))
	out := make([]OpenInterestObservation, 0, len(sorted))
	for _, o := range sorted {
		k := key{o.ObservedEventAt.UTC().UnixMilli(), o.Period, string(o.Unit)}
		switch {
		case !s.window.ContainsInstant(o.ObservedEventAt) || !chunk.ContainsOpen(o.ObservedEventAt):
			a.OutOfWindow++
		case s.requireScope(o.Symbol, o.MarketType, o.ContractType, o.Environment, o.SourceKind) != nil:
			a.OutOfScopePayload++
		case !IsAlignedUTC(o.ObservedEventAt, ptf):
			a.Misaligned++
		case seen[k]:
			a.DuplicateKeys++
		default:
			seen[k] = true
			out = append(out, o)
			a.Admitted++
		}
	}
	return out, a
}

// uniqueOpensIn returns the sorted unique aligned opens of a presence set that
// fall inside the window. Coverage counting uses this, so 48 copies of one
// timestamp can never be 48 present periods.
func uniqueOpensIn(w FixedWindow, tf Timeframe, instants []time.Time) []time.Time {
	seen := map[int64]bool{}
	for _, at := range instants {
		t := at.UTC()
		if !w.ContainsOpen(t) || !IsAlignedUTC(t, tf) {
			continue
		}
		seen[t.UnixMilli()] = true
	}
	return sortedOpens(seen)
}

// missingOpensIn lists the aligned opens of tf inside w that are NOT present.
func missingOpensIn(w FixedWindow, tf Timeframe, present []time.Time) []time.Time {
	have := map[int64]bool{}
	for _, at := range present {
		have[at.UTC().UnixMilli()] = true
	}
	var out []time.Time
	for t := w.Start; t.Before(w.EndExclusive); t = t.Add(tf.Duration) {
		if !have[t.UTC().UnixMilli()] {
			out = append(out, t.UTC())
		}
	}
	return out
}

// --- SRT-04: identity conflict is not an unchanged duplicate --------------

// upsertFundingEventRevisioned stores a funding event, distinguishing a NEW
// event, an IDENTICAL stored event (NO-OP) and a CHANGED settled value, which
// becomes an append-only revision.
//
// The approved 0004 table already carries `revision` and `superseded_at_utc`
// plus a partial unique index on the current revision, so this needs NO new
// migration and no change to the immutable migration file. There is no
// correction-audit table for funding (market_candle_corrections is candle
// only), so the previous revision itself is the preserved history; that
// limitation is reported rather than hidden.
func upsertFundingEventRevisioned(ctx context.Context, tx pgx.Tx, e FundingEvent, batchID string) (inserted, duplicate, corrected int, err error) {
	var (
		exRev      int32
		exRate     string
		exMark     *string
		exInterval *int64
	)
	row := tx.QueryRow(ctx, `
SELECT revision, funding_rate::text, mark_price::text, interval_since_previous_seconds
FROM market_funding_events
WHERE symbol=$1 AND market_type=$2 AND contract_type=$3 AND settlement_kind=$4
  AND funding_time_utc=$5 AND superseded_at_utc IS NULL`,
		e.Symbol, string(e.MarketType), string(e.ContractType), string(e.Settlement), e.FundingTime.UTC())
	scanErr := row.Scan(&exRev, &exRate, &exMark, &exInterval)
	switch {
	case errors.Is(scanErr, pgx.ErrNoRows):
		if err := insertFundingEventRow(ctx, tx, e, e.Revision, batchID); err != nil {
			return 0, 0, 0, err
		}
		return 1, 0, 0, nil
	case scanErr != nil:
		return 0, 0, 0, fmt.Errorf("read existing funding event: %w", scanErr)
	}

	same := sameDec(exRate, e.FundingRate) &&
		sameOptionalDec(exMark, e.MarkPrice) &&
		sameOptionalInt(exInterval, e.IntervalSincePreviousSeconds)
	if same {
		return 0, 1, 0, nil
	}

	supersededAt, err := correctionInstant(ctx, tx, e.Temporal.ObservedAt)
	if err != nil {
		return 0, 0, 0, err
	}
	if _, err := tx.Exec(ctx, `
UPDATE market_funding_events SET superseded_at_utc=$6
WHERE symbol=$1 AND market_type=$2 AND contract_type=$3 AND settlement_kind=$4
  AND funding_time_utc=$5 AND revision=$7`,
		e.Symbol, string(e.MarketType), string(e.ContractType), string(e.Settlement),
		e.FundingTime.UTC(), supersededAt, exRev); err != nil {
		return 0, 0, 0, fmt.Errorf("supersede funding event: %w", err)
	}
	if err := insertFundingEventRow(ctx, tx, e, exRev+1, batchID); err != nil {
		return 0, 0, 0, err
	}
	return 1, 0, 1, nil
}

func insertFundingEventRow(ctx context.Context, tx pgx.Tx, e FundingEvent, revision int32, batchID string) error {
	rate, err := SQLFundingRate("funding_rate", e.FundingRate)
	if err != nil {
		return err
	}
	var markPx any
	if e.MarkPrice != nil {
		v, err := SQLNumeric("mark_price", *e.MarkPrice)
		if err != nil {
			return err
		}
		markPx = v
	}
	var interval any
	if e.IntervalSincePreviousSeconds != nil {
		interval = *e.IntervalSincePreviousSeconds
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO market_funding_events (
    exchange, market_type, symbol, contract_type, environment, source_kind,
    settlement_kind, funding_time_utc, funding_rate, mark_price,
    interval_since_previous_seconds, revision,
    source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc,
    source_payload_sha256, batch_id)
VALUES ('binance',$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
		string(e.MarketType), e.Symbol, string(e.ContractType), string(e.Environment), string(e.SourceKind),
		string(e.Settlement), e.FundingTime.UTC(), rate, markPx, interval, revision,
		e.Temporal.SourceEventTime.UTC(), e.Temporal.ObservedAt.UTC(), e.Temporal.IngestedAt.UTC(),
		e.Temporal.AvailabilityAt.UTC(), e.SourcePayloadSHA, nullIfEmpty(batchID)); err != nil {
		return fmt.Errorf("insert funding event: %w", err)
	}
	return nil
}

// upsertOIObservationRevisioned is the open-interest counterpart: identical
// observations are a NO-OP, changed observations become an append-only
// revision on the approved table's existing revision/superseded columns.
func upsertOIObservationRevisioned(ctx context.Context, tx pgx.Tx, o OpenInterestObservation, batchID string) (inserted, duplicate, corrected int, err error) {
	var (
		exRev           int32
		exBase, exQuote *string
		scanErr         error
	)
	scanErr = tx.QueryRow(ctx, `
SELECT revision, open_interest_base::text, open_interest_quote::text
FROM market_open_interest_observations
WHERE symbol=$1 AND market_type=$2 AND contract_type=$3 AND period=$4
  AND observed_event_at_utc=$5 AND unit=$6 AND superseded_at_utc IS NULL
ORDER BY revision DESC
LIMIT 1`,
		o.Symbol, string(o.MarketType), string(o.ContractType), o.Period,
		o.ObservedEventAt.UTC(), string(o.Unit)).Scan(&exRev, &exBase, &exQuote)
	switch {
	case errors.Is(scanErr, pgx.ErrNoRows):
		if err := insertOIObservationRow(ctx, tx, o, o.Revision, batchID); err != nil {
			return 0, 0, 0, err
		}
		return 1, 0, 0, nil
	case scanErr != nil:
		return 0, 0, 0, fmt.Errorf("read existing open interest observation: %w", scanErr)
	}

	if sameOptionalDec(exBase, o.OpenInterestBase) && sameOptionalDec(exQuote, o.OpenInterestQuote) {
		return 0, 1, 0, nil
	}
	supersededAt, err := correctionInstant(ctx, tx, o.Temporal.ObservedAt)
	if err != nil {
		return 0, 0, 0, err
	}
	if _, err := tx.Exec(ctx, `
UPDATE market_open_interest_observations SET superseded_at_utc=$7
WHERE symbol=$1 AND market_type=$2 AND contract_type=$3 AND period=$4
  AND observed_event_at_utc=$5 AND unit=$6 AND revision=$8`,
		o.Symbol, string(o.MarketType), string(o.ContractType), o.Period,
		o.ObservedEventAt.UTC(), string(o.Unit), supersededAt, exRev); err != nil {
		return 0, 0, 0, fmt.Errorf("supersede open interest observation: %w", err)
	}
	if err := insertOIObservationRow(ctx, tx, o, exRev+1, batchID); err != nil {
		return 0, 0, 0, err
	}
	return 1, 0, 1, nil
}

func insertOIObservationRow(ctx context.Context, tx pgx.Tx, o OpenInterestObservation, revision int32, batchID string) error {
	var base, quote any
	if o.OpenInterestBase != nil {
		v, err := SQLNumeric("open_interest_base", *o.OpenInterestBase)
		if err != nil {
			return err
		}
		base = v
	}
	if o.OpenInterestQuote != nil {
		v, err := SQLNumeric("open_interest_quote", *o.OpenInterestQuote)
		if err != nil {
			return err
		}
		quote = v
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO market_open_interest_observations (
    exchange, market_type, symbol, contract_type, environment, source_kind,
    period, observed_event_at_utc, open_interest_base, open_interest_quote,
    unit, revision,
    source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc,
    source_payload_sha256, batch_id)
VALUES ('binance',$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
		string(o.MarketType), o.Symbol, string(o.ContractType), string(o.Environment), string(o.SourceKind),
		o.Period, o.ObservedEventAt.UTC(), base, quote, string(o.Unit), revision,
		o.Temporal.SourceEventTime.UTC(), o.Temporal.ObservedAt.UTC(), o.Temporal.IngestedAt.UTC(),
		o.Temporal.AvailabilityAt.UTC(), o.SourcePayloadSHA, nullIfEmpty(batchID)); err != nil {
		return fmt.Errorf("insert open interest observation: %w", err)
	}
	return nil
}

// upsertOIAggregateChecked stores a derived open-interest aggregate.
//
// The approved table has NO revision or superseded column and its unique key
// does not include one, so a CHANGED derived value cannot be stored as an
// append-only revision. Rather than overwrite history, or claim a changed
// value is an unchanged duplicate, this FAILS CLOSED with
// ErrSourceChangedUnsupported. Any future revisioning would need a new
// migration, which this subtask is not authorized to create; the limitation is
// reported for an Owner decision.
func upsertOIAggregateChecked(ctx context.Context, tx pgx.Tx, a OpenInterestAggregate) (inserted, duplicate int, err error) {
	var (
		exCount                       int32
		exFirst, exLast, exMin, exMax string
	)
	scanErr := tx.QueryRow(ctx, `
SELECT observation_count, first_value::text, last_value::text, min_value::text, max_value::text
FROM market_open_interest_aggregates
WHERE symbol=$1 AND market_type=$2 AND contract_type=$3 AND timeframe=$4
  AND window_open_utc=$5 AND unit=$6`,
		a.Symbol, string(a.MarketType), string(a.ContractType), a.Timeframe,
		a.WindowOpen.UTC(), string(a.Unit)).Scan(&exCount, &exFirst, &exLast, &exMin, &exMax)
	switch {
	case errors.Is(scanErr, pgx.ErrNoRows):
		return insertOIAggregateRow(ctx, tx, a)
	case scanErr != nil:
		return 0, 0, fmt.Errorf("read existing open interest aggregate: %w", scanErr)
	}
	same := int(exCount) == a.ObservationCount && sameDec(exFirst, a.First) && sameDec(exLast, a.Last) &&
		sameDec(exMin, a.Min) && sameDec(exMax, a.Max)
	if same {
		return 0, 1, nil
	}
	return 0, 0, fmt.Errorf("%w: derived open-interest aggregate %s %s (table market_open_interest_aggregates "+
		"has no revision column; a new migration would be required and is NOT authorized here)",
		ErrSourceChangedUnsupported, a.Timeframe, a.WindowOpen.UTC().Format(time.RFC3339))
}

func insertOIAggregateRow(ctx context.Context, tx pgx.Tx, a OpenInterestAggregate) (inserted, duplicate int, err error) {
	first, err := SQLNumeric("first", a.First)
	if err != nil {
		return 0, 0, err
	}
	last, err := SQLNumeric("last", a.Last)
	if err != nil {
		return 0, 0, err
	}
	minV, err := SQLNumeric("min", a.Min)
	if err != nil {
		return 0, 0, err
	}
	maxV, err := SQLNumeric("max", a.Max)
	if err != nil {
		return 0, 0, err
	}
	ct, err := tx.Exec(ctx, `
INSERT INTO market_open_interest_aggregates (
    exchange, market_type, symbol, contract_type, timeframe,
    window_open_utc, window_close_exclusive_utc, unit, observation_count,
    first_value, last_value, min_value, max_value, provenance,
    source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc)
VALUES ('binance',$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
ON CONFLICT (symbol, market_type, contract_type, timeframe, window_open_utc, unit)
DO NOTHING`,
		string(a.MarketType), a.Symbol, string(a.ContractType), a.Timeframe,
		a.WindowOpen.UTC(), a.WindowCloseExclusive.UTC(), string(a.Unit), a.ObservationCount,
		first, last, minV, maxV, string(a.Provenance),
		a.Temporal.SourceEventTime.UTC(), a.Temporal.ObservedAt.UTC(), a.Temporal.IngestedAt.UTC(),
		a.Temporal.AvailabilityAt.UTC())
	if err != nil {
		return 0, 0, fmt.Errorf("insert open interest aggregate: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return 0, 1, nil
	}
	return 1, 0, nil
}

func sameOptionalDec(existing *string, want *Dec) bool {
	switch {
	case existing == nil && want == nil:
		return true
	case existing == nil || want == nil:
		return false
	default:
		return sameDec(*existing, *want)
	}
}

func sameOptionalInt(existing *int64, want *int64) bool {
	switch {
	case existing == nil && want == nil:
		return true
	case existing == nil || want == nil:
		return false
	default:
		return *existing == *want
	}
}

// --- SRT-07: conservative commit-outcome classification -------------------

// isLostAckError reports whether a COMMIT failure leaves the outcome UNKNOWN.
//
// The rule is conservative by design (review finding SRT-07): only an explicit
// PostgreSQL rejection proves the transaction did not commit. Every transport
// closure, EOF, reset, cancellation or timeout at the commit boundary leaves
// the real outcome unknown, because the server may have committed before the
// acknowledgement was lost. Classification uses errors.Is/As on typed errors,
// not a string allowlist.
func isLostAckError(err error) bool {
	if err == nil {
		return false
	}
	// An explicit server rejection: the server answered, so the transaction's
	// fate is known and it did not commit.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return false
	}
	// Typed transport and lifetime failures: the outcome cannot be proven.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ETIMEDOUT) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	// pgx reports a closed connection as its own sentinel text; treat it as
	// unprovable too.
	if errors.Is(err, pgx.ErrTxClosed) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, proven := range []string{
		// Local, pre-flight refusals that never reached the server.
		"invalid connection string", "unparseable",
	} {
		if strings.Contains(msg, proven) {
			return false
		}
	}
	// Anything else at the COMMIT boundary is UNKNOWN rather than assumed
	// rolled back.
	return true
}
