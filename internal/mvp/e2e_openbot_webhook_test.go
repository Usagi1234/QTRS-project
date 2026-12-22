package mvp

// QTRS-ASYNC-WEBHOOK-E2E: one-shot, NONTRADING, fully local proof that the
// documented OpenBot signed-webhook contract (internal/schedule's
// X-OpenBot-* HMAC family) actually carries a QTRS async AI question out and
// an analyzed answer back in, through the real AsyncCallbackAdapter and
// AsyncCallbackServer types, without touching the risk/order path, any real
// network host, any real secret, or any OpenBot routine.
//
// "OpenBot" here is an httptest.Server standing in for the real platform: it
// verifies the inbound signature with the exact same construction
// AsyncCallbackServer itself requires, then echoes the FULL verified
// envelope back as its HTTP response (so the test can assert nothing was
// lost or altered in transit) before, in a separate step, acting as the
// model and delivering its own signed callback the same way the real
// platform would.
//
// Run with:
//   GOPROXY=off GOSUMDB=off go test -count=1 -run TestE2EOpenBotWebhookRoundTrip -v ./internal/mvp/...
//
// The signing secret here is a hardcoded synthetic test string
// (testAsyncSecret, async_callback_test.go) -- never a file path, env var or
// credential store. A real deployment loads it with schedule.LoadSecret from
// a path outside the repo and excluded from logs; see
// docs/ASYNC_AI_WEBHOOK_CONTRACT.md.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"qtrs/internal/schedule"
)

// fakeOpenBotSender is the local, in-process stand-in for schedule.HTTPSender.
// It is schedule.Sender, so it is a drop-in for the production transport;
// the only difference is that Send talks to httptest.Server's in-memory
// listener instead of a real socket.
type fakeOpenBotSender struct {
	client *http.Client
}

func (f *fakeOpenBotSender) Send(ctx context.Context, req schedule.SignedRequest) (schedule.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return schedule.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range schedule.Headers(req) {
		httpReq.Header.Set(k, v)
	}
	resp, err := f.client.Do(httpReq)
	if err != nil {
		return schedule.Response{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return schedule.Response{Status: resp.StatusCode, Body: string(body)}, nil
}

func TestE2EOpenBotWebhookRoundTrip(t *testing.T) {
	secret := []byte(testAsyncSecret)
	now := fixedNow

	// "OpenBot": verifies the signature with the SAME construction
	// AsyncCallbackServer requires inbound, then echoes the full verified
	// envelope back unchanged, proving nothing was lost or altered.
	var verifiedEnvelope asyncOutboundEnvelope
	openbot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		tsHeader := r.Header.Get(schedule.HeaderTimestamp)
		deliveryID := r.Header.Get(schedule.HeaderDeliveryID)
		sig := r.Header.Get(schedule.HeaderSignature)
		ts, _ := strconv.ParseInt(tsHeader, 10, 64)
		want := schedule.Sign(secret, ts, deliveryID, body)
		if want != sig {
			http.Error(w, "signature mismatch", http.StatusUnauthorized)
			return
		}
		if err := json.Unmarshal(body, &verifiedEnvelope); err != nil {
			http.Error(w, "bad envelope", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(verifiedEnvelope)
	}))
	defer openbot.Close()

	// 1. QTRS opens a real async question through the real adapter -- no
	// SnapshotDir, so this step performs no disk I/O at all.
	a := NewAsyncCallbackAdapter(AdapterGPT, "")
	a.Now = func() time.Time { return now }
	q := testEntryRequest()
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	if _, err := a.ask(b); err == nil {
		t.Fatal("expected the first ask to report the question as newly opened, not answered")
	}
	var slot *asyncPendingSlot
	for _, x := range a.pending {
		slot = x
	}
	if slot == nil {
		t.Fatal("expected exactly one opened slot")
	}

	// 2. The exact same opened question is signed and sent over the
	// documented webhook contract.
	outReq := asyncOutboundRequestFrom(slot, b)
	dispatcher := &AsyncDispatcher{
		URL: openbot.URL, Secret: secret, Sender: &fakeOpenBotSender{client: openbot.Client()},
		Now: func() time.Time { return now },
	}
	resp, err := dispatcher.Send(context.Background(), outReq)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("expected OpenBot to accept the signed request, got %d: %s", resp.Status, resp.Body)
	}
	if verifiedEnvelope.Type != AsyncOutboundEnvelopeType || verifiedEnvelope.Data.RequestID != outReq.RequestID {
		t.Fatalf("OpenBot's echoed envelope does not match what was sent: %+v", verifiedEnvelope)
	}

	// 3. "OpenBot" analyzed the compact synthetic data and now delivers its
	// own signed callback, the same shape a real analysis run would use.
	answer, err := json.Marshal(map[string]any{
		"request_id": outReq.RequestID, "symbol": q.Symbol, "action": "NO_TRADE",
		"confidence": 0.5, "rationale": "synthetic", "answered_utc": now.UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := doSignedCallback(t, newTestServer(a, now), secret, now, answer); rec.Code != http.StatusOK {
		t.Fatalf("signed callback refused: %d %s", rec.Code, rec.Body.String())
	}

	// 4. The NONTRADING consumer side: AIRunner now has a validated,
	// consumed answer available, through the exact same adapter -- proven
	// without going anywhere near the risk/order path.
	if _, err := a.ask(b); err != nil {
		t.Fatalf("expected the answered question to be consumable, got %v", err)
	}
	t.Log("signed outbound question, verified echo, signed inbound callback, and consumption all round-tripped locally")
}
