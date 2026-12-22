# QTRS ⇄ OpenBot Async AI Webhook Contract (Demo-only, opt-in, not activated)

Status: the opt-in wiring and both inbound/outbound signing paths are
implemented and test-proven locally, including through the real composed
`ComposeDemo`/`DemoProcess` runtime (`internal/mvp/async_composed_test.go`,
`internal/mvp/e2e_openbot_webhook_test.go`). This is Demo/paper-trading
research code only — research and paper trading only, live trading disabled,
per QTRS policy. It is NOT "going live": no default configuration enables it,
no real secret or endpoint has been configured, and no real network call has
been made. This document, plus the harness in section 6, is what Chief needs
to configure and run the real routine and secret; neither this document nor
this task does that itself.

## 1. One signature format, two directions

Both directions reuse the SAME primitive, `internal/schedule.Sign` (already
used by the scheduler's outbound `Handoff` protocol in
`internal/schedule/bridge.go`). There is no second signing scheme anywhere in
this contract.

Headers (request and callback both use these three):

| Header | Meaning |
|---|---|
| `X-OpenBot-Timestamp` | Unix seconds, signer's clock |
| `X-OpenBot-Delivery-Id` | Unique per message, used as part of the signed preimage |
| `X-OpenBot-Signature` | `sha256=` + hex(HMAC-SHA256(secret, `"<ts>.<deliveryId>.<body>"`)) |

Receiver verification (both directions): recompute `schedule.Sign(secret, ts,
deliveryId, rawBody)` and compare to the header. Reject on mismatch, missing
header, non-numeric timestamp, or `|now - ts| > MaxClockSkew` (default 5m on
the QTRS inbound side, see `AsyncCallbackServer.MaxClockSkew`).

The secret must be at least `schedule.SecretMinLen` (24) bytes and must come
from `schedule.LoadSecret(path, excludedPaths...)` reading a file outside the
repo in production — never hardcoded, never logged, never put in this repo.
In tests it is the existing synthetic constant `testAsyncSecret`
(`internal/mvp/async_callback_test.go`) only.

## 2. QTRS → OpenBot: the question (outbound)

QTRS opens an async question when `AsyncCallbackAdapter.ask()` has no pending
or usable answer. The body sent is `AsyncOutboundRequest`
(`internal/mvp/async_dispatch.go`), wrapped in an envelope:

```json
{
  "type": "qtrs.ai_async_request",
  "data": {
    "request_id": "string, unique per question",
    "symbol": "string, e.g. XAUUSD",
    "purpose": "ENTRY_PROPOSAL | ENTRY_CHECK | POSITION_MANAGEMENT",
    "issued_utc": "RFC3339",
    "expires_utc": "RFC3339",
    "brief": { "...": "compact synthetic market/position context, no secrets" },
    "response_action_whitelist": ["LONG", "SHORT", "NO_TRADE"]
  }
}
```

`response_action_whitelist` is `["LONG","SHORT","NO_TRADE"]` for
`entry_proposal`/`entry_check`, or `["HOLD","CLOSE"]` for `management`.

Delivery: `BuildAsyncOutboundSignedRequest(url, secret, req, now)` builds the
signed envelope using delivery id `"async-ai-" + request_id`; `AsyncDispatcher.Send`
sends it through any `schedule.Sender`. Nothing calls this automatically yet —
it is opt-in, exactly like `AsyncCallbackAdapter.SnapshotDir`.

## 3. OpenBot → QTRS: the answer (inbound callback)

OpenBot (the real analysis run) POSTs to `AsyncCallbackServer`'s one route,
`POST /async-ai/callback` (loopback-only listener,
`AsyncCallbackServer.LoopbackListener()` binds `127.0.0.1:0`), signed the same
way, with this strict, closed body (`asyncCallbackBody`,
`internal/mvp/async_callback_server.go`; unknown fields rejected):

```json
{
  "request_id": "must match an open, unconsumed, unexpired request_id",
  "symbol": "must match that request's symbol",
  "action": "LONG | SHORT | NO_TRADE | HOLD | CLOSE",
  "confidence": 0.0,
  "rationale": "string",
  "answered_utc": "RFC3339"
}
```

Failure modes the server already returns (mapped to HTTP status, never
reaches anything else): unknown `request_id`, symbol mismatch, expired
request, duplicate answer to an already-answered `request_id`.

## 4. The opt-in composed wiring (`ai.async_subscription`)

`ComposeDemo`/`composeBound`/`composeDemo` (`internal/mvp/composition.go`)
now construct a real `AsyncCallbackAdapter`/`AsyncCallbackServer` — and,
optionally, an `AsyncDispatcher` — but ONLY when the new, OPT-IN
`ai.async_subscription` config block (`AsyncSubscriptionConfig`,
`internal/mvp/config.go`) is explicitly enabled. Leaving it absent or
`enabled: false` (the state of every shipped config, including
`configs/demo_mvp.example.yaml`) leaves every existing paid-provider
(`HTTPProvider`) path completely unchanged — this is not a change to the
default policy, see section 4a.

```yaml
ai:
  entry_policy:
    proposer: "gpt"
    checker: "claude"
    require_agreement: false   # selected single-provider default for this path
  async_subscription:
    enabled: true
    secret_path: "/absolute/path/outside/the/repo/async-webhook-secret"
    dispatch_url: "https://example.invalid/configured-by-chief"
    dispatch_timeout: 10s
    callback_listen: "127.0.0.1:38080"   # optional, see below
```

(The full, commented version of this example lives in
`configs/demo_mvp.example.yaml` right below its live `ai:` block — the
shipped file's own LIVE `require_agreement` stays `true`, per section 4a;
this `false` value is explicit only inside the commented async_subscription
example, never silently applied to the shared fixture.)

- `secret_path` is read with `schedule.LoadSecret` (a pure file read — it
  never creates, generates, or requests a secret). The secret itself must
  already exist at that path, created/configured through the OpenBot
  routine UI; this task never creates or touches that file.
- `dispatch_url` is optional. If set, a newly opened question is sent to it
  in a bounded background goroutine (`AsyncCallbackAdapter.dispatchOpened`,
  `internal/mvp/async_adapter.go`) that never blocks the caller — the
  runtime step and its own stop path included — and is capped by
  `dispatch_timeout` (default 10s). If left empty, the loopback callback
  listener still runs (so a manually triggered analysis run can still
  answer a question), but no outbound call is ever attempted.
- GPT is the single provider composed by default once this block is
  enabled; Claude is added only when `ai.entry_policy.require_agreement`
  (the EXISTING dual-consensus flag, unchanged) is also true — dual
  consensus stays available, it is just not the async-subscription default.
  Internally, BOTH names are always composed as lightweight
  `AsyncCallbackAdapter` placeholders once this block is enabled (never as
  a paid `HTTPProvider`) so `Registry.Resolve`'s existing requirement that
  both the proposer and the checker be present never forces real-provider
  model/key-env/per-token metadata onto an adapter this mode does not use.
  Only the active name (GPT, or both in dual-consensus mode) gets a real
  outbound dispatcher and callback listener — an inactive placeholder is
  never listened for and never billed.
- `ai.providers_enabled` is NOT required when `ai.async_subscription` is
  enabled (`AsyncSubscriptionEnabled`, `internal/mvp/config.go`): an
  `AsyncCallbackAdapter` never calls a paid provider, so a subscription-only
  serve is not forced to also opt into real-provider calls it never makes.
  `LoadServiceBindings`'s model-metadata completeness check is skipped the
  same way for a subscription-only serve (`cmd/qtrs-demo serve` passes
  `!AsyncSubscriptionEnabled(cfg)` as `requireModelMetadata`); every other,
  unrelated call site (`qtrs-demo ext`, the EXT-R2 trial guard, their own
  tests) keeps requiring it exactly as before.
- `callback_listen` is OPTIONAL: a fixed loopback address (e.g.
  `"127.0.0.1:38080"`) for the primary (GPT) callback listener, validated
  loopback-only. Left empty, the listener binds an OS-assigned ephemeral
  port — fine for a test, but undisclosed until the process is already
  running, too late to pre-configure an OpenBot routine's reply target. Set
  this to let Chief configure that EXACT address into the routine before
  the process (or the proof harness, section 6) ever runs. Only applies to
  the actually-active GPT listener in the shipped single-provider default;
  Claude's listener in dual-consensus mode still binds an ephemeral port
  (outside this round's scope).
- Even without a fixed `callback_listen`, the bound (ephemeral or fixed)
  address is no longer silently discarded: `DemoProcess.OnAsyncReady`
  (`internal/mvp/composition.go`) is a general, production-usable hook
  `cmd/qtrs-demo serve` wires to its existing operator-visible stderr
  logger, so the address is always reported somewhere an operator can read
  it before the first real question needs an answer.
- The loopback listener's lifetime is tied exactly to the process context:
  `DemoProcess.startAsyncServers` (called from `Run`, after `Startup`,
  before the runtime loop starts) binds it, and a goroutine watching
  `ctx.Done()` closes it — no listener is bound during `composeDemo` itself.
- Manual routine id `afc70e25-e90b-41f8-b0ad-252f569c465e` is disabled and
  has no signed-trigger proof; only the accepted manual-agent → Go path has
  been exercised before.

### 4a. Why the shipped default policy (`require_agreement: true`) is unchanged

An earlier attempt flipped `configs/demo_mvp.example.yaml`'s
`require_agreement` to `false` directly, to express "GPT primary by
default." That file is also the shared baseline fixture
(`freshConfig(t)`, `internal/mvp/config_test.go`) for many unrelated
`internal/mvp` tests, so the change silently broke dual-consensus tests that
assume the shipped default is `true`. The single-provider-by-default
behaviour is instead scoped entirely inside the new opt-in
`ai.async_subscription` path (section 4), leaving the shipped example and
every test that loads it untouched.

## 5. Proof so far (local only, no network, no secret file)

- `internal/mvp/e2e_openbot_webhook_test.go`'s `TestE2EOpenBotWebhookRoundTrip`
  stands an `httptest.Server` in for OpenBot in-process: it verifies the
  signed outbound question with the exact header/signature format above,
  echoes the envelope back for fidelity, then delivers a signed callback
  through the real `AsyncCallbackAdapter` consume path — all with the
  synthetic test secret, no real host, no real credential, no routine
  invoked.
- `internal/mvp/async_composed_test.go`'s
  `TestComposedAsyncSubscriptionRealListenerAnswersConfiguredFlow` goes one
  level further: it builds a real `composeDemo` process with
  `ai.async_subscription`-equivalent wiring (single-provider, GPT only),
  actually starts `DemoProcess.startAsyncServers`'s real loopback HTTP
  listener, issues a real `/start` control command and `Runtime.Step` to
  open a real question, sends a real signed HTTP POST to answer it, and
  confirms both the answer is consumed AND the checker (`AdapterClaude`) is
  never called in single-provider mode. It also confirms the listener
  closes once the process context is cancelled.
- `TestAsyncDispatchNeverBlocksOnAStalledOutboundEndpoint` (same file)
  proves the background outbound dispatch never blocks `ask()`'s caller
  even when the configured endpoint accepts a connection and then never
  responds, and that a question never successfully dispatched still
  expires on its own TTL rather than being kept alive by the stalled
  attempt.
- `internal/mvp/async_simplification_test.go` (AAI05/AAI06 corrections,
  this round): `TestServiceSwitchesOnAcceptsSubscriptionOnlyWithoutProvidersEnabled`
  and `TestLoadServiceBindingsSubscriptionOnlySkipsModelMetadata` prove a
  subscription-only serve starts with `ai.providers_enabled: false` and no
  legacy model/key-env metadata;
  `TestComposedSingleProviderAsyncNeverBuildsUnusedClaudeProvider` proves,
  through the real exported `ComposeDemo`, that an empty/incomplete Claude
  `ModelBinding` never blocks single-provider async composition (no unused
  `HTTPProvider` is built for it);
  `TestComposedAsyncListenerAddressAvailableBeforeOutboundSendAndShutsDown`
  and `TestComposedAsyncFixedCallbackListenBindsTheConfiguredAddress` prove
  the callback address is available before any send and that a configured
  `callback_listen` is the address actually bound, with clean shutdown on
  context cancellation in both.

Run them with:

```
GOPROXY=off GOSUMDB=off go test -count=1 -run TestE2EOpenBotWebhookRoundTrip -v ./internal/mvp/...
GOPROXY=off GOSUMDB=off go test -count=1 -run 'TestComposedAsyncSubscriptionRealListenerAnswersConfiguredFlow|TestAsyncDispatchNeverBlocksOnAStalledOutboundEndpoint' -v ./internal/mvp/...
GOPROXY=off GOSUMDB=off go test -count=1 -run 'TestServiceSwitchesOnAcceptsSubscriptionOnlyWithoutProvidersEnabled|TestLoadServiceBindingsSubscriptionOnlySkipsModelMetadata|TestComposedSingleProviderAsyncNeverBuildsUnusedClaudeProvider|TestComposedAsyncListenerAddressAvailableBeforeOutboundSendAndShutsDown|TestComposedAsyncFixedCallbackListenBindsTheConfiguredAddress' -v ./internal/mvp/...
```

## 6. External proof harness (for Chief to run against a real OpenBot route)

See `cmd/qtrs-async-probe` and its own `-h` usage for the exact, safe
invocation with placeholders. Summary:

- It is a standalone `main()`, not a test — it opens a real loopback
  callback listener, builds one synthetic (non-trading) question, signs and
  POSTs it to a configurable, already-existing OpenBot webhook URL, then
  waits boundedly (configurable timeout) for a real signed callback to
  arrive on its loopback listener, validates it, prints a structured result,
  and exits — pass or fail, with a non-zero exit code on failure/timeout.
- It never infers the callback URL from the webhook's response body or any
  other untrusted input — the loopback callback address it listens on is
  printed to the operator; where OpenBot's webhook sends its answer is
  entirely Chief's/OpenBot's own routine configuration, not something this
  probe reads from untrusted data.
- Two flags make that address something Chief can pre-configure BEFORE the
  question is sent, not just a few milliseconds before (the previous gap):
  `-callback-listen <fixed loopback addr>` binds that exact address instead
  of an ephemeral one, so the routine's reply target can be set at any time
  before the probe ever runs; `-confirm` (wait for Enter) or
  `-hold <duration>` (fixed wait) pause after binding and printing the
  (possibly ephemeral) address, before anything is sent, giving a real
  window to go configure the routine first.
- The signing secret is read only from a local file path outside the repo
  (`-secret-path`), via the same `schedule.LoadSecret`; it is never logged,
  echoed, or embedded in any flag default.
- This implementation round does not run it against a real endpoint and
  does not activate any routine — it is left ready for Chief to run when
  the real webhook and secret exist.

**Exact ready one-shot nontrading harness command** (replace both
placeholders; the webhook route must already exist, the secret file must
already exist outside the repo at mode 0600):

```
qtrs-async-probe \
  -webhook-url "https://example.invalid/configured-by-chief" \
  -secret-path "/absolute/path/outside/the/repo/async-webhook-secret" \
  -callback-listen "127.0.0.1:38080"
```

Chief configures the OpenBot routine's reply target to
`http://127.0.0.1:38080/async-ai/callback` at any time before running this —
no ephemeral-port race, no guessing. `qtrs-async-probe -h` lists every flag,
including the ephemeral-port alternative (`-confirm`/`-hold`) for a one-off
run with no fixed address.
