-- Read-only Phase 2 verification queries (DBeaver / psql)
SELECT parse_status, octet_length(payload) AS payload_bytes, payload_sha256
FROM openbot_intel_raw_reports
ORDER BY raw_report_id DESC
LIMIT 20;

SELECT report_id, asset, status, authenticated_agent_id, authenticated_role
FROM openbot_intel_reports
ORDER BY created_at DESC
LIMIT 20;

SELECT event_id, revision_no, feature_ready, received_at, reviewed_at,
       revision_available_at, feature_available_at, verification_status
FROM openbot_intel_items
ORDER BY event_id, revision_no;

SELECT event_id, revision_no, report_id, raw_report_id
FROM openbot_intel_item_report_links
ORDER BY linked_at DESC
LIMIT 50;
