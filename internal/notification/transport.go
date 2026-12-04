package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SendResult classifies transport outcomes for the dispatcher.
type SendResult struct {
	Kind       string // sent | retryable | permanent | unknown
	Status     int
	MessageID  string
	ChannelID  string
	Ack        string
	RetryAfter time.Duration
	Err        error
}

// Transport delivers a redacted Discord payload.
type Transport interface {
	Send(ctx context.Context, payload []byte) SendResult
}

// FakeTransport records sends without network I/O.
type FakeTransport struct {
	mu      sync.Mutex
	Calls   [][]byte
	Script  []SendResult // optional scripted responses per call
	Default SendResult
}

func (f *FakeTransport) Send(ctx context.Context, payload []byte) SendResult {
	_ = ctx
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]byte(nil), payload...)
	f.Calls = append(f.Calls, cp)
	idx := len(f.Calls) - 1
	if idx < len(f.Script) {
		return f.Script[idx]
	}
	if f.Default.Kind != "" {
		return f.Default
	}
	return SendResult{Kind: "sent", Status: 204, Ack: "fake-ok", MessageID: fmt.Sprintf("fake-%d", idx+1), ChannelID: "fake-channel"}
}

// HTTPDiscordTransport posts to DISCORD_WEBHOOK_URL. Prefer FakeTransport until Owner-authorized.
// Live success requires wait=true semantics, nonempty message id, and exact ExpectedChannelID match.
type HTTPDiscordTransport struct {
	WebhookURL        string
	Client            *http.Client
	Wait              bool
	ExpectedChannelID string
	// StrictAck when true (default for live): missing id/channel or mismatched channel => not sent.
	StrictAck bool
}

func (t *HTTPDiscordTransport) Send(ctx context.Context, payload []byte) SendResult {
	if strings.TrimSpace(t.WebhookURL) == "" {
		return SendResult{Kind: "permanent", Err: fmt.Errorf("DISCORD_WEBHOOK_URL empty")}
	}
	if strings.TrimSpace(t.ExpectedChannelID) == "" {
		return SendResult{Kind: "permanent", Err: fmt.Errorf("expected channel id required")}
	}
	client := t.Client
	if client == nil {
		client = &http.Client{Timeout: DefaultRequestTimeout}
	}
	url := t.WebhookURL
	// wait=true is mandatory for live acknowledgment (Wait field retained for callers; always enforced).
	_ = t.Wait
	if strings.Contains(url, "?") {
		if !strings.Contains(url, "wait=true") {
			url += "&wait=true"
		}
	} else {
		url += "?wait=true"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return SendResult{Kind: "permanent", Err: fmt.Errorf("%s", RedactSecrets(err.Error()))}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return SendResult{Kind: "unknown", Err: fmt.Errorf("%s", RedactSecrets(err.Error()))}
		}
		return SendResult{Kind: "retryable", Err: fmt.Errorf("%s", RedactSecrets(err.Error()))}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		ra := parseRetryAfter(resp.Header.Get("Retry-After"))
		return SendResult{Kind: "retryable", Status: resp.StatusCode, RetryAfter: ra, Err: fmt.Errorf("discord 429")}
	case resp.StatusCode >= 500:
		return SendResult{Kind: "retryable", Status: resp.StatusCode, Err: fmt.Errorf("discord %d", resp.StatusCode)}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
		return SendResult{Kind: "permanent", Status: resp.StatusCode, Err: fmt.Errorf("discord %d", resp.StatusCode)}
	case resp.StatusCode >= 400:
		return SendResult{Kind: "permanent", Status: resp.StatusCode, Err: fmt.Errorf("discord %d", resp.StatusCode)}
	default:
		msgID := ""
		channelID := ""
		var parsed map[string]any
		if json.Unmarshal(body, &parsed) == nil {
			if v, ok := parsed["id"].(string); ok {
				msgID = strings.TrimSpace(v)
			}
			if v, ok := parsed["channel_id"].(string); ok {
				channelID = strings.TrimSpace(v)
			}
		}
		if msgID == "" || channelID == "" {
			return SendResult{Kind: "unknown", Status: resp.StatusCode, Err: fmt.Errorf("ambiguous discord ack: missing message or channel id")}
		}
		if channelID != strings.TrimSpace(t.ExpectedChannelID) {
			return SendResult{Kind: "permanent", Status: resp.StatusCode, ChannelID: channelID, MessageID: msgID, Err: fmt.Errorf("unexpected channel_id")}
		}
		return SendResult{Kind: "sent", Status: resp.StatusCode, MessageID: msgID, ChannelID: channelID, Ack: "http-ok"}
	}
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return 0
}
