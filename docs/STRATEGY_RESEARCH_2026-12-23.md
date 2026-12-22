# XAUUSDT strategy research, 2026-12-23

Written BEFORE any of these rules was run. Nothing below is tuned afterwards.

## Fixed for every rule
- 15m closed candles, signal at a close, fill at the next open.
- One position. Stop 100 bps, target 150 bps, maximum hold 3h45m (the live
  policy). No averaging down.
- Costs per side: fee 4 bps, slippage 1 bps. Real funding rates.

## Rules
A. RSI reversal (the DOBBY entry, without its martingale). Long when RSI14 < 30,
   short when RSI14 > 70. Exit when RSI crosses back over 50.
   Reason: short-term overreaction reverts.
B. 24-hour breakout. Long when a close is above the highest high of the previous
   96 candles, short when below the lowest low. No rule exit.
   Reason: a new daily extreme shows real order flow; few, larger moves.
C. US-session momentum. At the 14:30 UTC close, follow the move since the 12:00
   UTC close if it is at least 20 bps. No rule exit.
   Reason: US data and opening flow tends to continue intraday.
Each rule is also run with one overlay: after a stop-loss, no entry until the
next UTC day. That makes 6 variants, and all 6 are reported.

## Pass criteria (all required)
1. At least 100 trades.
2. Net mean above zero with t > 2.
3. Net positive in at least 4 of 6 equal time periods.
4. Net positive with slippage doubled to 2 bps per side.
With 6 variants, one t > 2 by luck alone is roughly a 1 in 8 event, so a pass
is a candidate to confirm on new Demo data, not proof.

## Results (`go run ./cmd/qtrs-backtest -research`)
2025-12-11 to 2026-12-22, 36,132 candles. Net is bps per trade after costs.

| Variant | Trades | Gross | Net | t(net) | Net, 2x slippage | Positive periods | Pass |
|---|---|---|---|---|---|---|---|
| A RSI reversal | 1,599 | -0.50 | -10.50 | -8.50 | -12.50 | 0/6 | no |
| A + pause | 1,299 | -0.60 | -10.51 | -8.98 | -12.51 | 0/6 | no |
| B 24h breakout | 600 | +4.04 | -6.26 | -2.39 | -8.26 | 1/6 | no |
| B + pause | 552 | +3.64 | -6.73 | -2.60 | -8.73 | 1/6 | no |
| C US momentum | 201 | -2.97 | -13.20 | -2.90 | -15.20 | 1/6 | no |
| C + pause | 201 | -2.97 | -13.20 | -2.90 | -15.20 | 1/6 | no |

Nothing passes, so the live rules were not changed and no criterion was
loosened. A shows that the DOBBY entry alone has no edge here. B is the only one
with a positive gross mean (t 1.54, not significant); it still loses because a
round trip costs about 10 bps. The common problem is cost against small moves
inside a 1% stop and a 3h45m hold. A next study should start from longer holds
and fewer trades, which needs an Owner decision on the holding limit.
