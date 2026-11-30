"""Timezone helpers: store UTC, report Asia/Bangkok."""

from __future__ import annotations

from datetime import datetime, timezone
from zoneinfo import ZoneInfo

REPORT_TZ = ZoneInfo("Asia/Bangkok")


def utc_now() -> datetime:
    return datetime.now(timezone.utc)


def to_report_timezone(moment: datetime) -> datetime:
    if moment.tzinfo is None:
        moment = moment.replace(tzinfo=timezone.utc)
    return moment.astimezone(REPORT_TZ)


def format_report_timestamp(moment: datetime) -> str:
    return to_report_timezone(moment).isoformat()
