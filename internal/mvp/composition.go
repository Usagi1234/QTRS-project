package mvp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"

	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qtrs/internal/demo"
	"qtrs/internal/market"
	"qtrs/internal/schedule"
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
	// asyncServers is empty unless async subscription mode (opt-in) composed
	// at least one AsyncCallbackAdapter. Run binds each one's loopback
	// listener only when it actually starts the runtime loop, and closes it
	// when ctx is done -- its lifetime is exactly the process context's.
	asyncServers []asyncServerBinding
	asyncReady   func(name, addr string)
	// diagLog, when set via OnDiagnostic, receives the same sanitized
	// prerequisites() read-failure notices that are always appended to the
	// engine's in-memory Events -- Events alone never reaches an operator
	// watching the running process's own log output (R7PR-01). Nothing calls
	// this by default; composeDemo never logs or prints anything on its own.
	diagLog func(format string, args ...any)
	// now is the SAME clock composeDemo built the rest of this process
	// from (d.now, wrapped to UTC). startAsyncServers uses it for each
	// AsyncCallbackServer's signature-timestamp check instead of a second,
	// independent real-clock source, so a test-injected clock (or, in
	// production, time.Now) is honoured consistently end to end.
	now func() time.Time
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
	// asyncSubscriptionEnabled is read this early only to relax the
	// providers_enabled gate below: an AsyncCallbackAdapter never calls a
	// paid provider, so requiring that flag too would force a real-provider
	// opt-in that has nothing to do with this opt-in subscription path.
	// Every other policy guard below is unchanged.
	asyncSubscriptionEnabled := AsyncSubscriptionEnabled(cfg)
	if store.db == nil || cfg.Discord.ApplicationID == "" || cfg.Discord.GuildID == "" || !*cfg.TradingEnabled || (!*cfg.AI.ProvidersEnabled && !asyncSubscriptionEnabled && !RuleBasedEnabled(cfg)) || !*cfg.Account.RequireCanTradeFlag || *cfg.Account.ExpectedHedgeMode {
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
	// asyncNames holds every adapter name this call must compose as an
	// OPT-IN AsyncCallbackAdapter instead of a paid HTTPProvider. Once async
	// subscription mode is enabled, BOTH names are always composed this way
	// -- never as an HTTPProvider -- so Registry.Resolve's existing
	// requirement that both the proposer and the checker names be present
	// never forces a legacy, paid-provider construction (with its model /
	// key-env / per-token metadata requirement) for an adapter this mode
	// does not use. asyncActive holds only the names actually ASKED: GPT
	// always; Claude only when the existing RequireAgreement flag also asks
	// for dual consensus. Only an active name gets a real callback listener
	// and an outbound dispatcher -- an inactive one is a harmless, never-
	// listened-for placeholder satisfying Resolve, nothing more.
	asyncNames := map[string]bool{}
	asyncActive := map[string]bool{}
	var asyncSecret []byte
	if asyncSubscriptionEnabled {
		asyncNames[AdapterGPT] = true
		asyncNames[AdapterClaude] = true
		asyncActive[AdapterGPT] = true
		if *cfg.AI.Entry.RequireAgreement {
			asyncActive[AdapterClaude] = true
		}
		var err error
		asyncSecret, err = schedule.LoadSecret(cfg.AI.Async.SecretPath)
		if err != nil {
			return nil, err
		}
	}
	reg := Registry{}
	if RuleBasedEnabled(cfg) {
		// Rules decide alone. The model names resolve to the refusing adapter, so
		// no provider is built and no listener or webhook is opened.
		reg = ProductionRegistry(cfg)
	}
	var asyncServers []asyncServerBinding
	for name := range asyncNames {
		a := NewAsyncCallbackAdapter(name, "")
		if asyncActive[name] {
			if cfg.AI.Async.DispatchURL != "" {
				a.Dispatcher = &AsyncDispatcher{
					URL: cfg.AI.Async.DispatchURL, Secret: asyncSecret, Sender: &schedule.HTTPSender{}, Now: time.Now,
				}
				a.DispatchTimeout = cfg.AI.Async.DispatchTimeout
			}
			// CallbackListen, when set, names a fixed, pre-disclosed
			// loopback address Chief can configure into the OpenBot
			// routine's reply target in advance. It only applies to the
			// name actually active (GPT in single-provider mode, the only
			// shipped default) -- Claude, when also active (dual mode),
			// still binds an ephemeral port: that combination is outside
			// this round's scope.
			listen := ""
			if name == AdapterGPT {
				listen = cfg.AI.Async.CallbackListen
			}
			asyncServers = append(asyncServers, asyncServerBinding{Name: name, Adapter: a, Secret: asyncSecret, Listen: listen})
		}
		reg[name] = a
	}
	for name, b := range map[string]ModelBinding{AdapterGPT: gpt, AdapterClaude: claude} {
		if asyncNames[name] || RuleBasedEnabled(cfg) {
			continue
		}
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
		now: time.Now, asyncServers: asyncServers,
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
	// asyncServers, when non-empty, are the opt-in loopback callback
	// listeners for any AsyncCallbackAdapter composed into registry above.
	// DemoProcess.Run starts them and ties their lifetime to the SAME ctx
	// as the runtime loop; nothing here starts a listener on its own.
	asyncServers []asyncServerBinding
	// asyncReady, when set, is called synchronously once per listener right
	// after it is bound (before Serve starts), so a test can learn its
	// ephemeral loopback address without any production code depending on
	// this hook. Left nil in every production call.
	asyncReady func(name, addr string)
}

// asyncServerBinding names one opt-in AsyncCallbackAdapter composed into the
// registry that also needs a loopback callback listener. Nothing here binds
// a socket: that happens only in DemoProcess.Run, tied to the SAME ctx as
// the runtime loop, so "no listener during construction" still holds for
// composeDemo itself.
type asyncServerBinding struct {
	Name    string
	Adapter *AsyncCallbackAdapter
	Secret  []byte
	// Listen, when non-empty, is a fixed, already-validated loopback
	// address (AsyncSubscriptionConfig.CallbackListen) to bind instead of
	// an OS-assigned ephemeral port -- see startAsyncServers.
	Listen string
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
	source := func(timeframe string) (*PublicBars, error) {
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
		return NewPublicBars(src, symbol, timeframe, now)
	}
	bars, err := source(cfg.Feed.Timeframe)
	if err != nil {
		return nil, err
	}
	quotes, err := NewDemoQuotes(d.client, symbol, now)
	if err != nil {
		return nil, err
	}
	markSource, err := source(cfg.Feed.Timeframe)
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
	aux, err := source(cfg.Feed.Timeframe)
	if err != nil {
		return nil, err
	}

	rt, err := NewRuntime(RuntimeOptions{Config: cfg, REST: bars, Observe: aux.Observations, Registry: d.registry,
		Venue: venue, Recorder: d.recorder, Quotes: quotes, Now: now, Sleep: d.sleep})
	if err != nil {
		return nil, err
	}
	if s := cfg.Strategy; s != nil && s.Confirm != nil {
		if rt.higher, err = newHigherFrames(s.Confirm, source); err != nil {
			return nil, err
		}
	}
	handler, err := NewInteractionReceiver(cfg, rt.ctl, now)
	if err != nil {
		return nil, err
	}
	if cn, ok := rt.notify.(cardNotifier); ok && d.trial == nil {
		handler.late = func(c Card) { cn.NotifyCard("คำสั่ง", c) }
	}
	proc := &DemoProcess{aux: aux, Runtime: rt, Interactions: handler, Stream: d.dial, client: d.client, venue: venue,
		receiver: handler, asyncServers: d.asyncServers, asyncReady: d.asyncReady, now: now}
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
// with no rate admits nothing and says so. Capital set in USD needs no rate.
func (p *DemoProcess) capitalInputs(ctx context.Context) (AdmissionCapital, error) {
	var out AdmissionCapital
	cfg := p.Runtime.cfg
	if cfg == nil || cfg.Risk == nil || cfg.Risk.Capital == nil {
		return out, fmt.Errorf("%w: the capital policy is missing, so nothing can be sized", ErrConfigInvalid)
	}
	pol := cfg.Risk.Capital
	fx, ok := pol.OwnerFX()
	if pol.CapitalUSD != nil {
		fx = FXRate{Label: "NOT_USED"}
	} else if !ok {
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
		return out, errors.New("mvp: nonempty "+market.ActiveSymbol()+" inventory at flat admission")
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

// prerequisites re-reads the account-side admission prerequisites from the
// venue. A field that the function never reaches, because an earlier read
// failed, stays at its zero value, and EvaluateGate (risk.go) fails closed on
// that zero value exactly as it does on a value the venue genuinely reported
// as absent or false — that fail-closed behaviour is correct and is not
// changed here.
//
// What IS fixed here: a transient or real READ failure used to be completely
// silent, so an operator reading the resulting blockers ("the venue did not
// state the margin-mode flag", "leverage 0 outside the approved range") could
// not tell a genuine venue-reported absence apart from "this process's own
// read of that one endpoint failed just now". unreachable, below, names
// exactly which read failed and why (via demo.SafeMessage, so no credential,
// signed URL or venue message text ever reaches it), in the engine's own
// audit log — never Discord, never a setting, never a retry that weakens the
// gate itself.
func (p *DemoProcess) prerequisites(ctx context.Context) Prerequisites {
	c := p.client
	symbol := p.Runtime.cfg.Account.Symbol
	var out Prerequisites
	unreachable := func(step string, err error) {
		format := "prerequisites: %s; every prerequisite from this point on is correctly " +
			"reported as UNVERIFIED/false, not as a venue-stated absence"
		args := []any{step}
		if err != nil {
			format = "prerequisites: %s read failed (%s); every prerequisite from this " +
				"point on is correctly reported as UNVERIFIED/false, not as a venue-stated absence"
			args = []any{step, demo.SafeMessage(err)}
		}
		if p.Runtime != nil && p.Runtime.eng != nil {
			p.Runtime.eng.logf(format, args...)
		}
		if p.diagLog != nil {
			p.diagLog(format, args...)
		}
	}
	inv, err := ReadAccountInventory(ctx, c)
	if err != nil {
		unreachable("the account-wide inventory", err)
		return out
	}
	if !inv.ReadOK || inv.ForeignExposureFound {
		unreachable(fmt.Sprintf("the account-wide inventory read completed but is unusable "+
			"(read_ok=%t foreign_exposure_found=%t)", inv.ReadOK, inv.ForeignExposureFound), nil)
		return out
	}
	a, err := c.Account(ctx)
	if err != nil {
		unreachable("the account capability snapshot", err)
		return out
	}
	out.CanTrade, out.CanTradeReported = a.CanTrade, a.CapabilityReported
	m, err := c.PositionMode(ctx)
	if err != nil {
		unreachable("the position/margin mode", err)
		return out
	}
	out.HedgeModeReported, out.HedgeModeVerified = m.DualSideReported, m.DualSidePosition
	// Reported and value are SEPARATE facts (readonly.go's PositionMode.Complete
	// states this invariant already): whether the venue stated
	// multiAssetsMargin must not depend on what it stated. Coupling the two
	// (as this line previously did, folding "!MultiAssetsMargin" into the
	// reported flag) silently re-labelled a genuinely reported
	// multiAssetsMargin=true as "not reported" instead of a reported-and-
	// disallowed value; EvaluateGate (risk.go) now compares MarginModeVerified
	// against the required false explicitly, so the enforcement that
	// multi-assets margin must be off is preserved, just no longer disguised
	// as a presence check.
	out.MarginModeReported, out.MarginModeVerified = m.MultiAssetsReported, m.MultiAssetsMargin
	f, err := c.ExchangeFilters(ctx, symbol)
	if err != nil {
		unreachable("the exchange symbol filters", err)
		return out
	}
	out.SymbolTradable = f.Symbol == symbol && f.Status == "TRADING" &&
		f.ContractType == string(market.ActiveContractType())
	settings, err := c.SymbolConfig(ctx, symbol)
	if err != nil {
		unreachable("the symbol leverage/margin-type config", err)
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

// OnAsyncReady registers a callback invoked synchronously, once per opt-in
// async callback listener this process owns, right after it is bound and
// before Serve starts. It is the general, production-usable form of the
// previously test-only asyncReady hook: a caller such as `qtrs-demo serve`
// uses it to log/advertise the bound address through its own existing
// operator-visible channel. composeDemo itself never logs or prints
// anything; nothing calls this by default.
func (p *DemoProcess) OnAsyncReady(f func(name, addr string)) {
	p.asyncReady = f
}

// OnDiagnostic registers a callback that receives the same sanitized
// prerequisites() read-failure notices already appended to the engine's
// in-memory Events, through whatever operator-visible log channel the caller
// (such as `qtrs-demo serve`'s own -logf/stderr) already uses. Like
// OnAsyncReady, nothing calls this by default and composeDemo itself never
// logs anything on its own; f receives only the sanitized text, never a raw
// venue message, credential or signed URL.
func (p *DemoProcess) OnDiagnostic(f func(format string, args ...any)) {
	p.diagLog, p.Runtime.diag = f, f
}

func (p *DemoProcess) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return ErrConfigInvalid
	}
	if err := p.Startup(ctx); err != nil {
		return err
	}
	if err := p.startAsyncServers(ctx); err != nil {
		return err
	}
	return p.Runtime.Run(ctx, p.Stream, interval)
}

// startAsyncServers binds and serves one loopback callback listener per
// opt-in AsyncCallbackAdapter composed into this process, and ties each
// listener's lifetime to ctx: when ctx is done, every listener this call
// opened is closed, and Serve's own goroutine returns on its own. A failure
// to bind any one of them fails Run closed before the runtime loop starts,
// rather than running with an adapter nothing can ever answer.
func (p *DemoProcess) startAsyncServers(ctx context.Context) error {
	for _, b := range p.asyncServers {
		var ln net.Listener
		var err error
		if b.Listen != "" {
			// Already validated loopback-only by Config.validateAI. A fixed
			// address is the whole point of CallbackListen: it lets Chief
			// configure the OpenBot routine's reply target to this EXACT,
			// known address before this process (or the probe) ever runs,
			// rather than discovering an ephemeral one at runtime.
			ln, err = net.Listen("tcp", b.Listen)
		} else {
			ln, err = LoopbackListener()
		}
		if err != nil {
			return err
		}
		srv := &AsyncCallbackServer{Adapter: b.Adapter, Secret: b.Secret, Now: p.now}
		httpSrv := &http.Server{Handler: srv.Handler()}
		if p.asyncReady != nil {
			p.asyncReady(b.Name, ln.Addr().String())
		}
		go func() { _ = httpSrv.Serve(ln) }()
		go func() {
			<-ctx.Done()
			_ = httpSrv.Close()
		}()
	}
	return nil
}

func observedFee(ctx context.Context, c *demo.Client) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rate, err := c.CommissionRate(ctx, market.ActiveSymbol())
	if err != nil || ctx.Err() != nil || rate.Symbol != market.ActiveSymbol() {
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
