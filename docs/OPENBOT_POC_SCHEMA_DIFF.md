# OpenBot PoC vs Canonical Schema Diff

Task: QTRS-P0-SCHEMA-001 / QTRS-P0-SCHEMA-002  
Date: 2026-11-30 (Asia/Bangkok)

## Artifacts

| File | Role |
|---|---|
| `fixtures/news/openbot-poc-original.json` | Historical PoC, byte-preserved; **not** required to validate |
| `fixtures/news/openbot-report-v1-valid.json` | Normalized historical/quarantine profile example |
| `fixtures/news/openbot-report-v1-no-new-data.json` | Valid empty report |
| `fixtures/news/event_id_test_vectors.json` | Deterministic ID vectors |
| `schemas/news-report.v1.schema.json` | **Normative** Draft 2020-12 schema |

Normative schema SHA-256: `295bc83e20972dcd5da34cb598579486fabeb52548903ba4c2def36cedeb6757`  
Original PoC SHA-256: `7bb10964a3396e6db1539b7191560599126435ea9974aae35ef52c2432990389`

## Diff summary

| Topic | Original PoC | Canonical |
|---|---|---|
| Schema version | `null` + note | const `openbot_intel_report.v1` |
| Envelope | `events`, window/delivery notes | `report_id`/`producer`/`asset`/`as_of`/`items` |
| Event identity | `event_id: null` | required `v1:sha256:…` (normalization-derived) |
| Receipt time | `received_at: null` + note | kept **null** in fixture; backend owns real value |
| Observation | `observed_at` on event | optional `observed_at` (not copied into `received_at`) |
| Directions | `direction` + `impact_direction` | `direction` only |
| Horizons | numeric map + direction map | `impact_magnitude_by_horizon` + `impact_direction_by_horizon` |
| Verification | inherited `VERIFIED` | fixture `UNVERIFIED` + null qualifier (honest for missing auth) |
| Feature gates | ready false / available null | same; schema rejects illegal combinations |
| Trading | `trading_signal: null` | null only |
| Language | Thai title/summary | Thai title/`ai_summary` preserved; `language=th` applies to title/body |

## Validation evidence (SCHEMA-002)

- Validator: `research/.venv` `jsonschema==4.25.1`
- Command: `cd research && .venv/bin/python -m pytest tests/test_news_report_schema.py -v`
- Result: **19 passed** (meta-schema, positives, negatives, format/UTC, eligibility, event-id vectors, original SHA)
- Limitation: JSON Schema still cannot prove backend timestamp overwrite, Reviewer auth, or hash computation correctness — those remain runtime requirements.
