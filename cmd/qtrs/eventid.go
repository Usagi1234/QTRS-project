package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"qtrs/internal/delivery"
	"qtrs/internal/intel"
)

// runEventID derives the DATA_CONTRACT §7.4 event_id for every item of an
// upstream openbot_intel_report.v1 payload.
//
// Rationale (QTRS-P3-EVENT-ID-FINAL-001): event_id is a DERIVED value, not
// independent producer information. A producer that authors the digest itself
// cannot be trusted to have computed SHA-256 correctly, and an incorrect digest
// is only detected later, by local quarantine inside deliver. This verb gives
// the pipeline a deterministic, offline derivation step so the digest is
// computed rather than claimed.
//
// It NEVER weakens validation: intel.VerifyEventID still runs inside deliver
// afterwards, and --out produces a new file rather than editing in place. It
// never invents an identifier: when the identity inputs required by §7.4 are
// absent, it refuses instead of hashing a partial payload.
//
// Offline only: no network, no database, no spool/slot/session mutation.
func runEventID(args []string) error {
	var upstream, out string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--upstream":
			if i+1 >= len(args) {
				return fmt.Errorf("--upstream requires a path")
			}
			upstream = args[i+1]
			i++
		case "--out":
			if i+1 >= len(args) {
				return fmt.Errorf("--out requires a path")
			}
			out = args[i+1]
			i++
		default:
			return fmt.Errorf("unknown flag for event-id: %s", args[i])
		}
	}
	if upstream == "" {
		return fmt.Errorf("--upstream required")
	}

	raw, err := delivery.ReadUpstreamFile(upstream)
	if err != nil {
		return err
	}
	derived, report, mismatched, err := DeriveUpstreamEventIDs(raw)
	if err != nil {
		return err
	}

	for _, r := range report {
		fmt.Printf("event-id index=%d derived=%s claimed=%s match=%t\n", r.Index, r.Derived, r.Claimed, r.Match)
	}

	wrote := "none"
	if out != "" {
		if _, err := os.Stat(out); err == nil {
			return fmt.Errorf("refusing to overwrite existing --out file: %s", out)
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.WriteFile(out, derived, 0o600); err != nil {
			return err
		}
		wrote = out
	}
	fmt.Printf("event-id summary items=%d mismatched=%d wrote=%s\n", len(report), mismatched, wrote)
	if out == "" && mismatched > 0 {
		return fmt.Errorf("event-id: %d item(s) carry a producer-authored digest that does not match the derived identity", mismatched)
	}
	return nil
}

// EventIDDerivation records the outcome for one item.
type EventIDDerivation struct {
	Index   int
	Claimed string
	Derived string
	Match   bool
}

// DeriveUpstreamEventIDs recomputes every item's event_id from the canonical
// identity fields and returns the corrected payload bytes.
//
// Key order of JSON objects is not semantically significant, and the canonical
// schema is order-independent; the returned bytes are therefore a re-encoding,
// not a byte-preserving patch. Numbers are decoded with UseNumber so numeric
// literals survive the round trip unchanged.
func DeriveUpstreamEventIDs(raw []byte) ([]byte, []EventIDDerivation, int, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, nil, 0, fmt.Errorf("event-id: upstream is not a JSON object: %w", err)
	}

	asset, _ := doc["asset"].(string)
	if asset == "" {
		return nil, nil, 0, fmt.Errorf("event-id: report asset is required to derive identity")
	}

	rawItems, ok := doc["items"]
	if !ok || rawItems == nil {
		return nil, nil, 0, fmt.Errorf("event-id: report has no items array")
	}
	items, ok := rawItems.([]any)
	if !ok {
		return nil, nil, 0, fmt.Errorf("event-id: items is not an array")
	}

	results := make([]EventIDDerivation, 0, len(items))
	mismatched := 0
	for i, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			return nil, nil, 0, fmt.Errorf("event-id: items[%d] is not an object", i)
		}
		title, _ := m["title"].(string)
		if intel.NormalizeTitle(title) == "" {
			return nil, nil, 0, fmt.Errorf("event-id: items[%d] has no title; refusing to derive identity", i)
		}
		urlPtr := optString(m["url"])
		sourcePtr := optString(m["source"])
		sourceKey := intel.DeriveSourceKey(urlPtr, sourcePtr)
		if sourceKey == "" {
			return nil, nil, 0, fmt.Errorf("event-id: items[%d] has neither url nor source; refusing to derive identity", i)
		}
		urlOrEmpty := ""
		if urlPtr != nil {
			urlOrEmpty = *urlPtr
		}
		derived := intel.ComputeEventID(
			asset,
			sourceKey,
			urlOrEmpty,
			intel.PublishedAtOrDay(optString(m["published_at"])),
			intel.NormalizeTitle(title),
		)
		claimed, _ := m["event_id"].(string)
		if claimed != derived {
			mismatched++
		}
		results = append(results, EventIDDerivation{Index: i, Claimed: claimed, Derived: derived, Match: claimed == derived})
		m["event_id"] = derived
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, nil, 0, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), results, mismatched, nil
}

func optString(v any) *string {
	s, ok := v.(string)
	if !ok || s == "" {
		return nil
	}
	return &s
}
