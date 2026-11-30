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
- [ ] Project Owner explicit approval before Phase 1 **implementation** (separate authorization required)

**Phase 0 status: DONE** (2026-11-30). N1/N2/L2 remain deferred per `docs/DEFERRED_FINDINGS.md`. Phase 1 not started.

## Phase 1 — Go Backend, PostgreSQL, and Docker Foundation

- [ ] Not started — awaiting separate Project Owner implementation authorization
- Scope: foundation only (no market-data collectors, news ingest runtime, Discord delivery, ML, dashboard, paper/live trading)
