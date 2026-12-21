package mvp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qtrs/internal/demo"
	"qtrs/internal/market"
)

// RecordingTarget must come from an independently approved binding, never
// from the DSN being checked. No provisioning, fallback or schema application.
type RecordingTarget struct {
	Host, Database, Role string
	Port                 uint16
}

func (t RecordingTarget) connection(dsn string) (*pgx.ConnConfig, error) {
	c, err := pgx.ParseConfig(dsn)
	if err != nil || !strings.HasSuffix(t.Host, ".neon.tech") || strings.Contains(t.Host, "-pooler.") || t.Database == "" || t.Role == "" || t.Port == 0 || c.Host != t.Host || c.Database != t.Database || c.Port != t.Port || c.User != t.Role || len(c.Fallbacks) != 0 || c.TLSConfig == nil || c.TLSConfig.InsecureSkipVerify || c.TLSConfig.ServerName != t.Host {
		return nil, ErrRepositoryTarget
	}
	// The time zone is set explicitly after connecting (see Connect); the
	// startup parameter is kept only as a first attempt, never as the proof.
	c.RuntimeParams = map[string]string{"timezone": "UTC", "search_path": "public", "statement_timeout": "5000"}
	c.ConnectTimeout = 5 * time.Second
	return c, nil
}

// Connect opens the pinned recording target and proves it is the reviewed
// target contract BEFORE returning (R2-F):
//
//  1. TLS is proven CLIENT-SIDE: the transport is a completed TLS handshake
//     with a verified certificate chain for exactly the pinned host
//     (sslmode=verify-full, no fallback). r2 required the BACKEND's
//     pg_stat_ssl.ssl, which a TLS-terminating proxy can report false while the
//     client's own verify-full identity check holds; that column is not used.
//  2. The session time zone is set EXPLICITLY with SET TIME ZONE 'UTC' and
//     read back, the mechanism previously accepted, rather than relying on a
//     startup parameter that was observed not to take effect.
//  3. database, role and schema are read back and must match the binding.
//
// Nothing here has been exercised against the real target in this task.
func (t RecordingTarget) Connect(ctx context.Context, dsn string) (*pgx.Conn, error) {
	return t.connectTrial(ctx, dsn, nil)
}

// trialConnectRoundTrips is what opening ONE verified recording connection
// costs on the wire before any counted store exists: the startup exchange, the
// SET TIME ZONE, and the identity read-back below. Every one of them is a round
// trip to the database, so a package that declares a statement ceiling must
// charge them (EXT-R3-03).
const trialConnectRoundTrips = 3

// ConnectCounted opens the verified connection with its bootstrap round trips
// RESERVED IN THE BOOK FIRST. It is how every connection the package opens is
// obtained — the service's recording connection, the installer's, the
// observer's and each reconnect — so no round trip of this package reaches the
// transport uncounted.
func (t RecordingTarget) ConnectCounted(ctx context.Context, dsn string, book *ExtTrial) (*pgx.Conn, error) {
	var b *trialBook
	if book != nil {
		b = book.book
	}
	return t.connectCounted(ctx, dsn, b, nil)
}

func (t RecordingTarget) connectCounted(ctx context.Context, dsn string, b *trialBook,
	loss *trialLoss) (*pgx.Conn, error) {
	if b != nil {
		// Reserved BEFORE the dial, so a refused connection, a timeout and an
		// unknown outcome all consume capacity. The SQL family is close-out
		// work: a close-out that cannot reconnect cannot read back the state it
		// must prove, and nothing a connection alone does can open exposure.
		if b.guard != nil {
			if t != approvedTarget || b.record(func() (trialEvent, bool) {
				return trialEvent{Kind: "connection"}, b.counts["connection"] < 32 && b.allowedLocked("sql", true)
			}) != nil {
				return nil, errTrial
			}
		}
		if err := b.reserveN("sql", trialConnectRoundTrips, true); err != nil {
			return nil, err
		}
	}
	return t.connectTrial(ctx, dsn, loss)
}
func (t RecordingTarget) connectTrial(ctx context.Context, dsn string, loss *trialLoss) (*pgx.Conn, error) {
	c, err := t.connection(dsn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if loss != nil {
		loss.install(c)
	}
	conn, err := pgx.ConnectConfig(ctx, c)
	if err != nil {
		return nil, ErrRepositoryTarget
	}
	fail := func() (*pgx.Conn, error) {
		_ = conn.Close(context.WithoutCancel(ctx))
		return nil, ErrRepositoryTarget
	}
	tc, isTLS := conn.PgConn().Conn().(*tls.Conn)
	if !isTLS || verifyClientTLS(tc.ConnectionState(), t.Host) != nil {
		return fail()
	}
	if _, err = conn.Exec(ctx, `SET TIME ZONE 'UTC'`); err != nil {
		return fail()
	}
	var ok bool
	err = conn.QueryRow(ctx, `SELECT current_database()::text=$1 AND current_user::text=$2 AND current_setting('TimeZone')='UTC' AND current_schema()='public'`, t.Database, t.Role).Scan(&ok)
	if err != nil || !ok {
		return fail()
	}
	return conn, nil
}

// verifyClientTLS is the client-side TLS proof, separated so it is tested
// offline.
func verifyClientTLS(st tls.ConnectionState, host string) error {
	switch {
	case !st.HandshakeComplete:
		return errors.New("the TLS handshake is not complete")
	case len(st.VerifiedChains) == 0:
		return errors.New("the server certificate chain was not verified")
	case host == "" || st.ServerName != host:
		return errors.New("the TLS server name is not the pinned host")
	case st.Version < tls.VersionTLS12:
		return errors.New("the TLS version is below 1.2")
	}
	return nil
}

// DemoProcess binds the ports to one event loop. No listener, database dial,
// credential load or network call occurs during construction.
type DemoProcess struct {
	aux          *PublicBars
	Runtime      *Runtime
	Interactions http.Handler
	Stream       StreamDialer
	client       *demo.Client
	venue        *DemoVenue
	receiver     *InteractionReceiver
	funding      interface {
		FundingScheduleRead(context.Context, time.Time, time.Duration) FundingSchedule
	}
	// started records that the one-time startup has already run, so an
	// authorized control decision taken after it is not reset by a second
	// Prepare inside Run (EXT-R3-01).
	started bool
}
type ModelBinding struct {
	Model, KeyEnv  string
	MaxUSDPerToken float64
}

func ComposeDemo(cfg *Config, client *demo.Client, store *PGStore, gpt, claude ModelBinding) (*DemoProcess, error) {
	return composeBound(cfg, client, store, gpt, claude, nil)
}
func composeBound(cfg *Config, client *demo.Client, store *PGStore, gpt, claude ModelBinding, book *trialBook) (*DemoProcess, error) {
	if cfg == nil || (cfg.ConfigVersion == trialVersion) != (book != nil) || client == nil || store == nil || cfg.Validate() != nil {
		return nil, ErrConfigInvalid
	}
	if store.db == nil || cfg.Discord.ApplicationID == "" || cfg.Discord.GuildID == "" || !*cfg.TradingEnabled || !*cfg.AI.ProvidersEnabled || !*cfg.Account.RequireCanTradeFlag || *cfg.Account.ExpectedHedgeMode {
		return nil, errors.New("demo composition disabled or unsupported policy")
	}
	if client.IsLoopback() || !store.Durable() {
		return nil, errors.New("demo composition refuses a loopback-bound client or a non-durable store")
	}
	if book != nil {
		db, ok := unwrapConn(store.db).(*trialSQL)
		if !ok || db.book != book || db.failAudit || !*cfg.Discord.InteractionsEnabled || *cfg.AI.MaxTokensPerCall != 6000 || *cfg.AI.MaxRetriesPerDecision != 0 || cfg.Risk.FlattenPolicy.OnUnprotected != FlattenImmediately || *cfg.Risk.MaxPositionNotionalQuote > 75 || *cfg.Account.ExpectedLeverage < 3 || *cfg.Account.ExpectedLeverage > 20 {
			return nil, errTrial
		}
	}
	activation := demo.LoadActivation(*cfg.TradingEnabled)
	if err := activation.Allows(); err != nil {
		return nil, err
	}
	reg := Registry{}
	for name, b := range map[string]ModelBinding{AdapterGPT: gpt, AdapterClaude: claude} {
		kind := ProviderOpenAI
		if name == AdapterClaude {
			kind = ProviderAnthropic
		}
		if b.MaxUSDPerToken <= 0 || isNaNOrInf(b.MaxUSDPerToken) {
			return nil, ErrConfigInvalid
		}
		p, err := NewHTTPProvider(name, kind, b.Model, b.KeyEnv, true, *cfg.AI.ProposalTimeout)
		if err != nil {
			return nil, err
		}
		p.MaxUSDPerToken = b.MaxUSDPerToken
		reg[name] = p
	}
	dial, err := NewKlineStreamDialer(cfg.Account.Symbol, cfg.Feed.Timeframe, *cfg.Feed.ReconcileInterval)
	if err != nil {
		return nil, err
	}
	return composeDemo(cfg, demoDeps{
		trial: book, client: client, activation: activation, recorder: store, registry: reg,
		dial: dial, publicSource: func() (PublicMarketSource, error) { return market.NewPublicClient(), nil },
		now: time.Now,
	})
}

// demoDeps are the injected boundary of the ONE Demo assembly (R3-06). The
// production path supplies the pinned Demo and public hosts, the HTTP model
// providers, the verified store, the WebSocket dialer and the wall clock; the
// loopback path supplies synthetic loopback transports for exactly these and
// nothing else. Everything between them — order client, venue adapter,
// quotes, bars, runtime, receiver and process loop — is the same code.
type demoDeps struct {
	trial        *trialBook
	client       *demo.Client
	activation   demo.Activation
	recorder     Recorder
	registry     Registry
	dial         StreamDialer
	publicSource func() (PublicMarketSource, error)
	now          func() time.Time
	sleep        func(context.Context, time.Duration) error
}

func composeDemo(cfg *Config, d demoDeps) (*DemoProcess, error) {
	if d.client == nil || d.recorder == nil || d.registry == nil || d.dial == nil || d.publicSource == nil || d.now == nil {
		return nil, ErrConfigInvalid
	}
	now := func() time.Time { return d.now().UTC() }
	symbol := cfg.Account.Symbol
	orders, err := demo.NewOrderClient(d.client, symbol, d.activation)
	if err != nil {
		return nil, err
	}
	if err = orders.Activation().Allows(); err != nil {
		return nil, err
	}
	venue, err := NewDemoVenue(d.client, orders, symbol)
	if err != nil {
		return nil, err
	}
	source := func() (*PublicBars, error) {
		src, serr := d.publicSource()
		if serr != nil {
			return nil, serr
		}
		if d.trial != nil {
			pub, ok := src.(*market.PublicClient)
			if !ok {
				return nil, errTrial
			}
			pub.MaxRetries = 0
			if d.trial.guard != nil {
				d.trial.bindPublic(pub)
			}
			pub.OnAttempt = func(path string, limit, attempt int, retry bool) error {
				if retry || attempt != 0 || limit > 500 {
					return errTrial
				}
				return d.trial.reserve("public")
			}
		}
		return NewPublicBars(src, symbol, cfg.Feed.Timeframe, now)
	}
	bars, err := source()
	if err != nil {
		return nil, err
	}
	quotes, err := NewDemoQuotes(d.client, symbol, now)
	if err != nil {
		return nil, err
	}
	markSource, err := source()
	if err != nil {
		return nil, err
	}
	quotes.MarkPrice = func(ctx context.Context) MarketObservation {
		at := now()
		m := markSource.markPrice(ctx, at)
		if age := at.Sub(m.AsOfUTC); age < 0 || age > *cfg.Risk.MaxDataAge {
			return MissingObservation("mark outside age bound")
		}
		return m
	}
	aux, err := source()
	if err != nil {
		return nil, err
	}

	rt, err := NewRuntime(RuntimeOptions{Config: cfg, REST: bars, Observe: aux.Observations, Registry: d.registry,
		Venue: venue, Recorder: d.recorder, Quotes: quotes, Now: now, Sleep: d.sleep})
	if err != nil {
		return nil, err
	}
	handler, err := NewInteractionReceiver(cfg, rt.ctl, now)
	if err != nil {
		return nil, err
	}
	proc := &DemoProcess{aux: aux, Runtime: rt, Interactions: handler, Stream: d.dial, client: d.client, venue: venue, receiver: handler}
	proc.funding = executionFunding{proc}
	if d.trial != nil {
		if err = d.trial.bind(proc); err != nil {
			return nil, err
		}
	}
	rt.ctl.startInventory = func(ctx context.Context) error {
		if rt.identityBlocked {
			return ErrConfigInvalid
		}
		inv, err := ReadAccountInventory(ctx, d.client)
		if err != nil || !inv.ReadOK {
			return errors.New("account inventory incomplete")
		}
		if inv.ForeignExposureFound {
			return errors.New("foreign exposure or orders: new session blocked")
		}
		return nil
	}
	rt.refresh = proc.prerequisites
	rt.capital = proc.capitalInputs
	rt.schedule = proc.funding.FundingScheduleRead
	return proc, nil
}

// capitalInputs reads the affordability inputs of ONE admission.
//
// Everything here is a READ: the account balance, the symbol's effective
// leverage, the account-wide inventory and Demo funding terms. Nothing
// is set, cancelled or placed. Each input is either evidenced or the admission
// is refused — there is no assumed balance, no assumed leverage and no assumed
// settlement schedule.
//
// The FX rate is the ONE declared exception: this package adds no FX provider,
// so the rate is Owner-supplied in the policy, carried as OWNER_SUPPLIED, and
// validated against its validity window at every admission. A configuration
// with no rate admits nothing and says so.
func (p *DemoProcess) capitalInputs(ctx context.Context) (AdmissionCapital, error) {
	var out AdmissionCapital
	cfg := p.Runtime.cfg
	if cfg == nil || cfg.Risk == nil || cfg.Risk.Capital == nil {
		return out, fmt.Errorf("%w: the capital policy is missing, so nothing can be sized", ErrConfigInvalid)
	}
	pol := cfg.Risk.Capital
	fx, ok := pol.OwnerFX()
	if !ok {
		return out, errors.New(
			"mvp: no Owner-supplied THB/USD rate is configured, and this package adds no FX provider, so " +
				"no entry is admitted until a fresh rate with its timestamp and source is supplied")
	}
	out.FX = fx

	// A pending or ambiguous slot is NOT sized over. Whether the venue already
	// reflects a pending order's margin has to be read, not assumed, and no
	// such read is authorized here, so the honest answer is to admit nothing
	// while anything is unresolved.
	if exp := p.Runtime.Engine().Exposure(); exp.State != SlotFree || exp.PendingBaseQty > 0 {
		return out, fmt.Errorf(
			"mvp: the position slot is %s with %.8f pending, so no new entry is admitted; whether the "+
				"venue reflects a pending order's margin is not read by this package and is never assumed",
			exp.State, exp.PendingBaseQty)
	}
	reflected := false
	out.Reserved = ReservedExposure{PendingMarginReflected: &reflected}

	started := p.Runtime.now().UTC()
	age := *cfg.Risk.MaxDataAge
	readCtx, cancel := context.WithTimeout(ctx, readBudget(age))
	defer cancel()
	a, err := p.client.Account(readCtx)
	if err != nil {
		return out, err
	}
	// Successful local fetch completion, never the exchange account-event timestamp.
	out.ReadAtUTC = p.Runtime.now().UTC()
	if readCtx.Err() != nil || !validReceipt(started, out.ReadAtUTC, p.Runtime.now().UTC(), age) {
		return out, ErrAccountReadUnusable
	}
	avail, err := strconv.ParseFloat(strings.TrimSpace(a.AvailableBalance), 64)
	if err != nil || isNaNOrInf(avail) {
		return out, fmt.Errorf("%w: the available balance %q is not a number", ErrAccountReadUnusable,
			a.AvailableBalance)
	}
	out.AvailableMarginQuote = &avail
	settings, err := p.client.SymbolConfig(ctx, cfg.Account.Symbol)
	if err != nil {
		return out, err
	}
	if b := p.Runtime.ctl.trial; b != nil && b.guard != nil {
		if settings.Leverage != *cfg.Account.ExpectedLeverage {
			return out, errTrial
		}
		fee, err := observedFee(ctx, p.client)
		if err != nil {
			return out, err
		}
		out.Costs.FeeBpsPerSide = &fee
	}
	out.LeverageVerified = settings.Leverage

	inv, ierr := ReadAccountInventory(ctx, p.client)
	out.InventoryReadOK = inv.ReadOK
	out.ForeignExposureFound = inv.ForeignExposureFound
	if inv.ActivePositionBaseQty > 0 || inv.ActiveStandardOrders+inv.ActiveConditionalOrders > 0 {
		return out, errors.New("mvp: nonempty XAU inventory at flat admission")
	}
	if ierr != nil {
		return out, ierr
	}

	// The funding schedule is projected over the window a NEW position could
	// plan to hold for, so the settlement-count predicate is tested against
	// the whole planned window and not only against the next few hours.
	if p.funding != nil {
		out.Funding = p.funding.FundingScheduleRead(ctx, p.Runtime.now().UTC(), *pol.MaxHoldingDuration)
	}
	now := p.Runtime.now().UTC()
	if !validReceipt(started, out.ReadAtUTC, now, age) {
		return out, ErrAccountReadUnusable
	}
	if out.Funding.Plane != "DEMO" || out.Funding.Symbol != cfg.Account.Symbol || !validReceipt(out.Funding.ReceiptUTC, out.Funding.ReceiptUTC, now, age) {
		out.Funding = FundingSchedule{}
	}
	// The new episode has no elapsed settlements only after the flat checks above.
	out.Funding.SettledEvidenceKnown = out.Funding.ReadOK
	return out, nil
}

func (p *DemoProcess) prerequisites(ctx context.Context) Prerequisites {
	c := p.client
	symbol := p.Runtime.cfg.Account.Symbol
	var out Prerequisites
	inv, err := ReadAccountInventory(ctx, c)
	if err != nil || !inv.ReadOK || inv.ForeignExposureFound {
		return out
	}
	a, err := c.Account(ctx)
	if err != nil {
		return out
	}
	out.CanTrade, out.CanTradeReported = a.CanTrade, a.CapabilityReported
	m, err := c.PositionMode(ctx)
	if err != nil {
		return out
	}
	out.HedgeModeReported, out.HedgeModeVerified = m.DualSideReported, m.DualSidePosition
	out.MarginModeReported = m.MultiAssetsReported && !m.MultiAssetsMargin
	f, err := c.ExchangeFilters(ctx, symbol)
	if err != nil {
		return out
	}
	out.SymbolTradable = f.Symbol == symbol && f.Status == "TRADING" &&
		f.ContractType == string(market.ActiveContractType())
	settings, err := c.SymbolConfig(ctx, symbol)
	if err != nil {
		return out
	}
	out.LeverageVerified = settings.Leverage
	out.MarginTypeVerified = strings.ToUpper(settings.MarginType)
	if out.MarginTypeVerified == "CROSS" {
		out.MarginTypeVerified = "CROSSED"
	}
	return out
}

// Startup performs the start-of-process work ONCE: the clock sync, the
// recovery restore and the exchange reconciliation, leaving control STOPPED.
//
// It is separate from the loop because an authorized control decision must be
// able to happen AFTER the startup that resets control, not before it
// (EXT-R3-01). It is idempotent: the second call is a no-op, so a caller that
// prepared the process explicitly does not get a second restore inside Run,
// and a caller that did not still gets the full startup there.
//
// The barrier is unchanged: startup ALWAYS ends STOPPED. Nothing here resumes
// trading, and a restart that performs only this startup stays stopped.
func (p *DemoProcess) Startup(ctx context.Context) error {
	if p == nil || p.Runtime == nil {
		return ErrConfigInvalid
	}
	// r5 (R4-01): bind the service admission signal before any startup I/O,
	// so a /start handled while the clock sync or Prepare runs after the
	// shutdown signal is already refused.
	p.Runtime.ctl.bindAdmission(ctx)
	if p.started {
		return nil
	}
	if _, _, err := p.client.SyncClock(ctx); err != nil {
		return err
	}
	p.started = true
	r := p.Runtime
	if err := r.Prepare(ctx, Prerequisites{}, Health{AIAvailable: true, DatabaseAvailable: true}); err != nil {
		r.eng.Stop()
		r.eng.auditFailure("startup")
	}
	return nil
}

func (p *DemoProcess) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return ErrConfigInvalid
	}
	if err := p.Startup(ctx); err != nil {
		return err
	}
	return p.Runtime.Run(ctx, p.Stream, interval)
}

func observedFee(ctx context.Context, c *demo.Client) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rate, err := c.CommissionRate(ctx, "XAUUSDT")
	if err != nil || ctx.Err() != nil || rate.Symbol != "XAUUSDT" {
		return 0, errTrial
	}
	max := 0.0
	for _, v := range []string{rate.Maker, rate.Taker} {
		d, e := ParseDec(v)
		if e != nil || d.Sign() < 0 || d.Float() > .0005 {
			return 0, errTrial
		}
		if d.Float() > max {
			max = d.Float()
		}
	}
	return max * 10000, nil
}

// Keep S1 intact. A mechanical brief does not require optional research
// history. Reserve the shared allowance for fresh Demo terms and fills.
func (p *PublicBars) mechanicalBudget(b *trialBook, c *Config) {
	p.omitResearchFunding = false
	if b != nil && b.guard != nil && b.guard.FundingAcceptance == fundingAcceptance && c.Feed.RequireFunding != nil && !*c.Feed.RequireFunding {
		p.omitResearchFunding = b.phase == "long" || b.phase == "short" || b.phase == "recovery"
	}
}
