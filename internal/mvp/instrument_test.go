package mvp

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// et returns an instant stated in real Eastern Time, so a boundary case in this
// file reads as the venue states it rather than as a hand-computed UTC offset.
func et(t *testing.T, s string) time.Time {
	t.Helper()
	loc, err := time.LoadLocation(etLocation)
	if err != nil {
		t.Skipf("the Eastern Time database is unavailable in this environment: %v", err)
	}
	at, err := time.ParseInLocation("2006-01-02 15:04:05", s, loc)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return at.UTC()
}

// The weekly regime boundaries are the venue's: the standard index runs Sunday
// 18:00 ET to Friday 17:00 ET, and the break between them is an orderbook EWMA.
// Getting a boundary wrong tells a model the index is formed one way when it is
// formed another.
func TestIndexSessionRegimeFollowsTheWeeklyETBoundaries(t *testing.T) {
	cases := []struct {
		name, at, want string
	}{
		{"midweek", "2026-12-09 10:00:00", RegimeStandardIndex},
		{"friday just before the close", "2026-12-11 16:59:59", RegimeStandardIndex},
		{"friday at the close", "2026-12-11 17:00:00", RegimeOrderbookEWMA},
		{"saturday", "2026-12-12 12:00:00", RegimeOrderbookEWMA},
		{"sunday just before the open", "2026-12-13 17:59:59", RegimeOrderbookEWMA},
		{"sunday at the open", "2026-12-13 18:00:00", RegimeStandardIndex},
		{"monday", "2026-12-14 09:30:00", RegimeStandardIndex},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, basis, local := IndexSessionRegime(et(t, c.at))
			if got != c.want {
				t.Fatalf("at %s ET the regime must be %s, got %s (%s)", c.at, c.want, got, basis)
			}
			if basis == "" || local == "" {
				t.Fatalf("the regime must state its basis and the ET clock it was computed on: %q %q",
					basis, local)
			}
		})
	}
}

// The boundaries are LOCAL ET, so the same UTC clock time falls on different
// sides of them in winter and in summer. A fixed -5 or -4 offset is wrong for
// half the year, which is exactly the bug this asserts against.
func TestIndexSessionRegimeHonoursDaylightSaving(t *testing.T) {
	// 22:30 UTC on a Sunday: 18:30 EDT in summer (standard index has opened),
	// 17:30 EST in winter (still the orderbook-EWMA break).
	summer := time.Date(2026, 7, 12, 22, 30, 0, 0, time.UTC)
	winter := time.Date(2026, 12, 13, 22, 30, 0, 0, time.UTC)
	if got, _, local := IndexSessionRegime(summer); got != RegimeStandardIndex {
		t.Fatalf("22:30 UTC in July is 18:30 EDT and the standard index has opened, got %s at %s",
			got, local)
	}
	if got, _, local := IndexSessionRegime(winter); got != RegimeOrderbookEWMA {
		t.Fatalf("22:30 UTC in December is 17:30 EST and the break has not ended, got %s at %s",
			got, local)
	}
}

// An untimed figure has no regime. It is labelled UNKNOWN rather than defaulted
// to the regime that happens to hold most of the week.
func TestIndexSessionRegimeRefusesToGuessWithoutATime(t *testing.T) {
	if got, basis, _ := IndexSessionRegime(time.Time{}); got != RegimeUnknown {
		t.Fatalf("an untimed figure must be UNKNOWN, got %s (%s)", got, basis)
	}
}

// The instrument block is what stops a model from answering about spot gold.
func TestInstrumentContextLabelsTheActiveGoldPerpetual(t *testing.T) {
	at := et(t, "2026-12-09 10:00:00")
	ic := InstrumentContextFor("XAUUSDT", at)

	if ic.Symbol != "XAUUSDT" || ic.ContractType != "TRADIFI_PERPETUAL" {
		t.Fatalf("identity must be the active contract, got %s/%s", ic.Symbol, ic.ContractType)
	}
	if ic.AssetClass != "COMMODITY" {
		t.Fatalf("asset class must be COMMODITY, got %s", ic.AssetClass)
	}
	if ic.BaseUnit != "XAU" || ic.QuoteUnit != "USDT" {
		t.Fatalf("units must come from the asset identity, got %s/%s", ic.BaseUnit, ic.QuoteUnit)
	}
	for _, want := range []string{"PERPETUAL FUTURE", "NOT spot gold", "USDT"} {
		if !strings.Contains(ic.WhatThisIs, want) {
			t.Fatalf("the instrument description must say %q: %s", want, ic.WhatThisIs)
		}
	}
	if ic.MarketDataPlaneHost != "fapi.binance.com" || ic.ExecutionPlaneHost != "demo-fapi.binance.com" {
		t.Fatalf("the two planes must be named and distinct, got data=%s exec=%s",
			ic.MarketDataPlaneHost, ic.ExecutionPlaneHost)
	}
	if ic.MarketDataPlaneHost == ic.ExecutionPlaneHost {
		t.Fatal("the market-data plane and the execution plane are not the same book")
	}
	if !strings.Contains(ic.LastClosePriceType, "LAST_TRADED_PRICE") ||
		!strings.Contains(ic.MarkPriceType, "MARK_PRICE") {
		t.Fatalf("each price must be labelled by type, got %q and %q",
			ic.LastClosePriceType, ic.MarkPriceType)
	}
	if ic.IndexPriceAvailable || !strings.Contains(ic.IndexPriceNote, "NOT READ") {
		t.Fatalf("no index price is read, and that must be stated: %+v", ic.IndexPriceNote)
	}
	if ic.ObservedAtUTC != at.UTC().Format(time.RFC3339) {
		t.Fatalf("the observation time must be carried exactly, got %s", ic.ObservedAtUTC)
	}
	if ic.SessionRegime != RegimeStandardIndex {
		t.Fatalf("a Wednesday morning is the standard index window, got %s", ic.SessionRegime)
	}
	if !strings.HasPrefix(ic.HolidayStatus, "UNVERIFIED") {
		t.Fatalf("the holiday calendar is unverified and must say so: %s", ic.HolidayStatus)
	}
	if !strings.Contains(ic.HolidayStatus, "NOT evidence") {
		t.Fatalf("the weekly schedule must not be offered as holiday evidence: %s", ic.HolidayStatus)
	}
	if !strings.HasPrefix(ic.MacroContext, "ABSENT") {
		t.Fatalf("absent macro context must be stated, not implied: %s", ic.MacroContext)
	}
}

// The historical asset keeps its own labels and is never presented as active.
func TestInstrumentContextLabelsTheHistoricalAssetAsHistorical(t *testing.T) {
	ic := InstrumentContextFor("BTCUSDT", et(t, "2026-12-09 10:00:00"))
	if ic.ContractType != "PERPETUAL" || ic.AssetClass != "CRYPTO" || ic.BaseUnit != "BTC" {
		t.Fatalf("BTCUSDT keeps its own identity and units: %+v", ic)
	}
	if !strings.Contains(ic.WhatThisIs, "HISTORICAL") {
		t.Fatalf("the historical asset must be labelled historical: %s", ic.WhatThisIs)
	}
}

// An unknown symbol is labelled UNKNOWN. Guessing a class from a ticker's name
// is how a model ends up told that a synthetic is a metal.
func TestInstrumentContextRefusesToGuessAnUnknownSymbol(t *testing.T) {
	ic := InstrumentContextFor("SOLUSDT", et(t, "2026-12-09 10:00:00"))
	if ic.AssetClass != "UNKNOWN" || ic.ContractType != "UNKNOWN" || ic.BaseUnit != "UNKNOWN" {
		t.Fatalf("an unknown symbol must stay UNKNOWN: %+v", ic)
	}
}

// The brief a provider actually receives must carry the labels, and the prompt
// version must change with them: a stored answer traced to r2.1 was asked a
// different question.
func TestTheBriefCarriesTheInstrumentLabelsAndANewPromptVersion(t *testing.T) {
	if PromptVersion == "demo-mvp-r2.1" {
		t.Fatal("the labelled brief is a different question and must carry a new prompt version")
	}
	cfg := freshConfig(t)
	bars, tf := warmupBars(t, cfg, *cfg.Feed.WarmupBars)
	s, err := BuildSnapshot(cfg, "XAUUSDT", tf, bars, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	b := BriefFor(cfg, s)
	if b.Instrument.Symbol != "XAUUSDT" || b.Instrument.ContractType != "TRADIFI_PERPETUAL" {
		t.Fatalf("the brief must label the instrument: %+v", b.Instrument)
	}
	if b.SchemaVersion != PromptVersion {
		t.Fatalf("the brief must state the prompt version it was built under: %s", b.SchemaVersion)
	}
	body, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{
		"TRADIFI_PERPETUAL", "COMMODITY", "NOT spot gold", "fapi.binance.com",
		"demo-fapi.binance.com", "LAST_TRADED_PRICE", "MARK_PRICE", "UNVERIFIED", "ABSENT",
	} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("the serialized brief must carry %q: %s", want, body)
		}
	}
}

func TestXAUBriefGolden(t *testing.T) {
	raw, e := json.MarshalIndent(InstrumentContextFor("XAUUSDT", time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)), "", "  ")
	if e != nil {
		t.Fatal(e)
	}
	want, e := os.ReadFile("testdata/xau-instrument.golden.json")
	if e != nil || strings.TrimSpace(string(want)) != string(raw) {
		t.Fatal("instrument golden mismatch", e)
	}
}
