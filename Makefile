.PHONY: tidy test test-go test-python compose-up compose-down migrate worker doctor venv

tidy:
	go mod tidy

test: test-go test-python

test-go:
	LIVE_TRADING_ENABLED=false go test ./...

test-python:
	cd research && .venv/bin/pytest

compose-up:
	docker compose up -d

compose-down:
	docker compose down

migrate:
	LIVE_TRADING_ENABLED=false go run ./cmd/qtrs migrate

worker:
	LIVE_TRADING_ENABLED=false go run ./cmd/qtrs worker --mode research

doctor:
	LIVE_TRADING_ENABLED=false go run ./cmd/qtrs doctor

venv:
	cd research && python3 -m venv .venv && .venv/bin/pip install -U pip && .venv/bin/pip install -e ".[dev]"
