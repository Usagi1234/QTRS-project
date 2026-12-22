package mvp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestNotifierDisabledByDefaultPostsNothing proves that the shipped-default
// configuration (notifications_enabled: false) never attempts an outbound
// call, even though a webhook env var happens to be set to a real local
// server: the gate is the flag, not the secret's presence.
func TestNotifierDisabledByDefaultPostsNothing(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("QTRS_TEST_WEBHOOK", srv.URL)
	cfg := loadNotifierTestConfig(t, false)
	n := NewNotifier(cfg)
	if _, ok := n.(*WebhookNotifier); ok {
		t.Fatal("notifications_enabled: false must compose the no-op notifier, not a webhook sender")
	}
	n.Notify("เปิดโพซิชัน", "entry: LONG 0.01 filled and protected")
	time.Sleep(100 * time.Millisecond)
	if atomic.LoadInt32(&hits) != 0 {
		t.Fatal("a disabled notifier must never call the network")
	}
}

// TestNotifierEnabledPostsCompactThaiNotice proves that once explicitly
// authorized, the notifier posts to the configured loopback endpoint, that
// the content carries the Thai-language kind and the message, and that
// Notify itself returns immediately rather than waiting for the HTTP round
// trip (so it can never block risk management).
func TestNotifierEnabledPostsCompactThaiNotice(t *testing.T) {
	received := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		received <- string(buf[:n])
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("QTRS_TEST_WEBHOOK", srv.URL)
	cfg := loadNotifierTestConfig(t, true)
	n := NewNotifier(cfg)
	wn, ok := n.(*WebhookNotifier)
	if !ok {
		t.Fatal("notifications_enabled: true must compose the webhook notifier")
	}

	start := time.Now()
	n.Notify("เปิดโพซิชัน", "entry: LONG 0.01 filled and protected")
	if time.Since(start) > 50*time.Millisecond {
		t.Fatal("Notify must return immediately; it must never wait on the network")
	}

	select {
	case body := <-received:
		if !strings.Contains(body, "เปิดโพซิชัน") || !strings.Contains(body, "entry: LONG") {
			t.Fatalf("the posted body is missing the kind or the message: %s", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the enabled notifier never posted")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		sent, failed, dropped := wn.Stats()
		if sent == 1 && failed == 0 && dropped == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("want 1 sent, 0 failed, 0 dropped; got sent=%d failed=%d dropped=%d", sent, failed, dropped)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestNotifierRedactsSecretLookingContent proves the defense-in-depth
// redaction: a URL or a long token-shaped run inside a message is scrubbed
// before it leaves the process, even though the caller is only expected to
// pass already-safe fields.
func TestNotifierRedactsSecretLookingContent(t *testing.T) {
	received := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		received <- string(buf[:n])
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("QTRS_TEST_WEBHOOK", srv.URL)
	cfg := loadNotifierTestConfig(t, true)
	n := NewNotifier(cfg)
	n.Notify("ข้อผิดพลาด", "cycle failed: dial https://example.com/x?token=abcdefghijklmnopqrstuvwxyz0123456789 refused")

	select {
	case body := <-received:
		if strings.Contains(body, "https://") || strings.Contains(body, "abcdefghijklmnopqrstuvwxyz0123456789") {
			t.Fatalf("the posted body still carries the URL or token: %s", body)
		}
		if !strings.Contains(body, "[redacted]") {
			t.Fatalf("expected a redaction marker: %s", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the notifier never posted")
	}
}

// TestNotifierRetriesTransientFailureThenSucceeds proves bounded retry on a
// transient (5xx) failure, and that the retry eventually succeeds without
// the caller doing anything further.
func TestNotifierRetriesTransientFailureThenSucceeds(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&attempts, 1) < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("QTRS_TEST_WEBHOOK", srv.URL)
	cfg := loadNotifierTestConfig(t, true)
	wn := NewNotifier(cfg).(*WebhookNotifier)
	wn.Notify("ข้อผิดพลาด", "cycle failed: transient")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sent, _, _ := wn.Stats(); sent == 1 {
			if atomic.LoadInt32(&attempts) < 2 {
				t.Fatal("succeeded without the retry actually happening")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the notifier never recovered after a transient failure")
}

// TestNotifierDoesNotRetryClientError proves a 4xx is treated as a permanent
// rejection of the body, not retried, so a persistently broken webhook URL
// cannot turn into an unbounded retry loop.
func TestNotifierDoesNotRetryClientError(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	t.Setenv("QTRS_TEST_WEBHOOK", srv.URL)
	cfg := loadNotifierTestConfig(t, true)
	wn := NewNotifier(cfg).(*WebhookNotifier)
	wn.Notify("ข้อผิดพลาด", "cycle failed: permanent")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, failed, _ := wn.Stats(); failed == 1 {
			if got := atomic.LoadInt32(&attempts); got != 1 {
				t.Fatalf("a 4xx must not be retried; got %d attempts", got)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the failure was never recorded")
}

// TestNotifierQueueDropsRatherThanBlocks proves that Notify never blocks the
// caller even when the queue is saturated by a stalled downstream: a full
// queue drops the newest notice and counts it instead of waiting for room.
func TestNotifierQueueDropsRatherThanBlocks(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
		w.WriteHeader(http.StatusOK)
	}))
	defer func() { close(block); srv.Close() }()

	t.Setenv("QTRS_TEST_WEBHOOK", srv.URL)
	cfg := loadNotifierTestConfig(t, true)
	wn := NewNotifier(cfg).(*WebhookNotifier)

	start := time.Now()
	for i := 0; i < webhookQueueDepth+8; i++ {
		wn.Notify("เปิดโพซิชัน", "entry: filling the queue")
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("Notify must never block, even against a saturated queue and a stalled server")
	}
	_, _, dropped := wn.Stats()
	if dropped == 0 {
		t.Fatal("expected the overflow to be dropped and counted, not silently accepted")
	}
}

// TestNotifierCloseDrainsTheFinalQueuedSummaryBeforeStopping proves the
// SDM-02 lifecycle boundary: a final session-summary notice queued right
// before Close is still delivered, because Close waits for the worker to
// actually drain instead of just signalling it and returning.
func TestNotifierCloseDrainsTheFinalQueuedSummaryBeforeStopping(t *testing.T) {
	received := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		received <- string(buf[:n])
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("QTRS_TEST_WEBHOOK", srv.URL)
	cfg := loadNotifierTestConfig(t, true)
	wn := NewNotifier(cfg).(*WebhookNotifier)

	wn.Notify("สรุปเซสชัน", "session closed automatically: net 0.00")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := wn.Close(ctx); err != nil {
		t.Fatalf("Close must drain and return cleanly, got: %v", err)
	}
	select {
	case body := <-received:
		if !strings.Contains(body, "สรุปเซสชัน") {
			t.Fatalf("the final summary never reached the server: %s", body)
		}
	default:
		t.Fatal("Close returned before the queued final summary was actually sent")
	}
	// After Close, Notify is a safe no-op: it neither panics nor delivers.
	wn.Notify("ข้อผิดพลาด", "must not be delivered after Close")
	select {
	case body := <-received:
		t.Fatalf("a notice sent after Close must never be delivered: %s", body)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestNotifierCloseIsBoundedAgainstAPermanentlyStalledServer proves Close
// never hangs forever: against a server that never responds, it returns a
// truthful bounded failure (the caller's ctx error) instead of blocking
// process shutdown. It also proves the WORKER itself stopped, not merely the
// caller's wait: the attempt counter must not move once Close has returned,
// even though the handler is still ready to accept a request.
func TestNotifierCloseIsBoundedAgainstAPermanentlyStalledServer(t *testing.T) {
	var attempts int32
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		<-block
	}))
	defer func() { close(block); srv.Close() }()

	t.Setenv("QTRS_TEST_WEBHOOK", srv.URL)
	cfg := loadNotifierTestConfig(t, true)
	wn := NewNotifier(cfg).(*WebhookNotifier)
	wn.Notify("ข้อผิดพลาด", "will stall against the server forever")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := wn.Close(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a permanently stalled server must bound Close to the caller's ctx, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Close must not itself wait beyond the bound: took %v", elapsed)
	}
	// Close only returns, in this branch, after <-n.done: the worker
	// goroutine (run) has already closed it and returned. This is the actual
	// join, checked directly rather than inferred from attempt counts.
	select {
	case <-wn.done:
	default:
		t.Fatal("Close returned past its ctx deadline without the worker goroutine having actually exited " +
			"(done is not closed) — Close only bounded the caller's wait, it did not join the worker")
	}
	afterClose := atomic.LoadInt32(&attempts)
	time.Sleep(300 * time.Millisecond)
	if got := atomic.LoadInt32(&attempts); got != afterClose {
		t.Fatalf("the worker kept sending after Close returned: %d attempts at Close, %d afterward — "+
			"Close only bounded the caller's wait, it did not actually stop the worker", afterClose, got)
	}
}

// loadNotifierTestConfig loads the approved example policy and switches only
// notifications_enabled, pointing the webhook env var name at QTRS_TEST_WEBHOOK
// (never a real Discord URL).
func loadNotifierTestConfig(t *testing.T, enabled bool) *Config {
	t.Helper()
	s := exampleYAML(t)
	s = strings.Replace(s, `webhook_url_env: "DISCORD_WEBHOOK_URL"`, `webhook_url_env: "QTRS_TEST_WEBHOOK"`, 1)
	if enabled {
		s = strings.Replace(s, "notifications_enabled: false", "notifications_enabled: true", 1)
	}
	cfg, err := LoadConfig(writeTemp(t, s))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}
