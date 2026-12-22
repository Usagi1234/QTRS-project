package mvp

import (
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"qtrs/internal/schedule"
)

// Errors AsyncCallbackAdapter.completeByRequestID reports. They are mapped to
// HTTP statuses by AsyncCallbackServer and never reach anything else.
var (
	errAsyncUnknownRequest = errors.New("mvp: no pending async request matches this request_id")
	errAsyncSymbolMismatch = errors.New("mvp: the callback symbol does not match the pending request")
	errAsyncStale          = errors.New("mvp: the pending async request has expired")
	errAsyncDuplicate      = errors.New("mvp: this async request already has a recorded result")
)

// asyncCallbackBody is the strict, closed-vocabulary envelope this server
// accepts. Nothing outside these fields is read, and DisallowUnknownFields
// rejects anything else outright.
type asyncCallbackBody struct {
	RequestID   string  `json:"request_id"`
	Symbol      string  `json:"symbol"`
	Action      string  `json:"action"`
	Confidence  float64 `json:"confidence"`
	Rationale   string  `json:"rationale"`
	AnsweredUTC string  `json:"answered_utc"`
}

// AsyncCallbackServer is the authenticated, loopback-scope receiver for one
// AsyncCallbackAdapter. It is OPT-IN: nothing constructs or starts it on any
// default path. It signs nothing and sends nothing; it only verifies an
// inbound request against the documented OpenBot X-OpenBot-* HMAC-SHA256
// family (internal/schedule.Sign), the same construction QTRS already uses
// outbound in internal/schedule/bridge.go, so there is exactly one signature
// format in this codebase, not two.
type AsyncCallbackServer struct {
	Adapter *AsyncCallbackAdapter
	// Secret is a TEST/SYNTHETIC signing secret only. It is never read from a
	// production credential store by this type; the caller must supply it
	// explicitly. Length must be at least schedule.SecretMinLen, fail-closed.
	Secret []byte
	// MaxClockSkew bounds how old a signed request's timestamp may be, to stop
	// a captured signed body from being replayed long after it was issued.
	MaxClockSkew time.Duration
	Now          func() time.Time
}

func (s *AsyncCallbackServer) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *AsyncCallbackServer) skew() time.Duration {
	if s.MaxClockSkew > 0 {
		return s.MaxClockSkew
	}
	return 5 * time.Minute
}

// Handler returns the single callback endpoint this server exposes. The
// caller decides how (and whether) to serve it; this type never listens on a
// socket by itself.
func (s *AsyncCallbackServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/async-ai/callback", s.handle)
	return mux
}

func (s *AsyncCallbackServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if len(s.Secret) < schedule.SecretMinLen {
		http.Error(w, "server misconfigured: signing secret too short (fail closed)", http.StatusInternalServerError)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		http.Error(w, "body unreadable", http.StatusBadRequest)
		return
	}

	if err := s.verifySignature(r, body); err != nil {
		http.Error(w, "signature invalid: "+err.Error(), http.StatusUnauthorized)
		return
	}

	var parsed asyncCallbackBody
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		http.Error(w, "invalid body schema", http.StatusBadRequest)
		return
	}

	if strings.TrimSpace(parsed.RequestID) == "" || strings.TrimSpace(parsed.Symbol) == "" {
		http.Error(w, "request_id and symbol are required", http.StatusBadRequest)
		return
	}
	action := strings.ToUpper(strings.TrimSpace(parsed.Action))
	switch action {
	case string(ActionLong), string(ActionShort), string(ActionNoTrade), string(ActionHold), string(ActionClose):
	default:
		http.Error(w, "action is not one of LONG, SHORT, NO_TRADE, HOLD, CLOSE", http.StatusBadRequest)
		return
	}
	if parsed.Confidence < 0 || parsed.Confidence > 1 {
		http.Error(w, "confidence must be in [0,1]", http.StatusBadRequest)
		return
	}
	answered, err := time.Parse(time.RFC3339, parsed.AnsweredUTC)
	if err != nil {
		http.Error(w, "answered_utc must be RFC3339 UTC", http.StatusBadRequest)
		return
	}

	now := s.now()
	if answered.After(now.Add(time.Minute)) {
		http.Error(w, "answered_utc is in the future", http.StatusBadRequest)
		return
	}

	raw := RawResponse{Action: action, Confidence: parsed.Confidence, Rationale: parsed.Rationale, UsageReported: false}
	switch err := s.Adapter.completeByRequestID(parsed.RequestID, parsed.Symbol, now, raw); {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	case errors.Is(err, errAsyncUnknownRequest):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, errAsyncSymbolMismatch):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, errAsyncStale):
		http.Error(w, err.Error(), http.StatusGone)
	case errors.Is(err, errAsyncDuplicate):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// verifySignature reproduces internal/schedule.Sign's exact preimage
// ("<unix-ts>.<delivery-id>.<body>", HMAC-SHA256, "sha256=" + hex) and
// compares it to the X-OpenBot-Signature header in constant time. The
// timestamp header must also be recent, bounded by MaxClockSkew.
func (s *AsyncCallbackServer) verifySignature(r *http.Request, body []byte) error {
	tsHeader := r.Header.Get(schedule.HeaderTimestamp)
	deliveryID := r.Header.Get(schedule.HeaderDeliveryID)
	sig := r.Header.Get(schedule.HeaderSignature)
	if tsHeader == "" || deliveryID == "" || sig == "" {
		return errors.New("missing one of " + schedule.HeaderTimestamp + "/" + schedule.HeaderDeliveryID + "/" + schedule.HeaderSignature)
	}
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return errors.New("timestamp header is not a Unix integer")
	}
	signedAt := time.Unix(ts, 0).UTC()
	now := s.now()
	if signedAt.After(now.Add(s.skew())) || signedAt.Before(now.Add(-s.skew())) {
		return errors.New("timestamp outside the allowed clock skew")
	}
	want := schedule.Sign(s.Secret, ts, deliveryID, body)
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return errors.New("signature does not match")
	}
	return nil
}

// LoopbackListener is a convenience for tests and manual runs: it binds to
// 127.0.0.1 on an OS-assigned ephemeral port and refuses anything else, so
// this receiver can never accidentally listen on a public interface.
func LoopbackListener() (net.Listener, error) {
	return net.Listen("tcp", "127.0.0.1:0")
}
