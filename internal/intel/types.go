package intel

import "time"

const (
	SchemaVersionV1     = "openbot_intel_report.v1"
	ParseAccepted       = "accepted"
	ParseQuarantined    = "quarantined"
	StatusOK            = "OK"
	StatusNoNewData     = "NO_NEW_DATA"
	RoleReviewer        = "reviewer"
	MaxBodyBytesDefault = int64(1048576)
)

// Identity is the authenticated server-side agent binding.
type Identity struct {
	AgentID string
	Role    string
}

// Report is the producer ingest envelope after JSON decode.
type Report struct {
	SchemaVersion      string         `json:"schema_version"`
	ReportID           string         `json:"report_id"`
	ProducedAt         string         `json:"produced_at"`
	Producer           Producer       `json:"producer"`
	Asset              string         `json:"asset"`
	AsOf               string         `json:"as_of"`
	Status             string         `json:"status"`
	OverallUncertainty *float64       `json:"overall_uncertainty"`
	NotesRef           *string        `json:"notes_ref"`
	Items              []Item         `json:"items"`
	TradingSignal      any            `json:"trading_signal"`
	Extra              map[string]any `json:"-"`
}

// Producer is the claim inside the payload (never used for authorization).
type Producer struct {
	AgentID string `json:"agent_id"`
	Role    string `json:"role"`
}

// Item is one normalized news intelligence item.
type Item struct {
	EventID                   string          `json:"event_id"`
	EventClusterID            *string         `json:"event_cluster_id"`
	VerificationStatus        string          `json:"verification_status"`
	VerificationQualifier     *string         `json:"verification_qualifier"`
	FeatureReady              bool            `json:"feature_ready"`
	Direction                 string          `json:"direction"`
	ReceivedAt                *string         `json:"received_at"`
	ObservedAt                *string         `json:"observed_at"`
	Title                     string          `json:"title"`
	Language                  string          `json:"language"`
	URL                       *string         `json:"url"`
	Source                    *string         `json:"source"`
	PublishedAt               *string         `json:"published_at"`
	PublishedAtConfidence     *string         `json:"published_at_confidence"`
	ReviewedAt                *string         `json:"reviewed_at"`
	Reviewer                  *string         `json:"reviewer"`
	RevisionAvailableAt       *string         `json:"revision_available_at"`
	Body                      *string         `json:"body"`
	AISummary                 *string         `json:"ai_summary"`
	SentimentScore            *float64        `json:"sentiment_score"`
	ImpactScore               *float64        `json:"impact_score"`
	RelevanceScore            *float64        `json:"relevance_score"`
	ImpactByHorizon           map[string]any  `json:"impact_by_horizon"`
	ImpactDirectionByHorizon  map[string]any  `json:"impact_direction_by_horizon"`
	ImpactMagnitudeByHorizon  map[string]any  `json:"impact_magnitude_by_horizon"`
	AffectedAssets            []string        `json:"affected_assets"`
	Uncertainty               *float64        `json:"uncertainty"`
	CounterEvidence           *string         `json:"counter_evidence"`
	OpposingEvidence          []string        `json:"opposing_evidence"`
	PricedIn                  *bool           `json:"priced_in"`
	PricedInAssessment        *string         `json:"priced_in_assessment"`
	EventCategory             *string         `json:"event_category"`
	FeatureAvailableAt        *string         `json:"feature_available_at"`
	RawRef                    *string         `json:"raw_ref"`
	SourceVerification        map[string]any  `json:"source_verification"`
	BackfillExcluded          bool            `json:"backfill_excluded"`
	TradingSignal             any             `json:"trading_signal"`
}

// RevisionRequest is the Reviewer-only verification / feature-readiness patch.
type RevisionRequest struct {
	VerificationStatus    string  `json:"verification_status"`
	VerificationQualifier *string `json:"verification_qualifier"`
	ReviewedAt            string  `json:"reviewed_at"`
	FeatureReady          bool    `json:"feature_ready"`
	EventClusterID        *string `json:"event_cluster_id"`
	BackfillExcluded      *bool   `json:"backfill_excluded"`
}

// IngestResult is returned after a successful commit.
type IngestResult struct {
	Status        string `json:"status"`
	ReportID      string `json:"report_id"`
	RawReportID   int64  `json:"raw_report_id"`
	Idempotent    bool   `json:"idempotent"`
	Quarantined   bool   `json:"quarantined,omitempty"`
	ItemCount     int    `json:"item_count"`
	ReceivedAt    string `json:"received_at"`
	ParseStatus   string `json:"parse_status"`
}

// RevisionResult is returned after a Reviewer revision commit.
type RevisionResult struct {
	EventID             string `json:"event_id"`
	RevisionNo          int    `json:"revision_no"`
	FeatureReady        bool   `json:"feature_ready"`
	ReceivedAt          string `json:"received_at"`
	ReviewedAt          string `json:"reviewed_at"`
	RevisionAvailableAt string `json:"revision_available_at"`
	FeatureAvailableAt  *string `json:"feature_available_at"`
}

// APIError is the documented JSON error envelope.
type APIError struct {
	Error APIErrorBody `json:"error"`
}

// APIErrorBody carries a stable machine-readable code.
type APIErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

// StoredItem is a database row snapshot used by revision handling.
type StoredItem struct {
	EventID             string
	RevisionNo          int
	ReportID            string
	ReceivedAt          *time.Time
	ReviewedAt          *time.Time
	Reviewer            *string
	RevisionAvailableAt *time.Time
	FeatureAvailableAt  *time.Time
	VerificationStatus  string
	VerificationQual    *string
	FeatureReady        bool
	BackfillExcluded    bool
	ContentSHA256       string
	ItemPayload         []byte
}
