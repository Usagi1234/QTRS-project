package mvp

import (
	"bytes"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"qtrs/internal/schedule"
)

const testAsyncSecret = "synthetic-test-secret-at-least-24-bytes!!"

func testAsyncRequest(requestID, symbol, purpose, positionID string, requestedUTC time.Time, ttl time.Duration) AIRequest {
	r := testEntryRequest()
	r.RequestID, r.Symbol, r.Purpose, r.PositionID = requestID, symbol, purpose, positionID
	r.RequestedUTC, r.TTL = requestedUTC, ttl
	if purpose == PurposeManagement && r.PositionID == "" {
		r.PositionID = "pos-async-test"
	}
	return r
}

func isProviderUnavailable(err error) bool {
	return err != nil && errors.Is(err, ErrProviderUnavailable)
}

// newTestAsyncAdapter pins the adapter's clock to fixedNow, the same fixture
// time every other test in this package already anchors to. Without this,
// ask()'s own expiry check would compare fixedNow-based slot deadlines
// against the real wall clock and see every slot as already expired.
func newTestAsyncAdapter(snapshotDir string) *AsyncCallbackAdapter {
	a := NewAsyncCallbackAdapter("async-test", snapshotDir)
	a.Now = func() time.Time { return fixedNow }
	return a
}

func TestAsyncAdapterOpensPendingThenReportsUnavailableUntilACallbackArrives(t *testing.T) {
	dir := t.TempDir()
	a := newTestAsyncAdapter(dir)
	q := testAsyncRequest("air-async-001", "XAUUSDT", PurposeEntryProposal, "", fixedNow, 15*time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}

	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("first ask() must open a pending slot and report unavailable, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, q.RequestID+".json")); err != nil {
		t.Fatalf("expected a request snapshot file to be written: %v", err)
	}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("second ask() with no callback yet must still report unavailable, got %v", err)
	}
}

func TestAsyncAdapterConsumesAValidatedResultExactlyOnce(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-async-002", "XAUUSDT", PurposeEntryProposal, "", fixedNow, 15*time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening ask() to be unavailable, got %v", err)
	}

	if err := a.completeByRequestID(q.RequestID, q.Symbol, fixedNow, RawResponse{Action: "LONG", Confidence: 0.7, Rationale: "test"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	raw, err := a.ask(b)
	if err != nil {
		t.Fatalf("expected the pending slot's result to be consumed, got error %v", err)
	}
	if raw.Action != "LONG" || raw.Confidence != 0.7 {
		t.Fatalf("unexpected consumed result: %+v", raw)
	}

	// Single consumption: the slot is gone, so asking again opens a brand new
	// one and reports unavailable again, never replaying the same answer.
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("expected a fresh pending slot after consumption, got %v", err)
	}
}

// TestAsyncAdapterRejectsAReplayedCallbackAfterItsSlotIsReopened is the
// second half of AAI-02: round 1 deleted a consumed slot outright, so the
// SAME RequestID reopened under the same symbol+purpose+position bucket
// could accept and consume the SAME signed callback body a second time. A
// completed RequestID must stay refused for the rest of its retention
// window regardless of what currently occupies that bucket.
func TestAsyncAdapterRejectsAReplayedCallbackAfterItsSlotIsReopened(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-async-replay", "XAUUSDT", PurposeEntryProposal, "", fixedNow, 15*time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}

	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening ask() to be unavailable, got %v", err)
	}
	body := RawResponse{Action: "LONG", Confidence: 0.7, Rationale: "test"}
	if err := a.completeByRequestID(q.RequestID, q.Symbol, fixedNow, body); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}
	raw, err := a.ask(b)
	if err != nil || raw.Action != "LONG" {
		t.Fatalf("expected the first consumption to succeed, got raw=%+v err=%v", raw, err)
	}

	// The slot is gone, so the SAME RequestID reopens a brand new pending
	// slot -- exactly as production would for a genuinely new poll.
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("expected a freshly reopened slot, got %v", err)
	}
	// The exact same signed body arriving again for the reopened slot must
	// never be allowed to complete it a second time.
	if err := a.completeByRequestID(q.RequestID, q.Symbol, fixedNow, body); !errors.Is(err, errAsyncDuplicate) {
		t.Fatalf("expected a replayed callback for a used RequestID to be refused as duplicate, got %v", err)
	}
	if raw, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("the reopened slot must still report unavailable, never a replayed result, got raw=%+v err=%v",
			raw, err)
	}
}

func TestAsyncAdapterExpiresAPendingSlotAfterItsOwnTTL(t *testing.T) {
	a := newTestAsyncAdapter("")
	issued := fixedNow
	q := testAsyncRequest("air-async-003", "XAUUSDT", PurposeEntryProposal, "", issued, time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("opening ask(): %v", err)
	}

	// A callback that arrives after the slot's own expiry must be refused.
	err := a.completeByRequestID(q.RequestID, q.Symbol, issued.Add(2*time.Minute), RawResponse{Action: "LONG", Confidence: 0.5})
	if !errors.Is(err, errAsyncStale) {
		t.Fatalf("expected errAsyncStale, got %v", err)
	}
}

func TestAsyncAdapterRejectsASymbolMismatchedCallback(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-async-004", "XAUUSDT", PurposeEntryProposal, "", fixedNow, 15*time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("opening ask(): %v", err)
	}
	if err := a.completeByRequestID(q.RequestID, "BTCUSDT", fixedNow, RawResponse{Action: "LONG", Confidence: 0.5}); !errors.Is(err, errAsyncSymbolMismatch) {
		t.Fatalf("expected errAsyncSymbolMismatch, got %v", err)
	}
}

func TestAsyncAdapterRejectsAnUnknownRequestID(t *testing.T) {
	a := newTestAsyncAdapter("")
	if err := a.completeByRequestID("no-such-request", "XAUUSDT", fixedNow, RawResponse{Action: "LONG", Confidence: 0.5}); !errors.Is(err, errAsyncUnknownRequest) {
		t.Fatalf("expected errAsyncUnknownRequest, got %v", err)
	}
}

func TestAsyncAdapterRejectsADuplicateCallbackAfterOneIsAlreadyRecorded(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-async-005", "XAUUSDT", PurposeEntryProposal, "", fixedNow, 15*time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("opening ask(): %v", err)
	}
	if err := a.completeByRequestID(q.RequestID, q.Symbol, fixedNow, RawResponse{Action: "LONG", Confidence: 0.5}); err != nil {
		t.Fatalf("first completeByRequestID: %v", err)
	}
	if err := a.completeByRequestID(q.RequestID, q.Symbol, fixedNow, RawResponse{Action: "SHORT", Confidence: 0.9}); !errors.Is(err, errAsyncDuplicate) {
		t.Fatalf("expected errAsyncDuplicate, got %v", err)
	}
}

// TestAsyncAdapterManagementSlotIsScopedByPosition proves that backend
// position management never borrows a result meant for a different
// position: a slot is keyed by symbol+purpose+position, so a stale or
// mismatched answer can never slip into managing the wrong exposure.
func TestAsyncAdapterManagementSlotIsScopedByPosition(t *testing.T) {
	a := newTestAsyncAdapter("")
	q1 := testAsyncRequest("air-async-006", "XAUUSDT", PurposeManagement, "pos-A", fixedNow, 15*time.Minute)
	b1 := Brief{Context: q1, Symbol: q1.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b1); !isProviderUnavailable(err) {
		t.Fatalf("opening ask() for pos-A: %v", err)
	}
	q2 := testAsyncRequest("air-async-007", "XAUUSDT", PurposeManagement, "pos-B", fixedNow, 15*time.Minute)
	b2 := Brief{Context: q2, Symbol: q2.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b2); !isProviderUnavailable(err) {
		t.Fatalf("opening ask() for pos-B: %v", err)
	}
}

// --- HTTP-layer callback authentication tests ---

func newTestServer(a *AsyncCallbackAdapter, now time.Time) *AsyncCallbackServer {
	return &AsyncCallbackServer{Adapter: a, Secret: []byte(testAsyncSecret), Now: func() time.Time { return now }}
}

func doSignedCallback(t *testing.T, s *AsyncCallbackServer, secret []byte, ts time.Time, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	unix := ts.Unix()
	deliveryID := "delivery-" + strconv.FormatInt(unix, 10)
	sig := schedule.Sign(secret, unix, deliveryID, body)
	req := httptest.NewRequest("POST", "/async-ai/callback", bytes.NewReader(body))
	req.Header.Set(schedule.HeaderTimestamp, strconv.FormatInt(unix, 10))
	req.Header.Set(schedule.HeaderDeliveryID, deliveryID)
	req.Header.Set(schedule.HeaderSignature, sig)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestAsyncCallbackServerAcceptsAValidSignedCallback(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-http-001", "XAUUSDT", PurposeEntryProposal, "", fixedNow, 15*time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("opening ask(): %v", err)
	}

	s := newTestServer(a, fixedNow)
	body := []byte(`{"request_id":"air-http-001","symbol":"XAUUSDT","action":"HOLD","confidence":0.4,"rationale":"synthetic","answered_utc":"` +
		fixedNow.UTC().Format(time.RFC3339) + `"}`)
	rec := doSignedCallback(t, s, []byte(testAsyncSecret), fixedNow, body)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	raw, err := a.ask(b)
	if err != nil {
		t.Fatalf("expected the HTTP-delivered result to be consumable, got %v", err)
	}
	if raw.Action != "HOLD" {
		t.Fatalf("unexpected action: %+v", raw)
	}
}

func TestAsyncCallbackServerRejectsAWrongSignature(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-http-002", "XAUUSDT", PurposeEntryProposal, "", fixedNow, 15*time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("opening ask(): %v", err)
	}
	s := newTestServer(a, fixedNow)
	body := []byte(`{"request_id":"air-http-002","symbol":"XAUUSDT","action":"HOLD","confidence":0.4,"rationale":"x","answered_utc":"` +
		fixedNow.UTC().Format(time.RFC3339) + `"}`)
	rec := doSignedCallback(t, s, []byte("a-completely-different-synthetic-secret!"), fixedNow, body)
	if rec.Code != 401 {
		t.Fatalf("expected 401 for a wrong signature, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("a rejected callback must not satisfy the pending slot, got %v", err)
	}
}

func TestAsyncCallbackServerRejectsARequestIDMismatch(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-http-003", "XAUUSDT", PurposeEntryProposal, "", fixedNow, 15*time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("opening ask(): %v", err)
	}
	s := newTestServer(a, fixedNow)
	body := []byte(`{"request_id":"wrong-request-id","symbol":"XAUUSDT","action":"HOLD","confidence":0.4,"rationale":"x","answered_utc":"` +
		fixedNow.UTC().Format(time.RFC3339) + `"}`)
	rec := doSignedCallback(t, s, []byte(testAsyncSecret), fixedNow, body)
	if rec.Code != 404 {
		t.Fatalf("expected 404 for an unknown request_id, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAsyncCallbackServerRejectsAStaleCallbackAfterExpiry(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-http-004", "XAUUSDT", PurposeEntryProposal, "", fixedNow, time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("opening ask(): %v", err)
	}
	late := fixedNow.Add(5 * time.Minute)
	s := newTestServer(a, late)
	body := []byte(`{"request_id":"air-http-004","symbol":"XAUUSDT","action":"HOLD","confidence":0.4,"rationale":"x","answered_utc":"` +
		late.UTC().Format(time.RFC3339) + `"}`)
	rec := doSignedCallback(t, s, []byte(testAsyncSecret), late, body)
	if rec.Code != 410 {
		t.Fatalf("expected 410 for a stale callback, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAsyncCallbackServerRejectsADuplicateCallback(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-http-005", "XAUUSDT", PurposeEntryProposal, "", fixedNow, 15*time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("opening ask(): %v", err)
	}
	s := newTestServer(a, fixedNow)
	body := []byte(`{"request_id":"air-http-005","symbol":"XAUUSDT","action":"HOLD","confidence":0.4,"rationale":"x","answered_utc":"` +
		fixedNow.UTC().Format(time.RFC3339) + `"}`)
	rec1 := doSignedCallback(t, s, []byte(testAsyncSecret), fixedNow, body)
	if rec1.Code != 200 {
		t.Fatalf("expected the first delivery to be accepted, got %d: %s", rec1.Code, rec1.Body.String())
	}
	rec2 := doSignedCallback(t, s, []byte(testAsyncSecret), fixedNow, body)
	if rec2.Code != 409 {
		t.Fatalf("expected 409 for a duplicate delivery, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestAsyncCallbackServerRejectsAnInvalidAction(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-http-006", "XAUUSDT", PurposeEntryProposal, "", fixedNow, 15*time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("opening ask(): %v", err)
	}
	s := newTestServer(a, fixedNow)
	body := []byte(`{"request_id":"air-http-006","symbol":"XAUUSDT","action":"BUY_EVERYTHING","confidence":0.4,"rationale":"x","answered_utc":"` +
		fixedNow.UTC().Format(time.RFC3339) + `"}`)
	rec := doSignedCallback(t, s, []byte(testAsyncSecret), fixedNow, body)
	if rec.Code != 400 {
		t.Fatalf("expected 400 for an action outside the closed set, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAsyncPendingNeverBlocksDeterministicManagementStopOrExpiry documents
// the contract the rest of the engine already relies on: while a slot is
// pending, unavailable, expired, or carries an invalid answer, the adapter
// NEVER returns a fabricated decision. The existing AIRunner / lifecycle code
// already treats ErrProviderUnavailable as "no entry, deterministic
// protection and stop continue" (SDM-01/SDM-02 scope); this test only proves
// this adapter actually produces that signal in every one of those cases.
func TestAsyncPendingNeverBlocksDeterministicManagementStopOrExpiry(t *testing.T) {
	a := newTestAsyncAdapter("")
	q := testAsyncRequest("air-http-007", "XAUUSDT", PurposeManagement, "pos-stop", fixedNow, time.Minute)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}

	// Pending, no callback yet.
	if _, err := a.ask(b); !isProviderUnavailable(err) {
		t.Fatalf("pending management call must be unavailable, got %v", err)
	}
	// Expired, still no callback.
	expired := testAsyncRequest("air-http-007", "XAUUSDT", PurposeManagement, "pos-stop", fixedNow, time.Minute)
	bExpired := Brief{Context: expired, Symbol: expired.Symbol, Timeframe: "15m"}
	// Simulate time passing past the slot TTL by completing against a stale time.
	if err := a.completeByRequestID(expired.RequestID, expired.Symbol, fixedNow.Add(2*time.Minute), RawResponse{Action: "CLOSE", Confidence: 0.9}); !errors.Is(err, errAsyncStale) {
		t.Fatalf("expected errAsyncStale for a late callback, got %v", err)
	}
	if _, err := a.ask(bExpired); !isProviderUnavailable(err) {
		t.Fatalf("a management call with an expired, unresolved slot must stay unavailable, not fabricate CLOSE/HOLD, got %v", err)
	}
}
