# Development Checklist — QTRS

Update after each phase and verify exit gates before starting the next phase.  
For Master Planning status claims, prefer `DEVELOPMENT_PROGRESS.md` as the source of truth.

## Bootstrap scaffolding (earlier work; not Phase 0 Master Planning closure)

- [x] Git repository, Go module, Python virtual environment, PostgreSQL via Docker Compose
- [x] Config, logging, migrations, CI (`go test ./...`, Python tests)
- [x] Separate dev/test DB; UTC internally; Asia/Bangkok for reports
- [x] `LIVE_TRADING_ENABLED=false` and no real execution adapter
- [x] Experiment protocol and versioned config

**Bootstrap exit checks (recorded previously; not re-verified in documentation-only passes)**
- [x] DB and worker start
- [x] Migrations re-runnable
- [x] Tests passed in that earlier local verification
- [x] No secrets committed (policy; do not re-read `.env` here)

**Status:** bootstrap scaffolding complete (2026-11-30). This is distinct from Phase 0 Master Documentation closure.

## Phase 0 — Project Planning, Documentation, and Schema Validation

- [x] Master docs created/updated (English technical docs; Owner reports in Thai per AGENTS.md v1.2)
- [x] Schema Reviewer independent verification (R2 — PASS; no CRITICAL/HIGH)
- [x] Multi-asset documentation additions applied (QTRS-P0-FINAL-ACCEPTANCE)
- [x] Roadmap restored to Owner Phase 0–12 sequence (QTRS-P0-CLOSURE-FINAL)
- [x] R-1 phase-reference alignment in validation/Discord/checklist docs (QTRS-P0-CLOSE)
- [x] Independent Reviewer R2 of R-1: **PASS** (closes prior BLOCKED; R-1 RESOLVED)
- [x] Chief Analyst readiness: **READY_FOR_PHASE_1** (Owner message `2f9a23ba…`)
- [x] Phase 0 recorded **DONE** under Owner conditional acceptance
- [x] Project Owner explicit approval before Phase 1 **implementation** (QTRS-P1-001/r1 via Development Pipeline v3)

**Phase 0 status: DONE** (2026-11-30). N1/N2/L2 remain deferred per `docs/DEFERRED_FINDINGS.md`.

## Phase 1 — Go Backend, PostgreSQL, and Docker Foundation

- [x] Developer implementation delivered for QTRS-P1-001/r1
- Scope: foundation only (no market-data collectors, news ingest runtime, Discord delivery, ML, dashboard, paper/live trading)
- [x] `qtrs serve` + `/healthz` + `/readyz` + graceful shutdown
- [x] Config hardening (reject live-trading enable / invalid bools; HTTP settings; `.env` not auto-loaded)
- [x] Compose credential parameterization + loopback host port; persistence demo without volume deletion
- [x] Migration runner fixes (lookup errors, checksum mismatch, transactional rollback, UTC on pooled connections)
- [x] Doctor + `scripts/doctor.sh` host tooling checks
- [x] Go tests/vet + storage integration + Python JSON Schema regression
- [x] Independent Reviewer verification — **PASS** (QTRS-P1-001/r1; 13/13 checks; `blocker_count=0`; evidence reused, not re-run)
- [x] Chief Analyst consolidation — **READY_FOR_OWNER** (20 artifact hashes confirmed)
- [x] Project Owner acceptance — Phase 1 **DONE** / **OWNER_APPROVED** / **CLOSED** (QTRS-P1-001-CLOSE)
- [x] Four Reviewer LOW findings recorded as deferred technical debt (RV-P1-001..004; not RESOLVED)
- [x] Local startup docs reflect host `5433` vs Compose collision-avoidance `55433` port modes

**Phase 1 status: DONE / OWNER_APPROVED / CLOSED** (2026-12-01).  
Deferred debt: RV-P1-001..004 and prior N1/N2/L2 per `docs/DEFERRED_FINDINGS.md` (RV-P1-002 / N1 / N2 / L2 dispositions updated in QTRS-P2-001/r1).

## Phase 2 — News Intelligence and Authenticated Ingestion API

- [x] Owner authorization / PLAN_READY for QTRS-P2-001/r1
- [x] Developer implementation delivered (authenticated ingest, revision API, migration 0002, isolation strengthen, N1/N2/L2 dispositions)
- [x] Reviewer r1 **FAIL** recorded; Owner-approved r2 correction plan (RV-P2-001..004; defer RV-P2-005/006)
- [x] Developer QTRS-P2-001/r2 correction delivered (shared isolation guard, canonical schema validation, authority/timing fixes, deferred-debt docs)
- [ ] Developer QTRS-P2-001/r3 isolation remediation blocked on Owner-approved disposable provisioning + independent safety clearance before DB-writing verification
- [x] Synthetic fixtures + curl/SQL verification evidence recorded
- [x] Go tests/vet + Python schema regression
- [ ] Independent Reviewer verification of r2
- [ ] Project Owner Phase 2 acceptance
- Scope: authenticated ingest, schema/runtime gates, raw/normalized lineage — see `docs/QTRS_ROADMAP.md`

**Phase 2 status: IMPLEMENTED / READY_FOR_REVIEW** (QTRS-P2-001/r2). Owner acceptance pending. Phase 3 NOT_STARTED / NOT_AUTHORIZED.
