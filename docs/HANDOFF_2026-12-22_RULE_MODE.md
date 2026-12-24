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
- Volume profile (Owner, 2026-12-23): `internal/mvp/volume_profile.go`, estimated from the kept
  candles (about 40 h at 5m). Drawn at the right of the chart with a POC line, and given to the
  advisor as POC and value area. It is NOT an entry rule: three filters fixed in advance (right
  side of POC, outside the value area, POC not before the target) were tried on 358 days and all
  still lost after costs (-8.7, -7.6, -8.7 bps per trade against -8.8 without).
- Pullback trial (Owner, on a trader's advice, 2026-12-23):
  `configs/demo_mvp.session_xauusdt_rules_5m_pullback.yaml`, `internal/mvp/pullback.go`. Enter on
  a dip to EMA100 inside an EMA20/100/200 trend once a candle turns back, stop behind the 2h
  base, target at the 4h extreme, no exit on an EMA cross. Once a candle closes beyond the
  first resistance before the target, that level is the new stop (the bot closes at market
  when the venue price returns to it, judged each 30 s cycle; stateless, so it survives a
  restart; the original stop and target stay on the exchange). 358-day script backtest: 2.9
  trades a day, 43% wins, -9.0 bps each after 10 bps costs, against 7.3 a day, 35%, -8.8
  before. It loses less only because it trades less. The bot's signals
  matched the script on 238 of 243 recent candles.
- Frequent trial (Owner wants many small trades to measure the win rate, on a trader's advice,
  2026-12-23): `configs/demo_mvp.session_xauusdt_rules_5m_frequent.yaml`,
  `internal/mvp/frequent.go`. Enter on any ONE of: a dip to EMA20/EMA100 that turned back, an
  RSI divergence, a turn on 1.5x volume at a level that turned the price twice in 24 h; never
  against the trend. Stop behind the nearest old wick, target twice the stop, same profit lock.
  Size cut to 15 USDT, order limit raised to 120 a day (each trade uses 3 or 4), loss limits
  unchanged. 358-day script backtest: 12.2 trades a day, 42% wins, +1.2 bps before and -8.8 bps
  after 10 bps costs, about -0.16 USD a day. The bot matched the script on 3,564 of about 3,600
  signals. Charts now also show volume, RSI and the latest divergences. NOT yet run on Demo.
- Limits for the frequent trial (Owner, 2026-12-24): 50x (CROSSED only; ISOLATED stays at 20x),
  capital 100 USD, about 50 USD notional per position (nearest 0.001 oz), at most 5 USD per trade and 25 USD per day.
  The 10 USD total limit was not changed, so it is reached before the daily one.

## 15m and 1h confirmation (Owner, 2026-12-24)

- Entries still come from 5m only. Any one of 15m or 1h with EMA20/100/200 in the
  trade's direction confirms an entry; a rule position is closed once neither points
  its way. Missing data blocks entries and never closes (`strategy.confirm`,
  `internal/mvp/confirm.go`).
- One-year backtest (real prices, 10 bps cost, about 50 USD per trade): 3,670 trades,
  41.0% wins, -9.24 bps per trade, -170 USD. Without confirmation: 4,437 trades, 41.3%,
  -8.87 bps, -197 USD. It loses less only because it trades less; six definitions of
  confirmation gave no better result per trade. Not run on Demo yet.

## Targets and moved stops above the fees (Owner, 2026-12-24)

- A round trip costs about 10 bps. `strategy.min_target_bps: 30` widens a nearer target
  to 30 bps; `profit_lock.min_bps: 20` is the nearest level a stop may move to. Both are
  refused by the config when they do not exceed the fees.
- One-year backtest on top of the 15m/1h confirmation: 3,423 trades, 36.6% wins, -9.07 bps
  per trade, -155 USD (before: 3,670, 41.0%, -9.24, -170). No target closed at a loss; 6 of
  733 moved stops did, when the price jumped past them. Skipping near targets instead of
  widening them: 2,409 trades, -105 USD. Not run on Demo yet.

## No holding limit (Owner, 2026-12-24)

- `risk.capital.unlimited_holding: true`: neither the 4h clock nor a funding settlement
  closes a position. Stop, target, moved stop, lost confirmation, the buttons and /stop
  still do. The session end already waited for a flat account. `max_holding_duration`
  only bounds the funding part of the entry estimate now.
- The moved stop is remembered in memory once the entry has left the 40h candle window; a
  restart during such a long position falls back to the original stop and target.
- One-year backtest (same rules, with and without the limit): see the numbers reported to
  the Owner; fewer trades, higher win rate, no clear change per trade. Not run on Demo yet.

## All conditions together (Owner, 2026-12-24)

- `strategy.entry: "intersect"` (`internal/mvp/intersect.go`), config
  `demo_mvp.session_xauusdt_rules_15m_intersect.yaml`: RSI divergence on 15m and 1h, an
  EMA20/100/200 cross and a retest on volume must all appear for one side within 24h.
  500 USD capital, 20x, about 100 USD per position, at most 20 USD loss per trade. The
  daily (25 USD) and total (10 USD) limits are unchanged.
- It runs on closed 15m candles only; 1h candles are built from them. The bot's own code
  gave 55 of the 56 signals of an independent Python version, and none of its own.
- One-year backtest of the bot's signals (100 USD, 10 bps cost): 52 trades, 50.0% wins,
  about +9 USD, worst trade -2.96, deepest fall -4.3. Without the best three
  trades the year is -0.38. The bot's code on PAXG, another gold price, LOST in each of
  six years, the same last year included: 301 trades, 39.2% wins, -46 USD in total.
- Not run on Demo. Before a swap the Demo account must be set to 20x (it is at 50x).

## Follow the 4h trend (Owner, 2026-12-24)

- `strategy.entry: "trend"` (`internal/mvp/trend.go`), config
  `demo_mvp.session_xauusdt_rules_4h_trend.yaml`: enter when EMA20 crosses EMA60 on 4h
  candles, stop 3 ATR, target twice that, close when they cross back. 50 USD per position,
  20x, 500 USD capital; loss limits unchanged. The "all conditions" set is kept as it was
  (config, code, and a built copy in `artifacts/saved_sets/intersect_20261224`).
- One-year backtest of the bot's signals (50 USD, 10 bps cost, real funding): 38 trades,
  34% wins, +7.98 USD, deepest fall -5.47, 8 losses in a row; +0.46 without the best three.
  Five older years on PAXG, no funding: 156 trades, 37% wins, +30.2, every year positive.
- The advisor must be off with this entry: its prompt needs candles below 4h.
- Demo funding averages 6 bps every 4h, so a LONG held for days does worse there.
- Not run on Demo. The Demo account must be set to 20x before a swap (it is at 50x).

## 2026-12-25: SOL can be the traded asset (prepared, not swapped)

- Owner decision: keep the current 5m "frequent" rules and limits, trade SOLUSDT instead of gold, tune later.
- `account.symbol` in the policy file selects the single active asset (`market.SelectActiveAsset`, XAUUSDT or SOLUSDT only; gold is the default).
- Policy: `configs/demo_mvp.session_solusdt_rules_5m_frequent.yaml`. Limits are unchanged except the size cap, 50.3 (0.01 SOL steps).
- Database: `migrations/drafts/0007_sol_asset_draft.sql` was applied to the bot's Neon database on 2026-12-25 with the Owner's approval. All five CHECKs verified; every existing row unchanged. Only its header line was edited afterwards.
- One year of real SOL prices, 10 bps cost, about 50 USD per trade: 6,199 trades, 48% wins, -282 USD.
- Demo SOL spread, 150 samples on 2026-12-25: median 6.5 bps, maximum 46 (real market 1.6). 49% of samples were within `max_spread_bps: 5`; wider books are refused.

### SOL 4h trend policy (prepared 2026-12-25, not swapped)

- Policy: `configs/demo_mvp.session_solusdt_rules_4h_trend.yaml`, rule `internal/mvp/trend.go`: enter on an EMA20/EMA60 cross on 4h candles, stop 3 ATR but at most 8.5%, target twice the stop, close on a cross back.
- Limits: capital 100, about 50 USD per position, at most 5 per trade costs included, 25 per day, 10 in total (still counted from 2026-12-22T17:00Z), 20x, spread 5 bps, advisor off, no holding limit.
- The 8.5% cap on the stop keeps the full 50 USD size inside the 5 USD limit. Signals are judged once a minute for the 8 minutes after a candle closes, so a wide Demo book is tried again; one that stays wide for all 8 loses the trade.
- Backtest with the bot's own signal code, five years of real prices, 10 bps cost and funding: 174 trades, 36% wins, +108.0 USD, deepest fall -22.7, worst trade -4.35; by year, oldest first: +6.6, +34.1, +17.9, +37.3, +12.1.
- With the 10 USD total limit, 13 of 48 monthly starting points reached it within a year.
- Before a swap: the leftover gold position must be closed and recorded, Demo SOL leverage is 20x already, and the Owner must say so.

### Unreadable exchange (2026-12-25, in the SOL build only, not swapped)

- Seen on 2026-12-24 at 23:35 Thai time: the bot could not read Binance for more than 2 minutes, treated a gold position whose stop was resting as unprotected, tried to close it and halted. The cause of the outage is not known.
- Now: if the last complete read verified a stop for the whole position and the position has not grown, an unreadable exchange blocks new entries and is reported once after 2 minutes; the position is kept (`Protection.UnreadSince`). The next complete read judges it again: a missing stop is replaced, or the emergency exit runs as before.
- Accepted risk: during an outage the position relies on the stop resting at Binance. Positions that are still filling, closing, or were never verified keep the old rule.
- `qtrs-run` also writes its window to `runs/<start>/bot.log`, now with the bot's action lines. URL queries are removed.

## Refused close, /start and database reconnect (2026-12-25)

- Cause of the close that never worked: on 2026-12-24 23:38 the venue refused an exit with -1021
  (timestamp). `VenueError` -1021 also matches `ErrClockSkew`, which `ClassifyOrderError` treated as
  terminal, so the exit was latched and the latch was restored after every restart. The likely reason
  the exchange was unreadable that night is the same: the clock offset was measured only at startup.
- Now -1021 (HTTP 400) is retryable and the venue clock is re-read after it. A read is repeated once; an
  order is never resent inside the client.
- The Owner's close button releases an exit latch for one new attempt and runs before the emergency exit.
- `/start` has 20 s of its own (`startBudget`). If it outlasts the reply window it answers "working" and
  posts the result as a card. Before, the 2.5 s deadline cut it off and closed the database connection.
- `ReconnectingConn` reopens the recording connection (target checks and single-instance lock repeated).
  A lost write is still a recording gap: new entries stay blocked until the process restarts.
- Tests: `clock_refused_test.go`, `close_start_repair_test.go`, `pgreconnect_test.go`. The reconnect is
  proven against a fake server only, not against Neon.

## SOL is live on Demo (2026-12-25 01:47 Thai time)

- The gold position was closed with the repaired button at 01:42 (-0.09 USD after fees). The recorded net since
  2026-12-22 17:00Z equals Binance income: -2.85 USD of the 10 USD total limit.
- `QTRS-bot` now runs the SOL 4h trend policy (sections above marked "not swapped" are swapped). Rollback set:
  `backup-20261225-before-sol` (gold policy, build WITHOUT the repairs above).
- `Recover` refused every recording of another asset, so SOL could not have started. Ended sessions of the
  other approved asset are now history; an open one, an unlabelled row or any other pair still blocks. Checked
  read-only against Neon; the database tests are skipped on this machine.

## Opens by itself at Windows login (2026-12-25)

- `qtrs-run -resume` trades on if the newest run was trading under the same policy when it ended. After `/stop`,
  an emergency halt, the total loss limit or a policy change it waits for `/start`. Without the flag: as before.
- The bot writes `run_intent` (RUN or IDLE) beside `run_state`, because a Windows shutdown sets the state to EXIT.
- `QTRS-bot\start-qtrs.cmd` opens ngrok and the launcher unless they run. The Startup shortcut `QTRS bot` calls it.
  Remove that shortcut to turn this off. Rollback set: `backup-20261225-before-autostart`.
- Checked live: both processes killed, reopened through the file, trading resumed. Not yet checked: a real reboot.
