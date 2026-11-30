# Development checklist

อัปเดตหลังจบแต่ละ phase และตรวจ exit gate ให้ครบก่อนเริ่ม phase ถัดไป

## Phase 0 — Initialize project

- [x] Git repository, Go module, Python virtual environment, PostgreSQL ด้วย Docker Compose
- [x] Config, logging, migrations, CI (`go test ./...`, Python tests)
- [x] แยก dev/test DB; UTC ภายในระบบ; Asia/Bangkok สำหรับรายงาน
- [x] `LIVE_TRADING_ENABLED=false` และไม่มี execution adapter จริง
- [x] Experiment protocol และ version config

**Exit gate**

- [x] เปิด DB และ worker ได้
- [x] Migrations ทำซ้ำได้
- [x] Tests ผ่าน
- [x] ไม่มี secret ใน Git

**Status:** complete (2026-11-30)

Verified locally:

- `go test ./...`
- `research` pytest (5 passed)
- `qtrs migrate` twice (second run applied nothing)
- `qtrs worker --mode research` heartbeat with `live_trading_enabled=false`

## Phase 1 — Market Data

- [ ] Not started — see `docs/QTRS_ROADMAP.md`
