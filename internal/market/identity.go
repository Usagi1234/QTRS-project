// Package market implements the Phase 4 public market-data layer for the
// Binance USDⓈ-M perpetual futures market.
//
// Scope boundaries enforced by this package:
//   - Exactly one symbol (BTCUSDT) and exactly one contract type (PERPETUAL).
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
)

// Allowed scope constants. These are deliberately constants rather than
// configuration so that a configuration mistake cannot widen the asset scope.
const (
	// AllowedSymbol is the only symbol this package will collect or serve.
	AllowedSymbol = "BTCUSDT"
	// AllowedContractType is the only contract type in scope.
	AllowedContractType = "PERPETUAL"
)

// Exchange identifies the venue.
type Exchange string

// MarketType separates spot from the USDⓈ-M futures market so that a Spot
// BTCUSDT row and a futures BTCUSDT row can never collide.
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

	ContractTypePerpetual ContractType = ContractType(AllowedContractType)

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
	ErrSymbolOutOfScope       = errors.New("market: only BTCUSDT is in scope")
	ErrMarketTypeOutOfScope   = errors.New("market: only the USDⓈ-M futures market is in scope")
	ErrContractTypeOutOfScope = errors.New("market: only PERPETUAL contracts are in scope")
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

// NewPublicSeries builds a validated public production series identity.
func NewPublicSeries(kind SeriesKind, timeframe string, source SourceKind, prov Provenance) (SeriesIdentity, error) {
	id := SeriesIdentity{
		Exchange:     ExchangeBinance,
		MarketType:   MarketTypeUSDMFutures,
		Symbol:       AllowedSymbol,
		ContractType: ContractTypePerpetual,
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
	if id.Symbol != AllowedSymbol {
		return fmt.Errorf("%w: got %q", ErrSymbolOutOfScope, id.Symbol)
	}
	if id.ContractType != ContractTypePerpetual {
		return ErrContractTypeOutOfScope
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
		Symbol:       AllowedSymbol,
		ContractType: ContractTypePerpetual,
		Environment:  EnvironmentDemoExecution,
		SourceKind:   SourceDemoRESTPrivate,
	}
}

// Validate checks the Demo snapshot identity.
func (id ExecutionSnapshotIdentity) Validate() error {
	if id.Symbol != AllowedSymbol {
		return fmt.Errorf("%w: got %q", ErrSymbolOutOfScope, id.Symbol)
	}
	if id.MarketType != MarketTypeUSDMFutures {
		return ErrMarketTypeOutOfScope
	}
	if id.ContractType != ContractTypePerpetual {
		return ErrContractTypeOutOfScope
	}
	if id.Environment != EnvironmentDemoExecution || id.SourceKind != SourceDemoRESTPrivate {
		return ErrEnvironmentMismatch
	}
	return nil
}

// IsPriceHistory reports false: a Demo execution snapshot is never price
// history. The method exists so that storage call sites can assert it.
func (ExecutionSnapshotIdentity) IsPriceHistory() bool { return false }

// RequireSymbolInScope rejects any symbol other than BTCUSDT, including the
// explicitly excluded SOLUSDT.
// The comparison is exact: a padded or differently cased value is rejected
// rather than normalized, so a stored identity is always the venue's own form.
func RequireSymbolInScope(symbol string) error {
	if symbol != AllowedSymbol {
		return fmt.Errorf("%w: got %q", ErrSymbolOutOfScope, symbol)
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
