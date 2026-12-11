package market

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Execute collects the configured streams over the explicit window and writes
// them through ONE proven connection.
//
// Everything here is per-run and sequential: one writer, one connection, one
// in-memory row counter. There is no reservation lifecycle, no settlement and
// no concurrent quota, because a single sequential writer needs none.
func (s *SimpleBackfill) Execute(ctx context.Context, sess *SimpleSession) ([]SimpleStreamReport, error) {
	if s.client == nil {
		return nil, errors.New("market: simple backfill has no venue client")
	}
	var out []SimpleStreamReport
	if s.cfg.Streams.Trade1m {
		r, err := s.runTrade(ctx, sess)
		out = append(out, r)
		if err != nil {
			return out, err
		}
	}
	if s.cfg.Streams.Mark1m {
		r, err := s.runMark(ctx, sess)
		out = append(out, r)
		if err != nil {
			return out, err
		}
	}
	if s.cfg.Streams.Funding {
		r, err := s.runFunding(ctx, sess)
		out = append(out, r)
		if err != nil {
			return out, err
		}
	}
	if s.cfg.Streams.OpenInterest {
		r, err := s.runOpenInterest(ctx, sess)
		out = append(out, r)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// Totals returns the row counters accumulated by committed batches.
func (s *SimpleBackfill) Totals() SimpleRowCount { return s.totals }

// HTTPUsage returns the transport counters.
func (s *SimpleBackfill) HTTPUsage() SimpleHTTPUsage { return s.http }

// NoProvenSession reports whether any batch was skipped because the engine was
// driven without a proven database session. It is false on every real run.
func (s *SimpleBackfill) NoProvenSession() bool { return s.noSession }

func simpleBatchID(kind, tf string, from time.Time) string {
	return fmt.Sprintf("simple-%s-%s-%s", kind, tf, from.UTC().Format("20060102T150405Z"))
}

// presenceSet tracks the UNIQUE window opens a stream actually obtained.
// Coverage is computed from this set, never from the number of rows the venue
// returned, so repeated copies of one timestamp can never look like progress
// (review finding SRT-02).
type presenceSet map[int64]bool

func (p presenceSet) add(at time.Time) { p[at.UTC().UnixMilli()] = true }

func (p presenceSet) has(at time.Time) bool { return p[at.UTC().UnixMilli()] }

func (p presenceSet) opens() []time.Time { return sortedOpens(p) }

// contiguousVerifiedClose returns the close of the last window in the
// UNBROKEN run of present windows starting at from. A hole stops progress, so
// a checkpoint can never jump over a window this run did not actually obtain.
func contiguousVerifiedClose(from time.Time, tf Timeframe, limit time.Time, present presenceSet) time.Time {
	var last time.Time
	for t := from.UTC(); t.Before(limit); t = t.Add(tf.Duration) {
		if !present.has(t) {
			break
		}
		last = t.Add(tf.Duration)
	}
	return last
}

// missingGapsFor builds ONE gap row per missing window of tf inside
// [from,limit). Period-level rows are what make a partial repair honest: only
// the windows actually supplied later can be resolved (review finding SRT-03).
func missingGapsFor(id SeriesIdentity, tf Timeframe, from, limit time.Time, present presenceSet, reason GapReason) []Gap {
	var out []Gap
	for t := from.UTC(); t.Before(limit); t = t.Add(tf.Duration) {
		if present.has(t) {
			continue
		}
		out = append(out, Gap{
			Series: id, WindowOpen: t, WindowCloseExclusive: t.Add(tf.Duration),
			Reason: reason, ExpectedBars: 1, PresentBars: 0,
		})
	}
	return out
}

// runTrade pages the 1m trade klines across the window, writes each page as
// one transaction, then aggregates COMPLETE windows across all pages.
func (s *SimpleBackfill) runTrade(ctx context.Context, sess *SimpleSession) (SimpleStreamReport, error) {
	rep := SimpleStreamReport{Stream: StreamTradeCandles}
	tf := TF1m
	id, err := s.cfg.SeriesFor(SeriesKindTrade, tf.Code, ProvenanceNative)
	if err != nil {
		return rep, err
	}
	rep.ExpectedWindows = s.window.ExpectedBars(tf)
	cutoff := s.window.EndExclusive
	present := presenceSet{}

	var all []TradeCandle
	refused := false
	for _, chunk := range s.window.Subdivide(tf, s.cfg.Limits.KlineLimit) {
		if rep.Pages >= s.cfg.Limits.MaxPages {
			rep.Note = fmt.Sprintf("stopped at max_pages_per_stream=%d; the window is NOT fully covered",
				s.cfg.Limits.MaxPages)
			break
		}
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		rep.Pages++
		candles, err := s.client.TradeKlines(ctx, tf, chunk.Start.UnixMilli(), chunk.EndExclusive.UnixMilli()-1,
			s.cfg.Limits.KlineLimit)
		if err != nil {
			if errors.Is(err, ErrWindowRejected) {
				refused = true
				rep.Note = "the venue refused this history window"
				break
			}
			return rep, err
		}
		rep.Fetched += len(candles)
		// Canonical order and unique keys FIRST: everything after this point
		// (finality, gaps, coverage, aggregation, progress) sees one row per
		// window and nothing from outside the explicit window.
		canon, adm := s.canonicalTradeCandles(candles, chunk, tf)
		rep.Admission.add(adm)
		final, gaps := finalizeTradeCandles(canon, id, chunk.Start, chunk.EndExclusive, tf, cutoff)
		if len(final) == 0 && len(gaps) == 0 {
			continue
		}
		pagePresent := presenceSet{}
		for _, c := range final {
			pagePresent.add(c.OpenTime)
		}
		b := simpleBatch{
			id: simpleBatchID("trade", tf.Code, chunk.Start), series: id, stream: StreamTradeCandles,
			trade: final, gaps: gaps,
		}
		b.fromOpen, b.toClose = chunk.Start, chunk.EndExclusive
		if len(final) > 0 {
			b.verifiedClose = contiguousVerifiedClose(chunk.Start, tf, chunk.EndExclusive, pagePresent)
			for _, c := range final {
				b.resolveOpen = append(b.resolveOpen, c.OpenTime)
			}
		}
		eff, err := s.writeBatch(ctx, sess, b)
		if err != nil {
			return rep, err
		}
		rep.Stored.add(eff)
		for _, c := range final {
			present.add(c.OpenTime)
		}
		all = append(all, final...)
	}
	rep.Present = len(present)
	rep.MissingWindows = len(missingOpensIn(s.window, tf, present.opens()))
	rep.Coverage = coverageOf(rep.ExpectedWindows, rep.Present, rep.MissingWindows, refused, rep.Note != "" && !refused)

	if s.cfg.Aggregation.PersistAggregates && len(all) > 0 {
		eff, err := s.aggregateTrade(ctx, sess, all, cutoff)
		if err != nil {
			return rep, err
		}
		rep.Stored.add(eff)
	}
	return rep, nil
}

func (s *SimpleBackfill) aggregateTrade(ctx context.Context, sess *SimpleSession, src []TradeCandle, cutoff time.Time) (SimpleRowCount, error) {
	var total SimpleRowCount
	for _, code := range s.cfg.Aggregation.Timeframes {
		tf, err := ParseTimeframe(code)
		if err != nil {
			return total, err
		}
		derived, gaps, err := AggregateTradeCandles(src, tf, cutoff)
		if err != nil {
			return total, err
		}
		if len(derived) == 0 {
			continue
		}
		b := simpleBatch{
			id: simpleBatchID("trade-agg", code, derived[0].OpenTime), series: derived[0].Series,
			stream: StreamTradeCandles, trade: derived, gaps: gaps,
			fromOpen: derived[0].OpenTime, toClose: derived[len(derived)-1].CloseTimeExclusive,
			verifiedClose: derived[len(derived)-1].CloseTimeExclusive,
		}
		eff, err := s.writeBatch(ctx, sess, b)
		if err != nil {
			return total, err
		}
		total.add(eff)
	}
	return total, nil
}

func (s *SimpleBackfill) runMark(ctx context.Context, sess *SimpleSession) (SimpleStreamReport, error) {
	rep := SimpleStreamReport{Stream: StreamMarkCandles}
	tf := TF1m
	id, err := s.cfg.SeriesFor(SeriesKindMark, tf.Code, ProvenanceNative)
	if err != nil {
		return rep, err
	}
	rep.ExpectedWindows = s.window.ExpectedBars(tf)
	cutoff := s.window.EndExclusive
	present := presenceSet{}

	var all []MarkCandle
	refused := false
	for _, chunk := range s.window.Subdivide(tf, s.cfg.Limits.KlineLimit) {
		if rep.Pages >= s.cfg.Limits.MaxPages {
			rep.Note = fmt.Sprintf("stopped at max_pages_per_stream=%d; the window is NOT fully covered",
				s.cfg.Limits.MaxPages)
			break
		}
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		rep.Pages++
		candles, err := s.client.MarkPriceKlines(ctx, tf, chunk.Start.UnixMilli(), chunk.EndExclusive.UnixMilli()-1,
			s.cfg.Limits.KlineLimit)
		if err != nil {
			if errors.Is(err, ErrWindowRejected) {
				refused = true
				rep.Note = "the venue refused this history window"
				break
			}
			return rep, err
		}
		rep.Fetched += len(candles)
		canon, adm := s.canonicalMarkCandles(candles, chunk, tf)
		rep.Admission.add(adm)
		final, gaps := finalizeMarkCandles(canon, id, chunk.Start, chunk.EndExclusive, tf, cutoff)
		if len(final) == 0 && len(gaps) == 0 {
			continue
		}
		pagePresent := presenceSet{}
		for _, c := range final {
			pagePresent.add(c.OpenTime)
		}
		b := simpleBatch{
			id: simpleBatchID("mark", tf.Code, chunk.Start), series: id, stream: StreamMarkCandles,
			mark: final, gaps: gaps,
		}
		b.fromOpen, b.toClose = chunk.Start, chunk.EndExclusive
		if len(final) > 0 {
			b.verifiedClose = contiguousVerifiedClose(chunk.Start, tf, chunk.EndExclusive, pagePresent)
			for _, c := range final {
				b.resolveOpen = append(b.resolveOpen, c.OpenTime)
			}
		}
		eff, err := s.writeBatch(ctx, sess, b)
		if err != nil {
			return rep, err
		}
		rep.Stored.add(eff)
		for _, c := range final {
			present.add(c.OpenTime)
		}
		all = append(all, final...)
	}
	rep.Present = len(present)
	rep.MissingWindows = len(missingOpensIn(s.window, tf, present.opens()))
	rep.Coverage = coverageOf(rep.ExpectedWindows, rep.Present, rep.MissingWindows, refused, rep.Note != "" && !refused)

	if s.cfg.Aggregation.PersistAggregates && len(all) > 0 {
		for _, code := range s.cfg.Aggregation.Timeframes {
			tf, err := ParseTimeframe(code)
			if err != nil {
				return rep, err
			}
			derived, gaps, err := AggregateMarkCandles(all, tf, cutoff)
			if err != nil {
				return rep, err
			}
			if len(derived) == 0 {
				continue
			}
			eff, err := s.writeBatch(ctx, sess, simpleBatch{
				id: simpleBatchID("mark-agg", code, derived[0].OpenTime), series: derived[0].Series,
				stream: StreamMarkCandles, mark: derived, gaps: gaps,
				fromOpen: derived[0].OpenTime, toClose: derived[len(derived)-1].CloseTimeExclusive,
				verifiedClose: derived[len(derived)-1].CloseTimeExclusive,
			})
			if err != nil {
				return rep, err
			}
			rep.Stored.add(eff)
		}
	}
	return rep, nil
}

// runFunding collects the venue's ACTUAL funding events. There is no expected
// count: an absent event is NOT a gap, and coverage stays UNKNOWN.
func (s *SimpleBackfill) runFunding(ctx context.Context, sess *SimpleSession) (SimpleStreamReport, error) {
	rep := SimpleStreamReport{Stream: StreamFunding, ExpectedWindows: 0}
	anchor, err := s.cfg.SeriesFor(SeriesKindTrade, TF1m.Code, ProvenanceNative)
	if err != nil {
		return rep, err
	}
	rep.Pages = 1
	events, err := s.client.FundingRates(ctx, s.window.Start.UnixMilli(), s.window.EndExclusive.UnixMilli()-1,
		s.cfg.Limits.FundingLimit)
	if err != nil {
		if errors.Is(err, ErrWindowRejected) {
			rep.Coverage = "UNAVAILABLE"
			rep.Note = "the venue refused this funding window"
			return rep, nil
		}
		return rep, err
	}
	rep.Fetched = len(events)
	// An event outside the explicit window is DISCARDED and reported here; it
	// is never persisted and never widens the recorded window.
	usable, adm := s.canonicalFundingEvents(events)
	rep.Admission.add(adm)
	rep.Present = len(usable)
	rep.Coverage = "UNKNOWN"
	rep.Note = "funding has no expected count: the venue decides when it settles, so an absent event is NOT a gap " +
		"and no gap row is recorded for one. Observed intervals are recorded as measured, with no 8h assumption."
	if adm.OutOfWindow > 0 {
		rep.Note += fmt.Sprintf(" %d returned event(s) fell outside [from,to) and were discarded, not stored.",
			adm.OutOfWindow)
	}
	if len(usable) == 0 {
		return rep, nil
	}
	eff, err := s.writeBatch(ctx, sess, simpleBatch{
		id: simpleBatchID("funding", "event", s.window.Start), series: anchor, stream: StreamFunding,
		funding: usable, fromOpen: s.window.Start, toClose: s.window.EndExclusive,
		verifiedClose: usable[len(usable)-1].FundingTime.Add(time.Millisecond),
	})
	if err != nil {
		return rep, err
	}
	rep.Stored.add(eff)
	return rep, nil
}

// runOpenInterest collects the open-interest history.
//
// A refused window is an EXPECTED condition for this endpoint (retention). It
// is recorded as PERIOD-LEVEL gap rows on the TRUE open-interest series, never
// on the trade 1m anchor and never as one row spanning the whole page: a later
// run that supplies a single period must resolve exactly that period and leave
// the rest honestly unresolved (review finding SRT-03).
func (s *SimpleBackfill) runOpenInterest(ctx context.Context, sess *SimpleSession) (SimpleStreamReport, error) {
	period := s.cfg.OpenInterestPeriod
	rep := SimpleStreamReport{Stream: StreamOpenInterest}
	ptf, err := ParseTimeframe(period)
	if err != nil {
		return rep, err
	}
	anchor, err := s.cfg.SeriesFor(SeriesKindTrade, TF1m.Code, ProvenanceNative)
	if err != nil {
		return rep, err
	}
	oiSeries := withTimeframe(anchor, period)
	rep.ExpectedWindows = s.window.ExpectedBars(ptf)
	cutoff := s.window.EndExclusive
	present := presenceSet{}

	var all []OpenInterestObservation
	refused := false
	for _, chunk := range s.window.Subdivide(ptf, s.cfg.Limits.OpenInterestLimit) {
		if rep.Pages >= s.cfg.Limits.MaxPages {
			rep.Note = fmt.Sprintf("stopped at max_pages_per_stream=%d; the window is NOT fully covered",
				s.cfg.Limits.MaxPages)
			break
		}
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		rep.Pages++
		obs, err := s.client.OpenInterestHist(ctx, period, chunk.Start.UnixMilli(), chunk.EndExclusive.UnixMilli()-1,
			s.cfg.Limits.OpenInterestLimit)
		if err != nil {
			if errors.Is(err, ErrWindowRejected) {
				refused = true
				eff, werr := s.writeBatch(ctx, sess, simpleBatch{
					id: simpleBatchID("oi-unavailable", period, chunk.Start), series: oiSeries,
					stream: StreamOpenInterest, period: period,
					fromOpen: chunk.Start, toClose: chunk.EndExclusive,
					gaps: missingGapsFor(oiSeries, ptf, chunk.Start, chunk.EndExclusive,
						presenceSet{}, GapVenueHistoryUnavailable),
				})
				if werr != nil {
					return rep, werr
				}
				rep.Stored.add(eff)
				continue
			}
			return rep, err
		}
		rep.Fetched += len(obs)
		canon, adm := s.canonicalOIObservations(obs, chunk, ptf)
		rep.Admission.add(adm)
		pagePresent := presenceSet{}
		for _, o := range canon {
			pagePresent.add(o.ObservedEventAt)
		}
		// Every period the venue did NOT supply stays a truthful, recoverable
		// gap — including the case of an entirely empty response.
		gaps := missingGapsFor(oiSeries, ptf, chunk.Start, chunk.EndExclusive, pagePresent, GapMissingBars)
		if len(canon) == 0 && len(gaps) == 0 {
			continue
		}
		b := simpleBatch{
			id: simpleBatchID("oi", period, chunk.Start), series: oiSeries, stream: StreamOpenInterest,
			period: period, oi: canon, gaps: gaps,
			fromOpen: chunk.Start, toClose: chunk.EndExclusive,
			verifiedClose: contiguousVerifiedClose(chunk.Start, ptf, chunk.EndExclusive, pagePresent),
			resolveOpen:   pagePresent.opens(),
		}
		eff, err := s.writeBatch(ctx, sess, b)
		if err != nil {
			return rep, err
		}
		rep.Stored.add(eff)
		for _, o := range canon {
			present.add(o.ObservedEventAt)
		}
		all = append(all, canon...)
	}
	rep.Present = len(present)
	rep.MissingWindows = len(missingOpensIn(s.window, ptf, present.opens()))
	rep.Coverage = coverageOf(rep.ExpectedWindows, rep.Present, rep.MissingWindows, refused, false)

	if s.cfg.Aggregation.PersistAggregates && len(all) > 0 {
		for _, code := range s.cfg.Aggregation.Timeframes {
			atf, err := ParseTimeframe(code)
			if err != nil {
				return rep, err
			}
			derived, _, err := AggregateOpenInterest(all, atf, cutoff)
			if err != nil {
				return rep, err
			}
			if len(derived) == 0 {
				continue
			}
			eff, err := s.writeBatch(ctx, sess, simpleBatch{
				id: simpleBatchID("oi-agg", code, derived[0].WindowOpen), series: withTimeframe(anchor, code),
				stream: StreamOpenInterest, period: code, oiAggs: derived,
				fromOpen: derived[0].WindowOpen, toClose: derived[len(derived)-1].WindowCloseExclusive,
				verifiedClose: derived[len(derived)-1].WindowCloseExclusive,
			})
			if err != nil {
				return rep, err
			}
			rep.Stored.add(eff)
		}
	}
	return rep, nil
}
