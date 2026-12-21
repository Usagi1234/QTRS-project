# Development Progress — QTRS

Last updated: 2026-12-01 (Asia/Bangkok)  
Updated by: Developer

This file is the **status source of truth**.

## Phase status

| Phase | Name | Status |
|---|---|---|
| 0 | Project Planning, Documentation, Schema Validation | **DONE** (QTRS-P0-CLOSE): Reviewer R2 **PASS** (R-1 RESOLVED); Chief Analyst **READY_FOR_PHASE_1**; Owner conditional acceptance recorded; N1/N2/L2 remain deferred |
| 1 | Go Backend / PostgreSQL / Docker Foundation | **DONE** / **OWNER_APPROVED** / **CLOSED** (QTRS-P1-001-CLOSE): Owner accepted QTRS-P1-001/r1; Reviewer **PASS**; RV-P1-001..004 deferred |
| 2 | News Intelligence + Authenticated Ingest | **DONE** / **OWNER_APPROVED** / **CLOSED** (QTRS-P2-001/r3; Owner APR-004 acceptance 2026-12-01T07:32:21.843Z; Chief Analyst **READY_FOR_OWNER**; final Reviewer **PASS** `ready_for_final=true` `blocker_count=0`; RV-P2-002 **RESOLVED**; RV-P2-005 code-remediated in P3-001/r1 pending Reviewer DB verify; RV-P2-006 remains **DEFERRED**) |
| 3 | OpenBot + Discord Integration | **NOT_READY** / **PAUSED** (Owner-authorized pause 2026-12-07; not accepted, not closed). Proven: canonical `event_id` derivation + offline tests + side-by-side CLI + applied workflow rev 66; one real Discord delivery with verified destination; retry/idempotency tests. **Never proven:** live Chief join, C3 production drain, `deliver --replay` ingest, `review-revision`. Earlier status for this row was IN_PROGRESS under QTRS-P3-001/r1 |
| 4 | Historical and Real-time Market Data Collection | **REST FOUNDATION SUBSET OWNER-ACCEPTED** (2026-12-08, reviewed CONDITIONAL_PASS subset only); **Phase 4 itself NOT accepted, NOT closed**. r2 delivered the config-consuming collector, writers and point-in-time readers for all four series plus four derived timeframes, serialized monotonic watermarks, a pool-bound write guard and a pre-SQL precision gate; **91 tests PASS / 0 FAIL / 0 SKIP** including 9 DB integration tests. Migration `0004` (reviewed r2 text) is **applied to the Neon direct endpoint — schema only, 0 data rows**, then stopped by design. **Deferred:** archive ingest **PAUSED** (P4-DEF-001); closed-candle WebSocket **DEFERRED but MANDATORY before Automated Demo Trading** (P4-DEF-002). **Still unapproved:** any data write, any backfill, write-enable, native Windows test |
| 5–12 | Features → optional live | Not started (see `QTRS_ROADMAP.md`) |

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

## QTRS-P1-001/r1 (2026-12-01) — Phase 1 foundation implementation
Owner-approved plan executed by Developer (Development Pipeline v3). Reused Phase 0 bootstrap (`cmd/qtrs`, config/logging/pgx/migrator/Compose/tests). Delivered:
- `qtrs serve` with request logging, panic recovery, bounded graceful shutdown
- `GET /healthz` liveness and `GET /readyz` dependency/migration readiness (no migrate-on-readiness)
- Config validation hardened (invalid/`true` live-trading rejected; HTTP timeouts; explicit env loading note)
- Compose credentials via env; loopback-only published port; existing-volume credential caveat documented
- Migration error handling + UTC `AfterConnect` on pooled connections; foundation SQL unchanged
- Doctor extended + `scripts/doctor.sh`
- Tests: `go test ./...`, `go vet ./...`, storage integration with `TEST_DATABASE_URL`, `research` pytest **24 passed**
- Docs updated: README, API_SPECIFICATION, DATABASE_DESIGN, this file, checklist, decision log

Limitations recorded for reviewers:
- Host process already listens on `127.0.0.1:5433`; Compose persistence was demonstrated on `127.0.0.1:55433` without deleting volumes
- Primary migrate/serve/doctor checks used the pre-existing host Postgres on 5433
- N1/N2/L2 remain deferred; no Phase 2+ runtime; `AGENTS.md` not modified; no commit/push

## QTRS-P1-001-CLOSE (2026-12-01) — Owner Phase 1 acceptance (documentation only)
Owner explicit authorization: accept QTRS-P1-001 revision r1; Phase 1 approved **DONE**; accept verified implementation and independent Reviewer **PASS**; record four LOW findings as deferred technical debt; prioritize strengthening test database isolation before valuable/production-like datasets; document actual PostgreSQL port requirements.

Evidence reused (not re-run in this closeout):
- Independent Reviewer QTRS-P1-001/r1 **PASS**; `ready_for_final=true`; `blocker_count=0`; blockers=`[]`; **13/13** independent checks PASS; Developer **11/11** PASS
- Chief Analyst final report confirmed **READY_FOR_OWNER** with 20 artifact hashes
- Prior local evidence: 28 Go tests (no SKIP), `go vet` clean, Python regression **24 passed**; HTTP/readiness/shutdown/migration/UTC/persistence checks PASS; CI was static-only and docs spot-checked

Documentation actions in this closeout (allowed files only):
- Status → Phase 1 **DONE** / **OWNER_APPROVED** / **CLOSED**; Phase 2 remains **NOT_STARTED** / **NOT_AUTHORIZED**
- Recorded RV-P1-001..004 as **DEFERRED** (not RESOLVED) in `docs/DEFERRED_FINDINGS.md` with verbatim descriptions, risks, recommended mitigations, and timing
- Preserved prior deferred N1/N2/L2 without reopening Phase 0
- Startup docs document host Postgres `127.0.0.1:5433` vs Compose demo `127.0.0.1:55433` (container internal `5432`; Compose default host port remains `5433`) with matched `POSTGRES_HOST_PORT` / `DATABASE_URL` / `TEST_DATABASE_URL` examples using credential placeholders
- Noted that current isolation keys on literal `qtrs_dev` and does not fully protect renamed development databases (RV-P1-002)

Did **not**: reopen Phase 0; repeat workflow verification; rerun tests; modify `AGENTS.md`/global instructions; start Phase 2; change application/test/runtime configuration; read or edit `.env`; run infrastructure/database actions; commit or push.

## QTRS-P2-001/r1 (2026-12-01) — Phase 2 implementation
Owner-approved plan executed by Developer (Development Pipeline v3). Delivered:
- Strengthened RV-P1-002 test DB isolation (parsed identity; renamed-dev rejection) before write tests
- `configs/assets.yaml` authoritative registry (BTCUSDT sole enabled); research.yaml references it
- Migration `0002_news_intelligence.sql` + repository (raw append-only, quarantine, atomic normalize, dedupe/revisions, item↔report lineage)
- Auth bearer mapping via `QTRS_AUTH_CREDENTIALS`; `POST /v1/intel/reports`; Reviewer-only `POST /v1/intel/items/{event_id}/revisions`
- Runtime N1/N2 gates; L2 UPSTREAM_REVIEW documented without verification authority
- Event-id recomputation against pinned vectors; payload limit 1 MiB; structured errors; safe request logs
- Checks: isolation unit proofs; Go unit/integration; `go test ./...`; `go vet ./...`; pytest **24**; curl demo + read-only SQL
- Docs updated in allowed scope; `AGENTS.md` untouched; no commit/push; Phase 3 not started

Limitations:
- Go uses hand-validated structural/semantic gates (no new Go JSON-Schema dependency); Python jsonschema remains contract regression
- Concurrent duplicate ingest relies on unique `payload_sha256` + idempotent retry path
- Phase 2 **not** Owner-accepted yet; independent Reviewer verification required
- Demo used local ephemeral tokens / HTTP `127.0.0.1:18080`; host Postgres `5433`

## QTRS-P2-001/r2 (2026-12-01) — Correction round 1 (RV-P2-001..004)
### Resume verification (connection interrupt recovery)
Interrupted Cursor session resumed from existing working tree without reset. Re-verified non-mutating isolation first, then `go test ./...` (85 PASS / 0 SKIP), `go vet ./...`, pytest **24**, curl demo on isolated `qtrs_test`, and read-only SQL. Fresh evidence under `artifacts/QTRS-P2-001/r2/`. Stale README/roadmap/API status strings reconciled to r2.

Owner-approved PLAN_READY remediation after Reviewer r1 **FAIL**. Preserved r1 Phase 2 behavior and migrations. Delivered:
- **RV-P2-002:** shared `internal/testdb` guard; require `DATABASE_URL` + `TEST_DATABASE_URL` + `QTRS_TEST_DB_APPROVED_IDENTITY`; remove shared `*_test` exception; connected-identity verification before migrate/TRUNCATE/integration pools
- **RV-P2-001:** recursive canonical Draft 2020-12 subset validation before typed decode (embedded schema copy); nested `additionalProperties` enforced
- **RV-P2-004:** producer cannot submit `REJECTED`/`VERIFIED` or trusted reviewer/`reviewed_at`/qualifier/`event_cluster_id`
- **RV-P2-003:** backend-owned trusted verification time; `feature_available_at = max(received_at, trusted verification time, revision_available_at)`
- Deferred **RV-P2-005** / **RV-P2-006** documented without implementation
- Docs reconciled for r1 FAIL → r2 correction; `AGENTS.md` untouched; no commit/push; Phase 3 not started

## QTRS-P2-001/r3 (2026-12-01) — Final targeted remediation (RV-P2-002)
Owner-approved PLAN_READY r3 after Reviewer r2 **FAIL** on RV-P2-002 (copied-identity bypass). Preserved r2 working tree and artifacts. Later Owner **APR-003** authorized one disposable Docker PG provision attempt + B1 live TCP `RemoteAddr` patch (exact two files). Independent Reviewer **CLEAR_FOR_TARGETED_DB_WRITING_TESTS** (C-W1..C-W4).

Developer delivered:
- provisioning-owned `qtrs_isolation.disposable_marker` authorization (env identity alone is not write authorization)
- B1 live TCP endpoint check; Fallbacks/TLS/unix DSN rejection; reserved/`datistemplate` rejection; shared advisory lock
- APR-003 disposable stack `qtrs-pg-test-disposable` on `127.0.0.1:15432` (dev `:5433` / `qtrs_qtrs_pg_data` preserved)
- serialized DB-writing Go integration (`-p 1`), `migrate --test-db`, curl News API auth/idempotency/quarantine/availability demos, migration checksum unchanged vs r2
- current r3 evidence manifest (historical `86eb2f98…` preserved; does not claim Phase 2 OWNER_APPROVED/CLOSED)

**Status (historical delivery):** Developer **IMPLEMENTATION_DONE** / `ready_for_review=true` for exact QTRS-P2-001/r3; current implementation manifest `8a14ea35…a1d7` preserved as accepted snapshot (does not cover post-acceptance documentation edits).

## QTRS-P2-001/r3 Owner acceptance (APR-004 documentation closeout)
- Chief Analyst **READY_FOR_OWNER** (scope hash `1782c3af…8a2e`)
- Final Reviewer **PASS** (`ready_for_final=true`, `blocker_count=0`; report SHA-256 `42483e3d…94c7`) including independent Go **90 PASS ×2** / 0 FAIL / 0 SKIP + vet + pytest **24** + live HTTP
- Owner selected APR-004 accept (`accept_apr004`) at **2026-12-01T07:32:21.843Z** (actor matched prior Owner); authorized documentation-only status closeout
- Phase 2 recorded **DONE** / **OWNER_APPROVED** / **CLOSED** for QTRS-P2-001/r3
- RV-P2-002 **HIGH RESOLVED**; RV-P2-001/003/004 remain RESOLVED without regression; L4 manifest gap **RESOLVED** for accepted implementation snapshot
- Accepted limits retained: L1 extra DB `qtrs_test_prov` (inventoried); L2 `sslmode=disable`; L3 `127.0.0.1` path verified
- Disposable stack lifecycle/cleanup and commit/push require **separate** Owner decisions (not authorized by APR-004)

## Remaining
- Deferred RV-P1-001, RV-P1-003, RV-P1-004, RV-P2-005, RV-P2-006 remain open per `docs/DEFERRED_FINDINGS.md`
- RV-P1-004 / uncommitted r3 identity: next separately Owner-authorized commit (hash-based identity meanwhile)
- Separate Owner decision for disposable test-instance lifecycle/cleanup
- Phase 3 remains **NOT_STARTED** / **NOT_AUTHORIZED** (M2 spans Phase 2–3; Phase 2 closed does not complete all of M2) — *historical statement as of this entry; superseded 2026-12-07 by **NOT_READY / PAUSED**. M2 is still incomplete.*

## APR-007 stage1 correction (no DB writes) — 2026-12-01T19:27:12Z
- Bounded source corrections: serve-integrated dispatcher (default OFF), acceptance one-attempt consume fence, strict Discord ack/destination, wrapper 0600/owner hardening, private runtime drafts under ops/runtime-draft, slot payload_sha256 field.
- Migration 0003 unchanged (808c33fd…). 0001/0002 and testdb guards unchanged.
- DB migrate/integration/live Discord/service/workflow edits: NOT in this stage.

## APR-011 stage1 source/test freeze — 2026-12-01T19:44:15Z
- ClaimBatchAllowKey LIMIT $2 bind fix; concurrency_test adds Reviewer-vs-ingest and opposite-order multi-item cases.
- No DB writes this stage; awaiting fresh PRE-WRITE then single serialized writing attempt.

## APR-013 stage1 SOURCE/TEST/DRAFT prep — 2026-12-02
- Slot flock+unique tmp+ULID-at-claim; spool same-hash Stage nondestructive; adapter ComputeEventID normalize; deliver `--replay` exact bytes; CLI `--env-file` 0600/owner/whitelist; `--token` rejected; review-revision RevisionRequest keys; acceptance canonical key + ClaimBatch/AllowKey exclude `discord_acceptance_test`.
- Candidate workflow **v3 draft only** (producer preflight before Researcher); private config templates absolute placeholders only.
- Non-DB targeted tests + vet; DB cases counted SKIP (not PASS). STOP before disposable DB / dual reproducible builds (next Owner/CA gates).
- **BLOCKED evidence seal** (`evidence-freeze-20261202T062728Z` invalid self-index); **PD-1** first-failure STOP breach preserved (not waived). No APR-013 success.

## APR-014 stage1 bounded correction — 2026-12-02
- T1: unique invocation owner; refuse same-owner and expiry-only reclaim; cross-boundary single-flight; drain fence/lease.
- T2: spool per-report flock on Stage/Transition.
- T4: review-revision event_id + origin-only URL + 10s deadline + typed JSON.
- T3/T5 tests + candidate **v4 DRAFT** (no apply). PD-2 new freeze (prior freezes immutable). No DB/dualbuild this release.
- **STOP** first-failure: `TestSpoolStageVsTransitionAcceptedNoReset` (accepted→pending). No success freeze.

## APR-015 stage1 terminal-fence correction — 2026-12-02
- F1 Transition terminal/unknown refuse; F2 AcquireInFlight before POST (busy/accepted no POST); F3 mark-failed; F4 CLI `--owner auto` + v5 DRAFT. One-shot tests; non-self freeze; no DB/dualbuild.
- APR-015 DB sequence **STOPPED** (C-W5 fixture/test gap) before go test; migrate applied_count=0 preserved.

## APR-016 stage1 acceptance-test + audit correction — 2026-12-02
- D-1: **OWNER_ACCEPTED_EVIDENCE_LIMITATION** (not recovered/RESOLVED). D-3: MarkFailed persists `failed_owner` + required evidence; CLI `--evidence` non-blank.
- Acceptance fixtures → `CanonicalAcceptanceBudgetEventKey`; +4 guarded DB tests (canonical success, concurrent one-winner, noncanonical refusal, pending excluded from ClaimBatch+AllowKey).
- Non-DB one-shot only this stage; DB SKIPs counted separately. STOP at IMPLEMENTATION_DONE_FOR_PREWRITE (no 15432/dualbuild).

## QTRS-P3-EVENT-ID-FINAL-001 root cause + correction — 2026-12-07
- **Root cause (proven offline, not inferred):** the pipeline let the LLM Researcher **author** `event_id`. Backend derivation is contract-correct; the producer's digest was wrong. Retained input of failed run `8c817e87-111e-4b8a-a4a6-e286ade86cb0` / report `01M970P6JJTB9BX6GKXSPXM2X3`: claimed `cc5497c3…`, derived per §7.4 `7dc6a3e0…`. A sweep of **480 enumerated** §7.4 normalization variants (asset, source_key, url_or_empty, published_at_or_day, title_normalized, ensure_ascii, separators) reproduced the claimed digest **zero** times ⇒ not a normalization disagreement **within that enumerated space**. The sweep is **not exhaustive** over all possible functions, and the **generating process of the claimed digest is not established and was not investigated**. The same producer emitted a correct digest on 2026-12-06 (`01M95HPX…` MATCH) ⇒ non-deterministic producer, not a broken backend.
- **DATA_CONTRACT §7.4 unchanged.** `intel.ComputeEventID` cross-checked against an independent implementation of §7.4's pinned Python `json.dumps(sort_keys=True, separators=(',',':'), ensure_ascii=False)` form — identical digest.
- **Fix:** new offline verb `qtrs event-id --upstream <in> [--out <out>]` derives identity deterministically. No network/DB/spool/slot/session effect; refuses missing §7.4 identity inputs instead of inventing; refuses to overwrite `--out`; leaves the producer file intact as evidence. **No validation weakened** — `deliver` still verifies and still quarantines a mismatch.
- **Tests (executed, non-DB):** `go test ./cmd/qtrs/... ./internal/intel/... -count=1` → both packages **ok**; `go vet` clean. New pinned vector `fixtures/news/event_id_mismatch_run8c817e87.upstream.json` (`fa8fe5e6…`, byte-identical to the retained artefact) drives an end-to-end offline reproduction: before = `quarantined_local` / `event_id_mismatch`, after derivation = passes the real adapter with `report_id` unchanged. Negative test pins that the producer-authored digest is **still rejected**.
- **Not applied:** the workflow node correction (canonical-ID giver must call `event-id` before `deliver --dry-stage`). OpenBot's native gate refuses workflow edits outside a person-started turn; exact candidate text prepared for Owner application. Schedule OFF, no backend restart, no commit/push, no Phase 4, no E2E execution.

## QTRS-P3-PAUSE-P4-PLAN-001/r1 — formal Phase 3 pause record — 2026-12-07
**Phase 3: NOT_READY / PAUSED under Owner-authorized pause. Not accepted. Not closed.** Documentation-only task: no
source, schema, runtime, workflow, schedule or database change.

### Present state, read-only verified
- Schedule **OFF**; producer session `01M97V0RR8GWRYXQWZSJ4JGA64` **disarmed** at `2026-12-07T08:49:55.193883Z`,
  `last_occurrence_utc = null`; **no** `qtrs schedule` process (key-filtered state read only — no verb that prints
  secrets was used).
- Preserved: all source; applied workflow revision **66**; both binaries (`qtrs` `c2819a2b…`,
  `qtrs-eventid-r2-20261207` `a3e9cd04…`); the retained producer payload `fa8fe5e6…`; every prior receipt, the slot
  ledger, `logs/qtrs-exec.jsonl` and the verdict artefacts.

### Completed and proven
1. **Deterministic `event_id` derivation.** Root cause of the ingest failure proven from retained inputs: the graph
   let the LLM producer *author* the digest. Backend derivation conforms to DATA_CONTRACT §7.4 (contract unchanged,
   cross-checked against an independent implementation of its pinned form). Correction: offline verb
   `qtrs event-id`, which derives rather than trusts, refuses incomplete identity inputs and weakens no validation.
2. **Offline tests executed:** `go build`, `go vet` clean, `go test ./cmd/... ./internal/...` → all packages ok;
   139 PASS / 12 SKIP / 0 FAIL across `cmd/qtrs` + `internal/intel` + `internal/delivery` (skips: 9 DB/clearance,
   2 fixture-gate, 1 OS-lifecycle). Pinned regression vector reproduces the failure and its fix end to end through
   the real adapter.
3. **Side-by-side CLI installed** without overwriting the running binary or restarting the backend; verb parity
   proven against the previous binary.
4. **Workflow revision 66 applied** — exactly one node changed, 74 nodes / 78 edges unchanged, edge set identical,
   applied text byte-identical to the reviewed candidate.
5. **Discord delivery (valid reused evidence, but ATTESTED — not independently queried):** one real terminal message
   with a verified destination (`message_id` present, exact expected channel, `?wait=true` forced), semantic payload
   equality, one POST and no retry. **Evidence class:** these figures rest on **Developer-attested receipts,
   structurally corroborated by the transport contract** — the transport unconditionally appends `wait=true` and
   records `sent`/`http-ok` only on a non-empty message id **and** an exact `ExpectedChannelID` match, which makes
   the attested row state non-producible by a bodiless 204 or a mismatched channel. They were **not independently
   queried**: no DB access was authorized, no raw GET/dispatch transcript was retained, and the stored row was never
   observed by anyone but the Developer.
6. **Retry, terminal status and store idempotency: fully executed evidence** — tests ran against the real dispatcher
   and a real persisted row. This item needs no attestation caveat.

### Never proven — the open exit-gate item
**Real news ingested end to end has NOT been demonstrated.** The live Chief identity-provenance join, the C3
production drain (`mark-staged` → `begin-drain` → `deliver --replay` → `mark-done`), the `deliver --replay` ingest
write and `review-revision` have **never executed successfully in any run**. A native workflow run status of `done`
must not be read as an end-to-end PASS. Independent phase review PASS is likewise outstanding.

### Recorded separately: the 2026-12-07 timing incident and the stopped attempt
Distinct from the Phase 3 result and **not** evidence about the pipeline. Under an E2E card the Developer derived the
anchor `T` from its own tool clock after failing to obtain authoritative Owner message metadata, which the card had
forbidden; the authoritative Owner timestamp was `2026-12-07T08:35:36.438Z`, so the approved preflight deadline and
occurrence had already passed before the session was armed at `08:48:09.480639Z`. On the Chief Analyst's stop
directive the attempt was stopped in the approved order — disarm `08:49:55.193883Z`, then SIGTERM to the scheduler
PID at `08:50:00Z`, no surviving process. **Outcome: no occurrence fired, no handoff POST, no slot claim, no slot
ledger entry, no spool write, no DB write, no Discord request, no publication-approval click.** The card is treated
as expired unused; no rescheduling was proposed.

### Pending Owner decisions
Resuming Phase 3; the Phase 4 / roadmap / cloud proposal in `docs/PHASE4_MARKET_DATA_PROPOSAL.md`; and the
token-bearing artefact handling in `docs/TOKEN_ARTEFACT_HANDLING_PROPOSAL.md`. All three are **unapproved**.

## QTRS-P4-001/r1 — Phase 4 market-data implementation — 2026-12-08

Owner-authorized implementation round. Scope: Binance **USDⓈ-M BTCUSDT PERPETUAL** public market data
only. Design and contract: `docs/PHASE4_MARKET_DATA_DESIGN.md`. Neither accepted nor closed; independent
review outstanding.

### Implemented
- `internal/market` — identity and scope enforcement (`BTCUSDT`/`PERPETUAL` constants; Demo rejected as
  price history; a public client type with **no credential field at all**), exact decimal arithmetic
  (`Dec` on `math/big`, no `float64` on any price or quantity), UTC timeframes with **exclusive close**
  and one-time normalization of Binance's inclusive `open+interval-1ms`, complete-window-only
  aggregation with recorded gap reasons, bounded public REST client, atomic checkpoints, write-guarded
  store with append-only corrections, row/storage estimator, isolated configuration.
- `migrations/sql/0004_market_data.sql` — additive only; 0001–0003 untouched and their checksums pinned
  by a test. Trade and mark candles in **separate** tables; the mark table has **no volume column**;
  open-interest observations and aggregates are separate and carry an explicit unit; funding `settled` vs
  `estimated` distinct; watermarks, gaps and batch provenance; no `float`/`real`/`money` column anywhere.
- `cmd/qtrs-market` — separate binary importing only `market`, `storage` and `testdb`; verbs
  `probe-public`, `estimate`, `aggregate-file`, `neon-verify`, `migration-plan`, `version`.
- `configs/market_futures.yaml` — isolated; write pipeline **off**; cannot widen scope.

### Tests executed
`go vet ./internal/market/ ./cmd/qtrs-market/` clean; `go test ./internal/market/ -count=1 -v` →
**64 tests: 57 PASS / 0 FAIL / 7 SKIP**. The 7 skips are the DB integration tests, skipped by the existing
isolation guard with *"integration isolation incomplete: require DATABASE_URL, TEST_DATABASE_URL, and
QTRS_TEST_DB_APPROVED_IDENTITY"* — the clearance variable exists but is **empty**, so no approved
disposable identity is recorded. The guard was **not** weakened and no identity was self-derived.
Consequence: **migration 0004 has not been applied to any database and its SQL is unvalidated by
execution.** Cross-builds `CGO_ENABLED=0 GOOS=windows GOARCH=amd64|arm64` both OK; `cmd/qtrs` still
fails to cross-compile (`syscall.Flock` in `internal/delivery`) — pre-existing and out of scope.

### Measured public coverage (2026-12-08, 7 requests, weight 3, no credentials)
1m trade and 1m mark klines **available at −90 days**; open interest 5m **refused at −30 days**
(HTTP 400 code −1130) and **available at −25 days**; funding intervals **observed** 28 799–28 800 s with
no 8 h schedule assumed; public `REQUEST_WEIGHT` ceiling **2400/min** — the Demo's 6000/min must not be
reused as a production budget. Evidence: `artifacts/QTRS-P4-001/r1/public_availability.json`.

### Neon read-only verification
Direct non-pooler endpoint, TLS `verify-full`, bounded: the application's own `AfterConnect`
**`SET TIME ZONE 'UTC'` works** (`SHOW timezone` = `UTC`, inside and outside a `BEGIN READ ONLY`
transaction), while startup runtime parameters are silently ignored on this target and are therefore
treated as unreliable. `market_*` tables present: **0**. DDL, DML, migrations and `ensureTable` calls:
**0 each**. No persistent `ALTER ROLE`/`ALTER DATABASE`. Evidence:
`artifacts/QTRS-P4-001/r1/neon_set_utc_readonly.json`.

### Backfill estimate (arithmetic, not measured usage)
90 days: 129,600 trade + 129,600 mark = **259,200** 1m rows; persisted 5m/15m/1h/4h = **74,520**;
open interest 5m × 25 days = 7,200; **grand total 340,920** rows; storage band **100–197 MiB** under six
stated assumptions. Funding event count **unknown** until the schedule is observed. No monetary cost and
no Neon compute figure is asserted.

### Not done / not authorized
No Neon migration, no data write of any kind, no 90-day backfill, no new local development database, no
commit or push, no deletion, no dependency installation. No trading path exists; the Demo account's
`canTrade = false` remains an **unresolved execution prerequisite of unknown cause**, deliberately not
diagnosed. Phase 3 stays **NOT_READY / PAUSED** with the schedule **OFF**; no news, workflow, session,
binary, slot or token artefact was touched. `AGENTS.md` unchanged.

### Pending Owner decisions
1. Record the disposable-target clearance so the written DB tests can run and migration 0004 can be
   proved to apply. 2. Apply 0004 to Neon, **DDL only**. 3. Enable writes for one named target and run a
bounded first slice (proposed: 7 days of 1m trade candles) to measure real row size, index growth and
WAL. 4. Only then the full 90-day backfill. Also outstanding from before: resuming Phase 3, and the
token-artefact handling proposal.

## QTRS-P4-001/r2 — correction round after independent review round 1 — 2026-12-08

Review round 1 returned **FAIL against the r1 claim** (sound foundation, but no runtime collection,
persistence for one of four series, and zero executed database coverage) plus one false receipt
statement. One consolidated correction round; final Reviewer round 2 outstanding. Full detail:
`docs/PHASE4_MARKET_DATA_DESIGN.md` §13a.

### Fixed
- **D-1 runtime collection.** New `internal/market/collector.go` plus `qtrs-market backfill|sync|collect`
  consume every shipped configuration value end to end and echo the effective values. Two semantics
  corrected on the way: `max_requests_per_minute` is a **pace** (a run cap only when explicitly passed),
  and aggregation uses a carry-over buffer so a window spanning two fetch batches is produced once and
  only when complete.
- **D-2 all four series.** Writers and point-in-time readers for trade candles, mark candles, actual
  funding events, open-interest observations and derived open-interest aggregates, each committing in
  its own transaction. Mark candles still have no volume anywhere; mixed open-interest units are refused.
- **D-4 serialization.** Advisory lock per (series, stream), series row created inside the batch
  transaction, watermark read `FOR UPDATE`, conditional forward-only upsert. A concurrency test proves
  the watermark cannot move backwards and that no committed row is lost. A further defect found while
  testing is fixed: a forward jump is allowed only when recorded gaps fully cover the skipped span, so
  one recorded gap no longer freezes a stream and an unexplained hole is still refused.
- **D-5 guard.** The target class is derived from the pool the store actually holds, and the first write
  additionally requires `internal/testdb.AuthorizeConnected` (unmodified) on that pool. Negative tests
  for a mislabelled Neon pool, a dev pool, unknown/TLS/multi-host/socket targets, an empty clearance
  and a nil pool all execute **outside** the gated integration tests.
- **D-7 precision.** `FitsNumeric`/`SQLNumeric`/`SQLFundingRate` reject anything `NUMERIC(38,12)` or
  `NUMERIC(38,18)` would round or overflow, before SQL. 13-decimal quantities are refused, trailing
  zeros are insignificant, aggregate overflow errors instead of wrapping.
- **D-8 seam.** The base-URL override is unexported, test-only and loopback-only.
- **D-9 timing.** One `correctionInstant` per transaction (database clock, never before the causing
  observation) shared by the superseded row and the correction entry; the r1 probe timestamp is
  corrected to `2026-12-08T07:12:38.851804Z`.
- **Receipt provenance corrected.** The repository **is** a git repository. Observed `HEAD`
  `6c2cda660cf3b0d134c04d482df2333ac5c82907` before and after this round, `origin/main` equal
  (`rev-list --left-right --count` = `0 0`); the commit of 04:50:48Z predates the Phase 4 files. I ran no
  `git commit` and no `git push`. The r1 statement "not a git repository" was wrong; the original
  receipt is preserved unchanged and superseded by a versioned correction.

### Executed (r2)
`gofmt -l` clean; `go vet ./internal/market/ ./cmd/qtrs-market/` clean;
`go test ./internal/market/ -count=1 -p 1 -v` → **91 PASS / 0 FAIL / 0 SKIP** (99 with subtests),
including the **nine DB integration tests**; a second consecutive run is also green, proving per-run
fixture isolation and idempotent re-application. Windows cross-builds `CGO_ENABLED=0` amd64 and arm64
both OK; native Windows still **untested**. One bounded real-network dry run exercised all four streams
in 4 requests with writes off, and a guard-refusal run proved a local dev target is refused with 0
requests issued.

### Integration target (created under explicit Owner authorization)
New isolated local target only, nothing existing reset, reused or deleted: database
`qtrs_p4_test_disposable_r2` (from `template0`) and role `qtrs_p4_test_runner_r2`
(`LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT`) on `127.0.0.1:5433`, with a provisioner-owned
`qtrs_isolation.disposable_marker` (`qtrs-disposable-v1`) the runner can only `SELECT`. Password from
`crypto/rand`; only a locally computed SCRAM-SHA-256 verifier was sent to the server, so the plaintext
is in no log, argv or artefact. The DSN is stored `0600` inside a `0700` directory outside the
repository and the receipt records the path only. On that target all four migrations are applied
(`0001`–`0003` unmodified plus `0004`), with 10 `market_*` tables, 23 indexes and 0 inexact numeric
columns. Verified untouched: `qtrs_dev` and `qtrs_test` hold 0 `market_*` tables, the older
`qtrs_test_disposable` is unchanged, and Neon received no DDL and no write.

### Known limitation carried forward (pre-existing, out of scope)
`go build ./...` and `go vet ./...` still fail on stray `.go` copies inside the retained Phase 3
evidence freeze (`artifacts/QTRS-P3-001/r1/evidence-freeze-…/before_copies`), so the project's own
`./...` CI cannot run. No Phase 3 artefact was modified, renamed or deleted; Phase 4 verification uses
target-scoped commands. Repairing it is an Owner decision because the files are evidence.

## QTRS-P4-001 — Owner acceptance of the REST subset + Neon schema migration — 2026-12-08

Documentation plus one approved migration. **No source, SQL, configuration or guard change**, and no
test re-run: the r2 code and its manifest are frozen and previously passing results are reused.

### Acceptance recorded, precisely
The Owner accepted **only the reviewed CONDITIONAL_PASS REST foundation subset**. **Phase 4 is not
accepted and not closed.** Phase 3 stays **NOT_READY / PAUSED** and **M2 stays incomplete**. Archive
ingest is **PAUSED**; the closed-candle WebSocket is **DEFERRED but a mandatory gate before Automated
Demo Trading** — not optional, not deleted from the plan. Both are entered in
`docs/DEFERRED_FINDINGS.md` (P4-DEF-001, P4-DEF-002), together with the pre-existing `./...` CI block
(P4-DEF-003). Proposed criteria for eventually closing Phase 4 are recorded in `docs/QTRS_ROADMAP.md`
as **proposals pending Owner decision**; they authorize, schedule and activate nothing.

### Neon migration — executed, verified, then stopped
`0004_market_data.sql` (SHA-256 `fc6c4803…75bdf0`) applied to the Owner's **direct** Neon endpoint under
TLS verify-full, with the hash verified before reading and again immediately before execution, and with
`0001`–`0003` confirmed already applied with matching checksums (none re-applied, no `ensureTable`
bootstrap). A session advisory lock in its own namespace was taken **before** the precheck. One explicit
transaction carried 25 statements plus the single `schema_migrations` row and committed in 0.97 s.

Post-commit, read-only: **10** `market_*` tables, **23** indexes, **81** CHECKs, **6** FKs, **10** PKs,
**19** `NUMERIC(38,12)`, **1** `NUMERIC(38,18)`, **45** `TIMESTAMPTZ`, **0** inexact numerics, **0**
plain `TIMESTAMP`, **0** volume-shaped columns on the mark table, **0 rows in every market table** and
**no `market_series` insert**. `schema_migrations` went 3 → 4 with every prior row byte-identical.
Pre-existing tables: same set, bounded row counts unchanged (limit 200,000 per table), no row payload
read. A re-run correctly detected the approved checksum and performed a **NO-OP**.

Mutation accounting (counted, not assumed): 1 DDL transaction, 1 commit, 1 rollback (the read-only
preflight), 1 `schema_migrations` row, 0 other DML, 0 DROP/ALTER of pre-existing objects, 0 persistent
role or database settings, 0 market data rows, 0 old migrations applied, 0 `ensureTable` calls, 0
collector runs. Server: PostgreSQL 18.7, session timezone UTC via the application `SET`.

**Deliberately stopped before data writes.** `writes_enabled` is still `false`, the guard still refuses
Neon regardless, and the collector was never started.

### One-day backfill — proposal only
`docs/PHASE4_BACKFILL_1DAY_PLAN.md`: one complete UTC day, arithmetic verified independently as
1,440 trade 1m + 1,440 mark 1m + ≤288 OI 5m + 828 persisted aggregates = **3,996** logical rows plus an
**unknown** funding count (taken from actual API events, never assumed), ≈6 venue requests, gap/dedupe
and resume procedures, and before/after size metrics. **Nothing downloaded, nothing written**, and the
90-day storage band stays arithmetic until such a slice is approved and measured.

## QTRS-P4-001/BOUNDED-RUNNER/r1 — bounded guard + fixed-window runner — 2026-12-08

Authorized subtask inside Phase 4 (not a new phase). Development and isolated local DB tests only:
**no Neon connection, no Neon write, no market backfill, no trading**. Independent review of this new
scope is outstanding; nothing here is a Phase 4 PASS or a data-writes-ready statement.

### Added
- `internal/market/window.go` — `FixedWindow`: an explicit UTC `[from, to)` that must be aligned,
  completely elapsed and at most one UTC day, with containment checks for records, bars, gaps and
  checkpoints.
- `internal/market/endpoint_weights.go` — per-endpoint maximum limits and weight tiers, every row
  marked **unverified** and therefore pre-charged at its worst case; open interest keeps its own
  smaller maximum so it can never inherit the kline batch limit.
- `internal/market/budget.go` — a ledger that counts logical calls, HTTP attempts, retries and
  pre-charged weight separately, enforces row/revision/metadata/query/batch/time ceilings before any
  work, treats a zero ceiling as invalid, honours `Retry-After` in full or stops, and refuses an
  ambiguous continuation instead of resetting caps.
- `internal/market/permit.go` — `ExecutionPermit`, the only thing that can authorize a bounded Neon
  write; it binds target fingerprint, window, configuration hash, applied-migration checksum, budgets,
  streams and manual invocation. It cannot be expressed in configuration.
- `internal/market/store_bounded.go` — the `neon_bounded_permit` class, its database-side proof
  (connected identity, approved migration checksum, complete market schema, exclusive session advisory
  lock in its own namespace), per-transaction binding to the permit, gap-only persistence, gap
  resolution, and a vetted-class error sanitizer that never echoes `err.Error()`.
- `internal/market/runner.go` — the bounded runner for all four series over the fixed window, with
  structured availability instead of silent empty batches.
- `cmd/qtrs-market bounded-backfill` (`-mode plan|execute|replay`) and
  `configs/market_backfill_1day.example.yaml` (writes OFF, no DSN, no chosen day).

### Changed
- `public_client.go`: attempt/weight/retry hooks at the HTTP Do attempt, endpoint limit validation, and
  a `Retry-After` that is no longer shortened by the local backoff cap.
- `store.go`: permit-aware classification (default deny unchanged), replay batches that never move a
  watermark, and per-transaction permit binding.
- `collector.go`: `BatchSink` now requires explicit gap-only and gap-resolution methods.

### Executed
`gofmt` clean, `go vet ./internal/market/ ./cmd/qtrs-market/` clean, Windows cross-builds amd64 and
arm64 OK (**native Windows still untested**), and
`go test ./internal/market/ -count=1 -p 1 -v` → **136 run: 128 top-level PASS + 8 subtests, 0 FAIL,
0 SKIP**, including DB integration tests on the approved disposable target only. Local target after the
run: all fixture rows removed by the per-run cleanup, the 6 pre-existing `market_series` identity rows
preserved, 4 migrations applied, 0 watermark rows. The project-wide `./...` build remains blocked by
the retained Phase 3 evidence (P4-DEF-003), unchanged and out of scope.

### Disposition of the review findings
NMD-01 implemented (permit-bound class, default deny preserved, `internal/testdb` untouched);
NMD-02 implemented (fixed window, per-endpoint limits, enforced ceilings, replay, continuation rules);
NMD-03 corrected in docs and in code (**4,410** logical rows, **10** series identities, audit rows
counted separately); NMD-04 implemented (sourced-but-unverified weight table, conservative pre-charge,
attempt/retry counting, `Retry-After` honoured or stop, no 0.25 % claim); NMD-05 and NMD-06 addressed
in the new code paths (deferred release instead of an exit path, vetted error classes); NMD-07
implemented (gap-only batches, refusal gaps, gap resolution, funding absence explicitly not a gap).

## QTRS-P4-001/BOUNDED-RUNNER/r2 — consolidated correction after review round 1 FAIL — 2026-12-09

Independent review of the bounded-runner scope returned **FAIL** with 7 HIGH and 2 MEDIUM findings
(BR-01 … BR-09): ten independent property probes failed, two of them against the authorized local
disposable database. This is the one authorized consolidated correction round. Development and local
tests only: **no Neon connection, no Neon write, no DDL, no migration rerun, no public or Demo request,
no real backfill, no real permit**. Final targeted review is outstanding; this is not a Phase 4 PASS and
not a data-writes-ready statement.

### Fixed
- **BR-01 durable, fail-closed accounting.** New `internal/market/journal.go`: an owner-only journal
  whose path is derived from the run identity, created with `O_EXCL`, updated by fsync + atomic rename
  with every error checked, single-writer via a portable lock file. Usage is persisted **before** the
  work it pays for; corrupt, foreign, stale and negative records are refused; cumulative elapsed time
  is restored so a restart gets no fresh wall clock; a record with work in flight is crash-suspect and
  **fails closed** (crash resume is explicitly unsupported); a cleanly closed run cannot execute again.
  `-usage-out` is optional and non-authoritative.
- **BR-02 atomic ceilings.** Reservations now hold capacity in flight, so overlapping reservations
  cannot spend the same allowance. The **actual** effect is re-checked inside the writing transaction
  before commit, so a correction against a zero revision ceiling rolls the batch back. Statements are
  counted as issued (including BEGIN/COMMIT) by a counting transaction wrapper rather than by a
  formula, and a rollback refunds nothing it spent. Identity, watermark, audit, gap and
  gap-resolution rows are all budgeted.
- **BR-03 exact permit binding.** One read of the configuration is both parsed and hashed. Batch ids
  carry a structured run field compared exactly (no prefix match). `ReplayAllowed`,
  `PersistAggregates`, the stream set and the exact budget fingerprint are consulted, and every row,
  event, observation, aggregate, gap and gap-resolution payload is validated against the approved
  window inside the write path.
- **BR-04 prevalidation and live session.** Static permit/config/window/target and TLS checks run
  **before dialing**: direct Neon only, certificate verification on with the hostname pinned to the
  approved host, no fallback, exact case-sensitive database and role. `OpenBoundedPool` applies the
  connect and statement deadlines before the first operation. Every bounded write runs on the proven
  locked connection and re-verifies that it still holds the exclusive key. The migration proof now
  checks the applied checksum **and** the live schema shape.
- **BR-05 weight per attempt.** Weight is reserved at every HTTP attempt, including retries, failed
  attempts and preflight/replay traffic; a retry is refused when the remaining weight cannot pay for
  it. The unverified table is labelled a conservative model, not a measured cost.
- **BR-06 collector regression.** The existing backfill/sync/collect path now clamps the open-interest
  request to the endpoint maximum instead of forwarding the shared kline `batch_limit`, with a
  regression that drives the **real** `PublicClient` over loopback.
- **BR-07 scoped gap resolution.** Resolution is bound to stream, series kind and timeframe and
  requires the supporting stored row, runs inside the repairing transaction under its budget, and
  surfaces errors. A trade/1m arrival can no longer resolve an open-interest/5m gap; successful
  open-interest ingest resolves its own gaps; no gap row is ever deleted.
- **BR-08 arithmetic and wording.** The planner now computes 6 nominal first-pass requests, 42 model
  weight and up to 12 watermark rows (10 candle-series + funding + open-interest anchors) from the
  configured limits. Execution completion is separated from coverage completion; a full funding page is
  reported as possibly truncated with completeness UNKNOWN; the write-enabled configuration hash is
  explicitly not the example's hash.
- **BR-09 end-to-end sanitization.** `SafeErrorMessage` renders every report and CLI message as a
  vetted class, SQLSTATE or package sentinel, with typed detection preserved for `errors.Is`. Store
  write paths wrap driver errors through the sanitizer.

### Executed
`gofmt` clean; `go vet ./internal/market/ ./cmd/qtrs-market/` clean; Windows cross-builds amd64 and
arm64 OK (**native Windows still untested**); `go test ./internal/market/ -count=1 -p 1 -v` →
**159 run: 151 top-level PASS + 8 subtests, 0 FAIL, 0 SKIP**. That includes the **ten adopted Reviewer
property probes** (`reviewer_adopted_test.go`, provenance recorded in the file) which all failed against
r1 and now pass with their original assertions, plus new journal/crash-point, atomic-budget,
lock-ownership and integrated-sanitization tests. Local target after the run: every market table **0
rows**, the **6** pre-existing `market_series` identities and **4** `schema_migrations` untouched, no
`TRUNCATE`, no `DROP`, no deletion of prior rows.

## QTRS-P4-001/BOUNDED-RUNNER/r3 — correction after the FINAL review returned FAIL — 2026-12-11

The final targeted review (round 2/2) found the ten original properties passing but **seven additional
properties failing**, and — decisively — that the delivered CLI was still the pre-correction binary:
its hash was identical to r1's. **That was my error:** the r2 patch to `cmd/qtrs-market/main.go`
silently failed to apply, and I recorded the file as modified without verifying the hash had changed.
The Owner authorized one further correction cycle ("ทำต่อได้เลย"). Baseline recorded, not attributed:
working tree clean at `HEAD 838e0ed667cc3a4a6858587db5582573ac2a9b6f` (previous review saw
`6c2cda66`); intervening commits are not mine to explain.

### Fixed in r3
- **BR-04 — the integration that was missing.** `cmd/qtrs-market` now really wires the lifecycle:
  `-journal-dir` exists and is required for execute/replay; one immutable config read supplies both the
  parsed configuration and its hash (`LoadFuturesConfigBytes`); the permit, window, configuration hash,
  expiry and target are validated **before any dial** (`permit.Authorize` + `PrevalidateBoundedTarget`);
  `OpenBoundedPool` applies connect/statement bounds before the first operation and re-checks the
  permit and budget fingerprint; the authoritative ledger is attached to the Store (`SetLedger`); and
  `runner.Finish` plus `ReleaseBounded` run from a `defer` on every path. Connected database and role
  are compared **exactly**. Five new tests drive the **actual compiled binary**.
- **BR-01 — lifecycle and durability.** One approval now covers one execute plus **one** approved
  replay sharing the same run, window, journal and cumulative allowance; a repeat execute or a second
  replay is refused. Journal settlement, close and **directory-fsync** failures are propagated and
  **latched**: such a run cannot report `COMPLETED`, and the report exposes
  `journal_durability_failed` and `journal_in_flight`. Crash ambiguity still fails closed, nothing is
  auto-resumed, and no journal or partial data is deleted — recovery is a disclosed manual gate.
- **BR-02 — ceilings that actually bind.** `CheckActual` now **reserves** the growth it observes until
  commit, so two reservations cannot both grow into the same allowance. Every statement is charged
  **before it is issued** and refused when the allowance is spent, including the authorization proof,
  the lock-ownership check, BEGIN and COMMIT; cleanup statements are never refused but are recorded,
  with any overspend disclosed. Standalone gap resolution reserves its **metadata rows**, and
  correction audit rows are counted in the metadata effect.
- **BR-03 — complete binding.** Derived payloads (open-interest aggregates travelling on a native
  anchor) are checked against `PersistAggregates` **independently** of the batch header; a batch
  reservation must belong to the **active** ledger, which may not be nil; and the configured streams
  and aggregate choice are reconciled with the manifest before any work.
- **BR-08 — feasibility and completeness.** A full funding page no longer has its `Complete=false`
  overwritten. The planner reports `max_planned_batch_rows` (**1,003** at kline limit 1000), and the
  proposed ceilings were corrected to fit it (`max_batch_rows` 3,200, `metadata_rows` 6,000,
  `queries` 60,000). Plan revision 4 records this.
- **BR-09 — sanitization at the real boundary.** `main` prints only vetted classes; flag-parse failures
  are reported as a class and never echo the offending value; a new `SafeError` type carries
  already-vetted text through the boundary. A compiled-CLI test feeds a canary and asserts it never
  appears.
- **Test provenance (review §2).** The common test opener no longer calls `Migrator.Up`; it asserts the
  applied `0004` version and checksum **read-only**, and the former idempotency test is now a read-only
  structural assertion (0004's idempotency stays evidenced by its own migration receipt).

### Executed
`gofmt` clean; `go vet ./internal/market/ ./cmd/qtrs-market/` clean; Windows cross-builds amd64 and
arm64 OK (**native Windows still untested**);
`go test ./internal/market/ ./cmd/qtrs-market/ -count=1 -p 1 -v` → **171 run: 163 top-level PASS +
8 subtests, 0 FAIL, 0 SKIP**, including all **ten** original probes, all **seven** additional probes
(adopted verbatim with provenance) and **five compiled-CLI integration tests**. Local target after the
run: every market table **0 rows**, the **6** pre-existing identities and **4** migrations untouched,
with **no migration executed by the suite**.

## QTRS-P4-001 / SIMPLE-REST / r1 — Simple REST Backfill CLI (REPLACEMENT)

Owner-approved **replacement**, not a repair of the bounded runner. The Owner cancelled the
persistent approval ledger, the custom permit file, the cross-run budget, the complex journal and the
replay authorization. The bounded runner's **review findings remain open and historical — nothing in
them is fixed or passing**. Its exact source, configuration and tests were frozen byte for byte in a
non-repository Developer archive (manifest SHA-256 recorded in the r1 report) before the entrypoint
changed, and nothing was deleted or reset.

- **Retired fail-closed.** `bounded-backfill -mode execute|replay` refuses **before** any
  configuration read, secret read, network call or database connection, with **no force or legacy
  flag**; `-mode plan` stays (offline arithmetic only). Old tests that asserted the cancelled
  properties are marked **NOT_APPLICABLE** in place, keeping their bytes and provenance, and the
  applicable target, window, transaction, secret, limit and gap regressions are retained.
- **New command `simple-backfill`.** One explicit UTC window `[-from,-to)`; the default is an
  **OFFLINE PLAN** with no database, no network and no secret read. `-execute` is **operator intent,
  not Owner approval** — the operational DataWrites gate stays outside the CLI. No permit file, no
  journal, no persisted run budget, no new service and no DDL.
- **Proven single connection.** One hashed configuration buffer (provenance, not authority); whole
  invocation, window and positive caps validated, plus an **exact** static host/port/database/role
  allowlist and Neon direct-endpoint TLS `verify-full`, all **before any dial**; whole-run context
  started before the dial; exact connected identity comparison, `SET SESSION TIME ZONE 'UTC'` with a
  `SHOW` assertion; **read-only** `0004` version/hash validation (no `Up`, no `ensureTable`); one
  cooperating-writer advisory lock with **every** transaction on that same connection; `SET LOCAL
  statement_timeout` inside each transaction; cleanup on a **separate short context** with success
  reported only after its results; a lost COMMIT acknowledgement classified **UNKNOWN** with partial
  data retained and no blind retry.
- **One row cap.** `max_data_rows_per_run` counts each new market record **once** across all four
  streams and derived aggregates **plus** correction revisions (disjoint from inserts, duplicates 0, a
  correction is one row). The effect is decided **inside the transaction before COMMIT**; exceeding it
  rolls back the **entire** current batch including its metadata, checkpoint and gap resolutions, while
  earlier commits remain. Metadata is reported **separately** and claims no hard cap. Limits are
  per-run and in memory: no cross-run quota, no byte/WAL/compute quota.
- **Honest coverage.** Funding has no expected count and its absence is **not** a gap; refused
  open-interest history is an explained gap on the **true** open-interest series, never on the trade 1m
  anchor; gap rows are resolved, never deleted; `checkpoint = max(existing, verified)`.
  **Execution success ≠ complete source coverage.**
- **Docs.** `docs/PHASE4_SIMPLE_REST_BACKFILL.md` states the new contract, the approved cancellations,
  the limit units, the partial/unknown rules, the manual-approval assumption and the one-day figures
  (**4,410** logical upper bound, actual funding and metadata separate, **10** identities, up to **12**
  watermarks). No real date, permit or Neon write configuration exists. `AGENTS.md` and the roadmap are
  unchanged.

### Executed
`gofmt` clean; `go vet ./internal/market/ ./cmd/qtrs-market/` clean; cross-builds OK for
darwin/linux/windows on amd64 and arm64 (**native Windows run still UNAVAILABLE**).
`go test ./internal/market/ -count=1 -v` → **232 run: 183 top-level PASS + 49 subtests, 0 FAIL,
0 SKIP**. `go test ./cmd/qtrs-market/ -count=1 -v` → **22 run: 12 top-level PASS + 10 subtests,
0 FAIL, 0 SKIP**, including a **built-CLI local execute and normal rerun** against the approved
disposable target with a **loopback** venue stub (no public, Demo or Neon network). Local target
before and after the runs: every market table **0 rows**, the **6** pre-existing identities and **4**
migrations intact, with no migration executed by the suite.

## QTRS-P4-001 / SIMPLE-REST / r2 — consolidated correction round (2026-12-11)

One correction round under the **same** simple contract. Nothing governance-shaped was restored:
there is still **no permit, no ledger, no journal, no cross-run quota and no replay authorization**,
and the architecture is unchanged. The independent review's nine findings (SRT-01…09) were each
fixed at the level they were raised, and the Reviewer's independent probes were adopted into the
project with provenance and without weakening their assertions.

### Changed
- **One allowlisted dial target (SRT-01).** Multi-host DSNs (keyword `host`/`hostaddr`/`port` lists
  and multi-host URLs) are refused **before any dial**; the effective parsed configuration is
  re-checked for fallback targets and exact identity, and again at connect time, which also refuses
  `InsecureSkipVerify`. The proven fact is reported as `single_dial_target_no_fallback`.
- **Write-boundary validation (SRT-02).** New `internal/market/simple_write.go` validates every
  record — trade, mark, funding, open-interest, derived aggregate — plus the batch audit window and
  the checkpoint, immediately before any insert. Pages are sorted and de-duplicated by canonical
  unique keys first, so coverage, aggregation and progress see one row per window; out-of-window
  source rows are **discarded and counted** in a new `source_admission` report block, never
  persisted, and the recorded window is never widened. Progress advances only across the unbroken
  run of windows actually obtained.
- **Period-level gaps (SRT-03).** A refused or absent open-interest span now records **one gap row
  per period** instead of one row spanning the page, so a 1-of-48 repair resolves one period and
  leaves 47 honestly unresolved. Gap rows are never deleted, and repairs are still proven from the
  stream's own table.
- **Corrections for funding and open interest (SRT-04).** Stored rows are compared **by value**:
  identical is a NO-OP, changed becomes an append-only revision on the approved schema's existing
  `revision`/`superseded_at_utc` columns — no migration, and `0004` untouched. Derived
  open-interest aggregates have no revision column, so a changed derived value fails closed with
  `SOURCE_CHANGED_UNSUPPORTED`; the stored value is left intact and nothing is called a duplicate.
  The absence of a funding/open-interest correction-audit table is disclosed, not hidden.
- **Bounds that cannot become unlimited (SRT-05).** A sub-millisecond statement timeout is rounded
  **up** to 1 ms before the server `SET` (never 0 = unlimited), and every operation — session proof
  reads, `SET`, `SHOW`, schema check, lock wait, `BEGIN`, `COMMIT`, and each `Exec`/`Query` including
  row iteration and `Scan` — carries its own client deadline. `SET LOCAL` is an additional defence;
  cleanup keeps its own short contexts. No query quota was introduced.
- **Spacing at one common pre-request boundary (SRT-06).** Minimum spacing moved into the single
  pre-`Do` hook, so first calls, retries and stream transitions all honour it; the outer per-page
  sleeps are gone, the wait is only what is still missing, nothing waits before the first request,
  and the wait is cancelable. The attempt cap is charged first and `Retry-After` is still waited in
  full or refused.
- **Conservative commit classification (SRT-07).** `isLostAckError` now classifies by error **type**
  (`errors.Is`/`errors.As` over `io.EOF`, `io.ErrUnexpectedEOF`, `net.ErrClosed`, `ECONNRESET`,
  `EPIPE`, `net.Error`, `*net.OpError`, context deadline and cancellation) and treats only an
  explicit `*pgconn.PgError` as a proven failure. The message-substring allowlist is gone. Nothing
  is retried blindly.
- **Invocation validated before any dial (SRT-08).** `-venue-base` is validated with the rest of the
  invocation, including in the offline plan, so a refused run makes zero connections and proves zero
  sessions. The retired bounded `execute`/`replay` verbs now render a fixed vetted error class and
  never echo the supplied mode string.
- **Test safety overlay adopted (SRT-09).** The original `internal/testdb` isolation guard and its
  advisory marker now also apply in the CLI helpers, which additionally pre-check that every market
  table is empty, snapshot the six retained identity IDs and assert the applied `0004` checksum.
  The real DSN is delivered to the compiled binary through an **anonymous pipe** (`/dev/fd/3`), never
  copied into a temporary file and never in argv. Cleanup is restricted to this run's own rows and
  own identity IDs inside its own window: the unbounded `simple-oi-unavailable-%` delete and the
  historical `created_at` cutoff are gone, and the CLI fixture window moved to a long-past day.

### Executed
`gofmt` clean; `go vet ./internal/market/ ./cmd/qtrs-market/` clean; cross-builds OK for
darwin/linux/windows on amd64 and arm64 (**native Windows run still UNAVAILABLE**).
`go test ./internal/market/ -count=1 -v` → **266 run: 208 top-level PASS + 58 subtests, 0 FAIL,
0 SKIP**. `go test ./cmd/qtrs-market/ -count=1 -v` → **25 run: 15 top-level PASS + 10 subtests,
0 FAIL, 0 SKIP**, including the **built-CLI local execute (736 rows) and normal rerun** (0 new,
duplicates > 0) against the approved disposable target with a **loopback** venue stub. Local target
after the runs: every market table **0 rows**, **6** identities and **4** migrations intact, no
migration executed. The offline one-day plan is unchanged (**4,410** logical upper bound, 10
identities, up to 12 watermarks, funding UNKNOWN).

## QTRS-DEMO-MVP-001 / r1 — Accelerated Demo MVP (2026-12-11)

**DEVELOPMENT-APPROVED, NOT ACTIVATED.** Not an acceptance and not a phase pass: Phase 4 stays open,
Phase 3 stays NOT_READY / PAUSED, M2 remains incomplete. No profit claim is made or implied.

### `canTrade = false` — RESOLVED, root cause PROVEN
`/fapi/v3/account` does **not** carry `canTrade`, `canDeposit` or `canWithdraw` at all, and a JSON
decoder turns an absent boolean into `false`. On the **same** host with the **same** credentials,
`/fapi/v2/account` reports `canTrade=true`. The Demo account **is** trade-capable. Six competing
explanations were ruled out by observation (withheld permission, credential rejection, wrong plane,
clock/`recvWindow`, venue-side restriction, unfunded account). **No Owner action and no venue-side
change is required**; the fix is in code — `internal/demo` records which capability keys a payload
actually carried and the risk gate treats an **absent** flag as UNKNOWN, failing closed by policy.
Twelve read-only GET requests; no order, test order, cancellation or settings mutation; credentials
in memory only. Evidence: `artifacts/QTRS-DEMO-MVP-001/r1/demo_diagnosis.json`.

### Built
`internal/demo` (read-only client with a fixed host, path allowlist, redirect refusal, signing,
bounded bodies; plus the diagnosis). `internal/mvp` (fail-closed runtime policy; bounded
closed-candle snapshot with explicit readiness; dependency-free RFC 6455 client with REST
reconciliation and bounded reconnect; strict structured LONG/SHORT/NO_TRADE and HOLD/CLOSE contracts
with a proposer-and-checker policy and **refusing** production adapters; a single-slot risk model
with submission-time re-checks; an execution engine ordered durable intent → send → reconcile →
confirm protection for the **actual** filled quantity → manage → bounded exit; an Owner-scoped
control surface; recording ports with an in-memory implementation; a deterministic offline venue).
`cmd/qtrs-demo` (`diagnose`, `config`, `simulate`, `version`). `configs/demo_mvp.example.yaml`
ships safe — `trading_enabled: false`, `ai.providers_enabled: false`, every number a placeholder.
`migrations/drafts/0005_demo_mvp_draft.sql` is an additive draft, deliberately **outside**
`migrations/sql/` because the migrator applies everything in that directory.

### Executed
`gofmt` clean; `go vet ./internal/mvp/ ./internal/demo/ ./cmd/qtrs-demo/` clean; cross-builds OK for
darwin/linux/windows on amd64 and arm64 (**native Windows run still UNAVAILABLE**).
`go test ./internal/mvp/` → **104 top-level PASS + 128 subtests, 0 FAIL, 0 SKIP**.
`go test ./internal/demo/` → **33 PASS, 0 FAIL, 0 SKIP**.
`go test ./cmd/qtrs-demo/` → **8 top-level PASS + 2 subtests, 0 FAIL, 0 SKIP** (compiled-binary E2E,
LONG and SHORT entry → HOLD → CLOSE, deterministic for a fixed instant).
Reused unchanged as a regression check: `internal/market` 208+58, `cmd/qtrs-market` 15+10,
`internal/storage` 5 — all PASS, 0 FAIL, 0 SKIP. The authorized local disposable instance after
every run: **4 migrations, 6 market identities, 0 `demo_*` tables** — the r2 baseline, unchanged.

### Not done, by scope
No real Demo order, test order, cancellation or protection placement; no permission, leverage,
margin or position-mode change; no Neon migration and no Neon write; no real backfill; no paid AI
call; no live trading; no Phase-3, schedule or workflow change; no new dependency; no commit or
push; `AGENTS.md` untouched. The `0005` draft was **not applied** anywhere — only its syntax was
validated inside a rolled-back transaction, leaving no object behind.

### Open for the Owner
`artifacts/QTRS-DEMO-MVP-001/r1/ACTIVATION_PROPOSAL.md` — one decision package: the numeric risk,
budget and session values; the Discord owner and channel ids; a named recording target, schema and
write authorization; and separate authorizations for real Demo orders and for paid model calls.

## QTRS-DEMO-MVP-001 / r2 — 2026-12-12

Development correction delivered for final independent review. The r1 review remains FAIL. No review or phase pass is claimed. Phase 4 remains open, Phase 3 and archive work paused. The failed backfill remains outside the MVP path.

The compiled CLI exercises the serialized runtime with fixtures. Demo, market, provider, Discord and pgx adapters are implemented separately from external activation. The r1 claim of universal order capability is withdrawn. The recorded v3 omission and v2 positive flag only establish the decoder behavior and the reported value at that time.

Targeted race-enabled tests passed 250 top-level and 137 subtests including four rollback-only database cases. Windows amd64/arm64 cross-builds passed. External behavior and native Windows remain unverified. No external trading or deployment approval. See the frozen report and single proposal under `artifacts/QTRS-DEMO-MVP-001/r2/`.

## QTRS-DEMO-MVP-001 / r3 — integrated runtime remediation — 2026-12-12

The r2 final independent review is FAIL with five HIGH (R2-A to R2-E) and two MEDIUM (R2-F, R2-G) findings. AGENTS v1.5 was applied first. r3 adds the disabled-by-default `qtrs-demo serve` listener, an own-transaction intent commit, read-completeness gating, a cross-cycle terminal latch with restart recovery of unknown operations, prompt and queued Discord commands, a client-TLS and UTC target check and corrected order-quota arithmetic. No review or phase pass is claimed. Phase 4 remains open, Phase 3 and archive work paused.

Full `go test ./cmd/... ./internal/...`, race runs of `internal/mvp` and `cmd/qtrs-demo`, seven rollback-only isolated database tests and Windows amd64/arm64 cross-builds passed. Positive commit and crash durability is PENDING_AUTHORIZATION. External behavior and native Windows remain unverified. See `artifacts/QTRS-DEMO-MVP-001/r3/`.

## QTRS-DEMO-MVP-001 / r4 — runtime and order-lifecycle remediation — 2026-12-12

The r3 independent code review is FAIL with six HIGH findings (R3-01 to R3-06); activation is NOT_READY. r4 fixes them as one package. Shutdown now ends with a bounded exchange-proven safety pass. Conditional orders use the algo endpoint end to end. Lookups validate identity and status. A definitively refused cancel is latched until the order changes. Known-family absence releases the exit guard. The loopback `serve` runs the real production composition. The r3 probes were adopted unchanged. No review or phase pass is claimed. Phase 4 stays open; Phase 3 and archive work stay paused.

Affected package tests, race runs of `internal/mvp`, `internal/demo` and `cmd/qtrs-demo`, eleven integrated lifecycle regressions over the composed assembly, ten rollback-only isolated database tests and Windows amd64/arm64 cross-builds of the Demo path passed. One pre-existing market spacing probe is timing-flaky (also on pre-r4 code). Positive commit and crash durability is PENDING_AUTHORIZATION. External behavior and native Windows remain unverified. See `artifacts/QTRS-DEMO-MVP-001/r4/`.

## QTRS-DEMO-MVP-001 / r5 — service admission and lookup evidence — 2026-12-12

The r4 independent code review is FAIL: R4-01 HIGH (entries were admitted during the service shutdown grace) and R4-02 MEDIUM (lookup quantities were format-checked only). Activation is NOT_READY. r5 fixes both as one package. A service admission barrier closes at the first shutdown signal, separately from loop cancellation and from the bounded safety completion. Lookups now check the relation between original quantity, executed quantity and status in exact decimals. The r4 Reviewer probes were adopted unchanged and pass. No review or phase pass is claimed. Phase 4 stays open; Phase 3 and archive work stay paused.

Affected package tests, race runs of `internal/mvp`, `internal/demo` and `cmd/qtrs-demo`, six new service-level regressions through the composed assembly, eleven rollback-only isolated database tests and Windows amd64/arm64 builds of the Demo path passed. The market spacing flake and the whole-tree Windows `internal/delivery` build remain known limitations. Positive commit and crash durability is PENDING_AUTHORIZATION. External behavior and native Windows remain unverified. See `artifacts/QTRS-DEMO-MVP-001/r5/`.

## QTRS-DEMO-MVP-001 / r6 — admission barrier before blocking shutdown work — 2026-12-12

The r5 independent code review is FAIL with one HIGH, R5-01: the shutdown branch of `RunService` called the logger before closing entry admission, so a blocked synchronous logger left entry open after shutdown was observed. R4-02 is resolved. r6 changes only `internal/mvp/service.go`. Admission now closes through one idempotent close, called by a context watcher, by the listener and loop goroutines before they report, and first in each shutdown branch. Drain, cause errors, bounded safety completion and the unresolved-exposure error are unchanged. The r5 Reviewer probes were adopted unchanged and pass. New ordering tests show that the barrier is already closed at every blocking shutdown callback, for all three causes, and while a startup callback blocks. No review or phase pass is claimed. Phase 4 stays open; Phase 3 and archive work stay paused.

Build, vet, affected package tests, race runs of `internal/mvp` and `cmd/qtrs-demo`, and Windows amd64/arm64 builds of the Demo path passed. Database, quantity, market and whole-tree evidence from r5 is reused because those paths did not change. See `artifacts/QTRS-DEMO-MVP-001/r6/`.

## QTRS-DEMO-EXT-PLAN-001 / r6 • 2026-12-13

Prepared for independent review under v1.5. Startup settlement retains its ACK but an audit gap closes admission for the engine lifetime. Final book proposals check time again after replay. Only the pinned previous endpoint is restorable. Persistent interaction identities protect the last 12 of 120 attempts. The parent shell captures the exact stage return. All seven r5 independent properties passed across offline and guarded rollback runs. The older r3 grace fixture now establishes the required empty pin before expiry. See the r6 transfer manifest and OFFLINE_SUPPORT_EVIDENCE.md for scope and omissions. No external authorization, positive committed effect, crash proof or phase acceptance. Live disabled.

## QTRS-XAU-SCOPE-001 / implementation r1 • 2026-12-13

WAITING_FOR_REVIEW. XAUUSDT / TRADIFI_PERPETUAL is the sole active research and Demo asset. BTC history keeps its original identity and units. The offline change covers request binding, registry and reporting, account-wide inventory refusal, admission and episode recovery, dynamic early CLOSE, the archived BTC 0005, fresh draft 0005 and forward-only draft 0006 outside discovery. Experimental sizing is unvalidated for trading. No exchange settings changed.

Affected offline checks passed (213 top-level, 410 including subtests), plus 8 guarded local rollback tests. The composed SQL scenario replays synthetic evidence across a recording boundary. No committed crash, real venue, provider, or account verification. See qtrs-xau-scope-001-impl-r1/IMPLEMENTATION_REPORT.md and TESTS.tsv in the shared transfer for commands, scope and limitations. No persistent migration or external run authorized. Live OFF. Phase 3 PAUSED.

## QTRS-XAU-SCOPE-001 / implementation r2 • 2026-12-13

CORRECTION_DONE / WAITING_FOR_INDEPENDENT_REVIEW. Reproduced I1-01 through I1-05 before changes. Recovery quarantines unresolved identities while independently matched XAU remains managed. CommitIntent writes the episode in the same SQL statement. Recovery preserves exact stop and target terms, derives an absent anchor only from matched recorded fills and keeps settlement evidence separate. The public Brief is isolated from Demo funding terms and history. Successful local account fetch completion drives balance freshness. Draft 0006 executes raw under the caller's transaction only.

Selected final checks passed: 63 offline top-level tests (103 including subtests) plus 13 guarded rollback tests. Race checks on a subset repeated 30 offline cases including subtests and 7 rollback cases. No final skips or failures. Evidence and prior failures in shared transfer qtrs-xau-scope-001-impl-r2. No persistent apply, committed crash proof, external calls or activation. Live OFF. Phase 3 PAUSED.

### QTRS-XAU-SCOPE-001 / impl-r3 (2026-12-13)

CORRECTION_DONE / WAITING_FOR_INDEPENDENT_REVIEW. Reproduced XAU-I2-01. During quarantine, require exact residual equality after individually verified own reductions. Preserve entry quarantine, bounded retries and early AI CLOSE. Exercise partial close, stop repair, delayed evidence, restart and refusal of unexplained changes.

Final selected checks passed 64 offline and 10 rollback top-level tests (106 and 13 including subtests). Race subsets repeated 17 and 5 top-level tests (40 and 8 including subtests). Zero final failures or skips. See qtrs-xau-scope-001-impl-r3 for baseline failures and limits. No committed crash or external venue verification. Live OFF. Phase 3 PAUSED.

## QTRS-XAU-EXT-PLAN-001 · integration guards r1 · 2026-12-14

IMPLEMENTED FOR REVIEW / EXTERNAL HOLD. Added attended receipt, shared limits, rate and body proof checks, setup inventory, closed-stream match, bounded WS opening, create-only command registration, pinned separate market draft installer and raw pre-repair observer evidence. Experimental XAU policy and dynamic early CLOSE retained.

Affected selection passed 85 top-level offline checks and 18 race repeats. Six guarded rollback checks passed, with the tightened market definition check repeated normally and under race. Historical independent compiled BTC fixture still fails on the baseline and changed tree. Separate XAU counterpart passes. See qtrs-xau-ext-guards-001-r1 for commands, exclusions and remaining proof requirements. No committed SQL, external service or real account verification. Await independent checks and attended bindings. Live OFF. Phase 3 PAUSED.

## QTRS-XAU-EXT-GUARDS-001 r2 · 2026-12-17

IMPLEMENTATION_DONE for independent review of XAU-G1-01. Paid serve binds an embedded ranked BPE counter and dated model contract. The final serialized message template and both content segments are checked before book reservation. Unsupported proof stops paid work. Installation no longer requires provider evidence. No receipt amendment or budget change.

22 affected top-level checks, one BindRun overlay and four race repeats passed locally. Synthetic vocabulary only. Real model equivalence, framing, price, entitlement and attended bindings unverified. External HOLD, Live OFF, Phase 3 PAUSED. See shared qtrs-xau-ext-guards-001-r2 for limits and reproduction.

## QTRS-XAU-EXT-GUARDS-001 / APPLICABILITY-001 · 2026-12-17

IMPLEMENTATION_DONE for narrow no-cache correction, pending independent review. Guarded GPT requests use explicit mode without breakpoints. Positive cache usage blocks settlement. Six affected checks, one BindRun overlay and two race repeats passed. Both model IDs and list rates documented. Neither full local input bound established. Paid NOT ATTEMPTED. External HOLD, Live OFF, Phase 3 PAUSED. See qtrs-xau-ext-guards-001-applicability-001/APPLICABILITY.md.

## QTRS-FUNDING-CONSERVATIVE-001 / IMPLEMENTATION-r1 · 2026-12-18

Owner card 02c108fc-86f9-44c0-88c5-a4df297186f7 approve_funding. See DEMO_MVP.md for the narrow acceptance replacement. Local implementation submitted for independent review. Final targeted run 32 top-level (50 inclusive), race repeat 17 (31 inclusive), build and vet passed. One worker helper returns in the parent and runs in three children. The synthetic short recovery exhausted the rolling cap on the additional cycle and proved bounded fixture closeout. SQL-free schedule reads were explicit in this fixture. No evidence of sustainable continuous operation, venue weight parity or full production N3. See Shared/Transfers/qtrs-funding-conservative-001-r1. No external execution, paid AI or SQL. Live OFF, Phase 3 PAUSED, Schedule OFF. S5 unchanged.

2026-12-18 • FC-I1-01 correction r2. Scoped optional research polling to preserve mechanical entry headroom and closed the recorded no-wire episode after verified settlement. Mechanical close-out completes session recording after verified flat reconciliation. Evidence package qtrs-funding-conservative-001-r2 includes the unchanged independent probe, timed caller traces and guarded rollback results. Independent review pending. External HOLD, Live OFF, Phase 3 PAUSED.

## QTRS-S04-ONLY-001 · 2026-12-18

IMPLEMENTATION_DONE for independent review. Owner card 2843d78d-8a46-4798-aab8-8c4e5c802cd2 approve_s04 binds ONE attended book to S0–S4 plus a single N3 recovery launch, with S5–S7 deferred for the whole book. The scope is one immutable field inside the attended receipt whose digest is already the approval identity; no approval object, flag or override was added. Only the tunnel pin, its expiry and the ingress origin moved behind the scope; every common check and the full weight proof loop are unchanged in both scopes. Registration including restoration, paid reservation and request binding, and external interactions are refused at their own entry points before any credential read or controller dispatch, inside the existing bounded protocol allowance. The restricted recovery stage reserves one launch, must begin 15 minutes before the T+120m bound, and that bound drives the owned close-out with the protected SHORT unchanged. Budgets, window, stage deadlines and the accepted funding control are untouched. See `docs/EXT_S04_ONLY_AMENDMENT.md` and Shared/Transfers/qtrs-s04-only-001-r1 for the frozen pins, commands and limits. Seven focused library checks and two compiled CLI checks pass, with race repeats; three pre-existing unrelated failures in `cmd/qtrs-demo` and four in `internal/intel` remain open and are not touched by this delta. No tunnel, registrar, provider, paid API, SQL, external order, install, schedule or commit. Run still on HOLD pending fresh attendance and Neon prestart evidence. Live OFF, Phase 3 PAUSED.

## QTRS-S04-ONLY-001 / CORRECTION-r2 · 2026-12-18

Correction of independent finding S04-I1-01 (HIGH): the restricted N3 cutoff, the stage and the stage deadline were read before the durable launch reservation, whose locked predicate re-checked only the count and the package window, so ordinary forward time between the two could take the one N3 slot at or after T+105m. The whole launch predicate now lives inside the locked, replayed reservation and reads the clock there; the earlier check remains an early refusal, and a refusal at either point consumes no reservation. The same pattern also leaked a full-scope late launch at T+80m, shown by an overlay negative control and now closed. The Reviewer's three probes were adopted unchanged with provenance digests; the project control sweeps every clock alignment and adds competing-handle, reopen and exact-boundary cases. Full scope keeps two recovery launches; budgets, window, deadlines and the accepted funding control are unchanged. Affected run: 37 top-level PASS (92 inclusive, 2 SQL SKIP) in internal/mvp, 2 PASS compiled CLI, race 12 top (39 inclusive) PASS, whole internal/mvp package ok, build and vet pass. The seven historical unrelated failures stay disclosed and were not touched or rerun broadly. See Shared/Transfers/qtrs-s04-only-001-r2. External HOLD pending review and fresh attendance/Neon bindings. Live OFF, Phase 3 PAUSED.
