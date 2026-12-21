package delivery

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"qtrs/internal/config"
	"qtrs/internal/intel"
	"qtrs/internal/market"
)

// AdapterResult is a validated canonical report ready for spool staging.
type AdapterResult struct {
	ReportID string
	Payload  []byte
	Status   string // OK | NO_NEW_DATA | quarantined_local
	Reason   string
}

// BuildCanonicalReport derives a strict openbot_intel_report.v1 envelope from upstream JSON.
// Upstream bytes are preserved separately by the caller; this function never invents facts.
func BuildCanonicalReport(upstream []byte, assets *config.AssetRegistry, allocateULID bool) (*AdapterResult, error) {
	if assets == nil {
		return nil, fmt.Errorf("asset registry required")
	}
	trimmed := bytes.TrimSpace(upstream)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty upstream")
	}

	// If already a canonical report, validate and optionally freeze existing report_id.
	report, _, err := intel.DecodeReport(trimmed)
	if err == nil {
		if err := intel.ValidateAndNormalize(report, assets); err != nil {
			raw, _ := json.Marshal(report)
			return &AdapterResult{Payload: raw, Status: "quarantined_local", Reason: err.Error()}, nil
		}
		if report.Asset != market.ActiveSymbol() {
			return nil, fmt.Errorf("only the active asset %s is enabled", market.ActiveSymbol())
		}
		out, err := json.Marshal(report)
		if err != nil {
			return nil, err
		}
		return &AdapterResult{ReportID: report.ReportID, Payload: out, Status: report.Status}, nil
	}

	// Best-effort map from a loose upstream object into a minimal canonical envelope.
	var loose map[string]any
	if err := json.Unmarshal(trimmed, &loose); err != nil {
		return &AdapterResult{Payload: trimmed, Status: "quarantined_local", Reason: "malformed_json"}, nil
	}
	status := "OK"
	if v, ok := loose["status"].(string); ok && v != "" {
		status = v
	}
	reportID, _ := loose["report_id"].(string)
	if reportID == "" && allocateULID {
		id, err := NewULID()
		if err != nil {
			return nil, err
		}
		reportID = id
	}
	if reportID == "" {
		return nil, fmt.Errorf("report_id required")
	}
	producedAt, _ := loose["produced_at"].(string)
	asOf, _ := loose["as_of"].(string)
	if producedAt == "" {
		producedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if asOf == "" {
		asOf = producedAt
	}
	asset, _ := loose["asset"].(string)
	if asset == "" {
		asset = market.ActiveSymbol()
	}
	if asset != market.ActiveSymbol() {
		return nil, fmt.Errorf("only the active asset %s is enabled", market.ActiveSymbol())
	}
	items := loose["items"]
	if status == intel.StatusNoNewData {
		items = []any{}
	} else if items != nil {
		normalized, err := normalizeLooseItemsEventIDs(asset, items)
		if err != nil {
			return &AdapterResult{ReportID: reportID, Status: "quarantined_local", Reason: err.Error()}, nil
		}
		items = normalized
	}
	envelope := map[string]any{
		"schema_version": intel.SchemaVersionV1,
		"report_id":      reportID,
		"produced_at":    producedAt,
		"producer": map[string]any{
			"agent_id": "openbot-delivery-adapter",
			"role":     "chief_analyst",
		},
		"asset":          asset,
		"as_of":          asOf,
		"status":         status,
		"items":          items,
		"trading_signal": nil,
		"notes_ref":      loose["notes_ref"],
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	report2, _, decErr := intel.DecodeReport(raw)
	if decErr != nil {
		return &AdapterResult{ReportID: reportID, Payload: raw, Status: "quarantined_local", Reason: decErr.Error()}, nil
	}
	if err := intel.ValidateAndNormalize(report2, assets); err != nil {
		return &AdapterResult{ReportID: reportID, Payload: raw, Status: "quarantined_local", Reason: err.Error()}, nil
	}
	out, err := json.Marshal(report2)
	if err != nil {
		return nil, err
	}
	return &AdapterResult{ReportID: report2.ReportID, Payload: out, Status: report2.Status}, nil
}

// normalizeLooseItemsEventIDs computes deterministic event_ids for loose item maps.
// Supplied mismatches are rejected. Producer verification is left for ValidateAndNormalize (UNVERIFIED).
func normalizeLooseItemsEventIDs(asset string, items any) ([]any, error) {
	arr, ok := items.([]any)
	if !ok {
		return nil, fmt.Errorf("items must be an array")
	}
	out := make([]any, 0, len(arr))
	for i, raw := range arr {
		item, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("items[%d] must be an object", i)
		}
		title, _ := item["title"].(string)
		var urlPtr, sourcePtr, pubPtr *string
		if v, ok := item["url"].(string); ok {
			urlPtr = &v
		}
		if v, ok := item["source"].(string); ok {
			sourcePtr = &v
		}
		if v, ok := item["published_at"].(string); ok {
			pubPtr = &v
		}
		urlOrEmpty := ""
		if urlPtr != nil {
			urlOrEmpty = *urlPtr
		}
		want := intel.ComputeEventID(
			asset,
			intel.DeriveSourceKey(urlPtr, sourcePtr),
			urlOrEmpty,
			intel.PublishedAtOrDay(pubPtr),
			intel.NormalizeTitle(title),
		)
		if supplied, ok := item["event_id"].(string); ok && strings.TrimSpace(supplied) != "" && supplied != want {
			return nil, fmt.Errorf("items[%d] event_id mismatch: supplied=%s computed=%s", i, supplied, want)
		}
		cp := make(map[string]any, len(item)+1)
		for k, v := range item {
			cp[k] = v
		}
		cp["event_id"] = want
		if _, ok := cp["verification_status"]; !ok {
			cp["verification_status"] = "UNVERIFIED"
		}
		out = append(out, cp)
	}
	return out, nil
}

// LoadAssetsRegistry loads configs/assets.yaml from path or default.
func LoadAssetsRegistry(path string) (*config.AssetRegistry, error) {
	if strings.TrimSpace(path) == "" {
		path = config.DefaultAssetsPath
	}
	return config.LoadAssetRegistry(path)
}

// ReadUpstreamFile loads upstream bytes from disk without mutating them.
func ReadUpstreamFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
