package mvp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// AsyncCallbackAdapter is an OPT-IN Adapter for ASYNC-AI-INTEGRATION-002.
//
// It never calls a paid provider, never blocks and never guesses. Each call
// either:
//
//  1. finds no pending slot for this symbol+purpose, opens exactly one, writes
//     a compact, non-secret request snapshot for an out-of-band analysis run,
//     and reports ErrProviderUnavailable so the caller's existing "no result
//     yet" handling applies (no entry, deterministic protection continues);
//  2. finds a pending slot with no result yet, and reports the same
//     ErrProviderUnavailable (still waiting, bounded by the slot's own TTL);
//  3. finds an expired slot, drops it, opens a fresh one and reports
//     unavailable, exactly as in (1);
//  4. finds a pending slot that already holds a validated, unconsumed result
//     (placed there by AsyncCallbackServer, never by this type directly) and
//     consumes it EXACTLY ONCE, returning it for the existing ValidateEntry /
//     ValidateManage pipeline to judge.
//
// Nothing here is wired into any default runtime path: an instance exists
// only where a caller explicitly constructs one.
type AsyncCallbackAdapter struct {
	AdapterName string

	// SnapshotDir, if non-empty, receives one JSON file per newly opened
	// pending slot, named "<request_id>.json". It carries only public
	// snapshot figures and the request identity already defined by AIRequest
	// (proposal.go) -- never a secret, a credential or an order tool. Writing
	// here is the only side effect this type has; it never opens a socket.
	SnapshotDir string

	// Now, when set, replaces the wall clock used to decide whether a pending
	// slot has crossed its own expiry. Tests inject a fixed clock; production
	// callers leave this nil and get time.Now.
	Now func() time.Time

	// Dispatcher, when set, is sent a newly opened question in a bounded
	// background goroutine (see dispatchOpened). It is OPT-IN, exactly like
	// SnapshotDir: nothing sets it on any default path. A caller that leaves
	// it nil gets the original behaviour -- a question is opened and only
	// the snapshot file (if SnapshotDir is set) or an out-of-band run tells
	// anyone about it.
	Dispatcher *AsyncDispatcher
	// DispatchTimeout bounds one background Dispatcher.Send call so a
	// stalled or unreachable endpoint can never block ask()'s caller -- the
	// runtime step and its own stop path included -- for longer than this.
	// Zero uses a 10s default.
	DispatchTimeout time.Duration

	mu      sync.Mutex
	pending map[string]*asyncPendingSlot

	// used remembers every RequestID a callback has ever completed, mapped to
	// when that memory may be swept. AAI-02: a slot is looked up only by
	// symbol+purpose+position, so once a slot is consumed and deleted, the
	// SAME RequestID could be reopened under that bucket and handed the SAME
	// signed callback body a second time; this closes that replay path
	// independently of whatever slot currently occupies the bucket.
	used map[string]time.Time
}

// asyncUsedRetention bounds how long a completed RequestID is remembered
// for replay rejection after its own slot would have expired anyway (AAI-04:
// this keeps the map bounded instead of growing forever).
const asyncUsedRetention = time.Hour

func (a *AsyncCallbackAdapter) now() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

// asyncPendingSlot is the bounded, single-use lifecycle state for one
// symbol+purpose "slot". Exactly one request is outstanding per slot at a
// time.
type asyncPendingSlot struct {
	RequestID  string
	Symbol     string
	Purpose    string
	SessionID  string
	SnapshotID string
	// BarWindowID, when the opening request carried one, is used instead of
	// SnapshotID to decide whether a LATER poll is still about the same
	// outstanding question (see sameOpenQuestion). SnapshotID itself is
	// still stored and still what originalRequest hands back for answer
	// validation.
	BarWindowID string
	PositionID  string
	IssuedUTC   time.Time
	ExpiresUTC  time.Time

	// Result is nil until AsyncCallbackServer places a validated answer here.
	// Consumed is set the first (and only) time the adapter hands it back.
	Result   *RawResponse
	Consumed bool
}

// NewAsyncCallbackAdapter builds an adapter with no pending state. snapshotDir
// may be empty, in which case no request snapshot is ever written to disk.
func NewAsyncCallbackAdapter(name, snapshotDir string) *AsyncCallbackAdapter {
	return &AsyncCallbackAdapter{AdapterName: name, SnapshotDir: snapshotDir,
		pending: map[string]*asyncPendingSlot{}, used: map[string]time.Time{}}
}

func (a *AsyncCallbackAdapter) Name() string { return a.AdapterName }

// Subscription declares this adapter flat-fee to AIRunner.charge: it never
// has per-call token/cost usage to report, so a successful answer with none
// is not itself a budget violation (see charge's doc comment, AAI-01).
func (a *AsyncCallbackAdapter) Subscription() bool { return true }

func (a *AsyncCallbackAdapter) ProposeEntry(ctx context.Context, b Brief) (RawResponse, error) {
	return a.ask(b)
}

func (a *AsyncCallbackAdapter) ReviewPosition(ctx context.Context, b Brief) (RawResponse, error) {
	return a.ask(b)
}

// slotKey scopes a pending request to the one symbol+purpose combination it
// answers. A management call additionally scopes by position, so a decision
// about one open position can never be satisfied by a callback meant for
// another.
func slotKey(q AIRequest) string {
	return q.Symbol + "|" + q.Purpose + "|" + q.PositionID
}

// sameOpenQuestion reports whether a pending slot opened for "have" is still
// answering the SAME outstanding question "want" is now asking, rather than
// a new one superseding it (DEMO2-ASYNC-PENDING-001).
//
// A session change always means a new question. Otherwise, when BOTH sides
// carry a bar-window identity (set by NewAIRequest from a real Snapshot),
// that identity decides -- not the full SnapshotID, which also hashes
// continuously drifting live observations (mark price, funding, open
// interest) that can change on nearly every tick even though no new bar has
// closed. The same still-open last closed bar is the same question even
// though live observations moved between polls.
//
// A caller that built its own AIRequest with no bar-window identity (e.g. a
// fixture that never goes through BuildSnapshot) falls back to the exact
// prior behaviour, a full SnapshotID match, so nothing already covered
// changes silently.
func sameOpenQuestion(haveSession, haveBarWindow, haveSnapshot, wantSession, wantBarWindow, wantSnapshot string) bool {
	if haveSession != wantSession {
		return false
	}
	if haveBarWindow != "" && wantBarWindow != "" {
		return haveBarWindow == wantBarWindow
	}
	return haveSnapshot == wantSnapshot
}

// resultReady reports whether a slot already holds an unconsumed, unexpired
// result for req's exact symbol/purpose/position/session, and the same open
// question per sameOpenQuestion. It never mutates state: AAI-03 uses this so
// the cadence gate in adapters.go can still refuse to OPEN a new question
// while never refusing to CONSUME an answer that already arrived.
func (a *AsyncCallbackAdapter) resultReady(req AIRequest, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.pending[slotKey(req)]
	if !ok || p.Result == nil || p.Consumed || now.After(p.ExpiresUTC) {
		return false
	}
	return sameOpenQuestion(p.SessionID, p.BarWindowID, p.SnapshotID, req.SessionID, req.BarWindowID, req.SnapshotID)
}

// originalRequest reconstructs the EXACT AIRequest identity the slot was
// opened with, if it still holds a ready, unconsumed, unexpired result
// matching req's live session/snapshot. AAI-02 (round 3): r2's ask() path
// validated a consumed async answer against whatever request the CURRENT
// poll happened to carry, and production mints a brand new RequestID (and
// RequestedUTC) on every poll (see runtime.go's NewAIRequest). That let a
// poll arriving after the ORIGINAL question's own TTL still "rejuvenate"
// the old answer with a fresh expiry computed from the new poll's time, so
// a management answer that was actually supposed to be stale at 12:05
// instead became fresh until 12:07. The caller must validate the answer
// against THIS original identity, never the live poll's, so its expiry and
// binding are exactly what they were from the moment the question was
// first asked.
func (a *AsyncCallbackAdapter) originalRequest(req AIRequest, now time.Time) (AIRequest, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.pending[slotKey(req)]
	if !ok || p.Result == nil || p.Consumed || now.After(p.ExpiresUTC) {
		return AIRequest{}, false
	}
	if !sameOpenQuestion(p.SessionID, p.BarWindowID, p.SnapshotID, req.SessionID, req.BarWindowID, req.SnapshotID) {
		return AIRequest{}, false
	}
	return AIRequest{
		RequestID: p.RequestID, Purpose: p.Purpose, SnapshotID: p.SnapshotID, BarWindowID: p.BarWindowID,
		SessionID: p.SessionID, PositionID: p.PositionID, Symbol: p.Symbol,
		// Timeframe and PromptVersion are descriptive, not part of the replay
		// binding, and the slot does not store them separately; the live
		// poll's values are the same build/instrument, so they are reused here.
		Timeframe: req.Timeframe, PromptVersion: req.PromptVersion,
		RequestedUTC: p.IssuedUTC, TTL: p.ExpiresUTC.Sub(p.IssuedUTC),
	}, true
}

// asyncResultReadyChecker is implemented by an Adapter whose answers arrive
// out of band, so a caller can ask "is there already something to consume"
// without that question itself counting as opening a new one, and can learn
// the ORIGINAL request identity that answer must be validated against.
type asyncResultReadyChecker interface {
	resultReady(req AIRequest, now time.Time) bool
	originalRequest(req AIRequest, now time.Time) (AIRequest, bool)
}

func asyncReady(ad Adapter, req AIRequest, now time.Time) bool {
	rc, ok := ad.(asyncResultReadyChecker)
	return ok && rc.resultReady(req, now)
}

// asyncOriginalRequest returns the identity a ready async answer must
// actually be validated against (see originalRequest), falling back to the
// caller's own live request when the adapter has nothing ready or is not an
// async adapter at all.
func asyncOriginalRequest(ad Adapter, req AIRequest, now time.Time) AIRequest {
	rc, ok := ad.(asyncResultReadyChecker)
	if !ok {
		return req
	}
	if orig, ok := rc.originalRequest(req, now); ok {
		return orig
	}
	return req
}

// sweepLocked purges pending slots and used-RequestID memory that are long
// past relevance, so neither grows without bound across a long-running
// session (AAI-04). It must be called with a.mu held, and returns the
// RequestIDs of removed slots so their snapshot file can be cleaned up AFTER
// the lock is released.
func (a *AsyncCallbackAdapter) sweepLocked(now time.Time) []string {
	var stale []string
	for key, p := range a.pending {
		if now.After(p.ExpiresUTC.Add(asyncUsedRetention)) {
			delete(a.pending, key)
			stale = append(stale, p.RequestID)
		}
	}
	for id, expiresGrace := range a.used {
		if now.After(expiresGrace) {
			delete(a.used, id)
		}
	}
	return stale
}

func (a *AsyncCallbackAdapter) removeSnapshots(ids []string) {
	if a.SnapshotDir == "" {
		return
	}
	for _, id := range ids {
		_ = os.Remove(filepath.Join(a.SnapshotDir, id+".json"))
	}
}

func (a *AsyncCallbackAdapter) ask(b Brief) (RawResponse, error) {
	q := b.Context
	if err := q.Validate(); err != nil {
		return RawResponse{}, fmt.Errorf("%w: %v", ErrProviderUnavailable, err)
	}
	now := a.now()
	key := slotKey(q)

	a.mu.Lock()
	staleIDs := a.sweepLocked(now)

	p, ok := a.pending[key]
	// AAI-04 (round 3): every branch below that evicts a slot from a.pending
	// MUST also queue its RequestID for snapshot removal. r2 only did this
	// inside sweepLocked, so a slot evicted here -- expired, already
	// consumed, or superseded by a different session/snapshot -- left its
	// "<request_id>.json" file on disk forever, since no later sweep could
	// ever find it again under a key that another slot now occupies.
	if ok && now.After(p.ExpiresUTC) {
		delete(a.pending, key)
		staleIDs = append(staleIDs, p.RequestID)
		ok = false
	}
	if ok && p.Consumed {
		delete(a.pending, key)
		staleIDs = append(staleIDs, p.RequestID)
		ok = false
	}
	// AAI-02: a slot answered for a DIFFERENT session, or a genuinely
	// different open question (see sameOpenQuestion -- DEMO2-ASYNC-PENDING-
	// 001: live observation drift alone, with the same session and the same
	// closed-bar window, is NOT a different question), is explicitly
	// cancelled here -- its answer is never relabeled onto the new context
	// that asked.
	if ok && !sameOpenQuestion(p.SessionID, p.BarWindowID, p.SnapshotID, q.SessionID, q.BarWindowID, q.SnapshotID) {
		delete(a.pending, key)
		staleIDs = append(staleIDs, p.RequestID)
		ok = false
	}

	var toWrite *asyncPendingSlot
	var out RawResponse
	var retErr error
	switch {
	case !ok:
		p = &asyncPendingSlot{
			RequestID: q.RequestID, Symbol: q.Symbol, Purpose: q.Purpose,
			SessionID: q.SessionID, SnapshotID: q.SnapshotID, BarWindowID: q.BarWindowID, PositionID: q.PositionID,
			IssuedUTC: q.RequestedUTC.UTC(), ExpiresUTC: q.RequestedUTC.UTC().Add(q.TTL),
		}
		a.pending[key] = p
		toWrite = p
		retErr = fmt.Errorf("%w: async analysis request %s opened for %s/%s, no result yet",
			ErrProviderUnavailable, p.RequestID, q.Symbol, q.Purpose)
	case p.Result == nil:
		retErr = fmt.Errorf("%w: async analysis request %s is still pending",
			ErrProviderUnavailable, p.RequestID)
	default:
		p.Consumed = true
		out = *p.Result
	}
	a.mu.Unlock()

	// Disk I/O happens AFTER the lock is released (AAI-04): a slow or
	// unavailable filesystem can delay THIS call's own return, but it can
	// never make a DIFFERENT, concurrent caller -- another ask(), or the
	// signed-callback path's completeByRequestID -- wait on a.mu for it. This
	// call's own caller (the runtime step) still waits on the write
	// synchronously, same as r2; that remaining bound is reported, not
	// claimed solved, since bounding it further (a timeout, or moving the
	// write off this call's goroutine) is out of this round's scope.
	a.removeSnapshots(staleIDs)
	if toWrite != nil {
		a.writeSnapshot(toWrite, b)
		a.dispatchOpened(toWrite, b)
	}
	return out, retErr
}

// dispatchOpened fires the newly opened question at a.Dispatcher, if one is
// configured, in its own goroutine bounded by DispatchTimeout. It never
// blocks ask()'s return and never retries: a failed or stalled send just
// means no out-of-band analysis run was notified this time, exactly as if
// Dispatcher were nil, and the question stays answerable by any other path
// (a manual run, or a later dispatch of a DIFFERENT question) until it
// expires like any other pending slot.
func (a *AsyncCallbackAdapter) dispatchOpened(p *asyncPendingSlot, b Brief) {
	if a.Dispatcher == nil {
		return
	}
	timeout := a.DispatchTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	req := asyncOutboundRequestFrom(p, b)
	d := a.Dispatcher
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, _ = d.Send(ctx, req)
	}()
}

// writeSnapshot is best-effort: a failure to write never blocks the
// deterministic path, it only means no out-of-band analysis run can be
// dispatched against this particular slot until the next one opens.
func (a *AsyncCallbackAdapter) writeSnapshot(p *asyncPendingSlot, b Brief) {
	if a.SnapshotDir == "" {
		return
	}
	doc := struct {
		RequestID               string   `json:"request_id"`
		Symbol                  string   `json:"symbol"`
		Purpose                 string   `json:"purpose"`
		IssuedUTC               string   `json:"issued_utc"`
		ExpiresUTC              string   `json:"expires_utc"`
		Brief                   Brief    `json:"brief"`
		ResponseActionWhitelist []string `json:"response_action_whitelist"`
	}{
		RequestID: p.RequestID, Symbol: p.Symbol, Purpose: p.Purpose,
		IssuedUTC: p.IssuedUTC.Format(time.RFC3339), ExpiresUTC: p.ExpiresUTC.Format(time.RFC3339),
		Brief: b,
	}
	if p.Purpose == PurposeManagement {
		doc.ResponseActionWhitelist = []string{string(ActionHold), string(ActionClose)}
	} else {
		doc.ResponseActionWhitelist = []string{string(ActionLong), string(ActionShort), string(ActionNoTrade)}
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(a.SnapshotDir, 0o700); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(a.SnapshotDir, p.RequestID+".json"), out, 0o600)
}

// pendingSnapshot returns a copy of the live slot for the given key, used
// only by AsyncCallbackServer to validate and place a result. It never
// exposes the map itself.
func (a *AsyncCallbackAdapter) pendingSnapshot(key string) (asyncPendingSlot, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.pending[key]
	if !ok {
		return asyncPendingSlot{}, false
	}
	return *p, true
}

// completeByRequestID installs a validated result on the one pending slot
// whose RequestID matches exactly, if and only if that slot is still fresh
// and not already completed. It returns a sentinel describing why it refused,
// when it does.
func (a *AsyncCallbackAdapter) completeByRequestID(requestID, symbol string, now time.Time, raw RawResponse) error {
	a.mu.Lock()
	staleIDs := a.sweepLocked(now)
	retErr := a.completeLocked(requestID, symbol, now, raw)
	a.mu.Unlock()
	// AAI-04 (round 3): the IDs sweepLocked found here are cleaned up the same
	// way ask() does it, outside the lock -- a callback that happens to run a
	// sweep must not leak the files it found either.
	a.removeSnapshots(staleIDs)
	return retErr
}

// completeLocked installs a validated result on the one pending slot whose
// RequestID matches exactly, if and only if that slot is still fresh and not
// already completed. The caller must hold a.mu.
func (a *AsyncCallbackAdapter) completeLocked(requestID, symbol string, now time.Time, raw RawResponse) error {
	// AAI-02: a RequestID that has already been completed once stays refused
	// for the rest of its retention window even if its slot was since
	// consumed, expired and reopened under the same symbol/purpose/position
	// bucket -- a used identity can never receive a second signed result.
	if _, seen := a.used[requestID]; seen {
		return errAsyncDuplicate
	}
	for _, p := range a.pending {
		if p.RequestID != requestID {
			continue
		}
		if p.Symbol != symbol {
			return errAsyncSymbolMismatch
		}
		if now.After(p.ExpiresUTC) {
			return errAsyncStale
		}
		if p.Result != nil {
			return errAsyncDuplicate
		}
		p.Result = &raw
		a.used[requestID] = p.ExpiresUTC.Add(asyncUsedRetention)
		return nil
	}
	return errAsyncUnknownRequest
}
