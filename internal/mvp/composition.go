package mvp

import (
	"context"
	"errors"
	"net/http"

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
	c.RuntimeParams = map[string]string{"timezone": "UTC", "search_path": "public", "statement_timeout": "5000"}
	c.ConnectTimeout = 5 * time.Second
	return c, nil
}

func (t RecordingTarget) Connect(ctx context.Context, dsn string) (*pgx.Conn, error) {
	c, err := t.connection(dsn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, c)
	if err != nil {
		return nil, ErrRepositoryTarget
	}
	var ok bool
	err = conn.QueryRow(ctx, `SELECT current_database()::text=$1 AND current_user::text=$2 AND current_setting('TimeZone')='UTC' AND current_schema()='public' AND (SELECT ssl FROM pg_stat_ssl WHERE pid=pg_backend_pid())`, t.Database, t.Role).Scan(&ok)
	if err != nil || !ok {
		_ = conn.Close(ctx)
		return nil, ErrRepositoryTarget
	}
	return conn, nil
}

// DemoProcess binds the ports to one event loop. No listener, database dial,
// credential load or network call occurs during construction.
type DemoProcess struct {
	Runtime      *Runtime
	Interactions http.Handler
	Stream       StreamDialer
	client       *demo.Client
}
type ModelBinding struct {
	Model, KeyEnv  string
	MaxUSDPerToken float64
}

func ComposeDemo(cfg *Config, client *demo.Client, store *PGStore, gpt, claude ModelBinding) (*DemoProcess, error) {
	if cfg == nil || client == nil || store == nil || cfg.Validate() != nil {
		return nil, ErrConfigInvalid
	}
	if store.db == nil || cfg.Discord.ApplicationID == "" || cfg.Discord.GuildID == "" || !*cfg.TradingEnabled || !*cfg.AI.ProvidersEnabled || !*cfg.Account.RequireCanTradeFlag || *cfg.Account.ExpectedHedgeMode {
		return nil, errors.New("demo composition disabled or unsupported policy")
	}
	symbol := cfg.Account.Symbol
	orders, err := demo.NewOrderClient(client, symbol, demo.LoadActivation(*cfg.TradingEnabled))
	if err != nil {
		return nil, err
	}
	if err = orders.Activation().Allows(); err != nil {
		return nil, err
	}
	venue, err := NewDemoVenue(client, orders, symbol)
	if err != nil {
		return nil, err
	}
	bars, err := NewPublicBars(market.NewPublicClient(), symbol, cfg.Feed.Timeframe, time.Now)
	if err != nil {
		return nil, err
	}
	quotes, err := NewDemoQuotes(client, symbol, time.Now)
	if err != nil {
		return nil, err
	}
	markSource, err := NewPublicBars(market.NewPublicClient(), symbol, cfg.Feed.Timeframe, time.Now)
	if err != nil {
		return nil, err
	}
	quotes.MarkPrice = func(ctx context.Context) MarketObservation {
		m := markSource.markPrice(ctx, time.Now().UTC())
		if age := time.Since(m.AsOfUTC); age < 0 || age > *cfg.Risk.MaxDataAge {
			return MissingObservation("mark outside age bound")
		}
		return m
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
	aux, err := NewPublicBars(market.NewPublicClient(), symbol, cfg.Feed.Timeframe, time.Now)
	if err != nil {
		return nil, err
	}
	rt, err := NewRuntime(RuntimeOptions{Config: cfg, REST: bars, Observe: aux.Observations, Registry: reg, Venue: venue, Recorder: store, Quotes: quotes})
	if err != nil {
		return nil, err
	}
	handler, err := NewInteractionReceiver(cfg, rt.ctl, time.Now)
	if err != nil {
		return nil, err
	}
	dial, err := NewKlineStreamDialer(symbol, cfg.Feed.Timeframe, *cfg.Feed.ReconcileInterval)
	if err != nil {
		return nil, err
	}
	proc := &DemoProcess{rt, handler, dial, client}
	rt.refresh = proc.prerequisites
	return proc, nil
}

func (p *DemoProcess) prerequisites(ctx context.Context) Prerequisites {
	c := p.client
	symbol := p.Runtime.cfg.Account.Symbol
	var out Prerequisites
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
	out.SymbolTradable = f.Symbol == symbol && f.Status == "TRADING" && f.ContractType == "PERPETUAL"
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

func (p *DemoProcess) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return ErrConfigInvalid
	}
	if _, _, err := p.client.SyncClock(ctx); err != nil {
		return err
	}
	r := p.Runtime
	if err := r.Prepare(ctx, Prerequisites{}, Health{AIAvailable: true, DatabaseAvailable: true}); err != nil {
		r.eng.Stop()
		r.eng.auditFailure("startup")
	}
	return r.Run(ctx, p.Stream, interval)
}
