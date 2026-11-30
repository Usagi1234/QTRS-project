# Project Vision — QTRS

## Full name
Quantitative Trading Research System (QTRS)

## Vision
Build a reproducible quantitative research platform for crypto spot signals that keeps research clearly separated from real-money trading, and that decides expansion only from pre-locked statistical evidence.

## Mission
- Collect and store reliable BTC/USDT Spot market data
- Build features and labels without future leakage
- Evaluate models and strategies on virtual capital with fees and slippage
- Judge results with criteria locked before seeing outcomes
- Incorporate OpenBot news intelligence as optional, explicitly untrusted inputs until validated

## Primary research question
Can a **selected** subset of predictions achieve validated directional accuracy in the 80–90% range?

This is a research hypothesis, not a guaranteed target. Do not weaken gates to force a pass.

## Initial scope
| Item | Value |
|---|---|
| Asset | BTC/USDT |
| Market | Spot |
| Virtual capital | 1,000 THB (convert using FX recorded at simulation start) |
| Signal interval | 15 minutes |
| Primary horizon | 1 hour |
| Additional research horizons | 15 minutes, 4 hours |
| Live trading | Disabled |

## Out of scope for this research program
- Real deposits/withdrawals
- Leverage / shorting
- Trading API keys
- Automatic promotion from research to live money

## Design principles
1. Research-first
2. Documentation is the single source of truth before each implementation phase
3. Modular monolith first
4. Fail closed on stale data, schema mismatch, or secret exposure
5. Human gate for phase changes and any live trading enablement

## Long-term success definition
A documented GO / NO-GO decision with evidence and explicit limitations, independent of real-money profit claims.
