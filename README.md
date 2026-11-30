# QTRS — Quantitative Trading Research System

Research-first system for evaluating BTCUSDT Spot signals. Virtual capital only. **Live trading stays disabled.**

Specification: [`docs/QTRS_ROADMAP.md`](docs/QTRS_ROADMAP.md)  
Checklist: [`docs/DEVELOPMENT_CHECKLIST.md`](docs/DEVELOPMENT_CHECKLIST.md)  
Discord secrets: [`docs/DISCORD_WEBHOOK_SETUP.md`](docs/DISCORD_WEBHOOK_SETUP.md)

## Phase 0 status

Project bootstrap: Go CLI/worker, PostgreSQL via Docker Compose, migrations, Python research package, CI, experiment protocol. Market data and models are intentionally not implemented yet.

## Quick start

```bash
cp .env.example .env
docker compose up -d   # Postgres on localhost:5433 (qtrs_dev + qtrs_test)
go mod tidy
go test ./...
go run ./cmd/qtrs migrate
go run ./cmd/qtrs doctor
go run ./cmd/qtrs worker --mode research
```

Compose publishes host port **5433** so it does not collide with another local Postgres on 5432. DSNs are in `.env.example`.

Python research tooling:

```bash
cd research
python3 -m venv .venv
source .venv/bin/activate
pip install -e ".[dev]"
pytest
```

## Safety

- `LIVE_TRADING_ENABLED=false` (env) and `live_trading.enabled: false` (YAML) are required
- No trading API keys, leverage, shorts, or real execution adapters in this scope
- Store timestamps in UTC; report schedules use Asia/Bangkok
- Keep secrets such as `DISCORD_WEBHOOK_URL` out of git

## Layout

Matches the modular monolith in the roadmap: `cmd/qtrs`, `internal/*`, `research/`, `migrations/`, `configs/`, `docs/`.
