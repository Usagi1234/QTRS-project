package mvp

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"qtrs/internal/demo"
	"qtrs/internal/market"
	"strconv"
	"strings"
	"time"
)

const approvedManifest = "3afb35ed2491efbc377421ec9a053d67beecc0fe4bddf842c954baba841319be"

// ExtScopeS04Only is the ONE restricted scope the Owner approved for a single
// attended book (ask_ui 2843d78d-8a46-4798-aab8-8c4e5c802cd2, approve_s04):
// S0–S4 with the N3 recovery launch, S5–S7 deferred for the WHOLE book and no
// tunnel, registrar, external ingress or paid provider effect of any kind.
//
// The scope is a field of the receipt, whose SHA256 IS the package approval
// identity, so it is immutable for the life of the book and cannot be widened
// by a restart, a second handle or a later edit. There is no separate approval
// object, flag or environment override: an unknown, partial or mixed value is
// refused rather than interpreted.
const ExtScopeS04Only = "S04_ONLY"

// extS04Steps are the only operator steps a restricted book binds. Discord
// registration, the endpoint mutation and anything that needs ingress are NOT
// in it, and each is additionally refused at its own entry point.
var extS04Steps = map[string]bool{"inventory": true, "diagnose": true, "books": true,
	"install-0005": true, "install-0006": true, "no-send": true, "n2-observe": true,
	"advance": true, "serve": true}

// extS04LaunchHeadroom is the DECLARED startup and close-out headroom the
// single N3 launch of a restricted book must still have before the T+120m
// bound: the launch may not begin inside it, so the stage finishes by the
// bound instead of starting a moment before it and claiming it could.
const extS04LaunchHeadroom = 15 * time.Minute

var approvedTarget = RecordingTarget{"ep-ancient-dust-bi5ic6mz.c-5.ap-southeast-1.aws.neon.tech", "neondb", "neondb_owner", 5432}

// RunGuard is the private, non-secret launch receipt. Its SHA256 is supplied
// independently by the attending operator. It is never a service configuration.
type RunGuard struct {
	FundingSource, FundingDependencies, FundingEgress                                                        string
	FundingAcceptance                                                                                        string
	Plan, Book, Binary, Policy, Bindings, Review, FXProof, AccountRef, TunnelProof, Origin, PreviousEndpoint string
	// Scope is empty for the original full scope or exactly ExtScopeS04Only.
	// ParentHelper is the absolute path of the attended parent script, required
	// ONLY in the restricted scope, where there is no tunnel binding to carry
	// it. It is verified against the same parentPin either way.
	Scope, ParentHelper string

	Start, Until, TunnelExpiry time.Time
	Weights                    map[string]WeightProof
	Providers                  map[string]ProviderProof
}
type Evidence struct {
	Digest        string
	AsOf, Expires time.Time
}
type WeightProof struct {
	Evidence
	Upper, Minute, Total int64
}
type ProviderProof struct {
	// Counts are independent local tokenizer results keyed by SHA256 of the
	// final serialized request including tier and model. Never guess from bytes.
	InputTokens map[string]int
	Contract    string
	counter     *localBPE
	Evidence
	Model, Tokenizer, Vocabulary, Entitlement string
	Framing, MaxOutput                        int
	NanoUSDPerToken                           int64
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func pin(s string) bool         { return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == "" }
func (e Evidence) fresh(now time.Time) bool {
	return pin(e.Digest) && !e.AsOf.IsZero() && !now.Before(e.AsOf) && now.Before(e.Expires)
}

// restricted reports whether this receipt binds the S04_ONLY scope.
func (g *RunGuard) restricted() bool { return g != nil && g.Scope == ExtScopeS04Only }

// scopeBound is the ONE scope predicate of the receipt. The default (absent)
// scope keeps every original check and carries no restricted field; the
// restricted scope must carry NO tunnel, ingress or provider evidence at all —
// an empty value is required, not merely tolerated — and must pin the attended
// parent helper itself, because in this scope there is no tunnel binding to
// verify it through. Anything else, including a partial, mixed, unknown or
// edited scope value, is refused.
func (g *RunGuard) scopeBound() bool {
	switch g.Scope {
	case "":
		return g.ParentHelper == ""
	case ExtScopeS04Only:
		return g.Origin == "" && g.PreviousEndpoint == "" && g.TunnelProof == "" && g.TunnelExpiry.IsZero() &&
			len(g.Providers) == 0 && filepath.IsAbs(g.ParentHelper) && verifyFile(g.ParentHelper, parentPin)
	}
	return false
}

// ExtReceiptScope is the LOCAL precheck an operator runs before a book exists.
// It decodes the receipt exactly as BindRun does and returns the bound scope,
// so a book is not created for a scope this binary refuses. It performs no
// network, database or credential access and grants nothing: every step still
// binds the receipt in full.
func ExtReceiptScope(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(raw) > 1<<20 {
		return "", errTrial
	}
	var g RunGuard
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&g) != nil || !json.Valid(raw) || g.Plan != approvedManifest || !g.scopeBound() {
		return "", errTrial
	}
	return g.Scope, nil
}

// extS04Approved is the attended authority of a RESTRICTED book, as the Owner
// authorized it on 2026-12-20: the session is TWO HOURS end to end. The Owner's
// own start command is the anchor; everything — setup, the traded stages, the
// single N3 launch and the OWNED close-out — happens inside the same 120
// minutes, so preparation time can never extend the clock.
//
// extS04Approved is the open authority (T+105m) and extS04Bound is the hard end
// (T+120m). The difference is exactly trialCloseOutGrace, so the close-out runs
// inside declared authority instead of past it, and nothing at all — up to and
// including a reducing order — survives the bound.
const (
	extS04Approved = 105 * time.Minute
	extS04Bound    = 120 * time.Minute
)

// A compile-time assertion that the hard bound is exactly the open authority
// plus the ONE declared close-out grace. If the two ever drift apart the
// conversion below is a negative constant and the package does not build, so
// the grace can never be silently widened into extra trading time.
const _ = uint(0) - uint(extS04Bound-extS04Approved-trialCloseOutGrace)

// window is the ONE authority envelope of the receipt.
//
// The restricted scope carries the two-hour contract and NOTHING else: the
// Owner's own start command is the anchor, so a calendar appointment cannot be
// a condition of it. The Bangkok band and the same-UTC-day check are therefore
// REPLACED here, not deleted elsewhere — the deferred full scope keeps both
// unchanged. What carried their risk basis is kept by the parts that actually
// carry it: the session is attended because the Owner commands its start, and
// the day-scoped ceilings are enforced by the risk day guard and the book,
// which do not reset on a UTC day roll or on a restart, so a session that
// crosses midnight (or a year) is accounted against the day it began in.
func (g *RunGuard) window(now time.Time) bool {
	if !g.Start.IsZero() && g.Start.Nanosecond() == 0 && g.restricted() {
		return g.Until.Equal(g.Start.Add(extS04Approved)) &&
			!now.Before(g.Start) && now.Before(g.Start.Add(extS04Bound))
	}
	end := g.Start.Add(315 * time.Minute)
	local := g.Start.UTC().Add(7 * time.Hour)
	minutes := local.Hour()*60 + local.Minute()
	return !g.Start.IsZero() && g.Start.Nanosecond() == 0 && minutes >= 720 && (minutes < 1305 || minutes == 1305 && local.Second() == 0) && g.Start.UTC().YearDay() == end.UTC().YearDay() &&
		g.Until.Equal(g.Start.Add(5*time.Hour)) && !now.Before(g.Start) && now.Before(end)
}
func verifyFile(path, hash string) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 128<<20 {
		return false
	}
	raw, err := os.ReadFile(path)
	return err == nil && pin(hash) && digest(raw) == hash
}
func (t *ExtTrial) BindRun(path, step, bindings, policy string) error {
	b := t.book
	if path == "" {
		return errTrial
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) > 1<<20 || digest(raw) != b.id {
		return errTrial
	}
	var g RunGuard
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&g) != nil || !json.Valid(raw) || g.Plan != approvedManifest || !g.window(b.now()) || !b.until.Equal(g.Until) || !filepath.IsAbs(g.Book) || g.Book != b.dir || !pin(g.Review) || !pin(g.AccountRef) || !g.scopeBound() || !g.validFundingAcceptance() || !g.launchProof() {
		return errTrial
	}
	// The tunnel pin, its expiry and the ingress origin are the ONLY checks that
	// move behind the scope: a restricted book opens no tunnel, so there is
	// nothing for them to be about. Every other check above and below — target,
	// clock, window, policy, FX, binary, bindings, review, receipt, account,
	// funding acceptance, the whole weight proof loop and the book locks — runs
	// identically in both scopes.
	if g.restricted() {
		if !extS04Steps[step] {
			return errTrial
		}
	} else {
		if !pin(g.TunnelProof) || g.TunnelExpiry.Before(g.Until) {
			return errTrial
		}
		u, err := url.Parse(g.Origin)
		if err != nil || u.Hostname() == "" || g.Origin != "https://"+u.Hostname() {
			return errTrial
		}
	}
	exe, err := os.Executable()
	if err != nil || !verifyFile(exe, g.Binary) || !verifyFile("run/bindings.json", g.Bindings) || bindings != "" && bindings != "run/bindings.json" || policy != "" && policy != "run/ext-r2.yaml" {
		return errTrial
	}
	svc, cycle, err := LoadServiceBindings("run/bindings.json", true)
	if err != nil || svc.Listen != "127.0.0.1:8787" || cycle != 30*time.Second || svc.Recording.DSNEnv != "NEON_DATABASE_URL" ||
		(RecordingTarget{svc.Recording.Host, svc.Recording.Database, svc.Recording.Role, svc.Recording.Port}) != approvedTarget ||
		svc.GPT.Model != "gpt-6.2-sol" || svc.Claude.Model != "claude-sonnet-5-5" || svc.GPT.KeyEnv != "OPENAI_API_KEY" || svc.Claude.KeyEnv != "ANTHROPIC_API_KEY" || svc.GPT.MaxUSDPerToken != .00001 || svc.Claude.MaxUSDPerToken != .00001 {
		return errTrial
	}
	if step == "serve" || step == "install-0005" {
		raw, err := os.ReadFile("run/ext-r2.yaml")
		if err != nil {
			return errTrial
		}
		cfg, err := LoadConfig("run/ext-r2.yaml")
		if err != nil || !guardPolicy(cfg) || b.tag("s1") != strconv.Itoa(*cfg.Account.ExpectedLeverage)+":"+cfg.Account.ExpectedMarginType {
			return errTrial
		}
		fx, ok := cfg.Risk.Capital.OwnerFX()
		data, _ := json.Marshal(fx)
		if !ok || digest(data) != g.FXProof || step == "install-0005" && fx.Validate(24*time.Hour, b.now()) != nil {
			return errTrial
		}
		hash := digest(raw)
		if g.Policy != "S1_BOUND" && g.Policy != hash {
			return errTrial
		}
		if step == "install-0005" {
			if b.mark("policy", hash) != nil {
				return errTrial
			}
		} else if b.tag("policy") != hash {
			return errTrial
		}
	}
	if b.windowLocked() != trialOpen && step != "books" && step != "diagnose" && step != "discord-endpoint" && step != "inventory" {
		return errTrial
	}
	b.guard = &g
	if !b.bindBook(step) {
		return errTrial
	}
	if step == "serve" {
		// S04-I1-01: this is an EARLY refusal only. Every predicate it reads —
		// scope, stage, the restricted N3 cutoff, the stage deadline and the
		// count — is re-decided inside the durable reservation below, because
		// time moves forward and another handle can win the slot between the two
		// (a suspended process, a contended mutex, an O_EXCL replay). A launch
		// refused here, or refused there, consumes no reservation.
		if !b.launchable() || b.launchReserve() != nil {
			return errTrial
		}
		if b.phase == "preflight" || b.phase == "ai" {
			if b.counts["endpoint-verified"] != 1 || !b.now().Before(g.TunnelExpiry) || !g.loadCounters(b.now()) {
				return errTrial
			}
		}
	}
	return nil
}
func guardPolicy(c *Config) bool {
	d, r, a := c.Discord, c.Risk, c.AI
	if c.ConfigVersion != trialVersion || c.Account.Symbol != "XAUUSDT" || d.ApplicationID != "1581404590522245352" || d.GuildID != "830547334122307604" || d.ChannelID != "1581398751715655750" || d.ControlAuthorization != "channel_members" || d.OwnerUserID != "" || r.Capital == nil {
		return false
	}
	p := r.Capital
	fp := r.FlattenPolicy
	return *r.MaxConcurrentPositions == 1 && !*c.Account.ExpectedHedgeMode && *c.Account.RequireCanTradeFlag && a.Entry.Proposer == "gpt" && a.Entry.Checker == "claude" && *c.Feed.ClosedCandlesOnly && *c.Feed.ReconcileInterval == 5*time.Minute && *c.Feed.MaxReconnectBackoff == time.Minute && *c.Feed.MaxMissingBars == 2 && !*c.Feed.RequireOpenInterest && !*c.Feed.RequireFunding && *c.TradingEnabled && *a.ProvidersEnabled && *d.InteractionsEnabled && d.PublicKeyEnvVar == "DISCORD_PUBLIC_KEY" && *d.CommandTimeout == 2*time.Second && *a.MaxStaleness == 5*time.Minute && fp.OnUnprotected == FlattenImmediately && *fp.MaxUnprotectedDuration == 2*time.Minute && *fp.MaxFlattenAttempts == 3 && *fp.FlattenRetryBackoff == 5*time.Second && c.Feed.Timeframe == "15m" && *c.Feed.WarmupBars == 48 && *r.MaxPositionNotionalQuote == 60 && *r.RiskPerTradeQuote == .55 && *r.StopDistanceBps == 100 && *r.TakeProfitBps == 150 && *r.MaxSessionLossQuote == 2.54 && *r.MaxDailyLossQuote == 3.8 && *r.MaxOrdersPerSession == 24 && *r.MaxOrdersPerDay == 60 && *r.MaxSessionDuration == 4*time.Hour && *r.MaxSlippageBps == 10 && *r.MaxSpreadBps == 5 && *r.MaxPublicDemoBasisBps == 25 && *r.MinNotionalBufferQuote == 2 && *r.MaxDataAge == 3*time.Minute &&
		p.CapitalTHB != nil && *p.CapitalTHB == 1000 && *p.CapitalReserveQuote == 6.25 && *p.AllInPerTradeBudgetQuote == 1.60 && *p.AssumedFeeBpsPerSide == 5 && *p.AssumedSlippageBpsPerSide == 10 && *p.FundingCapRateBps == 112.5 && *p.MaxFundingSettlementsPerPosition == 1 && *p.MaxHoldingDuration == 4*time.Hour && *p.CloseoutLead == 15*time.Minute && *p.FXRateValidity == 24*time.Hour && p.FXRateTHBPerUSD != nil &&
		*a.MaxCallsPerDay == 24 && *a.MaxCallsPerSession == 24 && *a.MaxTokensPerDay == 144000 && *a.MaxTokensPerCall == 6000 && *a.MaxCostPerDayUSD == 1.50 && *a.MaxRetriesPerDecision == 0 && *a.ProposalInterval == 15*time.Minute && *a.ProposalTimeout == 20*time.Second && *a.Entry.RequireAgreement
}
func (b *trialBook) record(fn func() (trialEvent, bool)) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.addCheck(fn)
}

// launchable is the WHOLE launch decision: bound scope, stage, the restricted
// N3 cutoff, the stage deadline and the stage prerequisite. It reads the clock
// at the moment it is called and consumes nothing, so it is safe to call both
// as an early refusal and again inside the locked, replayed reservation.
func (b *trialBook) launchable() bool {
	g := b.guard
	if g == nil || b.counts["N2c-ok"] != 1 || b.phase == "setup" || b.phase == "closed" {
		return false
	}
	if g.restricted() {
		// Only the mechanical stages are served, and the recovery stage gets ONE
		// launch — the N3 proof — which must begin with the declared headroom
		// before the T+120m bound of this scope.
		if b.phase != "long" && b.phase != "short" && b.phase != "recovery" {
			return false
		}
		if b.phase == "recovery" && !b.now().Before(g.Start.Add(extS04Bound-extS04LaunchHeadroom)) {
			return false
		}
	}
	return !b.late()
}

// launchReserve takes the durable launch slot for the CURRENT stage. The stage,
// its allowance and the launch decision are all evaluated inside the proposal,
// i.e. under the book lock and after the on-disk catch-up of every replay
// attempt, never from a snapshot taken before the wait.
func (b *trialBook) launchReserve() error {
	return b.record(func() (trialEvent, bool) {
		limit := 1
		if b.phase == "recovery" && !b.guard.restricted() {
			limit = 2
		}
		k := "serve-" + b.phase
		return trialEvent{Kind: k}, b.launchable() && b.counts[k] < limit && b.windowLocked() == trialOpen
	})
}
func (b *trialBook) once(k string, limit int) error {
	return b.record(func() (trialEvent, bool) {
		return trialEvent{Kind: k}, b.counts[k] < limit && b.windowLocked() == trialOpen
	})
}
func (b *trialBook) frame(n int64) error {
	return b.record(func() (trialEvent, bool) {
		return trialEvent{Kind: "ws-frame", Number: n}, n >= 0 && n <= maxWSFrameBytes && b.frames < 100000 && b.frameBytes+n <= 128<<20 && b.windowLocked() == trialOpen
	})
}
func (b *trialBook) guardAdmission() bool {
	c := b.counts
	return b.fundingReadyLocked() && !b.late() && c["rate-halt"] == 0 && !b.wsInvalid && c["ws"] < 7 && c["protocol"] < 57 && c["discord"] < 96 && b.guard.window(b.now()) &&
		(b.phase != "ai" || b.now().Before(b.aiEnd.Add(-15*time.Minute)) && b.now().Before(b.guard.TunnelExpiry))
}
func (b *trialBook) registrar(method string, restore bool) error {
	// A restricted book changes no shared Discord object, so it has nothing to
	// restore either: registration is refused in both directions.
	if b.guard.restricted() {
		return errTrial
	}
	return b.record(func() (trialEvent, bool) {
		if !restore && (b.inFlight() || b.counts["rate-halt"] > 0) || !b.allowedLocked("discord", restore) || !restore && (!b.now().Before(b.guard.Start.Add(145*time.Minute)) || b.phase != "recovery" || b.now().Before(b.guard.Start.Add(135*time.Minute)) || !b.now().Before(b.guard.TunnelExpiry)) {
			return trialEvent{}, false
		}
		k := "registrar-" + method
		n := b.counts[k]
		ok := method == "GET" || method == "POST" && n < 4 || method == "PATCH" && n < 2 && b.counts["commands-verified"] == 1
		limit := 13
		if restore {
			limit = 16
		}
		return trialEvent{Kind: k}, ok && b.counts["registrar"] < limit && (restore || b.counts["discord"] < 96)
	})
}
func safeTransport() *http.Transport {
	return &http.Transport{DisableKeepAlives: true, ForceAttemptHTTP2: false, TLSHandshakeTimeout: 10 * time.Second}
}
func (b *trialBook) bindDemo(c *demo.Client) {
	c.SetTrialTransport(rateTransport{safeTransport(), b, demo.DemoHost}, nil)
}
func (b *trialBook) bindPublic(c *market.PublicClient) {
	c.MaxRetries = 0
	c.SetTrialTransport(rateTransport{safeTransport(), b, market.PublicHost}, nil)
}
func (b *trialBook) weight(host, method, path string, q url.Values) error {
	return b.charge(host, method, path, q, false)
}
func (b *trialBook) charge(host, method, path string, q url.Values, dispatch bool) error {
	public := host == market.PublicHost
	unknown := path == demo.PathFundingRate && b.guard.FundingAcceptance == fundingAcceptance
	funding := path == demo.PathFundingRate || path == demo.PathFundingInfo
	if funding && (!dispatch || !fundingScope(host, method, path, q, b.guard)) {
		return errTrial
	}
	if !public && host != demo.DemoHost {
		return errTrial
	}
	symbol := q.Get("symbol")
	if symbol != "" && symbol != "XAUUSDT" {
		return errTrial
	}
	scope := "all"
	if symbol != "" {
		scope = symbol
	}
	limit := q.Get("limit")
	if limit != "" {
		v, e := strconv.Atoi(limit)
		if e != nil || v <= 0 || public && v > 500 {
			return errTrial
		}
	}
	key := host + " " + method + " " + path + " " + scope + " " + limit
	proof, ok := b.guard.Weights[strings.TrimSpace(key)]
	if !unknown && (!ok || proof.Upper < 1 || proof.Upper > 1200 || proof.Minute <= 0 || proof.Total <= 0) {
		return errTrial
	}
	if symbol == "" && (path == demo.PathOpenOrders || path == demo.PathOpenAlgoOrders) && proof.Upper < 40 {
		return errTrial
	}
	mutation := method != "GET"
	safety := !public && (method == "DELETE" || q.Get("reduceOnly") == "true" && q.Get("type") != "TAKE_PROFIT_MARKET")
	clockFault := false
	err := b.record(func() (trialEvent, bool) {
		now := b.now()
		if b.inFlight() {
			return trialEvent{}, false
		}
		if dispatch && !b.clockOK(now) {
			clockFault = true
			return trialEvent{Kind: "rate-halt", ID: "invalid clock", Side: host, Number: now.UnixNano()}, true
		}
		closeRead := !public && !mutation && (b.phase == "recovery" || b.phase == "closed" || b.active || b.windowLocked() == trialClosingOut)
		safe := safety || closeRead && !funding
		if dispatch && method == "POST" && q.Get("reduceOnly") != "true" && !b.fundingReadyLocked() {
			return trialEvent{}, false
		}
		if b.counts["rate-halt"] != 0 || (!unknown && !proof.fresh(now)) || b.inFlight() || funding && (b.slots(now) >= 10 || b.windowLocked() != trialOpen) || unknown && !b.baseline(host, now) || !b.guard.window(now) || !b.allowedLocked("demo", safe) {
			return trialEvent{}, false
		}
		var total, minute, combined, perKey, perMin, ten, sixty int64
		for _, e := range b.history {
			if e.Kind != "weight" && e.Kind != "dispatch" && e.Kind != "observed" {
				continue
			}
			age := now.Sub(time.Unix(0, e.Number))
			if age < 0 {
				return trialEvent{}, false
			}
			v, _ := strconv.ParseInt(e.Qty, 10, 64)
			same := e.Side == host
			if same {
				total += v
			}
			if e.ID == key {
				perKey += v
			}
			if age <= time.Minute {
				combined += v
				if same {
					minute += v
				}
				if e.ID == key {
					perMin += v
				}
				if e.Kind != "observed" && e.Algo {
					sixty++
					if age <= 10*time.Second {
						ten++
					}
				}
			}
		}
		tm, mm, cm, om := int64(160000), int64(900), int64(1200), int64(14)
		if public {
			tm, mm = 27000, 540
		}
		if safe {
			tm, mm, cm, om = 180000, 1200, 1500, 20
		}
		if unknown {
			return trialEvent{Kind: "funding-unknown", Number: now.UnixNano(), Side: host, ID: key, Qty: "UNKNOWN"}, total < tm && minute < mm && combined < cm
		}
		kind := "weight"
		if dispatch {
			kind = "dispatch"
		}
		w := proof.Upper
		return trialEvent{Kind: kind, Number: now.UnixNano(), Qty: strconv.FormatInt(w, 10), Side: host, ID: key, Algo: mutation}, total+w <= tm && minute+w <= mm && combined+w <= cm && perKey+w <= proof.Total && perMin+w <= proof.Minute && (!mutation || ten < om && sixty < 60)
	})
	if clockFault {
		return errTrial
	}
	return err
}

func (p ProviderProof) ready(at time.Time, model string) bool {
	return p.Model == model && p.fresh(at) && pin(p.Tokenizer) && pin(p.Vocabulary) && pin(p.Entitlement) && p.Framing > 0 && p.Framing < 4800 && p.MaxOutput == 1200 && p.NanoUSDPerToken > 0 && p.NanoUSDPerToken <= 10000

}

// Preserve the original ACK even when accounting detects contention.
// A quota conflict retires the package rather than probing or retrying.
type rateTransport struct {
	base http.RoundTripper
	book *trialBook
	host string
}

func (g *RunGuard) requestBound(at time.Time, k, model string, body []byte) bool {
	p := g.Providers[k]
	n := p.InputTokens[digest(body)]
	return !g.restricted() && len(body) > 0 && len(body) <= 4200 && g.window(at) && at.Before(g.TunnelExpiry) && p.ready(at, model) && n > 0 && n <= 4800-p.Framing
}

// RestrictedScope reports whether the bound receipt is the S04_ONLY scope. It
// is read AFTER BindRun, so the operator surface answers from the receipt the
// book actually bound and never from a flag.
func (t *ExtTrial) RestrictedScope() bool {
	return t != nil && t.book != nil && t.book.guard.restricted()
}

// RestrictedInteractions is the interaction handler of a restricted book: a
// FIXED refusal, decided before any dispatch, so a signed, in-scope, perfectly
// formed local request reaches no controller, no command and no venue. The
// listener, the public key requirement and the policy are unchanged; only the
// handler selection differs, and there is no path that reinstates the real
// receiver on a restart or a second handle.
//
// The refusal stays bounded by the SAME persistent protocol allowance the
// receiver uses for bodies it cannot bill to the Discord family: once it is
// spent the endpoint answers with a bare status, because an HTTP server cannot
// promise to stop answering at all.
func (t *ExtTrial) RestrictedInteractions() (http.Handler, error) {
	if t == nil || t.book == nil || !t.book.guard.restricted() {
		return nil, errTrial
	}
	b := t.book
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, io.LimitReader(req.Body, maxInteractionBodyBytes+1))
		status := http.StatusForbidden
		if req.Method != http.MethodPost {
			status = http.StatusMethodNotAllowed
		}
		body := b.reserve("protocol") == nil || b.reserveSafety("protocol") == nil
		if !body {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "EXT-001 "+ExtScopeS04Only+": external interactions are deferred for this package; nothing was dispatched\n")
	}), nil
}
