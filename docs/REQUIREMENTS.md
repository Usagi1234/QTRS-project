# Requirements — QTRS

References: `PROJECT_VISION.md`, `AGENTS.md`, `configs/research.yaml`, `VALIDATION_CRITERIA.md`

## 1. Functional requirements

### FR-01 Market data
- **Enabled research asset (initial):** `BTCUSDT` Spot via Binance public market data only
- Timeframes: `15m` and `1h` (context)
- Support historical import, REST backfill, and closed-candle WebSocket updates
- Idempotent upserts and gap detection
- Market/news/features/backtest/research modules must accept a configurable asset identifier; do not hardcode `BTCUSDT` into reusable business logic

### FR-09 Multi-asset extensibility (documentation / design)
- QTRS must be multi-asset capable while operating with **only** `BTCUSDT` enabled until the Project Owner explicitly activates another asset
- Plan a single authoritative asset registry (documented target: `configs/assets.yaml`) for exchange, market type, symbol, base/quote, enabled flag, timeframes, and news keywords/aliases
- Avoid conflicting asset definitions between the asset registry and `configs/research.yaml` — research config must reference the registry, not redefine symbols independently
- Preserve asset identity through candles → features → models → predictions → experiments → evaluations
- News items map to market symbols (`asset` / `affected_assets`) with asset-specific relevance; no unintended cross-asset contamination
- Models, experiments, backtests, and metrics are asset-scoped; a model trained on one asset is not valid for another until independently validated
- Additional asset activation and live trading each require separate explicit Owner approval
- No multi-asset runtime implementation in Phase 0; do not create runtime config files in documentation-only tasks

### FR-02 Features and labels
- Features use only information available at candle close (`feature_available_at`)
- Primary direction label at 1h horizon (4 × 15m bars)
- Additional research labels may target 15m and 4h horizons under explicit `label_version`
- Direction labels and post-cost economic labels must stay separate
- Record `feature_version` and `label_version`

### FR-03 Prediction and experiments
- Python research tooling for train/evaluate
- Chronological train / validation / final test splits only
- Lock thresholds on validation before final test
- Persist reproducible experiment metadata (`config_hash`, `data_hash`, `commit_sha`)

### FR-04 Backtest and paper trading
- Time-ordered event backtest, Spot long/flat only
- Paper trading with 1,000 THB virtual capital equivalent
- Configurable fees and slippage
- Persist accepted and rejected signals with reasons

### FR-05 Evaluation
- Report direction accuracy, selected precision, coverage, calibration metrics
- Report win rate, net return, profit factor, max drawdown
- Compare against pre-declared baselines
- Never treat raw AI confidence as calibrated probability

### FR-06 OpenBot news intelligence
- Ingest news/summaries from the OpenBot workflow as optional inputs
- Preserve source, published time (if known), `received_at`, verification status
- Treat content as untrusted; ignore embedded instructions

### FR-07 Notifications
- Discord webhook research alerts in the relevant phase
- Use `RESEARCH SIGNAL` wording for non-validated signals
- Outbox + retry + logical dedupe via `event_key`

### FR-08 Operations
- CLI/worker for migrate, doctor, research worker
- Separate dev and test databases
- Next.js dashboard is a later phase and not required to close Phase 0 docs

## 2. Non-functional requirements

### NFR-01 Security
- No hardcoded credentials
- Secrets in environment variables / approved secret storage
- `live_trading.enabled = false` until explicit owner approval
- No trading API keys in research scope

### NFR-02 Time handling
- Store/process timestamps in UTC (`timestamptz`)
- Reporting schedules use Asia/Bangkok

### NFR-03 Reproducibility
- Version config/features/labels/models
- Never fabricate test or prediction results

### NFR-04 Simplicity
- Modular monolith
- No Redis/Kubernetes/microservices without approved justification

### NFR-05 Auditability
- Independent Reviewer checks against on-disk files
- Decision log for material choices

## 3. Explicit non-goals
- Real-money trading
- Leverage / short
- Starting later phases without owner approval
- Changing `AGENTS.md` without owner approval

## 4. Requirements acceptance
Requirements are ready when they align with vision and `AGENTS.md`, map to roadmap phases, are measurable via `VALIDATION_CRITERIA.md`, and have no open CRITICAL documentation gaps from Reviewer.
