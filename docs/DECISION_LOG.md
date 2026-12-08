# Decision Log — QTRS

Format: date | decision | rationale | impact

## 2026-12-02 — APR-015 stage1 terminal-fence correction (QTRS-P3-001/r1)
- **Decision:** One bounded correction for F1–F4 after APR-014 STOP; client.go acquisition branch in-scope; no DB/dualbuild/runtime.
- **Rationale:** Owner `approve_apr015` 2026-12-02T07:01:30.879Z; scope SHA d72278c0297d2889305f423381ab8eb4adc103933093ede1fbd978dab596b5ec.
- **Impact:** Spool terminal matrix + AcquireInFlight; slot mark-failed; CLI owner auto; v5 draft; new freeze if one-shot passes. Prior STOP/invalid seals preserved.

## 2026-12-02 — APR-014 stage1 bounded correction (QTRS-P3-001/r1)
- **Decision:** Approve one bounded correction package for APR-013 gaps T1–T5 and evidence PD-2/PD4; acknowledge PD-3 redact.go/slotclaim hashes; record PD-1 first-failure breach without waiver/backdating. No DB/dualbuild/runtime in this release.
- **Rationale:** Owner `approve_apr014` 2026-12-02T06:36:40.573Z; scope SHA 986a33a64bf75ffc8c7aafcc2925bab28fef65e266d5f46e7f230e2fdcbf45a3.
- **Impact:** slot/spool/CLI corrections + v4 draft + new freeze; prior invalid freeze preserved; next gates remain PRE-WRITE then optional 15432/dualbuild.

## 2026-12-02 — APR-013 stage1 preparation only (QTRS-P3-001/r1)
- **Decision:** Implement OWNER_PREPARATION_SCOPE exact source/tests/drafts (slot lock/ULID-at-claim, spool idempotent Stage, ComputeEventID, CLI slot/deliver-replay/review-revision/--env-file, acceptance budget key + dispatcher exclusion, candidate v3 draft, private absolute placeholders). Freeze evidence. Do **not** DB-write, dual-build, install, Discord, schedule, commit/push, or expand filelist.
- **Rationale:** Owner `approve_apr013` 2026-12-02T06:20:16.562Z; OfficialAPR013 single-use; supersedes conflicting fa47aad prep details not yet implemented.
- **Impact:** Working tree + docs status only; next gate is fresh Reviewer PRE-WRITE then one disposable outbox budget test.

## 2026-12-01 — Phase 3 implementation start (QTRS-P3-001/r1)
- **Decision:** After native PLAN_READY for QTRS-P3-001/r1, Developer implements source/draft/fake-local only: RV-P2-005 locks, migration 0003 DDL, notification outbox + fake transport, delivery CLI/spool/slot ledger, LaunchAgent drafts, workflow-diff proposal. Do **not** apply disposable writes, install services, send Discord, activate schedules, edit live workflows, commit, or push without later staged approvals.
- **Rationale:** Owner-approved full Phase 3 plan with staged permissions; write/runtime/Discord/schedule remain separate gates.
- **Impact:** Working tree gains Phase 3 code + `artifacts/QTRS-P3-001/r1/*`; 0001/0002 checksums preserved; RV-P2-005 marked code-remediated pending Reviewer DB verification.

## 2026-12-01 — Phase 2 Owner acceptance (QTRS-P2-001/r3 / APR-004)
- **Decision:** Accept exact QTRS-P2-001/r3 as Phase 2 **DONE** / **OWNER_APPROVED** / **CLOSED**, with deferred RV-P2-005 / RV-P2-006 and accepted limitations L1–L3 retained. Authorize documentation-only status closeout (README, DEVELOPMENT_PROGRESS, DEVELOPMENT_CHECKLIST, DECISION_LOG, QTRS_ROADMAP, DEFERRED_FINDINGS as needed). Do **not** authorize commit/push, disposable-stack lifecycle/cleanup, credential/permission changes, AGENTS/workflow edits, or Phase 3.
- **Rationale:** Explicit Owner APR-004 confirmation (`accept_apr004` at 2026-12-01T07:32:21.843Z) after Chief Analyst **READY_FOR_OWNER** (scope `1782c3af…8a2e`) and final Reviewer **PASS** (`ready_for_final=true`, `blocker_count=0`; report `42483e3d…94c7`) on implementation snapshot HEAD `b1d57c85…` + manifest `8a14ea35…a1d7`.
- **Impact:** Documentation statuses closed for Phase 2; RV-P2-002 recorded **RESOLVED**; M2 remains incomplete because Phase 3 is still **NOT_AUTHORIZED**; disposable resources and git commit remain separate Owner decisions.

## 2026-12-01 — Phase 2 correction round 1 (QTRS-P2-001/r2)
- **Decision (QTRS-P2-001/r3):** After Reviewer r2 **FAIL** on RV-P2-002, require provisioning-owned disposable marker + least-privilege runner + advisory lock; stop before privileged provisioning pending Owner approval of exact SQL; do not run DB-writing tests until independent safety clearance. Keep RV-P2-001/003/004 as corrected unless regression appears. Do not change migrations, architecture stack, or start Phase 3.
- **Decision:** Correct Reviewer findings RV-P2-001..004 after r1 **FAIL**: shared disposable-target isolation with explicit approval + connected identity; canonical schema validation before typed decode; backend-owned verification time and `feature_available_at` lower bounds; producer authority closure. Defer RV-P2-005/RV-P2-006. Do not change migrations, architecture stack, or start Phase 3.
- **Rationale:** Owner-approved PLAN_READY correction plan; r1 Reviewer blocking HIGHs and targeted MEDIUMs.
- **Impact:** Scoped code/docs/tests updated under allowed files; Phase 2 remains pending independent Reviewer + Owner acceptance.

## 2026-12-01 — Phase 1 Owner acceptance closeout (QTRS-P1-001-CLOSE)
- **Decision:** Accept QTRS-P1-001 revision r1 as Phase 1 **DONE** / **OWNER_APPROVED** / **CLOSED**. Accept the verified implementation and independent Reviewer **PASS**. Record RV-P1-001..004 as deferred technical debt (**DEFERRED**, not RESOLVED) with verbatim descriptions, risks, recommended mitigations, and timing. Prioritize strengthening test database isolation (RV-P1-002) before valuable or production-like datasets. Keep Phase 2 **NOT_STARTED** / **NOT_AUTHORIZED**. Do not commit or push in this closeout.
- **Rationale:** Explicit Project Owner authorization after Chief Analyst **READY_FOR_OWNER** and Reviewer PASS (`ready_for_final=true`, `blocker_count=0`).
- **Impact:** Documentation-only updates to status, checklist, decision, deferred findings, roadmap milestone status, and startup/port docs; accepted implementation scope preserved; N1/N2/L2 remain deferred; live trading remains disabled; no Phase 2 start.

## 2026-12-01 — Phase 1 foundation implementation (QTRS-P1-001/r1)
- **Decision:** Implement Owner-approved Phase 1 Go/PostgreSQL/Docker foundation only: reuse bootstrap components; add `qtrs serve` with `/healthz` and `/readyz`; harden configuration and doctor; parameterize Compose credentials; keep `migrations/sql/0001_phase0_init.sql` unchanged; defer asset registry runtime and N1/N2/L2.
- **Rationale:** Development Pipeline v3 plan status `PLAN_READY` with Owner approval gate; authorized `allowed_files` only.
- **Impact:** Application/docs under approved paths updated; Phase 1 later closed under QTRS-P1-001-CLOSE; no commit/push; live trading remains disabled.

## 2026-11-30 — Phase 0 closed DONE (QTRS-P0-CLOSE)
- **Decision:** Record Phase 0 as **DONE**. Evidence: independent Reviewer R2 **PASS** (R-1 RESOLVED; prior BLOCKED closed); Chief Analyst **READY_FOR_PHASE_1** (Owner message `2f9a23ba…`). N1/N2/L2 remain deferred per `DEFERRED_FINDINGS.md`. AG-1/AG-2 unchanged. Phase 1 implementation still requires separate Owner authorization.
- **Rationale:** Owner authorized Phase 0 closure after successful final verification and directed Developer to mark DONE under the prior conditional acceptance.
- **Impact:** Status files updated only (`DEVELOPMENT_PROGRESS.md`, `DEVELOPMENT_CHECKLIST.md`, `DECISION_LOG.md`); no Phase 1 start; live trading remains disabled.

## 2026-11-30 — Close R-1 phase references (QTRS-P0-CLOSE)
- **Decision:** Align `VALIDATION_CRITERIA.md`, `DISCORD_WEBHOOK_SETUP.md`, and `DEVELOPMENT_CHECKLIST.md` phase numbers with Owner-approved `QTRS_ROADMAP.md` (R-1). Defer N1/N2/L2; leave AG-1/AG-2 unchanged. Do not mark Phase 0 DONE until Chief Analyst returns `READY_FOR_PHASE_1` after Reviewer R2.
- **Rationale:** Owner accepted Reviewer CONDITIONAL_PASS and explicitly authorized R-1 resolution for Phase 0 closure.
- **Impact:** Documentation-only phase-number corrections; no new requirements; Phase 1 implementation still not started.

## 2026-11-30 — Multi-asset extensibility docs (QTRS-P0-FINAL-ACCEPTANCE)
- **Decision:** Document multi-asset readiness while keeping only `BTCUSDT` enabled; plan authoritative `configs/assets.yaml` (no runtime file in Phase 0); require asset-scoped models/experiments; forbid assuming BTCUSDT models generalize; Owner approval required to enable more assets; live trading remains disabled.
- **Rationale:** Owner approved the five minimal documentation changes from the Chief Analyst Multi-Asset Extensibility assessment as the final planned Phase 0 requirements update.
- **Impact:** Requirements, architecture, data contract, database design, and experiment protocol updated; no schema/runtime/roadmap change; Phase 1 still not started.

## 2026-11-30 — Owner decisions + roadmap restore (QTRS-P0-CLOSURE-FINAL)
- **Decision:** Restore Owner Phase 0–12 sequence in `QTRS_ROADMAP.md`; Phase 1 = Go/PostgreSQL/Docker foundation; Phase 2 = authenticated news ingest (+ schema/runtime gates); Phase 3 = OpenBot/Discord; market data moves to Phase 4; news feature integration to Phase 8; optional live = Phase 12 with separate approval. Approve AGENTS.md English translation if meanings preserved. Defer N1/N2/L2 with documented impact in `DEFERRED_FINDINGS.md`.
- **Rationale:** Explicit Project Owner authorization in QTRS-P0-CLOSURE-FINAL; closes roadmap conflict that held readiness at NOT_READY.
- **Impact:** Documentation updated; Phase 1 implementation still not authorized; schema validation evidence unchanged this pass.

## 2026-11-30 — Progress reconciled to Reviewer R2 (QTRS-P0-CLOSE-002)
- **Decision:** Record Reviewer PASS dispositions (H1–H2, M1–M5, L1/L3–L4 RESOLVED; L2 PARTIALLY_RESOLVED) in `DEVELOPMENT_PROGRESS.md`. Do not mark Phase 0 DONE. Do not edit `QTRS_ROADMAP.md` until Owner approves any sequence change.
- **Rationale:** CLOSE-002 Step 3 requires progress reconciliation with the independent review; Owner forbids silent roadmap edits and marking unresolved Owner decisions as DONE.
- **Impact:** Schema review-blocker closed in progress tracking; readiness and roadmap conflict remain Owner decisions; Phase 1 still blocked.

## 2026-11-30 — Phase 0 closeout progress honesty (QTRS-P0-CLOSE-001)
- **Decision:** Developer updates `DEVELOPMENT_PROGRESS.md` with reconfirmed pytest/hash evidence only; does not mark Phase 0 closed or findings RESOLVED without independent Reviewer/Chief Analyst results.
- **Rationale:** CLOSE-001 assigns readiness and finding-resolution labels to Reviewer/Chief Analyst; Owner forbids marking unresolved work DONE.
- **Impact:** Progress file records 19 passed tests and artifact hashes; Phase 1 still blocked on explicit Owner approval after independent reports.

## 2026-11-30 — Schema review finding resolution (QTRS-P0-SCHEMA-002)
- **Decision:** Make `schemas/news-report.v1.schema.json` the single normative schema; nullable backend-owned `received_at`/`feature_available_at`; add `observed_at`; enforce feature-eligibility conditionals; pin `v1:sha256:` event_id encoding with test vectors; restore normalized magnitude/asset fields; record `jsonschema==4.25.1` in `research/pyproject.toml` and run Draft 2020-12 tests with format assertion.
- **Rationale:** Close Reviewer SCHEMA-001 H1–H2 and M1–M5 / L1–L4 under Owner authorization without starting Phase 1 or fabricating timestamps.
- **Impact:** Documentation/fixtures/schema tests only; original PoC unchanged; runtime auth/timestamp ownership still deferred.

## 2026-11-30 — PoC fixture + JSON Schema (QTRS-P0-SCHEMA-001)
- **Decision:** Archive the Owner-supplied PoC JSON unmodified under `fixtures/news/openbot-poc-original.json`; publish canonical Draft 2020-12 schema at `schemas/news-report.v1.schema.json` with instance `schema_version=openbot_intel_report.v1`; add normalized `fixtures/news/openbot-report-v1-valid.json` and a written PoC→canonical diff.
- **Rationale:** Owner authorized Phase 0 schema/fixture finalization; original PoC is historical evidence and must not be rewritten to pass validation.
- **Impact:** Documentation/fixtures only; original fails schema by design; normalized example validates; no ingest, prompts, code, or Phase 1.

## 2026-11-30 — Final readiness doc fixes (QTRS-P0-FINAL-001)
- **Decision:** Add machine-readable `docs/schemas/openbot_intel_report.v1.schema.json` and fold OpenBot PoC intel requirements into `QTRS_ROADMAP.md` Phase 0/1/2 notes.
- **Rationale:** Readiness review gap — PoC requirements lived in DATA_CONTRACT/API but were missing from the roadmap; schema existed only as Markdown, not a `.schema.json` file.
- **Impact:** Documentation-only; still no ingest implementation, no prompt changes, no fabricated PoC JSON, no commits.

## 2026-11-30 — OpenBot PoC intel ingest contract
- **Decision:** Define `openbot_intel_report.v1` with required `schema_version`/`event_id`, raw+normalized storage, deterministic dedupe/revisions, feature eligibility timestamps, label/feature separation, and token-efficient output rules in `DATA_CONTRACT.md`, `DATABASE_DESIGN.md`, and `API_SPECIFICATION.md`.
- **Rationale:** Owner-reported PoC issues (schema drift, missing ids, verbose/overlapping fields, weak availability metadata, no persistent dedupe, no backend ingest). Original final PoC JSON was unavailable; narrative Reviewer notes used only as supporting signals.
- **Impact:** Backend ingest remains proposed/documentation-only; existing OpenBot prompts unchanged; Phase 1 still gated on Owner approval.

## 2026-11-30 — Reviewer round-1 corrections
- **Decision:** Adopt Reviewer-aligned news enums (`VERIFIED/UNVERIFIED/REJECTED`, `BULLISH/BEARISH/NEUTRAL/UNKNOWN`), separate `feature_ready`, explicit score ranges, horizon impacts, and hardened news availability timing (`max(received_at, reviewed_at)`; exclude unproven backfill).
- **Rationale:** Close HIGH findings H1/H2 before Phase 0 closure.
- **Impact:** Updated AI workflow, data contract, API spec, validation, Discord, checklist/protocol English translations, and database logical design.

## 2026-12-01 — Phase 2 authenticated intel ingest (QTRS-P2-001/r1)
- **Decision:** Implement Owner-approved Phase 2 plan: Bearer credentials mapped server-side; 1 MiB body limit; JSON error envelope; migration 0002; runtime N1/N2; document L2 UPSTREAM_REVIEW without authority; strengthen RV-P1-002 isolation before write tests; BTCUSDT-only via `configs/assets.yaml`.
- **Rationale:** PLAN_READY input from Chief Analyst after Owner approval for Development Pipeline implementation step.
- **Impact:** HTTP `POST /v1/intel/reports` and Reviewer `POST /v1/intel/items/{event_id}/revisions` live in working tree; Phase 2 awaits Reviewer + Owner acceptance; no Phase 3; no commit/push; no new Go module dependencies.

## 2026-11-30 — Developer language policy (Owner identity)
- **Decision:** Technical documentation, agent reports, code, schemas, and logs use English. Thai is allowed only for human-readable news content handled by the app.
- **Rationale:** Project Owner assigned Developer identity with explicit language policy.
- **Impact:** Phase 0 master docs rewritten in English. `AGENTS.md` left unchanged pending separate owner approval if its Thai policy should be updated.

## 2026-11-30 — Additional research horizons
- **Decision:** Keep primary horizon at 1h; allow additional research horizons of 15m and 4h under explicit `label_version`s.
- **Rationale:** Stated in Owner Developer identity / project context.
- **Impact:** Data contract and requirements document multi-horizon labels without changing the primary research question.

## 2026-11-30 — Phase 0 means master documentation
- **Decision:** Treat current Phase 0 as Project Definition and Documentation even though bootstrap scaffolding exists.
- **Rationale:** Need a single source of truth before Market Data implementation.
- **Impact:** Bootstrap checklist completion ≠ Phase 0 Master Planning closure; progress tracked in `DEVELOPMENT_PROGRESS.md`.

## 2026-11-30 — Modular monolith + Postgres + Python research
- **Decision:** No microservices / Redis / Kubernetes in early research without approved justification.
- **Rationale:** Prefer simplicity and auditability.
- **Impact:** Notification outbox in Postgres first.

## 2026-11-30 — Live trading disabled
- **Decision:** `live_trading.enabled=false`; no real execution adapter in scope.
- **Rationale:** Research and paper only.
- **Impact:** Discord is research notification only.

## 2026-11-30 — 80–90% is a hypothesis
- **Decision:** Evaluate selected precision against locked gates; accept NO-GO.
- **Rationale:** Prevent post-hoc criterion weakening.
- **Impact:** `VALIDATION_CRITERIA.md` and `EXPERIMENT_PROTOCOL.md` are mandatory before claims.

## 2026-11-30 — OpenBot news is untrusted
- **Decision:** Ingest news with verification status and leakage-safe timestamps (`received_at` / `feature_available_at`).
- **Rationale:** External text may contain prompt injection or ambiguous publish times.
- **Impact:** Structured news contract in `AI_AGENT_WORKFLOW.md` and `DATA_CONTRACT.md`.

## 2026-11-30 — Do not modify AGENTS.md in this pass
- **Decision:** Leave `AGENTS.md` unchanged without explicit owner approval for that file.
- **Rationale:** Owner permission gate in Developer identity and prior restrictions.
- **Impact:** Possible temporary policy mismatch between `AGENTS.md` (Thai-oriented standing rules) and Developer English documentation policy — escalate to Owner.

## 2026-12-01T19:27:12Z — APR-007 stage1 bounded correction (A only)
- Decision: Implement Owner-approved Section A corrections without DB writes; freeze evidence for independent PRE-WRITE clearance.
- Impact: Dispatcher remains disabled by default; acceptance send uses durable unknown/acceptance_consumed fence before external POST; LaunchAgent draft RunAtLoad=true with private App Support workdir (not installed).

## 2026-12-01T19:44:15Z — APR-011 bounded resume
- Decision: one-line ClaimBatchAllowKey SQL bind fix + two missing RV-P2-005 concurrency tests only.
- Impact: allow-key claim path becomes executable; writing verification still requires fresh PRE-WRITE.

## 2026-12-02 — APR-016 acceptance-budget tests + D-3 audit (Owner approve_apr016)
- Decision: Owner accepted D-1 as OWNER_ACCEPTED_EVIDENCE_LIMITATION only (client.go pre-change bytes unrecovered; not RESOLVED, no fabricated baseline). Fix noncanonical acceptance fixtures; add four guarded DB acceptance-budget tests; D-3 persist failed_owner + require evidence.
- D-2 disclosed: spool accepted setup via in_flight path (assertion not weakened). D-4: go.mod/go.sum/canonical_schema unchanged (prior freeze metadata defect annotated, not rewritten).
- Impact: APR-015 STOP before go test closed by test/audit correction only; DB sequence and dualbuild remain gated on fresh PRE-WRITE.

## 2026-12-07 — QTRS-P3-PAUSE-P4-PLAN-001/r1 Phase 3 pause recorded; Phase 4 planning proposed
- Decision: Owner authorized a formal **Phase 3 NOT_READY / PAUSED** record — explicitly **not** accepted and **not** closed. Status conflict resolved: the roadmap's `NOT_STARTED / NOT_AUTHORIZED` and the progress row's `IN_PROGRESS` are both superseded by `NOT_READY / PAUSED`, with the earlier values retained as historical context. M2 stays incomplete.
- Preserved: all source, applied workflow revision 66, the side-by-side CLI `qtrs-eventid-r2-20261207`, every prior receipt and raw/canonical evidence. Schedule **OFF**, session disarmed, no scheduler process.
- Scope separation recorded: the deterministic `event_id` derivation, its offline tests and the real Discord delivery are **proven**; the live Chief join, C3 production drain, `deliver --replay` ingest and `review-revision` are **never proven**. The 2026-12-07 timing incident (T derived from the Developer's own clock instead of authoritative Owner metadata) and the resulting armed-then-stopped attempt are recorded separately from the Phase 3 result; that attempt produced no occurrence, no handoff, no slot mutation and no DB write.
- Decision: Phase 4 / roadmap / Neon changes are **PROPOSED ONLY** in `docs/PHASE4_MARKET_DATA_PROPOSAL.md` (**IMPLEMENTATION_NOT_AUTHORIZED**). The proposed dependency exception (Phase 4 without Phase 3 acceptance), the second symbol SOLUSDT, the cloud/Neon approach and all bounded lookback/quality gates are **not adopted**; the approved roadmap, BTCUSDT-only asset scope and provider-free architecture remain in force until the Owner decides.
- Token-bearing artefact handling is proposed, not executed: no deletion, no rotation, no lifecycle invalidation, no code fix. Mutation or deletion of any token-bearing evidence requires explicit future Owner approval.
- Impact: no source, schema, runtime, workflow, schedule or database change in this task. Documentation only.

## 2026-12-07 — QTRS-P3-PAUSE-P4-PLAN-001/r2 Reviewer F1–F9 precision corrections (docs only)
- Decision: apply the Reviewer's r1 CONDITIONAL_PASS findings as wording/precision corrections inside the already-authorized documents. No new scope, no analysis loop, no tests, no source/config/schema/runtime/workflow/DB/secret/schedule change, nothing committed or deleted, no token rotation.
- F-1: the Discord/outbox criterion is reclassified in both the roadmap and the progress record as **Developer-attested receipts, structurally corroborated by the transport contract, NOT independently queried** (no DB access authorized, no raw transcript retained). The receipt itself is not downgraded and no new evidence is invented; the adjacent retry/idempotency claim stays **fully executed evidence**.
- F-4: the sweep is restated as **none of 480 enumerated variants**, explicitly non-exhaustive, with the generating process of the claimed digest recorded as not established and not investigated.
- F-2: token residual authority and the effects of rotation/invalidation are recorded as **UNKNOWN and untested in both directions**; containment at 0600 is explicitly **not** a safety or non-urgency finding. No action taken.
- F-3: inventory mtimes corrected to UTC — `disarm.out` 08:50:02Z, `disarm_now.out` 08:49:55Z (507 B, 0600). No file contents were read.
- F-5/F-6: Neon figures carry their source `updatedOn` 2026-11-26, are marked compute-dependent examples rather than guarantees (incl. the 4000 cap at ≥9 CU), and the unsupported-feature list now includes `WITH HOLD CURSOR` and the `LOAD` statement, noting the upstream list is itself not exhaustive.
- F-7: the normative "2000ms for the other intervals" line is distinguished from the upstream page's conflicting "every second" prose; neither is an arrival guarantee and the `x == true` acceptance rule is unaffected.
- F-8: the unattainable unconditional "agree exactly" gate is replaced by a proposed reconciliation policy — measure discrepancies first, Owner sets any tolerance **before** acceptance, never relax a threshold quietly, and exact decimal comparison stays mandatory where the data contract demands it.
- F-9: registry state stated precisely — BTCUSDT `enabled: true`, ETHUSDT `enabled: false`, **no SOLUSDT entry**; the disabled-entry pattern is offered only as a proposal if approved. No config edit.
- Unchanged: Phase 3 **NOT_READY / PAUSED**, M2 incomplete, exit gates unchanged, and the Phase 4 / roadmap-exception / cloud plan remains **PROPOSED pending Owner decisions D1–D8**. Phase 4 planning scope covers BTCUSDT + SOLUSDT; runtime SOL activation and implementation are not approved.
