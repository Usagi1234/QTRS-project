package delivery

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

var (
	ErrPreingestRefuse = errors.New("preingest_refuse")
	ErrVerdictRejected = errors.New("verdict_any_rejected")
)

// VerdictFile is the immutable Reviewer verdict artifact (subset).
type VerdictFile struct {
	ReportID string          `json:"report_id"`
	Items    []VerdictItem   `json:"items"`
	Status   json.RawMessage `json:"status,omitempty"`
}

type VerdictItem struct {
	EventID            string `json:"event_id"`
	VerificationStatus string `json:"verification_status"`
}

// GateOpts is the full POST gate contract (R2 §2.6 / C-5) used by Client and CLI.
type GateOpts struct {
	MaxItems          int
	DryStage          bool
	AllowNNDA         bool
	VerdictPath       string
	VerdictSHA256     string
	Permits           *PermitStore
	RequirePermit     bool
	PermitWant        PermitRecord
	RequirePayloadSHA bool
	Sessions          *SessionStore
	LifecycleProbe    LifecycleProbe
}

type acquiredView struct {
	ReportID string          `json:"report_id"`
	Status   string          `json:"status"`
	Items    json.RawMessage `json:"items"`
}

// ValidateFullGate runs the mandatory pre-ingest checks on acquired bytes.
// Call before every DeliverOnce (both sites / every retry). DryStage skips verdict/permit POST binds.
func ValidateFullGate(payload []byte, spoolSHA string, opts GateOpts) error {
	if opts.MaxItems == 0 {
		opts.MaxItems = CompiledMaxItems
	}
	if opts.MaxItems > CompiledMaxItems {
		return fmt.Errorf("%w: max_items above ceiling", ErrPreingestRefuse)
	}
	sum := sha256.Sum256(payload)
	got := hex.EncodeToString(sum[:])
	if spoolSHA != "" && got != spoolSHA {
		return fmt.Errorf("%w: acquired sha mismatch spool=%s got=%s", ErrPreingestRefuse, spoolSHA, got)
	}

	var view acquiredView
	if err := json.Unmarshal(payload, &view); err != nil {
		return fmt.Errorf("%w: acquired payload json: %v", ErrPreingestRefuse, err)
	}
	if opts.PermitWant.ReportID != "" && view.ReportID != "" && view.ReportID != opts.PermitWant.ReportID {
		return fmt.Errorf("%w: report_id mismatch payload=%s want=%s", ErrPreingestRefuse, view.ReportID, opts.PermitWant.ReportID)
	}
	reportID := view.ReportID
	if reportID == "" {
		reportID = opts.PermitWant.ReportID
	}

	// Count items from raw array.
	var items []json.RawMessage
	if len(view.Items) == 0 || string(view.Items) == "null" {
		items = nil
	} else if err := json.Unmarshal(view.Items, &items); err != nil {
		return fmt.Errorf("%w: items array: %v", ErrPreingestRefuse, err)
	}
	if len(items) > opts.MaxItems {
		return fmt.Errorf("%w: items=%d > max_items=%d", ErrPreingestRefuse, len(items), opts.MaxItems)
	}

	if opts.DryStage {
		return nil
	}

	if opts.RequirePermit {
		if opts.Permits == nil {
			return fmt.Errorf("%w: permit store required", ErrPreingestRefuse)
		}
		want := opts.PermitWant
		if want.ReportID == "" {
			want.ReportID = reportID
		}
		if want.PayloadSHA256 == "" {
			want.PayloadSHA256 = got
		}
		if opts.Sessions == nil || opts.LifecycleProbe == nil {
			return fmt.Errorf("%w: delivery permit requires session store and live lifecycle probe", ErrPreingestRefuse)
		}
		if _, err := opts.Permits.RequirePermit(want, opts.RequirePayloadSHA, PermitValidation{
			Sessions: opts.Sessions,
			Probe:    opts.LifecycleProbe,
		}); err != nil {
			return fmt.Errorf("%w: %v", ErrPreingestRefuse, err)
		}
	}

	nndA := opts.AllowNNDA && len(items) == 0 && strings.EqualFold(view.Status, "NO_NEW_DATA")
	if nndA {
		return nil
	}

	if strings.TrimSpace(opts.VerdictPath) == "" || strings.TrimSpace(opts.VerdictSHA256) == "" {
		return fmt.Errorf("%w: --verdict and --verdict-sha256 required (NND-A only for NO_NEW_DATA items=[])", ErrPreingestRefuse)
	}
	raw, err := os.ReadFile(opts.VerdictPath)
	if err != nil {
		return fmt.Errorf("%w: verdict unreadable: %v", ErrPreingestRefuse, err)
	}
	// Read-once semantics for this attempt: hash the bytes we hold.
	vh := sha256.Sum256(raw)
	if hex.EncodeToString(vh[:]) != strings.TrimSpace(opts.VerdictSHA256) {
		return fmt.Errorf("%w: verdict sha mismatch", ErrPreingestRefuse)
	}
	var verd VerdictFile
	if err := json.Unmarshal(raw, &verd); err != nil {
		return fmt.Errorf("%w: verdict schema: %v", ErrPreingestRefuse, err)
	}
	if verd.ReportID != reportID {
		return fmt.Errorf("%w: verdict report_id=%s payload=%s", ErrPreingestRefuse, verd.ReportID, reportID)
	}
	// The Reviewer-verdict envelope has no separate sealed status schema. When
	// present, bind it to the sealed report status enum: exactly OK or NO_NEW_DATA.
	if len(verd.Status) != 0 {
		var status string
		if err := json.Unmarshal(verd.Status, &status); err != nil || (status != "OK" && status != "NO_NEW_DATA") {
			return fmt.Errorf("%w: verdict status must be exactly OK or NO_NEW_DATA", ErrPreingestRefuse)
		}
	}

	// Build event_id sets.
	payloadIDs, err := extractEventIDs(payload)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPreingestRefuse, err)
	}
	verdIDs := map[string]struct{}{}
	for _, it := range verd.Items {
		switch it.VerificationStatus {
		case "REJECTED":
			return fmt.Errorf("%w: event_id=%s", ErrVerdictRejected, it.EventID)
		case "UNVERIFIED", "VERIFIED":
			// Exact sealed enum values are accepted; do not trim or fold.
		default:
			return fmt.Errorf("%w: invalid verification_status for event_id=%s", ErrPreingestRefuse, it.EventID)
		}
		id := strings.TrimSpace(it.EventID)
		if id == "" {
			return fmt.Errorf("%w: verdict item missing event_id", ErrPreingestRefuse)
		}
		verdIDs[id] = struct{}{}
	}
	if len(verdIDs) != len(payloadIDs) {
		return fmt.Errorf("%w: verdict item set size %d != payload %d", ErrPreingestRefuse, len(verdIDs), len(payloadIDs))
	}
	for id := range payloadIDs {
		if _, ok := verdIDs[id]; !ok {
			return fmt.Errorf("%w: verdict missing event_id=%s", ErrPreingestRefuse, id)
		}
	}
	return nil
}

func extractEventIDs(payload []byte) (map[string]struct{}, error) {
	var root struct {
		Items []struct {
			EventID string `json:"event_id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(payload, &root); err != nil {
		return nil, err
	}
	out := map[string]struct{}{}
	for _, it := range root.Items {
		id := strings.TrimSpace(it.EventID)
		if id == "" {
			return nil, fmt.Errorf("payload item missing event_id")
		}
		out[id] = struct{}{}
	}
	return out, nil
}

// RevalidateAcquiredSHA is the TOCTOU check on the bytes about to POST.
func RevalidateAcquiredSHA(payload []byte, spoolSHA string) error {
	sum := sha256.Sum256(payload)
	got := hex.EncodeToString(sum[:])
	if got != spoolSHA {
		return fmt.Errorf("%w: TOCTOU sha mismatch spool=%s got=%s", ErrPreingestRefuse, spoolSHA, got)
	}
	return nil
}
