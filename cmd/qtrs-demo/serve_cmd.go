package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qtrs/internal/demo"
	"qtrs/internal/mvp"
)

// runServe is the PRODUCTION single-process entrypoint (R2-A): it binds the
// approved references, opens the pinned recording target, composes the Demo
// runtime and serves the signed interaction listener while driving the
// runtime loop, through mvp.RunService.
//
// It is DISABLED BY DEFAULT. Every offline switch is checked before any I/O
// (policy trading_enabled, ai.providers_enabled, discord.interactions_enabled
// and the operator approval variable), and -activate-demo is required on top.
// With the shipped example policy it refuses immediately.
//
// `-loopback-deps <scenario>` runs the SAME production assembly (composeDemo
// -> DemoProcess.Run, listener, bounded IO, signed receiver, serialized loop,
// ordered shutdown; R3-06) with only the boundary transports injected: a
// synthetic 127.0.0.1 venue for the Demo and public market planes, fixture
// models and a memory recorder. It is the compiled-binary E2E path; it makes
// no network call except to the loopback sockets it binds.
func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	path := fs.String("config", "", "path to the runtime policy YAML (required)")
	bindings := fs.String("bindings", "", "path to the Owner-approved bindings JSON (production)")
	activate := fs.Bool("activate-demo", false, "explicit activation of the Demo service (production)")
	loopbackDeps := fs.String("loopback-deps", "", "serve with in-process dependencies: "+scenarioList())
	listen := fs.String("listen", "127.0.0.1:0", "loopback listen address (loopback-deps mode)")
	interval := fs.Duration("interval", 5*time.Second, "cycle interval (loopback-deps mode)")
	at := fs.String("at", "", "fixed UTC instant for the loopback clock (RFC3339; loopback-deps mode)")
	ready := fs.String("ready-file", "", "write the bound address here once serving (0600, refuses to overwrite)")
	gapJournal := fs.String("gap-journal", "", "append recording failures to this JSONL file (production)")
	advisorJournal := fs.String("advisor-journal", "", "JSONL file for the AI suggestions (production, advisor.enabled)")
	runState := fs.String("run-state", "", "state file for risk.continuous (production)")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return errors.New("invalid serve invocation")
	}
	if fs.NArg() > 0 {
		return errors.New("unexpected positional argument: the whole invocation must be flags only")
	}
	if *path == "" {
		return errors.New("-config is required: there is no built-in policy and no default value")
	}
	cfg, err := mvp.LoadConfig(*path)
	if err != nil {
		return err
	}
	logf := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, a...))
	}
	onReady := func(addr string) {
		if *ready == "" {
			return
		}
		f, err := os.OpenFile(*ready, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			logf("ready file not written: %v", err)
			return
		}
		_, _ = f.WriteString(addr + "\n")
		_ = f.Close()
	}

	if *loopbackDeps != "" {
		if *bindings != "" || *activate {
			return errors.New("-loopback-deps cannot be combined with production bindings or activation")
		}
		return serveLoopback(ctx, cfg, *loopbackDeps, *listen, *interval, *at, onReady, logf)
	}

	// PRODUCTION. Offline checks first: nothing below this block may happen
	// unless every switch is on.
	if *bindings == "" {
		return errors.New("-bindings is required for a production serve")
	}
	b, cycle, err := mvp.LoadServiceBindings(*bindings, !mvp.AsyncSubscriptionEnabled(cfg) && !mvp.RuleBasedEnabled(cfg))
	if err != nil {
		return err
	}
	if err := mvp.ValidateCycleInterval(cfg, cycle); err != nil {
		return err
	}
	if err := mvp.ServiceSwitchesOn(cfg, demo.LoadActivation(true).OperatorApproved); err != nil {
		return err
	}
	if !*activate {
		return fmt.Errorf("%w: -activate-demo was not given", mvp.ErrServiceDisabled)
	}
	dsn := strings.TrimSpace(os.Getenv(b.Recording.DSNEnv))
	if dsn == "" {
		return errors.New("the recording DSN variable named in the bindings is empty")
	}
	creds, err := demo.LoadCredentialsFromEnv()
	if err != nil {
		return err
	}

	// The port first: holding it proves no other bot runs on this machine.
	ln, err := net.Listen("tcp", b.Listen)
	if err != nil {
		return err
	}
	defer ln.Close()

	// I/O begins here: the pinned recording target, verified (R2-F).
	target := mvp.RecordingTarget{Host: b.Recording.Host, Database: b.Recording.Database,
		Role: b.Recording.Role, Port: b.Recording.Port}
	host, _ := os.Hostname()
	machine := fmt.Sprintf("%x", sha256.Sum256([]byte(host)))[:12]
	// The same checks run on every reconnect: the target is verified and the
	// single-instance lock is taken again before anything is recorded.
	conn, err := mvp.NewReconnectingConn(ctx, func(ctx context.Context) (*pgx.Conn, error) {
		c, err := target.Connect(ctx, dsn)
		if err != nil {
			return nil, err
		}
		if err := mvp.HoldSingleInstance(ctx, c, machine); err != nil {
			_ = c.Close(context.WithoutCancel(ctx))
			return nil, err
		}
		return c, nil
	}, logf)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	store, err := mvp.NewPGStore(conn, cfg.ConfigVersion)
	if err != nil {
		return err
	}
	store = store.WithOperationTimeout(mvp.DefaultSQLOperationTimeout)
	if !store.Durable() {
		return errors.New("the recording connection cannot commit independently")
	}
	if err := store.VerifySchema(ctx); err != nil {
		return err
	}
	proc, err := mvp.ComposeDemo(cfg, demo.NewClient(creds), store,
		mvp.ModelBinding{Model: b.GPT.Model, KeyEnv: b.GPT.KeyEnv, MaxUSDPerToken: b.GPT.MaxUSDPerToken},
		mvp.ModelBinding{Model: b.Claude.Model, KeyEnv: b.Claude.KeyEnv, MaxUSDPerToken: b.Claude.MaxUSDPerToken})
	if err != nil {
		return err
	}
	proc.OnAsyncReady(func(name, addr string) {
		logf("async callback listener %s bound at %s -- configure the OpenBot routine reply target to this address (or set ai.async_subscription.callback_listen for a fixed, pre-known address) before it is expected to answer", name, addr)
	})
	proc.OnDiagnostic(logf)
	if err := proc.OnRecordingGap(*gapJournal, logf); err != nil {
		return err
	}
	if err := proc.OnContinuous(*runState); err != nil {
		return err
	}
	if err := proc.OnAdvisor(ctx, *advisorJournal, logf); err != nil {
		return err
	}
	defer func() {
		// A signal means "end", so the launcher must not start it again.
		if ctx.Err() != nil {
			if err := proc.MarkExit(); err != nil {
				logf("run state not saved: %v", err)
			}
		}
	}()
	return mvp.RunService(ctx, mvp.ServiceOptions{
		Handler: proc.Interactions, Listener: ln, OnReady: onReady, Logf: logf,
		Loop: func(ctx context.Context) error { return proc.Run(ctx, cycle) },
	})
}

func serveLoopback(ctx context.Context, cfg *mvp.Config, name, listen string, interval time.Duration,
	at string, onReady func(string), logf func(string, ...any)) error {
	scenario := mvp.LoopbackScenario(strings.ToLower(name))
	if !knownScenario(scenario) {
		return fmt.Errorf("unknown -loopback-deps scenario: choose one of %s", scenarioList())
	}
	if err := mvp.ValidateLoopbackListen(listen); err != nil {
		return err
	}
	if err := mvp.ValidateCycleInterval(cfg, interval); err != nil {
		return err
	}
	now := time.Now().UTC()
	if at != "" {
		parsed, err := time.Parse(time.RFC3339, at)
		if err != nil {
			return errors.New("-at must be an RFC3339 instant")
		}
		now = parsed.UTC()
	}
	svc, err := mvp.NewLoopbackService(ctx, cfg, scenario, now)
	if err != nil {
		return err
	}
	defer svc.Close()
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	err = mvp.RunService(ctx, mvp.ServiceOptions{
		Handler: svc.Handler, Listener: ln, OnReady: onReady, Logf: logf,
		Loop: func(ctx context.Context) error { return svc.Run(ctx, interval) },
	})
	// The final state is the evidence of the run.
	if emitErr := emitJSON(svc.Final(), ""); emitErr != nil && err == nil {
		err = emitErr
	}
	return err
}
