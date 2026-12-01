.PHONY: tidy test test-go test-go-integration test-python compose-up compose-down migrate migrate-test serve worker doctor doctor-host venv

tidy:
	go mod tidy

test: test-go test-python

test-go:
	LIVE_TRADING_ENABLED=false go test ./...
	LIVE_TRADING_ENABLED=false go vet ./...

test-go-integration:
	@if [ -z "$$TEST_DATABASE_URL" ]; then echo "TEST_DATABASE_URL is required"; exit 1; fi
	@if [ -z "$$DATABASE_URL" ]; then echo "DATABASE_URL is required to prove separation"; exit 1; fi
	@if [ -z "$$QTRS_TEST_DB_APPROVED_IDENTITY" ]; then echo "QTRS_TEST_DB_APPROVED_IDENTITY is required (provisioned disposable target only)"; exit 1; fi
	@echo "Refusing to run DB-writing integration tests unless independent safety clearance already recorded for this provisioned target."
	@LIVE_TRADING_ENABLED=false go run ./cmd/qtrs migrate --test-db >/dev/null
	LIVE_TRADING_ENABLED=false go test ./internal/storage ./internal/httpserver ./internal/config ./internal/intel ./internal/testdb -count=1
	LIVE_TRADING_ENABLED=false go vet ./...

test-python:
	cd research && .venv/bin/python -m pytest

compose-up:
	docker compose up -d

compose-down:
	docker compose down

migrate:
	LIVE_TRADING_ENABLED=false go run ./cmd/qtrs migrate

migrate-test:
	@if [ -z "$$TEST_DATABASE_URL" ]; then echo "TEST_DATABASE_URL is required"; exit 1; fi
	@if [ -z "$$DATABASE_URL" ]; then echo "DATABASE_URL is required to prove separation"; exit 1; fi
	@if [ -z "$$QTRS_TEST_DB_APPROVED_IDENTITY" ]; then echo "QTRS_TEST_DB_APPROVED_IDENTITY is required (provisioned disposable target only)"; exit 1; fi
	LIVE_TRADING_ENABLED=false go run ./cmd/qtrs migrate --test-db

serve:
	LIVE_TRADING_ENABLED=false go run ./cmd/qtrs serve

worker:
	LIVE_TRADING_ENABLED=false go run ./cmd/qtrs worker --mode research

doctor:
	LIVE_TRADING_ENABLED=false go run ./cmd/qtrs doctor

doctor-host:
	./scripts/doctor.sh

venv:
	cd research && python3 -m venv .venv && .venv/bin/pip install -U pip && .venv/bin/pip install -e ".[dev]"
