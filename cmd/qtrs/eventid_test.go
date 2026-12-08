package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Minimal upstream envelope carrying the identity fields of the retained
// payload from the failed run 8c817e87-111e-4b8a-a4a6-e286ade86cb0, with the
// producer-authored digest that caused `local quarantine: event_id_mismatch`.
const run8c817e87Upstream = `{"schema_version":"openbot_intel_report.v1",` +
	`"report_id":"01M970P6JJTB9BX6GKXSPXM2X3","asset":"BTCUSDT","status":"OK",` +
	`"items":[{"event_id":"v1:sha256:cc5497c32c8e009ee158aff0749751ec2de09529e9e42ab3b6410c68b15f9b6e",` +
	`"title":"Bitquery รายงานการทดลองธุรกรรม Bitcoin แบบ PQSB จำนวน 228 รายการ พร้อมข้อจำกัดด้านความปลอดภัย",` +
	`"url":"https://www.bitquery.io/investigations/quantum-safe-bitcoin-transactions-onchain",` +
	`"source":"Bitquery","published_at":"2026-12-06T13:00:00Z","sentiment_score":0.0,` +
	`"verification_status":"UNVERIFIED","feature_ready":false}]}`

const run8c817e87Derived = "v1:sha256:7dc6a3e057f3e149e30f778177812067a050ff93f1e16f893ea3f43f2d596a91"

func TestDeriveUpstreamEventIDsCorrectsProducerDigest(t *testing.T) {
	out, results, mismatched, err := DeriveUpstreamEventIDs([]byte(run8c817e87Upstream))
	if err != nil {
		t.Fatal(err)
	}
	if mismatched != 1 || len(results) != 1 {
		t.Fatalf("got mismatched=%d results=%d, want 1/1", mismatched, len(results))
	}
	if results[0].Match {
		t.Fatal("producer digest must not be reported as matching")
	}
	if results[0].Derived != run8c817e87Derived {
		t.Fatalf("derived %s, want %s", results[0].Derived, run8c817e87Derived)
	}

	var doc struct {
		ReportID string `json:"report_id"`
		Asset    string `json:"asset"`
		Items    []struct {
			EventID        string   `json:"event_id"`
			Title          string   `json:"title"`
			SentimentScore *float64 `json:"sentiment_score"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Items[0].EventID != run8c817e87Derived {
		t.Fatalf("rewritten event_id = %s", doc.Items[0].EventID)
	}
	// Everything else must survive the re-encoding.
	if doc.ReportID != "01M970P6JJTB9BX6GKXSPXM2X3" || doc.Asset != "BTCUSDT" {
		t.Fatalf("envelope fields changed: %+v", doc)
	}
	if !strings.Contains(doc.Items[0].Title, "Bitquery") {
		t.Fatalf("title changed: %q", doc.Items[0].Title)
	}
	if doc.Items[0].SentimentScore == nil || *doc.Items[0].SentimentScore != 0 {
		t.Fatalf("numeric field did not survive the round trip: %+v", doc.Items[0].SentimentScore)
	}
	// Non-ASCII must stay literal, matching §7.4's ensure_ascii=false form.
	// The escape marker is built at run time so this source file contains no
	// escape sequence of its own.
	escapeMarker := string([]byte{'\\', 'u'})
	if strings.Contains(string(out), escapeMarker) {
		t.Fatalf("output contains a %s escape sequence; §7.4 pins ensure_ascii=false", escapeMarker)
	}
	if !strings.Contains(string(out), "บ") {
		t.Fatal("output lost its literal non-ASCII content")
	}
}

// A second derivation of the already-corrected payload must be a no-op.
func TestDeriveUpstreamEventIDsIsIdempotent(t *testing.T) {
	once, _, _, err := DeriveUpstreamEventIDs([]byte(run8c817e87Upstream))
	if err != nil {
		t.Fatal(err)
	}
	twice, _, mismatched, err := DeriveUpstreamEventIDs(once)
	if err != nil {
		t.Fatal(err)
	}
	if mismatched != 0 {
		t.Fatalf("second pass reported %d mismatches", mismatched)
	}
	if string(once) != string(twice) {
		t.Fatal("derivation is not idempotent")
	}
}

// Identity inputs are never invented: a missing title or missing url+source
// must refuse rather than hash a partial payload.
func TestDeriveUpstreamEventIDsRefusesIncompleteIdentity(t *testing.T) {
	cases := map[string]string{
		"no title":         `{"asset":"BTCUSDT","items":[{"event_id":"x","title":"   ","url":"https://a.test/x"}]}`,
		"no url or source": `{"asset":"BTCUSDT","items":[{"event_id":"x","title":"t"}]}`,
		"no asset":         `{"items":[{"event_id":"x","title":"t","url":"https://a.test/x"}]}`,
		"no items":         `{"asset":"BTCUSDT"}`,
		"items not array":  `{"asset":"BTCUSDT","items":{}}`,
		"not an object":    `[]`,
	}
	for name, raw := range cases {
		if _, _, _, err := DeriveUpstreamEventIDs([]byte(raw)); err == nil {
			t.Fatalf("%s: expected refusal, got none", name)
		}
	}
}

func TestRunEventIDReportOnlyFailsOnMismatchAndWritesNothing(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "upstream.json")
	if err := os.WriteFile(in, []byte(run8c817e87Upstream), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runEventID([]string{"--upstream", in}); err == nil {
		t.Fatal("report-only mode must exit non-zero on a mismatch")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("report-only mode wrote files: %d entries", len(entries))
	}
}

func TestRunEventIDWritesCorrectedCopyAndRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "upstream.json")
	out := filepath.Join(dir, "corrected.json")
	if err := os.WriteFile(in, []byte(run8c817e87Upstream), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runEventID([]string{"--upstream", in, "--out", out}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), run8c817e87Derived) {
		t.Fatal("corrected copy does not carry the derived event_id")
	}
	// The input must be left untouched.
	orig, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(orig) != run8c817e87Upstream {
		t.Fatal("input file was modified in place")
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("output mode = %v, want 0600", info.Mode().Perm())
	}
	if err := runEventID([]string{"--upstream", in, "--out", out}); err == nil {
		t.Fatal("must refuse to overwrite an existing --out file")
	}
}

func TestRunEventIDFlagHandling(t *testing.T) {
	if err := runEventID(nil); err == nil {
		t.Fatal("missing --upstream must fail")
	}
	if err := runEventID([]string{"--upstream"}); err == nil {
		t.Fatal("dangling --upstream must fail")
	}
	if err := runEventID([]string{"--upstream", "x", "--out"}); err == nil {
		t.Fatal("dangling --out must fail")
	}
	if err := runEventID([]string{"--nope"}); err == nil {
		t.Fatal("unknown flag must fail")
	}
}
