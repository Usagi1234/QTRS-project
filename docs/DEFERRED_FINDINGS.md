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
| Status | **RESOLVED** under Phase 2 closeout QTRS-P2-001/r3 (APR-004). Implemented runtime under r1; final Reviewer PASS / Owner acceptance recorded. |

## N2 — Conflicting horizon aliases (LOW)

| Field | Value |
|---|---|
| Actual impact | Legacy `impact_by_horizon` and `impact_direction_by_horizon` can both appear with conflicting direction values. |
| Why deferrable for Phase 1 | No ingest/runtime consumers in Phase 1. Ambiguity matters at Phase 2 normalization and Phase 8 feature use. |
| Target phase / task | **Phase 2**: forbid simultaneous conflicting aliases (prefer `impact_direction_by_horizon` only; deprecate or reject `impact_by_horizon` when both present). |
| Acceptance | Schema/`allOf` or runtime rejects conflicting pair; fixture tests pass; Reviewer verifies. |
| Status | **RESOLVED** under Phase 2 closeout QTRS-P2-001/r3 (APR-004). Implemented runtime under r1; final Reviewer PASS / Owner acceptance recorded. |

## L2 — `UPSTREAM_REVIEW` qualifier documentation (PARTIALLY_RESOLVED / LOW)

| Field | Value |
|---|---|
| Actual impact | Schema allows `source_verification.qualifier=UPSTREAM_REVIEW`, but prose in `DATA_CONTRACT.md` does not fully document that enum value. Risk is documentation drift, not Phase 1 runtime failure. |
| Why deferrable for Phase 1 | Documentation completeness for ingest contract; Phase 1 does not implement ingest. |
| Target phase / task | **Phase 0 follow-up doc patch** preferred before Phase 2 start, or **Phase 2** docs+schema sync if still open. |
| Acceptance | `DATA_CONTRACT.md` §7 lists `UPSTREAM_REVIEW` with meaning; schema and docs match; Reviewer verifies. |
| Status | **RESOLVED** under Phase 2 closeout QTRS-P2-001/r3 (APR-004). Documented under r1; final Reviewer PASS / Owner acceptance recorded. |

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

---

## Phase 1 Reviewer LOW findings (QTRS-P1-001/r1)

Authorized under **QTRS-P1-001-CLOSE** (2026-12-01).  
Owner explicitly accepted QTRS-P1-001 revision r1 as Phase 1 **DONE**, accepted independent Reviewer **PASS**, and recorded the four LOW findings below as deferred technical debt (**DEFERRED**, not RESOLVED).  
Finding IDs, severity (**LOW**), `blocking=false`, and description text are preserved verbatim from the original Reviewer payload.  
Recommendations below are **mitigation guidance only** — they are **not** authorization to start remediation work.

### RV-P1-001 — Migrator.IsCurrent DDL on readiness/doctor (LOW, blocking=false)

| Field | Value |
|---|---|
| Description (verbatim) | Migrator.IsCurrent (used by /readyz and doctor) calls ensureTable, i.e. CREATE TABLE IF NOT EXISTS schema_migrations. Readiness/doctor can therefore execute DDL on a fresh database, which slightly contradicts 'doctor without mutating'. No migrations are applied. Recommend a read-only to_regclass check in IsCurrent. |
| Risk | On a fresh database, `/readyz` or `doctor` may create `schema_migrations` even when the operator expects a fully read-only probe. No migration versions are applied by this path, but least-privilege / read-only operational roles can still fail or leave an unexpected empty bookkeeping table. |
| Recommended mitigation | Change `IsCurrent` to a read-only existence check (e.g. `to_regclass`) without `CREATE TABLE`. |
| Recommended timing | Before read-only or least-privilege operational database use. |
| Owner deferral | Accepted as deferred technical debt under QTRS-P1-001-CLOSE. |
| Status | **DEFERRED** (not RESOLVED) |

### RV-P1-002 — Dev/test isolation keyed on literal `qtrs_dev` (LOW, blocking=false)

| Field | Value |
|---|---|
| Description (verbatim) | Dev/test isolation keys on the literal database name 'qtrs_dev' (config, storage tests, Makefile). If POSTGRES_DB is changed, identical dev/test DSNs are not rejected. Recommend comparing against the actual DATABASE_URL database name. |
| Risk | If `POSTGRES_DB` / the development database name is renamed away from `qtrs_dev`, identical `DATABASE_URL` and `TEST_DATABASE_URL` values may not be rejected. Destructive or integration tests could then target a valuable or production-like development database. Current isolation does **not** fully protect renamed development databases. |
| Recommended mitigation | Compare `TEST_DATABASE_URL` against the actual database name parsed from `DATABASE_URL` (not only the literal string `qtrs_dev`). |
| Recommended timing | **Highest-priority deferred debt.** Strengthen before using valuable or production-like datasets, and before destructive integration testing against renamed development databases. |
| Owner deferral | Accepted as deferred technical debt under QTRS-P1-001-CLOSE. Owner prioritizes strengthening test database isolation before valuable/production-like datasets. |
| Status | **SUPERSEDED** by QTRS-P2-001/r2 isolation hardening (explicit disposable-target approval + connected-identity checks; shared `*_test` exception removed). Historical r1 note retained. |

### RV-P1-003 — Compose weak default `POSTGRES_PASSWORD` (LOW, blocking=false)

| Field | Value |
|---|---|
| Description (verbatim) | compose.yaml falls back to POSTGRES_PASSWORD 'qtrs' when .env is absent. Loopback-only and dev-only, not a real secret, but a weak default. Recommend requiring the variable (${POSTGRES_PASSWORD:?}). |
| Risk | Absent `.env`, Compose starts with a weak well-known default password. Acceptable only for disposable local loopback use; unsafe for shared, non-local, or non-disposable deployments. |
| Recommended mitigation | Require the variable explicitly (`${POSTGRES_PASSWORD:?}`) so Compose fails closed when unset. |
| Recommended timing | Before non-disposable, shared, or non-local deployment. |
| Owner deferral | Accepted as deferred technical debt under QTRS-P1-001-CLOSE. |
| Status | **DEFERRED** (not RESOLVED) |

## Phase 2 Reviewer findings (QTRS-P2-001/r1 → r2)

Source: Independent Reviewer FAIL on QTRS-P2-001/r1. Finding IDs, severity, `blocking`, and description text below are preserved from the Reviewer payload.  
QTRS-P2-001/r2 corrects RV-P2-001..004. QTRS-P2-001/r3 + Owner APR-004 close Phase 2 with RV-P2-002 **RESOLVED**. RV-P2-005 and RV-P2-006 remain deferred debt (not implemented; unchanged descriptions/risks/timing below).

### RV-P2-001 — Nested unknown fields accepted (HIGH, blocking=true) — targeted in r2

| Field | Value |
|---|---|
| Description (verbatim) | Files: internal/intel/validate.go, internal/intel/types.go. Runtime validation rejects unknown fields only at top level; unknown fields inside items, producer and source_verification are silently accepted (schema additionalProperties=false rejects them). Evidence: differential probe cases 01-03 and live POST 201. Impact: canonical schema is not enforced as structural source of truth; Developer evidence 'unknown fields covered' is inaccurate. Fix: strict decoding (DisallowUnknownFields or allow-list) at every object level, plus tests, then quarantine. |
| Status | **RESOLVED** (CORRECTED in QTRS-P2-001/r2; r3 final Reviewer confirmed no regression). |

### RV-P2-002 — Test DB guard accepts non-test targets (HIGH, blocking=true) — targeted in r2/r3

| Field | Value |
|---|---|
| Description (verbatim) | Files: internal/config/config.go RequireIsolatedTestDatabase, internal/storage/migrate_test.go mirror, Makefile. Guard accepts any non-qtrs_dev test target when DATABASE_URL is unset, and any differently named non-test DB (e.g. qtrs_prod) when set. Tests then TRUNCATE intel tables CASCADE. Plan step 3 required an explicitly isolated test target; Owner prioritized this. Fix: require explicit *_test (or allow-listed) test DB name always, reject when it equals dev, and fail closed when DATABASE_URL is unset. |
| Status | **RESOLVED** under QTRS-P2-001/r3 (Owner APR-004). Final Reviewer **PASS** verified provisioning-owned marker + least-privilege runner + live TCP endpoint + advisory lock on the approved disposable target; RV-P2-001/003/004 remain RESOLVED without regression. L4 current-manifest gap for the accepted implementation snapshot is also RESOLVED (`artifacts/QTRS-P2-001/r3/sha256_manifest_current.json` = `8a14ea35…a1d7`; that snapshot does not cover post-acceptance documentation edits). |

### RV-P2-003 — Unbounded reviewed_at / feature_available_at look-ahead (MEDIUM, blocking=false) — targeted in r2

| Field | Value |
|---|---|
| Description (verbatim) | Files: internal/intel/repository.go ApplyReviewerRevision, docs/DATA_CONTRACT.md 7.7. reviewed_at is reviewer-supplied and unbounded (past or future). feature_available_at=max(received_at,reviewed_at) can predate revision_available_at, so a backtest using feature_available_at<=as_of could see a verification before it existed (look-ahead). No feature builders exist yet (Phase 8), so no current leakage. Fix before Phase 8: bound reviewed_at to [received_at, now] and/or define feature_available_at>=revision_available_at, with Owner contract decision. |
| Status | **RESOLVED** (CORRECTED in QTRS-P2-001/r2; r3 final Reviewer confirmed no regression). |

### RV-P2-004 — Producer REJECTED / reviewer fields stored (MEDIUM, blocking=false) — targeted in r2

| Field | Value |
|---|---|
| Description (verbatim) | File: internal/intel/validate.go. Producer ingest accepts verification_status=REJECTED and stores producer-supplied reviewer and reviewed_at in normalized columns. No feature authority is granted, but audit fields can show a Reviewer name that did not review. Fix: null or reject reviewer/reviewed_at and Reviewer-only verification decisions on producer ingest, or store them as producer claims. |
| Status | **RESOLVED** (CORRECTED in QTRS-P2-001/r2; r3 final Reviewer confirmed no regression). |

### RV-P2-005 — Concurrent same-event revision_no race (MEDIUM, blocking=false) — CODE REMEDIATED (pending Reviewer DB verification)

| Field | Value |
|---|---|
| Description (verbatim) | File: internal/intel/repository.go upsertItem. Concurrent distinct reports touching the same event_id race on revision_no; 4/8 returned 500. Atomicity holds (no partial rows), but valid submissions fail. Fix: lock per event_id (advisory lock or SELECT ... FOR UPDATE on a parent row) or retry on unique violation; add a test. |
| Risk | Under concurrent distinct producers updating one event_id, some valid requests may receive 500 even though transactions roll back cleanly. |
| Recommended mitigation | Per-event lock or unique-violation retry before automated Phase 3 news collection becomes operational. |
| Recommended timing | Before automated Phase 3 news collection becomes operational. |
| Status | **CODE REMEDIATED in QTRS-P3-001/r1** (`LockEventIDs` + `FOR UPDATE` + contention→503). Disposable concurrent writing suite remains **NOT_RUN** until separate write clearance; Reviewer must independently verify before treating as RESOLVED. |

### RV-P2-006 — Sanitized 500 logging / related-asset lookup (LOW, blocking=false) — DEFERRED

| Field | Value |
|---|---|
| Description (verbatim) | File: internal/httpserver/intel.go. Internal 500 errors are logged only as INFO request lines without a sanitized cause, hindering diagnosis. Also AllowsRelatedAsset accepts any nonempty token without registry lookup (documented as permitted metadata). Fix: log sanitized error class at ERROR level. |
| Risk | Operators lack a sanitized error class for internal failures; diagnosis is harder while secret-safe logging is preserved. |
| Recommended mitigation | Log sanitized error class at ERROR while keeping secret-safe logging; related-asset registry tightening is optional/docs-aligned. |
| Recommended timing | While preserving sanitized errors and secret-safe logging; non-blocking for Phase 2 close. |
| Status | **DEFERRED** (not implemented in r2) |

### RV-P1-004 — Revision r1 uncommitted / hash-identified (LOW, blocking=false)

| Field | Value |
|---|---|
| Description (verbatim) | Revision r1 is uncommitted (working-tree changes plus untracked internal/httpserver and scripts/doctor.sh); it is identifiable only by the artifact hashes above. |
| Risk | Accepted implementation identity depends on artifact hashes rather than a git commit. History and bisectability remain incomplete until a separately Owner-authorized commit lands. |
| Recommended mitigation | Commit the accepted working tree under a separate Owner authorization; retain hash-based identity until then. |
| Recommended timing | At the next separately Owner-authorized commit. Hash-based identity remains authoritative meanwhile. |
| Owner deferral | Accepted as deferred technical debt under QTRS-P1-001-CLOSE. This closeout does **not** authorize commit or push. |
| Status | **DEFERRED** (not RESOLVED) |

### RV-P2-R2-001 — Non-strict revision JSON decode (LOW, blocking=false) — DEFERRED

| Field | Value |
|---|---|
| Description (attributed summary) | Recovered by independent Reviewer from saved r2 evidence (`tmp/p2r2/review_QTRS-P2-001_r2.json`) and recorded under APR-004 DOC-1. The revision endpoint (`internal/httpserver/intel.go` handleIntelRevision) decodes the request body with non-strict `json.Unmarshal`, so unknown or forged fields (for example reviewer / received_at / revision_available_at / feature_available_at and case variants) are silently ignored instead of rejected. Credential identity and backend-owned timestamps still govern, so no authority impact was observed; the gap is weaker malformed-input feedback and contract strictness. Live r3 review again saw forged fields ignored while backend values were stored. |
| Risk | Callers may believe forged or unknown revision fields were accepted; diagnostics and contract strictness are weaker even though authorization remains credential- and backend-time-based. |
| Recommended mitigation | `DisallowUnknownFields` or a revision-specific schema, plus tests. Actual implementation is **not** authorized by APR-004 / DOC-1. |
| Recommended timing | Future separately authorized hardening/docs follow-up. Not a Phase 3 gate. (No original deadline was specified in the recovered Reviewer source.) |
| Provenance | Owner already accepted deferral of RV-P2-R2-001 under APR-004. DOC-1 bookkeeping is addressed by recording this entry; the underlying finding remains **DEFERRED** (not RESOLVED). |
| Status | **DEFERRED** (NOT RESOLVED) |

### P4-DEF-001 — Archive (`data.binance.vision`) ingest PAUSED by the Owner (MEDIUM, blocking=false)

| Field | Value |
|---|---|
| Description | Bulk archive ingest with checksum verification was part of the Phase 4 idea space and is **not implemented**. The Owner **PAUSED** it on 2026-12-08 when accepting the REST foundation subset. |
| Current state | No archive object was ever downloaded, no checksum verified, no archive code path exists. Historical coverage is obtained from bounded public REST instead, which was measured available at −90 days for 1m trade and 1m mark candles. |
| Risk while paused | Large historical backfills over REST cost many more requests than archive files, and archive checksums would give an independent integrity cross-check that REST alone does not. Neither is needed for the currently approved scope. |
| Recommended mitigation | Revisit only if a backfill materially larger than 90 days, or an independent integrity cross-check, becomes a requirement. |
| Recommended timing | **Paused — no scheduled date.** Resuming requires a separate Owner decision. |
| Status | **PAUSED / DEFERRED** (not implemented, not cancelled) |

### P4-DEF-002 — Closed-candle WebSocket stream DEFERRED, mandatory gate before Automated Demo Trading (HIGH for that later gate, blocking=false now)

| Field | Value |
|---|---|
| Description | The original Phase 4 plan required a closed-candle WebSocket stream. It is **not implemented**: the delivered collector uses bounded public REST backfill plus incremental polling, which satisfies the latest-OHLCV and cadence collection requirements of the accepted subset. |
| Owner decision (2026-12-08) | **DEFERRED, not deleted and not optional.** It is recorded as a **mandatory gate that must be met BEFORE Automated Demo Trading** begins. |
| Risk while deferred | Polling adds latency between a bar closing and the row being available, and consumes request budget that a stream would not. For research and backfill this is acceptable; for automated execution timing it is not, which is exactly why it gates Automated Demo Trading. |
| Recommended mitigation | Implement a minimal closed-candle WebSocket client for `BTCUSDT` USDⓈ-M (public stream only, no credentials), reusing the existing identity, finality and gap model, with `ws_public` already present as a source kind in the schema. |
| Recommended timing | **Before Automated Demo Trading.** Not required for the accepted REST foundation subset, not scheduled here, and no later phase is pre-authorized by this entry. |
| Status | **DEFERRED — MANDATORY PRE-CONDITION for Automated Demo Trading** (not RESOLVED, not cancelled) |

### P4-DEF-003 — Project-wide `./...` build and CI blocked by retained Phase 3 evidence (MEDIUM, blocking=false for Phase 4)

| Field | Value |
|---|---|
| Description | `go build ./...` and `go vet ./...` fail before compiling anything, because stray `.go` copies inside `artifacts/QTRS-P3-001/r1/evidence-freeze-20261202T072625Z-apr016-STOP/before_copies` are part of the module (`found packages main … and delivery …`). `Makefile` and `.github/workflows/ci.yml` both use `./...`, so project-wide CI cannot run. |
| Provenance | **Pre-existing**, caused by the retained Phase 3 evidence freeze, not by Phase 4. |
| Risk | No module-wide guarantee exists; Phase 4 verification is target-scoped (`./internal/market/`, `./cmd/qtrs-market/`) and no `./...` pass is claimed anywhere. |
| Recommended mitigation | Move or rename those copies so they are not Go files. **Not done here:** they are evidence, so touching them is an **Owner decision**. |
| Status | **DEFERRED** (documented, deliberately untouched) |
