# Private runtime draft copies (NOT installed by APR-007 stage1)

Target install paths after later runtime approval (C):
- `~/Library/Application Support/QTRS/config/research.yaml` (0600)
- `~/Library/Application Support/QTRS/config/assets.yaml` (0600)
- Set absolute `QTRS_CONFIG` / `QTRS_ASSETS_CONFIG` / `QTRS_MIGRATIONS_DIR` in `secrets/qtrs-serve.env` (0600)

These copies under `ops/runtime-draft/config/` are source drafts only. Stage1 does not copy into Application Support or load LaunchAgent.
