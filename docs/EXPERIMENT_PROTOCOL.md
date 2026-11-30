# Experiment Protocol — QTRS

Define protocol before running experiments or inspecting outcomes, to prevent post-hoc criterion changes.

## Versioning

| Artifact | Field | Rule |
|---|---|---|
| Research config | `config_version` in `configs/research.yaml` | Change when hypothesis or result-affecting parameters change |
| Feature set | `feature_version` | Change when model input features change |
| Labels | `label_version` | Change when `y` or economic label definition changes |
| Model | artifact hash + `models` metadata | One artifact per recorded training set |

Every experiment records `config_hash`, `data_hash`, `commit_sha`, and `started_at`.  
Every trial attempt is logged, including rejected thresholds and abandoned runs.

## Time rules
- Store and process internal timestamps in UTC (`timestamptz`)
- Reporting and notification schedules use Asia/Bangkok
- Split train / validation / final test chronologically only — no random shuffle
- Apply horizon-specific purge/embargo from `DATA_CONTRACT.md`
- Prefer walk-forward or rolling-origin evaluation in addition to a single locked final test
- Lock thresholds on validation before touching final test
- Final test is evaluated once per locked protocol

## Asset scope
- Every experiment, training run, backtest, and evaluation records its **asset scope** (`exchange`, `symbol`, timeframe, horizon as applicable)
- Training, baselines, and performance metrics are computed **per asset** (and per declared timeframe/horizon)
- A model trained on `BTCUSDT` is **not** assumed valid for any other asset until that asset is Owner-enabled and the model passes **independent** validation on that asset’s data
- Do not pool or transfer metrics across assets without an explicit multi-asset protocol approved by the Owner
- Initially only `BTCUSDT` is enabled; activating another asset requires explicit Owner approval

## Safety
- `live_trading.enabled` must be `false`
- No real execution adapter in research scope
- Virtual capital only; real money 0 THB

## Decision rule
1. Write the hypothesis and decision metrics before running (including asset scope)
2. Run against the locked config
3. Persist results to `experiments` / trial logs
4. If gates fail, revise the hypothesis in a new round — do not weaken gates to force real-money enablement
