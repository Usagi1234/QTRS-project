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
	BaseURL       string
	Token         string
	Timeout       time.Duration
	MaxAttempts   int
	BackoffStart  time.Duration
	BackoffCap    time.Duration
	HTTPClient    *http.Client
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
	Cfg DeliveryConfig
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

// DeliverWithRetry uses unchanged payload bytes across bounded attempts.
// Atomic AcquireInFlight must succeed before every POST; fence failures never POST.
func (c *Client) DeliverWithRetry(ctx context.Context, spool *Spool, reportID string) (Outcome, error) {
	cfg := c.Cfg.withDefaults()
	var last Outcome
	for attempt := 1; attempt <= cfg.MaxAttempts; attempt++ {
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
			// acquired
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
