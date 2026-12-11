package market

import (
	"errors"
	"fmt"
)

// Endpoint weight and limit table for the public USDⓈ-M Futures endpoints this
// package calls.
//
// Review finding NMD-04: counting six logical requests and dividing by the
// 2400/min REQUEST_WEIGHT ceiling mixes two different units, and a kline
// request's weight depends on its `limit` tier. The table below therefore
// records, per endpoint:
//
//   - the documented maximum `limit` the endpoint accepts, which is NOT the
//     same for klines and for open interest;
//   - the documented weight tiers, keyed by requested limit;
//   - whether that value was verified in this round.
//
// Provenance, stated honestly: these values are recorded from the Binance
// USDⓈ-M Futures API documentation as known to the implementer. **No live
// documentation fetch was performed in this round**, so every entry is marked
// `Verified: false`. Nothing in the runner trusts an unverified number
// optimistically: an unverified weight is pre-charged at the highest tier of
// its endpoint, and a limit above the recorded maximum is rejected locally
// before a request is issued. If a recorded maximum turns out to be wrong, the
// venue answers with an error and the run aborts with an accounting mismatch
// rather than continuing on a wrong budget.
type EndpointSpec struct {
	Path string
	// MaxLimit is the documented maximum accepted `limit` parameter, or 0 when
	// the endpoint takes no limit.
	MaxLimit int
	// WeightTiers are ordered by UpToLimit ascending. The first tier whose
	// UpToLimit is >= the requested limit applies.
	WeightTiers []WeightTier
	// FixedWeight applies when there are no tiers.
	FixedWeight int
	// Verified records whether this row was confirmed against the live
	// documentation in this round. It is false everywhere on purpose.
	Verified bool
	// Note carries the caveat that belongs with the number.
	Note string
}

// WeightTier maps a requested limit to a request weight.
type WeightTier struct {
	UpToLimit int
	Weight    int
}

var (
	// ErrLimitAboveEndpointMaximum is returned when a requested limit exceeds
	// the endpoint's documented maximum.
	ErrLimitAboveEndpointMaximum = errors.New("market: requested limit exceeds the endpoint maximum")
	// ErrUnknownEndpoint is returned for a path with no recorded weight.
	ErrUnknownEndpoint = errors.New("market: endpoint has no recorded weight")
)

// endpointSpecs is the single source of truth for local weight accounting.
var endpointSpecs = map[string]EndpointSpec{
	PathExchangeInfo: {
		Path: PathExchangeInfo, MaxLimit: 0, FixedWeight: 1, Verified: false,
		Note: "exchangeInfo is documented as a low fixed weight; recorded as 1 and never relied on for headroom",
	},
	PathKlines: {
		Path: PathKlines, MaxLimit: 1500,
		WeightTiers: []WeightTier{{100, 1}, {500, 2}, {1000, 5}, {1500, 10}},
		Verified:    false,
		Note:        "kline weight is limit-tiered; the 1000-row batch used by the collector sits in the 5-weight tier, not weight 1",
	},
	PathMarkPriceKlines: {
		Path: PathMarkPriceKlines, MaxLimit: 1500,
		WeightTiers: []WeightTier{{100, 1}, {500, 2}, {1000, 5}, {1500, 10}},
		Verified:    false,
		Note:        "mark price klines follow the same limit tiers as klines",
	},
	PathFundingRate: {
		Path: PathFundingRate, MaxLimit: 1000, FixedWeight: 1, Verified: false,
		Note: "fundingRate is documented with a low fixed weight; recorded as 1",
	},
	PathOpenInterestHist: {
		Path: PathOpenInterestHist, MaxLimit: 500, FixedWeight: 1, Verified: false,
		Note: "open interest history accepts a SMALLER maximum limit (recorded 500) than klines; forwarding a 1000-row batch limit here is rejected locally",
	},
}

// EndpointSpecFor returns the recorded spec for a path.
func EndpointSpecFor(path string) (EndpointSpec, error) {
	spec, ok := endpointSpecs[path]
	if !ok {
		return EndpointSpec{}, fmt.Errorf("%w: %s", ErrUnknownEndpoint, path)
	}
	return spec, nil
}

// ValidateLimit checks a requested limit against the endpoint maximum. This is
// how an open-interest request stops inheriting the kline batch limit.
func ValidateLimit(path string, limit int) error {
	spec, err := EndpointSpecFor(path)
	if err != nil {
		return err
	}
	if spec.MaxLimit == 0 {
		return nil
	}
	if limit <= 0 {
		return fmt.Errorf("market: %s requires a positive limit", path)
	}
	if limit > spec.MaxLimit {
		return fmt.Errorf("%w: %s limit=%d max=%d (%s)", ErrLimitAboveEndpointMaximum,
			path, limit, spec.MaxLimit, spec.Note)
	}
	return nil
}

// MaxWeightOf returns the highest weight the endpoint can cost. It is what an
// unverified entry is pre-charged, so an underestimate can never create
// invisible headroom.
func MaxWeightOf(path string) (int, error) {
	spec, err := EndpointSpecFor(path)
	if err != nil {
		return 0, err
	}
	if len(spec.WeightTiers) == 0 {
		return spec.FixedWeight, nil
	}
	max := 0
	for _, t := range spec.WeightTiers {
		if t.Weight > max {
			max = t.Weight
		}
	}
	return max, nil
}

// WeightFor returns the weight to pre-charge for one request, and whether that
// number is a verified tier match or a conservative worst case.
func WeightFor(path string, limit int) (weight int, conservative bool, err error) {
	spec, err := EndpointSpecFor(path)
	if err != nil {
		return 0, false, err
	}
	if err := ValidateLimit(path, limit); err != nil {
		return 0, false, err
	}
	// An unverified row is always charged at its worst case.
	if !spec.Verified {
		w, err := MaxWeightOf(path)
		if err != nil {
			return 0, false, err
		}
		return w, true, nil
	}
	if len(spec.WeightTiers) == 0 {
		return spec.FixedWeight, false, nil
	}
	for _, t := range spec.WeightTiers {
		if limit <= t.UpToLimit {
			return t.Weight, false, nil
		}
	}
	w, err := MaxWeightOf(path)
	return w, true, err
}

// EndpointTable returns the recorded table for inclusion in a plan or report,
// so a reader sees the provenance and the caveats, not just numbers.
func EndpointTable() []EndpointSpec {
	out := make([]EndpointSpec, 0, len(endpointSpecs))
	for _, p := range []string{PathExchangeInfo, PathKlines, PathMarkPriceKlines, PathFundingRate, PathOpenInterestHist} {
		if spec, ok := endpointSpecs[p]; ok {
			out = append(out, spec)
		}
	}
	return out
}
