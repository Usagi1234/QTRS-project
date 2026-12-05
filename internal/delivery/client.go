package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"strings"
	"time"

	"qtrs/internal/notification"
)

// DeliveryConfig holds bounded retry defaults for producer POSTs.
type DeliveryConfig struct {
	BaseURL      string
	Token        string
	Timeout      time.Duration
	MaxAttempts  int
	BackoffStart time.Duration
	BackoffCap   time.Duration
	HTTPClient   *http.Client
}

func (c DeliveryConfig) withDefaults() DeliveryConfig {
	if c.Timeout <= 0 {
		c.Timeout = notification.DefaultRequestTimeout
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = notification.DefaultMaxAttempts
	}
	if c.BackoffStart <= 0 {
		c.BackoffStart = notification.DefaultBackoffStart
	}
	if c.BackoffCap <= 0 {
		c.BackoffCap = notification.DefaultBackoffCap
	}
	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{Timeout: c.Timeout}
	}
	return c
}

// BackendAck is the subset of ingest acknowledgment used for spool fencing.
type BackendAck struct {
	Status      string `json:"status"`
	ReportID    string `json:"report_id"`
	RawReportID int64  `json:"raw_report_id"`
	Idempotent  bool   `json:"idempotent"`
	Quarantined bool   `json:"quarantined"`
	ReceivedAt  string `json:"received_at"`
	ParseStatus string `json:"parse_status"`
}

// Outcome classifies one delivery attempt.
type Outcome struct {
	Kind   string // accepted | idempotent | quarantined | pending | failed | ambiguous | rejected
	Status int
	Ack    *BackendAck
	Body   []byte
	Err    error
}

// Client posts exact spool bytes to POST /v1/intel/reports.
type Client struct {
	Cfg  DeliveryConfig
	Gate GateOpts // mandatory full gate on every POST attempt (F-1 / C-5)
}

// DeliverOnce posts payload once without regenerating bytes.
func (c *Client) DeliverOnce(ctx context.Context, payload []byte) Outcome {
	cfg := c.Cfg.withDefaults()
	url := strings.TrimRight(cfg.BaseURL, "/") + "/v1/intel/reports"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Outcome{Kind: "failed", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Outcome{Kind: "ambiguous", Err: err}
		}
		return Outcome{Kind: "pending", Err: err}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return Outcome{Kind: "rejected", Status: resp.StatusCode, Body: body, Err: fmt.Errorf("auth failed: %d", resp.StatusCode)}
	case resp.StatusCode == http.StatusConflict:
		return Outcome{Kind: "rejected", Status: resp.StatusCode, Body: body, Err: fmt.Errorf("identifier conflict: %d", resp.StatusCode)}
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500:
		return Outcome{Kind: "pending", Status: resp.StatusCode, Body: body, Err: fmt.Errorf("server failure: %d", resp.StatusCode)}
	case resp.StatusCode == http.StatusTooManyRequests:
		return Outcome{Kind: "pending", Status: resp.StatusCode, Body: body, Err: fmt.Errorf("rate limited")}
	case resp.StatusCode >= 400 && resp.StatusCode != http.StatusUnprocessableEntity:
		return Outcome{Kind: "rejected", Status: resp.StatusCode, Body: body, Err: fmt.Errorf("client error: %d", resp.StatusCode)}
	}

	var ack BackendAck
	if err := json.Unmarshal(body, &ack); err != nil {
		// 2xx without parseable ack is ambiguous.
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return Outcome{Kind: "ambiguous", Status: resp.StatusCode, Body: body, Err: fmt.Errorf("malformed acknowledgment")}
		}
		return Outcome{Kind: "pending", Status: resp.StatusCode, Body: body, Err: err}
	}
	if ack.Quarantined || ack.Status == "quarantined" {
		return Outcome{Kind: "quarantined", Status: resp.StatusCode, Ack: &ack, Body: body}
	}
	if ack.Idempotent || ack.Status == "idempotent_retry" {
		return Outcome{Kind: "idempotent", Status: resp.StatusCode, Ack: &ack, Body: body}
	}
	if ack.Status == "accepted" || resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		return Outcome{Kind: "accepted", Status: resp.StatusCode, Ack: &ack, Body: body}
	}
	return Outcome{Kind: "ambiguous", Status: resp.StatusCode, Ack: &ack, Body: body, Err: fmt.Errorf("unexpected ack status %q", ack.Status)}
}

// prepareDeliveryGate builds the mandatory full gate from a loaded spool record.
// Permission failures return without mutating spool state.
func (c *Client) prepareDeliveryGate(reportID string, loaded *SpoolRecord) (GateOpts, error) {
	gate := c.Gate
	if gate.Sessions == nil {
		return GateOpts{}, ErrSessionNotArmed
	}
	session, err := gate.Sessions.Load()
	if err != nil {
		return GateOpts{}, err
	}
	if err := validateCeilings(session.MaxItems, session.Lateness); err != nil {
		return GateOpts{}, err
	}
	effectiveMax := CompiledMaxItems
	if gate.MaxItems > 0 && gate.MaxItems < effectiveMax {
		effectiveMax = gate.MaxItems
	}
	if session.MaxItems > 0 && session.MaxItems < effectiveMax {
		effectiveMax = session.MaxItems
	}
	gate.MaxItems = effectiveMax
	gate.AllowNNDA = true // NND-A Owner choice bound at source grant
	gate.RequirePermit = true
	gate.RequirePayloadSHA = true
	if gate.Permits == nil {
		return GateOpts{}, ErrPermitMissing
	}
	issued, err := gate.Permits.Load(reportID)
	if err != nil {
		return GateOpts{}, err
	}
	gate.PermitWant.ReportID = reportID
	gate.PermitWant.PayloadSHA256 = loaded.PayloadSHA256
	gate.PermitWant.SessionID = issued.SessionID
	gate.PermitWant.OccurrenceUTC = issued.OccurrenceUTC
	gate.PermitWant.FenceToken = issued.FenceToken
	gate.PermitWant.LifecycleToken = issued.LifecycleToken
	gate.PermitWant.Epoch = issued.Epoch
	return gate, nil
}

// restoreAfterGateRefuse returns in_flight → prior pending/retry_wait with LastError.
// Does not touch ambiguous/HTTP outcomes or another owner's in_flight lease.
func restoreAfterGateRefuse(spool *Spool, reportID, prior string, gateErr error) error {
	if prior != SpoolPending && prior != SpoolRetryWait {
		return fmt.Errorf("cannot restore gate refuse to state %s", prior)
	}
	msg := "preingest_refuse"
	if gateErr != nil {
		msg = gateErr.Error()
	}
	return spool.Transition(reportID, SpoolInFlight, prior, func(r *SpoolRecord) {
		r.LastError = msg
	})
}

// DeliverWithRetry uses unchanged payload bytes across bounded attempts.
// N-1: full gate preflight on Load bytes before Acquire; post-acquire revalidation;
// gate refusal before HTTP restores prior state. HTTP ambiguous/rejected paths unchanged.
func (c *Client) DeliverWithRetry(ctx context.Context, spool *Spool, reportID string) (Outcome, error) {
	cfg := c.Cfg.withDefaults()
	var last Outcome
	for attempt := 1; attempt <= cfg.MaxAttempts; attempt++ {
		loaded, err := spool.Load(reportID)
		if err != nil {
			return Outcome{}, err
		}
		switch loaded.State {
		case SpoolAccepted:
			return Outcome{Kind: "accepted", Status: http.StatusOK}, nil
		case SpoolRejected, SpoolQuarantined, SpoolAmbiguous, SpoolFailed:
			return Outcome{}, fmt.Errorf("%w: state=%s", ErrSpoolTerminal, loaded.State)
		case SpoolInFlight:
			return Outcome{Kind: "busy", Err: ErrSpoolBusy}, ErrSpoolBusy
		case SpoolPending, SpoolRetryWait:
			// proceed to preflight
		default:
			return Outcome{}, fmt.Errorf("spool unknown state %s", loaded.State)
		}
		prior := loaded.State
		gate, err := c.prepareDeliveryGate(reportID, loaded)
		if err != nil {
			return Outcome{Kind: "rejected", Err: err}, err
		}
		payloadPre := append([]byte(nil), loaded.Payload...)
		if err := RevalidateAcquiredSHA(payloadPre, loaded.PayloadSHA256); err != nil {
			return Outcome{Kind: "rejected", Err: err}, err
		}
		if err := ValidateFullGate(payloadPre, loaded.PayloadSHA256, gate); err != nil {
			// Pre-acquire refuse: no state mutation.
			return Outcome{Kind: "rejected", Err: err}, err
		}

		kind, rec, err := spool.AcquireInFlight(reportID, attempt)
		switch kind {
		case "accepted":
			return Outcome{Kind: "accepted", Status: http.StatusOK}, nil
		case "busy":
			return Outcome{Kind: "busy", Err: ErrSpoolBusy}, ErrSpoolBusy
		case "terminal":
			st := ""
			if rec != nil {
				st = rec.State
			}
			return Outcome{}, fmt.Errorf("%w: state=%s", ErrSpoolTerminal, st)
		case "proceed":
			// acquired under our ownership
		default:
			if err != nil {
				return Outcome{}, err
			}
			return Outcome{}, fmt.Errorf("spool acquire failed")
		}
		if err != nil {
			return Outcome{}, err
		}
		payload := append([]byte(nil), rec.Payload...)
		if err := RevalidateAcquiredSHA(payload, rec.PayloadSHA256); err != nil {
			_ = restoreAfterGateRefuse(spool, reportID, prior, err)
			return Outcome{Kind: "rejected", Err: err}, err
		}
		if err := ValidateFullGate(payload, rec.PayloadSHA256, gate); err != nil {
			if rerr := restoreAfterGateRefuse(spool, reportID, prior, err); rerr != nil {
				return Outcome{Kind: "rejected", Err: err}, fmt.Errorf("%v; restore failed: %w", err, rerr)
			}
			return Outcome{Kind: "rejected", Err: err}, err
		}
		last = c.DeliverOnce(ctx, payload)
		switch last.Kind {
		case "accepted", "idempotent":
			ackRaw, _ := json.Marshal(last.Ack)
			if terr := spool.Transition(reportID, SpoolInFlight, SpoolAccepted, func(r *SpoolRecord) {
				r.BackendAck = ackRaw
				r.LastError = ""
			}); terr != nil {
				return last, terr
			}
			return last, nil
		case "quarantined":
			ackRaw, _ := json.Marshal(last.Ack)
			if terr := spool.Transition(reportID, SpoolInFlight, SpoolQuarantined, func(r *SpoolRecord) {
				r.BackendAck = ackRaw
			}); terr != nil {
				return last, terr
			}
			return last, nil
		case "rejected":
			_ = spool.Transition(reportID, SpoolInFlight, SpoolRejected, func(r *SpoolRecord) {
				if last.Err != nil {
					r.LastError = last.Err.Error()
				}
			})
			return last, nil
		case "ambiguous":
			_ = spool.Transition(reportID, SpoolInFlight, SpoolAmbiguous, func(r *SpoolRecord) {
				if last.Err != nil {
					r.LastError = last.Err.Error()
				}
			})
			return last, nil
		default: // pending / retryable
			if attempt >= cfg.MaxAttempts {
				_ = spool.Transition(reportID, SpoolInFlight, SpoolFailed, func(r *SpoolRecord) {
					if last.Err != nil {
						r.LastError = last.Err.Error()
					}
				})
				return last, nil
			}
			delay := jitterBackoff(attempt, cfg.BackoffStart, cfg.BackoffCap)
			next := time.Now().UTC().Add(delay)
			if terr := spool.Transition(reportID, SpoolInFlight, SpoolRetryWait, func(r *SpoolRecord) {
				r.NextAttemptAt = &next
				if last.Err != nil {
					r.LastError = last.Err.Error()
				}
			}); terr != nil {
				return last, terr
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return last, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return last, nil
}

func jitterBackoff(attempt int, start, max time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	exp := float64(start) * math.Pow(2, float64(attempt-1))
	if exp > float64(max) {
		exp = float64(max)
	}
	base := time.Duration(exp)
	jitter := 0.5 + rand.Float64()*0.5
	out := time.Duration(float64(base) * jitter)
	if out > max {
		out = max
	}
	return out
}
