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

## 2026-12-08 — QTRS-P4-001/r1 Phase 4 market-data implementation (Owner-authorized)
- Decision: Owner authorized implementing the Phase 4 market-data pipeline for **BTCUSDT USDⓈ-M PERPETUAL only**. The proposal's second symbol (SOLUSDT) and any multi-asset infrastructure are **not approved** and were not built. Phase 4 may proceed while Phase 3 remains **NOT_READY / PAUSED** (schedule OFF, untouched).
- Scope boundary: market data and read-only structured interfaces only — **no** AI analysis, Discord trading control, orders, cancels, leverage, margin, live or paper trading. The Demo account's `canTrade = false` is preserved as an **unresolved execution prerequisite of unknown cause**; it was not diagnosed and no permission was requested or changed.
- Environment separation recorded as structural, not procedural: public production data comes from `fapi.binance.com` with **no credential field on the client type**, while the Demo plane is a distinct Go type that cannot be stored as price history and is excluded by a DB CHECK. Demo-derived figures (filters, the 6000/min weight ceiling) are **not** production parameters; the measured public ceiling is **2400/min**.
- Data semantics decided: exact decimals only (`NUMERIC(38,12)` / `NUMERIC(38,18)`, no float anywhere), UTC with **exclusive close** and Binance's inclusive close normalized exactly once at ingest, aggregation from **finalized complete windows only** (gaps recorded with reasons, never interpolated), provenance `native` vs `derived` recorded rather than inferred, corrections appended as new revisions instead of overwriting, and watermarks advanced atomically with their batch.
- Trade and mark candles are stored in **separate tables** and the mark table has **no volume column**, so mark-price volume-shaped fields cannot be mistaken for traded volume. Open interest and funding are stored with explicit units and are never derived from OHLCV sums.
- Availability was **measured, not assumed**: 1m trade and mark klines exist at −90 days; 5m open interest is **refused at −30 days** (HTTP 400 code −1130) and accepted at −25 days, so the configured horizon is 25 days with the exact boundary left unbisected; funding intervals were observed (28 799–28 800 s) with no 8 h schedule encoded.
- Neon decision: the application's session-level `SET TIME ZONE 'UTC'` is confirmed working on the direct endpoint, superseding the earlier `GMT` observation, which came from startup runtime parameters that this target ignores. Startup parameters are therefore treated as unreliable and explicit `BEGIN READ ONLY` is the enforcement mechanism. Neon writes are **refused by the write guard even when writes are enabled**, the write pipeline is off by default, and the migrator is never called on Neon (its `ensureTable` would be a write).
- **Not authorized even after implementation:** the Neon migration, any actual data write, the 90-day backfill, and any new local development database. SQL, a row/storage estimate (340,920 rows, 100–197 MiB band, assumptions stated, no monetary figure) and an exact four-step approval scope were prepared instead.
- Not executed: the 7 DB integration tests, because the existing disposable-target clearance string `QTRS_TEST_DB_APPROVED_IDENTITY` is **empty**. The guard was not weakened, no identity was derived from a DSN and nothing was provisioned; consequently **migration 0004 has never been applied anywhere** and its SQL is unvalidated by execution. This is the top residual risk.
- Documentation decision: `docs/PHASE4_MARKET_DATA_DESIGN.md` added; the roadmap's Phase 4 section updated to Futures with the original Spot/WebSocket plan **retained and marked superseded**; the `docs/PHASE4_MARKET_DATA_PROPOSAL.md` status recorded as **partially superseded** (dependency exception and BTCUSDT-only scope decided; everything else still unapproved). The global **"Fixed research bounds: BTC/USDT Spot"** conflict with the Futures Phase 4 scope is **flagged for the Owner, not rewritten** — changing a fixed bound is an Owner decision. `AGENTS.md` unchanged; nothing committed, pushed or deleted.

## 2026-12-08 — QTRS-P4-001/r2 correction round (Reviewer round 1 FAIL → one consolidated correction)
- Decision: treat r1 as a PARTIAL foundation and implement the missing pipeline in one round, as the Owner had already authorized the collector, configurable backfill/sync and persistence for all four series. Scope unchanged: BTCUSDT USDⓈ-M PERPETUAL public market data, no trading of any kind, `canTrade=false` preserved as unresolved and undiagnosed, Phase 3 paused and untouched.
- Collector semantics decided: `max_requests_per_minute` is a **pace**, not a per-run cap (a run cap exists only when a caller passes one), because a 90-day backfill legitimately needs thousands of calls. Aggregation keeps a carry-over buffer and a per-timeframe high-water mark, so a window spanning two fetch batches is emitted exactly once and never from a partial window.
- **New invariant adopted while testing D-4:** a watermark may jump forward only when recorded `market_gaps` rows fully cover the skipped span (exact walk; any hole refuses). Without this, the strict contiguity rule would have let a single recorded gap freeze a stream permanently — found by an integration test, not by review.
- Write authorization is now bound to the live connection: the class is derived from the pool the store holds (no caller-supplied label is expressible) and the first write additionally requires the unmodified `internal/testdb` connected-identity plus disposable-marker proof. Neon stays refused even with writes enabled; development and unclassified targets stay refused.
- Precision decided as a hard gate rather than a promise: values are checked against `NUMERIC(38,12)` / `NUMERIC(38,18)` before SQL, so PostgreSQL never silently rounds. Trailing zeros are insignificant; overflow is an error.
- Migration file `0004` was revised in place to **r2** (added `source_event_time_utc`, `batch_id` and as-of indexes to funding and open-interest tables) because it had never been applied anywhere; `0001`–`0003` and their checksums are untouched. The r1 file hash is recorded as **deprecated**, and the r1 receipt is preserved unchanged with a versioned correction rather than being overwritten.
- Clearance history recorded as fact: r1 had an empty approval string; the first r2 clearance supplied a DSN that resolved to `qtrs_test/qtrs` instead of the approved disposable target, so the run **stopped before connecting**, with no host rewrite; the recorded APR-003 target was a Docker stack on `127.0.0.1:15432` that no longer runs, and its runner password was deliberately never retained ("password via private env/pgpass not argv"), so no credential file existed to reuse. The Owner then authorized creating a new target.
- Provisioning decision: ONE new isolated local target (`qtrs_p4_test_disposable_r2` / `qtrs_p4_test_runner_r2` on `127.0.0.1:5433`) with a provisioner-owned marker the runner cannot write; nothing existing reset, reused or deleted; password from `crypto/rand` with only a locally computed SCRAM-SHA-256 verifier sent to the server, and the DSN stored `0600` in a `0700` directory outside the repository with the path recorded instead of the value.
- Migration `0004` is now **applied and proven to re-apply idempotently** on that target, with all nine DB integration tests executed (91 PASS / 0 FAIL / 0 SKIP overall). Neon migration and any real data write remain **unauthorized**; no market backfill was written to any database.
- Receipt provenance corrected: the repository **is** a git repository, `HEAD 6c2cda66…` observed unchanged before and after this round with `origin/main` equal; I ran no commit and no push. The r1 claim "not a git repository" was false and its §9 row rested on that false premise.
- Pre-existing module-wide build block recorded, not fixed: stray `.go` copies inside the retained Phase 3 evidence freeze break `go build ./...` and `go vet ./...`, so project-wide CI cannot run. No Phase 3 evidence was modified, renamed or deleted; repairing it is an Owner decision.
- Impact: no Neon change, no trading path, no news/workflow/schedule/session/token change, no commit, no push, no deletion, no dependency install. One new local test database and role exist and are retained for future runs.

## 2026-12-08 — QTRS-P4-001 Owner acceptance of the REST subset + approved Neon schema migration
- Decision (Owner): accept **only the reviewed CONDITIONAL_PASS REST foundation subset**. **Phase 4 is not accepted and not closed**; Phase 3 stays NOT_READY / PAUSED and M2 stays incomplete. Archive ingest is **PAUSED**; the closed-candle WebSocket is **DEFERRED but a mandatory gate before Automated Demo Trading** — explicitly not optional and not removed from the plan. Recorded as P4-DEF-001, P4-DEF-002 and (pre-existing CI block) P4-DEF-003 in `docs/DEFERRED_FINDINGS.md`.
- Decision (Owner): approve the **Neon migration of the already reviewed schema only**, after an identity, version, integrity and existing-data-impact preflight, with post-checks and then a **full stop before any data write**.
- Executed accordingly: `0004_market_data.sql` SHA-256 `fc6c4803…75bdf0` verified before reading and again immediately before execution; `0001`–`0003` confirmed already applied on the target with checksums matching the current files (applied 2026-12-04T20:06:25.825458Z) and **none re-applied**, with no `ensureTable` bootstrap; a session advisory lock in its own namespace (`0x4E454F4E00000004`, distinct from the isolation and watermark namespaces) taken **before** the precheck to remove any race; one explicit non-read-only transaction containing exactly the 25 approved statements plus the single `schema_migrations` row, committed together.
- Decision on connection handling: the earlier read-only startup default was deliberately **not** reused for the write transaction. Read phases use explicit `BEGIN READ ONLY`; the DDL phase is its own explicit transaction; validation returns to read-only. Session UTC comes from the application `SET TIME ZONE 'UTC'`, verified before execution; no persistent `ALTER ROLE`/`ALTER DATABASE` and no provisioning or cost change.
- Verified after commit: 10 market tables, 23 indexes, 81 CHECKs, 6 FKs, 10 PKs, 19 `NUMERIC(38,12)`, 1 `NUMERIC(38,18)`, 45 `TIMESTAMPTZ`, 0 inexact numerics, 0 plain `TIMESTAMP`, 0 volume-shaped columns on the mark table, **0 rows in every market table**, no `market_series` insert, `schema_migrations` 3 → 4 with all prior rows byte-identical, pre-existing tables unchanged by set and by bounded row count (limit 200,000 per table, no row payload read). A re-run detected the approved checksum and was a **NO-OP**.
- Honest accounting decided over convenient zeros: the migration **does** mutate objects and **does** add its tracking row, so the receipt reports 1 DDL transaction, 1 commit, 1 rollback and 1 inserted row rather than claiming a zero-mutation run; existing-data safety is claimed **structurally** (no DROP/ALTER/DML against pre-existing objects was issued) plus observed bounded counts, and no stronger claim is made.
- One self-correction recorded: my first post-check flagged `schema_migrations` 3 → 4 as an unexpected change. The checker was wrong, not the outcome — that row is exactly what the approval covers. The checker now allows precisely the authorized insert, the first artefact is preserved unchanged, and a second artefact shows all post-checks passing on re-validation.
- Decision: the one-day backfill stays a **proposal only** (`docs/PHASE4_BACKFILL_1DAY_PLAN.md`), with arithmetic verified as 3,996 logical rows plus an unknown funding count, ≈6 venue requests, and gap/dedupe/resume procedures that never delete, drop or inject rows on a production target. Nothing was downloaded or written, and the 100–197 MiB 90-day band remains arithmetic, not measured.
- Impact: documentation plus one approved schema migration. No source, SQL, configuration, guard or manifest change; no test re-run (code unchanged, previous results reused); no data write anywhere; collector not started; `canTrade=false` still unresolved and undiagnosed; no orders, cancels, leverage, margin, live, paper, AI or Discord control; no Phase 3 change; no commit, push or deletion.

## 2026-12-08 — QTRS-P4-001/BOUNDED-RUNNER/r1 (bounded guard + fixed-window runner)
- Decision: implement the minimal reusable guard extension and bounded backfill runner the evidence review asked for (NMD-01/02), inside Phase 4, with development and isolated local DB tests only. No Neon write, no real backfill, no new approval gate beyond the existing final data-writes gate.
- Authorization model decided: a configuration can never authorize a Neon write. A separate **execution permit** binds the target fingerprint, the exact UTC window, the configuration SHA-256, the approved migration checksum, the budgets, the stream list and an explicit manual-invocation flag; the live pool must match it, the database must prove the applied migration and the full schema, and one exclusive advisory lock in its own namespace admits a single bounded runner. Default denial for Neon and the unmodified `internal/testdb` disposable path are preserved, and no permit exists in the repository.
- Window semantics decided: a bounded run takes an explicit `[from, to)` that must be UTC, aligned to the coarsest aggregated timeframe, fully elapsed and at most one complete UTC day. Nothing may escape it — not an incoming record, not a derived bar, not a gap, not a checkpoint — and a venue row outside the window is discarded rather than stored.
- Resource semantics decided: logical calls, HTTP attempts, retries and pre-charged weight are four different counters, charged at the HTTP attempt itself; a zero ceiling is **invalid** rather than unlimited; the venue weight header is treated as IP-cumulative evidence, never as this run's cost; `Retry-After` is honoured in full and the run stops when the hint cannot fit the deadline. The 0.25 %/≈6-request claim is withdrawn, and the endpoint weight table ships marked **unverified**, so every call is pre-charged at its worst-case tier.
- Honest stopping contract recorded: row, revision, metadata, query, batch, call, attempt, weight and wall-clock ceilings are hard and checked before the work; the relation-growth ceiling is an **estimate** and can overshoot, so it is documented as a monitored estimate rather than a byte-exact limit.
- Gap semantics decided (NMD-07): a refused window is recorded once as `venue_history_unavailable` and not also as a missing bar; an all-empty stream produces a gap-only batch with its own audit row when writes are authorized and a structured unavailability error otherwise; open-interest expected windows are enumerated because the period is fixed, while **funding absence is never a gap**; a later run that supplies the data marks the gap resolved instead of deleting it.
- Row arithmetic corrected: one complete UTC day is **4,410** logical data rows with persisted aggregates (1,440 + 1,440 + ≤288 + 828 + **414** open-interest aggregates) plus an unknown funding count, and **10** `market_series` identities. Audit, watermark, gap and revision rows are counted separately, and one audit row per HTTP request is not a bound.
- Impact: new code and tests, one example configuration, documentation. No Neon connection or write, no real market data stored anywhere, no change to the immutable `0004` SQL or the migration evidence, `canTrade=false` untouched, Phase 3 untouched, archive still PAUSED, WebSocket still DEFERRED and mandatory before Automated Demo Trading, no commit or push.

## 2026-12-09 — QTRS-P4-001/BOUNDED-RUNNER/r2 consolidated correction (review round 1 FAIL)
- Decision: treat the ten failing independent property probes as the specification and correct all nine findings in one authorized round, inside the existing scope. No new approval infrastructure, service, scheduler, workflow, agent or schema was introduced, and the immutable `0004` already applied on Neon was not touched.
- **Durability decided (BR-01):** a minimal local journal, not a distributed system. Its path is derived from the run identity so a restart cannot present itself as fresh; usage is persisted before the work it pays for; and the honest contract is recorded explicitly — **crash resume is NOT supported**, a crash-suspect record fails closed with no refund and no reset, and a cleanly closed run may not execute again. The optional usage file is non-authoritative.
- **Budget semantics decided (BR-02):** ceilings are enforced by in-flight reservations plus an in-transaction re-check of the ACTUAL effect before commit, so an unbudgeted correction rolls the batch back rather than being recorded afterwards. Statements are counted as issued, including BEGIN/COMMIT and preflight, and a rollback refunds nothing. The byte-growth figure stays an explicit estimate; row, batch, call, attempt, weight and wall-clock ceilings are the hard stops.
- **Authorization decided (BR-03/BR-04):** the run identity is an exact structured field, every payload row and gap resolution is validated against the approved window inside the write path, the permit's replay/aggregate/stream/budget fields are all consulted, static target and TLS validation happens before any dial, deadlines apply before the first operation, and every write runs on the connection that provably still holds the exclusive run lock. The permit remains an unsigned invocation manifest: the Owner approval receipt is the authorization source.
- **Weight decided (BR-05):** charged at every HTTP attempt, so a retry cannot be issued on a spent allowance; the endpoint table is declared an unverified conservative model rather than a measured worst case.
- **Gap integrity decided (BR-07):** resolution is scoped to stream, kind and timeframe and requires the supporting stored row, in the same transaction as the repair. Cross-stream certification is impossible, no gap row is ever deleted, and resolution failures surface.
- **Wording corrected (BR-08):** 6 nominal first-pass requests, 42 model weight, up to 12 watermark rows; execution completion separated from source coverage; funding completeness reported UNKNOWN on a full page; the write-enabled configuration hash is explicitly not the shipped example's hash. Claims that outran the code were withdrawn rather than softened.
- Decision on test provenance: the Reviewer's ten independent probes were **adopted into the project** with their assertions unchanged and their provenance hashes recorded, instead of being deleted or rewritten.
- Impact: new code and tests, one documentation revision. No Neon connection or write, no migration rerun, no real market data anywhere, no permit created, no commit or push; `canTrade=false`, Phase 3, archive PAUSED and WebSocket DEFERRED-before-Automated-Demo-Trading all unchanged.

## 2026-12-11 — QTRS-P4-001/BOUNDED-RUNNER/r3 (final-review corrections; Owner authorized one more cycle)
- Decision: correct the seven remaining independent properties and the missing CLI integration in one cycle, inside the existing scope. No new agent, workflow, scheduler, architecture or approval service; no schema change; the immutable 0004 and its migration receipt are untouched.
- Error owned: the r2 receipt listed `cmd/qtrs-market/main.go` as modified while its hash was identical to r1's. The r2 patch never applied, so the reviewed CLI had none of the lifecycle. r3 verifies every edit by hash and by driving the compiled binary, not only library methods.
- **Lifecycle decided (BR-01):** one approval = one execute + ONE approved replay, sharing run, window, journal and cumulative allowance. A repeat execute or a second replay is refused; obtaining a fresh budget by changing the run id or directory is explicitly not a supported path. Journal settlement, close and directory-fsync failures are latched, so a run with uncertain durability can never be reported COMPLETED; crash ambiguity still fails closed and recovery remains a manual, disclosed decision with all partial data and journals preserved.
- **Ceiling semantics decided (BR-02):** the actual effect observed inside a transaction reserves its growth until commit, so concurrent reservations cannot both grow into one allowance; statements are charged before they are issued and refused when spent, with an explicit cleanup policy that never blocks a ROLLBACK or an unlock but records and discloses the overspend; standalone metadata mutations are budgeted like any other write.
- **Binding decided (BR-03):** a derived payload is checked against the aggregate permission independently of the batch header it travels on; a reservation must belong to the active ledger; runtime streams and aggregate choice are reconciled to the manifest before work begins; the configuration is parsed and hashed from one read in the real CLI.
- **Feasibility decided (BR-08):** ceilings must be checkable, so the planner reports the largest batch reservation it will request (1,003 at kline limit 1000) and the proposed ceilings were raised to fit (max_batch_rows 3,200, metadata_rows 6,000, queries 60,000). A full funding page keeps completeness UNKNOWN; execution outcome stays separate from coverage.
- **Test provenance decided:** the suite no longer applies migrations. The opener asserts the applied 0004 checksum read-only, and the idempotency claim rests on its own earlier migration receipt rather than on a repeat execution.
- Impact: code, tests and one documentation revision. No Neon connection or write, no DDL, no migration, no public/Demo request, no real backfill, no permit created, no orders/settings/Phase 3/news/AI/Discord control, no commit or push, no deletion of prior evidence or data. canTrade=false unresolved; archive PAUSED; WebSocket DEFERRED and mandatory before Automated Demo Trading; Phase 3 PAUSED with Schedule OFF; M2 incomplete.

## 2026-12-18 — QTRS-S04-ONLY-001 (EXT-001 restricted scope; Owner card 2843d78d-8a46-4798-aab8-8c4e5c802cd2 approve_s04)
- Decision: bind ONE attended book to stages S0–S4 plus the single N3 recovery launch, with S5 (tunnel and external Discord ingress), S6 and S7 (paid providers) deferred for the whole book, no late upgrade and no second book. See `docs/EXT_S04_ONLY_AMENDMENT.md`.
- **No new approval infrastructure (accepted review condition):** the scope is one immutable `Scope` field inside the attended receipt whose SHA-256 already *is* the package approval identity, plus the reviewed binary. No amendment object, signature service, flag or environment override was added, and an unknown, partial, mixed, padded or case-shifted scope is refused rather than interpreted.
- **Minimal stage-local delta decided:** only the tunnel pin, its expiry and the ingress origin move behind the scope. Target, clock, window, policy, FX, binary, bindings, review, receipt, account, funding acceptance, the whole weight proof loop and the book locks run identically in both scopes. The attended parent helper is verified in the restricted scope by absolute path against the unchanged `parentPin`, so no tunnel JSON is fabricated to satisfy a check.
- **Scope denial decided to sit at each entry point, not at the absence of evidence:** the restricted step allowlist is `inventory, diagnose, books, install-0005, install-0006, no-send, n2-observe, advance, serve`; `advance` walks setup→long→short→recovery only; registration including restoration is refused before the credential variable is read; a signed local interaction receives a fixed refusal before controller dispatch, charged to the existing bounded protocol allowance and degrading to a bare status when spent; paid reservation and request binding are refused.
- **N3 decided as ONE durable reservation** taken after the on-disk catch-up under the shared lock, required to begin at least 15 minutes before the T+120m bound so startup and close-out fit the window. The same bound makes the recovery stage terminal and runs the owned close-out; the protected SHORT and flat fallback are unchanged.
- Budgets, the 5h+15m window, the stage deadlines and the accepted conservative funding control (10 attempts / rolling 300 s shared, UNKNOWN debit and parity accepted as risk) are preserved unchanged.
- Impact: source delta in five files, two focused test files, this amendment. No tunnel, registrar, provider, paid API, credential, service call, SQL, external order, install, schedule or commit. Approval is implementation only: the attended run stays on HOLD pending fresh attendance and Neon prestart evidence. Live OFF, Phase 3 PAUSED, `canTrade=false` unchanged.

## 2026-12-18 — QTRS-S04-ONLY-001 / CORRECTION-r2 (independent review r1 FAIL, one HIGH)
- Finding S04-I1-01 (HIGH, `/Users/usagi/OpenBot/Shared/Transfers/87299420-9eef-4e41-bb9a-2acb1afd155e/REPORT_TH.md`, SHA-256 `414e4454…cb97d5f4`): `BindRun` read the restricted N3 cutoff, the stage and the stage deadline BEFORE taking the durable launch reservation, while the reservation predicate under the book lock re-checked only the count and the package window. Ordinary forward time between the two — a suspended process, a contended lock, an `O_EXCL` replay — therefore let the one N3 slot be taken at or after T+105m, leaving the approved 15-minute headroom unprotected at the real decision point.
- **Decision: the launch decision is the reservation.** `launchable()` now carries the whole predicate (bound scope, stage, restricted cutoff, stage deadline, stage prerequisite) and is evaluated INSIDE `launchReserve()`, i.e. under the book lock after the on-disk catch-up of every replay attempt, reading the clock at that moment. The pre-lock call is retained as an early refusal only. A launch refused at either point consumes no reservation. No approval object, flag, architecture or budget was added, and the full scope keeps its two recovery launches.
- **Also closed, undisclosed by the review:** the same pattern leaked a FULL-SCOPE late launch. The adopted negative control shows the pre-correction tree reserving a `long` launch that crossed T+80m while it waited (`calls=4: a late full-scope launch was reserved`); after the correction it is refused with the slot unspent.
- Test provenance: the Reviewer's three probes were **adopted unchanged** into `internal/mvp/reviewer_s04_independent_test.go` with their source digests recorded. One documented selection: the zip's standalone `probes_test.go` steps its clock after call 2 and PASSES the r1 tree by accident of call order, while the `combined_test.go` overlay the Reviewer actually executed steps it after call 3 and FAILED; the executed alignment is the one adopted. The project-side control additionally sweeps every clock alignment so no future call-order change can hide the defect.
- Impact: one source file (`internal/mvp/ext_guard.go`), two test files, one amendment paragraph. No credential, service call, SQL, order, tunnel, paid call, install, schedule or commit; no change to budgets, window, deadlines or the accepted funding control. The seven historical unrelated failures stay disclosed and untouched. External HOLD, Live OFF, Phase 3 PAUSED.
