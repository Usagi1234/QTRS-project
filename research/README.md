# QTRS research (Python)

Phase 0 scaffold for training and evaluation CLIs used from Phase 4 onward.

```bash
python3 -m venv .venv
source .venv/bin/activate
pip install -e ".[dev]"
pytest
```

Live trading is out of scope. Configuration must keep `live_trading.enabled: false`.
