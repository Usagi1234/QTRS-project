package intel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/config"
)

// RevisionOutbox enqueues notification intent inside the Reviewer revision transaction.
type RevisionOutbox interface {
	EnqueueEligibleRevision(ctx context.Context, tx pgx.Tx, item Item, revisionNo int) error
}

// Repository persists intel reports and revisions.
type Repository struct {
	Pool   *pgxpool.Pool
	Assets *config.AssetRegistry
	Now    func() time.Time
	Outbox RevisionOutbox
}

func (r *Repository) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// IngestAuthenticatedReport validates and persists a producer report.
func (r *Repository) IngestAuthenticatedReport(ctx context.Context, identity Identity, contentType string, raw []byte) (*IngestResult, error) {
	if r == nil || r.Pool == nil {
		return nil, fmt.Errorf("repository unavailable")
	}
	receivedAt := r.now()
	payloadHash := PayloadSHA256(raw)

	report, _, decErr := DecodeReport(raw)
	var quarantineReason string
	var accepted bool
	if decErr != nil {
		quarantineReason = decErr.Error()
	} else if err := ValidateAndNormalize(report, r.Assets); err != nil {
		quarantineReason = err.Error()
		decErr = err
	} else {
		accepted = true
	}

	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Exact raw-payload dedupe (race-safe unique constraint).
	var existingRawID int64
	var existingStatus string
	var existingReportID *string
	err = tx.QueryRow(ctx, `
SELECT r.raw_report_id, r.parse_status, n.report_id
FROM openbot_intel_raw_reports r
LEFT JOIN openbot_intel_reports n ON n.raw_report_id = r.raw_report_id
WHERE r.payload_sha256 = $1
`, payloadHash).Scan(&existingRawID, &existingStatus, &existingReportID)
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		out := &IngestResult{
			Status:      "idempotent_retry",
			RawReportID: existingRawID,
			Idempotent:  true,
			ParseStatus: existingStatus,
			ReceivedAt:  receivedAt.Format(time.RFC3339Nano),
			Quarantined: existingStatus == ParseQuarantined,
		}
		if existingReportID != nil {
			out.ReportID = *existingReportID
		} else if report != nil {
			out.ReportID = report.ReportID
		}
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	agentID := identity.AgentID
	role := identity.Role
	schemaDetected := ""
	if report != nil {
		schemaDetected = report.SchemaVersion
	}
	parseStatus := ParseQuarantined
	if accepted {
		parseStatus = ParseAccepted
	}

	var rawID int64
	err = tx.QueryRow(ctx, `
INSERT INTO openbot_intel_raw_reports (
  received_at, producer_agent_id, producer_role, content_type, payload, payload_sha256,
  parse_status, schema_version_detected, quarantine_reason
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
RETURNING raw_report_id
`, receivedAt, agentID, role, contentType, raw, payloadHash, parseStatus, nullIfEmpty(schemaDetected), nullIfEmpty(quarantineReason),
	).Scan(&rawID)
	if err != nil {
		// Race-safe dedupe: another transaction committed the same payload.
		if isUniqueViolation(err) {
			_ = tx.Rollback(ctx)
			var existingRawID int64
			var existingStatus string
			var existingReportID *string
			qerr := r.Pool.QueryRow(ctx, `
SELECT r.raw_report_id, r.parse_status, n.report_id
FROM openbot_intel_raw_reports r
LEFT JOIN openbot_intel_reports n ON n.raw_report_id = r.raw_report_id
WHERE r.payload_sha256 = $1
`, payloadHash).Scan(&existingRawID, &existingStatus, &existingReportID)
			if qerr != nil {
				return nil, err
			}
			out := &IngestResult{
				Status:      "idempotent_retry",
				RawReportID: existingRawID,
				Idempotent:  true,
				ParseStatus: existingStatus,
				ReceivedAt:  receivedAt.Format(time.RFC3339Nano),
				Quarantined: existingStatus == ParseQuarantined,
			}
			if existingReportID != nil {
				out.ReportID = *existingReportID
			}
			return out, nil
		}
		return nil, err
	}

	if !accepted {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		rid := ""
		if report != nil {
			rid = report.ReportID
		}
		return &IngestResult{
			Status:      "quarantined",
			ReportID:    rid,
			RawReportID: rawID,
			Quarantined: true,
			ParseStatus: ParseQuarantined,
			ReceivedAt:  receivedAt.Format(time.RFC3339Nano),
		}, decErr
	}

	// Conflicting report_id reuse with different payload.
	var conflictRaw int64
	err = tx.QueryRow(ctx, `SELECT raw_report_id FROM openbot_intel_reports WHERE report_id = $1`, report.ReportID).Scan(&conflictRaw)
	if err == nil {
		_ = tx.Rollback(ctx)
		return nil, &ValidationError{Code: "report_id_conflict", Message: "report_id already accepted with different payload"}
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	uncertainty := any(nil)
	if report.OverallUncertainty != nil {
		uncertainty = *report.OverallUncertainty
	}
	_, err = tx.Exec(ctx, `
INSERT INTO openbot_intel_reports (
  report_id, schema_version, raw_report_id, produced_at, as_of, asset, status,
  overall_uncertainty, authenticated_agent_id, authenticated_role
) VALUES ($1,$2,$3,$4::timestamptz,$5::timestamptz,$6,$7,$8,$9,$10)
`, report.ReportID, report.SchemaVersion, rawID, report.ProducedAt, report.AsOf, report.Asset, report.Status,
		uncertainty, agentID, role)
	if err != nil {
		return nil, err
	}

	receivedAtStr := receivedAt.Format(time.RFC3339Nano)
	eventIDs := make([]string, 0, len(report.Items))
	for i := range report.Items {
		eventIDs = append(eventIDs, report.Items[i].EventID)
	}
	// RV-P2-005: lock every unique event_id in sorted order before revision reads.
	if err := LockEventIDs(ctx, tx, eventIDs); err != nil {
		return nil, err
	}
	for i := range report.Items {
		item := report.Items[i]
		item.ReceivedAt = &receivedAtStr
		item.FeatureReady = false
		item.FeatureAvailableAt = nil
		revAvail := receivedAtStr
		item.RevisionAvailableAt = &revAvail
		if err := r.upsertItem(ctx, tx, report.ReportID, rawID, item, receivedAt); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &IngestResult{
		Status:      "accepted",
		ReportID:    report.ReportID,
		RawReportID: rawID,
		ItemCount:   len(report.Items),
		ReceivedAt:  receivedAtStr,
		ParseStatus: ParseAccepted,
	}, nil
}

func (r *Repository) upsertItem(ctx context.Context, tx pgx.Tx, reportID string, rawID int64, item Item, receivedAt time.Time) error {
	contentHash, payload, err := ContentSHA256(item)
	if err != nil {
		return err
	}
	var latestRev int
	var latestHash string
	err = tx.QueryRow(ctx, `
SELECT revision_no, content_sha256 FROM openbot_intel_items
WHERE event_id = $1 ORDER BY revision_no DESC LIMIT 1
FOR UPDATE
`, item.EventID).Scan(&latestRev, &latestHash)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if err := r.insertItemRevision(ctx, tx, reportID, item, 1, contentHash, payload, receivedAt); err != nil {
			return mapItemWriteError(err)
		}
		_, err = tx.Exec(ctx, `
INSERT INTO openbot_intel_item_report_links (event_id, revision_no, report_id, raw_report_id)
VALUES ($1,$2,$3,$4)
`, item.EventID, 1, reportID, rawID)
		return mapItemWriteError(err)
	case err != nil:
		return err
	default:
		if latestHash == contentHash {
			// Identical normalized content: lineage link only, no new research revision.
			_, err = tx.Exec(ctx, `
INSERT INTO openbot_intel_item_report_links (event_id, revision_no, report_id, raw_report_id)
VALUES ($1,$2,$3,$4)
ON CONFLICT DO NOTHING
`, item.EventID, latestRev, reportID, rawID)
			return mapItemWriteError(err)
		}
		next := latestRev + 1
		if err := r.insertItemRevision(ctx, tx, reportID, item, next, contentHash, payload, receivedAt); err != nil {
			return mapItemWriteError(err)
		}
		_, err = tx.Exec(ctx, `
INSERT INTO openbot_intel_item_report_links (event_id, revision_no, report_id, raw_report_id)
VALUES ($1,$2,$3,$4)
`, item.EventID, next, reportID, rawID)
		return mapItemWriteError(err)
	}
}

func mapItemWriteError(err error) error {
	if err == nil {
		return nil
	}
	if isUniqueViolation(err) {
		return &ContentionError{
			Code:    "revision_contention",
			Message: "concurrent revision allocation collided; retry the request",
		}
	}
	return err
}

func (r *Repository) insertItemRevision(ctx context.Context, tx pgx.Tx, reportID string, item Item, rev int, contentHash string, payload []byte, receivedAt time.Time) error {
	dirJSON, err := json.Marshal(item.ImpactDirectionByHorizon)
	if err != nil {
		return err
	}
	magJSON, err := json.Marshal(item.ImpactMagnitudeByHorizon)
	if err != nil {
		return err
	}
	affJSON, err := json.Marshal(item.AffectedAssets)
	if err != nil {
		return err
	}
	oppJSON, err := json.Marshal(item.OpposingEvidence)
	if err != nil {
		return err
	}
	srcJSON, err := json.Marshal(item.SourceVerification)
	if err != nil {
		return err
	}
	var featureAvail any
	if item.FeatureAvailableAt != nil {
		featureAvail = *item.FeatureAvailableAt
	}
	var revAvail time.Time = receivedAt
	if item.RevisionAvailableAt != nil {
		if t, err := time.Parse(time.RFC3339Nano, *item.RevisionAvailableAt); err == nil {
			revAvail = t
		} else if t, err := time.Parse(time.RFC3339, *item.RevisionAvailableAt); err == nil {
			revAvail = t
		}
	}
	_, err = tx.Exec(ctx, `
INSERT INTO openbot_intel_items (
  event_id, revision_no, report_id, schema_version, source, url, published_at, published_at_confidence,
  observed_at, received_at, reviewed_at, reviewer, revision_available_at, title, body, ai_summary, language,
  verification_status, verification_qualifier, feature_ready, direction, sentiment_score, impact_score,
  relevance_score, impact_direction_by_horizon, impact_magnitude_by_horizon, affected_assets, uncertainty,
  counter_evidence, opposing_evidence, priced_in, priced_in_assessment, event_category, feature_available_at,
  raw_ref, source_verification, backfill_excluded, event_cluster_id, content_sha256, item_payload
) VALUES (
  $1,$2,$3,$4,$5,$6,$7,$8,
  $9,$10,$11,$12,$13,$14,$15,$16,$17,
  $18,$19,$20,$21,$22,$23,
  $24,$25,$26,$27,$28,
  $29,$30,$31,$32,$33,$34,
  $35,$36,$37,$38,$39,$40
)
`, item.EventID, rev, reportID, SchemaVersionV1, item.Source, item.URL, item.PublishedAt, item.PublishedAtConfidence,
		item.ObservedAt, receivedAt, item.ReviewedAt, item.Reviewer, revAvail, item.Title, item.Body, item.AISummary, item.Language,
		item.VerificationStatus, item.VerificationQualifier, item.FeatureReady, item.Direction, item.SentimentScore, item.ImpactScore,
		item.RelevanceScore, nullableJSON(dirJSON), nullableJSON(magJSON), nullableJSON(affJSON), item.Uncertainty,
		item.CounterEvidence, nullableJSON(oppJSON), item.PricedIn, item.PricedInAssessment, item.EventCategory, featureAvail,
		item.RawRef, nullableJSON(srcJSON), item.BackfillExcluded, item.EventClusterID, contentHash, payload,
	)
	return err
}

// ApplyReviewerRevision creates a retained revision with Reviewer authority.
func (r *Repository) ApplyReviewerRevision(ctx context.Context, identity Identity, eventID string, req RevisionRequest) (*RevisionResult, error) {
	if !CanReview(identity.Role) {
		return nil, &ValidationError{Code: "forbidden", Message: "reviewer role required"}
	}
	if err := ValidateRevisionRequest(&req); err != nil {
		return nil, err
	}
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Same locking helper/order as producer ingest (RV-P2-005).
	if err := LockEventIDs(ctx, tx, []string{eventID}); err != nil {
		return nil, err
	}

	var item StoredItem
	var payload []byte
	err = tx.QueryRow(ctx, `
SELECT event_id, revision_no, report_id, received_at, reviewed_at, reviewer, revision_available_at,
       feature_available_at, verification_status, verification_qualifier, feature_ready, backfill_excluded,
       content_sha256, item_payload
FROM openbot_intel_items
WHERE event_id = $1
ORDER BY revision_no DESC
LIMIT 1
FOR UPDATE
`, eventID).Scan(
		&item.EventID, &item.RevisionNo, &item.ReportID, &item.ReceivedAt, &item.ReviewedAt, &item.Reviewer,
		&item.RevisionAvailableAt, &item.FeatureAvailableAt, &item.VerificationStatus, &item.VerificationQual,
		&item.FeatureReady, &item.BackfillExcluded, &item.ContentSHA256, &payload,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &ValidationError{Code: "not_found", Message: "event_id not found"}
	}
	if err != nil {
		return nil, err
	}
	if item.ReceivedAt == nil {
		return nil, &ValidationError{Code: "n1_eligibility", Message: "trusted received_at missing"}
	}

	var decoded Item
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, err
	}
	// req.ReviewedAt is untrusted external metadata; trusted verification time is backend-owned.
	if _, err := parseUTCZ(req.ReviewedAt); err != nil {
		return nil, invalid("invalid_datetime", "reviewed_at invalid", nil)
	}
	decoded.VerificationStatus = req.VerificationStatus
	decoded.VerificationQualifier = req.VerificationQualifier
	revName := identity.AgentID
	decoded.Reviewer = &revName
	decoded.FeatureReady = req.FeatureReady
	if req.EventClusterID != nil {
		decoded.EventClusterID = req.EventClusterID
	}
	if req.BackfillExcluded != nil {
		decoded.BackfillExcluded = *req.BackfillExcluded
	}
	now := r.now()
	receivedAt := item.ReceivedAt.UTC()
	trustedVerification := now
	if trustedVerification.Before(receivedAt) {
		return nil, invalid("invalid_datetime", "trusted verification time precedes received_at", nil)
	}
	revAvailTime := trustedVerification
	revAvail := revAvailTime.Format(time.RFC3339Nano)
	decoded.RevisionAvailableAt = &revAvail
	trustedReviewed := trustedVerification.Format(time.RFC3339Nano)
	decoded.ReviewedAt = &trustedReviewed
	recv := receivedAt.Format(time.RFC3339Nano)
	decoded.ReceivedAt = &recv

	var featureAvail *string
	if req.FeatureReady {
		fa := maxTime(receivedAt, trustedVerification, revAvailTime)
		s := fa.Format(time.RFC3339Nano)
		featureAvail = &s
		decoded.FeatureAvailableAt = featureAvail
		decoded.BackfillExcluded = false
	} else {
		decoded.FeatureAvailableAt = nil
	}

	// N1 enforcement before persist.
	if decoded.FeatureReady && decoded.ReceivedAt == nil {
		return nil, invalid("n1_eligibility", "feature_ready=true requires non-null received_at", nil)
	}

	contentHash, newPayload, err := ContentSHA256(decoded)
	if err != nil {
		return nil, err
	}
	if contentHash == item.ContentSHA256 {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		var fa *string
		if item.FeatureAvailableAt != nil {
			s := item.FeatureAvailableAt.UTC().Format(time.RFC3339Nano)
			fa = &s
		}
		reviewed := req.ReviewedAt
		if item.ReviewedAt != nil {
			reviewed = item.ReviewedAt.UTC().Format(time.RFC3339Nano)
		}
		revA := revAvail
		if item.RevisionAvailableAt != nil {
			revA = item.RevisionAvailableAt.UTC().Format(time.RFC3339Nano)
		}
		return &RevisionResult{
			EventID:             eventID,
			RevisionNo:          item.RevisionNo,
			FeatureReady:        item.FeatureReady,
			ReceivedAt:          recv,
			ReviewedAt:          reviewed,
			RevisionAvailableAt: revA,
			FeatureAvailableAt:  fa,
		}, nil
	}

	next := item.RevisionNo + 1
	if err := r.insertItemRevision(ctx, tx, item.ReportID, decoded, next, contentHash, newPayload, receivedAt); err != nil {
		return nil, mapItemWriteError(err)
	}
	if r.Outbox != nil {
		if err := r.Outbox.EnqueueEligibleRevision(ctx, tx, decoded, next); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &RevisionResult{
		EventID:             eventID,
		RevisionNo:          next,
		FeatureReady:        decoded.FeatureReady,
		ReceivedAt:          recv,
		ReviewedAt:          trustedReviewed,
		RevisionAvailableAt: revAvail,
		FeatureAvailableAt:  featureAvail,
	}, nil
}

func parseUTCZ(value string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func maxTime(values ...time.Time) time.Time {
	if len(values) == 0 {
		return time.Time{}
	}
	out := values[0]
	for _, v := range values[1:] {
		if v.After(out) {
			out = v
		}
	}
	return out
}

func nullIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func nullableJSON(b []byte) any {
	if b == nil || string(b) == "null" {
		return nil
	}
	return b
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate key") || strings.Contains(msg, "unique constraint")
}
