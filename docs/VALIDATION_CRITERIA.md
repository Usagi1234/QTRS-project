# Validation Criteria — QTRS

Use with `EXPERIMENT_PROTOCOL.md`.  
The 80–90% selected-accuracy idea is a hypothesis to test, not a guaranteed pass condition.

## 1. Data quality gates (Phase 4+ — market data)
| Gate | Pass when |
|---|---|
| Idempotent import | Re-import creates no unique-key duplicates |
| Gap handling | Gaps detected and explained or filled |
| OHLC invariants | Per `DATA_CONTRACT.md` |
| Closed-candle only | No signals from open candles |
| Replay | Same fixture yields same stored result |

## 2. Feature / label gates (Phase 5+)
| Gate | Pass when |
|---|---|
| No leakage | Future price edits do not change past features |
| Warm-up | No NaNs after declared warm-up |
| Versioning | `feature_version` and `label_version` recorded |
| Overlap control | Purge/embargo lengths from `DATA_CONTRACT.md` (≥1 / ≥4 / ≥16 bars for 15m / 1h / 4h) |
| Time joins | Higher-timeframe inputs are already closed at `t` |
| News timing | Only `feature_ready` items with `feature_available_at <= as_of`; no unproven backfill |

## 3. Backtest gates (Phase 6+)
| Gate | Pass when |
|---|---|
| Ledger reconcile | Cash/position match fills and fees |
| Cost model | Fees and slippage from locked config |
| Ambiguous TP/SL | Conservative or finer data; no hindsight cherry-pick |
| Baseline | Buy & Hold plus at least one simple rule baseline |

## 4. Model gates (Phase 7 training; Phase 9 statistical validation)
| Gate | Pass when |
|---|---|
| Time split | Chronological only; no random shuffle |
| Walk-forward | At least one walk-forward or rolling-origin evaluation path is reported |
| Purge/embargo | Split boundaries honor horizon-specific purge/embargo |
| Threshold lock | Locked on validation before final test |
| Final test once | Untouched final test evaluated once per locked protocol; every prior trial logged |
| Traceability | Artifact hash + metadata present |
| Calibration reporting | Reported separately; raw scores are not auto-treated as calibrated probabilities |

## 5. Required metrics
| Metric | Meaning |
|---|---|
| Direction accuracy | Correct direction / evaluated set |
| Selected precision | Correct among selected signals |
| Coverage | Selected / all prediction opportunities |
| Brier / log loss | Probability quality |
| Net return | After costs |
| Profit factor | Gross net wins / abs gross net losses |
| Max drawdown | Peak-to-trough equity drop |

### Selected-precision claim rules
- Treat ~200 selected settled signals as a **minimum reporting threshold**, not a power proof. Stronger claims require a pre-registered sample-size/power note or explicit “underpowered” label.
- Confidence intervals for overlapping horizons must use a method that respects dependence (default plan: **block bootstrap** on the 15m event grid; block length ≥ label horizon).
- Multiple-testing: log every model/threshold/filter trial; apply a pre-declared correction or hierarchical lock order before interpreting final-test selected precision.
- Claims of “at least 80%” require the lower confidence bound to support 80% under the declared CI method.
- Economic starting aims (not guarantees): net return > 0, PF > 1.5, MDD <= 15%, not driven by a single regime.

If gates fail: revise hypothesis in a new experiment or conclude NO-GO. Do not weaken gates to enable real money.

## 6. Paper trading gates (Phase 11)
- **Requirement:** at least **90 calendar days** of paper trading in the evaluation window
- Adequate post-cost sample
- No unresolved critical operational errors
- Frozen model/strategy versions per evaluation window

## 7. Always-on security gates
- Live trading remains disabled without explicit owner approval
- No secrets in git, logs, or notification payloads
- External news remains untrusted until Reviewer sets `VERIFIED` and `feature_ready`
- News cannot self-verify or mutate pipeline controls

## 8. Phase 0 documentation gate
- Required master docs exist on disk
- Vision/requirements/architecture/roadmap/contracts are consistent
- Proposed vs implemented surfaces are explicitly labeled
- Independent Reviewer verification completed
- Owner approval required before Phase 1
