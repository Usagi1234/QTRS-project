// Command qtrs-async-probe is a standalone, non-trading proof harness for the
// QTRS <-> OpenBot async AI webhook contract (docs/ASYNC_AI_WEBHOOK_CONTRACT.md).
//
// It performs exactly one round trip and exits:
//
//  1. Opens a loopback-only authenticated callback listener (same route,
//     same signature family, as the real AsyncCallbackServer).
//  2. Builds one synthetic, non-trading question and signs it with
//     internal/schedule.Sign -- the EXACT same primitive the real
//     AsyncDispatcher uses.
//  3. POSTs the signed question to a configured, already-existing OpenBot
//     webhook URL.
//  4. Waits, bounded by -wait, for a real signed callback to arrive on its
//     own loopback listener.
//  5. Validates the callback's signature and body shape, prints one
//     structured JSON result line, and exits 0 on success or non-zero
//     otherwise.
//
// It never touches any order, risk, or protection path -- it only proves the
// transport and signature contract. It never infers the callback address
// from the webhook's response or any other untrusted input: the loopback
// address it listens on is printed for the operator to configure, by hand,
// as the OpenBot routine's reply target.
//
// Two ways to make that address something Chief can actually pre-configure
// BEFORE the first signed question is sent (otherwise the ephemeral port is
// only known a few milliseconds before the send, too late to configure a
// routine's reply target):
//
//   - -callback-listen <fixed loopback addr>: skip ephemeral allocation
//     entirely and bind a specific, already-known address. Chief can
//     configure the routine's reply target to it at any time, even before
//     this probe ever runs.
//   - -confirm (or -hold <duration>) with the default ephemeral port: the
//     probe binds, prints the address, and then WAITS -- for Enter on
//     stdin, or for the fixed duration -- before sending anything, giving
//     an operator a real window to go configure the routine with the
//     now-known address.
//
// The signing secret is read ONLY from a local file outside the repo
// (-secret-path, via internal/schedule.LoadSecret, a pure file read). It is
// never logged, echoed, or defaulted.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"qtrs/internal/mvp"
	"qtrs/internal/schedule"
)

const usage = `qtrs-async-probe -- non-trading proof harness for the QTRS <-> OpenBot
async AI webhook contract (docs/ASYNC_AI_WEBHOOK_CONTRACT.md).

USAGE
  qtrs-async-probe -webhook-url <url> -secret-path <file> [flags]

REQUIRED FLAGS
  -webhook-url   The already-configured OpenBot webhook route that receives
                 the signed synthetic question. Must already exist; this
                 probe never creates, activates, or discovers one.
  -secret-path   Path to a file OUTSIDE the repo holding the shared signing
                 secret (schedule.SecretMinLen bytes minimum). Read once,
                 never logged.

OPTIONAL FLAGS
  -symbol             Synthetic symbol in the question (default "XAUUSD").
  -purpose             ENTRY_PROPOSAL | ENTRY_CHECK | POSITION_MANAGEMENT
                       (default "ENTRY_PROPOSAL").
  -callback-listen     Fixed loopback address to bind instead of an
                       OS-assigned ephemeral port (e.g. "127.0.0.1:38080").
                       Lets Chief pre-configure the routine's reply target
                       to this EXACT address before ever running this probe.
                       Default "" binds an ephemeral port.
  -confirm             After binding and printing the callback address,
                       wait for Enter on stdin before sending the question
                       -- use this with the default ephemeral port to get a
                       real window to go configure the routine first.
  -hold                Like -confirm but a fixed wait instead of Enter
                       (e.g. "2m"). Ignored if -confirm is set. Default 0.
  -send-timeout        Bound on the outbound signed POST (default 15s).
  -wait                Bound on waiting for the real signed callback after
                       the outbound POST is accepted (default 2m).

EXAMPLE A -- fixed, pre-configurable address (recommended for a real run)
  qtrs-async-probe \
    -webhook-url "https://example.invalid/configured-by-chief" \
    -secret-path "/absolute/path/outside/the/repo/async-webhook-secret" \
    -callback-listen "127.0.0.1:38080"
  # Chief configures the routine's reply target to
  # http://127.0.0.1:38080/async-ai/callback at any time before this runs.

EXAMPLE B -- ephemeral address, manual confirmation window
  qtrs-async-probe \
    -webhook-url "https://example.invalid/configured-by-chief" \
    -secret-path "/absolute/path/outside/the/repo/async-webhook-secret" \
    -confirm
  # The probe prints the bound address and waits for Enter; configure the
  # routine's reply target to the printed address, then press Enter.

This probe never reads a callback address out of the webhook's own response
body or any other untrusted input -- only from its own bound listener and
the operator's explicit configuration above.
`

func main() {
	fs := flag.NewFlagSet("qtrs-async-probe", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	webhookURL := fs.String("webhook-url", "", "already-configured OpenBot webhook route (required)")
	secretPath := fs.String("secret-path", "", "file outside the repo holding the signing secret (required)")
	symbol := fs.String("symbol", "XAUUSD", "synthetic symbol in the question")
	purpose := fs.String("purpose", mvp.PurposeEntryProposal, "ENTRY_PROPOSAL | ENTRY_CHECK | POSITION_MANAGEMENT")
	callbackListen := fs.String("callback-listen", "", "fixed loopback address (e.g. 127.0.0.1:38080) to bind instead of an ephemeral port")
	confirm := fs.Bool("confirm", false, "wait for Enter on stdin after binding, before sending the signed question")
	hold := fs.Duration("hold", 0, "wait this long after binding, before sending the signed question (ignored if -confirm is set)")
	sendTimeout := fs.Duration("send-timeout", 15*time.Second, "bound on the outbound signed POST")
	wait := fs.Duration("wait", 2*time.Minute, "bound on waiting for the real signed callback")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	if err := run(probeConfig{
		webhookURL:     *webhookURL,
		secretPath:     *secretPath,
		symbol:         *symbol,
		purpose:        *purpose,
		callbackListen: *callbackListen,
		confirm:        *confirm,
		hold:           *hold,
		sendTimeout:    *sendTimeout,
		wait:           *wait,
	}); err != nil {
		printResult(probeResult{OK: false, Error: err.Error()})
		os.Exit(1)
	}
}

type probeConfig struct {
	webhookURL     string
	secretPath     string
	symbol         string
	purpose        string
	callbackListen string
	confirm        bool
	hold           time.Duration
	sendTimeout    time.Duration
	wait           time.Duration
}

type probeResult struct {
	OK          bool            `json:"ok"`
	RequestID   string          `json:"request_id,omitempty"`
	SendStatus  int             `json:"send_status,omitempty"`
	CallbackRaw json.RawMessage `json:"callback_body,omitempty"`
	Error       string          `json:"error,omitempty"`
}

func printResult(r probeResult) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(r)
}

func run(c probeConfig) error {
	if strings.TrimSpace(c.webhookURL) == "" {
		return errors.New("-webhook-url is required")
	}
	if strings.TrimSpace(c.secretPath) == "" {
		return errors.New("-secret-path is required")
	}
	switch c.purpose {
	case mvp.PurposeEntryProposal, mvp.PurposeEntryCheck, mvp.PurposeManagement:
	default:
		return fmt.Errorf("purpose must be one of %s/%s/%s", mvp.PurposeEntryProposal, mvp.PurposeEntryCheck, mvp.PurposeManagement)
	}
	if strings.TrimSpace(c.callbackListen) != "" {
		if err := mvp.ValidateLoopbackListen(c.callbackListen); err != nil {
			return fmt.Errorf("-callback-listen: %w", err)
		}
	}

	secret, err := schedule.LoadSecret(c.secretPath)
	if err != nil {
		return fmt.Errorf("loading signing secret: %w", err)
	}

	var ln net.Listener
	if strings.TrimSpace(c.callbackListen) != "" {
		ln, err = net.Listen("tcp", c.callbackListen)
	} else {
		ln, err = mvp.LoopbackListener()
	}
	if err != nil {
		return fmt.Errorf("binding loopback callback listener: %w", err)
	}
	defer ln.Close()

	requestID, err := newProbeRequestID()
	if err != nil {
		return err
	}

	callbackCh := make(chan callbackResult, 1)
	httpSrv := &http.Server{Handler: callbackHandler(secret, requestID, c.symbol, callbackCh)}
	go func() { _ = httpSrv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	fmt.Fprintf(os.Stderr, "loopback callback listener bound at http://%s/async-ai/callback -- configure the OpenBot routine's reply target to this exact address before it answers\n", ln.Addr().String())

	if c.confirm {
		fmt.Fprintf(os.Stderr, "press Enter once the routine's reply target is configured to the address above...\n")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	} else if c.hold > 0 {
		fmt.Fprintf(os.Stderr, "waiting %s before sending, to give time to configure the routine's reply target...\n", c.hold)
		time.Sleep(c.hold)
	}

	now := time.Now().UTC()
	req := mvp.AsyncOutboundRequest{
		RequestID:               requestID,
		Symbol:                  c.symbol,
		Purpose:                 c.purpose,
		IssuedUTC:               now.Format(time.RFC3339),
		ExpiresUTC:              now.Add(30 * time.Minute).Format(time.RFC3339),
		Brief:                   mvp.Brief{Symbol: c.symbol, Timeframe: "15m"},
		ResponseActionWhitelist: responseWhitelist(c.purpose),
	}
	signed, err := mvp.BuildAsyncOutboundSignedRequest(c.webhookURL, secret, req, now)
	if err != nil {
		return fmt.Errorf("signing outbound question: %w", err)
	}

	fmt.Fprintf(os.Stderr, "sending signed question request_id=%s to %s\n", requestID, c.webhookURL)

	sendCtx, cancel := context.WithTimeout(context.Background(), c.sendTimeout)
	defer cancel()
	sender := &schedule.HTTPSender{}
	resp, sendErr := sender.Send(sendCtx, signed)
	if sendErr != nil {
		return fmt.Errorf("sending signed question: %w", sendErr)
	}
	outcome := schedule.Classify(resp, sendErr)
	fmt.Fprintf(os.Stderr, "webhook responded status=%d outcome=%s\n", resp.Status, outcome)

	select {
	case cb := <-callbackCh:
		if cb.err != nil {
			return fmt.Errorf("signed callback was refused: %w", cb.err)
		}
		printResult(probeResult{OK: true, RequestID: requestID, SendStatus: resp.Status, CallbackRaw: cb.body})
		return nil
	case <-time.After(c.wait):
		return fmt.Errorf("no valid signed callback for request_id=%s arrived within %s", requestID, c.wait)
	}
}

func responseWhitelist(purpose string) []string {
	if purpose == mvp.PurposeManagement {
		return []string{string(mvp.ActionHold), string(mvp.ActionClose)}
	}
	return []string{string(mvp.ActionLong), string(mvp.ActionShort), string(mvp.ActionNoTrade)}
}

func newProbeRequestID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generating request id: %w", err)
	}
	return "probe-" + time.Now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(buf), nil
}

type callbackResult struct {
	body json.RawMessage
	err  error
}

// callbackHandler is a minimal, self-contained verifier: it checks the EXACT
// same X-OpenBot-* HMAC-SHA256 signature family as the real
// AsyncCallbackServer, and the same closed body shape, but keeps no pending
// request bookkeeping of its own -- this probe proves transport and
// signature only, deliberately not the trading-state consume path.
func callbackHandler(secret []byte, wantRequestID, wantSymbol string, out chan<- callbackResult) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/async-ai/callback", func(w http.ResponseWriter, r *http.Request) {
		result := verifyCallback(r, secret, wantRequestID, wantSymbol)
		if result.err != nil {
			http.Error(w, "signature or body invalid: "+result.err.Error(), http.StatusUnauthorized)
		} else {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"accepted"}`))
		}
		select {
		case out <- result:
		default:
		}
	})
	return mux
}

func verifyCallback(r *http.Request, secret []byte, wantRequestID, wantSymbol string) callbackResult {
	if r.Method != http.MethodPost {
		return callbackResult{err: errors.New("method not allowed")}
	}
	body := make([]byte, 0, 4096)
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		if n > 0 {
			body = append(body, buf[:n]...)
		}
		if err != nil {
			break
		}
		if len(body) > 64*1024 {
			return callbackResult{err: errors.New("body too large")}
		}
	}

	tsHeader := r.Header.Get(schedule.HeaderTimestamp)
	deliveryID := r.Header.Get(schedule.HeaderDeliveryID)
	sig := r.Header.Get(schedule.HeaderSignature)
	if tsHeader == "" || deliveryID == "" || sig == "" {
		return callbackResult{err: errors.New("missing signature headers")}
	}
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return callbackResult{err: errors.New("timestamp header is not a Unix integer")}
	}
	if skew := time.Since(time.Unix(ts, 0).UTC()); skew > 5*time.Minute || skew < -5*time.Minute {
		return callbackResult{err: errors.New("timestamp outside the allowed clock skew")}
	}
	want := schedule.Sign(secret, ts, deliveryID, body)
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return callbackResult{err: errors.New("signature does not match")}
	}

	var parsed struct {
		RequestID   string  `json:"request_id"`
		Symbol      string  `json:"symbol"`
		Action      string  `json:"action"`
		Confidence  float64 `json:"confidence"`
		Rationale   string  `json:"rationale"`
		AnsweredUTC string  `json:"answered_utc"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		return callbackResult{err: fmt.Errorf("invalid body schema: %w", err)}
	}
	if parsed.RequestID != wantRequestID {
		return callbackResult{err: fmt.Errorf("request_id mismatch: got %q want %q", parsed.RequestID, wantRequestID)}
	}
	if parsed.Symbol != wantSymbol {
		return callbackResult{err: fmt.Errorf("symbol mismatch: got %q want %q", parsed.Symbol, wantSymbol)}
	}
	return callbackResult{body: json.RawMessage(body)}
}
