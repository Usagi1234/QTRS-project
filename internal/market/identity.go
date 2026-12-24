// Package market implements the Phase 4 public market-data layer for the
// Binance USDⓈ-M futures market.
//
// Scope boundaries enforced by this package:
//   - Exactly one ACTIVE asset (XAUUSDT / TRADIFI_PERPETUAL by default, or
//     SOLUSDT / PERPETUAL once SelectActiveAsset names it) is fetched,
//     ingested and served as current data, plus exactly one HISTORICAL
//     read-only asset (BTCUSDT / PERPETUAL) whose stored rows stay readable
//     and keep their own units. There is no active fallback to the historical
//     asset: an active path refuses any symbol other than the active one.
//   - Public production market data and Demo execution snapshots are separate
//     identities. Demo data can never be stored as public market history.
//   - No API key, signature or account credential is used on any public path.
//   - No order, cancel, leverage, margin, live or paper trading behaviour exists
//     in this package. Trading remains unimplemented and stopped by default.
package market

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
)

// AssetRole separates the single active asset from preserved historical assets.
type AssetRole string

const (
	// AssetRoleActive is the one asset this build may fetch, ingest and serve
	// as current market data.
	AssetRoleActive AssetRole = "active"
	// AssetRoleHistorical is an asset whose stored history remains readable
	// with its own units, but which is never fetched or ingested again.
	AssetRoleHistorical AssetRole = "historical_read_only"
)

// Asset is one asset identity known to this build. Units are part of the
// identity so that a reader can never relabel one asset's rows as another's.
type Asset struct {
	Symbol       string
	ContractType ContractType
	BaseUnit     string
	QuoteUnit    string
	Role         AssetRole
}

// goldAsset is the default active asset.
var goldAsset = Asset{
	Symbol:       "XAUUSDT",
	ContractType: ContractTypeTradFiPerpetual,
	BaseUnit:     "XAU",
	QuoteUnit:    "USDT",
	Role:         AssetRoleActive,
}

// solAsset is the other asset the Owner approved for trading (2026-12-25).
var solAsset = Asset{
	Symbol:       "SOLUSDT",
	ContractType: ContractTypePerpetual,
	BaseUnit:     "SOL",
	QuoteUnit:    "USDT",
	Role:         AssetRoleActive,
}

// active holds THE single active asset. It is one value rather than a list, so
// "exactly one active asset" is guaranteed by construction: configuration can
// choose between the approved assets, never widen the set.
var active atomic.Pointer[Asset]

func init() { active.Store(&goldAsset) }

// SelectActiveAsset makes an approved asset the single active one. Call it once
// at startup, before any client, feed or store is built.
func SelectActiveAsset(symbol string) error {
	for _, a := range []*Asset{&goldAsset, &solAsset} {
		if a.Symbol == symbol {
			active.Store(a)
			return nil
		}
	}
	return fmt.Errorf("%w: %q is not approved for trading", ErrSymbolOutOfScope, symbol)
}

// historicalAssets are read-only. Their rows keep their own units; they are
// never fetched, never ingested and never a fallback for the active asset.
var historicalAssets = []Asset{{
	Symbol:       "BTCUSDT",
	ContractType: ContractTypePerpetual,
	BaseUnit:     "BTC",
	QuoteUnit:    "USDT",
	Role:         AssetRoleHistorical,
}}

// ActiveAsset returns the single active asset identity.
func ActiveAsset() Asset { return *active.Load() }

// ActiveSymbol returns the single active symbol.
func ActiveSymbol() string { return ActiveAsset().Symbol }

// ActiveContractType returns the single active contract type.
func ActiveContractType() ContractType { return ActiveAsset().ContractType }

// KnownAssets returns the active asset followed by the historical ones. Gold
// stays readable as history while another asset is active.
func KnownAssets() []Asset {
	out := make([]Asset, 0, 2+len(historicalAssets))
	out = append(out, ActiveAsset())
	if out[0].Symbol != goldAsset.Symbol {
		gold := goldAsset
		gold.Role = AssetRoleHistorical
		out = append(out, gold)
	}
	out = append(out, historicalAssets...)
	return out
}

// LookupAsset resolves a symbol to a known asset. The comparison is exact: a
// padded or differently cased value is rejected rather than normalized, so a
// stored identity is always the venue's own form.
func LookupAsset(symbol string) (Asset, error) {
	for _, a := range KnownAssets() {
		if a.Symbol == symbol {
			return a, nil
		}
	}
	return Asset{}, fmt.Errorf("%w: got %q", ErrSymbolUnknown, symbol)
}

// RequireAssetPair resolves a symbol and verifies the contract type belongs to
// that same asset, so a cross-labelled pair such as XAUUSDT/PERPETUAL is
// refused instead of being accepted as either asset.
func RequireAssetPair(symbol string, ct ContractType) (Asset, error) {
	a, err := LookupAsset(symbol)
	if err != nil {
		return Asset{}, err
	}
	if a.ContractType != ct {
		return Asset{}, fmt.Errorf("%w: %s is %q, got %q", ErrContractTypeOutOfScope,
			a.Symbol, string(a.ContractType), string(ct))
	}
	return a, nil
}

// Exchange identifies the venue.
type Exchange string

// MarketType separates spot from the USDⓈ-M futures market so that a Spot
// row and a futures row for the same symbol can never collide.
type MarketType string

// ContractType distinguishes perpetual from dated contracts.
type ContractType string

// Environment separates public production market data from Demo execution.
type Environment string

// SourceKind records how a record was obtained.
type SourceKind string

// SeriesKind separates trade price series from mark price series.
type SeriesKind string

// Provenance records whether a row came from the venue directly or was derived
// locally by aggregation.
type Provenance string

const (
	ExchangeBinance Exchange = "binance"

	MarketTypeUSDMFutures MarketType = "futures_usdm"
	MarketTypeSpot        MarketType = "spot"

	// ContractTypePerpetual is the crypto perpetual contract type
	// (underlyingType COIN), carried by SOLUSDT and the historical BTCUSDT rows.
	ContractTypePerpetual ContractType = "PERPETUAL"
	// ContractTypeTradFiPerpetual is the commodity-based TradFi perpetual
	// contract type (underlyingType COMMODITY), carried by XAUUSDT.
	ContractTypeTradFiPerpetual ContractType = "TRADIFI_PERPETUAL"

	// EnvironmentProductionPublic is the public production market-data plane.
	EnvironmentProductionPublic Environment = "production_public"
	// EnvironmentDemoExecution is the Demo (testnet) execution plane. It is
	// usable only for execution-capability snapshots, never for price history.
	EnvironmentDemoExecution Environment = "demo_execution"

	SourceRESTPublic      SourceKind = "rest_public"
	SourceWSPublic        SourceKind = "ws_public"
	SourceArchivePublic   SourceKind = "archive_public"
	SourceDemoRESTPrivate SourceKind = "demo_rest_private"

	SeriesKindTrade SeriesKind = "trade"
	SeriesKindMark  SeriesKind = "mark"

	ProvenanceNative  Provenance = "native"
	ProvenanceDerived Provenance = "derived"
)

// Errors returned by identity validation. They are sentinel values so that
// callers and tests can assert the exact rejection reason.
var (
	ErrSymbolOutOfScope       = errors.New("market: only the active asset is in scope")
	ErrSymbolUnknown          = errors.New("market: symbol is not a known asset of this build")
	ErrMarketTypeOutOfScope   = errors.New("market: only the USDⓈ-M futures market is in scope")
	ErrContractTypeOutOfScope = errors.New("market: contract type does not belong to this asset")
	ErrDemoAsPublicHistory    = errors.New("market: demo execution data must not be stored or served as public market history")
	ErrEnvironmentMismatch    = errors.New("market: environment and source kind are inconsistent")
	ErrCredentialOnPublicPath = errors.New("market: public market-data requests must not carry credentials")
	ErrUnknownSeriesKind      = errors.New("market: unknown series kind")
	ErrUnknownProvenance      = errors.New("market: unknown provenance")
)

// SeriesIdentity is the full identity of one stored market-data series.
// Every persisted market row carries these fields explicitly; nothing is
// implied by table name or by configuration defaults.
type SeriesIdentity struct {
	Exchange     Exchange
	MarketType   MarketType
	Symbol       string
	ContractType ContractType
	SeriesKind   SeriesKind
	Timeframe    string
	Environment  Environment
	SourceKind   SourceKind
	Provenance   Provenance
}

// NewPublicSeries builds a validated public production series identity for the
// ACTIVE asset. Active collection has no other asset to choose from.
func NewPublicSeries(kind SeriesKind, timeframe string, source SourceKind, prov Provenance) (SeriesIdentity, error) {
	return NewPublicSeriesFor(ActiveAsset(), kind, timeframe, source, prov)
}

// NewPublicSeriesFor builds a validated public production series identity for a
// known asset. It exists so a historical read can name its own asset
// explicitly; it is not an active collection path.
func NewPublicSeriesFor(asset Asset, kind SeriesKind, timeframe string, source SourceKind, prov Provenance) (SeriesIdentity, error) {
	known, err := RequireAssetPair(asset.Symbol, asset.ContractType)
	if err != nil {
		return SeriesIdentity{}, err
	}
	id := SeriesIdentity{
		Exchange:     ExchangeBinance,
		MarketType:   MarketTypeUSDMFutures,
		Symbol:       known.Symbol,
		ContractType: known.ContractType,
		SeriesKind:   kind,
		Timeframe:    timeframe,
		Environment:  EnvironmentProductionPublic,
		SourceKind:   source,
		Provenance:   prov,
	}
	if err := id.Validate(); err != nil {
		return SeriesIdentity{}, err
	}
	return id, nil
}

// Validate enforces the full scope and separation rules.
func (id SeriesIdentity) Validate() error {
	if id.Exchange != ExchangeBinance {
		return fmt.Errorf("market: unsupported exchange %q", string(id.Exchange))
	}
	if id.MarketType != MarketTypeUSDMFutures {
		return ErrMarketTypeOutOfScope
	}
	// A series identity may name the active asset or a historical read-only
	// asset: stored BTC history must stay valid and keep its own identity. The
	// pair is verified, never normalized, so a cross-labelled pair is refused.
	if _, err := RequireAssetPair(id.Symbol, id.ContractType); err != nil {
		return err
	}
	switch id.SeriesKind {
	case SeriesKindTrade, SeriesKindMark:
	default:
		return ErrUnknownSeriesKind
	}
	if _, err := ParseTimeframe(id.Timeframe); err != nil {
		return err
	}
	switch id.Provenance {
	case ProvenanceNative, ProvenanceDerived:
	default:
		return ErrUnknownProvenance
	}
	// A price series is public market history by definition. Demo execution
	// data may never appear here, in either field.
	if id.Environment == EnvironmentDemoExecution || id.SourceKind == SourceDemoRESTPrivate {
		return ErrDemoAsPublicHistory
	}
	if id.Environment != EnvironmentProductionPublic {
		return ErrEnvironmentMismatch
	}
	switch id.SourceKind {
	case SourceRESTPublic, SourceWSPublic, SourceArchivePublic:
	default:
		return ErrEnvironmentMismatch
	}
	// Provenance is recorded, never inferred: "native" means the venue returned
	// this bar at this timeframe, "derived" means local aggregation produced it.
	// Both are legal for an aggregated timeframe, and a reader can always tell
	// them apart because the field is part of the stored identity.
	return nil
}

// Key returns the stable identity key used for uniqueness and idempotency.
func (id SeriesIdentity) Key() string {
	return strings.Join([]string{
		string(id.Exchange), string(id.MarketType), id.Symbol, string(id.ContractType),
		string(id.SeriesKind), id.Timeframe, string(id.Environment),
	}, "|")
}

// ExecutionSnapshotIdentity identifies a Demo execution-capability snapshot.
// It is intentionally a distinct type: it has no timeframe and no series kind,
// so it cannot be passed where a price series is expected.
type ExecutionSnapshotIdentity struct {
	Exchange     Exchange
	MarketType   MarketType
	Symbol       string
	ContractType ContractType
	Environment  Environment
	SourceKind   SourceKind
}

// NewDemoExecutionSnapshot builds the Demo execution identity.
func NewDemoExecutionSnapshot() ExecutionSnapshotIdentity {
	return ExecutionSnapshotIdentity{
		Exchange:     ExchangeBinance,
		MarketType:   MarketTypeUSDMFutures,
		Symbol:       ActiveSymbol(),
		ContractType: ActiveContractType(),
		Environment:  EnvironmentDemoExecution,
		SourceKind:   SourceDemoRESTPrivate,
	}
}

// Validate checks the Demo snapshot identity. An execution snapshot is an
// ACTIVE-plane artifact, so it must name the active asset: a historical asset
// is never executed against.
func (id ExecutionSnapshotIdentity) Validate() error {
	if err := RequireSymbolInScope(id.Symbol); err != nil {
		return err
	}
	if id.MarketType != MarketTypeUSDMFutures {
		return ErrMarketTypeOutOfScope
	}
	if id.ContractType != ActiveContractType() {
		return fmt.Errorf("%w: %s is %q, got %q", ErrContractTypeOutOfScope,
			ActiveSymbol(), string(ActiveContractType()), string(id.ContractType))
	}
	if id.Environment != EnvironmentDemoExecution || id.SourceKind != SourceDemoRESTPrivate {
		return ErrEnvironmentMismatch
	}
	return nil
}

// IsPriceHistory reports false: a Demo execution snapshot is never price
// history. The method exists so that storage call sites can assert it.
func (ExecutionSnapshotIdentity) IsPriceHistory() bool { return false }

// RequireSymbolInScope rejects any symbol other than the single ACTIVE symbol.
// A historical read-only symbol is rejected here too: historical rows are read
// through an explicit identity, never collected or traded as the active asset.
// The comparison is exact: a padded or differently cased value is rejected
// rather than normalized, so a stored identity is always the venue's own form.
func RequireSymbolInScope(symbol string) error {
	if symbol != ActiveSymbol() {
		return fmt.Errorf("%w (%s): got %q", ErrSymbolOutOfScope, ActiveSymbol(), symbol)
	}
	return nil
}

// AssertPublicNoCredential rejects any attempt to attach a credential to a
// public market-data request.
func AssertPublicNoCredential(source SourceKind, apiKey, signature string) error {
	switch source {
	case SourceRESTPublic, SourceWSPublic, SourceArchivePublic:
		if strings.TrimSpace(apiKey) != "" || strings.TrimSpace(signature) != "" {
			return ErrCredentialOnPublicPath
		}
		return nil
	case SourceDemoRESTPrivate:
		return nil
	default:
		return ErrEnvironmentMismatch
	}
}
