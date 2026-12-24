# Strategy lessons

One entry per lesson: what was seen, what was tried, and the result. A rule changes
only after it holds in periods that were not used to choose it.

## 1. SOL, 5m "frequent" rules (2026-12-25)

Data: real SOLUSDT 5m candles, bot's own signals, cost 10 bps per trade plus real
funding, 50 USD per trade, no loss limit applied.

- Last year: 6,199 trades, +1.2 bps per trade before costs. Costs are about 8 times that.
- No split (reason, side, hour, weekday, stop distance, volatility, 1h/4h/1d trend)
  earned more than its 10 bps cost in both half years.
- 2,100 exit and filter variants tried. Best that was positive in the three periods used
  to choose: dip only, 1h and 4h trends agree, stop 3%, target 6%, at most 24h.
- That rule by year, newest first: +51, +23 (used to choose), then -8, +30, -32 (untouched).
  Random entries with the same trend and exits: +14, -2, -21, +44, -48 (median of 20).
  Verdict: NOT adopted. Better than the old rules, not dependable.
- What did help: fewer trades, wider exits, trading with the larger trend.
- Reference: the 4h EMA20/EMA60 trend rule on SOL was positive in each of the same five
  years, about 3 trades a month.
