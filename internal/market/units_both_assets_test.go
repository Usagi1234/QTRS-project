package market

import (
	"strings"
	"testing"
)

// Units come from the ROW, never from the active asset.
//
// This is the whole reason an asset change does not corrupt stored history: a
// BTCUSDT candle read back after the switch still reports BTC and USDT, and an
// XAUUSDT candle reports XAU and USDT. A reader that took units from "the
// active asset" would relabel every historical row the moment the active asset
// changed, which is a silent data error, not a display detail.
func TestUnitsAreDerivedFromRowIdentityForBothAssets(t *testing.T) {
	cases := []struct {
		symbol, contract, base string
	}{
		{"XAUUSDT", "TRADIFI_PERPETUAL", "XAU"},
		{"BTCUSDT", "PERPETUAL", "BTC"},
	}
	for _, c := range cases {
		t.Run(c.symbol, func(t *testing.T) {
			id := SeriesIdentity{
				Exchange: ExchangeBinance, MarketType: MarketTypeUSDMFutures,
				Symbol: c.symbol, ContractType: ContractType(c.contract),
				Environment: EnvironmentProductionPublic, Timeframe: "15m", SeriesKind: SeriesKindTrade,
			}
			u := DefaultUnits(id)
			if u.BaseVolume != c.base || u.QuoteVolume != "USDT" {
				t.Fatalf("%s volumes must be in %s/USDT, got %s/%s", c.symbol, c.base, u.BaseVolume,
					u.QuoteVolume)
			}
			if u.Price != "USDT per "+c.base {
				t.Fatalf("%s price must be quoted USDT per %s, got %q", c.symbol, c.base, u.Price)
			}
			mark := MarkUnits(id)
			if !strings.HasPrefix(mark.Price, "USDT per "+c.base) {
				t.Fatalf("%s mark price must be quoted USDT per %s, got %q", c.symbol, c.base, mark.Price)
			}
			if mark.BaseVolume != "" || mark.QuoteVolume != "" {
				t.Fatalf("mark candles carry no traded volume, got %q/%q", mark.BaseVolume,
					mark.QuoteVolume)
			}
			if f := FundingUnits(c.symbol); f.FundingRate == "" {
				t.Fatalf("%s funding rate must carry a unit", c.symbol)
			}
			oi := OpenInterestUnits(c.symbol, OIUnitBaseContracts)
			if !strings.Contains(oi.OpenInterest, c.base) {
				t.Fatalf("%s open interest in base contracts must name %s, got %q", c.symbol, c.base,
					oi.OpenInterest)
			}
		})
	}
}

// An unrecognised symbol gets explicitly unknown units. Guessing "USDT per X"
// from the ticker's text is how a mislabelled row becomes a plausible one.
func TestUnknownSymbolUnitsAreExplicitlyUnknown(t *testing.T) {
	base, quote := unitsOf("SOLUSDT")
	for _, u := range []string{base, quote} {
		if !strings.Contains(u, "unknown") {
			t.Fatalf("an unrecognised symbol must yield explicitly unknown units, got %q", u)
		}
	}
}
