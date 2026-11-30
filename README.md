# QTRS — Quantitative Trading Research System

Research-first system for evaluating **BTC/USDT Spot** signals.  
Virtual capital only. **Live trading is disabled.**

## Current phase
**Phase 0 — Project Planning, Documentation, and Schema Validation**  
Master docs are the single source of truth before Phase 1 (Go Backend / PostgreSQL / Docker Foundation).  
Do not start Phase 1 without Project Owner approval. See `docs/QTRS_ROADMAP.md` for the Owner-approved Phase 0–12 sequence.

Code scaffolding (Go / PostgreSQL / Python research) already exists from earlier bootstrap work. That scaffolding is **not** Phase 1 completion and does **not** replace this documentation phase.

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
| [`docs/API_SPECIFICATION.md`](docs/API_SPECIFICATION.md) | Target CLI / interfaces (proposed) |
| [`docs/VALIDATION_CRITERIA.md`](docs/VALIDATION_CRITERIA.md) | Validation gates and metrics |
| [`docs/DISCORD_WEBHOOK_SETUP.md`](docs/DISCORD_WEBHOOK_SETUP.md) | Discord webhook secrets |
| [`docs/DEVELOPMENT_PROGRESS.md`](docs/DEVELOPMENT_PROGRESS.md) | Progress source of truth |
| [`docs/DECISION_LOG.md`](docs/DECISION_LOG.md) | Decision log |
| [`docs/EXPERIMENT_PROTOCOL.md`](docs/EXPERIMENT_PROTOCOL.md) | Experiment protocol |

`docs/DEVELOPMENT_PROGRESS.md` is the status source of truth for phase completion claims.

## Research scope (summary)
- Signal interval: 15m
- Primary prediction horizon: 1h (4 × 15m bars)
- Additional research horizons: 15m and 4h
- Virtual capital: 1,000 THB (FX rate recorded at simulation start)
- Investigate whether **selected** predictions can reach validated 80–90% accuracy — do not assume this is achievable
- Stack: Go, PostgreSQL, Python, Next.js, Docker Compose, Binance Public API, OpenBot, Discord Webhook

## Quick start (local scaffolding only)
Not part of Phase 0 documentation work. Run only when the Project Owner authorizes local environment use.

```bash
cp .env.example .env
docker compose up -d
go test ./...
go run ./cmd/qtrs migrate
go run ./cmd/qtrs doctor
go run ./cmd/qtrs worker --mode research
```

## Safety
- `LIVE_TRADING_ENABLED=false` and `live_trading.enabled: false`
- No trading API keys, leverage, or shorts in this scope
- Store timestamps in UTC; report schedules use Asia/Bangkok
- Keep `DISCORD_WEBHOOK_URL` out of git
