from pathlib import Path

import pytest

from qtrs_research.config import ConfigError, load_research_config, validate_research_config


ROOT = Path(__file__).resolve().parents[2]


def test_load_repo_research_config():
    cfg = load_research_config(ROOT / "configs" / "research.yaml")
    assert cfg["config_version"] == "0.1.0"
    assert cfg["live_trading"]["enabled"] is False
    assert cfg["market"]["symbol"] == "BTCUSDT"


def test_rejects_live_trading():
    with pytest.raises(ConfigError, match="live trading"):
        validate_research_config(
            {
                "config_version": "0.1.0",
                "live_trading": {"enabled": True},
                "paper": {"leverage": 1, "allow_short": False},
                "time": {
                    "storage_timezone": "UTC",
                    "report_timezone": "Asia/Bangkok",
                },
            }
        )


def test_rejects_wrong_report_timezone():
    with pytest.raises(ConfigError, match="report timezone"):
        validate_research_config(
            {
                "config_version": "0.1.0",
                "live_trading": {"enabled": False},
                "paper": {"leverage": 1, "allow_short": False},
                "time": {
                    "storage_timezone": "UTC",
                    "report_timezone": "UTC",
                },
            }
        )
