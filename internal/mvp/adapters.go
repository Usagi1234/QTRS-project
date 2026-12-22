package mvp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Model adapters.
//
// Two rules govern this file:
//
//  1. No model is ever given a secret or an order tool. An adapter receives a
//     Brief — public snapshot numbers and policy numbers, no identifier, no
//     credential — and returns a RawResponse that is treated as untrusted
//     external content and validated before it influences anything.
//  2. QTRS-DEMO-MVP-001 authorizes NO paid provider call. The GPT and Claude
//     adapters therefore refuse: while ai.providers_enabled is false they
//     return ErrProvidersDisabled, and even with it true they return
//     ErrProviderUnavailable, because wiring a billable endpoint needs a
//     separate Owner authorization that this task does not have. Tests drive
//     FakeAdapter, which is deterministic and offline.
//
// A refusal is a block on NEW ENTRIES only. The deterministic emergency exit
// never consults an adapter, so a disabled, unavailable or disagreeing model
// can never prevent exposure from being protected or closed.

// Adapter names used by the entry policy.
const (
	AdapterGPT    = "gpt"
	AdapterClaude = "claude"
)

// ProviderAdapter is a named provider that this task deliberately does not
// call. It is the production implementation behind both configured names.
type ProviderAdapter struct {
	AdapterName string
	// Enabled mirrors ai.providers_enabled.
	Enabled bool
}

// Name is the adapter name used in the entry policy.
func (p ProviderAdapter) Name() string { return p.AdapterName }

func (p ProviderAdapter) refuse(kind string) (RawResponse, error) {
	if !p.Enabled {
		return RawResponse{}, fmt.Errorf("%w: %s cannot be asked for a %s proposal",
			ErrProvidersDisabled, p.AdapterName, kind)
	}
	return RawResponse{}, fmt.Errorf(
		"%w: %s is enabled in policy but has no authorized endpoint in this build; a billable provider "+
			"call requires a separate Owner authorization", ErrProviderUnavailable, p.AdapterName)
}

// ProposeEntry refuses, by design.
func (p ProviderAdapter) ProposeEntry(context.Context, Brief) (RawResponse, error) {
	return p.refuse("entry")
}

// ReviewPosition refuses, by design.
func (p ProviderAdapter) ReviewPosition(context.Context, Brief) (RawResponse, error) {
	return p.refuse("management")
}

// FakeAdapter is a deterministic, offline adapter for tests and for the
// `simulate` subcommand. It performs no I/O.
type FakeAdapter struct {
	AdapterName string
	// EntryScript is consumed one element per ProposeEntry call; the last
	// element repeats once exhausted.
	EntryScript []FakeReply
	// ManageScript is the counterpart for ReviewPosition.
	ManageScript []FakeReply

	mu          sync.Mutex
	entryCalls  int
	manageCalls int
}

// FakeReply is one scripted provider reply.
type FakeReply struct {
	Response RawResponse
	Err      error
	// Delay simulates a slow provider so a timeout can be exercised.
	Delay time.Duration
}

// Name is the adapter name used in the entry policy.
func (f *FakeAdapter) Name() string { return f.AdapterName }

func (f *FakeAdapter) next(script []FakeReply, n int) FakeReply {
	if len(script) == 0 {
		return FakeReply{Response: RawResponse{Action: string(ActionNoTrade)}}
	}
	if n >= len(script) {
		return script[len(script)-1]
	}
	return script[n]
}

func (f *FakeAdapter) reply(ctx context.Context, r FakeReply) (RawResponse, error) {
	if r.Delay > 0 {
		t := time.NewTimer(r.Delay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return RawResponse{}, fmt.Errorf("%w: %v", ErrProviderUnavailable, ctx.Err())
		case <-t.C:
		}
	}
	if r.Err != nil {
		return RawResponse{}, r.Err
	}
	return r.Response, nil
}

// ProposeEntry returns the next scripted entry reply.
func (f *FakeAdapter) ProposeEntry(ctx context.Context, _ Brief) (RawResponse, error) {
	f.mu.Lock()
	r := f.next(f.EntryScript, f.entryCalls)
	f.entryCalls++
	f.mu.Unlock()
	return f.reply(ctx, r)
}

// ReviewPosition returns the next scripted management reply.
func (f *FakeAdapter) ReviewPosition(ctx context.Context, _ Brief) (RawResponse, error) {
	f.mu.Lock()
	r := f.next(f.ManageScript, f.manageCalls)
	f.manageCalls++
	f.mu.Unlock()
	return f.reply(ctx, r)
}

var _ Adapter = ProviderAdapter{}
var _ Adapter = (*FakeAdapter)(nil)

// Registry resolves a configured adapter name to an implementation. An
// unregistered name fails closed rather than falling back to anything.
type Registry map[string]Adapter

// ProductionRegistry is the registry the real binary uses: both configured
// names resolve to the refusing provider adapter.
func ProductionRegistry(cfg *Config) Registry {
	enabled := cfg != nil && cfg.AI != nil && cfg.AI.ProvidersEnabled != nil && *cfg.AI.ProvidersEnabled
	return Registry{
		AdapterGPT:    ProviderAdapter{AdapterName: AdapterGPT, Enabled: enabled},
		AdapterClaude: ProviderAdapter{AdapterName: AdapterClaude, Enabled: enabled},
		AdapterRule:   RuleAdapter{},
	}
}

// Resolve returns the proposer and the checker named by the entry policy.
func (r Registry) Resolve(cfg *Config) (proposer, checker Adapter, err error) {
	p, ok := r[cfg.AI.Entry.Proposer]
	if !ok {
		return nil, nil, fmt.Errorf("%w: proposer %q", ErrAdapterUnknown, cfg.AI.Entry.Proposer)
	}
	c, ok := r[cfg.AI.Entry.Checker]
	if !ok {
		return nil, nil, fmt.Errorf("%w: checker %q", ErrAdapterUnknown, cfg.AI.Entry.Checker)
	}
	return p, c, nil
}

// AIRunner asks the configured adapters for an entry decision under the
// configured cadence, retry, token and cost budgets.
//
// It charges the budget for every call that was actually made, including a
// failed one, because a failed billable call still costs money. When any
// budget is exhausted the runner stops asking and the decision is BLOCKED,
// which blocks new entries only.
type AIRunner struct {
	db          *PGStore
	auditFailed bool
	cfg         *Config
	proposer    Adapter
	checker     Adapter
	now         func() time.Time

	lastAsked time.Time

	// pendingAgreement holds a proposer's already-validated EntryProposal
	// while RequireAgreement is waiting on the checker (AAI-03, round 4).
	// The proposer's original async request is CONSUMED the moment it is
	// validated, so asking the proposer again on a later cycle would not
	// retrieve that same answer -- it would open a brand new question and
	// silently discard the one already held. Keeping it here means the
	// checker alone is polled on every later cycle, with no new proposer
	// call and no re-billing, until the checker answers or this proposal's
	// own original expiry/staleness makes it unusable (checked by
	// DecideEntry exactly as for any other proposal -- holding it here
	// never extends its TTL).
	pendingAgreement *EntryProposal
}

// NewAIRunner builds a runner over a resolved registry.
func NewAIRunner(cfg *Config, reg Registry, now func() time.Time) (*AIRunner, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: the AI runner needs the runtime policy", ErrConfigInvalid)
	}
	p, c, err := reg.Resolve(cfg)
	if err != nil {
		return nil, err
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &AIRunner{cfg: cfg, proposer: p, checker: c, now: now}, nil
}

// Due reports whether the configured proposal cadence allows another request.
func (r *AIRunner) Due() bool {
	if r.lastAsked.IsZero() {
		return true
	}
	return r.now().UTC().Sub(r.lastAsked) >= *r.cfg.AI.ProposalInterval
}

// BudgetBlockers lists the exhausted AI budgets, if any.
func (r *AIRunner) BudgetBlockers(a Accounting) []string {
	var out []string
	if r.auditFailed {
		out = append(out, "AI audit incomplete")
	}
	if a.AICallsSession >= *r.cfg.AI.MaxCallsPerSession {
		out = append(out, fmt.Sprintf("the session AI call budget %d is exhausted", *r.cfg.AI.MaxCallsPerSession))
	}
	if a.AICallsToday >= *r.cfg.AI.MaxCallsPerDay {
		out = append(out, fmt.Sprintf("the daily AI call budget %d is exhausted", *r.cfg.AI.MaxCallsPerDay))
	}
	if a.AITokensToday >= *r.cfg.AI.MaxTokensPerDay {
		out = append(out, fmt.Sprintf("the daily AI token budget %d is exhausted", *r.cfg.AI.MaxTokensPerDay))
	}
	if a.AICostUSDToday >= *r.cfg.AI.MaxCostPerDayUSD {
		out = append(out, fmt.Sprintf("the daily AI cost budget %.4f USD is exhausted",
			*r.cfg.AI.MaxCostPerDayUSD))
	}
	return out
}

// charge records what a call ACTUALLY cost and reports whether that reported
// usage itself broke a bound.
//
// The reported usage is recorded as reported. r1 clipped TokensUsed to the
// per-call cap before accounting, so a 200-token answer under a 100-token cap
// was booked as 100 and accepted: the budget showed 199 of 100 used and the
// decision proceeded. Actual spend is not a policy choice.
// subscriptionAdapter is implemented ONLY by an adapter that is flat-fee and
// therefore NEVER has per-call token/cost usage to report -- this is an
// explicit opt-in, not an inference from "not *HTTPProvider": an unknown or
// test-double adapter that does not implement it keeps the strict rule
// below unchanged, exactly as a real metered provider would. Blanket-
// exempting every non-HTTPProvider adapter was AAI-01's actual regression
// risk, called out explicitly in the correction: "never blanket-treat
// non-HTTPProvider adapters as free."
type subscriptionAdapter interface {
	Subscription() bool
}

func isSubscriptionAdapter(ad Adapter) bool {
	s, ok := ad.(subscriptionAdapter)
	return ok && s.Subscription()
}

// charge's "paid continuation stops when spend is UNKNOWN" prohibition is
// about a METERED call: one that is expected to report real usage. A
// subscription adapter never has usage to report, so a successful
// subscription answer with none is not itself a budget violation: AAI-01
// was this gate rejecting EVERY completed answer, subscription or metered
// alike, which made a subscription adapter permanently unusable through the
// real runner. The unknown-usage call is still always counted
// (AIUsageUnknownCalls), so the audit trail never hides it; this does not
// exempt a subscription adapter from any other bound (retries, cadence,
// pending/concurrency, token/cost budgets), and it grants nothing to an
// adapter that does not explicitly declare itself a subscription.
func (r *AIRunner) charge(a *Accounting, raw RawResponse, callErr error, ad Adapter) error {
	a.AICallsSession++
	a.AICallsToday++
	tokens := maxInt(raw.TokensUsed, 0)
	a.AITokensToday += tokens
	a.AITokensSession += tokens
	if cost := maxFloat(raw.CostUSD, 0); !isNaNOrInf(cost) {
		a.AICostUSDToday += cost
	}
	if !raw.UsageKnown() {
		// The spend of this call is UNKNOWN. That is always recorded.
		a.AIUsageUnknownCalls++
		if callErr == nil && !isSubscriptionAdapter(ad) {
			// The provider ANSWERED and reported no usage at all. Continuing to
			// pay for calls while the spend is unknown is exactly what a budget
			// forbids, so paid continuation stops here.
			return fmt.Errorf("%w: the provider answered without reporting its usage, so the spend is "+
				"UNKNOWN and paid continuation stops", ErrProviderUnavailable)
		}
		// The call FAILED, or it is a non-metered (subscription) adapter that
		// never has usage to report. A failed attempt usually reports nothing,
		// and the bounded retry exists for exactly that case: the attempt is
		// counted, the unknown spend is flagged, and the retry is allowed.
	}
	if tokens > *r.cfg.AI.MaxTokensPerCall {
		return fmt.Errorf("%w: the provider used %d tokens for one call, above max_tokens_per_call %d; "+
			"the actual usage is recorded and the answer is refused", ErrProposalInvalid, tokens,
			*r.cfg.AI.MaxTokensPerCall)
	}
	if bl := r.BudgetBlockers(*a); len(bl) > 0 {
		return fmt.Errorf("%w: %s", ErrProviderUnavailable, bl[0])
	}
	return nil
}

// askEntry performs one adapter call with the configured timeout and retries,
// charging the accounting for every attempt.
func (r *AIRunner) askEntry(ctx context.Context, a *Accounting, ad Adapter, req AIRequest,
	b Brief) (EntryProposal, error) {
	attempts := *r.cfg.AI.MaxRetriesPerDecision + 1
	var lastErr error
	for i := 0; i < attempts; i++ {
		// EVERY attempt — first call, check and retry alike — passes the same
		// budget gate before it is made.
		if bl := r.BudgetBlockers(*a); len(bl) > 0 {
			if lastErr == nil {
				lastErr = fmt.Errorf("%w: %s", ErrProviderUnavailable, bl[0])
			}
			return EntryProposal{}, lastErr
		}
		cctx, cancel := context.WithTimeout(ctx, *r.cfg.AI.ProposalTimeout)
		b.Context = req
		raw, err := r.invoke(cctx, a, ad, b, i, false)
		if errors.Is(err, errSpendBlocked) {
			cancel()
			return EntryProposal{}, err
		}
		cancel()
		// Charge first: an attempt that failed may still have been billed.
		if cerr := r.charge(a, raw, err, ad); cerr != nil {
			// A usage or budget violation is terminal for this decision: paying
			// more to find out is exactly what the budget forbids.
			return EntryProposal{}, cerr
		}
		if err != nil {
			lastErr = err
			a.AIRetries++
			continue
		}
		p, verr := ValidateEntry(ad.Name(), req, raw, r.now().UTC(), isSubscriptionAdapter(ad))
		if verr != nil {
			lastErr = verr
			a.AIRetries++
			continue
		}
		if berr := p.BindsTo(req, r.now().UTC()); berr != nil {
			lastErr = berr
			a.AIRetries++
			continue
		}
		return p, nil
	}
	return EntryProposal{}, lastErr
}

// errManagementNotDue means the cadence has not elapsed. Nothing failed.
var errManagementNotDue = fmt.Errorf("%w: the next management decision is not due yet", ErrProviderUnavailable)

// ManageDecisionNow is the MANAGEMENT path, and it goes through the runner for
// exactly the same reason the entry path does.
//
// In r1 management called the adapter directly, so management calls were
// invisible to the cadence, the retry bound, the token budget and the cost
// budget: a compiled simulation recorded 2 AI calls while 4 were actually made.
// A budget that only some callers respect is not a budget.
//
// A management answer can never be REQUIRED to act: when it is unavailable or
// unusable the deterministic protection and exit path decides, so this returning
// an error never leaves exposure unmanaged.
func (r *AIRunner) ManageDecisionNow(ctx context.Context, a *Accounting, req AIRequest,
	b Brief) (ManageProposal, error) {
	if err := req.Validate(); err != nil {
		return ManageProposal{}, err
	}
	now := r.now().UTC()
	// AAI-03: the cadence gate governs when a NEW analysis may be OPENED. It
	// must never also block CONSUMING an async answer that already arrived,
	// still fresh, for the exact position/session/snapshot already being
	// asked about -- that is not a new paid question, so it owes the cadence
	// nothing. Without this, an answer that arrived well inside its own TTL
	// was still discarded because the next cadence-gated poll came later than
	// the answer's own expiry (ProposalInterval=15m vs MaxStaleness=5m).
	asyncHit := asyncReady(r.proposer, req, now)
	if !r.Due() && !asyncHit {
		return ManageProposal{}, errManagementNotDue
	}
	// AAI-02 (round 3): when a ready async answer is being consumed, it is
	// validated against the ORIGINAL request it actually answered, never
	// against this call's live `req` -- production mints a new RequestID (and
	// RequestedUTC) on every poll, so validating against the live req would
	// let a late poll rejuvenate an already-expired answer's freshness. See
	// originalRequest's comment in async_adapter.go.
	effectiveReq := req
	if asyncHit {
		effectiveReq = asyncOriginalRequest(r.proposer, req, now)
	}
	r.lastAsked = r.now().UTC()
	if b.OpenPosition == nil {
		return ManageProposal{}, fmt.Errorf("%w: a management call must describe the open position",
			ErrProposalInvalid)
	}
	attempts := *r.cfg.AI.MaxRetriesPerDecision + 1
	var lastErr error
	for i := 0; i < attempts; i++ {
		if bl := r.BudgetBlockers(*a); len(bl) > 0 {
			if lastErr == nil {
				lastErr = fmt.Errorf("%w: %s", ErrProviderUnavailable, bl[0])
			}
			return ManageProposal{}, lastErr
		}
		cctx, cancel := context.WithTimeout(ctx, *r.cfg.AI.ProposalTimeout)
		b.Context = effectiveReq
		raw, err := r.invoke(cctx, a, r.proposer, b, i, true)
		if errors.Is(err, errSpendBlocked) {
			cancel()
			return ManageProposal{}, err
		}
		cancel()
		if cerr := r.charge(a, raw, err, r.proposer); cerr != nil {
			return ManageProposal{}, cerr
		}
		if err != nil {
			lastErr = err
			a.AIRetries++
			continue
		}
		p, verr := ValidateManage(r.proposer.Name(), effectiveReq, raw, r.now().UTC(), isSubscriptionAdapter(r.proposer))
		if verr != nil {
			lastErr = verr
			a.AIRetries++
			continue
		}
		if berr := p.BindsTo(effectiveReq, r.now().UTC()); berr != nil {
			lastErr = berr
			a.AIRetries++
			continue
		}
		return p, nil
	}
	return ManageProposal{}, lastErr
}

// PreflightCall performs EXACTLY ONE paid call through the ordinary per-call
// path: the same budget gate, the same invoke (which records the model, the
// context and the reported usage in demo_ai_calls), the same charge (which
// books the call, the tokens, the cost and an UNKNOWN usage) and the same
// validation as a real decision.
//
// EXT-R3-04: the preflight stage used to call the adapters directly, so two
// real paid calls produced zero demo_ai_calls rows and left AICallsToday at 0.
// A call that the accounting cannot see is an unaccounted spend, whether or not
// a trade could follow it.
//
// There is NO retry here on purpose: the preflight proves the providers answer
// under the declared framing, and a retry would be an additional paid call the
// stage never declared. A failed or usage-unknown call is still charged and
// still recorded, and the error is returned for the report.
func (r *AIRunner) PreflightCall(ctx context.Context, a *Accounting, ad Adapter, req AIRequest,
	b Brief) (EntryProposal, RawResponse, error) {
	if ad == nil {
		return EntryProposal{}, RawResponse{}, ErrProviderUnavailable
	}
	if bl := r.BudgetBlockers(*a); len(bl) > 0 {
		return EntryProposal{}, RawResponse{}, fmt.Errorf("%w: %s", ErrProviderUnavailable, bl[0])
	}
	cctx, cancel := context.WithTimeout(ctx, *r.cfg.AI.ProposalTimeout)
	b.Context = req
	raw, err := r.invoke(cctx, a, ad, b, 0, false)
	cancel()
	if errors.Is(err, errSpendBlocked) {
		// No call was made, so nothing is charged.
		return EntryProposal{}, raw, err
	}
	// Charge first: an attempt that failed may still have been billed.
	if cerr := r.charge(a, raw, err, ad); cerr != nil {
		return EntryProposal{}, raw, cerr
	}
	if err != nil {
		return EntryProposal{}, raw, err
	}
	p, verr := ValidateEntry(ad.Name(), req, raw, r.now().UTC(), isSubscriptionAdapter(ad))
	if verr != nil {
		return EntryProposal{}, raw, verr
	}
	if berr := p.BindsTo(req, r.now().UTC()); berr != nil {
		return EntryProposal{}, raw, berr
	}
	return p, raw, nil
}

// EntryDecisionNow asks the proposer and, when agreement is required, the
// checker, and resolves the result through DecideEntry.
//
// A provider failure, an invalid structure, a stale proposal or a disagreement
// all end in a BLOCKED decision. None of them touches exposure management.
func (r *AIRunner) EntryDecisionNow(ctx context.Context, a *Accounting, b Brief) EntryDecision {
	req := b.Context
	if req.RequestID == "" {
		// A brief with no bound context cannot produce a bindable answer. The
		// call is still accounted if it happens, but it can never authorize an
		// entry.
		req = AIRequest{Purpose: PurposeEntryProposal, PromptVersion: PromptVersion,
			RequestedUTC: r.now().UTC(), TTL: *r.cfg.AI.MaxStaleness}
	}
	now := r.now().UTC()

	// AAI-03 (round 4): a proposer answer already validated on an earlier
	// cycle, still waiting on the checker's agreement, is replayed from
	// here instead of asking the proposer again. See pendingAgreement's
	// comment on the struct for why re-asking would lose it.
	if r.pendingAgreement != nil {
		if r.pendingAgreement.Expired(now) {
			// The checker never caught up before the proposer's own
			// original answer ran out. Dropping it here is not a TTL
			// extension -- it is giving up on an answer that is no longer
			// usable, so the next cycle, if due, may ask a fresh one.
			r.pendingAgreement = nil
		} else {
			return r.finishEntryAgreement(ctx, a, b, req, *r.pendingAgreement)
		}
	}

	proposerReq := req
	proposerReq.Purpose = PurposeEntryProposal
	// The CADENCE IS ENFORCED HERE, before any NEW call is made. In r1 Due()
	// was advisory: EntryDecisionNow stamped lastAsked and called the
	// provider regardless, so two decisions in the same instant made two
	// paid calls under a 15-minute cadence. A cadence that the calling path
	// can skip is not a cadence.
	//
	// AAI-03: that gate must not ALSO block picking up an async answer that
	// already arrived, still fresh, for this exact proposal -- consuming it
	// opens no new question, so it owes the cadence nothing. See the
	// matching comment in ManageDecisionNow. Round 3 additionally fixes the
	// ACTUAL caller: runtime.go used to return NO_ENTRY on !Due() before this
	// function (and its asyncReady bypass) was ever reached, which made this
	// bypass unreachable from the real Step() path; that outer gate is
	// removed in runtime.go so this is the only cadence gate on entry.
	asyncHit := asyncReady(r.proposer, proposerReq, now)
	if !r.Due() && !asyncHit {
		return EntryDecision{Action: ActionNoTrade, Blocked: true, NotDue: true,
			BlockedReason: fmt.Sprintf(
				"the proposal cadence %s has not elapsed since the last request at %s, so no provider "+
					"call is made", r.cfg.AI.ProposalInterval, r.lastAsked.Format(time.RFC3339))}
	}
	// AAI-02 (round 3): validate against the ORIGINAL request the ready
	// answer actually answered, never this call's live proposerReq -- see
	// the matching comment and asyncOriginalRequest in ManageDecisionNow /
	// async_adapter.go.
	if asyncHit {
		proposerReq = asyncOriginalRequest(r.proposer, proposerReq, now)
	}
	r.lastAsked = r.now().UTC()
	if bl := r.BudgetBlockers(*a); len(bl) > 0 {
		return EntryDecision{Action: ActionNoTrade, Blocked: true, BlockedReason: bl[0]}
	}
	p, err := r.askEntry(ctx, a, r.proposer, proposerReq, b)
	if err != nil {
		return EntryDecision{Action: ActionNoTrade, Blocked: true,
			BlockedReason: fmt.Sprintf("the proposer %s produced no usable proposal: %v", r.proposer.Name(), err)}
	}
	if !*r.cfg.AI.Entry.RequireAgreement {
		return DecideEntry(r.cfg, &p, nil, r.now().UTC())
	}
	return r.finishEntryAgreement(ctx, a, b, req, p)
}

// finishEntryAgreement asks the checker for the SAME question the proposer
// (p) already answered, never the proposer again. If the checker has not
// answered yet, p is held as r.pendingAgreement so the next cycle polls only
// the checker; if the checker answers, the two are combined through the same
// DecideEntry every other path uses, which applies its own staleness/expiry
// check to p exactly as it would to a freshly asked proposal.
func (r *AIRunner) finishEntryAgreement(ctx context.Context, a *Accounting, b Brief, req AIRequest,
	p EntryProposal) EntryDecision {
	checkerReq := req
	checkerReq.Purpose = PurposeEntryCheck
	checkerReq.RequestID += "-check"
	if asyncReady(r.checker, checkerReq, r.now().UTC()) {
		checkerReq = asyncOriginalRequest(r.checker, checkerReq, r.now().UTC())
	}
	c, cerr := r.askEntry(ctx, a, r.checker, checkerReq, b)
	if cerr != nil {
		r.pendingAgreement = &p
		return EntryDecision{Action: ActionNoTrade, Blocked: true,
			BlockedReason: fmt.Sprintf("the checker %s produced no usable proposal: %v", r.checker.Name(), cerr)}
	}
	r.pendingAgreement = nil
	return DecideEntry(r.cfg, &p, &c, r.now().UTC())
}
