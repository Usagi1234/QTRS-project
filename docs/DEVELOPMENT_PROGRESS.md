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
