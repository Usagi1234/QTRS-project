package mvp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AI adapter contract.
//
// Two rules are structural, not conventional:
//
//  1. No model ever receives a secret, a credential, an account identifier or
//     an order tool. An adapter is handed a Brief — a value type built from
//     public snapshot numbers and the policy's own bounds — and nothing else.
//  2. Model output is UNTRUSTED external content. It is parsed into a closed
//     set of actions and rejected otherwise; free text is carried only as an
//     opaque, length-capped rationale that no code branches on.

// EntryAction is the closed set of entry proposals.
type EntryAction string

// ManageAction is the closed set of management decisions for an open position.
type ManageAction string

const (
	ActionLong    EntryAction = "LONG"
	ActionShort   EntryAction = "SHORT"
	ActionNoTrade EntryAction = "NO_TRADE"

	ActionHold  ManageAction = "HOLD"
	ActionClose ManageAction = "CLOSE"
)

// Proposal errors.
var (
	ErrProposalInvalid     = errors.New("mvp: model proposal did not match the strict structured contract")
	ErrProposalStale       = errors.New("mvp: model proposal is older than the configured staleness bound")
	ErrProviderUnavailable = errors.New("mvp: model provider is unavailable")
	ErrProvidersDisabled   = errors.New("mvp: AI providers are not enabled in the runtime policy")
	ErrAdapterUnknown      = errors.New("mvp: the configured adapter name has no registered implementation")
	ErrDisagreement        = errors.New("mvp: the proposer and the checker do not agree")
)

// MaxRationaleRunes caps the free text an adapter may return.
const MaxRationaleRunes = 600

// PromptVersion identifies the prompt contract this build asks under. It is
// recorded with every decision so a stored answer can be traced to the exact
// question that produced it.
// It is bumped whenever the question itself changes: r3.0 adds the labelled
// instrument block (plane, instrument, price type, observed-at, index session
// regime, holiday status and the absence of macro context), which changes what
// a model is being asked about.
const PromptVersion = "demo-mvp-r3.0"

// Purposes a provider call can serve. The set is closed.
const (
	PurposeEntryProposal = "ENTRY_PROPOSAL"
	PurposeEntryCheck    = "ENTRY_CHECK"
	PurposeManagement    = "POSITION_MANAGEMENT"
)

// AIRequest is the identity and scope of ONE provider call (DMVP-08).
//
// r1 proposals carried an adapter name and a timestamp stamped at validation
// time, which is not identity: an answer could not be proven to be about the
// snapshot that was asked about, the session that is running, or the position
// being managed, and it never expired. A model answer with no binding is
// indistinguishable from a replayed one.
//
// Nothing here is sent to the provider and nothing here is a credential: these
// are internal correlation identities.
type AIRequest struct {
	RequestID  string `json:"request_id"`
	Purpose    string `json:"purpose"`
	SnapshotID string `json:"snapshot_id"`
	// BarWindowID, when the request was built from a real Snapshot, is that
	// snapshot's closed-bar-window identity (see Snapshot.BarWindowID). It
	// is used only by the async adapter to decide whether a later poll is
	// still asking about the same outstanding question; it plays no part in
	// validating a model's answer, which stays bound to SnapshotID alone.
	BarWindowID string `json:"bar_window_id,omitempty"`
	SessionID   string `json:"session_id"`
	// PositionID is required for a management decision and empty for an entry
	// decision: there is no position yet.
	PositionID    string        `json:"position_id,omitempty"`
	Symbol        string        `json:"symbol"`
	Timeframe     string        `json:"timeframe"`
	PromptVersion string        `json:"prompt_version"`
	RequestedUTC  time.Time     `json:"requested_utc"`
	TTL           time.Duration `json:"ttl"`
}

// NewAIRequest derives a request identity from the live context.
//
// The RequestID is a hash of the whole scope, so the same question about the
// same state in the same session has one stable identity — which is what makes
// a duplicate answer detectable — and two different questions can never
// collide.
func NewAIRequest(purpose string, s Snapshot, sessionID, positionID string, now time.Time,
	ttl time.Duration) AIRequest {
	r := AIRequest{
		Purpose: purpose, SnapshotID: s.SnapshotID, BarWindowID: s.BarWindowID,
		SessionID: sessionID, PositionID: positionID,
		Symbol: s.Symbol, Timeframe: s.Timeframe, PromptVersion: PromptVersion,
		RequestedUTC: now.UTC(), TTL: ttl,
	}
	h := sha256.New()
	fmt.Fprintf(h, "qtrs-ai-request|%s|%s|%s|%s|%s|%s|%d", purpose, r.SnapshotID, r.SessionID,
		r.PositionID, r.Symbol, r.PromptVersion, r.RequestedUTC.UnixNano())
	r.RequestID = "air-" + hex.EncodeToString(h.Sum(nil))[:24]
	return r
}

// Validate refuses a request that carries no usable scope. A call made without
// one cannot produce a bindable answer, so it is not made at all.
func (r AIRequest) Validate() error {
	switch r.Purpose {
	case PurposeEntryProposal, PurposeEntryCheck, PurposeManagement:
	default:
		return fmt.Errorf("%w: %q is not a recognised provider-call purpose", ErrProposalInvalid,
			truncate(r.Purpose, 40))
	}
	for _, f := range []struct{ name, v string }{
		{"request_id", r.RequestID}, {"snapshot_id", r.SnapshotID}, {"session_id", r.SessionID},
		{"symbol", r.Symbol}, {"timeframe", r.Timeframe}, {"prompt_version", r.PromptVersion},
	} {
		if strings.TrimSpace(f.v) == "" {
			return fmt.Errorf("%w: the provider call carries no %s, so its answer could not be bound to "+
				"the state it was asked about", ErrProposalInvalid, f.name)
		}
	}
	if r.Purpose == PurposeManagement && strings.TrimSpace(r.PositionID) == "" {
		return fmt.Errorf("%w: a management call must name the position it is about", ErrProposalInvalid)
	}
	if r.RequestedUTC.IsZero() {
		return fmt.Errorf("%w: the provider call carries no request time", ErrProposalInvalid)
	}
	if r.TTL <= 0 {
		return fmt.Errorf("%w: the provider call carries no expiry, and an answer that never expires can "+
			"always be replayed", ErrProposalInvalid)
	}
	return nil
}

// Brief is everything a model is given. It is derived entirely from the public
// snapshot and the policy, and it carries no identifier of any kind.
type Brief struct {
	// Context is the internal identity of this call. It is excluded from the
	// JSON sent to a provider (`json:"-"`), so no identifier of ours ever
	// crosses the boundary, while the answer can still be bound to the exact
	// state that was asked about.
	Context AIRequest `json:"-"`

	// Instrument labels what these figures actually are: which plane they come
	// from, which contract this is, which price type each number is, when it
	// was observed, which index session regime was in force, what is unverified
	// about holidays and what context is absent. A symbol string alone invites
	// a model to answer about spot gold instead of this perpetual.
	Instrument BriefInstrument `json:"instrument"`

	Symbol    string         `json:"symbol"`
	Timeframe string         `json:"timeframe"`
	AsOfUTC   string         `json:"as_of_utc"`
	LastClose float64        `json:"last_close"`
	SMAFast   float64        `json:"sma_fast"`
	SMASlow   float64        `json:"sma_slow"`
	Base      float64        `json:"base_average,omitempty"`
	Setup     *PullbackSetup `json:"pullback,omitempty"`
	// PullbackRules says that Setup decides, also when it is missing.
	PullbackRules bool    `json:"-"`
	ATR           float64 `json:"atr"`
	RSI           float64 `json:"rsi"`
	RangeBps      float64 `json:"last_bar_range_bps"`
	TrendSign     int     `json:"trend_sign"`
	DataAgeMS     int64   `json:"data_age_ms"`

	FundingPresent      bool `json:"funding_present"`
	OpenInterestPresent bool `json:"open_interest_present"`
	// FundingRate, OpenInterest and MarkPrice are the actual values when they
	// are present, each with its own age. A boolean alone cannot tell a model
	// whether funding is expensive or merely known to exist.
	FundingRate       *float64 `json:"funding_rate,omitempty"`
	FundingAgeMS      *int64   `json:"funding_age_ms,omitempty"`
	OpenInterestValue *float64 `json:"open_interest,omitempty"`
	OpenInterestAgeMS *int64   `json:"open_interest_age_ms,omitempty"`
	MarkPrice         *float64 `json:"mark_price,omitempty"`
	MarkPriceAgeMS    *int64   `json:"mark_price_age_ms,omitempty"`
	RejectedBars      int      `json:"rejected_bars"`
	MissingWarmupBars int      `json:"missing_warmup_bars"`
	SchemaVersion     string   `json:"schema_version"`
	ResponseContract  string   `json:"response_contract"`

	StopDistanceBps float64 `json:"policy_stop_distance_bps"`
	TakeProfitBps   float64 `json:"policy_take_profit_bps"`

	// OpenPosition describes current exposure for a management decision. It is
	// nil for an entry decision.
	OpenPosition *BriefPosition `json:"open_position,omitempty"`
}

// BriefPosition is the model's view of current exposure: direction, size in
// base units and unrealized result. No account identifier is included.
type BriefPosition struct {
	Side             string  `json:"side"`
	BaseQuantity     float64 `json:"base_quantity"`
	EntryPrice       float64 `json:"entry_price"`
	UnrealizedQuote  float64 `json:"unrealized_quote"`
	AgeSeconds       int64   `json:"age_seconds"`
	ProtectionPlaced bool    `json:"protection_confirmed"`
}

// ResponseContract is the exact structure a provider must answer with. It is
// stated in the brief AND enforced on the way back: a strict schema that is
// only described is a suggestion.
const ResponseContract = `{"action":"LONG|SHORT|NO_TRADE","confidence":0.0-1.0,"rationale":"<=600 chars"}`

// ResponseContractManage is the management counterpart.
const ResponseContractManage = `{"action":"HOLD|CLOSE","confidence":0.0-1.0,"rationale":"<=600 chars"}`

// BriefFor builds the entry brief from a snapshot.
func BriefFor(cfg *Config, s Snapshot) Brief {
	b := Brief{
		Symbol: s.Symbol, Timeframe: s.Timeframe, AsOfUTC: s.AsOfUTC.Format(time.RFC3339),
		LastClose: s.LastClose, SMAFast: s.SMAFast, SMASlow: s.SMASlow, Base: s.Base, ATR: s.ATR, RSI: s.RSI,
		Setup: s.Setup, PullbackRules: cfg.pullback(),
		RangeBps: s.RangeBps, TrendSign: s.TrendSign, DataAgeMS: s.DataAge.Milliseconds(),
		FundingPresent: s.FundingPresent, OpenInterestPresent: s.OpenInterestPresent,
		RejectedBars: s.RejectedBars, MissingWarmupBars: s.MissingBars,
		StopDistanceBps: *cfg.Risk.StopDistanceBps, TakeProfitBps: *cfg.Risk.TakeProfitBps,
		SchemaVersion: PromptVersion, ResponseContract: ResponseContract,
		Instrument: InstrumentContextFor(s.Symbol, s.AsOfUTC),
	}
	attach := func(o MarketObservation, val **float64, age **int64) {
		if !o.Present {
			return
		}
		v := o.Value
		*val = &v
		if d, ok := o.Age(s.AsOfUTC); ok {
			ms := d.Milliseconds()
			*age = &ms
		}
	}
	attach(s.Funding, &b.FundingRate, &b.FundingAgeMS)
	attach(s.OpenInterest, &b.OpenInterestValue, &b.OpenInterestAgeMS)
	attach(s.Mark, &b.MarkPrice, &b.MarkPriceAgeMS)
	return b
}

// BriefForPosition builds the MANAGEMENT brief.
//
// r1 asked a model to review a position and handed it OpenPosition = nil, so
// every management answer was made with no knowledge of the exposure it was
// about. The position block is mandatory here: without exposure there is
// nothing to manage, and the call is refused rather than made blind.
func BriefForPosition(cfg *Config, s Snapshot, e Exposure, now time.Time) (Brief, error) {
	b := BriefFor(cfg, s)
	b.ResponseContract = ResponseContractManage
	if e.FilledBaseQty <= 0 || (e.Side != SideLong && e.Side != SideShort) {
		return Brief{}, fmt.Errorf("%w: a management brief needs actual exposure, and the slot holds "+
			"state=%s side=%s filled=%v", ErrProposalInvalid, e.State, e.Side, e.FilledBaseQty)
	}
	age := int64(0)
	if !e.OpenedUTC.IsZero() {
		age = int64(now.UTC().Sub(e.OpenedUTC.UTC()).Seconds())
	}
	b.OpenPosition = &BriefPosition{
		Side: string(e.Side), BaseQuantity: e.FilledBaseQty, EntryPrice: e.EntryPrice,
		UnrealizedQuote: e.UnrealizedQuote, AgeSeconds: age,
		ProtectionPlaced: e.Protection.StopConfirmed && e.Protection.Covers(e.FilledBaseQty),
	}
	return b, nil
}

// ProposalIdentity is the binding every model answer carries.
//
// The timestamps are IMMUTABLE once validated: RequestedUTC is when the
// question was asked, GeneratedUTC is when the answer was validated, and
// ExpiresUTC is computed from the request, not from the answer — otherwise a
// late answer would silently extend its own life.
type ProposalIdentity struct {
	RequestID  string `json:"request_id"`
	Purpose    string `json:"purpose"`
	SnapshotID string `json:"snapshot_id"`
	// BarWindowID is the request's bar-window identity (DEMO2-ASYNC-PENDING-001),
	// carried through unchanged from the request that produced this answer. It
	// is empty whenever that request had none (legacy/manual fixtures), and it
	// never substitutes for SnapshotID in BindsTo: it exists only so
	// MatchesLiveContext can recognise a same-closed-bar re-check despite live
	// observation drift. SnapshotID above still carries the full, original
	// identity untouched.
	BarWindowID   string    `json:"bar_window_id,omitempty"`
	SessionID     string    `json:"session_id"`
	PositionID    string    `json:"position_id,omitempty"`
	Symbol        string    `json:"symbol"`
	Timeframe     string    `json:"timeframe"`
	PromptVersion string    `json:"prompt_version"`
	RequestedUTC  time.Time `json:"requested_utc"`
	GeneratedUTC  time.Time `json:"generated_utc"`
	ExpiresUTC    time.Time `json:"expires_utc"`

	// UsageKnown states whether the provider actually reported its usage. When
	// it is false the spend is UNKNOWN, which must stop paid continuation
	// rather than be treated as zero.
	UsageKnown bool `json:"usage_known"`

	// Subscription states that the answering adapter EXPLICITLY declared
	// itself flat-fee (AsyncCallbackAdapter.Subscription(), see adapters.go's
	// subscriptionAdapter). It is recorded truthfully from the adapter's own
	// opt-in, never inferred or fabricated, and it never substitutes for
	// UsageKnown: a subscription answer still truthfully reports UNKNOWN
	// usage. It exists only so DecideEntry can tell "this provider never has
	// usage to report" apart from "this metered provider answered without
	// reporting its usage", which stays blocked exactly as before.
	Subscription bool `json:"subscription"`
}

func identityFrom(req AIRequest, now time.Time, usageKnown, subscription bool) ProposalIdentity {
	return ProposalIdentity{
		RequestID: req.RequestID, Purpose: req.Purpose, SnapshotID: req.SnapshotID,
		BarWindowID: req.BarWindowID,
		SessionID:   req.SessionID, PositionID: req.PositionID, Symbol: req.Symbol,
		Timeframe: req.Timeframe, PromptVersion: req.PromptVersion,
		RequestedUTC: req.RequestedUTC.UTC(), GeneratedUTC: now.UTC(),
		ExpiresUTC: req.RequestedUTC.UTC().Add(req.TTL), UsageKnown: usageKnown,
		Subscription: subscription,
	}
}

// EntryProposal is a validated entry proposal.
type EntryProposal struct {
	ProposalIdentity

	Adapter    string      `json:"adapter"`
	Action     EntryAction `json:"action"`
	Confidence float64     `json:"confidence"`
	Rationale  string      `json:"rationale,omitempty"`
	IssuedUTC  time.Time   `json:"issued_utc"`
	// TokensUsed and CostUSD are the ACTUAL reported usage, accounted against
	// the AI budget. They are never clipped to a cap: clipping hides spend.
	TokensUsed int     `json:"tokens_used"`
	CostUSD    float64 `json:"cost_usd"`
}

// ManageProposal is a validated management decision.
type ManageProposal struct {
	ProposalIdentity

	Adapter    string       `json:"adapter"`
	Action     ManageAction `json:"action"`
	Confidence float64      `json:"confidence"`
	Rationale  string       `json:"rationale,omitempty"`
	IssuedUTC  time.Time    `json:"issued_utc"`
	TokensUsed int          `json:"tokens_used"`
	CostUSD    float64      `json:"cost_usd"`
}

// BindsTo refuses an answer that does not belong to the live context, and one
// that has expired. Both are replay defences: an answer about another snapshot,
// another session or another position is not an answer to this question.
func (id ProposalIdentity) BindsTo(req AIRequest, now time.Time) error {
	switch {
	case id.RequestID != req.RequestID:
		return fmt.Errorf("%w: the answer carries request %q, not the live request %q",
			ErrProposalInvalid, truncate(id.RequestID, 40), truncate(req.RequestID, 40))
	case id.SnapshotID != req.SnapshotID:
		return fmt.Errorf("%w: the answer is about snapshot %q, not the live snapshot %q",
			ErrProposalInvalid, truncate(id.SnapshotID, 40), truncate(req.SnapshotID, 40))
	case id.SessionID != req.SessionID:
		return fmt.Errorf("%w: the answer belongs to another session", ErrProposalInvalid)
	case id.PositionID != req.PositionID:
		return fmt.Errorf("%w: the answer is about another position", ErrProposalInvalid)
	}
	if id.Expired(now) {
		return fmt.Errorf("%w: the answer expired at %s", ErrProposalStale,
			id.ExpiresUTC.Format(time.RFC3339))
	}
	return nil
}

// MatchesLiveContext re-checks that an already-validated answer is still
// about the CURRENT snapshot, session and position, and still unexpired, at
// the moment it is actually ACTED on (as opposed to the moment it was
// validated). It deliberately omits BindsTo's RequestID check: a consumed
// async answer is validated against its own ORIGINAL request identity (see
// ManageDecisionNow/EntryDecisionNow and asyncOriginalRequest in
// async_adapter.go), which by design differs from the new RequestID a live
// poll mints every cycle for the same still-open question. Requiring
// RequestID equality here would reject every legitimately-consumed async
// answer; the drift this guards against -- the exposure or session having
// moved on since validation -- is still fully caught by SnapshotID,
// SessionID, PositionID and Expired.
//
// DEMO2-ASYNC-PENDING-001 (correction): the snapshot check below accepts a
// BarWindowID match in place of full SnapshotID equality, using the exact
// same same-closed-bar-window fallback semantics as the async adapter's
// sameOpenQuestion (async_adapter.go) -- when BOTH sides carry a
// BarWindowID, that decides; otherwise the full SnapshotID comparison below
// still applies unchanged. Without this, the async adapter's own
// BarWindowID-aware consumption (which already returns id.SnapshotID exactly
// as the ORIGINAL answered snapshot, never relabelled) was still rejected
// here, because this re-check compared that original snapshot against the
// CURRENT live req, which drifts on every tick whenever only live
// observations (funding/open-interest/mark) moved. id.SnapshotID itself is
// never changed or ignored: a genuinely new closed bar, a new session, a new
// position or an expired answer are all still refused exactly as before.
func (id ProposalIdentity) MatchesLiveContext(req AIRequest, now time.Time) error {
	switch {
	case !sameBarWindowOrSnapshot(id.BarWindowID, id.SnapshotID, req.BarWindowID, req.SnapshotID):
		return fmt.Errorf("%w: the answer is about snapshot %q, not the live snapshot %q",
			ErrProposalInvalid, truncate(id.SnapshotID, 40), truncate(req.SnapshotID, 40))
	case id.SessionID != req.SessionID:
		return fmt.Errorf("%w: the answer belongs to another session", ErrProposalInvalid)
	case id.PositionID != req.PositionID:
		return fmt.Errorf("%w: the answer is about another position", ErrProposalInvalid)
	}
	if id.Expired(now) {
		return fmt.Errorf("%w: the answer expired at %s", ErrProposalStale,
			id.ExpiresUTC.Format(time.RFC3339))
	}
	return nil
}

// sameBarWindowOrSnapshot mirrors async_adapter.go's sameOpenQuestion
// fallback: when both sides carry a BarWindowID, that alone decides; when
// either side lacks one, the full SnapshotID comparison is authoritative, so
// legacy and manually-built requests see no behavior change.
func sameBarWindowOrSnapshot(haveBarWindow, haveSnapshot, wantBarWindow, wantSnapshot string) bool {
	if haveBarWindow != "" && wantBarWindow != "" {
		return haveBarWindow == wantBarWindow
	}
	return haveSnapshot == wantSnapshot
}

// Expired reports whether the answer has passed its expiry.
func (id ProposalIdentity) Expired(now time.Time) bool {
	if id.ExpiresUTC.IsZero() {
		// No expiry is treated as expired: an answer that cannot expire can
		// always be replayed.
		return true
	}
	return now.UTC().After(id.ExpiresUTC)
}

// Adapter is one model provider. The MVP ships GPT and Claude adapter names;
// the only implementations in this task are fakes used by tests, because no
// paid provider call is approved.
type Adapter interface {
	// Name is the adapter name used in the entry policy.
	Name() string
	// ProposeEntry returns a raw, untrusted response for an entry decision.
	ProposeEntry(ctx context.Context, b Brief) (RawResponse, error)
	// ReviewPosition returns a raw, untrusted response for a management
	// decision on existing exposure.
	ReviewPosition(ctx context.Context, b Brief) (RawResponse, error)
}

// RawResponse is exactly what a provider returned, before validation. It is
// treated as untrusted external content.
type RawResponse struct {
	Action     string  `json:"action"`
	Confidence float64 `json:"confidence"`
	Rationale  string  `json:"rationale"`
	TokensUsed int     `json:"tokens_used"`
	CostUSD    float64 `json:"cost_usd"`
	// UsageReported states that the provider actually returned a usage block.
	// It defaults to FALSE, which means UNKNOWN: a provider that reports
	// nothing has not reported zero.
	UsageReported bool `json:"usage_reported"`
}

// UsageKnown reports whether this response's spend is known. A positive token
// count is itself a report; silence is not.
func (r RawResponse) UsageKnown() bool { return r.UsageReported || r.TokensUsed > 0 }

// ValidateEntry turns a raw response into a validated proposal, or refuses it.
//
// Anything outside the closed action set is refused — including an empty
// action, a prose answer, an instruction, or a value that merely contains a
// keyword. Confidence must be a real number in [0,1].
// The answer is also bound to the request that produced it, and it is given an
// expiry derived from that request.
func ValidateEntry(adapter string, req AIRequest, r RawResponse, now time.Time,
	subscription bool) (EntryProposal, error) {
	if err := req.Validate(); err != nil {
		return EntryProposal{}, err
	}
	if req.Purpose != PurposeEntryProposal && req.Purpose != PurposeEntryCheck {
		return EntryProposal{}, fmt.Errorf("%w: %s is not an entry-decision purpose", ErrProposalInvalid,
			req.Purpose)
	}
	action := EntryAction(strings.ToUpper(strings.TrimSpace(r.Action)))
	switch action {
	case ActionLong, ActionShort, ActionNoTrade:
	default:
		return EntryProposal{}, fmt.Errorf("%w: action %q is not one of LONG, SHORT, NO_TRADE",
			ErrProposalInvalid, truncate(r.Action, 40))
	}
	if r.Confidence < 0 || r.Confidence > 1 || isNaNOrInf(r.Confidence) {
		return EntryProposal{}, fmt.Errorf("%w: confidence must be a number in [0,1]", ErrProposalInvalid)
	}
	if err := requireFinite(r.CostUSD, "provider reported cost"); err != nil {
		return EntryProposal{}, fmt.Errorf("%w: %v", ErrProposalInvalid, err)
	}
	return EntryProposal{
		ProposalIdentity: identityFrom(req, now, r.UsageKnown(), subscription),
		Adapter:          adapter, Action: action, Confidence: r.Confidence,
		Rationale: sanitizeRationale(r.Rationale), IssuedUTC: now.UTC(),
		TokensUsed: maxInt(r.TokensUsed, 0), CostUSD: maxFloat(r.CostUSD, 0),
	}, nil
}

// ValidateManage is the management counterpart.
func ValidateManage(adapter string, req AIRequest, r RawResponse, now time.Time,
	subscription bool) (ManageProposal, error) {
	if err := req.Validate(); err != nil {
		return ManageProposal{}, err
	}
	if req.Purpose != PurposeManagement {
		return ManageProposal{}, fmt.Errorf("%w: %s is not a management purpose", ErrProposalInvalid,
			req.Purpose)
	}
	action := ManageAction(strings.ToUpper(strings.TrimSpace(r.Action)))
	switch action {
	case ActionHold, ActionClose:
	default:
		return ManageProposal{}, fmt.Errorf("%w: action %q is not one of HOLD, CLOSE",
			ErrProposalInvalid, truncate(r.Action, 40))
	}
	if r.Confidence < 0 || r.Confidence > 1 || isNaNOrInf(r.Confidence) {
		return ManageProposal{}, fmt.Errorf("%w: confidence must be a number in [0,1]", ErrProposalInvalid)
	}
	if err := requireFinite(r.CostUSD, "provider reported cost"); err != nil {
		return ManageProposal{}, fmt.Errorf("%w: %v", ErrProposalInvalid, err)
	}
	return ManageProposal{
		ProposalIdentity: identityFrom(req, now, r.UsageKnown(), subscription),
		Adapter:          adapter, Action: action, Confidence: r.Confidence,
		Rationale: sanitizeRationale(r.Rationale), IssuedUTC: now.UTC(),
		TokensUsed: maxInt(r.TokensUsed, 0), CostUSD: maxFloat(r.CostUSD, 0),
	}, nil
}

// sanitizeRationale caps the length and strips control characters, so model
// text can never inject terminal control sequences into an operator's log.
func sanitizeRationale(in string) string {
	var b strings.Builder
	n := 0
	for _, r := range in {
		if n >= MaxRationaleRunes {
			break
		}
		if r == '\n' || r == '\t' {
			b.WriteRune(' ')
			n++
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// EntryDecision is the outcome of the proposer-and-checker policy.
type EntryDecision struct {
	Action        EntryAction    `json:"action"`
	Proposer      *EntryProposal `json:"proposer_proposal,omitempty"`
	Checker       *EntryProposal `json:"checker_proposal,omitempty"`
	Blocked       bool           `json:"blocked"`
	BlockedReason string         `json:"blocked_reason,omitempty"`
	// NotDue marks a block that is only the cadence: nothing was asked and
	// nothing failed.
	NotDue bool `json:"not_due,omitempty"`
}

// DecideEntry applies the configured proposer-and-checker policy.
//
// An entry requires the checker to agree. A disagreement, an unavailable
// provider, an invalid response or a stale proposal all produce NO new entry —
// and never affect an existing position.
func DecideEntry(cfg *Config, proposer, checker *EntryProposal, now time.Time) EntryDecision {
	d := EntryDecision{Action: ActionNoTrade, Proposer: proposer, Checker: checker}
	stale := func(p *EntryProposal) bool {
		return now.UTC().Sub(p.IssuedUTC) > *cfg.AI.MaxStaleness || p.Expired(now)
	}
	// An answer whose spend is unknown must not authorize a new entry: the next
	// paid call would be made with no idea what the budget has left.
	//
	// A proposal from an adapter that EXPLICITLY declared itself a flat-fee
	// subscription (Subscription=true, set only from the adapter's own opt-in
	// marker, never inferred) is the one exception: it never has usage to
	// report, so "no usage reported" is not evidence of an unaccounted paid
	// call. This does not relax the rule for any metered/paid adapter: an
	// unknown-usage answer from one of those still blocks here exactly as
	// before, because its Subscription field is false.
	for _, p := range []*EntryProposal{proposer, checker} {
		if p != nil && !p.UsageKnown && !p.Subscription {
			d.Blocked = true
			d.BlockedReason = fmt.Sprintf("the %s provider reported no usage, so the spend is UNKNOWN; "+
				"paid continuation stops until it is known", p.Adapter)
			return d
		}
	}
	// Two answers that are not about the same question cannot agree.
	if proposer != nil && checker != nil {
		if proposer.SnapshotID != checker.SnapshotID || proposer.SessionID != checker.SessionID {
			d.Blocked = true
			d.BlockedReason = "the proposer and the checker answered about different market states, " +
				"so their agreement would be meaningless"
			return d
		}
	}
	switch {
	case proposer == nil:
		d.Blocked, d.BlockedReason = true, "the entry proposer produced no usable proposal"
		return d
	case stale(proposer):
		d.Blocked, d.BlockedReason = true, fmt.Sprintf(
			"the proposer's proposal is stale (older than %s)", cfg.AI.MaxStaleness.String())
		return d
	}
	if proposer.Action == ActionNoTrade {
		d.Action = ActionNoTrade
		return d
	}
	if !*cfg.AI.Entry.RequireAgreement {
		d.Action = proposer.Action
		return d
	}
	switch {
	case checker == nil:
		d.Blocked, d.BlockedReason = true, "the checker produced no usable proposal, so no new entry is allowed"
	case stale(checker):
		d.Blocked, d.BlockedReason = true, fmt.Sprintf(
			"the checker's proposal is stale (older than %s)", cfg.AI.MaxStaleness.String())
	case checker.Action != proposer.Action:
		d.Blocked, d.BlockedReason = true, fmt.Sprintf(
			"the proposer said %s and the checker said %s: a disagreement never opens a position",
			proposer.Action, checker.Action)
	default:
		d.Action = proposer.Action
	}
	return d
}

func truncate(s string, n int) string {
	s = sanitizeRationale(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func isNaNOrInf(f float64) bool { return f != f || f > 1e308 || f < -1e308 }

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
