package mvp

// The OPERATOR SURFACE of the attended EXT-001 rehearsal (QTRS-DEMO-EXT-PLAN-001).
//
// Everything in this file is inert until an operator supplies, in one
// invocation, a private book directory, the approval identity and the absolute
// end of the approved window. There is no default, no environment fallback and
// no production code path that constructs an ExtTrial: the stock serve path
// calls ComposeDemo, which passes a nil book and therefore REFUSES a policy
// whose config_version is the rehearsal version, exactly as this file refuses
// any other config_version.
//
// The book is the enforcement point. Every outbound attempt — venue mutation,
// signed or public read, SQL statement, write, audit row, paid model call,
// Discord request, stream dial — is reserved in the book, on disk, with an
// fsync and a hash chain, BEFORE the attempt leaves the process. A restart
// re-reads the same chain, so a new session continues the SAME package
// counters instead of starting a fresh allowance.

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"qtrs/internal/market"

	"qtrs/internal/demo"
)

// ExtTrial is one package-scoped rehearsal handle.
type ExtTrial struct{ book *trialBook }

// ExtOptions binds a rehearsal to its private book.
type ExtOptions struct {
	// Dir is the private directory holding the append-only book. It must be
	//0700 and, on Create, must not exist yet.
	Dir string
	// ApprovalID is the 64-hex package identity. A book opened with a
	// different identity is refused instead of adopted.
	ApprovalID string
	// Until is the absolute end of the approved window. Nothing is admitted
	// at or after it, and it is pinned into the first book record, so a resume
	// cannot silently extend the window.
	Until time.Time
	// Create opens a NEW book. A resume must leave it false.
	Create bool
}

// OpenExtTrial opens or resumes the book. It performs no network, database or
// provider call of any kind.
func OpenExtTrial(o ExtOptions) (*ExtTrial, error) {
	b, err := openTrial(o.Dir, o.ApprovalID, o.Create, o.Until)
	if err != nil {
		return nil, err
	}
	return &ExtTrial{book: b}, nil
}

// ExtVersion is the config_version a rehearsal policy file must carry. The
// production composition refuses it; this one refuses anything else.
const ExtVersion = trialVersion

// ExtPhases are the stages, in the only order the book accepts.
var ExtPhases = []string{"setup", "long", "short", "recovery", "preflight", "ai", "closed"}

// Phase is the stage the book is in.
func (t *ExtTrial) Phase() string { return t.book.phase }

// Counters is a copy of every persistent counter. These are the numbers a
// stage report quotes; they are read from the book, not from memory of what
// the operator believes was attempted.
func (t *ExtTrial) Counters() map[string]int {
	t.book.mu.Lock()
	defer t.book.mu.Unlock()
	out := make(map[string]int, len(t.book.counts))
	for k, v := range t.book.counts {
		out[k] = v
	}
	return out
}

// EntryAdmitted reports whether a new entry would be admitted right now. It is
// the same predicate the runtime and the /start handler consult, so a stage
// report cannot claim admission state the engine does not share.
func (t *ExtTrial) EntryAdmitted() bool { return t.book.admit() }

// Advance moves to the next stage. It refuses while a position is open, while
// a paid call is unresolved, after foreign exposure, past the window, and for
// any order other than the fixed one.
func (t *ExtTrial) Advance(phase string) error { return t.book.advance(phase) }

// Install0005 applies the PINNED 0005 recording DDL inside ONE transaction the
// caller owns. The bytes are checked against the frozen hash, every statement
// must be an additive CREATE TABLE/INDEX on a demo_ object, the count must be
// exactly 24, and a target that already holds any demo_ relation is refused
// rather than adopted. The general directory migrator is never involved and
// schema_migrations is never created.
func (t *ExtTrial) Install0005(ctx context.Context, target RecordingTarget, dsn string, pinned []byte) error {
	if t.book.guard == nil {
		return t.book.install(ctx, target, dsn, pinned)
	}
	b := t.book
	if b.counts["diagnosed"] != 1 || b.counts["s1"] != 1 || b.counts["wire"] != 0 || digest(pinned) != trialDDLHash || target != approvedTarget {
		return errTrial
	}
	before, err := t.marketRead(ctx, target, dsn, false, false)
	if err != nil {
		return errTrial
	}
	if err = b.install(ctx, target, dsn, pinned); err != nil {
		if err == ErrIntentUnknown {
			_, _ = t.marketRead(ctx, target, dsn, false, true)
		}
		return err
	}
	after, err := t.marketRead(ctx, target, dsn, false, true)
	if err != nil || before != after {
		return ErrIntentUnknown
	}
	return b.mark("ddl-ok", after)
}

// ExtDDLStatements returns the statements of the pinned draft, for review, if
// and only if the bytes hash to the frozen value. It makes no connection.
func ExtDDLStatements(pinned []byte) ([]string, error) { return trialDDL(pinned) }

// NoSendProof runs N2a (committed intent visible from a second connection and
// a second process before anything is sent) or, with ambiguous set, N2b (the
// COMMIT frame is really put on the verified connection and its response is
// lost, so the outcome is UNKNOWN and is resolved by reconnecting). Both are
// store-only: no venue function is reachable from here.
// N2c arms a targeted audit-write fault and requires the resolution to be
// refused. observe is the INDEPENDENT OBSERVER PROCESS, required by N2a.
func (t *ExtTrial) NoSendProof(ctx context.Context, target RecordingTarget, dsn string, ambiguous, fault bool,
	observe func(context.Context, string) (ExtObservation, error)) (ExtNoSendReport, error) {
	label, prev := "N2a", "market-ok"
	if ambiguous {
		label, prev = "N2b", "N2a-ok"
	} else if fault {
		label, prev = "N2c", "N2b-ok"
	}
	if t.book.guard != nil && t.book.counts[prev] != 1 {
		return ExtNoSendReport{}, errTrial
	}
	report, err := t.book.noSendProof(ctx, target, dsn, ambiguous, fault, observe)
	if err == nil && t.book.guard != nil {
		err = t.book.once(label+"-ok", 1)
	}
	return report, err
}

// StartStage opens admission for a mechanical stage through the SAME authorized
// control path a Discord /start takes: the Owner identity, channel and guild of
// the approved policy, an explicit mechanical interaction identity that is
// recorded and replay-protected, and the controller's own serialization. There
// is no second, privileged way into the engine (R2-R3-02).
func (t *ExtTrial) StartStage(ctx context.Context, p *DemoProcess) (CommandResult, error) {
	if t == nil || t.book == nil || p == nil || p.Runtime == nil {
		return CommandResult{}, errTrial
	}
	d := p.Runtime.cfg.Discord
	if d.controlCaller() == "" || d.ChannelID == "" {
		return CommandResult{}, errTrial
	}
	// EXT-R3-01: the process startup resets control to STOPPED by design, so
	// the authorized decision must be taken AFTER it. Completing the startup
	// here — not auto-opening anything — is what makes the single operator
	// control the one that survives into the loop. Startup is idempotent, so
	// the Run that follows does not restore or reset a second time.
	if err := p.Startup(ctx); err != nil {
		return CommandResult{}, err
	}
	// Only a stage that is actually allowed to trade may be started
	// mechanically: recovery and preflight are never opened this way.
	if !t.book.canStart() || t.book.guard != nil && t.book.phase != "long" && t.book.phase != "short" {
		return CommandResult{Command: "/start",
			Refusal: "this stage does not admit entries; a mechanical start is refused"}, errTrial
	}
	res := p.Runtime.ctl.Handle(ctx, Command{Name: "/start", UserID: d.controlCaller(),
		ChannelID: d.ChannelID, GuildID: d.GuildID, AtUTC: t.book.now().UTC(),
		InteractionID: "EXT-MECHANICAL-" + t.book.phase + "-" + t.book.id[:16]})
	if !res.Accepted {
		return res, errTrial
	}
	return res, nil
}

// Compose builds the SAME production assembly as ComposeDemo, with the book
// attached. It refuses unless the policy carries ExtVersion and the rehearsal
// bounds (immediate flatten, no retries, notional ceiling, verified leverage
// range, interactions on) hold.
// The recording store it receives is upgraded to the COUNTED one when it is a
// plain durable store over the verified connection, so the operator path that
// builds the store exactly as `ext serve` does composes instead of being
// refused (R2-R3-01).
func (t *ExtTrial) Compose(cfg *Config, client *demo.Client, store *PGStore, gpt, claude ModelBinding) (*DemoProcess, error) {
	counted, err := t.counted(store)
	if err != nil {
		return nil, err
	}
	return composeBound(cfg, client, counted, gpt, claude, t.book)
}

// Recording wraps the verified recording connection in the COUNTED store the
// rehearsal requires: every statement, write and audit row is reserved in the
// package book before it is issued, including the schema verification an
// operator runs before composing.
func (t *ExtTrial) Recording(conn *pgx.Conn, policyVersion string) (*PGStore, error) {
	if t == nil || t.book == nil || conn == nil {
		return nil, errTrial
	}
	s, err := NewPGStore(&trialSQL{Conn: conn, book: t.book}, policyVersion)
	if err != nil {
		return nil, err
	}
	return s.WithOperationTimeout(DefaultSQLOperationTimeout), nil
}

// counted returns the store the rehearsal composition accepts. A store already
// counted against THIS book is kept; a plain store over the verified connection
// is wrapped; anything else is refused rather than silently uncounted.
func (t *ExtTrial) counted(store *PGStore) (*PGStore, error) {
	if t == nil || t.book == nil {
		return nil, errTrial
	}
	if store == nil || store.db == nil {
		// composeBound reports the configuration refusal for this.
		return store, nil
	}
	switch c := unwrapConn(store.db).(type) {
	case *trialSQL:
		if c.book != t.book {
			return nil, errTrial
		}
		return store, nil
	case *pgx.Conn:
		return t.Recording(c, store.PolicyVersion)
	default:
		return nil, errTrial
	}
}

// Terminal reports whether the stage must now be closed out, and why: the
// window ended, the package is closed, or a budget reached its declared
// close-out margin. The service loop consults it every cycle, so the close-out
// runs while the budget to perform it still exists.
func (t *ExtTrial) Terminal() (bool, string) { return t.book.terminal() }

// CloseOut is the DETERMINISTIC close of a stage: stop admission, exit the
// position, cancel the exact sibling protection, then reconcile BOTH order
// books and the position and require all three to agree that nothing is left.
// Only then is the stage recorded flat. /stop alone never does this.
func (t *ExtTrial) CloseOut(ctx context.Context, p *DemoProcess) error {
	if p == nil || p.Runtime == nil {
		return errTrial
	}
	return t.book.finish(ctx, p.Runtime)
}

// ExtBooks is one bounded, read-only observation of both order books and the
// position, taken before a stage opens and after it closes.
type ExtBooks struct {
	Standard     []string `json:"standard_open"`
	Conditional  []string `json:"conditional_open"`
	PositionQty  float64  `json:"position_base_qty"`
	PositionSide string   `json:"position_side"`
	Flat         bool     `json:"flat"`
	Foreign      bool     `json:"foreign_exposure"`
}

// Diagnose runs the READ-ONLY execution-capability diagnosis through the
// package ceiling. The standalone `diagnose` command issues the same real
// signed reads without a book, so the rehearsal uses THIS step instead: every
// one of its requests is reserved before it is sent, which is what makes the
// declared Demo read ceiling the whole truth for the runbook (EXT-R3-03).
func (t *ExtTrial) Diagnose(ctx context.Context, client *demo.Client, symbol string) (demo.Diagnosis, error) {
	if t == nil || t.book == nil || client == nil || symbol != market.ActiveSymbol() {
		return demo.Diagnosis{}, errTrial
	}
	if t.book.guard != nil {
		t.book.bindDemo(client)
	}
	if client.BeforeRead == nil {
		client.BeforeRead = func(string) error { return t.book.reserveSafety("demo") }
		defer func() { client.BeforeRead = nil }()
	}
	d := demo.Diagnose(ctx, client, symbol)
	if t.book.guard != nil && t.book.phase == "setup" {
		if !readyDiagnosis(d) {
			return d, errTrial
		}
		return d, t.book.once("diagnosed", 1)
	}
	return d, nil
}

// Books reads the standard book, the CONDITIONAL book and the position. A
// conditional read is not optional: a flat claim from standard orders alone is
// not evidence. Anything the book does not own as a verified run-owned order
// marks foreign exposure, which closes admission for the rest of the package
// and is reported. Nothing is ever cancelled from here.
func (t *ExtTrial) Books(ctx context.Context, client *demo.Client, symbol string) (ExtBooks, error) {
	var out ExtBooks
	if client == nil || symbol != market.ActiveSymbol() {
		return out, errTrial
	}
	// A standalone operator step issues REAL signed reads, so it reserves them
	// in the same package ceiling the service uses. A client already bound to
	// this book keeps its own hook and counts them there (R2-R3-05).
	if t.book.guard != nil {
		t.book.bindDemo(client)
	}
	if client.BeforeRead == nil {
		client.BeforeRead = func(string) error { return t.book.reserveSafety("demo") }
		defer func() { client.BeforeRead = nil }()
	}
	std, err := client.OpenOrders(ctx, symbol)
	if err != nil {
		return out, err
	}
	cond, err := client.OpenAlgoOrders(ctx, symbol)
	if err != nil {
		return out, err
	}
	pos, err := client.Positions(ctx, symbol)
	if err != nil {
		return out, err
	}
	for _, o := range std {
		out.Standard = append(out.Standard, o.ClientOrderID)
		if t.book.checkOrder(o, false, false) != nil {
			out.Foreign = true
		}
	}
	for _, o := range cond {
		out.Conditional = append(out.Conditional, o.ClientOrderID)
		if t.book.checkOrder(o, true, false) != nil {
			out.Foreign = true
		}
	}
	for _, p := range pos {
		if p.Symbol != symbol {
			continue
		}
		qty, perr := ParseDec(p.PositionAmt)
		if perr != nil {
			return out, errTrial
		}
		if qty.Float() == 0 {
			continue
		}
		side, abs := SideLong, qty.Float()
		if abs < 0 {
			side, abs = SideShort, -abs
		}
		out.PositionQty, out.PositionSide = abs, sideWord(side)
		if t.book.position(VenuePosition{Side: side, BaseQty: abs}) != nil {
			out.Foreign = true
		}
	}
	out.Flat = len(out.Standard) == 0 && len(out.Conditional) == 0 && out.PositionQty == 0
	if out.Foreign {
		return out, errors.Join(errTrial, errors.New("EXT-001 foreign or unverified exposure observed; admission is closed and the operator must resolve it"))
	}
	return out, nil
}
