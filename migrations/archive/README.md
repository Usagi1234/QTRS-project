# migrations/archive — frozen bytes, never applied

This directory holds the EXACT, UNCHANGED bytes of a pinned schema draft that
has been replaced, so the hash an earlier evidence package pinned stays
verifiable after the live draft moves on. Nothing here is ever applied, and
nothing here is discovered by the directory migrator: `internal/storage`
reads `migrations/sql/` only.

| File | SHA-256 | What it is |
|---|---|---|
| `0005_demo_mvp_draft_btc_47e2b218.sql` | `47e2b21837104647f61a39eebf14a4ee69bd7088a4f2afc8d6f422659ea85fdd` | the Demo MVP schema draft as pinned for the BTCUSDT PERPETUAL rounds, referenced by the r6 and r7 external-trial evidence. Replaced by the fresh `migrations/drafts/0005_demo_mvp_draft.sql` when the active asset became XAUUSDT TRADIFI_PERPETUAL. |

Why the bytes are archived instead of commented out: the installer at
`internal/mvp/ext_recording.go` pins the file's SHA-256, accepts only
`CREATE TABLE/INDEX IF NOT EXISTS demo_` statements and requires an exact
statement count. Any byte change — a comment included — breaks the pin, so an
old pin can only be preserved as a separate copy of the original bytes.

Verify with:

    shasum -a 256 migrations/archive/0005_demo_mvp_draft_btc_47e2b218.sql
