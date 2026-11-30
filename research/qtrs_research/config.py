"""Load and validate research YAML for Python tooling."""

from __future__ import annotations

from pathlib import Path
from typing import Any

import yaml

REPORT_TIMEZONE = "Asia/Bangkok"
STORAGE_TIMEZONE = "UTC"


class ConfigError(ValueError):
    """Raised when research config violates Phase 0 safety rules."""


def load_research_config(path: str | Path) -> dict[str, Any]:
    config_path = Path(path)
    with config_path.open("r", encoding="utf-8") as handle:
        data = yaml.safe_load(handle)

    if not isinstance(data, dict):
        raise ConfigError("research config must be a mapping")
    validate_research_config(data)
    return data


def validate_research_config(data: dict[str, Any]) -> None:
    if not data.get("config_version"):
        raise ConfigError("config_version is required")

    live = data.get("live_trading") or {}
    if live.get("enabled", False):
        raise ConfigError("live trading must remain disabled")

    paper = data.get("paper") or {}
    if paper.get("allow_short", False):
        raise ConfigError("short selling is out of scope")
    if int(paper.get("leverage", 1)) != 1:
        raise ConfigError("leverage must be 1")

    time_cfg = data.get("time") or {}
    storage_tz = time_cfg.get("storage_timezone", STORAGE_TIMEZONE)
    report_tz = time_cfg.get("report_timezone", REPORT_TIMEZONE)
    if storage_tz != STORAGE_TIMEZONE:
        raise ConfigError(f"storage timezone must be {STORAGE_TIMEZONE}")
    if report_tz != REPORT_TIMEZONE:
        raise ConfigError(f"report timezone must be {REPORT_TIMEZONE}")

    notification = data.get("notification") or {}
    note_tz = notification.get("timezone")
    if note_tz and note_tz != REPORT_TIMEZONE:
        raise ConfigError(f"notification timezone must be {REPORT_TIMEZONE}")
