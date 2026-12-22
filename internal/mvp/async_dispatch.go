package mvp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"qtrs/internal/schedule"
)

// AsyncOutboundRequest is the exact, closed, non-secret contract QTRS sends
// OpenBot when AsyncCallbackAdapter opens a new question. It mirrors
// writeSnapshot's existing on-disk document exactly, so the file written for
// a manual out-of-band run and the body sent over this webhook are the SAME
// shape -- one question contract, not two.
type AsyncOutboundRequest struct {
	RequestID               string   `json:"request_id"`
	Symbol                  string   `json:"symbol"`
	Purpose                 string   `json:"purpose"`
	IssuedUTC               string   `json:"issued_utc"`
	ExpiresUTC              string   `json:"expires_utc"`
	Brief                   Brief    `json:"brief"`
	ResponseActionWhitelist []string `json:"response_action_whitelist"`
}

// AsyncOutboundEnvelopeType is the documented top-level "type" for this
// request, following the same convention as schedule.EnvelopeType.
const AsyncOutboundEnvelopeType = "qtrs.ai_async_request"

// asyncOutboundEnvelope is the documented OpenBot request body: the published
// contract requires a top-level "type", exactly as schedule.Envelope does for
// the scheduler's handoff.
type asyncOutboundEnvelope struct {
	Type string               `json:"type"`
	Data AsyncOutboundRequest `json:"data"`
}

// Body renders the canonical signed body: these exact bytes are both signed
// and sent, same rule as schedule.Handoff.Body.
func (req AsyncOutboundRequest) Body() ([]byte, error) {
	if strings.TrimSpace(req.RequestID) == "" || strings.TrimSpace(req.Symbol) == "" ||
		strings.TrimSpace(req.Purpose) == "" {
		return nil, errors.New("mvp: an async outbound request requires request_id, symbol and purpose")
	}
	return json.Marshal(asyncOutboundEnvelope{Type: AsyncOutboundEnvelopeType, Data: req})
}

// asyncOutboundRequestFrom builds the outbound contract from a newly opened
// pending slot and its originating Brief -- the exact same fields
// writeSnapshot already persists.
func asyncOutboundRequestFrom(p *asyncPendingSlot, b Brief) AsyncOutboundRequest {
	whitelist := []string{string(ActionLong), string(ActionShort), string(ActionNoTrade)}
	if p.Purpose == PurposeManagement {
		whitelist = []string{string(ActionHold), string(ActionClose)}
	}
	return AsyncOutboundRequest{
		RequestID: p.RequestID, Symbol: p.Symbol, Purpose: p.Purpose,
		IssuedUTC: p.IssuedUTC.Format(time.RFC3339), ExpiresUTC: p.ExpiresUTC.Format(time.RFC3339),
		Brief: b, ResponseActionWhitelist: whitelist,
	}
}

// BuildAsyncOutboundSignedRequest signs an AsyncOutboundRequest with the
// EXACT same documented OpenBot header/signature family
// (X-OpenBot-Timestamp / X-OpenBot-Delivery-Id / X-OpenBot-Signature,
// schedule.Sign) that AsyncCallbackServer already requires on the way back
// in, and that internal/schedule/bridge.go already uses outbound for the
// scheduler handoff -- one signature format end to end, not a second one
// invented for this path.
func BuildAsyncOutboundSignedRequest(url string, secret []byte, req AsyncOutboundRequest,
	now time.Time) (schedule.SignedRequest, error) {
	if strings.TrimSpace(url) == "" {
		return schedule.SignedRequest{}, errors.New("mvp: the async webhook route url is required")
	}
	if len(secret) < schedule.SecretMinLen {
		return schedule.SignedRequest{}, errors.New("mvp: async webhook signing secret missing or too short (fail closed)")
	}
	body, err := req.Body()
	if err != nil {
		return schedule.SignedRequest{}, err
	}
	// The delivery id only needs to be unique per question, same requirement
	// schedule.DeliveryID serves for a handoff; the request's own id already
	// is that unique identity, so it is reused directly rather than deriving
	// a second one.
	id := "async-ai-" + req.RequestID
	ts := now.UTC().Unix()
	return schedule.SignedRequest{
		URL: url, DeliveryID: id, TimestampU: ts, Body: body,
		Signature: schedule.Sign(secret, ts, id, body),
	}, nil
}

// AsyncDispatcher sends one already-opened question to OpenBot. It is the
// seam between AsyncCallbackAdapter's in-process slot bookkeeping and the
// actual signed transport: production supplies a schedule.Sender (e.g.
// schedule.HTTPSender) against a configured route and a loaded secret
// (schedule.LoadSecret); a test supplies an in-process fake, exactly as
// schedule.Sender already requires for the scheduler path, so no new fake
// infrastructure is needed here.
//
// Nothing in this codebase calls AsyncCallbackAdapter.Dispatcher by default:
// an adapter only dispatches outbound if a caller explicitly sets this field,
// same OPT-IN rule as SnapshotDir.
type AsyncDispatcher struct {
	URL    string
	Secret []byte
	Sender schedule.Sender
	Now    func() time.Time
}

// Send signs and delivers one AsyncOutboundRequest. It returns the transport
// Response for the caller to classify with schedule.Classify, and never
// panics on a nil Sender -- a Dispatcher with no Sender configured is a
// caller error, reported, not silently dropped.
func (d *AsyncDispatcher) Send(ctx context.Context, req AsyncOutboundRequest) (schedule.Response, error) {
	if d == nil || d.Sender == nil {
		return schedule.Response{}, errors.New("mvp: async dispatcher has no configured sender")
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	signed, err := BuildAsyncOutboundSignedRequest(d.URL, d.Secret, req, now())
	if err != nil {
		return schedule.Response{}, err
	}
	return d.Sender.Send(ctx, signed)
}
