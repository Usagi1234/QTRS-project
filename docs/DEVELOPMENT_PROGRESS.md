# Development Progress — QTRS

Last updated: 2026-11-30 (Asia/Bangkok)  
Updated by: Developer

This file is the **status source of truth**.

## Phase status

| Phase | Name | Status |
|---|---|---|
| 0 | Project Planning, Documentation, Schema Validation | **DONE** (QTRS-P0-CLOSE): Reviewer R2 **PASS** (R-1 RESOLVED); Chief Analyst **READY_FOR_PHASE_1**; Owner conditional acceptance recorded; N1/N2/L2 remain deferred |
| 1 | Go Backend / PostgreSQL / Docker Foundation | Not started (requires separate Owner implementation authorization) |
| 2 | News Intelligence + Authenticated Ingest | Not started |
| 3 | OpenBot + Discord Integration | Not started |
| 4–12 | Market data → optional live | Not started (see `QTRS_ROADMAP.md`) |

## This Developer pass (identity + review fixes)
- Adopted Owner Developer identity (English technical docs/reports)
- Rewrote Phase 0 master docs in English
- Applied Reviewer round-1 fixes:
  - **H1** aligned news enums/ranges/fields; split `feature_ready`; Reviewer-only verification authority
  - **H2** hardened news timing / backfill exclusion / `feature_available_at = max(received_at, reviewed_at)`
  - **M1** explicit purge/embargo lengths; walk-forward + final-test-once rules
  - **M2** translated `EXPERIMENT_PROTOCOL.md` and `DEVELOPMENT_CHECKLIST.md` to English
  - **M3** candle boundaries, tie policy, correction policy, 1h source policy, FX direction
  - **M4** CI/block bootstrap, multiple-testing/trial logging, sample-size wording
  - **M5** AI ingest authority and plain-text/length/self-verify bans
  - **M6** Discord redaction + log-exposure rotation
- Did not modify `AGENTS.md` (owner approval still required for that file)
- No app code, dependency installs, infra init, commits, or Phase 1 start

## Phase 0 document checklist
All required master docs are present on disk in English (plus supporting checklist/protocol now English).

## OpenBot PoC addendum (2026-11-30)
- Documented `openbot_intel_report.v1` ingest contract (schema, raw/normalized storage, event_id dedupe/revisions, feature eligibility/availability, label separation, token-efficient output, proposed ingest API)
- Historical note: at first addendum write-up the original PoC JSON was unavailable; Owner later supplied it and it was archived unmodified under `fixtures/news/openbot-poc-original.json` (SCHEMA-001)
- No application code; OpenBot prompts untouched

## Final readiness Developer pass (QTRS-P0-FINAL-001)
- Verified required doc inventory exists on disk
- Incorporated PoC intel requirements into `docs/QTRS_ROADMAP.md`
- Added an early machine-readable schema draft under `docs/schemas/` (later superseded — normative path is `schemas/news-report.v1.schema.json`; mirror is a deprecated `$ref` stub)
- Linked schema from `DATA_CONTRACT.md` and `API_SPECIFICATION.md`
- Did not modify `AGENTS.md`, prompts, code, infra, or git history

## QTRS-P0-SCHEMA-001 (2026-11-30)
- Saved Owner PoC JSON unmodified: `fixtures/news/openbot-poc-original.json` (SHA-256 `7bb10964a3396e6db1539b7191560599126435ea9974aae35ef52c2432990389`)
- Initial canonical schema + normalized example + diff doc

## QTRS-P0-SCHEMA-002 (2026-11-30) — Reviewer R1 finding resolution
- Validator: `research/.venv` `jsonschema==4.25.1` (recorded in `research/pyproject.toml`)
- Normative schema SHA-256: `295bc83e20972dcd5da34cb598579486fabeb52548903ba4c2def36cedeb6757`
- H1: `received_at` nullable / backend-owned; `observed_at` added; fixture uses `received_at=null` (does not copy observation time)
- H2: schema `if`/`then` for feature eligibility + REJECTED gate
- M1: UTC `Z` pattern + format assertion in tests
- M2: single normative path; deprecated `$ref` stub + `docs/schemas/DEPRECATED.md`
- M3: pinned encoding + `v1:sha256:` pattern + `fixtures/news/event_id_test_vectors.json`; `event_cluster_id` + `revision_available_at` documented
- M4: `affected_assets`, `relevance_score`, `impact_magnitude_by_horizon`, `impact_direction_by_horizon`, `opposing_evidence`, `priced_in_assessment`
- M5/L1–L4: docs + fixture language/qualifier/NO_NEW_DATA/report_id patterns
- Tests: `cd research && .venv/bin/python -m pytest tests/test_news_report_schema.py -v` → **19 passed**
- Original PoC SHA-256 unchanged; not modified
- No backend, DB init, prompts, AGENTS.md edits, commits, or Phase 1

## QTRS-P0-CLOSE-001 (2026-11-30) — Developer progress update
Developer Step 3 only at that time (did **not** replace Reviewer or Chief Analyst reports).

Reconfirmed then:
- pytest schema suite **19 passed**; `jsonschema==4.25.1`
- Schema SHA-256 `295bc83e…`; PoC `7bb10964…`; normalized fixture `1ed90c9d…`

## QTRS-P0-CLOSE-002 (2026-11-30) — Reconcile with independent Reviewer outcome
Source: Reviewer channel result `channel-result-5f4ab043-c32f-4847-802e-257c9b8154ea-revision-0` (CLOSE-002 R2 republish of CLOSE-001 R2). **Reviewer status: PASS.** No CRITICAL/HIGH open.

| Finding | Independent Reviewer disposition |
|---|---|
| H1 | RESOLVED |
| H2 | RESOLVED |
| M1 | RESOLVED |
| M2 | RESOLVED |
| M3 | RESOLVED |
| M4 | RESOLVED |
| M5 | RESOLVED |
| L1 | RESOLVED |
| L2 | PARTIALLY_RESOLVED (`UPSTREAM_REVIEW` in schema, not in docs prose) |
| L3 | RESOLVED |
| L4 | RESOLVED |

Non-blocking leftovers noted by Reviewer (not SCHEMA-001 R1 IDs): **N1** MEDIUM (`feature_ready=true` with `received_at=null` still schema-legal); **N2** LOW (horizon alias coexistence); **L3-doc** LOW (stale historical progress line — clarified above).

Chief Analyst CLOSE-001 readiness was **NOT_READY** because Reviewer dispositions were unavailable at that cutoff; that review-blocker is now closed by Reviewer PASS. CLOSE-002 Chief Analyst roadmap-consistency assessment and final `READY_*` / `NOT_READY` status are **not** claimed by Developer. `QTRS_ROADMAP.md` **not modified** (Owner approval required for any sequence change).

No application code, AGENTS.md/prompt/workflow edits, extra installs, commits, or Phase 1.

## QTRS-P0-CLOSURE-FINAL (2026-11-30) — Developer documentation update
Owner explicitly approved: AGENTS.md English translation (preserve meanings); restore Phase 0–12 sequence; assign authenticated news ingest to **Phase 2**; defer N1/N2/L2 with documented impact.

Developer actions completed (docs only):
- Rewrote `docs/QTRS_ROADMAP.md` to Owner Phase 0–12 sequence; reassigned (did not drop) prior technical requirements
- Added `docs/DEFERRED_FINDINGS.md` for N1, N2, L2 (+ runtime target phases)
- Updated `docs/API_SPECIFICATION.md` CLI phase mapping; `README.md` Phase 1 wording
- Updated this progress file and `DECISION_LOG.md`
- Did **not** modify `AGENTS.md` in this pass (already v1.2; correction only if Reviewer finds unintended rule change)
- Did **not** implement application code, start Phase 1, init infra, install deps, commit/push, or enable live trading
- Schema/fixtures unchanged this pass (prior evidence: 19 passed; schema SHA `295bc83e…`; PoC SHA `7bb10964…`)

## QTRS-P0-FINAL-ACCEPTANCE (2026-11-30) — Multi-asset documentation
Owner approved the five minimal documentation changes from the Multi-Asset Extensibility assessment. Developer updated (docs only):
- `docs/REQUIREMENTS.md` — FR-09 multi-asset extensibility; BTCUSDT-only enabled; no hardcoding in reusable logic
- `docs/SYSTEM_ARCHITECTURE.md` — planned authoritative `configs/assets.yaml` registry; research.yaml must not conflict; no runtime file created
- `docs/DATA_CONTRACT.md` — news↔market asset mapping; contamination prevention; config hash on experiments
- `docs/DATABASE_DESIGN.md` — asset scope on models/experiments/backtests; uniqueness/lineage preserved
- `docs/EXPERIMENT_PROTOCOL.md` — per-asset training/eval/metrics; no cross-asset model transfer without independent validation
- Progress + decision log updated

Did **not**: implement multi-asset runtime, create config files, change JSON Schema, change roadmap, start Phase 1, enable other assets, commit/push, or enable live trading.

## QTRS-P0-CLOSE (2026-11-30) — Resolve R-1
Owner accepted Reviewer CONDITIONAL_PASS and authorized R-1 fix. Developer aligned phase numbers only (no new requirements):

| File | Change |
|---|---|
| `docs/VALIDATION_CRITERIA.md` | Data quality → Phase 4+; features → Phase 5+; backtest → Phase 6+; model → Phase 7/9; paper → Phase 11 |
| `docs/DISCORD_WEBHOOK_SETUP.md` | Discord outbox sending → Phase 3 (+ payload rules Phase 3+) |
| `docs/DEVELOPMENT_CHECKLIST.md` | Phase 1 = Foundation (not Market Data); stale CA PASS checkbox corrected; R-1 recorded |

Also updated this file and `DECISION_LOG.md`. Did **not** modify AGENTS.md, JSON Schema, roadmap, or app code. N1/N2/L2 remain deferred per `DEFERRED_FINDINGS.md`. AG-1/AG-2 left unchanged (OPTIONAL).

## QTRS-P0-CLOSE — Phase 0 recorded DONE (2026-11-30)
Evidence cited by Owner / Chief Analyst readiness package (`2f9a23ba…`):
- Independent Reviewer R2 **PASS**; R-1 **RESOLVED** (closes prior BLOCKED)
- Chief Analyst **READY_FOR_PHASE_1**; Phase 0 acceptance criteria satisfied; no blocking findings
- Schema test evidence reused: **19 passed** (not re-run); schema/fixtures unchanged
- N1/N2/L2 remain deferred (not RESOLVED)
- Status recorded in `DEVELOPMENT_PROGRESS.md`, `DEVELOPMENT_CHECKLIST.md`, `DECISION_LOG.md` only
- Phase 1 **not started**; separate Owner implementation authorization still required

## Remaining
- Explicit Project Owner approval before Phase 1 **implementation**
- Deferred N1/N2/L2 per `docs/DEFERRED_FINDINGS.md`
