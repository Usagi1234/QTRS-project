# EXT-001 — S04_ONLY Scope Amendment (binding)

Package: QTRS-S04-ONLY-001
Applies to: the EXT-001 attended rehearsal package `qtrs-demo-ext-r2`
Approved manifest (unchanged): `3afb35ed2491efbc377421ec9a053d67beecc0fe4bddf842c954baba841319be`
Owner approval: ask_ui `2843d78d-8a46-4798-aab8-8c4e5c802cd2`, action `approve_s04`
Status: IMPLEMENTED FOR INDEPENDENT REVIEW. The run itself is still on HOLD.

## 1. What the Owner approved

ONE attended book may be run under a restricted scope covering stages **S0–S4**
plus the single **N3 recovery launch**. Stages **S5 (tunnel and external Discord
ingress), S6 and S7 (paid providers) are deferred for the WHOLE book**. There is
no late upgrade: a book that opens under this scope can never acquire the
deferred capability, and a second book is not approved.

## 2. How the scope is bound (no new approval infrastructure)

The scope is a single immutable field, `Scope`, inside the attended **RunGuard
receipt**. The SHA-256 of that receipt file *is* the package approval identity
(`digest(receipt) == book.id`), so the scope cannot be edited, widened or
removed for the life of the book, and it cannot be overridden by a flag or an
environment variable. No amendment object, signature service or approval record
was added.

| Field | Full scope (original) | `S04_ONLY` |
|---|---|---|
| `Scope` | empty | exactly `S04_ONLY` |
| `ParentHelper` | must be empty | absolute path, verified against `parentPin` |
| `Origin`, `PreviousEndpoint`, `TunnelProof` | required as before | must be empty |
| `TunnelExpiry` | required as before | must be zero |
| `Providers` | as before | must be empty |

Anything else — an unknown, partial, mixed, padded or case-shifted scope value, a
restricted receipt carrying tunnel or provider evidence, a missing or unpinned
parent helper, or a full-scope receipt carrying `ParentHelper` — is **refused**,
not interpreted.

## 3. What changes at run time

```
receipt ──► BindRun ──► common checks: target, clock, window, policy, FX,
                        binary, bindings, review, receipt, account, funding
                        acceptance, EVERY weight proof, book locks   (unchanged)
                 │
                 ├── Scope empty ──► tunnel pin + expiry + ingress origin, then
                 │                   the original step set            (unchanged)
                 └── S04_ONLY  ──► step allowlist only:
                                   inventory, diagnose, books,
                                   install-0005, install-0006, no-send,
                                   n2-observe, advance, serve
```

1. **Step allowlist.** A restricted book binds only the nine steps above. The
   registrar and endpoint steps are not in the set.
2. **Stage order.** `advance` walks `setup → long → short → recovery` only.
   `preflight`, `ai` and a synthesized `closed` are unreachable.
3. **One N3 launch.** The recovery stage reserves **one** `serve` launch instead
   of two, and it must begin at least **15 minutes** (`extS04LaunchHeadroom`)
   before the **T+120m** bound, so startup and close-out fit inside the window.
   The same bound makes the recovery stage terminal and runs the owned
   close-out, with the protected SHORT and flat fallback unchanged.
   The whole launch decision — bound scope, stage, the restricted cutoff, the
   stage deadline and the count — is taken **inside** the locked, replayed
   durable reservation (`launchable` evaluated within `launchReserve`), reading
   the clock at that moment. The check before the lock is an early refusal only,
   because ordinary forward time and another handle can both intervene between
   the two. A launch refused at either point consumes no reservation.
   *(r2 correction of independent finding S04-I1-01.)*
4. **External effects refused at their own entry points**, not merely left
   without evidence: registration (including restoration) is refused before the
   credential variable is read; a signed, well-formed local interaction gets a
   fixed refusal before any controller dispatch, charged to the existing bounded
   protocol allowance and degrading to a bare status code when that allowance is
   spent; paid provider reservation and request binding are refused.
5. **Local precheck.** `qtrs-demo ext open` reads the receipt scope before the
   book exists, so a receipt this binary cannot bind produces no package at all.
   It grants nothing: every step still binds the full receipt.

## 4. Preserved unchanged

5h window + 15m close-out grace; stage deadlines long +80m, short +110m,
preflight +155m; 60 venue mutations including 12 safety; SQL 20,000; writes
10,000; audit 3,000; connections 32; demo 12,000; public 3,000; ws 8; discord
120; protocol 64. The conservative funding control (10 attempts / rolling 300 s
shared across `fundingRate` and `fundingInfo`, UNKNOWN debit and parity accepted
as risk) and its acceptance pin are untouched. The immutable migrations, the
approved target, `canTrade=false`, Live OFF and Phase 3 PAUSED are untouched.

## 5. Explicitly NOT part of this amendment

No tunnel, no registrar or external Discord ingress, no registrar provider, no
paid API, no new book, no late upgrade, no budget change, no schema change, no
schedule, no commit. **Approval is implementation only.** The actual attended
run remains on HOLD pending fresh attendance and Neon prestart evidence.
