# Data Contract — QTRS

Defines meanings, units, and integrity rules for data flowing through QTRS.  
Internal storage/processing time is UTC.

## 1. Market identity
| Field | Default (enabled) | Notes |
|---|---|---|
| exchange | `binance_public` | Public market data, not a trading account |
| symbol | `BTCUSDT` | Spot; **only enabled research asset** until Owner activates another |
| base / quote | BTC / USDT | |

Asset definitions live in the authoritative registry `configs/assets.yaml` (Phase 2 runtime). `configs/research.yaml` must reference the same sole enabled symbol and must not redefine a competing symbol set.

### News ↔ market asset mapping
- Intel report `asset` uses the market symbol form (e.g. `BTCUSDT`) for the research context of the report
- `affected_assets` may list related tickers/aliases (e.g. `BTC`, `ETH`); mapping to market symbols is config-driven (aliases/keywords in the asset registry)
- Asset-specific relevance (`relevance_score`, keywords) is evaluated in the context of the **enabled research asset** for that experiment/run
- Record the asset-registry / research-config version or hash on experiments that consume news
- `event_id` hashing already includes `asset` (see §7.4); same headline under a different asset yields a different article identity — do not treat cross-asset rows as the same article without an explicit `event_cluster_id` policy
- Prevent unintended cross-asset contamination: features and labels for symbol S may only use intel rows scoped to S (or explicitly mapped aliases approved in config)

## 2. Candles
| Field | Rule |
|---|---|
| timeframe | `15m` or `1h` in initial scope |
| open_at | UTC timestamptz; inclusive start of the candle interval |
| close_at | UTC timestamptz; exclusive end / open of next candle (`close_at = open_at + interval`) |
| OHLCV | high >= max(open, close); low <= min(open, close); volume >= 0 |
| source | `historical_zip` \| `rest` \| `ws` \| `derived_15m` |
| ingested_at | When QTRS stored the row |

**Unique key:** `(exchange, symbol, timeframe, open_at)`  
Prediction pipeline accepts **closed candles only** (current time >= `close_at`).

### 1h candle policy
- Prefer ingesting native exchange `1h` candles when available
- Derived `1h` bars from `15m` are allowed only under `source=derived_15m`, with deterministic aggregation rules versioned in config
- Native and derived series must not be silently mixed under the same source label

### Correction policy
- Preserve original ingested rows (append-only raw / revision history)
- Exchange corrections create a new revision; predictions already made keep the as-of snapshot used at decision time
- Recompute features/labels only under a new versioned run; do not silently rewrite historical prediction inputs

## 3. Features
| Field | Rule |
|---|---|
| feature_version | Bump when feature set changes |
| values | JSONB per versioned schema |
| feature_available_at | <= candle `close_at`; after validated inputs exist |
| as_of | Decision time; no post-as_of information allowed |

## 4. Labels
| Name | Definition summary | Notes |
|---|---|---|
| direction_label_1h | 1 if close(t+4 of 15m) > close(t); **0 if equal or lower** | Tie => not-up (`0`) |
| direction_label_15m | 1 if close(t+1) > close(t); **0 if equal or lower** | Own `label_version` |
| direction_label_4h | 1 if close(t+16 of 15m) > close(t); **0 if equal or lower** | Own `label_version` |
| economic_label_* | Post-cost horizon return > 0; **false if equal/negative** | Never swap with direction labels |

### Overlap / purge / embargo
Overlapping labels produced every 15m are **not i.i.d.**

Minimum embargo/purge at time-based split boundaries:
| Label horizon | Bars on 15m grid | Minimum purge/embargo |
|---|---|---|
| 15m | 1 | 1 bar |
| 1h | 4 | **4 bars** |
| 4h | 16 | **16 bars** |

Apply purge/embargo on both sides of train/validation/final-test boundaries as required so no label horizon crosses the cut using post-cut information.

## 5. Predictions
| Field | Rule |
|---|---|
| model_id | Registered model |
| p_up | Model score/probability candidate — not automatically calibrated |
| selected | True only after locked threshold + filters |
| predicted_at / target_at | UTC |
| reference_price | Price at signal time |

Recommended unique key: `(model_id, candle_id)`  
Alert idempotency key: symbol + timeframe + close_at + model version

## 6. Outcomes
Written once when `target_at` is reachable and market data exists. Settlement is idempotent.

## 7. OpenBot market-intelligence reports (PoC hardening)

### 7.0 Real-world example status
Owner-supplied original PoC JSON is archived **unmodified** at:

[`fixtures/news/openbot-poc-original.json`](../fixtures/news/openbot-poc-original.json)

SHA-256: `7bb10964a3396e6db1539b7191560599126435ea9974aae35ef52c2432990389`

It is **historical evidence** and is **not** required to pass the canonical schema. Do not rewrite the original to force validation.

Normalized schema-valid example (example data):  
[`fixtures/news/openbot-report-v1-valid.json`](../fixtures/news/openbot-report-v1-valid.json)

Field-level PoC → canonical diff:  
[`docs/OPENBOT_POC_SCHEMA_DIFF.md`](OPENBOT_POC_SCHEMA_DIFF.md)

Earlier narrative Reviewer notes (Thai text) remain supporting context only and must not be labelled as the PoC JSON.

### 7.1 Problems to close (Owner-reported PoC)
| Issue | Contract response |
|---|---|
| Schema drift | Strict JSON Schema with required `schema_version` |
| Missing `schema_version` / `event_id` | Required fields; reject otherwise |
| Duplicate / overlapping fields | Canonical field set only; ban parallel aliases |
| Verbose JSON | Token-efficient agent output profile (compact enums + bounded strings) |
| Incomplete feature availability metadata | Required timing + `feature_ready` gates |
| No persistent dedupe | Deterministic `event_id` + DB uniqueness + revision policy |
| No backend ingestion | Documented ingest API (proposed) + raw/normalized storage |

### 7.2 Versioned JSON Schema (canonical ingest envelope)
`schema_version` current: **`openbot_intel_report.v1`**

**Single normative schema:** [`schemas/news-report.v1.schema.json`](../schemas/news-report.v1.schema.json)  
SHA-256: `295bc83e20972dcd5da34cb598579486fabeb52548903ba4c2def36cedeb6757`

Deprecated mirror ( `$ref` stub only — do not edit as a second copy): [`docs/schemas/openbot_intel_report.v1.schema.json`](schemas/openbot_intel_report.v1.schema.json) — see [`docs/schemas/DEPRECATED.md`](schemas/DEPRECATED.md).

Markdown below is human-readable. The `.schema.json` file is normative for structural validation. Presence of the file does **not** mean ingest is implemented. Validators must enable Draft 2020-12 **format assertion** for `date-time`; timestamps must match UTC `…Z` (non-`Z` offsets rejected by pattern).

**Producer ingest vs backend storage**
| Field | Producer may send | Backend storage |
|---|---|---|
| `observed_at` | Optional producer observation time | Stored as producer-reported |
| `received_at` | Must be `null` if unknown; never copy `observed_at` | Overwritten with server commit time |
| `feature_available_at` | Must be `null` on producer ingest | Set only after successful backend validation when `feature_ready=true` |
| `revision_available_at` | Must be `null` on producer ingest | Server-set per revision |

Client-supplied backend timestamps are **not trusted**. Runtime must still enforce authentication, timestamp ownership/ordering, and Reviewer authority — JSON Schema cannot fully prove those.

Required top-level fields:
- `schema_version` (const `openbot_intel_report.v1`)
- `report_id` (ULID, 26 Crockford chars)
- `produced_at` (UTC `…Z`)
- `producer` (`agent_id` + `role`)
- `asset` (e.g. `BTCUSDT`, pattern `^[A-Z0-9]{6,20}$`)
- `as_of` (UTC cutoff)
- `items` (array; when `status=NO_NEW_DATA`, `items` must be empty)

Optional top-level: `status` (`OK` \| `NO_NEW_DATA`), `overall_uncertainty` (0..1), `notes_ref`, `trading_signal` (null only).

Each `items[]` element — **required**:
- `event_id` (`^v1:sha256:[0-9a-f]{64}$`; see §7.4)
- `verification_status` (`UNVERIFIED` \| `VERIFIED` \| `REJECTED`)
- `feature_ready` (boolean; default false on ingest)
- `direction` (`BULLISH` \| `BEARISH` \| `NEUTRAL` \| `UNKNOWN`)
- `received_at` (UTC `…Z` **or null** until backend assigns)
- `title` (≤512 chars)
- `language` (BCP-47 for **title/body** human-readable content; technical metadata stays English)

Each `items[]` element — **optional**:
- `observed_at` (producer observation; independent of `received_at`)
- `verification_qualifier` (`FULL` \| `PARTIAL` \| `SOURCE_LIMITED` \| null) — **only meaningful when `VERIFIED`**; must be null for `UNVERIFIED`/`REJECTED`
- `source_verification.qualifier` may be `FULL` \| `PARTIAL` \| `SOURCE_LIMITED` \| `UPSTREAM_REVIEW` \| null. **`UPSTREAM_REVIEW` is documentation/metadata only** (L2): it records that an upstream human/process reviewed sources; it does **not** grant QTRS verification authority, does **not** set `verification_status=VERIFIED`, and does **not** make an item `feature_ready`
- `event_cluster_id` (Reviewer-assigned cross-source cluster; distinct from article `event_id`)
- `url`, `source`, `published_at`, `published_at_confidence`
- `reviewed_at`, `reviewer`, `revision_available_at`
- `body` / `ai_summary` (≤500; prefer `raw_ref` for long text)
- `sentiment_score` [-1,1], `impact_score` [0,1], `relevance_score` [0,1], `uncertainty` [0,1]
- `impact_direction_by_horizon` / legacy alias `impact_by_horizon` (direction enums per `15m`/`1h`/`4h`/`24h`). **N2:** if both are present with conflicting values, runtime rejects; if identical, runtime keeps `impact_direction_by_horizon` only. Supported horizon keys remain `15m`/`1h`/`4h`/`24h` (24h is news metadata, not a prediction horizon)
- `impact_magnitude_by_horizon` (0..1 per horizon)
- `affected_assets` (string array)
- `counter_evidence`, `opposing_evidence[]`, `priced_in`, `priced_in_assessment`
- `event_category`, `feature_available_at`, `raw_ref`, `source_verification`, `backfill_excluded`, `trading_signal` (null)

**Feature eligibility (schema + runtime):**
- `feature_ready=true` ⇒ `VERIFIED`, non-null `reviewed_at`/`reviewer`/`feature_available_at`, `backfill_excluded=false`
- **N1 (runtime):** `feature_ready=true` also requires trusted non-null backend `received_at` (producer ingest keeps `received_at=null` until backend assign)
- `feature_ready=false` ⇒ `feature_available_at` must be null
- `REJECTED` ⇒ `feature_ready=false`
- Future market returns / label fields are forbidden on the item

**Forbidden:** `impact_direction` alias; free-text status like `VERIFIED (partial)`; future-label keys such as `direction_label_*` / `economic_label_*`.

Normalized historical fixture (example data; `received_at` null): [`fixtures/news/openbot-report-v1-valid.json`](../fixtures/news/openbot-report-v1-valid.json)  
Event-id vectors: [`fixtures/news/event_id_test_vectors.json`](../fixtures/news/event_id_test_vectors.json)

### 7.3 Raw vs normalized storage
| Layer | Contents | Mutability |
|---|---|---|
| Raw report | Exact bytes/text received from OpenBot (JSON or narrative), content hash, `received_at`, producer metadata | Append-only |
| Normalized item | Schema-valid `openbot_intel_report.v1` item rows | New revision on change; prior revision retained |

Never overwrite raw. Normalization failures quarantine the report; do not partially invent fields.

### 7.4 Deterministic `event_id` (article identity)
Pinned encoding (v1) — see test vectors in `fixtures/news/event_id_test_vectors.json`:

`event_id = "v1:sha256:" + hex(SHA256(utf8(canonical_json({
  asset, source_key, url_or_empty, published_at_or_day, title_normalized
}))))`

Where `canonical_json` is UTF-8 JSON with **sorted keys**, separators `,` / `:`, `ensure_ascii=false` (Python `json.dumps` form). RFC 8785 JCS is the intended long-term pin when a JCS library is available at runtime.

`source_key` derivation:
- If `url` present: lowercase registrable host without leading `www.`
- Else: lowercase trimmed `source` with collapsed whitespace
- Else: empty string (quarantine / non-identity path)

Other rules:
- `title_normalized`: trim, lowercase, collapse whitespace
- `published_at_or_day`: UTC `YYYY-MM-DD` from `published_at`, else empty
- Pattern `^v1:sha256:[0-9a-f]{64}$` validates **syntax only**, not that the hash was computed correctly
- **Article** identity = `event_id`; **event cluster** identity = optional Reviewer `event_cluster_id` (not hashed into `event_id`)

### 7.5 Deduplication and revision
- Unique persistent key: `event_id` (article)
- Re-ingest identical normalized payload: idempotent no-op
- Changed scores/status/text: insert **revision_no + 1**; prior revision retained
- Each revision has backend-set `revision_available_at`; feature builders select the latest revision with `revision_available_at <= as_of` (and still satisfying §7.6)
- Predictions already emitted keep (`event_id`, `revision_no`)
- Soft-delete / `REJECTED` does not remove history

### 7.6 Feature eligibility
An intel item may enter prediction **features** only when all are true:
1. `verification_status = VERIFIED`
2. `feature_ready = true` (Reviewer-only; item cannot self-set)
3. `feature_available_at` non-null and `<= as_of`
4. `backfill_excluded = false`
5. Schema validation passes
6. Runtime auth + trusted timestamps verified (not fully expressible in JSON Schema)

Future market returns are **not** required for eligibility. Subjective scores are **features / covariates**, never future price **labels**.

### 7.7 Feature availability timestamps
| Timestamp | Meaning | Owner |
|---|---|---|
| `published_at` | Publisher time if known | External / producer |
| `observed_at` | Producer observation clock | Producer |
| `received_at` | Server receive/commit time | **Backend only** |
| `reviewed_at` | Reviewer completion | Reviewer / backend |
| `revision_available_at` | When this revision is usable | **Backend only** |
| `feature_available_at` | `max(received_at, trusted verification time, revision_available_at)` when `feature_ready=true`; else null. Trusted verification time is backend-owned (client `reviewed_at` is untrusted metadata). | **Backend only** |

Hard rules:
1. Features use item only if `feature_ready=true` and `feature_available_at <= as_of`
2. `published_at` / `observed_at` alone never grant availability
3. Never substitute `observed_at` for `received_at`
4. Backfilled items without proven capture time are excluded (`backfill_excluded=true`)
5. Record `as_of` on every feature row that consumes intel

### 7.8 Separation: prediction features vs future validation labels
| Kind | Examples | When known |
|---|---|---|
| Features (intel) | verified direction/scores available at `feature_available_at` | At/before `as_of` |
| Market features | candle/indicator values at candle close | At/before `as_of` |
| Labels | `direction_label_*`, `economic_label_*` from future closes | Only after horizon |

Intel scores must not be stored in label tables. Label pipelines must not read fields that become known only after `target_at`.

### 7.9 Token-efficient agent output requirements
Agents producing intel JSON for QTRS ingest must:
- Emit **only** `openbot_intel_report.v1` fields (no commentary keys)
- Prefer enums over adjectives (“slightly bearish” → `direction=BEARISH` + lower `impact_score`)
- Cap strings: title 512, `ai_summary` 500, `counter_evidence` 1000; put long evidence in raw storage referenced by `raw_ref` / report id
- Omit null optional keys when possible
- Use one object per event; no duplicated summary blocks
- On no data: `{"schema_version":"openbot_intel_report.v1","status":"NO_NEW_DATA","items":[] , ...required envelope fields}`

These requirements document the **ingest contract**. They do not modify existing OpenBot agent system prompts in this Phase 0 task.

### 7.10 Compatibility with `AI_AGENT_WORKFLOW.md`
Workflow enums remain authoritative for roles/authority. This section adds `schema_version`, raw/normalized split, revisioning, `verification_qualifier`, and token limits required by the PoC findings.

## 8. FX for virtual capital
| Field | Rule |
|---|---|
| starting_capital_thb | 1000 |
| fx_pair | `USDTTHB` meaning **THB per 1 USDT** |
| fx_rate | THB amount = USDT amount × `fx_rate` |
| fx_as_of | UTC timestamp of the rate |
| fx_source | Documented source string (placeholder until approved feed: `manual_owner_rate`) |

Example only: do not invent a live FX quote in docs or code.

## 9. Experiment metadata
Required per run: `config_hash`, `data_hash`, `commit_sha`, `started_at`, primary metrics from `VALIDATION_CRITERIA.md`.  
Every trial (including abandoned/failed threshold searches) must be logged; final test is touched once per locked protocol.

## 10. Quality rules
1. No duplicate candles under the unique key
2. Gaps must be detected and explained or backfilled
3. No open candle signals
4. Fees/slippage come from versioned config
5. Preserve raw market rows and original AI report text/revisions
