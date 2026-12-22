package main

// `qtrs-demo ext` is the operator surface of the ATTENDED EXT-001 rehearsal
// (QTRS-DEMO-EXT-PLAN-001). It exists so the external package has exact,
// reproducible commands instead of ad-hoc shell: every step is one invocation,
// every step reserves its attempts in the persistent package book before any
// request leaves the process, and no step carries a secret as an argument.
//
// It is DISABLED BY DEFAULT, twice over:
//
//   - Every step that can reach a network needs -activate-ext AND the approval
//     identity in the environment variable named by -approval-env.
//   - The policy file must carry config_version qtrs-demo-ext-r2. The
//     PRODUCTION serve path refuses that version, and this path refuses every
//     other version, so the rehearsal controls and production can never be
//     composed by accident.
//
// Secrets are read from the environment inside the process. No step accepts a
// token, key, DSN or password as a flag, and none is printed.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
	"qtrs/internal/mvp"
)

const extUsage = `qtrs-demo ext <step> [flags]

STEPS
  status         print the persistent package counters and stage (no external effect)
  ddl-check      verify the pinned 0005 draft hash and list its statements (no connection)
  open           create the package book for an approved window
  books          read BOTH order books and the position (read-only, counted)
  diagnose       the read-only capability diagnosis, counted (replaces the standalone diagnose command)
  install-0005   apply the pinned 0005 recording DDL in one owned transaction
  no-send        committed-intent proof N2a, N2b with -ambiguous, N2c with -audit-fault (store only)
  n2-observe     the read-only independent observer process N2a re-executes (no write)
  advance        move to the next approved stage
  discord-plan   read the existing guild commands and print the plan (no write)
  discord-apply  create or edit ONLY the QTRS-owned commands (never bulk, never delete)
  discord-endpoint  point the application at the approved HTTPS endpoint (-confirm)
  serve          serve one rehearsal stage through the production assembly
                 (add -stage-close for the deterministic stage close on shutdown;
                  there is no separate "close" step)
`

type extFlags struct {
	fs          *flag.FlagSet
	book        string
	approvalEnv string
	until       string
	activate    bool
}

func extCommon(step string) *extFlags {
	fs := flag.NewFlagSet("ext "+step, flag.ContinueOnError)
	e := &extFlags{fs: fs}
	fs.StringVar(&e.book, "book", "", "private package book directory (0700)")
	fs.StringVar(&e.approvalEnv, "approval-env", "QTRS_EXT_APPROVAL_ID",
		"environment variable holding the 64-hex package approval identity")
	fs.StringVar(&e.until, "until", "", "absolute end of the approved window (RFC3339)")
	fs.BoolVar(&e.activate, "activate-ext", false, "explicit activation of this rehearsal step")
	fs.SetOutput(io.Discard)
	return e
}

func (e *extFlags) parse(args []string) error {
	if err := e.fs.Parse(args); err != nil {
		return errors.New("invalid ext invocation")
	}
	if e.fs.NArg() > 0 {
		return errors.New("unexpected positional argument: the whole invocation must be flags only")
	}
	if e.book == "" {
		return errors.New("-book is required: the package counters live there and there is no default")
	}
	if e.until == "" {
		return errors.New("-until is required: the approved window has no default and cannot be open-ended")
	}
	return nil
}

func (e *extFlags) open(create, external bool) (*mvp.ExtTrial, error) {
	if external && !e.activate {
		return nil, errors.New("refused: this step needs -activate-ext")
	}
	until, err := time.Parse(time.RFC3339, e.until)
	if err != nil {
		return nil, errors.New("-until must be an RFC3339 instant")
	}
	id := strings.TrimSpace(os.Getenv(e.approvalEnv))
	if len(id) != 64 {
		return nil, errors.New("the approval identity variable is empty or not 64 hex characters")
	}
	t, err := mvp.OpenExtTrial(mvp.ExtOptions{Dir: e.book, ApprovalID: id, Until: until, Create: create})
	if err != nil {
		return nil, err
	}
	if external || e.fs.Name() == "ext advance" && (os.Getenv("QTRS_EXT_RECEIPT") != "" || t.Counters()["bound-run"] != 0) {
		value := func(k string) string {
			if f := e.fs.Lookup(k); f != nil {
				return f.Value.String()
			}
			return ""
		}
		if err = t.BindRun(os.Getenv("QTRS_EXT_RECEIPT"), strings.TrimPrefix(e.fs.Name(), "ext "), value("bindings"), value("config")); err != nil {
			return nil, errors.New("external action held: missing or invalid attended binding")
		}
	}
	return t, nil
}

// runExt dispatches one step.
func runExt(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, extUsage)
		return errors.New("ext needs a step")
	}
	step, rest := args[0], args[1:]
	switch step {
	case "-h", "--help", "help":
		fmt.Print(extUsage)
		return nil
	case "ddl-check":
		return extDDLCheck(rest)
	case "status":
		return extStatus(rest)
	case "open":
		return extOpen(rest)
	case "advance":
		return extAdvance(rest)
	case "inventory":
		return extInventory(ctx, rest)
	case "books":
		return extBooks(ctx, rest)
	case "diagnose":
		return extDiagnose(ctx, rest)
	case "install-0005", "install-0006":
		return extInstallStep(ctx, step, rest)
	case "no-send":
		return extNoSend(ctx, rest)
	case "n2-observe":
		return extObserve(ctx, rest)
	case "discord-plan", "discord-apply", "discord-endpoint":
		return extDiscord(ctx, step, rest)
	case "serve":
		return extServe(ctx, rest)
	}
	fmt.Fprint(os.Stderr, extUsage)
	return fmt.Errorf("unknown ext step: %s", step)
}

func extDDLCheck(args []string) error {
	fs := flag.NewFlagSet("ext ddl-check", flag.ContinueOnError)
	path := fs.String("sql", "", "path to the pinned migrations/drafts/0005_demo_mvp_draft.sql")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || *path == "" {
		return errors.New("usage: ext ddl-check -sql <path to the pinned 0005 draft>")
	}
	raw, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	ops, err := mvp.ExtDDLStatements(raw)
	if err != nil {
		return err
	}
	return emitJSON(map[string]any{"statements": len(ops), "pinned": true, "sql": ops}, "")
}

func extStatus(args []string) error {
	e := extCommon("status")
	if err := e.parse(args); err != nil {
		return err
	}
	t, err := e.open(false, false)
	if err != nil {
		return err
	}
	return emitJSON(map[string]any{"stage": t.Phase(), "entry_admitted": t.EntryAdmitted(),
		"counters": t.Counters()}, "")
}

func extOpen(args []string) error {
	e := extCommon("open")
	if err := e.parse(args); err != nil {
		return err
	}
	// The LOCAL precheck: a receipt whose scope this binary refuses must not
	// produce a book at all, because the scope is fixed for the book's life and
	// a run that could never bind would only be discovered at its first external
	// step. It grants nothing: every step still binds the receipt in full.
	scope := ""
	if receipt := os.Getenv("QTRS_EXT_RECEIPT"); receipt != "" {
		s, serr := mvp.ExtReceiptScope(receipt)
		if serr != nil {
			return errors.New("refused: the attended receipt does not carry a bound, known scope")
		}
		scope = s
	}
	t, err := e.open(true, false)
	if err != nil {
		return err
	}
	return emitJSON(map[string]any{"stage": t.Phase(), "scope": scope, "counters": t.Counters()}, "")
}

func extAdvance(args []string) error {
	e := extCommon("advance")
	phase := e.fs.String("phase", "", "next stage: "+strings.Join(mvp.ExtPhases, ", "))
	if err := e.parse(args); err != nil {
		return err
	}
	t, err := e.open(false, false)
	if err != nil {
		return err
	}
	if err := t.Advance(*phase); err != nil {
		return err
	}
	return emitJSON(map[string]any{"stage": t.Phase(), "counters": t.Counters()}, "")
}

func extBooks(ctx context.Context, args []string) error {
	e := extCommon("books")
	out := e.fs.String("out", "", "write the observation here (0600, refuses to overwrite)")
	if err := e.parse(args); err != nil {
		return err
	}
	t, err := e.open(false, true)
	if err != nil {
		return err
	}
	creds, err := demo.LoadCredentialsFromEnv()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	books, err := t.Books(ctx, demo.NewClient(creds), market.ActiveSymbol())
	if emitErr := emitJSON(books, *out); emitErr != nil && err == nil {
		err = emitErr
	}
	return err
}

// extDiagnose runs the read-only capability diagnosis INSIDE the package
// ceiling. The standalone `diagnose` command sends the same real signed reads
// with no book, so every rehearsal step uses this one instead (EXT-R3-03).
func extDiagnose(ctx context.Context, args []string) error {
	e := extCommon("diagnose")
	out := e.fs.String("out", "", "write the sanitized report here (0600, refuses to overwrite)")
	if err := e.parse(args); err != nil {
		return err
	}
	t, err := e.open(false, true)
	if err != nil {
		return err
	}
	creds, err := demo.LoadCredentialsFromEnv()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	d, err := t.Diagnose(ctx, demo.NewClient(creds), market.ActiveSymbol())
	if emitErr := emitJSON(map[string]any{"diagnosis": d, "counters": t.Counters()}, *out); emitErr != nil && err == nil {
		err = emitErr
	}
	return err
}

// extTarget rebuilds the pinned recording target from the approved bindings.
// The DSN is read from the variable the bindings name, never from a flag.
func extTarget(path string) (mvp.RecordingTarget, string, mvp.ServiceBindings, error) {
	b, _, err := mvp.LoadServiceBindings(path, true)
	if err != nil {
		return mvp.RecordingTarget{}, "", b, err
	}
	dsn := strings.TrimSpace(os.Getenv(b.Recording.DSNEnv))
	if dsn == "" {
		return mvp.RecordingTarget{}, "", b, errors.New("the recording DSN variable named in the bindings is empty")
	}
	return mvp.RecordingTarget{Host: b.Recording.Host, Database: b.Recording.Database,
		Role: b.Recording.Role, Port: b.Recording.Port}, dsn, b, nil
}

func extInstallStep(ctx context.Context, step string, args []string) error {
	e := extCommon(step)
	bindings := e.fs.String("bindings", "", "path to the Owner-approved bindings JSON")
	sql := e.fs.String("sql", "", "path to the pinned 0005 draft")
	confirm := e.fs.Bool("confirm-ddl", false, "explicit confirmation of the additive DDL commit")
	if err := e.parse(args); err != nil {
		return err
	}
	if *bindings == "" || *sql == "" {
		return errors.New("-bindings and -sql are required")
	}
	if !*confirm {
		return errors.New("refused: applying the recording DDL needs -confirm-ddl")
	}
	t, err := e.open(false, true)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(*sql)
	if err != nil {
		return err
	}
	target, dsn, _, err := extTarget(*bindings)
	if err != nil {
		return err
	}
	if step == "install-0006" {
		err = t.InstallMarket(ctx, target, dsn, raw)
	} else {
		err = t.Install0005(ctx, target, dsn, raw)
	}
	dsn = ""
	if err != nil {
		return err
	}
	return emitJSON(map[string]any{"installed": true, "counters": t.Counters()}, "")
}

func extNoSend(ctx context.Context, args []string) error {
	e := extCommon("no-send")
	bindings := e.fs.String("bindings", "", "path to the Owner-approved bindings JSON")
	ambiguous := e.fs.Bool("ambiguous", false, "N2b: really send COMMIT and lose its response")
	fault := e.fs.Bool("audit-fault", false, "N2c: arm the targeted audit-write fault and require a refusal")
	out := e.fs.String("out", "", "write the reviewable proof report to this file as well as stdout")
	if err := e.parse(args); err != nil {
		return err
	}
	if *bindings == "" {
		return errors.New("-bindings is required")
	}
	t, err := e.open(false, true)
	if err != nil {
		return err
	}
	target, dsn, _, err := extTarget(*bindings)
	if err != nil {
		return err
	}
	// N2a's observer is a REAL second process: this executable re-invoked as
	// the read-only observer step. It connects on its own and runs the
	// production recovery guard against the committed intent.
	var observe func(context.Context, string) (mvp.ExtObservation, error)
	if !*ambiguous && !*fault {
		observe = func(ctx context.Context, session string) (mvp.ExtObservation, error) {
			var obs mvp.ExtObservation
			exe, xerr := os.Executable()
			if xerr != nil {
				return obs, xerr
			}
			cmd := exec.CommandContext(ctx, exe, "ext", "n2-observe", "-book", e.book,
				"-until", e.until, "-approval-env", e.approvalEnv, "-bindings", *bindings,
				"-session", session, "-activate-ext")
			cmd.Stderr = os.Stderr
			raw, rerr := cmd.Output()
			if rerr != nil {
				return obs, rerr
			}
			if jerr := json.Unmarshal(raw, &obs); jerr != nil {
				return obs, errors.New("the observer process did not return a usable observation")
			}
			return obs, nil
		}
	}
	rep, err := t.NoSendProof(ctx, target, dsn, *ambiguous, *fault, observe)
	dsn = ""
	// The REPORT is the evidence, so it is emitted whether the proof held or
	// not: the stage sequence is what a reviewer reads, and a failed proof is
	// exactly the case where it must not be swallowed.
	if jerr := emitJSON(map[string]any{"proof": rep, "sends": 0, "counters": t.Counters()}, *out); jerr != nil {
		return jerr
	}
	return err
}

// extObserve is the INDEPENDENT OBSERVER of N2a. `ext no-send` re-executes this
// binary as this step, so the committed intent is read by a different process,
// on its own connection, with the production recovery guard. It is READ-ONLY:
// it opens no transaction and issues no INSERT, UPDATE or DELETE. Its own
// statements are reserved in the same package book, which a second handle of
// the same package can now append to safely.
func extObserve(ctx context.Context, args []string) error {
	e := extCommon("n2-observe")
	bindings := e.fs.String("bindings", "", "path to the Owner-approved bindings JSON")
	session := e.fs.String("session", "", "the session id of the committed intent to observe")
	if err := e.parse(args); err != nil {
		return err
	}
	if *bindings == "" || *session == "" {
		return errors.New("-bindings and -session are required")
	}
	t, err := e.open(false, true)
	if err != nil {
		return err
	}
	target, dsn, _, err := extTarget(*bindings)
	if err != nil {
		return err
	}
	// EXT-R3-03: the bootstrap round trips of this connection are reserved in
	// the package book before the dial, exactly like every statement that
	// follows it.
	conn, err := target.ConnectCounted(ctx, dsn, t)
	dsn = ""
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	store, err := t.Recording(conn, mvp.ExtVersion)
	if err != nil {
		return err
	}
	obs, err := t.ObserveCommittedIntent(ctx, store, *session)
	if err != nil {
		return err
	}
	return emitJSON(obs, "")
}

func extDiscord(ctx context.Context, step string, args []string) error {
	e := extCommon(step)
	appID := e.fs.String("application-id", "", "the Owner's Discord application id")
	guildID := e.fs.String("guild-id", "", "the Owner's Discord server id")
	tokenEnv := e.fs.String("token-env", "", "environment variable NAME holding the registration credential")
	auth := e.fs.String("auth", "", "credential type: bot or bearer (no default)")
	endpoint := e.fs.String("endpoint", "", "the approved https interactions endpoint (discord-endpoint)")
	confirm := e.fs.Bool("confirm", false, "explicit confirmation of an application-level change")
	if err := e.parse(args); err != nil {
		return err
	}
	t, err := e.open(false, true)
	if err != nil {
		return err
	}
	reg, err := t.NewExtDiscordRegistrar(*appID, *guildID, *tokenEnv, mvp.ExtDiscordAuth(strings.ToLower(*auth)))
	if err != nil {
		return err
	}
	switch step {
	case "discord-plan":
		plan, err := reg.EnsureCommands(ctx, true)
		if emitErr := emitJSON(plan, ""); emitErr != nil && err == nil {
			err = emitErr
		}
		return err
	case "discord-apply":
		plan, err := reg.EnsureCommands(ctx, false)
		if emitErr := emitJSON(plan, ""); emitErr != nil && err == nil {
			err = emitErr
		}
		return err
	default:
		previous, err := reg.SetInteractionsEndpoint(ctx, *endpoint, *confirm)
		// The previous value is the restoration evidence; it is printed even
		// when the change was refused.
		if emitErr := emitJSON(map[string]any{"previous_interactions_endpoint_url": previous,
			"changed": err == nil}, ""); emitErr != nil && err == nil {
			err = emitErr
		}
		return err
	}
}

// extServe serves ONE stage through the same production assembly as `serve`:
// the signed listener, the serialized cycle loop and the ordered shutdown. The
// only difference is the attached package book, which closes admission the
// moment a stage's single slot is used, the window ends or anything foreign is
// observed.
func extServe(ctx context.Context, args []string) error {
	e := extCommon("serve")
	cfgPath := e.fs.String("config", "", "path to the rehearsal policy YAML (config_version "+mvp.ExtVersion+")")
	bindings := e.fs.String("bindings", "", "path to the Owner-approved bindings JSON")
	stageClose := e.fs.Bool("stage-close", false,
		"on shutdown, run the deterministic stage close before exiting")
	stageStart := e.fs.Bool("stage-start", false,
		"open admission once, through the authorized control path, with a mechanical interaction identity")
	ready := e.fs.String("ready-file", "", "write the bound address here once serving (0600)")
	if err := e.parse(args); err != nil {
		return err
	}
	if *cfgPath == "" || *bindings == "" {
		return errors.New("-config and -bindings are required")
	}
	cfg, err := mvp.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.ConfigVersion != mvp.ExtVersion {
		return fmt.Errorf("refused: a rehearsal serve needs config_version %s", mvp.ExtVersion)
	}
	if !*stageClose {
		return errors.New("attended stage requires deterministic close")
	}
	t, err := e.open(false, true)
	if err != nil {
		return err
	}
	if *stageStart != (t.Phase() == "long" || t.Phase() == "short") {
		return errors.New("invalid attended stage start")
	}
	b, cycle, err := mvp.LoadServiceBindings(*bindings, true)
	if err != nil {
		return err
	}
	if err := mvp.ValidateCycleInterval(cfg, cycle); err != nil {
		return err
	}
	if err := mvp.ServiceSwitchesOn(cfg, demo.LoadActivation(true).OperatorApproved); err != nil {
		return err
	}
	logf := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, a...))
	}
	target, dsn, _, err := extTarget(*bindings)
	if err != nil {
		return err
	}
	// EXT-R3-03: the bootstrap round trips of this connection are reserved in
	// the package book before the dial, exactly like every statement that
	// follows it.
	conn, err := target.ConnectCounted(ctx, dsn, t)
	dsn = ""
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	// The COUNTED recording store: the schema verification below, and every
	// statement the service issues afterwards, is reserved in the package book
	// before it is sent (R2-R3-01, R2-R3-05).
	store, err := t.Recording(conn, cfg.ConfigVersion)
	if err != nil {
		return err
	}
	if !store.Durable() {
		return errors.New("the recording connection cannot commit independently")
	}
	if err := store.VerifySchema(ctx); err != nil {
		return err
	}
	creds, err := demo.LoadCredentialsFromEnv()
	if err != nil {
		return err
	}
	proc, err := t.Compose(cfg, demo.NewClient(creds), store,
		mvp.ModelBinding{Model: b.GPT.Model, KeyEnv: b.GPT.KeyEnv, MaxUSDPerToken: b.GPT.MaxUSDPerToken},
		mvp.ModelBinding{Model: b.Claude.Model, KeyEnv: b.Claude.KeyEnv, MaxUSDPerToken: b.Claude.MaxUSDPerToken})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", b.Listen)
	if err != nil {
		return err
	}
	// HANDLER SELECTION is where a restricted package refuses ingress: the
	// listener, the application public key and the policy are unchanged, and the
	// real receiver is simply never served. A signed, in-scope request therefore
	// reaches no controller, no command and no venue.
	handler := proc.Interactions
	if t.RestrictedScope() {
		refusal, herr := t.RestrictedInteractions()
		if herr != nil {
			return herr
		}
		handler = refusal
		logf("ext: scope %s; interactions are refused before dispatch; no tunnel, registrar or provider effect",
			mvp.ExtScopeS04Only)
	}
	logf("ext: stage %s; entry admitted now: %v", t.Phase(), t.EntryAdmitted())
	err = mvp.RunService(ctx, mvp.ServiceOptions{
		Handler: handler, Listener: ln, OnReady: func(addr string) {
			if *ready == "" {
				return
			}
			f, ferr := os.OpenFile(*ready, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if ferr != nil {
				logf("ready file not written: %v", ferr)
				return
			}
			_, _ = f.WriteString(addr + "\n")
			_ = f.Close()
		}, Logf: logf,
		Loop: func(ctx context.Context) error {
			// A mechanical stage opens admission through the SAME authorized
			// controller a Discord /start reaches, with an explicit mechanical
			// interaction identity. There is no privileged bypass.
			if *stageStart {
				res, serr := t.StartStage(ctx, proc)
				if serr != nil {
					return fmt.Errorf("the mechanical stage start was refused: %s: %w", res.Refusal, serr)
				}
				logf("ext: mechanical stage start accepted: %s", res.Message)
			}
			return proc.Run(ctx, cycle)
		},
	})
	stop, why := t.Terminal()
	if stop && strings.Contains(why, "HANDOVER") {
		logf("ext: %s", why)
		return errors.New("unverified exposure: handover required")
	}
	if stop && strings.HasPrefix(why, "funding budget") {
		logf("ext: INCOMPLETE: %s", why)
		if err == nil {
			err = errors.New("INCOMPLETE: funding capacity exhausted")
		}
	}
	if *stageClose {
		// The deterministic close runs AFTER the loop stops accepting work and
		// on a context the shutdown signal does not cancel: exit, cancel the
		// exact siblings, then read both books and the position and require
		// all three to agree before the stage is recorded flat.
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		if cerr := t.CloseOut(closeCtx, proc); cerr != nil {
			if stop, why := t.Terminal(); stop {
				logf("ext: %s", why)
			}
			logf("ext: the deterministic stage close did NOT prove a clean state: %v", cerr)
			if err == nil {
				err = cerr
			}
		} else {
			logf("ext: stage closed; flat proven on both books and the position")
		}
	}
	if emitErr := emitJSON(map[string]any{"stage": t.Phase(), "counters": t.Counters()}, ""); emitErr != nil && err == nil {
		err = emitErr
	}
	return err
}

func extInventory(ctx context.Context, args []string) error {
	e := extCommon("inventory")
	out := e.fs.String("out", "", "private observation")
	if err := e.parse(args); err != nil {
		return err
	}
	t, err := e.open(false, true)
	if err != nil {
		return err
	}
	creds, err := demo.LoadCredentialsFromEnv()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	report, err := t.Inventory(ctx, demo.NewClient(creds))
	if err != nil {
		return err
	}
	return emitJSON(report, *out)
}
