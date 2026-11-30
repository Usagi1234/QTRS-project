# Deferred Findings — QTRS

Authorized under QTRS-P0-CLOSURE-FINAL (2026-11-30).  
These items do **not** block Phase 1 foundation work. They must not be silently discarded.

Source: Reviewer SCHEMA-001 / CLOSE-001 / CLOSE-002 notes.

## N1 — `feature_ready=true` with `received_at=null` (MEDIUM)

| Field | Value |
|---|---|
| Actual impact | Schema currently allows `feature_ready=true` while `received_at` is null, so `feature_available_at = max(received_at, reviewed_at)` is undefined if only schema is trusted. Backend must still set trusted `received_at` before readiness. |
| Why deferrable for Phase 1 | Phase 1 is Go/PostgreSQL/Docker foundation only — no intel feature use. Leakage risk appears when news features are consumed (Phase 8) or at Phase 2 runtime eligibility enforcement. |
| Target phase / task | **Phase 2** (schema gate tighten + runtime): require non-null `received_at` whenever `feature_ready=true`; backend overwrite of timestamps. Optional doc-only schema patch may land earlier in Phase 0 follow-up if Owner requests. |
| Acceptance | Schema and/or runtime reject `feature_ready=true` with null `received_at`; tests cover the case; Reviewer verifies. |

## N2 — Conflicting horizon aliases (LOW)

| Field | Value |
|---|---|
| Actual impact | Legacy `impact_by_horizon` and `impact_direction_by_horizon` can both appear with conflicting direction values. |
| Why deferrable for Phase 1 | No ingest/runtime consumers in Phase 1. Ambiguity matters at Phase 2 normalization and Phase 8 feature use. |
| Target phase / task | **Phase 2**: forbid simultaneous conflicting aliases (prefer `impact_direction_by_horizon` only; deprecate or reject `impact_by_horizon` when both present). |
| Acceptance | Schema/`allOf` or runtime rejects conflicting pair; fixture tests pass; Reviewer verifies. |

## L2 — `UPSTREAM_REVIEW` qualifier documentation (PARTIALLY_RESOLVED / LOW)

| Field | Value |
|---|---|
| Actual impact | Schema allows `source_verification.qualifier=UPSTREAM_REVIEW`, but prose in `DATA_CONTRACT.md` does not fully document that enum value. Risk is documentation drift, not Phase 1 runtime failure. |
| Why deferrable for Phase 1 | Documentation completeness for ingest contract; Phase 1 does not implement ingest. |
| Target phase / task | **Phase 0 follow-up doc patch** preferred before Phase 2 start, or **Phase 2** docs+schema sync if still open. |
| Acceptance | `DATA_CONTRACT.md` §7 lists `UPSTREAM_REVIEW` with meaning; schema and docs match; Reviewer verifies. |

## Deferred runtime (assigned, not Phase 1)

These were already Phase 0 design requirements and are now explicitly implementation targets:

| Requirement | Target phase |
|---|---|
| Authenticated ingest + Reviewer-only authority | Phase 2 |
| Server overwrite of trusted timestamps | Phase 2 |
| Event-id hash recomputation/verification | Phase 2 |
| Persistent dedupe + revisions + PIT selection | Phase 2 |
| Quarantine + cross-field eligibility checks | Phase 2 |
| OpenBot/Discord outbox, retry, idempotency, prospective collection schedule | Phase 3 |
| Market-data integrity collectors | Phase 4 |
| News feature join under leakage rules | Phase 8 |
