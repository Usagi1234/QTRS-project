package mvp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ErrNotifierDeliveryIncomplete reports that the worker drained its queue
// (or was stopped) without every notice actually reaching Discord — a
// notice dropped at a full queue, or one that permanently failed delivery
// (e.g. a rejected final session summary), after the SAME bounded retries
// Notify's own cycle-time sends already use. It is never retried further
// from here: Close is the one lifecycle boundary, not a resend point, and a
// permanently rejected notice (a 4xx, for instance) would only be rejected
// again. It exists so a caller can record the FACT of an incomplete
// notification, rather than read a nil Close as "everything was sent".
var ErrNotifierDeliveryIncomplete = errors.New("one or more Discord notices were not delivered")

// Notifier delivers a compact operational notice for a material event. It
// must never block trading: every implementation returns without waiting for
// the network, and a notifier that cannot deliver drops the notice rather
// than retrying forever or blocking the caller.
type Notifier interface {
	Notify(kind, message string)
	// Close drains whatever is already queued (most importantly the final
	// session summary) and stops the background worker, waiting at most
	// until ctx ends. It is the ONE lifecycle boundary: called once, at the
	// same point the runtime's own shutdown safety pass finishes, never from
	// the per-cycle trading path. After Close returns, Notify is still safe
	// to call but delivers nothing further.
	Close(ctx context.Context) error
}

// noopNotifier is the default: it posts nothing. A disabled configuration
// (discord.notifications_enabled: false, the shipped default) gets exactly
// this, so "disabled" means no outbound call is ever attempted, not merely
// that the call is expected to fail.
type noopNotifier struct{}

func (noopNotifier) Notify(string, string)       {}
func (noopNotifier) Close(context.Context) error { return nil }

// NewNotifier builds the notifier the configuration authorizes. It returns
// the no-op notifier unless discord.notifications_enabled is explicitly true,
// so a Notifier is always safe to hold and call even when the Owner has not
// authorized outbound posting.
func NewNotifier(cfg *Config) Notifier {
	if cfg == nil || cfg.Discord == nil || cfg.Discord.NotificationsEnabled == nil ||
		!*cfg.Discord.NotificationsEnabled {
		return noopNotifier{}
	}
	name := strings.TrimSpace(cfg.Discord.WebhookEnvVar)
	url := strings.TrimSpace(os.Getenv(name))
	if name == "" || url == "" {
		// Enabled but the secret is not present: fail closed to no-op rather
		// than ever constructing a request to an empty or unverified target.
		return noopNotifier{}
	}
	return newWebhookNotifier(url)
}

// webhookQueueDepth bounds how many pending notices a slow or unreachable
// webhook may accumulate before new ones are dropped. A full queue drops the
// newest notice rather than blocking its caller: the caller is risk
// management and must never wait on a network call.
const webhookQueueDepth = 32

// webhookMinInterval is the minimum spacing between two outbound sends. It
// exists so a burst of material events (for example several decisions in one
// cycle) cannot turn into a rapid-fire spam of the same channel; excess
// notices in a burst are coalesced by the queue and still delivered, just not
// faster than this.
const webhookMinInterval = 1500 * time.Millisecond

// webhookSendTimeout bounds a single HTTP attempt.
const webhookSendTimeout = 5 * time.Second

// webhookMaxAttempts bounds retries of one notice. Retries are for a
// transient failure (timeout, 5xx, connection error); a 4xx response is not
// retried, since resending the same body would not change a client error.
const webhookMaxAttempts = 3

// WebhookNotifier posts a compact notice to one Discord webhook URL. Sends
// run on a single background worker reading from a bounded, non-blocking
// queue, so Notify always returns immediately regardless of the webhook's
// health, and a backlog is bounded rather than growing without limit.
type WebhookNotifier struct {
	url    string
	client *http.Client
	queue  chan notifyItem

	mu       sync.Mutex
	dropped  int
	sent     int
	failed   int
	lastSent time.Time

	once sync.Once
	done chan struct{}
	// sendMu excludes Notify from Close: Close takes it exclusively before
	// closing the queue, so no Notify call ever sends on a closed channel,
	// and Notify takes it (shared) only to check closed/send, never to wait
	// on the network.
	sendMu sync.RWMutex
	closed bool
	// workerCtx governs the background worker's own HTTP attempts and
	// pacing/backoff sleeps. Close cancels it once the CALLER's bound
	// (ctx passed to Close) expires, so the worker actually stops — aborting
	// an in-flight send and skipping any pending sleep — instead of merely
	// ending the caller's wait while the worker keeps running unseen.
	workerCtx    context.Context
	cancelWorker context.CancelFunc
}

type notifyItem struct {
	kind    string
	message string
	atUTC   time.Time
}

func newWebhookNotifier(url string) *WebhookNotifier {
	workerCtx, cancel := context.WithCancel(context.Background())
	n := &WebhookNotifier{
		url:          url,
		client:       &http.Client{Timeout: webhookSendTimeout},
		queue:        make(chan notifyItem, webhookQueueDepth),
		done:         make(chan struct{}),
		workerCtx:    workerCtx,
		cancelWorker: cancel,
	}
	n.once.Do(func() { go n.run() })
	return n
}

// Notify enqueues a notice. It never blocks: a full queue drops the new
// notice and counts it, rather than waiting for room or delivering it late
// out of order with trading decisions it describes. After Close it is a
// no-op: the worker is gone and the queue is closed, so there is nowhere
// left to enqueue to.
func (n *WebhookNotifier) Notify(kind, message string) {
	n.sendMu.RLock()
	defer n.sendMu.RUnlock()
	if n.closed {
		return
	}
	item := notifyItem{kind: kind, message: redact(message), atUTC: time.Now().UTC()}
	select {
	case n.queue <- item:
	default:
		n.mu.Lock()
		n.dropped++
		n.mu.Unlock()
	}
}

// Close stops accepting new notices, lets the worker drain whatever is
// already queued (most importantly a final session summary), and waits for
// it to finish or for ctx to end, whichever comes first. It is safe to call
// more than once; only the first call closes the queue.
func (n *WebhookNotifier) Close(ctx context.Context) error {
	n.sendMu.Lock()
	first := !n.closed
	n.closed = true
	if first {
		close(n.queue)
	}
	n.sendMu.Unlock()
	select {
	case <-n.done:
		return n.deliveryError()
	case <-ctx.Done():
		// The caller's bound is up: the worker itself must stop now, not
		// merely the caller's wait. Cancelling workerCtx aborts any
		// in-flight HTTP attempt and skips any pending pacing/backoff sleep,
		// so the worker actually exits rather than continuing to send
		// unseen after Close has returned. The join below is itself bounded
		// by workerCancel having made every remaining step return promptly.
		n.cancelWorker()
		<-n.done
		err := ctx.Err()
		if de := n.deliveryError(); de != nil {
			// Both facts matter and must both still be found by errors.Is:
			// the bound expired, AND (regardless of why) some notice was
			// never actually delivered.
			err = fmt.Errorf("%w; %w", err, de)
		}
		return err
	}
}

// deliveryError reports any notice the worker could not deliver — dropped
// at a full queue, or permanently failed after retries (most importantly a
// rejected final session summary) — as a FACT the caller must record, never
// as something Close itself retries.
func (n *WebhookNotifier) deliveryError() error {
	n.mu.Lock()
	sent, failed, dropped := n.sent, n.failed, n.dropped
	n.mu.Unlock()
	if failed == 0 && dropped == 0 {
		return nil
	}
	return fmt.Errorf("%w: sent=%d failed=%d dropped=%d", ErrNotifierDeliveryIncomplete, sent, failed, dropped)
}

// Stats reports delivery counters, for a status report or a test. It takes no
// lock the caller must coordinate: the counters are read under the
// notifier's own mutex.
func (n *WebhookNotifier) Stats() (sent, failed, dropped int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.sent, n.failed, n.dropped
}

// run is the one background worker. It paces sends to webhookMinInterval and
// retries a transient failure up to webhookMaxAttempts before giving up on
// that one notice and moving to the next.
func (n *WebhookNotifier) run() {
	defer close(n.done)
	for item := range n.queue {
		n.pace()
		n.deliver(item)
	}
}

func (n *WebhookNotifier) pace() {
	n.mu.Lock()
	wait := webhookMinInterval - time.Since(n.lastSent)
	n.mu.Unlock()
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-t.C:
		case <-n.workerCtx.Done():
		}
	}
}

func (n *WebhookNotifier) deliver(item notifyItem) {
	if n.workerCtx.Err() != nil {
		// Close's bound already expired: the worker stops here rather than
		// still attempting a send after it is supposed to be gone.
		n.mu.Lock()
		n.failed++
		n.mu.Unlock()
		return
	}
	body, err := json.Marshal(map[string]any{"content": formatNotice(item)})
	if err != nil {
		n.mu.Lock()
		n.failed++
		n.mu.Unlock()
		return
	}
	backoff := 500 * time.Millisecond
	for attempt := 1; attempt <= webhookMaxAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(n.workerCtx, webhookSendTimeout)
		ok, retryable := n.attempt(ctx, body)
		cancel()
		n.mu.Lock()
		n.lastSent = time.Now().UTC()
		n.mu.Unlock()
		if ok {
			n.mu.Lock()
			n.sent++
			n.mu.Unlock()
			return
		}
		if !retryable || attempt == webhookMaxAttempts || n.workerCtx.Err() != nil {
			n.mu.Lock()
			n.failed++
			n.mu.Unlock()
			return
		}
		t := time.NewTimer(backoff)
		select {
		case <-t.C:
		case <-n.workerCtx.Done():
			t.Stop()
			n.mu.Lock()
			n.failed++
			n.mu.Unlock()
			return
		}
		backoff *= 2
	}
}

// attempt makes one HTTP call. The second return value reports whether a
// failure is worth retrying: a timeout, a connection error or a 5xx is; a 4xx
// is a permanent rejection of this body and is not.
func (n *WebhookNotifier) attempt(ctx context.Context, body []byte) (ok, retryable bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return false, false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		return false, true
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, false
	}
	return false, resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
}

// formatNotice renders a compact, Thai-language operational line. It carries
// only the fields the caller already decided were safe to summarize; it never
// receives or echoes a request body, a header or an environment value.
func formatNotice(item notifyItem) string {
	out := fmt.Sprintf("[QTRS] %s — %s (%s UTC)", item.kind, item.message,
		item.atUTC.Format("15:04:05"))
	if len(out) > 1900 {
		out = out[:1900] + "…"
	}
	return out
}

// secretPatterns catches values that look like a credential or URL even
// though the caller is only expected to pass known-safe trading fields. This
// is defense in depth, not the primary control — the primary control is that
// the message is built from typed, already-public fields, never from a raw
// error that might wrap a credential.
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)https?://\S+`),
	regexp.MustCompile(`[A-Za-z0-9_\-]{32,}`),
}

func redact(s string) string {
	for _, p := range secretPatterns {
		s = p.ReplaceAllString(s, "[redacted]")
	}
	return s
}
