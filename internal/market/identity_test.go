package market

import (
	"errors"
	"testing"
)

// The ACTIVE asset is the only symbol that may be collected or traded.
// BTCUSDT is HISTORICAL read-only data: it is rejected here on purpose,
// because historical rows are read through an explicit identity and are never
// collected or traded as the active asset.
func TestOnlyTheActiveAssetIsInCollectionScope(t *testing.T) {
	if err := RequireSymbolInScope(ActiveSymbol()); err != nil {
		t.Fatalf("the active asset must be accepted: %v", err)
	}
	for _, sym := range []string{"BTCUSDT", "SOLUSDT", "ETHUSDT", "xauusdt", "XAUUSD",
		"XAUUSDT_240927", "", " XAUUSDT"} {
		if err := RequireSymbolInScope(sym); !errors.Is(err, ErrSymbolOutOfScope) {
			t.Fatalf("symbol %q must be rejected as out of scope, got %v", sym, err)
		}
	}
}

// The historical asset stays LOOKUPABLE even though it is out of collection
// scope: its rows, units and history must remain readable.
func TestHistoricalAssetStaysReadable(t *testing.T) {
	a, err := LookupAsset("BTCUSDT")
	if err != nil {
		t.Fatalf("BTCUSDT must remain a known historical asset: %v", err)
	}
	if a.Role != AssetRoleHistorical || a.ContractType != ContractTypePerpetual {
		t.Fatalf("unexpected historical asset: %+v", a)
	}
	act, aerr := LookupAsset(ActiveSymbol())
	if aerr != nil || act.Role != AssetRoleActive {
		t.Fatalf("the active asset must be known and active: %+v (%v)", act, aerr)
	}
}

func TestSeriesIdentityRejectsSpotAndNonPerpetual(t *testing.T) {
	base, err := NewPublicSeries(SeriesKindTrade, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		t.Fatalf("valid series rejected: %v", err)
	}
	if base.MarketType != MarketTypeUSDMFutures || base.ContractType != ActiveContractType() {
		t.Fatalf("unexpected identity: %+v", base)
	}

	spot := base
	spot.MarketType = MarketTypeSpot
	if err := spot.Validate(); !errors.Is(err, ErrMarketTypeOutOfScope) {
		t.Fatalf("spot market must be rejected, got %v", err)
	}

	dated := base
	dated.ContractType = "CURRENT_QUARTER"
	if err := dated.Validate(); !errors.Is(err, ErrContractTypeOutOfScope) {
		t.Fatalf("non-perpetual contract must be rejected, got %v", err)
	}

	sol := base
	sol.Symbol = "SOLUSDT"
	if err := sol.Validate(); !errors.Is(err, ErrSymbolUnknown) {
		t.Fatalf("SOLUSDT must be rejected as unknown, got %v", err)
	}

	// A CROSS-LABELLED pair is refused in both directions: the historical
	// asset's contract type on the active symbol, and the active asset's
	// contract type on the historical symbol.
	crossed := base
	crossed.ContractType = ContractTypePerpetual
	if err := crossed.Validate(); err == nil {
		t.Fatal("XAUUSDT/PERPETUAL must be refused")
	}
	crossedBack := base
	crossedBack.Symbol = "BTCUSDT"
	if err := crossedBack.Validate(); err == nil {
		t.Fatal("BTCUSDT/TRADIFI_PERPETUAL must be refused")
	}

	// The HISTORICAL pair itself stays valid: its rows must remain readable.
	historical := base
	historical.Symbol, historical.ContractType = "BTCUSDT", ContractTypePerpetual
	if err := historical.Validate(); err != nil {
		t.Fatalf("the historical BTCUSDT perpetual identity must stay readable: %v", err)
	}
}

func TestSpotAndFuturesIdentitiesDoNotCollide(t *testing.T) {
	fut, err := NewPublicSeries(SeriesKindTrade, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		t.Fatal(err)
	}
	spotLike := fut
	spotLike.MarketType = MarketTypeSpot
	if fut.Key() == spotLike.Key() {
		t.Fatal("futures and spot identity keys must differ so BTCUSDT rows cannot collide")
	}
	mark := fut
	mark.SeriesKind = SeriesKindMark
	if fut.Key() == mark.Key() {
		t.Fatal("trade and mark series keys must differ")
	}
}

func TestDemoExecutionDataCannotBecomeMarketHistory(t *testing.T) {
	series, err := NewPublicSeries(SeriesKindTrade, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		t.Fatal(err)
	}

	demoEnv := series
	demoEnv.Environment = EnvironmentDemoExecution
	if err := demoEnv.Validate(); !errors.Is(err, ErrDemoAsPublicHistory) {
		t.Fatalf("demo environment must be rejected for a price series, got %v", err)
	}

	demoSource := series
	demoSource.SourceKind = SourceDemoRESTPrivate
	if err := demoSource.Validate(); !errors.Is(err, ErrDemoAsPublicHistory) {
		t.Fatalf("demo source kind must be rejected for a price series, got %v", err)
	}

	snap := NewDemoExecutionSnapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("demo execution snapshot identity should be valid in its own right: %v", err)
	}
	if snap.IsPriceHistory() {
		t.Fatal("a demo execution snapshot must never report itself as price history")
	}
}

func TestPublicRequestsRejectCredentials(t *testing.T) {
	for _, src := range []SourceKind{SourceRESTPublic, SourceWSPublic, SourceArchivePublic} {
		if err := AssertPublicNoCredential(src, "", ""); err != nil {
			t.Fatalf("clean public request must pass for %s: %v", src, err)
		}
		if err := AssertPublicNoCredential(src, "AKIAEXAMPLEKEY", ""); !errors.Is(err, ErrCredentialOnPublicPath) {
			t.Fatalf("API key on %s must be rejected, got %v", src, err)
		}
		if err := AssertPublicNoCredential(src, "", "deadbeef"); !errors.Is(err, ErrCredentialOnPublicPath) {
			t.Fatalf("signature on %s must be rejected, got %v", src, err)
		}
	}
}

func TestProvenanceMustBeKnown(t *testing.T) {
	series, err := NewPublicSeries(SeriesKindTrade, TF5m.Code, SourceRESTPublic, ProvenanceDerived)
	if err != nil {
		t.Fatalf("derived aggregate identity rejected: %v", err)
	}
	bad := series
	bad.Provenance = "guessed"
	if err := bad.Validate(); !errors.Is(err, ErrUnknownProvenance) {
		t.Fatalf("unknown provenance must be rejected, got %v", err)
	}
}
