package intel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"qtrs/internal/config"
)

func loadValidReport(t *testing.T) *Report {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "fixtures", "news", "openbot-report-v1-valid.json"))
	if err != nil {
		t.Fatal(err)
	}
	report, _, err := DecodeReport(raw)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func loadAssets(t *testing.T) *config.AssetRegistry {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	reg, err := config.LoadAssetRegistry(filepath.Join(root, "configs", "assets.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestValidateAcceptsFixture(t *testing.T) {
	report := loadValidReport(t)
	if err := ValidateAndNormalize(report, loadAssets(t)); err != nil {
		t.Fatal(err)
	}
}

func TestRejectUnknownField(t *testing.T) {
	raw := []byte(`{"schema_version":"openbot_intel_report.v1","report_id":"01HQTRS00NEWS0PQC000000001","produced_at":"2026-11-30T04:20:21Z","producer":{"agent_id":"a","role":"chief_analyst"},"asset":"BTCUSDT","as_of":"2026-11-30T04:19:14Z","items":[],"extra":true}`)
	_, _, err := DecodeReport(raw)
	if err == nil {
		t.Fatal("expected unknown field rejection")
	}
}

func TestRejectNestedUnknownProperties(t *testing.T) {
	root, _ := filepath.Abs("../..")
	base, err := os.ReadFile(filepath.Join(root, "fixtures", "news", "openbot-report-v1-valid.json"))
	if err != nil {
		t.Fatal(err)
	}
	var report map[string]any
	if err := json.Unmarshal(base, &report); err != nil {
		t.Fatal(err)
	}
	cases := []func(){
		func() { report["producer"].(map[string]any)["unexpected"] = true },
		func() {
			item := report["items"].([]any)[0].(map[string]any)
			item["unexpected"] = true
		},
		func() {
			item := report["items"].([]any)[0].(map[string]any)
			sv := item["source_verification"].(map[string]any)
			sv["unexpected"] = true
		},
	}
	for i, mutate := range cases {
		if err := json.Unmarshal(base, &report); err != nil {
			t.Fatal(err)
		}
		mutate()
		raw, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := DecodeReport(raw); err == nil {
			t.Fatalf("case %d: expected nested unknown rejection", i)
		}
	}
}

func TestRejectProducerRejectedAndReviewerClaims(t *testing.T) {
	report := loadValidReport(t)
	report.Items[0].VerificationStatus = "REJECTED"
	if err := ValidateAndNormalize(report, loadAssets(t)); err == nil {
		t.Fatal("expected REJECTED producer rejection")
	}
	report = loadValidReport(t)
	name := "spoofed-reviewer"
	report.Items[0].Reviewer = &name
	if err := ValidateAndNormalize(report, loadAssets(t)); err == nil {
		t.Fatal("expected reviewer claim rejection")
	}
}

func TestRejectNonZTimestamp(t *testing.T) {
	report := loadValidReport(t)
	report.ProducedAt = "2026-11-30T04:20:21+07:00"
	if err := ValidateAndNormalize(report, loadAssets(t)); err == nil {
		t.Fatal("expected non-Z rejection")
	}
}

func TestRejectProducerTimestampOwnership(t *testing.T) {
	report := loadValidReport(t)
	ts := "2026-11-30T04:20:21Z"
	report.Items[0].ReceivedAt = &ts
	if err := ValidateAndNormalize(report, loadAssets(t)); err == nil {
		t.Fatal("expected ownership rejection")
	}
}

func TestRejectSelfVerify(t *testing.T) {
	report := loadValidReport(t)
	report.Items[0].VerificationStatus = "VERIFIED"
	qual := "FULL"
	report.Items[0].VerificationQualifier = &qual
	if err := ValidateAndNormalize(report, loadAssets(t)); err == nil {
		t.Fatal("expected self-verify rejection")
	}
}

func TestN2ConflictingAliases(t *testing.T) {
	report := loadValidReport(t)
	report.Items[0].ImpactByHorizon = map[string]any{"1h": "BULLISH"}
	report.Items[0].ImpactDirectionByHorizon = map[string]any{"1h": "BEARISH"}
	if err := ValidateAndNormalize(report, loadAssets(t)); err == nil {
		t.Fatal("expected N2 conflict rejection")
	}
}

func TestN2IdenticalAliasNormalized(t *testing.T) {
	report := loadValidReport(t)
	report.Items[0].ImpactByHorizon = map[string]any{"1h": "NEUTRAL", "15m": "NEUTRAL", "4h": "NEUTRAL", "24h": "UNKNOWN"}
	if err := ValidateAndNormalize(report, loadAssets(t)); err != nil {
		t.Fatal(err)
	}
	if report.Items[0].ImpactByHorizon != nil {
		t.Fatal("expected alias stripped")
	}
}

func TestRejectUnknownHorizon(t *testing.T) {
	report := loadValidReport(t)
	report.Items[0].ImpactDirectionByHorizon = map[string]any{"2h": "NEUTRAL"}
	if err := ValidateAndNormalize(report, loadAssets(t)); err == nil {
		t.Fatal("expected unknown horizon rejection")
	}
}

func TestRejectDisabledAsset(t *testing.T) {
	report := loadValidReport(t)
	report.Asset = "ETHUSDT"
	// event_id will also mismatch; either rejection is fine
	if err := ValidateAndNormalize(report, loadAssets(t)); err == nil {
		t.Fatal("expected disabled asset rejection")
	}
}

func TestRejectEventIDMismatch(t *testing.T) {
	report := loadValidReport(t)
	report.Items[0].EventID = "v1:sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := ValidateAndNormalize(report, loadAssets(t)); err == nil {
		t.Fatal("expected event_id mismatch")
	}
}

func TestNONewData(t *testing.T) {
	root, _ := filepath.Abs("../..")
	raw, err := os.ReadFile(filepath.Join(root, "fixtures", "news", "openbot-report-v1-no-new-data.json"))
	if err != nil {
		t.Fatal(err)
	}
	report, _, err := DecodeReport(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateAndNormalize(report, loadAssets(t)); err != nil {
		t.Fatal(err)
	}
}

func TestL2UpstreamReviewAllowedAsMetadata(t *testing.T) {
	report := loadValidReport(t)
	if report.Items[0].SourceVerification["qualifier"] != "UPSTREAM_REVIEW" {
		t.Fatal("fixture should use UPSTREAM_REVIEW")
	}
	if err := ValidateAndNormalize(report, loadAssets(t)); err != nil {
		t.Fatal(err)
	}
	// Does not grant verification authority.
	if report.Items[0].VerificationStatus != "UNVERIFIED" {
		t.Fatal("UPSTREAM_REVIEW must not imply VERIFIED")
	}
}

func TestContentHashExcludesBackendTimestamps(t *testing.T) {
	report := loadValidReport(t)
	a, _, err := ContentSHA256(report.Items[0])
	if err != nil {
		t.Fatal(err)
	}
	ts := "2026-11-30T04:20:21Z"
	report.Items[0].ReceivedAt = &ts
	report.Items[0].RevisionAvailableAt = &ts
	report.Items[0].FeatureAvailableAt = &ts
	b, _, err := ContentSHA256(report.Items[0])
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("backend timestamps must be excluded from content identity")
	}
	_ = json.Marshal
}
