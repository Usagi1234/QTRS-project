"""Phase 0 schema validation tests for schemas/news-report.v1.schema.json.

Requires jsonschema in research/.venv (Owner-authorized for QTRS-P0-SCHEMA-002).
These tests are schema-contract checks only — not backend ingest runtime.
"""

from __future__ import annotations

import hashlib
import json
from copy import deepcopy
from pathlib import Path

import pytest
from jsonschema import Draft202012Validator
from jsonschema.exceptions import SchemaError
from jsonschema.validators import validator_for

ROOT = Path(__file__).resolve().parents[2]
SCHEMA_PATH = ROOT / "schemas" / "news-report.v1.schema.json"
VALID_PATH = ROOT / "fixtures" / "news" / "openbot-report-v1-valid.json"
NO_DATA_PATH = ROOT / "fixtures" / "news" / "openbot-report-v1-no-new-data.json"
ORIGINAL_PATH = ROOT / "fixtures" / "news" / "openbot-poc-original.json"
VECTORS_PATH = ROOT / "fixtures" / "news" / "event_id_test_vectors.json"
ORIGINAL_SHA256 = "7bb10964a3396e6db1539b7191560599126435ea9974aae35ef52c2432990389"


def _load(path: Path):
    return json.loads(path.read_text(encoding="utf-8"))


@pytest.fixture(scope="module")
def schema():
    return _load(SCHEMA_PATH)


@pytest.fixture(scope="module")
def validator(schema):
    Draft202012Validator.check_schema(schema)
    Validator = validator_for(schema)
    Validator.check_schema(schema)
    # Enable format assertion (date-time) for Draft 2020-12.
    return Validator(schema, format_checker=Validator.FORMAT_CHECKER)


def _errors(validator, instance):
    return list(validator.iter_errors(instance))


def test_schema_meta_draft202012(schema):
    Draft202012Validator.check_schema(schema)


def test_original_poc_sha256_unchanged():
    digest = hashlib.sha256(ORIGINAL_PATH.read_bytes()).hexdigest()
    assert digest == ORIGINAL_SHA256


def test_positive_normalized_fixture(validator):
    assert _errors(validator, _load(VALID_PATH)) == []


def test_positive_no_new_data(validator):
    assert _errors(validator, _load(NO_DATA_PATH)) == []


def test_original_poc_not_required_to_pass(validator):
    assert len(_errors(validator, _load(ORIGINAL_PATH))) > 0


def test_invalid_schema_version(validator):
    doc = _load(VALID_PATH)
    doc["schema_version"] = "openbot_intel_report.v0"
    assert any("openbot_intel_report.v1" in e.message for e in _errors(validator, doc))


def test_invalid_numerical_range(validator):
    doc = _load(VALID_PATH)
    doc["items"][0]["impact_score"] = 1.5
    assert _errors(validator, doc)


def test_missing_required_field(validator):
    doc = _load(VALID_PATH)
    del doc["report_id"]
    assert any("report_id" in e.message for e in _errors(validator, doc))


def test_unexpected_additional_field(validator):
    doc = _load(VALID_PATH)
    doc["extra_field"] = True
    assert any("additional" in e.message.lower() for e in _errors(validator, doc))


def test_invalid_timestamp(validator):
    doc = _load(VALID_PATH)
    doc["produced_at"] = "not-a-timestamp"
    assert _errors(validator, doc)


def test_non_utc_timestamp_rejected(validator):
    doc = _load(VALID_PATH)
    doc["produced_at"] = "2026-11-30T04:20:21+07:00"
    assert _errors(validator, doc)


def test_feature_ready_true_without_gates(validator):
    doc = _load(VALID_PATH)
    item = doc["items"][0]
    item["feature_ready"] = True
    item["verification_status"] = "UNVERIFIED"
    item["feature_available_at"] = "2026-11-30T04:20:00Z"
    item["backfill_excluded"] = False
    assert _errors(validator, doc)


def test_feature_ready_false_with_availability(validator):
    doc = _load(VALID_PATH)
    doc["items"][0]["feature_available_at"] = "2026-11-30T04:20:00Z"
    assert _errors(validator, doc)


def test_rejected_cannot_be_feature_ready(validator):
    doc = _load(VALID_PATH)
    item = doc["items"][0]
    item["verification_status"] = "REJECTED"
    item["verification_qualifier"] = None
    item["feature_ready"] = True
    item["reviewed_at"] = "2026-11-30T04:20:00Z"
    item["reviewer"] = "reviewer-1"
    item["feature_available_at"] = "2026-11-30T04:20:00Z"
    item["backfill_excluded"] = False
    assert _errors(validator, doc)


def test_invalid_event_id(validator):
    doc = _load(VALID_PATH)
    doc["items"][0]["event_id"] = "sha256:aad82c9e16c371cfc0715de331aa0ffb3b92c12fdc0f7aea94b7f4943645d156"
    assert _errors(validator, doc)


def test_forbidden_future_label_field(validator):
    doc = _load(VALID_PATH)
    doc["items"][0]["direction_label_1h"] = "UP"
    assert _errors(validator, doc)


def test_no_new_data_with_items_fails(validator):
    doc = _load(NO_DATA_PATH)
    doc["items"] = [_load(VALID_PATH)["items"][0]]
    assert _errors(validator, doc)


def test_event_id_vectors_reproducible():
    data = _load(VECTORS_PATH)
    for vector in data["vectors"]:
        canonical = json.dumps(
            vector["input"],
            ensure_ascii=False,
            separators=(",", ":"),
            sort_keys=True,
        )
        assert canonical == vector["canonical_json"]
        digest = hashlib.sha256(canonical.encode("utf-8")).hexdigest()
        assert vector["event_id"] == f"v1:sha256:{digest}"


def test_feature_ready_true_valid_combination(validator):
    doc = _load(VALID_PATH)
    item = doc["items"][0]
    item["verification_status"] = "VERIFIED"
    item["verification_qualifier"] = "PARTIAL"
    item["feature_ready"] = True
    item["received_at"] = "2026-11-30T04:19:30Z"
    item["reviewed_at"] = "2026-11-30T04:20:00Z"
    item["reviewer"] = "reviewer-example"
    item["feature_available_at"] = "2026-11-30T04:20:00Z"
    item["revision_available_at"] = "2026-11-30T04:20:00Z"
    item["backfill_excluded"] = False
    assert _errors(validator, doc) == []
