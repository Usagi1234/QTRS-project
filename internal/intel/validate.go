package intel

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"qtrs/internal/config"
)

var (
	ulidPattern   = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
	assetPattern  = regexp.MustCompile(`^[A-Z0-9]{6,20}$`)
	utcZPattern   = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?Z$`)
	horizonKeys   = map[string]struct{}{"15m": {}, "1h": {}, "4h": {}, "24h": {}}
	directions    = map[string]struct{}{"BULLISH": {}, "BEARISH": {}, "NEUTRAL": {}, "UNKNOWN": {}}
	producerRoles = map[string]struct{}{"chief_analyst": {}, "reviewer": {}, "researcher": {}, "developer": {}, "other": {}}
)

// ValidationError carries a stable machine code for HTTP mapping.
type ValidationError struct {
	Code    string
	Message string
	Details any
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func invalid(code, msg string, details any) error {
	return &ValidationError{Code: code, Message: msg, Details: details}
}

// DecodeReport validates the raw payload against the canonical schema first,
// then decodes into typed structures. Unknown nested properties are rejected by
// the schema pass before typed decoding can discard them.
func DecodeReport(raw []byte) (*Report, map[string]any, error) {
	if err := ValidateCanonicalSchema(raw); err != nil {
		return nil, nil, err
	}
	var top map[string]any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil {
		return nil, nil, invalid("malformed_json", "request body is not valid JSON", nil)
	}
	var report Report
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, top, invalid("malformed_json", "request body could not be decoded", nil)
	}
	return &report, top, nil
}

// ValidateAndNormalize applies structural + semantic rules for producer ingest.
// It forces producer-owned backend timestamps to null and feature_ready=false.
func ValidateAndNormalize(report *Report, assets *config.AssetRegistry) error {
	if report == nil {
		return invalid("schema_drift", "missing report", nil)
	}
	if report.SchemaVersion != SchemaVersionV1 {
		return invalid("unknown_schema_version", "unsupported schema_version", report.SchemaVersion)
	}
	if !ulidPattern.MatchString(report.ReportID) {
		return invalid("schema_violation", "invalid report_id", nil)
	}
	if err := requireUTCZ("produced_at", report.ProducedAt); err != nil {
		return err
	}
	if err := requireUTCZ("as_of", report.AsOf); err != nil {
		return err
	}
	if strings.TrimSpace(report.Producer.AgentID) == "" || len(report.Producer.AgentID) > 128 {
		return invalid("schema_violation", "invalid producer.agent_id", nil)
	}
	if _, ok := producerRoles[report.Producer.Role]; !ok {
		return invalid("schema_violation", "invalid producer.role", nil)
	}
	if !assetPattern.MatchString(report.Asset) {
		return invalid("schema_violation", "invalid asset", nil)
	}
	if assets == nil || !assets.IsEnabledSymbol(report.Asset) {
		return invalid("unsupported_asset", "asset is disabled or unsupported", report.Asset)
	}
	status := report.Status
	if status == "" {
		status = StatusOK
		report.Status = status
	}
	if status != StatusOK && status != StatusNoNewData {
		return invalid("schema_violation", "invalid status", status)
	}
	if status == StatusNoNewData && len(report.Items) != 0 {
		return invalid("schema_violation", "NO_NEW_DATA requires empty items", nil)
	}
	if report.TradingSignal != nil {
		return invalid("schema_violation", "trading_signal must be null", nil)
	}
	if report.OverallUncertainty != nil {
		if err := unitInterval("overall_uncertainty", *report.OverallUncertainty); err != nil {
			return err
		}
	}
	for i := range report.Items {
		if err := validateItem(&report.Items[i], report.Asset, assets, true); err != nil {
			return err
		}
	}
	return nil
}

func validateItem(item *Item, asset string, assets *config.AssetRegistry, producerIngest bool) error {
	allowedItem := map[string]struct{}{
		"event_id": {}, "event_cluster_id": {}, "verification_status": {}, "verification_qualifier": {},
		"feature_ready": {}, "direction": {}, "received_at": {}, "observed_at": {}, "title": {}, "language": {},
		"url": {}, "source": {}, "published_at": {}, "published_at_confidence": {}, "reviewed_at": {},
		"reviewer": {}, "revision_available_at": {}, "body": {}, "ai_summary": {}, "sentiment_score": {},
		"impact_score": {}, "relevance_score": {}, "impact_by_horizon": {}, "impact_direction_by_horizon": {},
		"impact_magnitude_by_horizon": {}, "affected_assets": {}, "uncertainty": {}, "counter_evidence": {},
		"opposing_evidence": {}, "priced_in": {}, "priced_in_assessment": {}, "event_category": {},
		"feature_available_at": {}, "raw_ref": {}, "source_verification": {}, "backfill_excluded": {},
		"trading_signal": {},
	}
	_ = allowedItem

	if item.Title == "" || len(item.Title) > 512 {
		return invalid("string_too_long", "invalid title length", nil)
	}
	if len(item.Language) < 2 || len(item.Language) > 16 {
		return invalid("schema_violation", "invalid language", nil)
	}
	if _, ok := directions[item.Direction]; !ok {
		return invalid("schema_violation", "invalid direction", item.Direction)
	}
	switch item.VerificationStatus {
	case "UNVERIFIED", "VERIFIED", "REJECTED":
	default:
		return invalid("schema_violation", "invalid verification_status", item.VerificationStatus)
	}
	if item.TradingSignal != nil {
		return invalid("schema_violation", "trading_signal must be null", nil)
	}

	// N2: conflicting horizon aliases
	if item.ImpactByHorizon != nil && item.ImpactDirectionByHorizon != nil {
		if !horizonMapsEqual(item.ImpactByHorizon, item.ImpactDirectionByHorizon) {
			return invalid("overlapping_fields", "conflicting impact_by_horizon and impact_direction_by_horizon", nil)
		}
		// Deterministic normalization: keep impact_direction_by_horizon only.
		item.ImpactByHorizon = nil
	} else if item.ImpactByHorizon != nil && item.ImpactDirectionByHorizon == nil {
		item.ImpactDirectionByHorizon = item.ImpactByHorizon
		item.ImpactByHorizon = nil
	}
	if err := validateHorizonDirection(item.ImpactDirectionByHorizon); err != nil {
		return err
	}
	if err := validateHorizonMagnitude(item.ImpactMagnitudeByHorizon); err != nil {
		return err
	}
	for _, a := range item.AffectedAssets {
		if len(a) == 0 || len(a) > 64 {
			return invalid("schema_violation", "invalid affected_assets entry", nil)
		}
		if assets != nil && !assets.AllowsRelatedAsset(a) {
			return invalid("unsupported_asset", "affected_assets references disabled asset", a)
		}
	}
	if item.SentimentScore != nil {
		if *item.SentimentScore < -1 || *item.SentimentScore > 1 {
			return invalid("schema_violation", "sentiment_score out of range", nil)
		}
	}
	for name, ptr := range map[string]*float64{
		"impact_score": item.ImpactScore, "relevance_score": item.RelevanceScore, "uncertainty": item.Uncertainty,
	} {
		if ptr != nil {
			if err := unitInterval(name, *ptr); err != nil {
				return err
			}
		}
	}
	if err := optionalUTCZ("observed_at", item.ObservedAt); err != nil {
		return err
	}
	if err := optionalUTCZ("published_at", item.PublishedAt); err != nil {
		return err
	}
	if err := optionalUTCZ("reviewed_at", item.ReviewedAt); err != nil {
		return err
	}

	if producerIngest {
		// Timestamp ownership: producers may only send null backend timestamps.
		if item.ReceivedAt != nil {
			return invalid("timestamp_ownership", "producer must not set received_at", nil)
		}
		if item.FeatureAvailableAt != nil {
			return invalid("timestamp_ownership", "producer must not set feature_available_at", nil)
		}
		if item.RevisionAvailableAt != nil {
			return invalid("timestamp_ownership", "producer must not set revision_available_at", nil)
		}
		// Producers cannot create VERIFIED/REJECTED state or trusted review metadata.
		if item.FeatureReady {
			return invalid("unauthorized_verification", "producer cannot set feature_ready=true", nil)
		}
		if item.VerificationStatus == "VERIFIED" {
			return invalid("unauthorized_verification", "producer cannot self-verify", nil)
		}
		if item.VerificationStatus == "REJECTED" {
			return invalid("unauthorized_verification", "producer cannot submit REJECTED verification_status", nil)
		}
		if item.Reviewer != nil {
			return invalid("unauthorized_verification", "producer cannot set trusted reviewer identity", nil)
		}
		if item.ReviewedAt != nil {
			return invalid("unauthorized_verification", "producer cannot set trusted reviewed_at", nil)
		}
		if item.VerificationQualifier != nil {
			return invalid("unauthorized_verification", "producer cannot set Reviewer-controlled verification_qualifier", nil)
		}
		if item.EventClusterID != nil {
			return invalid("unauthorized_verification", "producer cannot assign Reviewer event_cluster_id", nil)
		}
		item.VerificationStatus = "UNVERIFIED"
		item.FeatureReady = false
		item.FeatureAvailableAt = nil
		item.ReceivedAt = nil
		item.RevisionAvailableAt = nil
		item.Reviewer = nil
		item.ReviewedAt = nil
		item.VerificationQualifier = nil
	}

	// N1 runtime eligibility: feature_ready requires trusted non-null received_at.
	if item.FeatureReady && item.ReceivedAt == nil {
		return invalid("n1_eligibility", "feature_ready=true requires non-null received_at", nil)
	}
	if item.FeatureReady {
		if item.VerificationStatus != "VERIFIED" || item.ReviewedAt == nil || item.Reviewer == nil || item.FeatureAvailableAt == nil || item.BackfillExcluded {
			return invalid("schema_violation", "feature_ready gates not satisfied", nil)
		}
	} else if item.FeatureAvailableAt != nil {
		return invalid("schema_violation", "feature_available_at must be null when feature_ready=false", nil)
	}
	if item.VerificationStatus == "REJECTED" && item.FeatureReady {
		return invalid("schema_violation", "REJECTED cannot be feature_ready", nil)
	}
	if (item.VerificationStatus == "UNVERIFIED" || item.VerificationStatus == "REJECTED") && item.VerificationQualifier != nil {
		return invalid("schema_violation", "verification_qualifier must be null unless VERIFIED", nil)
	}
	if item.SourceVerification != nil {
		if q, ok := item.SourceVerification["qualifier"]; ok && q != nil {
			qs, _ := q.(string)
			switch qs {
			case "FULL", "PARTIAL", "SOURCE_LIMITED", "UPSTREAM_REVIEW":
				// L2: UPSTREAM_REVIEW is documentation/metadata only — not verification authority.
			default:
				return invalid("schema_violation", "invalid source_verification.qualifier", qs)
			}
		}
	}
	if err := VerifyEventID(asset, *item); err != nil {
		return invalid("event_id_mismatch", err.Error(), nil)
	}
	return nil
}

func validateHorizonDirection(m map[string]any) error {
	if m == nil {
		return nil
	}
	for k, v := range m {
		if _, ok := horizonKeys[k]; !ok {
			return invalid("unknown_horizon", "unsupported horizon key", k)
		}
		if v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return invalid("schema_violation", "horizon direction must be string or null", k)
		}
		if _, ok := directions[s]; !ok {
			return invalid("schema_violation", "invalid horizon direction", s)
		}
	}
	return nil
}

func validateHorizonMagnitude(m map[string]any) error {
	if m == nil {
		return nil
	}
	for k, v := range m {
		if _, ok := horizonKeys[k]; !ok {
			return invalid("unknown_horizon", "unsupported horizon key", k)
		}
		if v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			if err := unitInterval("impact_magnitude_by_horizon."+k, n); err != nil {
				return err
			}
		case json.Number:
			f, err := n.Float64()
			if err != nil {
				return invalid("schema_violation", "invalid magnitude", k)
			}
			if err := unitInterval("impact_magnitude_by_horizon."+k, f); err != nil {
				return err
			}
		default:
			return invalid("schema_violation", "magnitude must be number or null", k)
		}
	}
	return nil
}

func horizonMapsEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		// Compare by keys union — treat missing as null
	}
	keys := map[string]struct{}{}
	for k := range a {
		keys[k] = struct{}{}
	}
	for k := range b {
		keys[k] = struct{}{}
	}
	for k := range keys {
		if fmt.Sprint(a[k]) != fmt.Sprint(b[k]) {
			return false
		}
	}
	return true
}

func requireUTCZ(field, value string) error {
	if !utcZPattern.MatchString(value) {
		return invalid("invalid_datetime", field+" must be UTC Z date-time", value)
	}
	if _, err := time.Parse(time.RFC3339Nano, value); err != nil {
		if _, err2 := time.Parse(time.RFC3339, value); err2 != nil {
			return invalid("invalid_datetime", field+" failed date-time format assertion", value)
		}
	}
	return nil
}

func optionalUTCZ(field string, value *string) error {
	if value == nil {
		return nil
	}
	return requireUTCZ(field, *value)
}

func unitInterval(field string, v float64) error {
	if v < 0 || v > 1 {
		return invalid("schema_violation", field+" out of range", v)
	}
	return nil
}

// ValidateRevisionRequest checks Reviewer patch payload.
func ValidateRevisionRequest(req *RevisionRequest) error {
	if req == nil {
		return invalid("schema_violation", "missing revision body", nil)
	}
	switch req.VerificationStatus {
	case "UNVERIFIED", "VERIFIED", "REJECTED":
	default:
		return invalid("schema_violation", "invalid verification_status", req.VerificationStatus)
	}
	if err := requireUTCZ("reviewed_at", req.ReviewedAt); err != nil {
		return err
	}
	if req.VerificationStatus != "VERIFIED" && req.VerificationQualifier != nil {
		return invalid("schema_violation", "verification_qualifier must be null unless VERIFIED", nil)
	}
	if req.FeatureReady {
		if req.VerificationStatus != "VERIFIED" {
			return invalid("schema_violation", "feature_ready requires VERIFIED", nil)
		}
		if req.BackfillExcluded != nil && *req.BackfillExcluded {
			return invalid("schema_violation", "feature_ready requires backfill_excluded=false", nil)
		}
	}
	return nil
}
