package demo

import (
	"context"
	"math"
	"net/url"
	"strconv"
	"time"
)

// FundingTerms returns the execution venue's announced next instant and
// bounds. Missing adjustments are not permission to assume default terms.
type FundingTerms struct {
	Next     time.Time
	Interval time.Duration
	CapBps   float64
}

func (c *Client) FundingTerms(ctx context.Context, symbol string) (FundingTerms, error) {
	var out FundingTerms
	if symbol == "" {
		return out, ErrVenuePayload
	}
	var p struct {
		Symbol          string
		NextFundingTime int64
	}
	if err := c.getJSON(ctx, PathPremiumIndex, url.Values{"symbol": {symbol}}, &p); err != nil {
		return out, err
	}
	if p.Symbol != symbol || p.NextFundingTime <= 0 {
		return out, ErrVenuePayload
	}
	var rows []struct {
		Symbol, AdjustedFundingRateCap, AdjustedFundingRateFloor string
		FundingIntervalHours                                     int
	}
	if err := c.getJSON(ctx, PathFundingInfo, url.Values{}, &rows); err != nil {
		return out, err
	}
	if len(rows) == 0 || len(rows) >= 1000 {
		return out, ErrVenuePayload
	}
	for _, r := range rows {
		if r.Symbol != symbol {
			continue
		}
		hi, e := strconv.ParseFloat(r.AdjustedFundingRateCap, 64)
		lo, f := strconv.ParseFloat(r.AdjustedFundingRateFloor, 64)
		if e != nil || f != nil || !(hi > 0 && hi <= 1 && lo < 0 && lo >= -1) || r.FundingIntervalHours < 1 || r.FundingIntervalHours > 24 || out.Interval != 0 {
			return FundingTerms{}, ErrVenuePayload
		}
		out = FundingTerms{Next: time.UnixMilli(p.NextFundingTime).UTC(), Interval: time.Duration(r.FundingIntervalHours) * time.Hour, CapBps: math.Max(hi, -lo) * 10000}
	}
	if out.Interval == 0 {
		return out, ErrVenuePayload
	}
	return out, nil
}

// SettlementTimes reads a separate, bounded execution-plane history. The caller
// must additionally verify that the history covers the episode start.
func (c *Client) SettlementTimes(ctx context.Context, symbol string) ([]time.Time, error) {
	var rows []struct {
		Symbol      string
		FundingTime int64
		FundingRate string
	}
	if err := c.getJSON(ctx, PathFundingRate, url.Values{"symbol": {symbol}, "limit": {"64"}}, &rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 || len(rows) > 64 {
		return nil, ErrVenuePayload
	}
	var times []time.Time
	for _, r := range rows {
		v, e := strconv.ParseFloat(r.FundingRate, 64)
		at := time.UnixMilli(r.FundingTime).UTC()
		if e != nil || math.IsNaN(v) || math.IsInf(v, 0) || r.Symbol != symbol || r.FundingTime <= 0 || len(times) > 0 && !at.After(times[len(times)-1]) {
			return nil, ErrVenuePayload
		}
		times = append(times, at)
	}
	return times, nil
}
