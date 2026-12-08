# Token-bearing artefact handling — inventory and proposal

**Status: PROPOSED / NOT AUTHORIZED.** Nothing in this document has been executed. **No file was opened, no value was
read, nothing was deleted, no permission was changed under this task, no token was rotated or invalidated, and no
source fix was made.** The inventory below is metadata only (`stat`), gathered without reading file contents.

## 1. Why this exists

The `qtrs session arm` and `qtrs session disarm` verbs print the **full session JSON to stdout, including the
`lifecycle_token` field**. Any routine capture of their output therefore becomes a token-bearing artefact. This was
observed on 2026-12-07 and disclosed in the stop receipt. It is a **CLI output-hygiene issue**. **No** exposure
beyond the local owner-only files **is known** — which is a statement about what was observed, not a finding that the
value is harmless; see §3.3.

## 2. Inventory — metadata only, no values

| Path | Size | Mode | mtime (UTC) | Contains | Role |
|---|---|---|---|---|---|
| `/tmp/qtrs_eid/disarm.out` | 507 B | `-rw-------` (0600) | **2026-12-07T08:50:02Z** | session JSON incl. `lifecycle_token` | evidence of the supervisor's idempotent disarm |
| `/tmp/qtrs_eid/disarm_now.out` | 507 B | `-rw-------` (0600) | **2026-12-07T08:49:55Z** | session JSON incl. `lifecycle_token` | evidence of the directed protective disarm |

Both timestamps are **UTC**. An earlier revision of this table printed the same instants as `15:50:02Z` / `15:49:55Z`,
which were local `+07` values wrongly carrying a `Z` suffix; the instants and the role assignments are unchanged.

Both were already tightened to **0600** at the time of discovery. Neither value appears in any receipt, message,
document or committed file.

**Related, pre-existing and out of scope here** (owner-only, correct by design, listed for completeness —
**not opened**): `…/QTRS/secrets/` holds `qtrs-migrate.env`, `qtrs-producer-cli.env`, `qtrs-reviewer-cli.env`,
`qtrs-scheduler-route.url`, `qtrs-scheduler-webhook.secret`, `qtrs-serve.env`, all mode **0600**. Also
**not opened**: `…/QTRS/session/session.json`, which holds the live `lifecycle_token` by design. Session state was
read elsewhere only through a key-filtered reader that omits that field.

## 3. Proposed handling — each item needs explicit Owner approval

### 3.1 Quarantine and permissions (recommended first step)
Move both `/tmp` captures into a single owner-only quarantine directory under the app-support tree — e.g.
`…/QTRS/evidence-quarantine/20261207/` at mode **0700**, files **0600** — rather than leaving them in `/tmp`, which
is world-readable by default and cleared unpredictably by the OS. **This is a move, not a deletion**, so the evidence
survives; it is still a mutation of evidence location and therefore needs Owner approval and a recorded hash before
and after.

### 3.2 Retention
Recommended: retain until the independent Phase 3 review and the Owner's pause acceptance are complete, then decide.
Two options, Owner's choice:
- **Retain as-is** in quarantine. Zero evidence loss; the token value keeps existing on disk.
- **Replace with a redacted copy** — identical JSON with `lifecycle_token` replaced by a fixed marker, plus the
  SHA-256 of the original file recorded in the receipt — and keep the original only until the Reviewer confirms the
  redaction is faithful. This reduces exposure while preserving verifiability, but it **alters an evidence artefact**
  and so needs explicit approval. Deleting the original without that approval is not proposed.

### 3.3 Lifecycle invalidation / rotation — effects, not a recommendation to act
- The `lifecycle_token` in those captures belongs to session `01M97V0RR8GWRYXQWZSJ4JGA64`, which is already
  **disarmed** with `last_occurrence_utc = null`.
- **Residual authority: UNKNOWN.** What the lifecycle authority (`openbot_main_os_identity`) still permits for a
  **disarmed** session was **not tested** and is **not claimed** in either direction. Being disarmed is not evidence
  that the token is harmless.
- **Effects of rotation or invalidation: equally UNKNOWN and untested.** Rotation would change live state (a new
  session record, possibly a new token) — the class of mutation this task forbids — and would mean the retained
  evidence no longer corresponds to the current session. Acceptable for audit if the receipt records both
  identifiers, but only as a deliberate Owner decision.
- **Risk statement, stated in both directions:** no exposure beyond the local owner-only files is known, **and** the
  token's residual authority is untested — so **urgency can be established neither for nor against**.
  **Containment at 0600 is not a safety finding** and is explicitly not offered as one: it bounds who can read the
  file, not what the value can still do. This document therefore makes **no safety or non-urgency assessment**.
  Rotation remains an Owner decision. No rotation, no invalidation, no deletion, no permission change is performed
  here.

### 3.4 Code fix — deferred by instruction
A durable fix would stop the verbs printing the secret field at all (for example, omit `lifecycle_token` from
human-readable stdout and keep it in the state file only, or add an explicit opt-in flag). **No source change was
made or is proposed for implementation now**; it is recorded as a candidate for a future authorized round, with the
note that it touches runtime output contracts the graph's nodes parse, so it needs its own review.

### 3.5 Operational guidance until a fix exists
Do not redirect `session arm`/`disarm` output into shared or tracked locations; prefer a key-filtered reader for
state checks, as used throughout this task; never paste that output into chat, receipts or issues.

## 4. Explicit approval gate

Any mutation or deletion of a token-bearing evidence artefact — including the quarantine move in §3.1, the redacted
replacement in §3.2, and any rotation or invalidation in §3.3 — **requires explicit future Owner approval**, with
before/after hashes recorded. Until then both files stay where they are, at 0600, unopened.
