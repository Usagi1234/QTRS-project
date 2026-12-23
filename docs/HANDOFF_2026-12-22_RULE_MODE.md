# Handoff to OpenBot: work done by Claude Code on 2026-12-22

Authorized by the Owner in chat. Demo only. Live stays OFF. Nothing was
committed or pushed, and nothing was written to Neon.
Do not redo or revert the items under "Done".

## Facts established
- `UNKNOWN` order: earlier evidence in the code records HTTP 400 / -4411
  (TradFi-Perps agreement). The Owner completed Binance's quiz on 2026-12-22.
  An API order placed after that was accepted. The quiz is the likely fix, not
  a proven one: no API order was tried immediately before it.
- Real Demo lifecycle at 22:24 (+07), client id `qtrs-lc-1797953087088`:
  BUY 0.010 at 3617.80, stop 3578.77 seen resting at the venue, SELL 0.010 at
  3614.62. Net -0.0607 USDT, fee 4 bps per side. Account flat afterwards.
  It used `internal/demo` directly, not the full runtime, and has no Neon rows.
- `canTrade=true`, one-way mode, CROSSED, leverage 3.
- The position endpoint LAGS fills: it said "flat" while the position was open,
  then "open" after it was closed.

## Done
1. Stale position reads: `internal/mvp/position_settle.go`, `execution.go`.
   A read that contradicts a known fill is repeated up to 6 times, 1s apart,
   on the real Demo host only. If it still disagrees, the exchange wins.
2. Rule mode, SMA 9/21 + RSI 14: `internal/strategy/smarsi.go`,
   `internal/mvp/rule_adapter.go`, plus gates in `config.go`, `composition.go`,
   `adapters.go`, `lifecycle.go`, `service.go`, `cmd/qtrs-demo/serve_cmd.go`.
   - LONG: fast above slow by at least 0.25 ATR, close above fast, RSI 50-70.
   - SHORT: the mirror image, RSI 30-50.
   - CLOSE: the averages cross against the position.
   - Existing sizing, risk limits, stop 1.0%, take-profit 1.5% and /stop apply.
   - No AI call, webhook or callback listener. Config refuses mixing them.
3. New config `configs/demo_mvp.session_xauusdt_rules.yaml`.
4. `r7-session-launch/start.sh` and `preflight.sh` (git-ignored): set
   `QTRS_SESSION_MODE=rules` to select it. The default is still async AI.
5. Test compile error (`reviewR2Complete` undefined) in
   `internal/mvp/e2e_openbot_webhook_test.go`: now uses a real signed callback.

## Verification (offline)
- `go vet ./cmd/... ./internal/...` passes.
- `internal/mvp`, `internal/demo`, `internal/strategy`, `cmd/qtrs-demo` pass.
  Some database tests skip because no test database was configured.
- `cmd/qtrs` and `internal/intel` fail because BTCUSDT is disabled in the asset
  registry. The same tests failed before this work. Not changed.
- Use the paths above, not `./...`: old evidence in `artifacts/` and `tmp/`
  does not compile.

## Done, second pass (same day)
6. `/start` is one transaction: `internal/mvp/pgstart.go`, `control.go`.
   Session, policy snapshot and command commit together, AFTER reconciliation
   succeeds. If any write fails, nothing is stored, the session does not start
   and `/start` can be sent again. An ambiguous commit is read back; if that
   read fails too, entries stay blocked until a restart.
   A `/start` refused by reconciliation no longer leaves a STARTED session row.
7. Recording failures survive a restart: `internal/mvp/audit_gaps.go`,
   `pgstore.go`, `runtime.go`, `execution.go`, `serve_cmd.go`, `start.sh`.
   Each one goes to the log and `runs/<time>/recording_gaps.jsonl` at once, and
   to `demo_audit_events` (kind `RECORDING_GAP`) when the database accepts it.
   No migration needed. Entries stay blocked as before.
   Limit: the service has one database connection and does not reconnect. If it
   dies, the gap is only in the log and the file.
8. Backtest: `internal/backtest`, `go run ./cmd/qtrs-backtest` (public candles
   only, same snapshot code and rules as the bot).

### Backtest result: NO EDGE
2025-12-11 to 2026-12-22, 36,126 candles, 2,086 trades, stop 100 / target 150
bps, fee 4 + slippage 1 bps per side, real funding rates.
- Before costs: +0.51 bps per trade (t = 0.48, indistinguishable from zero).
- After costs: -9.57 bps per trade (t = -9.00), win rate 29.5%.
- About -120 USDT over the period at 60 USDT per position.
- The last 30% of the data, long only and short only all lose too. It still
  loses with zero slippage.
- Session limits and order caps are not modelled.
Use this strategy to test the pipeline, not to seek profit. Do not tune its
thresholds on this same data and call the result validated.

### Verification
- `go vet` passes; `internal/mvp`, `cmd/qtrs-demo`, `internal/backtest` pass.
- The start transaction and gap recording were also checked on a throwaway
  local PostgreSQL 15. Neon was not contacted.
- The same 17 BTCUSDT tests in `cmd/qtrs` and `internal/intel` still fail.
- `TestStartSessionIsAtomicOnPostgres` skips without the disposable database.

## Third pass: answers to ISSUES_2026-12-22_RULE_MODE_SESSION.md

### P1 is NOT a missing stop. The query looked in the wrong place.
Binance keeps conditional orders in a separate book. `openOrders`, `allOrders`
and `GET /fapi/v1/order` never show them, so `[]` and `-2013` prove nothing.
Use `GET /fapi/v1/openAlgoOrders` and `GET /fapi/v1/algoOrder?clientAlgoId=...`.
- Read there while the position was open (23:09 +07): 2 conditional orders.
- Read there after it was closed, both `NEW`, reduceOnly, created 16:00:13 UTC:
  `qtrs-long-1797955205956599000-stop` trigger 3573.27 (algoId 1000000339504587)
  `qtrs-long-1797955205956599000-tp` trigger 3663.50 (algoId 1000000339504596)
- PROTECTION_CONFIRMED was correct: it is a fresh read of that book.
Consequence: `qtrs-manual-close-1797955873` left both orders resting on a flat
account. A manual close must also cancel them through the algo endpoint.

### P2 is NOT an AI call. The message was misleading.
Management uses the rule adapter. It was asked 33 s after entry, inside the 10
minute cadence, and "not due yet" shared the "provider unavailable" error.
The averages-crossed exit works; it is evaluated every 10 minutes.

### Real defects found while checking, now fixed (`internal/mvp/leftover.go`)
9. After a stop or take-profit triggered, or a manual close, the other order
   stayed resting, the slot stayed occupied, and the bot could neither enter
   again nor close its session. Now, once the account has been flat for 20 s
   and a fresh read agrees, the bot cancels its OWN leftover orders (`qtrs-`
   ids only).
10. After a restart, an entry that had been filled and closed meanwhile stayed
    AMBIGUOUS for ever. It is now settled from the venue's order status.
    `/start` is refused while that is still in progress.
11. "Not due yet" is no longer reported as an error.
12. Discord now reports every close, including rule exits and venue-side ones.
13. P3: a signal shutdown on a proven flat account closes the session row. With
    an open position or a resting order it stays STARTED on purpose, so a
    restart can resume it.
14. A cycle in progress at shutdown finishes its records. This was the cause of
    the "fills incomplete" and "snapshot incomplete" gaps.

15. The same false alarm on the ENTRY side ("the proposal cadence 10m0s has not
    elapsed") is fixed too. Built after run `20261222T162726Z`, so that run
    still shows it. It is harmless: do not stop or restart the session for it.

Live evidence, run `20261222T162726Z` at 23:32 +07: `openAlgoOrders` = 0, so
the two leftover orders are gone.

### Verification
- Tests failed before the fixes and pass after: `internal/mvp/leftover_test.go`.
- The incident (manual close, process killed, restart) was replayed with the
  synthetic venue and a throwaway PostgreSQL: orders cancelled, episode and
  session closed, new session accepted. Not yet run against Binance or Neon.
- `internal/mvp`, `cmd/qtrs-demo`, `internal/demo` pass; the same 17 BTCUSDT
  tests still fail.

## Fourth pass, 2026-12-23: continuous running and loss limits

Session `20261222T162726Z` was stopped by the Owner. It made NO trade, so a
close by the bot itself on Demo is still unproven. Account flat, no orders.

16. `risk.continuous` (rules config): one /start trades until /stop
    (`internal/mvp/continuous.go`). A session ends when the UTC day changes and
    the account is flat; it never closes a position to do so. The process then
    exits and `start.sh` starts it again.
17. Self-repair: a failed exchange read, a dropped database connection or any
    recording gap used to block entries until a manual restart. The process now
    restarts itself, only when flat, and resumes.
18. `runs/<time>/run_state`: RUN resumes, IDLE waits for /start, EXIT ends the
    launcher. /stop, an emergency halt and the total limit set IDLE.
19. Limits set by the Owner: 4.39 USDT (150 THB) per UTC day, resuming by itself
    at 07:00 Thai time; 10.24 USDT (350 THB) in total since
    `risk.total_loss_since_utc`. After the total limit, /start is refused until
    that instant is moved forward, which is an Owner decision. Limits block new
    entries; an open position keeps its own stop.
20. `start.sh` (rules): refreshes the exchange rate at every start, prevents idle
    sleep, refuses to start beside another `qtrs-demo serve`.
21. Call budgets raised to 300 per day; they count rule checks and cost nothing.
22. Strategy research: 3 ideas, 6 variants, none passes. See
    `docs/STRATEGY_RESEARCH_2026-12-23.md`. The live rules are unchanged.

Verified: `internal/mvp/continuous_test.go`; a dropped connection, resume and
total limit on a throwaway PostgreSQL; the launcher loop with a fake server; all
suites pass except the same 17 BTCUSDT tests. NOT run against Binance or Neon.

## Next, in order
1. End the OLD LAUNCHER first (bash PID 19401), then its server (PID 19455).
   `start.sh` was edited while that launcher was still running it, so it must not
   continue past its `wait`.
2. Run `start.sh` with `QTRS_SESSION_MODE=rules`, wait a minute, then /start.
   Owner go-ahead needed. Leave that terminal open.
3. Watch the first complete trade: stop and target in `openAlgoOrders`, a close
   by the bot, then position 0, `openAlgoOrders` [] and fills in Neon.
4. Watch the first day change (07:00 Thai time): it should resume by itself.

## Open, not fixed
- No strategy has an edge. Real money stays out of scope until one does.
- While the process restarts (seconds, up to a minute after failures) Discord
  commands fail; send them again.
- Closing the laptop lid still sleeps the Mac.
- The ngrok URL must stay the one registered in Discord.
- AI mode is parked. The 404 at second 41 and the old `UNKNOWN` cause remain
  unproven.
- The Owner committed passes 1 to 3 (f247cbd). The fourth pass is uncommitted.

## Fifth pass, 2026-12-23: moving to the Owner's Windows PC

- `cmd/qtrs-run` is the portable form of `start.sh` (rules mode): it reads `.env`
  beside it, refreshes the exchange rate, prevents idle sleep and restarts
  `qtrs-demo` by the same run state.
- The bot now builds for Windows: file locks moved to `internal/filelock`.
  `schedule.LoadSecret` refuses on Windows, so AI mode does not run there.
- `serve` takes a database advisory lock (`internal/mvp/single_instance.go`): a
  second bot on another computer is refused. Binaries from before this pass do
  not take the lock, so never start an old one beside a new one.
- Package: `artifacts/qtrs-pc/qtrs-pc.zip` (git-ignored, no secrets).
- Verified: suites, the lock on a throwaway PostgreSQL, the launcher with a fake
  bot on macOS, and cross-compilation. NOT yet run on Windows.
- Limits changed by the Owner on 2026-12-23, now set in USD: 5 per UTC day (and
  per session), 10 in total. This replaces item 19 (4.39 / 10.24 USDT).
- Capital is now `capital_usd: 30` (Owner, same day), counted 1:1 in USDT. In this
  mode no exchange rate is fetched or used; `capital_thb` still works elsewhere.
- Discord (Owner, same day): commands are accepted in every channel of the server
  (`control_authorization: guild_members`); notifications go to channel
  1581398751715655750.
- Discord notices and command replies are now short Thai cards
  (`internal/mvp/notify_card.go`). The technical text stays in the runtime log.
  Trade cards carry Buy/Sell buttons that are always disabled; a pressed button
  is refused by the receiver. The real webhook answered 400 to the buttons and the
  card was resent without them (2026-12-23), so notices are now posted by the QTRS
  bot (`discord.bot_token_env`, `DISCORD_BOT_TOKEN` in `.env`) to
  `discord.channel_id`; the webhook is the fallback. Tried with the real
  token on 2026-12-23: the card arrived with both disabled buttons.
- `/status` now shows each entry condition for the last closed candle and the next
  check time (`internal/mvp/entry_signal.go`, report only). The ordinary wait
  between candles is no longer shown as a data problem; the gate is unchanged.
- Run folder on the PC: `C:\Users\noino\QTRS-bot` (outside OneDrive).
- Total loss limit: the net is now summed from `demo_fills` plus funding. For a
  closing fill Binance reports result and commission under one transaction id and
  `demo_income_events` is keyed by it, so one of the two was lost. No migration.
- AI suggestions (`internal/mvp/advisor.go`, `advisor_claude.go`, block `advisor:` in
  the policy, OFF by default): on the hour, while /start is active, Claude Haiku 5.5
  gets closed 15m/1h/4h/1d candles and answers LONG/SHORT/WAIT, or HOLD/CLOSE while a
  position is held. New LONG, SHORT and CLOSE answers become Discord cards. It runs on
  its own goroutine and has no access to the engine or venue: it sends no order and no
  gate reads it. No API key: it starts the Claude Code program signed in on this PC
  (Owner's Claude plan) with no tools, no settings, no saved session and an
  environment stripped of every bot secret. A call the plan does not cover stops it for
  the day. `ai_proposals.jsonl` in the run folder is its only state (no migration):
  calls, proposals, results; the daily cap of 24 calls survives a restart. Entries are
  scored on later candles with the backtest's rules, less 10 bps, without funding;
  CLOSE is compared with the price one hour later. One real call was made on
  2026-12-23 (WAIT, 7 s, plan allowance, not billed); no real advice card has been
  posted. To enable: `advisor.enabled: true` in `session.yaml` and both new binaries
  together (the launcher passes `-advisor-journal`, which an older one refuses).
- Discord controls (Owner, 2026-12-23): command replies are ordinary channel messages,
  no longer visible to the caller only. Buttons act (`internal/mvp/buttons.go`): a press
  leaves one expiring request that the runtime's next cycle serves, so it never races the
  bot. Close buttons (opening card, `/status`, AI CLOSE card) name one entry order and
  work in any control state. Buy/Sell on AI entry cards pass every ordinary gate, limit
  and size and use the bot's own stop and target; pressed mid-candle they wait for the
  next close, because the gate admits entries only while the candle is fresh. Such a
  position (`qtrs-ml-`/`qtrs-ms-` order ids) is not closed by the trend-cross rule.
  Presses are stored in `demo_control_commands` as `button:*`. No migration.
- `/del [count]` (`internal/mvp/discord_del.go`): deletes messages of its channel, never
  pinned ones; without a number it asks for confirmation. The caller and the bot both
  need Manage Messages. It touches Discord only. The command must be registered once.
  NOT yet run against real Discord, Neon or Binance Demo (offline tests only).
- Charts in Discord cards (Owner, 2026-12-23): AI proposals, opened and closed trades carry
  a PNG of the last 48 closed candles with SMA9/21, entry, exit, stop and target
  (`internal/mvp/chart.go`, standard library only, own stroke font, so labels are English).
  The notifier's worker draws and uploads it, never the trading loop; if drawing or the
  upload fails, the plain card is sent. The exit price is derived from the realized result
  and quantity. The bot needs Attach Files. NOT yet uploaded to real Discord.
- 5m experiment (Owner, 2026-12-23): `configs/demo_mvp.session_xauusdt_rules_5m.yaml`, 20x,
  same 60 USDT size cap and 5/10 USD loss limits. `feed.averages: ema_20_100_200`
  (`internal/mvp/averages.go`) replaces SMA9/21: enter when EMA20, 100 and 200 are in order,
  the close is beyond EMA20 and RSI agrees; leave when EMA20 crosses EMA100. Stored rows keep
  the names sma_fast (EMA20) and sma_slow (EMA100). `risk.line_stop` puts the stop half an ATR
  beyond EMA100, 10 to 100 bps away, target 1.5 times that. A 360-day script backtest lost about
  9 bps per trade after 10 bps costs, 8 trades a day: a Demo trial, not an edge. The order limit
  (60 a day) also counts protective orders. The 15m SMA policy is unchanged.
