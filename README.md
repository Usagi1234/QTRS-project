# QTRS — Quantitative Trading Research System

Research-first system for evaluating **BTC/USDT Spot** signals.  
Virtual capital only. **Live trading is disabled.**

## Current phase
**Phase 1 — Go Backend / PostgreSQL / Docker Foundation** is **DONE** / **OWNER_APPROVED** / **CLOSED** (QTRS-P1-001-CLOSE; accepted implementation QTRS-P1-001/r1).  
Phase 0 documentation/schema acceptance remains **DONE**.  
**Phase 2 — News Intelligence Ingestion API** is **DONE** / **OWNER_APPROVED** / **CLOSED** (QTRS-P2-001/r3; Owner APR-004). **Phase 3** is **NOT_READY** / **PAUSED** as of 2026-12-07 under an Owner-authorized pause — **not accepted and not closed**. Schedule is **OFF** and the producer session is **disarmed**; source, applied workflow revision 66 and all evidence are preserved. End-to-end news ingestion was never proven. A **proposal** to start Phase 4 without Phase 3 acceptance is in `docs/PHASE4_MARKET_DATA_PROPOSAL.md` (**PROPOSED / IMPLEMENTATION_NOT_AUTHORIZED** — not approved). RV-P2-005 is code-remediated pending Reviewer DB verification; RV-P2-006 remains deferred.  
See `docs/DEVELOPMENT_PROGRESS.md` for status claims and `docs/QTRS_ROADMAP.md` for the Owner-approved Phase 0–12 sequence. Deferred debt: `docs/DEFERRED_FINDINGS.md`.

## Primary docs
| Document | Purpose |
|---|---|
| [`AGENTS.md`](AGENTS.md) | Standing multi-agent rules |
| [`docs/PROJECT_VISION.md`](docs/PROJECT_VISION.md) | Vision and mission |
| [`docs/REQUIREMENTS.md`](docs/REQUIREMENTS.md) | Functional / non-functional requirements |
| [`docs/SYSTEM_ARCHITECTURE.md`](docs/SYSTEM_ARCHITECTURE.md) | Architecture |
| [`docs/QTRS_ROADMAP.md`](docs/QTRS_ROADMAP.md) | Phase plan |
| [`docs/AI_AGENT_WORKFLOW.md`](docs/AI_AGENT_WORKFLOW.md) | OpenBot agent workflow |
| [`docs/DATA_CONTRACT.md`](docs/DATA_CONTRACT.md) | Data contracts |
| [`docs/DATABASE_DESIGN.md`](docs/DATABASE_DESIGN.md) | Logical database design |
| [`docs/API_SPECIFICATION.md`](docs/API_SPECIFICATION.md) | CLI / HTTP interfaces |
| [`docs/VALIDATION_CRITERIA.md`](docs/VALIDATION_CRITERIA.md) | Validation gates and metrics |
| [`docs/DISCORD_WEBHOOK_SETUP.md`](docs/DISCORD_WEBHOOK_SETUP.md) | Discord webhook secrets |
| [`docs/DEVELOPMENT_PROGRESS.md`](docs/DEVELOPMENT_PROGRESS.md) | Progress source of truth |
| [`docs/DECISION_LOG.md`](docs/DECISION_LOG.md) | Decision log |
| [`docs/DEFERRED_FINDINGS.md`](docs/DEFERRED_FINDINGS.md) | Deferred findings / technical debt |
| [`docs/EXPERIMENT_PROTOCOL.md`](docs/EXPERIMENT_PROTOCOL.md) | Experiment protocol |

`docs/DEVELOPMENT_PROGRESS.md` is the status source of truth for phase completion claims.

## Research scope (summary)
- Signal interval: 15m
- Primary prediction horizon: 1h (4 × 15m bars)
- Additional research horizons: 15m and 4h
- Virtual capital: 1,000 THB (FX rate recorded at simulation start)
- Investigate whether **selected** predictions can reach validated 80–90% accuracy — do not assume this is achievable
- Stack: Go, PostgreSQL, Python, Next.js, Docker Compose, Binance Public API, OpenBot, Discord Webhook

## Local bring-up (Phase 1)
The Go process does **not** load `.env` automatically. Export variables in the shell first (`set -a; source .env; set +a`, or equivalent).

Compose maps container port **5432** to a loopback-only host port via `POSTGRES_HOST_PORT` (Compose default remains **5433**).  
`DATABASE_URL` / `TEST_DATABASE_URL` host ports must match the Postgres you actually use. Do not silently switch targets. Preserve existing Compose volumes; changing credentials in `.env` does not reset an existing volume.

### Mode A — existing host Postgres on `127.0.0.1:5433`
Use when a host Postgres instance already occupies `5433` (Reviewer/Developer migrate/serve/doctor evidence used this path). **Do not** start Compose on the same host port.

```bash
cp .env.example .env   # if needed; edit local credentials (placeholders only in git)
# Example matched exports (credential placeholders — replace locally):
# POSTGRES_HOST_PORT=5433
# DATABASE_URL=postgres://USER:PASSWORD@127.0.0.1:5433/qtrs_dev?sslmode=disable
# TEST_DATABASE_URL=postgres://USER:PASSWORD@127.0.0.1:5433/qtrs_test?sslmode=disable
set -a; source .env; set +a
# Do not run: docker compose up -d   # would collide if host port 5433 is already taken
go run ./cmd/qtrs migrate
go run ./cmd/qtrs migrate --test-db
go run ./cmd/qtrs doctor
go run ./cmd/qtrs serve # HTTP_ADDR default 127.0.0.1:8080
```

### Mode B — Compose on alternate host port `55433` (collision avoidance)
Use when host `5433` is already occupied. Compose was demonstrated on `127.0.0.1:55433` without deleting volumes. Container internal port remains **5432**. Match all three settings:

```bash
cp .env.example .env   # if needed; edit local credentials
# Required matched settings for this mode (credential placeholders — replace locally):
# POSTGRES_HOST_PORT=55433
# DATABASE_URL=postgres://USER:PASSWORD@127.0.0.1:55433/qtrs_dev?sslmode=disable
# TEST_DATABASE_URL=postgres://USER:PASSWORD@127.0.0.1:55433/qtrs_test?sslmode=disable
set -a; source .env; set +a
docker compose up -d   # publishes 127.0.0.1:55433 -> container 5432 when POSTGRES_HOST_PORT=55433
go run ./cmd/qtrs migrate
go run ./cmd/qtrs migrate --test-db
go run ./cmd/qtrs doctor
go run ./cmd/qtrs serve
```

A generic `docker compose up -d` with the default `POSTGRES_HOST_PORT=5433` **risks colliding** with an existing host listener on `5433`. Prefer Mode A or Mode B explicitly.

Useful checks:

```bash
curl -s http://127.0.0.1:8080/healthz
curl -s http://127.0.0.1:8080/readyz
LIVE_TRADING_ENABLED=false go test ./...
LIVE_TRADING_ENABLED=false go vet ./...
cd research && .venv/bin/python -m pytest
./scripts/doctor.sh
```

Notes:
- Integration writes require `DATABASE_URL`, `TEST_DATABASE_URL`, and `QTRS_TEST_DB_APPROVED_IDENTITY=host:port/database/user` for a Owner-provisioned disposable target with `qtrs_isolation.disposable_marker` (see `scripts/provision-test-db.sql`). A `*_test` suffix and matching env identity alone are never authorization. The guard rejects reserved/template/development targets, verifies connected identity + marker ownership/permissions, and holds an advisory lock before migrate/`TRUNCATE`.
- Changing Compose credentials in `.env` does **not** reset an existing Docker volume; do not delete volumes to “fix” auth.
- Shutdown: send SIGINT/SIGTERM to `qtrs serve`; readiness becomes unavailable while requests drain within `HTTP_SHUTDOWN_TIMEOUT`.

## Safety
- `LIVE_TRADING_ENABLED=false` and `live_trading.enabled: false` (invalid or enabling values are rejected)
- No trading API keys, leverage, or shorts in this scope
- Store timestamps in UTC; report schedules use Asia/Bangkok
- Keep `DISCORD_WEBHOOK_URL` and real Compose passwords out of git
