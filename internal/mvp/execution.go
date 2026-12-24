package mvp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"qtrs/internal/demo"
)

// Execution and reconciliation.
//
// The order of operations is the safety property:
//
//	durable intent  ->  send  ->  reconcile  ->  confirm protection for the
//	FILLED quantity  ->  manage  ->  exit
//
// An entry is never sent before its intent is durably committed, because an
// un-recorded send cannot be reconciled after a crash. Conversely, an EXIT,
// a protection placement or a flatten is never withheld because recording
// failed: losing the audit of a protective action is much less dangerous than
// leaving exposure unmanaged, so those paths continue and the incomplete audit
// is reported honestly.

// Execution errors.
var (
	ErrIntentNotDurable  = errors.New("mvp: the entry intent is not durably confirmed, so nothing is sent")
	ErrIntentUnknown     = errors.New("mvp: the entry intent commit outcome is UNKNOWN; reconcile before sending")
	ErrUnknownAck        = errors.New("mvp: the venue acknowledgement is UNKNOWN; reconcile before any resend")
	ErrReconcileRequired = errors.New("mvp: the exchange must be reconciled before this action")
	ErrSlotOccupied      = errors.New("mvp: the single position slot is occupied, including pending or partial")
	ErrNotApproved       = errors.New("mvp: this action is not approved for QTRS-DEMO-MVP-001")
	ErrFlattenExhausted  = errors.New("mvp: the bounded emergency exit exhausted its attempts")
	ErrSessionNotFlat    = errors.New("mvp: the session cannot close while exposure or entry orders remain")
	// ErrNoStopPlanned means no protective order can be built for this
	// exposure at all. Retrying cannot change that, so the caller must flatten
	// rather than wait out the unprotected bound.
	ErrNoStopPlanned = errors.New("mvp: no valid protective stop can be built for this exposure")
)

// CommitOutcome is the durability verdict for one recording transaction.
type CommitOutcome string

const (
	// CommitCommitted means the database proved the transaction committed.
	CommitCommitted CommitOutcome = "COMMITTED"
	// CommitRejected means the database proved the transaction did NOT commit.
	CommitRejected CommitOutcome = "REJECTED"
	// CommitUnknown means the outcome cannot be proven either way.
	CommitUnknown CommitOutcome = "UNKNOWN"
)

// ClassifyCommit decides the durability verdict of a recording error.
//
// It is deliberately NOT "any PgError means rollback". Two PostgreSQL classes
// state in the standard that the outcome is unknown:
//
//	08007  transaction resolution unknown
//	40003  statement completion unknown
//
// Those are UNKNOWN. Any other explicit server error — a constraint violation,
// a syntax error, a permission error — is a proven rejection, because the
// server answered and refused. Every transport closure, EOF, reset, timeout or
// cancellation at the commit boundary is UNKNOWN, since the server may have
// committed before the acknowledgement was lost.
func ClassifyCommit(err error) CommitOutcome {
	if err == nil {
		return CommitCommitted
	}
	// pgx reports a COMMIT the server answered with ROLLBACK: proven not
	// committed.
	if errors.Is(err, pgx.ErrTxCommitRollback) {
		return CommitRejected
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "08007", "40003":
			return CommitUnknown
		}
		// 08xxx is the connection-exception class: the statement may or may
		// not have been applied.
		if strings.HasPrefix(pgErr.Code, "08") {
			return CommitUnknown
		}
		return CommitRejected
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ETIMEDOUT) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return CommitUnknown
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return CommitUnknown
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return CommitUnknown
	}
	// Anything unclassified at the commit boundary is UNKNOWN, never assumed
	// rolled back.
	return CommitUnknown
}

// VenueOutcome is what is actually known about a submitted order request.
//
// r1 had two states: exactly ErrUnknownAck, or "rejected". Everything else —
// an EOF, a reset connection, a timeout, an unclassified error from the HTTP
// layer — fell into "rejected", which RELEASED the position slot. A transport
// failure after a send proves nothing about the order: it may be live at the
// venue. Treating it as a rejection is how a system ends up with an untracked
// live order and a free slot that admits a second one.
type VenueOutcome string

const (
	// VenueApplied means the venue answered and the request took effect.
	VenueApplied VenueOutcome = "APPLIED"
	// VenueDefinitiveReject means the VENUE ITSELF answered with a typed
	// refusal: the request did not take effect and never will as sent. Only an
	// explicit, typed answer earns this.
	VenueDefinitiveReject VenueOutcome = "DEFINITIVE_REJECT"
	// VenueRetryable means the venue answered with a typed transient condition
	// — a rate limit, a temporary unavailability — and the identical request
	// may be sent again.
	VenueRetryable VenueOutcome = "RETRYABLE"
	// VenueNotSent means the request provably never left this process: a local
	// guard, a validation refusal or a policy refusal. Nothing can be live at
	// the venue, so capacity may be released.
	VenueNotSent VenueOutcome = "NOT_SENT"
	// VenueUnknown means the outcome cannot be proven. Capacity is HELD and the
	// exchange must be read before anything is resent.
	VenueUnknown VenueOutcome = "UNKNOWN"
)

// VenueRejection is a TYPED rejection from the venue: the venue answered, so
// the outcome is known. An untyped error is never promoted to this.
type VenueRejection struct {
	// Code is the venue's own error code.
	Code int
	// Message is the venue's message.
	Message string
	// Terminal states that the identical request can never succeed: an invalid
	// quantity, an unknown symbol, a rejected price. A terminal rejection is
	// never retried, because the retry is guaranteed to fail and each attempt
	// consumes the order budget.
	Terminal bool
}

func (v *VenueRejection) Error() string {
	kind := "retryable"
	if v.Terminal {
		kind = "terminal"
	}
	return fmt.Sprintf("venue %s rejection %d: %s", kind, v.Code, v.Message)
}

// ClassifyVenueError decides what is actually known after a submission failed.
//
// The default is UNKNOWN. That is the whole point: an error this code does not
// recognise is not evidence that the order was refused.
func ClassifyVenueError(err error) VenueOutcome {
	if err == nil {
		return VenueApplied
	}
	if errors.Is(err, ErrUnknownAck) {
		return VenueUnknown
	}
	// A local refusal never reached the venue.
	if errors.Is(err, ErrNotApproved) || errors.Is(err, ErrInvalidQuote) ||
		errors.Is(err, ErrInvalidMarketData) || errors.Is(err, ErrDecimal) {
		return VenueNotSent
	}
	var rej *VenueRejection
	if errors.As(err, &rej) {
		if rej.Terminal {
			return VenueDefinitiveReject
		}
		return VenueRetryable
	}
	// Everything else is a post-send opaque failure: EOF, reset, timeout,
	// cancellation or an unclassified error. The order may be live.
	return VenueUnknown
}

// sanitizedUnknownReason turns a classified-UNKNOWN venue error into a short,
// bounded tag fit for durable storage.
//
// It is built ONLY from fields that are structurally known to be free of
// request material: an HTTP status code, the venue's own numeric error code,
// or a fixed transport-stage label. It NEVER returns err.Error() or any other
// free-form text from the error chain: a transport failure is, in general,
// reported by Go's http client as a *url.Error, whose Error() method embeds
// the request URL verbatim, and that is not provably free of a signed query
// string merely because the error has already been classified as UNKNOWN.
func sanitizedUnknownReason(err error) string {
	var ve *demo.VenueError
	if errors.As(err, &ve) {
		return fmt.Sprintf("venue_http_%d_code_%d", ve.Status, ve.Code)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "transport_deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "transport_cancelled"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "transport_timeout"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "transport_dns_failed"
	}
	if errors.Is(err, demo.ErrOrderOutcomeUnknown) {
		return "venue_outcome_unknown"
	}
	if errors.Is(err, ErrUnknownAck) {
		return "unknown_ack"
	}
	return "unclassified_unknown"
}

// terminalRejectionStatus builds a short, bounded, already-sanitized status
// for a typed entry rejection or local not-sent refusal, for storage in the
// existing ENTRY_ACK row's status column.
//
// It is deliberately distinct in shape from a venue acceptance (a real venue
// status like "FILLED"/"NEW") and from an UNKNOWN outcome
// (sanitizedUnknownReason's own tags), so a reader can never confuse the
// three. It never uses a *VenueRejection's free-form Message: that text is
// built with %v over the underlying error, which is not provably free of
// request material, for the same reason sanitizedUnknownReason never uses
// err.Error(). A local refusal (VenueNotSent) is tagged NOT_SENT, never
// REJECTED_*, because it never reached the venue at all.
func terminalRejectionStatus(outcome VenueOutcome, err error) string {
	switch outcome {
	case VenueDefinitiveReject, VenueRetryable:
		var rej *VenueRejection
		code := 0
		if errors.As(err, &rej) {
			code = rej.Code
		}
		if outcome == VenueDefinitiveReject {
			return fmt.Sprintf("REJECTED_TERMINAL|%d", code)
		}
		return fmt.Sprintf("REJECTED_RETRYABLE|%d", code)
	default:
		switch {
		case errors.Is(err, ErrNotApproved):
			return "NOT_SENT|not_approved"
		case errors.Is(err, ErrInvalidQuote):
			return "NOT_SENT|invalid_quote"
		case errors.Is(err, ErrInvalidMarketData):
			return "NOT_SENT|invalid_market_data"
		case errors.Is(err, ErrDecimal):
			return "NOT_SENT|decimal_error"
		}
		return "NOT_SENT|unclassified"
	}
}

// activeOrderStatus reports whether a venue order status means the order is
// still working. A CANCELED, FILLED, EXPIRED or REJECTED order protects
// nothing, whatever it was acknowledged as when it was placed.
func activeOrderStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "NEW", "PARTIALLY_FILLED", "ACCEPTED", "WORKING", "UNTRIGGERED", "":
		return true
	default:
		return false
	}
}

// isStopOrder reports whether an order type is a HARD STOP.
//
// TAKE_PROFIT and TAKE_PROFIT_MARKET are explicitly NOT stops. A profit target
// is an order that fires when the market moves in your favour; it does nothing
// at all in the move a stop exists to survive. r1 summed both into one
// "protected quantity", so a position with a 40% stop and a 60% profit target
// reported itself fully protected.
func isStopOrder(orderType string) bool {
	t := strings.ToUpper(strings.TrimSpace(orderType))
	if strings.HasPrefix(t, "TAKE_PROFIT") {
		return false
	}
	return t == "STOP_MARKET"
}

// isTakeProfitOrder reports whether an order type is a profit target.
func isTakeProfitOrder(orderType string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(orderType)), "TAKE_PROFIT")
}

// closingSideFor is the side an order must have to REDUCE the given exposure. A
// stop on the same side as the position would increase it.
func closingSideFor(position Side) Side {
	switch position {
	case SideLong:
		return SideShort
	case SideShort:
		return SideLong
	default:
		return SideFlat
	}
}

// protectsExposure reports whether one venue order is a VALID, ACTIVE,
// CORRECTLY SIDED hard stop for the given exposure, and says why not when it is
// not.
//
// Every condition here failed somewhere in r1: a take-profit counted as a stop,
// a same-side stop counted as protection, a cancelled order stayed "confirmed",
// and a stop acknowledged with trigger price 0 was confirmed as protection
// while the planned stop was 99500.
func protectsExposure(o VenueOrder, side Side, entryPrice float64) (bool, string) {
	if !o.ReduceOnly && !o.ClosePosition {
		return false, "the order is neither reduce-only nor close-position, so it can open exposure"
	}
	if !isStopOrder(o.Type) {
		if isTakeProfitOrder(o.Type) {
			return false, "a take-profit is a profit target, not a stop: it does not fire in an adverse move"
		}
		return false, fmt.Sprintf("order type %s is not a hard stop", orUnknown(o.Type))
	}
	if o.Status == "" || !activeOrderStatus(o.Status) {
		return false, fmt.Sprintf("the order status is %s, so it is not working", orUnknown(o.Status))
	}
	if want := closingSideFor(side); want == SideFlat || o.Side != want {
		return false, fmt.Sprintf("a %s stop does not reduce %s exposure; a correctly sided stop is %s",
			orUnknown(string(o.Side)), orUnknown(string(side)), orUnknown(string(want)))
	}
	if o.StopPrice <= 0 || isNaNOrInf(o.StopPrice) {
		return false, fmt.Sprintf("the venue reports trigger price %v, which cannot stop anything",
			o.StopPrice)
	}
	// A stop must sit on the loss side of the entry. A "stop" above a long
	// entry is a profit target wearing a stop's order type.
	if entryPrice > 0 {
		if side == SideLong && o.StopPrice >= entryPrice {
			return false, fmt.Sprintf("a LONG stop at %v is at or above the entry %v, so it is not a stop",
				o.StopPrice, entryPrice)
		}
		if side == SideShort && o.StopPrice <= entryPrice {
			return false, fmt.Sprintf("a SHORT stop at %v is at or below the entry %v, so it is not a stop",
				o.StopPrice, entryPrice)
		}
	}
	return true, ""
}

// Intent is a durable record of what the engine is about to do, written BEFORE
// any order is sent.
type Intent struct {
	ValidUntil time.Time
	IntentID   string
	// ClientOrderID is a STABLE identifier used to LOOK UP an order after an
	// uncertain send. It is not treated as venue-side idempotency: the venue
	// is not assumed to reject a duplicate, so a resend is never attempted
	// without reconciling first.
	ClientOrderID string
	SessionID     string
	Symbol        string
	Side          Side
	BaseQty       float64
	StopPrice     float64
	TakeProfit    float64
	ReferencePx   float64
	// QtyExact, StopExact and TakeProfitExact are the EXACT decimal values the
	// order instruction carries. The float fields above mirror them for reports.
	QtyExact        Dec
	StopExact       Dec
	TakeProfitExact Dec
	CreatedUTC      time.Time
	DecisionNote    string
	// ProtectionSeq selects the client ids of one protective placement (see
	// protectionClientIDs). It is set by the engine, never by a caller.
	ProtectionSeq int
}

// AuditRecord is a post-hoc record of something that already happened. Writing
// it is best-effort for protective actions.
type AuditRecord struct {
	SessionID string
	IntentID  string
	Kind      string
	Detail    string
	AtUTC     time.Time
}

// Recorder is the durable recording port. The MVP ships an in-memory
// implementation and a fake that injects failures; no cloud target is written
// by this task.
type Recorder interface {
	// CommitIntent durably records an entry intent. Its error is classified
	// with ClassifyCommit, so an ambiguous commit blocks the send.
	CommitIntent(ctx context.Context, in Intent) error
	// IntentExists answers whether an intent id is already recorded, which is
	// how an UNKNOWN commit is resolved after the fact.
	IntentExists(ctx context.Context, intentID string) (bool, error)
	// RecordAudit records something that already happened. A failure never
	// stops a protective action.
	RecordAudit(ctx context.Context, rec AuditRecord) error
}

// OrderEventRecorder is the OPTIONAL order-event trail. A recorder that
// implements it receives a row for every submission and every outcome,
// including the UNKNOWN ones — which is what makes an uncertain send
// recoverable after a restart rather than a mystery.
//
// It is optional because a protective action must never be blocked by a
// recording outage: a recorder that cannot write the trail still gets the
// intent committed and the audit attempted, and the gap is REPORTED.
type OrderEventRecorder interface {
	RecordSubmission(ctx context.Context, intentID, clientOrderID string, atUTC time.Time) error
	RecordAcknowledgement(ctx context.Context, clientOrderID string, ack OrderAck, atUTC time.Time) error
	// reason is a short, already-sanitized description of why the outcome
	// is unknown (the classified venue/transport error), durably recorded
	// alongside the row so an UNKNOWN entry stays diagnosable after this
	// process exits, instead of only existing in the in-memory log.
	RecordUnknownAcknowledgement(ctx context.Context, clientOrderID, reason string, atUTC time.Time) error
	// RecordResolvedNotFoundFlat durably settles ONE entry whose acknowledgement
	// was UNKNOWN: the venue's own lookup now reports no such order, and a
	// complete reconciliation proves the account flat. It is deliberately NOT
	// the same claim as a "no wire attempt" settlement (R7UE-01/02): a wire
	// attempt for this identity genuinely happened, which is why the slot was
	// AMBIGUOUS at all, so this never says otherwise. It is idempotent: an
	// identity already resolved is a no-op, never a duplicate row.
	RecordResolvedNotFoundFlat(ctx context.Context, intentID, clientOrderID string,
		positionBaseQty float64, openOrdersForID int, atUTC time.Time) error
}

// ReconciliationRecorder is the OPTIONAL record of what the exchange actually
// held at each reconciliation.
type ReconciliationRecorder interface {
	RecordReconciliation(ctx context.Context, sessionID string, r Reconciliation) error
}

// OrderAck is the venue's answer to a submission.
// OrderOutcomeSummary is a session-scoped breakdown of every order identity
// (entry, protective, exit or cancel) by its OWN LATEST durably recorded
// outcome, built from the existing demo_order_events trail -- never a new
// table, never a new event kind. The five named buckets are mutually
// exclusive and sum to Attempted: an identity is counted exactly once, under
// whichever bucket its latest event puts it in, so repeated ACKs,
// reconciliations or a restart never double-count it.
//
// NotSent is kept separate from Rejected on purpose: a NOT_SENT identity (a
// local pre-send refusal) never reached the venue at all, so folding it into
// Rejected would fabricate a venue encounter that never happened.
//
// RESOLVED_NOT_FOUND_CURRENT_FLAT (R7UE-01/02) stays Unknown here: it proves
// the venue currently holds nothing and a wire attempt genuinely happened,
// never that the venue accepted or filled the order, so it must never move
// into Accepted or Filled.
type OrderOutcomeSummary struct {
	Attempted int
	Accepted  int
	Rejected  int
	NotSent   int
	Unknown   int
	Filled    int

	// CancelAttempted/CancelSucceeded/CancelRejected/CancelUnknown are a
	// SEPARATE breakdown of cancel OPERATIONS (CANCEL_SUBMITTED/CANCEL_ACK/
	// CANCEL_ACK_UNKNOWN), never merged into the order identity's own
	// Accepted/Rejected/Unknown/Filled bucket above. A cancellation targets
	// an EXISTING order's own client_order_id: it is an operation on that
	// identity, not a second order attempt, and whether the cancel itself
	// succeeded, was rejected, or stayed unknown is a different fact from
	// whatever the original order's own outcome is. CancelAttempted is the
	// denominator the other three sum to.
	CancelAttempted int
	CancelSucceeded int
	CancelRejected  int
	CancelUnknown   int

	// CancelNoSend counts CANCEL_ACK/CANCEL_ACK_UNKNOWN rows that resolve no
	// outstanding CANCEL_SUBMITTED (the venue's "trial absent" path records
	// CANCEL_ACK/NOT_FOUND with no preceding CANCEL_SUBMITTED and no wire
	// mutation at all; a replayed/duplicate ACK with no fresh SUBMITTED also
	// lands here). It is never folded into CancelAttempted: an attempt is a
	// wire call that actually happened, and inferring one purely from an ACK
	// row would overstate how many cancel requests were actually sent.
	CancelNoSend int

	// FillCoverageIncomplete is set when this session has at least one
	// demo_fills row (a real venue fill) that could not be durably bound to
	// any order identity: production's own fill recorder (DemoVenue.
	// recordTrades -> PGStore.RecordFill) never knows a client_order_id, so
	// a fill is bound by its proven venue_order_id instead -- and ONLY when
	// exactly one order identity in this session claims that venue_order_id.
	// An unclaimed or ambiguously-claimed (reused by more than one identity)
	// venue_order_id is never guessed onto an order: that fill quantity is
	// excluded from Filled above, and this flag says the summary is missing
	// evidence rather than reporting a complete zero.
	FillCoverageIncomplete bool

	// CancelCoverageIncomplete is set when at least one cancel outcome row
	// (CANCEL_ACK or CANCEL_ACK_UNKNOWN) could not be explained by a prior
	// CANCEL_SUBMITTED for that client and was not the venue's own proven
	// no-send evidence (CANCEL_ACK/NOT_FOUND) either -- it is folded into
	// CancelUnknown above (never fabricated into CancelAttempted or
	// CancelNoSend), but that means CancelAttempted is then a LOWER BOUND
	// on actual wire cancel attempts, not a complete count: this flag says
	// so explicitly, exactly like FillCoverageIncomplete does for fills.
	CancelCoverageIncomplete bool
}

type OrderAck struct {
	OrderID       int64
	ClientOrderID string
	Status        string
	FilledBaseQty float64
	AvgPrice      float64
	// RealizedQuote and FeeQuote are the exchange's own figures for what this
	// order actually realized and cost, when it reports them. They are booked
	// on both the session and the UTC-day accounting base.
	RealizedQuote float64
	FeeQuote      float64
}

// VenueOrder is a resting order as reconciliation sees it.
type VenueOrder struct {
	ExecutionID   int64
	OrderID       int64
	ClientOrderID string
	Side          Side
	Type          string
	Status        string
	StopPrice     float64
	OrigBaseQty   float64
	FilledBaseQty float64
	ReduceOnly    bool
	ClosePosition bool
	Conditional   bool
}

// VenuePosition is exposure as reconciliation sees it.
type VenuePosition struct {
	Side            Side
	BaseQty         float64
	EntryPrice      float64
	UnrealizedQuote float64
}

// ExecutionVenue is the order-capable port.
//
// The ONLY implementation this task ships is RefusingVenue: no real Demo
// order, test order, cancellation or protection placement is approved, so the
// production path refuses by construction. Tests drive a fake.
type ExecutionVenue interface {
	SubmitEntry(ctx context.Context, in Intent) (OrderAck, error)
	SubmitProtection(ctx context.Context, in Intent, filledBaseQty float64) (OrderAck, error)
	CancelOrder(ctx context.Context, clientOrderID string) error
	ClosePosition(ctx context.Context, side Side, baseQty float64) (OrderAck, error)
	// OpenOrders is the STANDARD open-order source.
	OpenOrders(ctx context.Context) ([]VenueOrder, error)
	// ConditionalOrders is the CONDITIONAL / algo open-order source, read as its
	// own call.
	//
	// r1 set both "standard orders seen" and "conditional orders seen" from one
	// generic OpenOrders call, so a venue plane that publishes conditional
	// orders through a different endpoint would have been reported as fully
	// reconciled while every stop was invisible. Two sources are read, and each
	// flag is set only by its own read.
	ConditionalOrders(ctx context.Context) ([]VenueOrder, error)
	Position(ctx context.Context) (VenuePosition, error)
}

// VenueIncome is an OPTIONAL extra read: realized result, fees and funding the
// exchange has booked. A venue that implements it lets the risk book carry the
// exchange's own figures instead of an estimate.
type VenueIncome interface {
	Income(ctx context.Context, since time.Time) (realized, fees, funding float64, err error)
}

// VenueOrderLookup is an OPTIONAL extra read: look an order up by its STABLE
// client order id, including recent history.
//
// This is what resolves an unknown send without resending it. r1 had no such
// path, so an uncertain entry could only be guessed at.
type VenueOrderLookup interface {
	OrderByClientID(ctx context.Context, clientOrderID string) (VenueOrder, bool, error)
}

// RefusingVenue is the production execution venue for this task: every
// mutating call fails closed. Reads are not implemented here either, so a
// caller cannot mistake it for a working venue.
type RefusingVenue struct{}

func (RefusingVenue) SubmitEntry(context.Context, Intent) (OrderAck, error) {
	return OrderAck{}, fmt.Errorf("%w: placing a real Demo entry order", ErrNotApproved)
}

func (RefusingVenue) SubmitProtection(context.Context, Intent, float64) (OrderAck, error) {
	return OrderAck{}, fmt.Errorf("%w: placing real Demo protection", ErrNotApproved)
}

func (RefusingVenue) CancelOrder(context.Context, string) error {
	return fmt.Errorf("%w: cancelling a real Demo order", ErrNotApproved)
}

func (RefusingVenue) ClosePosition(context.Context, Side, float64) (OrderAck, error) {
	return OrderAck{}, fmt.Errorf("%w: closing a real Demo position", ErrNotApproved)
}

func (RefusingVenue) OpenOrders(context.Context) ([]VenueOrder, error) {
	return nil, fmt.Errorf("%w: order reads are wired to the read-only client, not this stub", ErrNotApproved)
}

func (RefusingVenue) ConditionalOrders(context.Context) ([]VenueOrder, error) {
	return nil, fmt.Errorf("%w: conditional order reads are wired to the read-only client, not this stub",
		ErrNotApproved)
}

func (RefusingVenue) Position(context.Context) (VenuePosition, error) {
	return VenuePosition{}, fmt.Errorf("%w: position reads are wired to the read-only client", ErrNotApproved)
}

// Reconciliation is the result of reading the exchange.
type Reconciliation struct {
	AtUTC           time.Time     `json:"at_utc"`
	Position        VenuePosition `json:"position"`
	StandardSeen    bool          `json:"standard_orders_seen"`
	ConditionalSeen bool          `json:"conditional_orders_seen"`
	EntryOrders     []VenueOrder  `json:"entry_orders,omitempty"`
	Protective      []VenueOrder  `json:"protective_orders,omitempty"`
	// Orphans are protective or entry orders that belong to no tracked intent
	// and no current exposure. They are reported, never ignored.
	Orphans []VenueOrder `json:"orphan_orders,omitempty"`
	// ProtectedBaseQty is the quantity VALID HARD STOPS cover. A take-profit
	// quantity is never included.
	ProtectedBaseQty float64 `json:"protected_base_qty"`
	// TakeProfitBaseQty is the quantity profit targets cover, tracked
	// separately and never used as protection.
	TakeProfitBaseQty float64 `json:"take_profit_base_qty"`
	// StopPrice is the trigger price of the stop coverage, as the EXCHANGE
	// reports it.
	StopPrice float64 `json:"stop_price"`
	// SourcesRead names each order source that was actually read, so a partial
	// reconciliation cannot be mistaken for a complete one.
	SourcesRead []string `json:"sources_read,omitempty"`
	// RejectedProtective lists orders that looked protective but are not, with
	// the reason each one fails to protect.
	RejectedProtective []string `json:"rejected_protective,omitempty"`
	// FlatProven states that BOTH order sources and the position read agree
	// that nothing is open. An admitted FREE slot requires this.
	FlatProven bool     `json:"flat_proven"`
	Notes      []string `json:"notes,omitempty"`
}

// Engine runs one Demo MVP session.
type Engine struct {
	// settle bounds re-reads of a position that contradicts a known fill, and
	// exitFilledUTC is when a full exit was last acknowledged (position_settle.go).
	settle            positionSettle
	exitFilledUTC     time.Time
	// exitRealized is what the exits of the current position realized, from
	// their acknowledgements and before fees. Only a notice reads it.
	exitRealized float64
	entryOrderID      int64
	reductions        map[string]reductionRef
	reductionConflict bool
	identityBlocked   bool
	orphanCount       int
	incomeUnknown     bool
	stopPending       func() bool
	// entryBlockReason names why stopPending is true (r5).
	entryBlockReason func() string
	cfg              *Config
	venue            ExecutionVenue
	recorder         Recorder
	now              func() time.Time

	exposure   Exposure
	accounting Accounting
	prereq     Prerequisites
	health     Health

	// persistedIntent is the ENRICHED intent that was actually recorded for the
	// current slot. Protection is placed from this, never from a caller's copy.
	persistedIntent Intent
	// snapshot is the last market state the engine was given. When one is set,
	// the submission-time revalidation includes its readiness.
	snapshot    Snapshot
	hasSnapshot bool
	// submitMu serializes every mutating venue interaction, so a stop placement
	// and an entry send can never interleave and no two sends can race on the
	// single slot.
	submitMu sync.Mutex

	// AuditIncomplete records that at least one protective action could not be
	// recorded. It is reported, never hidden.
	AuditIncomplete []string
	// gaps persists AuditIncomplete outside this process (audit_gaps.go).
	gaps gapLedger
	// leftoverSince is when own protection was first seen on a flat account.
	leftoverSince time.Time
	// totalNet is the result since risk.total_loss_since_utc, when known.
	totalNet   float64
	totalKnown bool
	// entryGoneSince is when an ambiguous entry was first seen finished at the
	// venue while the position read flat.
	entryGoneSince time.Time
	// Events is an ordered, human-readable trace of what the engine decided.
	Events []string
	// lastError is the most recent failure, reported by /status.
	lastError string
	// haltReason latches new entries off after an emergency exit.
	haltReason string
	// readIncomplete is set by a reconciliation that could not read every
	// source. While it is set no protective order is sent blind: the exchange
	// must be read completely first, or a stop that already rests would be
	// duplicated.
	readIncomplete bool
	// latch holds TERMINAL outcomes across cycles (see latch.go).
	latch map[string]latchEntry
	// protSeq is the next protective placement sequence for the current entry.
	protSeq int
	// recovered are non-entry operations with an unknown outcome read back at
	// restart (R2-D).
	recovered []UnresolvedIntent
	// sessionFinalized is true once CloseSession has durably recorded THIS
	// session's end. It is reset only by Start, so a session that closed
	// itself automatically (stop or expiry, once flat) is never re-closed or
	// re-notified on a later cycle, and /start after it opens a genuinely new
	// session.
	sessionFinalized bool
	// sessionClosedFlat is true only when sessionFinalized was reached through
	// the FLAT branch of CloseSession: no exposure and no residual entry
	// order remain. An explicit handover also sets sessionFinalized (so it is
	// never re-attempted), but leaves this false, since it can still carry
	// live exposure under management — callers that need to know whether the
	// session actually ended flat, rather than merely ended, must check this,
	// not sessionFinalized alone.
	sessionClosedFlat bool
	// stoppedByCommand is true once the Owner's /stop has actually been
	// issued (set only at Stop, the /stop command's call site), as opposed
	// to a durable ControlStopped reached for an unrelated reason (a fresh
	// restart that starts STOPPED by design to adopt an existing position,
	// an incomplete audit, an identity block, and so on). Per the Owner's
	// §4 requirement, a commanded /stop must eventually close out existing
	// exposure WITHOUT requiring the AI, rather than hold it open
	// indefinitely; those other ControlStopped causes must not — they are
	// reconciling or awaiting a deliberate /start, not shutting down. It is
	// reset only by Start, alongside sessionFinalized.
	stoppedByCommand bool
}

// NewEngine builds an engine. The venue and the recorder are injected, so the
// production wiring can refuse while a test drives a fake.
func NewEngine(cfg *Config, venue ExecutionVenue, rec Recorder, now func() time.Time) (*Engine, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: the engine needs the runtime policy", ErrConfigInvalid)
	}
	if venue == nil || rec == nil {
		return nil, errors.New("mvp: the engine needs a venue and a recorder")
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	e := &Engine{
		cfg: cfg, venue: venue, recorder: rec, now: now,
		exposure: Exposure{State: SlotFree, Side: SideFlat},
		// A restart begins STOPPED. Exposure is still reconciled and managed.
		health: Health{ControlState: ControlStopped},
		settle: positionSettleFor(venue),
	}
	if v, ok := venue.(*DemoVenue); ok {
		v.reducing = e.reductionEvent
	}
	return e, nil
}

func (e *Engine) logf(f string, a ...any) { e.Events = append(e.Events, fmt.Sprintf(f, a...)) }

// fail records a failure for /status and returns it unchanged.
func (e *Engine) fail(err error) error {
	if err != nil {
		e.lastError = err.Error()
	}
	return err
}

// fixtureSendAllowed is the ONLY exception to "a non-durable repository never
// backs a send": an explicit rolled-back fixture store over the in-process
// simulated venue. A fixture store never backs a real venue adapter.
func fixtureSendAllowed(pg *PGStore, v ExecutionVenue) bool {
	if !pg.AllowFixtureSends {
		return false
	}
	_, sim := v.(*SimVenue)
	return sim
}

// Exposure returns the current slot.
func (e *Engine) Exposure() Exposure { return e.exposure }

// Accounting returns the current accounting state.
func (e *Engine) Accounting() Accounting { return e.accounting }

// Health returns the current operational state.
func (e *Engine) Health() Health { return e.health }

// SetHealth replaces the operational state (feed, AI, database, control).
//
// A new health sample cannot repair a gap in this engine’s audit trail.
func (e *Engine) SetHealth(h Health) {
	if len(e.AuditIncomplete) > 0 {
		h.DatabaseAvailable = false
	}
	e.health = h
}

// SetAccounting replaces the accounting state.
func (e *Engine) SetAccounting(a Accounting) { e.accounting = a }

// SetPrerequisites replaces the verified account prerequisites.
func (e *Engine) SetPrerequisites(p Prerequisites) { e.prereq = p }

// Prerequisites returns the verified account prerequisites.
func (e *Engine) Prerequisites() Prerequisites { return e.prereq }

// DurableRecording reports whether the recorder in use is actually DURABLE.
//
// This exists because r1's status implied durability that the in-memory store
// could not provide. A store that lives in this process loses everything a
// crash was supposed to leave behind, and saying otherwise in a status report
// is the kind of claim that gets believed in an incident.
func (e *Engine) DurableRecording() bool {
	d, ok := e.recorder.(interface{ Durable() bool })
	return ok && d.Durable()
}

// LastError is the most recent failure the engine recorded, for /status.
func (e *Engine) LastError() string { return e.lastError }

// ExposureManagementState says what the engine is currently doing about
// exposure, in one phrase an Owner can act on.
func (e *Engine) ExposureManagementState() string {
	switch {
	case e.exposure.EmergencyUnresolved:
		return "EMERGENCY_UNRESOLVED"
	case e.exposure.State == SlotAmbiguous:
		return "AWAITING_RECONCILIATION"
	case e.exposure.FilledBaseQty <= 0:
		return "NO_EXPOSURE"
	case !e.exposure.Protection.UnreadSince.IsZero():
		return "STOP_UNREADABLE"
	case !e.exposure.Protection.Covers(e.exposure.FilledBaseQty):
		return "EMERGENCY_UNPROTECTED"
	case e.exposure.State == SlotClosing:
		return "CLOSING"
	default:
		return "PROTECTED"
	}
}

// SetSnapshot gives the engine the current market state, so the gate it
// revalidates at submission is the full gate and not a subset.
func (e *Engine) SetSnapshot(s Snapshot) { e.snapshot, e.hasSnapshot = s, true }

// Snapshot returns the last market state the engine was given.
func (e *Engine) Snapshot() (Snapshot, bool) { return e.snapshot, e.hasSnapshot }

// PersistedIntent returns the enriched intent recorded for the current slot.
func (e *Engine) PersistedIntent() Intent { return e.persistedIntent }

// CurrentGate recomputes the authoritative gate from the engine's own current
// state. This is what /status reports and what the submission revalidates
// against: one computation, one source of truth.
func (e *Engine) CurrentGate() Gate {
	s := e.snapshot
	if !e.hasSnapshot {
		s = Snapshot{Readiness: Readiness{ReadyForNewEntry: false, Blockers: []string{
			"no market snapshot has been supplied to the engine, so readiness is UNKNOWN and fails closed"}}}
	}
	if e.hasSnapshot && !s.LastClosedCloseUTC.IsZero() && e.now().Sub(s.LastClosedCloseUTC) > *e.cfg.Risk.MaxDataAge {
		s.Readiness.ReadyForNewEntry = false
		s.Readiness.Blockers = []string{"stale snapshot"}
	}
	g := EvaluateGate(e.cfg, s, e.exposure, e.accounting, e.prereq, e.health, e.now().UTC())
	if e.identityBlocked {
		g.NewEntryAllowed = false
		g.EntryBlockers = append(g.EntryBlockers, "unresolved recovery identity: handover required")
	}
	if why := e.totalLossBlocker(); why != "" {
		g.NewEntryAllowed = false
		g.EntryBlockers = append(g.EntryBlockers, why)
	}
	if e.orphanCount > 0 || e.incomeUnknown {
		g.NewEntryAllowed = false
		g.EntryBlockers = append(g.EntryBlockers, "unresolved orders or incomplete income")
	}
	if e.stopPending != nil && e.stopPending() {
		g.NewEntryAllowed = false
		why := "a /stop is pending"
		if e.entryBlockReason != nil {
			why = e.entryBlockReason()
		}
		g.EntryBlockers = append(g.EntryBlockers, why)
	}
	if b := e.recoveredBlocker(); b != "" {
		g.NewEntryAllowed = false
		g.EntryBlockers = append(g.EntryBlockers, b)
	}
	return g
}

// revalidateAtSubmission recomputes the gate immediately before a send and
// refuses when anything has changed since the decision was made.
func (e *Engine) revalidateAtSubmission() error {
	g := e.CurrentGate()
	if g.NewEntryAllowed {
		return nil
	}
	return fmt.Errorf("mvp: the risk gate refused the entry at the moment of submission, after the "+
		"decision was made: %s", strings.Join(g.EntryBlockers, "; "))
}

// Reconcile reads the exchange and rebuilds the local view of exposure.
//
// It reads positions AND orders, classifies standard against conditional,
// detects orphans and measures the protected quantity. It is the only way an
// AMBIGUOUS slot is resolved and the only way capacity is released.
func (e *Engine) Reconcile(ctx context.Context) (Reconciliation, error) {
	r := Reconciliation{AtUTC: e.now().UTC()}
	pos, err := e.readPosition(ctx)
	if err != nil {
		e.invalidateIncompleteRead(nil, r.AtUTC)
		return r, fmt.Errorf("reconcile position: %w", err)
	}
	r.Position = pos

	// BOTH order sources are read, each by its OWN call, and each "seen" flag
	// is set only by the call that actually succeeded.
	standard, serr := e.venue.OpenOrders(ctx)
	if serr != nil {
		e.invalidateIncompleteRead(&pos, r.AtUTC)
		return r, fmt.Errorf("reconcile standard orders: %w", serr)
	}
	r.StandardSeen = true
	r.SourcesRead = append(r.SourcesRead, "standard_open_orders")

	conditional, cerr := e.venue.ConditionalOrders(ctx)
	if cerr != nil {
		// The position and the standard orders are known, but the conditional
		// source is not. That is an INCOMPLETE reconciliation: the position that
		// WAS read is applied, and every earlier coverage claim is withdrawn.
		r.Notes = append(r.Notes, fmt.Sprintf(
			"the conditional order source could not be read (%v), so protection cannot be proven", cerr))
		e.invalidateIncompleteRead(&pos, r.AtUTC)
		return r, fmt.Errorf("reconcile conditional orders: %w", cerr)
	}
	e.readIncomplete = false
	r.ConditionalSeen = true
	r.SourcesRead = append(r.SourcesRead, "conditional_open_orders")

	// Merge the two sources, de-duplicating by order identity so an order
	// published by both endpoints is counted once.
	orders := make([]VenueOrder, 0, len(standard)+len(conditional))
	seen := map[string]bool{}
	key := func(o VenueOrder) string { return fmt.Sprintf("%d|%s", o.OrderID, o.ClientOrderID) }
	for _, o := range standard {
		if !seen[key(o)] {
			seen[key(o)] = true
			orders = append(orders, o)
		}
	}
	onlyConditional := 0
	for _, o := range conditional {
		if !seen[key(o)] {
			seen[key(o)] = true
			orders = append(orders, o)
			onlyConditional++
		}
	}
	if onlyConditional > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf(
			"%d order(s) appear ONLY in the conditional source; reading the standard source alone would "+
				"have missed them", onlyConditional))
	}

	// Classify. Stop coverage counts HARD STOPS ONLY, correctly sided, active
	// and with a usable trigger price; everything else is recorded with the
	// reason it does not protect.
	for _, o := range orders {
		if !o.ReduceOnly && !o.ClosePosition {
			r.EntryOrders = append(r.EntryOrders, o)
			continue
		}
		r.Protective = append(r.Protective, o)
		if isTakeProfitOrder(o.Type) && activeOrderStatus(o.Status) {
			if o.ClosePosition {
				r.TakeProfitBaseQty = maxFloat(r.TakeProfitBaseQty, pos.BaseQty)
			} else {
				r.TakeProfitBaseQty += maxFloat(o.OrigBaseQty-o.FilledBaseQty, 0)
			}
		}
		ok, why := protectsExposure(o, pos.Side, pos.EntryPrice)
		if ok && e.exposure.PlannedStopPrice > 0 && o.StopPrice != e.exposure.PlannedStopPrice {
			ok = false
			why = "trigger differs from recorded plan"
		}
		if !ok {
			r.RejectedProtective = append(r.RejectedProtective,
				fmt.Sprintf("order %s (%s): %s", orUnknown(o.ClientOrderID), orUnknown(o.Type), why))
			continue
		}
		if o.ClosePosition {
			// A close-position stop covers whatever the position is.
			r.ProtectedBaseQty = maxFloat(r.ProtectedBaseQty, pos.BaseQty)
		} else {
			r.ProtectedBaseQty += maxFloat(o.OrigBaseQty-o.FilledBaseQty, 0)
		}
		if r.StopPrice <= 0 || o.StopPrice < r.StopPrice {
			// The WORST (nearest-to-adverse) trigger is reported for a LONG; for
			// a SHORT the first usable one. Either way it is the exchange's own
			// number, never the plan's.
			r.StopPrice = o.StopPrice
		}
	}

	// An order that protects nothing, or an entry order with no intent, is an
	// orphan. Both are reported.
	for _, o := range orders {
		if !activeOrderStatus(o.Status) {
			continue
		}
		switch {
		case (o.ReduceOnly || o.ClosePosition) && pos.BaseQty <= 0:
			r.Orphans = append(r.Orphans, o)
		case !o.ReduceOnly && !o.ClosePosition && o.ClientOrderID != e.exposure.ClientID:
			r.Orphans = append(r.Orphans, o)
		}
	}
	e.orphanCount = len(r.Orphans)
	if len(r.Orphans) > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf(
			"%d orphan order(s) found: they belong to no tracked intent or protect no exposure", len(r.Orphans)))
	}
	// FLAT IS PROVEN, NOT ASSUMED: no position, and no working order in EITHER
	// source. This is the only basis on which the slot may be admitted FREE.
	working := 0
	for _, o := range orders {
		if activeOrderStatus(o.Status) {
			working++
		}
	}
	r.FlatProven = pos.BaseQty <= 0 && working == 0
	e.noteLeftovers(r)

	// The exchange's own unrealized figure reaches the risk book here. r1 left
	// the risk book at 0 while the venue showed -100, so the loss limits were
	// measured against a number that never moved.
	e.accounting.UnrealizedQuote = 0
	if pos.BaseQty > 0 && !isNaNOrInf(pos.UnrealizedQuote) {
		e.accounting.UnrealizedQuote = pos.UnrealizedQuote
	}
	// Realized result, fees and funding come from the exchange when the venue
	// publishes them, on both the session and the day base.
	//
	// The SESSION window and the UTC-DAY window are read SEPARATELY. One figure
	// cannot serve two limits with different windows: that is the same mistake
	// as reading one LossQuote for both the daily and the session bound.
	if inc, ok := e.venue.(VenueIncome); ok {
		sessionFrom := e.accounting.SessionStartUTC
		if sessionFrom.IsZero() {
			sessionFrom = r.AtUTC
		}
		dayFrom := r.AtUTC.Truncate(24 * time.Hour)
		failed := false
		if realized, fees, funding, ierr := inc.Income(ctx, sessionFrom); ierr == nil {
			// The exchange figures are AUTHORITATIVE and REPLACE the local
			// running totals rather than being added to them.
			e.accounting.RealizedQuote, e.accounting.FeesQuote, e.accounting.FundingQuote =
				realized, fees, funding
		} else {
			failed = true
			r.Notes = append(r.Notes, fmt.Sprintf("the exchange session income read failed (%v)", ierr))
		}
		if realized, fees, funding, ierr := inc.Income(ctx, dayFrom); ierr == nil {
			e.accounting.DayRealizedQuote, e.accounting.DayFeesQuote, e.accounting.DayFundingQuote =
				realized, fees, funding
		} else {
			failed = true
			r.Notes = append(r.Notes, fmt.Sprintf("the exchange daily income read failed (%v)", ierr))
		}
		e.incomeUnknown = failed
		if failed {
			e.health.ControlState = ControlStopped
			e.AuditIncomplete = append(e.AuditIncomplete,
				"an exchange income read failed during reconciliation, so a realized, fee or funding "+
					"figure may be incomplete")
		}
	}

	e.readTotalLoss(ctx)

	// Rebuild the slot from the exchange, which is the authority.
	prev := e.exposure
	switch {
	case pos.BaseQty > 0:
		e.exposure.State = SlotFilled
		e.exposure.Side = pos.Side
		e.exposure.FilledBaseQty = pos.BaseQty
		e.exposure.EntryPrice = pos.EntryPrice
		e.exposure.PendingBaseQty = 0
		for _, o := range r.EntryOrders {
			e.exposure.PendingBaseQty += o.OrigBaseQty - o.FilledBaseQty
		}
		if e.exposure.PendingBaseQty > 0 {
			e.exposure.State = SlotPartiallyFilled
		}
		if e.exposure.OpenedUTC.IsZero() {
			e.exposure.OpenedUTC = r.AtUTC
		}
		if e.exposure.PositionID == "" {
			// An identity for the exposure, so a management decision, a fill and
			// a recorded audit can be correlated to this position and no other.
			e.exposure.PositionID = fmt.Sprintf("pos-%s-%s-%d", orUnknown(e.accounting.SessionID),
				pos.Side, r.AtUTC.UnixMilli())
		}
	case len(r.EntryOrders) > 0:
		e.exposure.State = SlotPending
		e.exposure.FilledBaseQty = 0
		e.exposure.PendingBaseQty = 0
		for _, o := range r.EntryOrders {
			e.exposure.PendingBaseQty += o.OrigBaseQty - o.FilledBaseQty
			e.exposure.Side = o.Side
			e.exposure.ClientID = o.ClientOrderID
		}
	default:
		// The slot is admitted FREE only when flatness is PROVEN by the position
		// read AND both order sources. Otherwise the previous state is kept and
		// the discrepancy is reported: an unproven flat is exactly how an
		// untracked live order gets a free slot to work with.
		if r.FlatProven && prev.State != SlotAmbiguous {
			e.exposure = Exposure{State: SlotFree, Side: SideFlat}
		} else {
			r.Notes = append(r.Notes, fmt.Sprintf(
				"the venue reports no position and no entry order, but flatness is not proven "+
					"(%d orphan order(s) still working); the slot stays %s",
				len(r.Orphans), prev.State))
			e.exposure.PendingBaseQty, e.exposure.FilledBaseQty = 0, 0
		}
	}
	// Protection is confirmed ONLY from valid stop coverage read back from the
	// exchange. Note what is NOT here: an acknowledgement. An ACK says a request
	// was accepted at one instant; only a read says an order is resting now.
	e.exposure.Protection.StopConfirmed = false
	e.exposure.Protection.TakeProfitConfirmed = false
	e.exposure.Protection.StopOrderIDs = nil
	for _, o := range r.Protective {
		if ok, _ := protectsExposure(o, pos.Side, pos.EntryPrice); ok && (e.exposure.PlannedStopPrice == 0 || e.exposure.PlannedStopPrice == o.StopPrice) {
			e.exposure.Protection.StopConfirmed = true
			e.exposure.Protection.StopOrderIDs = append(e.exposure.Protection.StopOrderIDs,
				orUnknown(o.ClientOrderID))
		}
		if isTakeProfitOrder(o.Type) && activeOrderStatus(o.Status) {
			e.exposure.Protection.TakeProfitConfirmed = true
		}
	}
	e.exposure.Protection.CoveredBaseQty = r.ProtectedBaseQty
	e.exposure.Protection.TakeProfitBaseQty = r.TakeProfitBaseQty
	e.exposure.Protection.StopPrice = r.StopPrice
	e.exposure.Protection.LastVerifiedUTC = r.AtUTC
	e.exposure.Protection.UnreadSince = time.Time{}
	e.exposure.UnrealizedQuote = e.accounting.UnrealizedQuote
	if len(r.RejectedProtective) > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf(
			"%d order(s) look protective but do not protect: %s", len(r.RejectedProtective),
			strings.Join(r.RejectedProtective, "; ")))
	}
	if e.exposure.FilledBaseQty > 0 && !e.exposure.Protection.Covers(e.exposure.FilledBaseQty) {
		if e.exposure.Protection.UnprotectedSince.IsZero() {
			e.exposure.Protection.UnprotectedSince = unprotectedOrigin(prev, e.exposure.FilledBaseQty, r.AtUTC)
		}
	} else {
		e.exposure.Protection.UnprotectedSince = time.Time{}
	}
	for _, o := range r.Protective {
		e.noteProtectionID(o.ClientOrderID)
	}
	e.pruneLatches(ctx, r)
	e.resolveRecovered(ctx)
	e.exposure.ReconciledUTC = r.AtUTC
	e.prereq.ReconciledUTC = r.AtUTC
	e.prereq.StandardOrdersSeen = r.StandardSeen
	e.prereq.ConditionalOrdersSeen = r.ConditionalSeen
	// What the exchange actually held is RECORDED, when the recorder supports
	// it. A reconciliation nobody wrote down cannot later answer "what did we
	// believe, and when".
	if rec, ok := e.recorder.(ReconciliationRecorder); ok && e.accounting.SessionID != "" {
		if err := rec.RecordReconciliation(ctx, e.accounting.SessionID, r); err != nil {
			if _, pg := rec.(*PGStore); pg {
				e.health.DatabaseAvailable = false
			}
			e.AuditIncomplete = append(e.AuditIncomplete,
				fmt.Sprintf("the reconciliation at %s was not recorded: %v",
					r.AtUTC.Format(time.RFC3339), err))
		}
	}
	e.logf("reconciled: slot %s -> %s, filled %.8f, pending %.8f, protected %.8f, orphans %d",
		prev.State, e.exposure.State, e.exposure.FilledBaseQty, e.exposure.PendingBaseQty,
		r.ProtectedBaseQty, len(r.Orphans))
	return r, nil
}

// unprotectedOrigin is when an exposure that is not covered NOW became
// uncovered, judged conservatively. When the previous state was a VERIFIED
// coverage of a smaller quantity and the position has since grown, nothing
// proves when the growth happened, so the unprotected clock starts at the last
// verification and not at this read. A growth discovered late therefore counts
// against the unprotected bound instead of restarting it.
func unprotectedOrigin(prev Exposure, filled float64, at time.Time) time.Time {
	if !prev.Protection.UnprotectedSince.IsZero() {
		return prev.Protection.UnprotectedSince
	}
	grew := filled > prev.Protection.CoveredBaseQty+1e-12
	if grew && prev.Protection.StopConfirmed && !prev.Protection.LastVerifiedUTC.IsZero() &&
		prev.Protection.LastVerifiedUTC.Before(at) {
		return prev.Protection.LastVerifiedUTC
	}
	return at
}

// invalidateIncompleteRead applies what an INCOMPLETE reconciliation did learn
// and withdraws every coverage claim it could not re-prove.
//
// r2 returned early on a failed order read and kept the previous "protected"
// state, so a position read that showed growth was discarded and the stale
// coverage stayed reported as protection. A read that cannot see the orders
// cannot confirm a stop: the coverage becomes unqualified, the order sources
// are marked unseen, and the unprotected clock runs.
func (e *Engine) invalidateIncompleteRead(pos *VenuePosition, at time.Time) {
	e.readIncomplete = true
	prev := e.exposure
	if pos != nil && pos.BaseQty > 0 {
		e.exposure.Side = pos.Side
		e.exposure.FilledBaseQty = pos.BaseQty
		if pos.EntryPrice > 0 {
			e.exposure.EntryPrice = pos.EntryPrice
		}
		switch e.exposure.State {
		case SlotAmbiguous, SlotClosing, SlotPartiallyFilled:
		default:
			e.exposure.State = SlotFilled
		}
		if e.exposure.OpenedUTC.IsZero() {
			e.exposure.OpenedUTC = at
		}
	}
	stopKept := prev.State == SlotFilled && prev.FilledBaseQty > 0 && prev.PendingBaseQty <= 0 &&
		(prev.Protection.Covers(prev.FilledBaseQty) || !prev.Protection.UnreadSince.IsZero()) &&
		e.exposure.Side == prev.Side && e.exposure.FilledBaseQty <= prev.FilledBaseQty+1e-12
	e.exposure.Protection.StopConfirmed = false
	e.exposure.Protection.TakeProfitConfirmed = false
	e.exposure.Protection.StopOrderIDs = nil
	e.exposure.Protection.CoveredBaseQty = 0
	e.exposure.Protection.TakeProfitBaseQty = 0
	if !stopKept {
		e.exposure.Protection.UnreadSince = time.Time{}
	} else if e.exposure.Protection.UnreadSince.IsZero() {
		e.exposure.Protection.UnreadSince = at
	}
	if !stopKept && e.exposure.FilledBaseQty > 0 && e.exposure.Protection.UnprotectedSince.IsZero() {
		e.exposure.Protection.UnprotectedSince = unprotectedOrigin(prev, e.exposure.FilledBaseQty, at)
	}
	e.prereq.StandardOrdersSeen = false
	e.prereq.ConditionalOrdersSeen = false
	e.logf("reconciliation INCOMPLETE at %s: coverage is unqualified, filled %.8f is treated as unprotected",
		at.Format(time.RFC3339), e.exposure.FilledBaseQty)
}

// Start handles /start: it reconciles positions AND orders — standard,
// conditional and orphan — before admitting any new entry.
func (e *Engine) Start(ctx context.Context, sessionID string) (Reconciliation, error) {
	r, err := e.Reconcile(ctx)
	if err != nil {
		// A failed reconciliation never admits entries, and never stops
		// management of what may already exist.
		e.health.ControlState = ControlStopped
		return r, fmt.Errorf("%w: %v", ErrReconcileRequired, err)
	}
	// Reconcile existing exposure first, even when admission is latched off.
	if len(e.AuditIncomplete) > 0 {
		e.health.ControlState = ControlStopped
		return r, fmt.Errorf("%w: the recording of %v is incomplete, so no new entry is admitted; "+
			"exposure management, protection and exits stay active", ErrRecorderUnavailable,
			e.AuditIncomplete)
	}
	e.health.ControlState = ControlStarted
	e.health.SessionExpired = false
	e.sessionFinalized = false
	e.sessionClosedFlat = false
	e.stoppedByCommand = false
	e.accounting.SessionID = sessionID
	e.accounting.SessionStartUTC = e.now().UTC()
	// A NEW session starts with a clean SESSION base. The UTC-day base is NOT
	// touched: a new session does not forgive the day's losses, and a new day
	// does not forgive the session's.
	e.accounting.OrdersSession = 0
	e.accounting.EntryOrdersSession = 0
	e.accounting.ProtectiveOrdersSess = 0
	e.accounting.AICallsSession = 0
	e.accounting.AITokensSession = 0
	e.accounting.RealizedQuote = 0
	e.accounting.FeesQuote = 0
	e.accounting.FundingQuote = 0
	if e.accounting.UTCDay == "" {
		e.accounting.UTCDay = e.now().UTC().Format("2006-01-02")
	}
	e.logf("session %s started after reconciliation", sessionID)
	return r, nil
}

// Stop sets the durable ControlStopped state. It is called from several
// places beyond the Owner's own /stop command (an audit failure on /start,
// EXT-001's terminal stage, shutdown safety, and more) — none of which mean
// "the Owner asked to end this deployment", so Stop itself must never set
// stoppedByCommand; only the /stop command's own call site (Controller.handle)
// does that. new entries stop immediately; exposure management is unaffected
// here — its own deterministic, AI-independent closure, when due, is driven
// separately by stoppedByCommand/SessionExpired in the runtime's cycle.
func (e *Engine) Stop() {
	e.submitMu.Lock()
	defer e.submitMu.Unlock()
	e.health.ControlState = ControlStopped
	e.logf("session stopped: new entries are blocked")
}

// CloseSession checks that a session may end: either confirmed flat with no
// residual entry order, or an explicit handover.
func (e *Engine) CloseSession(ctx context.Context, explicitHandover bool) error {
	r, err := e.Reconcile(ctx)
	if err != nil {
		return fmt.Errorf("%w: the exchange state could not be confirmed at session close: %v",
			ErrReconcileRequired, err)
	}
	flat := r.FlatProven && e.exposure.State != SlotAmbiguous
	if db, ok := e.recorder.(*PGStore); ok && (flat || explicitHandover) {
		if err := db.CloseSession(ctx, e.accounting.SessionID, e.now(), flat, explicitHandover); err != nil {
			e.health.ControlState = ControlStopped
			e.auditFailure("close")
			return err
		}
	}
	switch {
	case flat:
		e.health.ControlState = ControlStopped
		e.sessionFinalized = true
		e.sessionClosedFlat = true
		e.logf("session closed flat: no exposure and no residual entry order")
		return nil
	case explicitHandover:
		e.health.ControlState = ControlStopped
		e.sessionFinalized = true
		e.logf("session closed with an EXPLICIT HANDOVER: exposure %.8f and %d entry order(s) remain and "+
			"stay under management", r.Position.BaseQty, len(r.EntryOrders))
		return nil
	default:
		return fmt.Errorf("%w: exposure %.8f, entry orders %d; close flat or hand over explicitly",
			ErrSessionNotFlat, r.Position.BaseQty, len(r.EntryOrders))
	}
}

// OpenEntry performs the whole guarded entry sequence.
//
// The order is the point: the intent is durably committed FIRST, and an
// ambiguous commit blocks the send until it is resolved by reading back the
// intent. The send's acknowledgement is then classified, and an UNKNOWN
// acknowledgement forces reconciliation before anything is resent.
func (e *Engine) OpenEntry(ctx context.Context, plan SubmissionPlan, gate Gate, in Intent) error {
	e.submitMu.Lock()
	defer e.submitMu.Unlock()
	if !gate.NewEntryAllowed {
		return fmt.Errorf("mvp: the risk gate refused a new entry: %s", strings.Join(gate.EntryBlockers, "; "))
	}
	// The single slot is checked first, so a second entry is refused with the
	// specific reason rather than a general gate refusal.
	if e.exposure.State.HoldsCapacity() {
		return e.fail(fmt.Errorf("%w: state %s", ErrSlotOccupied, e.exposure.State))
	}
	// THE GATE IS REVALIDATED HERE, AT THE SUBMISSION.
	//
	// The gate passed in was computed earlier, from state that may since have
	// changed. In r1 a positive gate value was sufficient, so a decision
	// computed before /stop still sent an order after it. A gate is a snapshot
	// of permission, not permission itself.
	if err := e.revalidateAtSubmission(); err != nil {
		return e.fail(err)
	}
	if plan.QtyExact.Sign() <= 0 || plan.StopExact.Sign() <= 0 {
		return fmt.Errorf("mvp: the submission plan carries no exact quantity or stop price, so nothing "+
			"is sent (qty=%s stop=%s)", plan.QtyExact, plan.StopExact)
	}
	// The intent is ENRICHED here and this enriched form is what is persisted
	// and what every later step reads. r1 enriched only a local value copy, so
	// the caller's Intent — still carrying stop price 0 — was what protection
	// was later placed from.
	in.Side, in.BaseQty = plan.Side, plan.BaseQty
	in.StopPrice, in.TakeProfit, in.ReferencePx = plan.StopPrice, plan.TakeProfit, plan.ReferencePx
	in.QtyExact, in.StopExact, in.TakeProfitExact = plan.QtyExact, plan.StopExact, plan.TakeProfitExact
	in.CreatedUTC = e.now().UTC()

	// 0. A repository that cannot commit on its own never backs a send. r2
	//    accepted a store over a caller-owned transaction as durable, so an
	//    order could leave while its intent existed only in a transaction that
	//    was later rolled back (R2-B).
	if pg, ok := e.recorder.(*PGStore); ok && !pg.Durable() && !fixtureSendAllowed(pg, e.venue) {
		e.logf("intent %s not recorded: the repository is inside a caller-owned transaction and cannot "+
			"commit; nothing was sent", in.IntentID)
		return e.fail(fmt.Errorf("%w: the repository cannot commit independently", ErrIntentNotDurable))
	}
	// 1. Durable intent BEFORE the send.
	err := e.recorder.CommitIntent(ctx, in)
	switch ClassifyCommit(err) {
	case CommitCommitted:
	case CommitRejected:
		e.logf("intent %s rejected by the recorder; nothing was sent", in.IntentID)
		return fmt.Errorf("%w: the recorder refused the intent", ErrIntentNotDurable)
	case CommitUnknown:
		// Resolve by reading the intent back. Only a proven absence allows a
		// retry; an unresolvable outcome blocks the send.
		e.exposure.State = SlotIntentDurable
		e.exposure.IntentID = in.IntentID
		exists, rerr := e.recorder.IntentExists(ctx, in.IntentID)
		if rerr != nil {
			e.logf("intent %s commit UNKNOWN and unresolvable; the send is blocked", in.IntentID)
			return fmt.Errorf("%w: %v", ErrIntentUnknown, rerr)
		}
		if !exists {
			e.exposure = Exposure{State: SlotFree, Side: SideFlat}
			e.logf("intent %s commit UNKNOWN but proven absent; nothing was sent", in.IntentID)
			return fmt.Errorf("%w: the commit did not take effect", ErrIntentNotDurable)
		}
		if _, pg := e.recorder.(*PGStore); pg {
			return ErrIntentUnknown
		}
		e.exposure = Exposure{State: SlotFree, Side: SideFlat}
		e.logf("intent %s commit UNKNOWN but proven present; the send may proceed", in.IntentID)
	}

	if err := e.revalidateAtSubmission(); err != nil {
		return err
	}
	e.exposure.State = SlotIntentDurable
	e.exposure.IntentID = in.IntentID
	e.exposure.ClientID = in.ClientOrderID
	e.exposure.Side = plan.Side
	e.exposure.PendingBaseQty = plan.BaseQty
	e.exposure.OpenedUTC = in.CreatedUTC
	// The persisted protective prices live on the exposure, so protection is
	// placed from what was recorded, not from a caller's copy.
	e.exposure.PlannedStopPrice = plan.StopPrice
	e.exposure.PlannedTakeProfit = plan.TakeProfit
	e.persistedIntent = in
	e.entryOrderID = 0
	e.reductions = nil
	e.reductionConflict = false
	e.protSeq = 0

	// 2. Send. The slot already holds capacity, so a crash here still leaves a
	//    reconcilable record. The SUBMISSION is recorded first, so a crash
	//    between this line and the acknowledgement leaves a row that says an
	//    order was sent and its outcome is not yet known.
	e.noteOrderEvent(ctx, "the entry submission", func(r OrderEventRecorder) error {
		return r.RecordSubmission(ctx, in.IntentID, in.ClientOrderID, e.now().UTC())
	})
	if (e.stopPending != nil && e.stopPending()) || ctx.Err() != nil || (!in.ValidUntil.IsZero() && !e.now().Before(in.ValidUntil)) || !e.health.DatabaseAvailable {
		e.health.ControlState = ControlStopped
		return e.fail(ErrReconcileRequired)
	}
	e.exitFilledUTC = time.Time{}
	ack, serr := e.venue.SubmitEntry(ctx, in)
	e.accounting.RecordOrderAttempt(false)
	// The send has happened. What it produced is recorded even when the
	// process context ended during the send: dropping the acknowledgement of
	// a fill because shutdown began is how r3 lost track of it (R3-01).
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultShutdownSafetyBound)
	defer rcancel()
	if serr != nil {
		switch ClassifyVenueError(serr) {
		case VenueUnknown:
			e.exposure.State = SlotAmbiguous
			e.noteOrderEvent(rctx, "the UNKNOWN entry outcome", func(r OrderEventRecorder) error {
				return r.RecordUnknownAcknowledgement(rctx, in.ClientOrderID, sanitizedUnknownReason(serr), e.now().UTC())
			})
			e.logf("entry %s outcome UNKNOWN (%v): the slot is AMBIGUOUS, capacity is HELD, and the "+
				"exchange must be read before any resend", in.ClientOrderID, serr)
			if errors.Is(serr, ErrUnknownAck) {
				return ErrUnknownAck
			}
			return fmt.Errorf("%w: the send failed with an opaque error after it left this process (%v), "+
				"so the order may be live", ErrUnknownAck, serr)
		case VenueDefinitiveReject, VenueRetryable, VenueNotSent:
			// Only a TYPED venue answer, or proof that nothing was sent,
			// releases the slot -- and only once that answer is itself
			// DURABLE. A rejection released in memory only, with no
			// terminal row distinct from an accepted ACK or an UNKNOWN
			// outcome, is invisible to Recover after a restart: the
			// submission row is the only trace, so the identity still
			// looks unresolved (OEF-01).
			outcome := ClassifyVenueError(serr)
			status := terminalRejectionStatus(outcome, serr)
			var recErr error
			if rec, ok := e.recorder.(OrderEventRecorder); ok {
				recErr = rec.RecordAcknowledgement(rctx, in.ClientOrderID, OrderAck{ClientOrderID: in.ClientOrderID, Status: status}, e.now().UTC())
			}
			if recErr != nil {
				if _, pg := e.recorder.(*PGStore); pg {
					e.health.DatabaseAvailable = false
				}
				e.AuditIncomplete = append(e.AuditIncomplete,
					fmt.Sprintf("the typed rejection outcome for %s was not recorded: %v", in.ClientOrderID, recErr))
				// The outcome is not durable: the slot stays HELD, exactly
				// like an UNKNOWN acknowledgement, rather than being
				// released on an answer a restart could not see.
				e.exposure.State = SlotAmbiguous
				e.logf("entry %s was refused (%v) but recording that outcome failed (%v); the slot is "+
					"HELD, not released, until it is durable", in.ClientOrderID, serr, recErr)
				return fmt.Errorf("%w: the venue refused the entry but recording that outcome failed (%v)",
					ErrUnknownAck, recErr)
			}
			e.exposure = Exposure{State: SlotFree, Side: SideFlat}
			e.persistedIntent = Intent{}
			e.logf("entry %s was definitively refused (%v); the slot is released", in.ClientOrderID, serr)
			return fmt.Errorf("mvp: the venue rejected the entry: %w", serr)
		}
	}

	e.noteOrderEvent(rctx, "the entry acknowledgement", func(r OrderEventRecorder) error {
		return r.RecordAcknowledgement(rctx, in.ClientOrderID, ack, e.now().UTC())
	})
	e.entryOrderID = ack.OrderID
	e.exposure.ClientID = ack.ClientOrderID
	e.exposure.FilledBaseQty = ack.FilledBaseQty
	e.exposure.PendingBaseQty = plan.BaseQty - ack.FilledBaseQty
	if ack.AvgPrice > 0 {
		e.exposure.EntryPrice = ack.AvgPrice
	}
	switch {
	case ack.FilledBaseQty >= plan.BaseQty:
		e.exposure.State = SlotFilled
		e.exposure.PendingBaseQty = 0
	case ack.FilledBaseQty > 0:
		e.exposure.State = SlotPartiallyFilled
	default:
		e.exposure.State = SlotPending
	}
	e.exposure.Protection.UnprotectedSince = e.now().UTC()
	e.logf("entry %s acknowledged: state %s, filled %.8f, pending %.8f",
		ack.ClientOrderID, e.exposure.State, e.exposure.FilledBaseQty, e.exposure.PendingBaseQty)
	return nil
}

// noteOrderEvent writes one row of the order-event trail when the recorder
// supports it. A failure is REPORTED as an audit gap and never propagated: the
// trail is evidence, not permission.
func (e *Engine) noteOrderEvent(ctx context.Context, what string, write func(OrderEventRecorder) error) {
	rec, ok := e.recorder.(OrderEventRecorder)
	if !ok {
		return
	}
	if err := write(rec); err != nil {
		if _, pg := rec.(*PGStore); pg {
			e.health.DatabaseAvailable = false
		}
		e.AuditIncomplete = append(e.AuditIncomplete,
			fmt.Sprintf("%s was not recorded in the order trail: %v", what, err))
	}
}

// EnsureProtection places and CONFIRMS native protection for the quantity that
// is ACTUALLY FILLED.
//
// Protection sized for an earlier, smaller fill does not protect a position
// that has since grown, so the covered quantity is compared against the filled
// quantity every time. A recording failure never blocks this path.
// The protective order is built from the PERSISTED ENRICHED intent and its
// placement is CONFIRMED BY A READ, not by an acknowledgement.
func (e *Engine) EnsureProtection(ctx context.Context, in Intent) error {
	if e.identityBlocked && !e.verifiedRecoveryOwner(ctx) {
		return ErrReconcileRequired
	}
	e.submitMu.Lock()
	defer e.submitMu.Unlock()

	// A blind send is never made on an incomplete view: a stop that already
	// rests would be duplicated, and coverage could not be confirmed anyway.
	if e.readIncomplete {
		if _, err := e.Reconcile(ctx); err != nil {
			if e.exposure.FilledBaseQty > 0 && e.exposure.Protection.UnreadSince.IsZero() &&
				e.exposure.Protection.UnprotectedSince.IsZero() {
				e.exposure.Protection.UnprotectedSince = e.now().UTC()
			}
			return e.fail(fmt.Errorf("%w: the exchange could not be read completely before protecting: %v",
				ErrReconcileRequired, err))
		}
	}
	filled := e.exposure.FilledBaseQty
	if filled <= 0 {
		return nil
	}
	if e.exposure.Protection.Covers(filled) {
		return nil
	}
	if l, ok := e.latched(LatchProtect); ok {
		e.logf("protection for %s is LATCHED terminal (%s); it is not resent", l.Fingerprint, l.Reason)
		return &VenueRejection{Terminal: true, Message: "latched terminal protection refusal: " + l.Reason}
	}
	// Only the UNCOVERED part is sent. A position that grew past a VERIFIED stop
	// gets a top-up for the difference under a new client id; the resting stop
	// keeps protecting what it covers. Never cancel-and-replace: that would
	// leave a window with no stop at all.
	toProtect := filled
	if p := e.exposure.Protection; p.StopConfirmed && p.CoveredBaseQty > 0 {
		toProtect = roundTo(filled-p.CoveredBaseQty, 1e-8)
		if toProtect <= 0 {
			toProtect = filled
		}
	}

	// Build the order from what was RECORDED for this exposure. The caller's
	// intent is accepted only for its identity fields: in r1 the caller passed
	// the pre-enrichment intent, whose stop price was 0, and a stop was
	// "confirmed" at trigger price 0 while the plan said 99500.
	prot := e.protectiveIntent(in)
	prot.ProtectionSeq = e.protSeq
	if err := e.validateProtectiveIntent(prot, toProtect); err != nil {
		if e.exposure.Protection.UnprotectedSince.IsZero() {
			e.exposure.Protection.UnprotectedSince = e.now().UTC()
		}
		e.logf("protection REFUSED before sending: %v; the position is EMERGENCY_UNPROTECTED", err)
		return err
	}

	dv, _ := e.venue.(*DemoVenue)
	before := 0
	if dv != nil {
		before = dv.Mutations
	}
	ack, err := e.venue.SubmitProtection(ctx, prot, toProtect)
	e.simReduction(ctx, OpProtection, toProtect, ack, err)
	e.protSeq++
	if dv != nil && dv.Mutations-before > 1 {
		e.accounting.RecordOrderAttempt(true)
	}
	e.accounting.RecordOrderAttempt(true)
	if err != nil {
		switch ClassifyVenueError(err) {
		case VenueUnknown:
			// Uncertainty is not protection. Until an exchange read proves a
			// resting stop, the position is EMERGENCY_UNPROTECTED, and the
			// unprotected clock starts now.
			if e.exposure.Protection.UnprotectedSince.IsZero() {
				e.exposure.Protection.UnprotectedSince = e.now().UTC()
			}
			e.logf("protection outcome UNKNOWN for filled %.8f: the position is EMERGENCY_UNPROTECTED "+
				"until an exchange read proves a resting stop, and nothing is resent before that read",
				filled)
			if errors.Is(err, ErrUnknownAck) {
				return e.fail(ErrUnknownAck)
			}
			return e.fail(fmt.Errorf("%w: %v", ErrUnknownAck, err))
		default:
			if ClassifyVenueError(err) == VenueDefinitiveReject {
				e.setLatch(ctx, LatchProtect, err.Error())
			}
			e.logf("protection placement FAILED for filled %.8f (%v): the position is "+
				"EMERGENCY_UNPROTECTED", filled, err)
			if e.exposure.Protection.UnprotectedSince.IsZero() {
				e.exposure.Protection.UnprotectedSince = e.now().UTC()
			}
			return err
		}
	}

	// CONFIRM BY READING THE EXCHANGE.
	//
	// An acknowledgement means a request was accepted at one instant. It does
	// not mean an order is resting now: it can be cancelled, auto-cancelled,
	// rejected after acceptance or acknowledged with a trigger price the venue
	// then refuses. r1 set StopConfirmed from the ACK alone, so an
	// ACK-then-cancelled stop left the position "protected" with nothing at the
	// venue.
	r, rerr := e.Reconcile(ctx)
	if rerr != nil {
		e.logf("protection for %.8f was acknowledged as %s but could NOT be verified against the "+
			"exchange (%v); it is not treated as confirmed", filled, orUnknown(ack.ClientOrderID), rerr)
		if e.exposure.Protection.UnprotectedSince.IsZero() {
			e.exposure.Protection.UnprotectedSince = e.now().UTC()
		}
		return fmt.Errorf("%w: the protection placement could not be verified: %v", ErrReconcileRequired, rerr)
	}
	if !e.exposure.Protection.Covers(e.exposure.FilledBaseQty) {
		detail := "no valid stop is resting at the exchange"
		if len(r.RejectedProtective) > 0 {
			detail = strings.Join(r.RejectedProtective, "; ")
		}
		if e.exposure.Protection.UnprotectedSince.IsZero() {
			e.exposure.Protection.UnprotectedSince = e.now().UTC()
		}
		e.logf("protection was acknowledged but the exchange read does NOT confirm it (%s); the position "+
			"stays EMERGENCY_UNPROTECTED", detail)
		return fmt.Errorf("mvp: the protection acknowledgement %s is not confirmed by the exchange: %s",
			orUnknown(ack.ClientOrderID), detail)
	}
	e.exposure.Protection.UnprotectedSince = time.Time{}
	// Best-effort audit. A failure is reported, never allowed to undo the
	// protection that is already in place.
	if aerr := e.recorder.RecordAudit(ctx, AuditRecord{
		SessionID: e.accounting.SessionID, IntentID: prot.IntentID, Kind: "PROTECTION_CONFIRMED",
		Detail: fmt.Sprintf("stop %s at trigger %v covers %.8f, verified against the exchange",
			orUnknown(ack.ClientOrderID), e.exposure.Protection.StopPrice,
			e.exposure.Protection.CoveredBaseQty),
		AtUTC: e.now().UTC(),
	}); aerr != nil {
		e.AuditIncomplete = append(e.AuditIncomplete,
			fmt.Sprintf("protection for %.8f was confirmed at the venue but its audit record failed", filled))
	}
	e.logf("protection confirmed by an exchange read: stop at %v covers the actual filled quantity %.8f",
		e.exposure.Protection.StopPrice, e.exposure.Protection.CoveredBaseQty)
	return nil
}

// protectiveIntent builds the protective order from the persisted enriched
// intent, falling back to the exposure's own recorded protective prices.
func (e *Engine) protectiveIntent(caller Intent) Intent {
	out := e.persistedIntent
	if out.IntentID == "" {
		out = caller
	}
	// Identity may come from the caller; the NUMBERS come from what was
	// recorded for this exposure.
	if out.IntentID == "" {
		out.IntentID = e.exposure.IntentID
	}
	if out.ClientOrderID == "" {
		out.ClientOrderID = e.exposure.ClientID
	}
	out.SessionID = e.accounting.SessionID
	out.Side = e.exposure.Side
	out.BaseQty = e.exposure.FilledBaseQty
	if e.exposure.PlannedStopPrice > 0 {
		out.StopPrice = e.exposure.PlannedStopPrice
	}
	if e.exposure.PlannedTakeProfit > 0 {
		out.TakeProfit = e.exposure.PlannedTakeProfit
	}
	if e.exposure.EntryPrice > 0 {
		out.ReferencePx = e.exposure.EntryPrice
	}
	return out
}

// validateProtectiveIntent refuses to SEND a stop that could not protect
// anything. Sending it would consume the order budget and produce an order that
// looks like protection in every report.
func (e *Engine) validateProtectiveIntent(in Intent, filled float64) error {
	if in.Side != SideLong && in.Side != SideShort {
		return fmt.Errorf("%w: the protective order has no usable side (%s)", ErrNoStopPlanned,
			orUnknown(string(in.Side)))
	}
	if in.StopPrice <= 0 || isNaNOrInf(in.StopPrice) {
		return fmt.Errorf("%w: the recorded stop price for this exposure is %v, which cannot stop "+
			"anything; no protective order is sent", ErrNoStopPlanned, in.StopPrice)
	}
	if ref := in.ReferencePx; ref > 0 {
		if in.Side == SideLong && in.StopPrice >= ref {
			return fmt.Errorf("mvp: a LONG stop at %v is at or above the reference %v", in.StopPrice, ref)
		}
		if in.Side == SideShort && in.StopPrice <= ref {
			return fmt.Errorf("mvp: a SHORT stop at %v is at or below the reference %v", in.StopPrice, ref)
		}
	}
	if filled <= 0 || isNaNOrInf(filled) {
		return fmt.Errorf("mvp: the quantity to protect is %v", filled)
	}
	return nil
}

// Unprotected reports whether a filled quantity currently lacks confirmed
// protection, and for how long. It is an explicit state, not an inference.
func (e *Engine) Unprotected() (bool, time.Duration) {
	if e.exposure.FilledBaseQty <= 0 {
		return false, 0
	}
	if e.exposure.Protection.Covers(e.exposure.FilledBaseQty) {
		return false, 0
	}
	since := e.exposure.Protection.UnprotectedSince
	if since.IsZero() {
		since = e.exposure.Protection.UnreadSince
	}
	if since.IsZero() {
		since = e.exposure.OpenedUTC
	}
	return true, e.now().UTC().Sub(since)
}

// Flatten is the bounded, deterministic emergency exit. It consults no model,
// it is never blocked by an AI or database outage, and it is bounded by the
// configured attempt count and backoff.
// An emergency exit also HALTS new entries: it latches the control session to
// STOPPED, so the Owner must deliberately /start again. r1's composition would
// otherwise have re-entered on the next cycle into exactly the condition that
// forced the exit — in the loopback protection-refused scenario it opened a
// fresh unprotectable position after every flatten. An abnormal exit is not a
// reason to try again automatically.
func (e *Engine) Flatten(ctx context.Context, reason string, sleep func(context.Context, time.Duration) error) error {
	err := e.exit(ctx, reason, "EMERGENCY_EXIT", sleep)
	e.haltReason = reason
	e.health.ControlState = ControlStopped
	return err
}

// EmergencyHaltReason is why new entries are latched off, empty when they are
// not. It is reported, never cleared by the runtime: only an Owner /start
// resumes trading.
func (e *Engine) EmergencyHaltReason() string { return e.haltReason }

// ClearEmergencyHalt is called by the control surface when the Owner starts a
// session again. It is deliberately not callable from the decision loop.
func (e *Engine) ClearEmergencyHalt() { e.haltReason = "" }

// ExitPosition closes the position for an ordinary, decided reason — a model
// CLOSE decision, a take-profit decision or an operator handover. It uses the
// same bounded, deterministic machinery as the emergency exit, and differs only
// in the audit kind it records, so a decided exit and an emergency exit are
// never confused in the record.
func (e *Engine) ExitPosition(ctx context.Context, reason string,
	sleep func(context.Context, time.Duration) error) error {
	return e.exit(ctx, reason, "DECIDED_EXIT", sleep)
}

// cancelWorkingEntries cancels every working ENTRY order and proves none
// remains.
//
// This is the first step of any flatten. r1 closed the filled half of a
// partially filled entry, returned nil, and left the rest of the LIMIT order
// resting: the position was "flat" and then refilled from the same order. A
// flatten that leaves a live entry order has not flattened anything.
func (e *Engine) cancelWorkingEntries(ctx context.Context) error {
	r, err := e.Reconcile(ctx)
	if err != nil {
		return fmt.Errorf("%w: the exchange could not be read before cancelling entry orders: %v",
			ErrReconcileRequired, err)
	}
	if e.identityBlocked && !e.verifiedRecoveryOwner(ctx) {
		return ErrReconcileRequired
	}
	targets := map[string]VenueOrder{}
	for _, o := range append(append([]VenueOrder{}, r.EntryOrders...), r.Orphans...) {
		if o.ReduceOnly || o.ClosePosition || !activeOrderStatus(o.Status) {
			continue
		}
		if e.identityBlocked && o.ClientOrderID != e.persistedIntent.ClientOrderID {
			continue
		}
		if o.ClientOrderID != "" {
			targets[o.ClientOrderID] = o
		}
	}
	if len(targets) == 0 {
		return nil
	}
	var failures []string
	for id, o := range targets {
		if e.cancelLatched(o) {
			// The venue definitively refused this cancel for this exact order
			// state; resending it is guaranteed to fail (R3-04).
			failures = append(failures, fmt.Sprintf("%s: cancel latched as definitively refused", id))
			continue
		}
		cerr := e.venue.CancelOrder(ctx, id)
		// A cancel is a protective action: it is counted, and it is never
		// charged against the ENTRY quota.
		e.accounting.RecordOrderAttempt(true)
		if cerr != nil {
			e.latchCancelIfTerminal(ctx, o, cerr)
			failures = append(failures, fmt.Sprintf("%s: %v", id, cerr))
			continue
		}
		e.logf("cancelled working entry order %s before flattening", id)
	}
	// PROVE it, do not assume it: read the exchange again.
	after, aerr := e.Reconcile(ctx)
	if aerr != nil {
		return fmt.Errorf("%w: the cancellations could not be verified: %v", ErrReconcileRequired, aerr)
	}
	remaining := 0
	for _, o := range append(append([]VenueOrder{}, after.EntryOrders...), after.Orphans...) {
		if !o.ReduceOnly && !o.ClosePosition && activeOrderStatus(o.Status) {
			remaining++
		}
	}
	if remaining > 0 {
		return fmt.Errorf("mvp: %d working entry order(s) remain after cancellation and can reopen "+
			"exposure (failures: %s)", remaining, orUnknown(strings.Join(failures, "; ")))
	}
	return nil
}

// cancelOrphanProtection cancels protective orders that are left behind once
// the position is flat.
//
// It is explicit on purpose. r1's simulator removed protective orders by itself
// when the position closed, which is an assumption about venue behaviour that
// was never verified: a reduce-only quantity order can survive a flat position
// and later act on a NEW one.
func (e *Engine) cancelOrphanProtection(ctx context.Context) {
	r, err := e.Reconcile(ctx)
	if err != nil || r.Position.BaseQty > 0 {
		return
	}
	for _, o := range r.Protective {
		if !activeOrderStatus(o.Status) || o.ClientOrderID == "" || e.cancelLatched(o) {
			continue
		}
		if ref, ok := e.reductions[o.ClientOrderID]; e.identityBlocked && (!ok || ref.family != OpProtection || ref.orderID != o.OrderID || protectionSeqOf(e.persistedIntent.ClientOrderID, o.ClientOrderID) < 0) {
			continue
		}
		cerr := e.venue.CancelOrder(ctx, o.ClientOrderID)
		e.accounting.RecordOrderAttempt(true)
		if cerr != nil {
			e.latchCancelIfTerminal(ctx, o, cerr)
			e.AuditIncomplete = append(e.AuditIncomplete, fmt.Sprintf(
				"protective order %s survives a flat position and could not be cancelled: %v",
				o.ClientOrderID, cerr))
			continue
		}
		e.logf("cancelled protective order %s that survived the flat position", o.ClientOrderID)
	}
	if _, rerr := e.Reconcile(ctx); rerr != nil {
		e.AuditIncomplete = append(e.AuditIncomplete,
			"the exchange could not be re-read after cancelling leftover protective orders")
	}
}

func (e *Engine) exit(ctx context.Context, reason, auditKind string,
	sleep func(context.Context, time.Duration) error) error {
	e.submitMu.Lock()
	defer e.submitMu.Unlock()
	if sleep == nil {
		sleep = func(c context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-c.Done():
				return c.Err()
			case <-t.C:
				return nil
			}
		}
	}
	attempts := *e.cfg.Risk.FlattenPolicy.MaxFlattenAttempts
	backoff := *e.cfg.Risk.FlattenPolicy.FlattenRetryBackoff
	e.logf("bounded exit requested (%s): %s", auditKind, reason)

	// STEP 1: cancel every working entry order, BEFORE closing anything. An
	// entry order that survives the close can refill the position the exit just
	// closed.
	var cancelErr error
	if cerr := e.cancelWorkingEntries(ctx); cerr != nil {
		cancelErr = cerr
		e.exposure.EmergencyUnresolved = true
		e.exposure.EmergencyReason = cerr.Error()
		e.logf("exit: %v", cerr)
	}

	// STEP 2: close the exposure, bounded, with typed retry rules.
	var last error
	for i := 1; i <= attempts; i++ {
		if e.exposure.FilledBaseQty <= 0 {
			e.logf("exit: nothing left to close")
			break
		}
		if e.identityBlocked && !e.verifiedRecoveryOwner(ctx) {
			return ErrReconcileRequired
		}
		if l, ok := e.latched(LatchExit); ok {
			e.exposure.EmergencyUnresolved = true
			e.exposure.EmergencyReason = fmt.Sprintf("the exit for %s is LATCHED terminal (%s); it is not "+
				"resent until the exchange state changes", l.Fingerprint, l.Reason)
			e.logf("exit: %s", e.exposure.EmergencyReason)
			return e.fail(errors.New("mvp: " + e.exposure.EmergencyReason))
		}
		e.exposure.State = SlotClosing
		ack, err := e.venue.ClosePosition(ctx, e.exposure.Side, e.exposure.FilledBaseQty)
		e.simReduction(ctx, OpExit, e.exposure.FilledBaseQty, ack, err)
		// Every ACTUAL attempt is counted, including a failed one, and a
		// protective exit is never charged against the ENTRY quota.
		e.accounting.RecordOrderAttempt(true)
		if err == nil {
			e.exposure.FilledBaseQty -= ack.FilledBaseQty
			if e.exposure.FilledBaseQty <= 1e-12 {
				e.exposure.FilledBaseQty = 0
				e.exitFilledUTC = e.now().UTC()
			}
			// The exchange's own realized result, fees and funding for this
			// close reach both accounting bases.
			e.accounting.ApplyRealized(ack.RealizedQuote, ack.FeeQuote, 0)
			if !isNaNOrInf(ack.RealizedQuote) {
				e.exitRealized += ack.RealizedQuote
			}
			// Best-effort audit: the exit already happened. It is recorded
			// BEFORE the slot is cleared, so the intent identity is still
			// available — r1 cleared the exposure first and recorded an empty
			// IntentID.
			if rerr := e.recorder.RecordAudit(ctx, AuditRecord{
				SessionID: e.accounting.SessionID, IntentID: e.exposure.IntentID, Kind: auditKind,
				Detail: fmt.Sprintf("%s (closed %.8f, realized %.4f, fees %.4f)", reason,
					ack.FilledBaseQty, ack.RealizedQuote, ack.FeeQuote),
				AtUTC: e.now().UTC(),
			}); rerr != nil {
				e.AuditIncomplete = append(e.AuditIncomplete,
					fmt.Sprintf("a %s completed at the venue but its audit record failed", auditKind))
			}
			e.logf("exit attempt %d closed %.8f", i, ack.FilledBaseQty)
			if e.identityBlocked {
				if _, rerr := e.Reconcile(ctx); rerr != nil {
					return rerr
				}
			}
			if e.exposure.FilledBaseQty == 0 {
				break
			}
			continue
		}
		last = err
		switch ClassifyVenueError(err) {
		case VenueRetryable:
			if _, err := e.Reconcile(ctx); err != nil {
				return err
			}
			// ONLY a typed transient answer earns another identical send.
			e.logf("exit attempt %d hit a typed retryable condition (%v); retrying within the bound", i, err)
			if i < attempts {
				if serr := sleep(ctx, backoff); serr != nil {
					return serr
				}
			}
			continue
		case VenueUnknown:
			// An unknown close is reconciled, never blindly repeated.
			e.exposure.State = SlotAmbiguous
			e.logf("exit attempt %d outcome UNKNOWN (%v); reading the exchange before anything else", i, err)
			if _, rerr := e.Reconcile(ctx); rerr != nil {
				e.exposure.EmergencyUnresolved = true
				e.exposure.EmergencyReason = fmt.Sprintf(
					"an exit outcome is UNKNOWN and the exchange could not be read: %v", rerr)
				return fmt.Errorf("%w: and reconciliation also failed: %v", ErrUnknownAck, rerr)
			}
			if e.exposure.FilledBaseQty <= 0 {
				// The exchange proves the close took effect: nothing is resent.
				last = nil
				break
			}
			// The exchange says the position is still open, and we do not know
			// why the request failed. The identical request is NOT resent on a
			// guess: the state becomes an explicit EMERGENCY that the runtime
			// retries on its next cycle with fresh exchange state, which is
			// observable and bounded, unlike a blind loop inside one call.
			e.exposure.EmergencyUnresolved = true
			e.exposure.EmergencyReason = fmt.Sprintf(
				"an exit outcome was UNKNOWN and the exchange still shows %.8f %s open; it is not resent "+
					"without resolution", e.exposure.FilledBaseQty, e.exposure.Side)
			return e.fail(fmt.Errorf("%w: %s", ErrUnknownAck, e.exposure.EmergencyReason))
		default:
			// A DEFINITIVE rejection is NOT retried. r1 resent an explicitly
			// rejected close three times: each resend was guaranteed to fail
			// and each one consumed the order budget. The state becomes an
			// explicit, reported EMERGENCY instead of a retry loop.
			e.exposure.EmergencyUnresolved = true
			e.exposure.EmergencyReason = fmt.Sprintf(
				"the venue definitively refused to close %.8f %s (%v); this needs resolution, not a resend",
				e.exposure.FilledBaseQty, e.exposure.Side, err)
			e.logf("exit attempt %d was definitively refused (%v); NOT resending", i, err)
			if ClassifyVenueError(err) == VenueDefinitiveReject {
				e.setLatch(ctx, LatchExit, err.Error())
			}
			if aerr := e.recorder.RecordAudit(ctx, AuditRecord{
				SessionID: e.accounting.SessionID, IntentID: e.exposure.IntentID,
				Kind: "EXIT_REFUSED_EMERGENCY", Detail: e.exposure.EmergencyReason, AtUTC: e.now().UTC(),
			}); aerr != nil {
				e.AuditIncomplete = append(e.AuditIncomplete,
					"an exit refusal could not be recorded")
			}
			return fmt.Errorf("mvp: the venue definitively refused the exit and it was not resent: %w", err)
		}
		break
	}

	// STEP 3: prove the result. Flat is a fact about the exchange, so it is
	// read, and leftover protective orders are cancelled explicitly.
	if e.exposure.FilledBaseQty <= 0 {
		e.cancelOrphanProtection(ctx)
		if r, rerr := e.Reconcile(ctx); rerr == nil && r.FlatProven {
			e.exposure = Exposure{State: SlotFree, Side: SideFlat}
			e.persistedIntent = Intent{}
			e.logf("exit complete: flat is PROVEN by the position read and both order sources")
			if cancelErr != nil {
				return cancelErr
			}
			return nil
		} else if rerr != nil {
			e.exposure.EmergencyUnresolved = true
			e.exposure.EmergencyReason = fmt.Sprintf("flat could not be proven after the exit: %v", rerr)
			return fmt.Errorf("%w: the exit closed the exposure but flat could not be proven: %v",
				ErrReconcileRequired, rerr)
		}
		e.exposure.EmergencyUnresolved = true
		e.exposure.EmergencyReason = "the exit closed the exposure but working orders remain, so flat is " +
			"not proven"
		return errors.New("mvp: " + e.exposure.EmergencyReason)
	}

	e.exposure.EmergencyUnresolved = true
	e.exposure.EmergencyReason = fmt.Sprintf(
		"%.8f remains open after %d bounded exit attempt(s)", e.exposure.FilledBaseQty, attempts)
	if cancelErr != nil {
		return cancelErr
	}
	if last != nil {
		return fmt.Errorf("%w after %d attempt(s): %.8f remains open and EMERGENCY_UNPROTECTED: %v",
			ErrFlattenExhausted, attempts, e.exposure.FilledBaseQty, last)
	}
	return fmt.Errorf("%w after %d attempt(s): %.8f remains open and EMERGENCY_UNPROTECTED",
		ErrFlattenExhausted, attempts, e.exposure.FilledBaseQty)
}

// ResolveUnknownEntry resolves an AMBIGUOUS slot by reconciling and looking the
// stable client order id up at the venue. It never resends.
func (e *Engine) ResolveUnknownEntry(ctx context.Context, clientOrderID string) (Reconciliation, error) {
	if e.exposure.State != SlotAmbiguous || clientOrderID == "" || clientOrderID != e.exposure.ClientID {
		return Reconciliation{}, fmt.Errorf("mvp: the slot is %s, not ambiguous", e.exposure.State)
	}
	r, err := e.Reconcile(ctx)
	if err != nil {
		return r, err
	}
	found := false
	for _, o := range append(append([]VenueOrder{}, r.EntryOrders...), r.Orphans...) {
		if o.ClientOrderID == clientOrderID {
			found = true
			break
		}
	}
	// A STABLE CLIENT-ORDER-ID LOOKUP, including recent history.
	//
	// Open orders alone cannot resolve an uncertain send: an order that was
	// accepted and then filled or cancelled is no longer open, yet it very much
	// took effect. When the venue supports the lookup, it is the authority here.
	if lookup, ok := e.venue.(VenueOrderLookup); ok && !found {
		o, exists, lerr := lookup.OrderByClientID(ctx, clientOrderID)
		switch {
		case lerr != nil:
			r.Notes = append(r.Notes, fmt.Sprintf(
				"the client-order-id history lookup for %s failed (%v), so the send outcome stays UNKNOWN",
				clientOrderID, lerr))
			e.logf("unknown entry %s could NOT be resolved: the history lookup failed (%v); the slot "+
				"stays AMBIGUOUS", clientOrderID, lerr)
			return r, fmt.Errorf("%w: the history lookup failed: %v", ErrUnknownAck, lerr)
		case exists:
			found = true
			r.Notes = append(r.Notes, fmt.Sprintf(
				"the history lookup found order %s with status %s and filled %.8f, so the send DID take "+
					"effect", clientOrderID, orUnknown(o.Status), o.FilledBaseQty))
			e.releaseFinishedEntry(r, o)
		default:
			// The lookup alone is not proof of absence: a real venue's
			// client-order-id history can lag an order that was in fact
			// accepted (R7-xx: a genuinely live "not found" answer, seen
			// together with a flat position and no resting orders, was
			// previously accepted ONLY for *SimVenue, so a real venue's
			// proven-absent lookup blocked resolution forever even when
			// reconciliation also proved flat). Any venue's "not found" is
			// now combined with FlatProven -- BOTH order sources and the
			// position read agreeing there is nothing -- before the slot is
			// released; without that corroboration the send still stays
			// UNKNOWN.
			if !r.FlatProven {
				return r, ErrUnknownAck
			}
			// R7UE-01: releasing the slot in memory only, with the proof
			// recorded nowhere, meant a crash right after this line forgot
			// the resolution and a reviewer could not see it happened at
			// all. The durable row is committed BEFORE the release, and a
			// write failure blocks the release instead of silently losing
			// it: the slot stays AMBIGUOUS, which is the safe direction.
			if rec, ok := e.recorder.(OrderEventRecorder); ok {
				if werr := rec.RecordResolvedNotFoundFlat(ctx, e.exposure.IntentID, clientOrderID,
					r.Position.BaseQty, 0, e.now().UTC()); werr != nil {
					e.logf("unknown entry %s NOT resolved: the not-found+flat record could not be "+
						"committed (%v); the slot stays AMBIGUOUS", clientOrderID, werr)
					return r, fmt.Errorf("%w: the resolution record could not be committed: %v",
						ErrUnknownAck, werr)
				}
			}
			e.exposure = Exposure{State: SlotFree, Side: SideFlat}
			// R7UE-02A: this lookup and flat reconciliation prove only that
			// nothing is found NOW; they are never proof that the original
			// send never took effect historically (no fill, no closed
			// position, no P&L entry). The historical send outcome stays
			// genuinely UNKNOWN, matching RESOLVED_NOT_FOUND_CURRENT_FLAT.
			r.Notes = append(r.Notes, fmt.Sprintf(
				"the history lookup finds no order for client id %s, and reconciliation proves the "+
					"venue currently flat; the historical send outcome remains unknown, and this "+
					"current-flat resolution is durably recorded",
				clientOrderID))
		}
	}
	switch {
	case r.Position.BaseQty > 0:
		e.logf("unknown entry %s resolved: the venue holds exposure %.8f, so the send DID take effect",
			clientOrderID, r.Position.BaseQty)
	case found:
		e.logf("unknown entry %s resolved: the order is resting at the venue", clientOrderID)
	default:
		e.logf("unknown entry %s resolved: no order and no exposure exist now, but whether the "+
			"original send ever took effect stays unknown", clientOrderID)
	}
	return r, nil
}
