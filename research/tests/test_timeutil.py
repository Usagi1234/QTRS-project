from datetime import datetime, timezone

from qtrs_research.timeutil import format_report_timestamp, to_report_timezone, utc_now


def test_utc_now_is_timezone_aware():
    now = utc_now()
    assert now.tzinfo is not None
    assert now.utcoffset().total_seconds() == 0


def test_report_timezone_conversion():
    moment = datetime(2026, 11, 30, 17, 0, tzinfo=timezone.utc)
    reported = to_report_timezone(moment)
    assert reported.tzname() in {"ICT", "+07"}
    assert reported.hour == 0
    assert "T00:00:00" in format_report_timestamp(moment)
