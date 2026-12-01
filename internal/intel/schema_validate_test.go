package intel

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func schemaRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func schemaFixture(t *testing.T, rel ...string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(append([]string{schemaRoot(t), "fixtures", "news"}, rel...)...))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// mutatedReport loads the primary valid fixture, applies mutate to the decoded
// report, and re-encodes it.
func mutatedReport(t *testing.T, mutate func(report, item map[string]any)) []byte {
	t.Helper()
	var report map[string]any
	if err := json.Unmarshal(schemaFixture(t, "openbot-report-v1-valid.json"), &report); err != nil {
		t.Fatal(err)
	}
	item := report["items"].([]any)[0].(map[string]any)
	mutate(report, item)
	out, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want *ValidationError code %q, got %T: %v", code, err, err)
	}
	if ve.Code != code {
		t.Fatalf("want code %q, got %q (%s)", code, ve.Code, ve.Message)
	}
}

func TestCanonicalSchemaMatchesSource(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(schemaRoot(t), "schemas", "news-report.v1.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(src, canonicalSchemaJSON) {
		t.Fatal("embedded canonical_schema.json differs from schemas/news-report.v1.schema.json")
	}
}

func TestSchemaAcceptsValidFixtures(t *testing.T) {
	for _, rel := range [][]string{
		{"openbot-report-v1-valid.json"},
		{"phase2", "valid-report.json"},
		{"phase2", "no-new-data.json"},
	} {
		if err := ValidateCanonicalSchema(schemaFixture(t, rel...)); err != nil {
			t.Errorf("%s: %v", filepath.Join(rel...), err)
		}
	}
}

func TestSchemaRejectsInvalidSchemaVersionFixture(t *testing.T) {
	err := ValidateCanonicalSchema(schemaFixture(t, "phase2", "invalid-schema-version.json"))
	requireCode(t, err, "schema_violation")
}

func TestSchemaMalformedJSON(t *testing.T) {
	for _, raw := range []string{``, `{`, `{"a":1} {"b":2}`, `not json`} {
		requireCode(t, ValidateCanonicalSchema([]byte(raw)), "malformed_json")
	}
}

func TestSchemaRejectsUnknownProperties(t *testing.T) {
	cases := map[string]func(report, item map[string]any){
		"top-level": func(r, _ map[string]any) { r["extra"] = 1 },
		"item":      func(_, i map[string]any) { i["extra"] = 1 },
		"producer":  func(r, _ map[string]any) { r["producer"].(map[string]any)["extra"] = 1 },
		"source_verification": func(_, i map[string]any) {
			i["source_verification"] = map[string]any{"extra": true}
		},
		"horizon map": func(_, i map[string]any) {
			i["impact_direction_by_horizon"] = map[string]any{"7d": "BULLISH"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			requireCode(t, ValidateCanonicalSchema(mutatedReport(t, mutate)), "schema_violation")
		})
	}
}

func TestSchemaRejectsForbiddenItemFields(t *testing.T) {
	for _, field := range []string{"impact_direction", "direction_label_1h", "economic_label_1h"} {
		raw := mutatedReport(t, func(_, i map[string]any) { i[field] = "BULLISH" })
		requireCode(t, ValidateCanonicalSchema(raw), "schema_violation")
	}
}

func TestSchemaRejectsMissingRequired(t *testing.T) {
	requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(r, _ map[string]any) { delete(r, "producer") })), "schema_violation")
	requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(_, i map[string]any) { delete(i, "event_id") })), "schema_violation")
	requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(r, _ map[string]any) {
		delete(r["producer"].(map[string]any), "role")
	})), "schema_violation")
}

func TestSchemaRejectsWrongType(t *testing.T) {
	cases := map[string]func(report, item map[string]any){
		"items object": func(r, _ map[string]any) { r["items"] = map[string]any{} },
		"asset number": func(r, _ map[string]any) { r["asset"] = 12 },
		"flag string":  func(_, i map[string]any) { i["feature_ready"] = "false" },
		"score string": func(_, i map[string]any) { i["sentiment_score"] = "0.5" },
		"assets array": func(_, i map[string]any) { i["affected_assets"] = []any{1} },
		"signal":       func(r, _ map[string]any) { r["trading_signal"] = "BUY" },
		"item signal":  func(_, i map[string]any) { i["trading_signal"] = map[string]any{} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			requireCode(t, ValidateCanonicalSchema(mutatedReport(t, mutate)), "schema_violation")
		})
	}
}

func TestSchemaNullability(t *testing.T) {
	// Non-nullable fields reject null.
	for name, mutate := range map[string]func(report, item map[string]any){
		"report_id": func(r, _ map[string]any) { r["report_id"] = nil },
		"title":     func(_, i map[string]any) { i["title"] = nil },
		"direction": func(_, i map[string]any) { i["direction"] = nil },
		"status":    func(r, _ map[string]any) { r["status"] = nil },
		"backfill":  func(_, i map[string]any) { i["backfill_excluded"] = nil },
	} {
		t.Run("reject "+name, func(t *testing.T) {
			requireCode(t, ValidateCanonicalSchema(mutatedReport(t, mutate)), "schema_violation")
		})
	}
	// Nullable fields accept null.
	raw := mutatedReport(t, func(r, i map[string]any) {
		r["overall_uncertainty"] = nil
		r["notes_ref"] = nil
		for _, k := range []string{"url", "source", "body", "uncertainty", "impact_score", "published_at",
			"observed_at", "affected_assets", "impact_direction_by_horizon", "impact_magnitude_by_horizon"} {
			i[k] = nil
		}
	})
	if err := ValidateCanonicalSchema(raw); err != nil {
		t.Fatal(err)
	}
}

func TestSchemaArrayMaxItems(t *testing.T) {
	assets := func(n int) func(_, item map[string]any) {
		return func(_, i map[string]any) {
			list := make([]any, n)
			for k := range list {
				list[k] = "BTC"
			}
			i["affected_assets"] = list
		}
	}
	if err := ValidateCanonicalSchema(mutatedReport(t, assets(32))); err != nil {
		t.Fatalf("32 assets: %v", err)
	}
	requireCode(t, ValidateCanonicalSchema(mutatedReport(t, assets(33))), "schema_violation")

	raw := mutatedReport(t, func(_, i map[string]any) {
		i["opposing_evidence"] = make([]any, 21)
		for k := range i["opposing_evidence"].([]any) {
			i["opposing_evidence"].([]any)[k] = "x"
		}
	})
	requireCode(t, ValidateCanonicalSchema(raw), "schema_violation")
}

func TestSchemaUnicodeStringLength(t *testing.T) {
	// Thai (3 bytes/rune) and emoji (4 bytes/rune): limits count code points, not bytes.
	for _, unit := range []string{"ก", "😀"} {
		okTitle := strings.Repeat(unit, 512)
		badTitle := strings.Repeat(unit, 513)
		if err := ValidateCanonicalSchema(mutatedReport(t, func(_, i map[string]any) { i["title"] = okTitle })); err != nil {
			t.Fatalf("512 x %q title: %v", unit, err)
		}
		requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(_, i map[string]any) { i["title"] = badTitle })), "schema_violation")

		okAgent := strings.Repeat(unit, 128)
		badAgent := strings.Repeat(unit, 129)
		if err := ValidateCanonicalSchema(mutatedReport(t, func(r, _ map[string]any) {
			r["producer"].(map[string]any)["agent_id"] = okAgent
		})); err != nil {
			t.Fatalf("128 x %q agent_id: %v", unit, err)
		}
		requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(r, _ map[string]any) {
			r["producer"].(map[string]any)["agent_id"] = badAgent
		})), "schema_violation")
	}
	// minLength: empty title rejected; 1-rune title accepted; language needs 2 runes.
	requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(_, i map[string]any) { i["title"] = "" })), "schema_violation")
	if err := ValidateCanonicalSchema(mutatedReport(t, func(_, i map[string]any) { i["title"] = "😀" })); err != nil {
		t.Fatal(err)
	}
	requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(_, i map[string]any) { i["language"] = "t" })), "schema_violation")
}

func TestSchemaEnumAndConst(t *testing.T) {
	cases := map[string]func(report, item map[string]any){
		"role":                func(r, _ map[string]any) { r["producer"].(map[string]any)["role"] = "admin" },
		"status":              func(r, _ map[string]any) { r["status"] = "DONE" },
		"verification_status": func(_, i map[string]any) { i["verification_status"] = "MAYBE" },
		"direction":           func(_, i map[string]any) { i["direction"] = "bullish" },
		"schema_version":      func(r, _ map[string]any) { r["schema_version"] = "openbot_intel_report.v2" },
		"qualifier":           func(_, i map[string]any) { i["verification_qualifier"] = "UPSTREAM_REVIEW" },
		"horizon direction": func(_, i map[string]any) {
			i["impact_direction_by_horizon"] = map[string]any{"1h": "UP"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			requireCode(t, ValidateCanonicalSchema(mutatedReport(t, mutate)), "schema_violation")
		})
	}
}

func TestSchemaPattern(t *testing.T) {
	requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(r, _ map[string]any) { r["report_id"] = "not-a-ulid" })), "schema_violation")
	requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(r, _ map[string]any) { r["asset"] = "btcusdt" })), "schema_violation")
	requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(_, i map[string]any) { i["event_id"] = "v1:sha256:abc" })), "schema_violation")
}

func TestSchemaNumericRange(t *testing.T) {
	cases := map[string]func(report, item map[string]any){
		"overall above": func(r, _ map[string]any) { r["overall_uncertainty"] = 1.5 },
		"overall below": func(r, _ map[string]any) { r["overall_uncertainty"] = -0.01 },
		"sentiment low": func(_, i map[string]any) { i["sentiment_score"] = -1.1 },
		"sentiment hi":  func(_, i map[string]any) { i["sentiment_score"] = 1.0001 },
		"impact":        func(_, i map[string]any) { i["impact_score"] = 2 },
		"magnitude": func(_, i map[string]any) {
			i["impact_magnitude_by_horizon"] = map[string]any{"1h": 1.2}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			requireCode(t, ValidateCanonicalSchema(mutatedReport(t, mutate)), "schema_violation")
		})
	}
	// Boundaries are inclusive.
	raw := mutatedReport(t, func(r, i map[string]any) {
		r["overall_uncertainty"] = 0
		i["sentiment_score"] = -1
		i["impact_score"] = 1
	})
	if err := ValidateCanonicalSchema(raw); err != nil {
		t.Fatal(err)
	}
}

func TestSchemaConditionalFeatureReady(t *testing.T) {
	ready := func(i map[string]any) {
		i["feature_ready"] = true
		i["verification_status"] = "VERIFIED"
		i["verification_qualifier"] = "FULL"
		i["reviewed_at"] = "2026-11-30T04:30:00Z"
		i["reviewer"] = "reviewer-1"
		i["feature_available_at"] = "2026-11-30T04:31:00Z"
		i["backfill_excluded"] = false
	}
	if err := ValidateCanonicalSchema(mutatedReport(t, func(_, i map[string]any) { ready(i) })); err != nil {
		t.Fatalf("complete feature_ready item: %v", err)
	}

	cases := map[string]func(i map[string]any){
		"unverified":       func(i map[string]any) { i["verification_status"] = "UNVERIFIED" },
		"null reviewed_at": func(i map[string]any) { i["reviewed_at"] = nil },
		"null reviewer":    func(i map[string]any) { i["reviewer"] = nil },
		"empty reviewer":   func(i map[string]any) { i["reviewer"] = "" },
		"no available_at":  func(i map[string]any) { i["feature_available_at"] = nil },
		"missing field":    func(i map[string]any) { delete(i, "backfill_excluded") },
		"backfill true":    func(i map[string]any) { i["backfill_excluded"] = true },
	}
	for name, tweak := range cases {
		t.Run("ready/"+name, func(t *testing.T) {
			raw := mutatedReport(t, func(_, i map[string]any) { ready(i); tweak(i) })
			requireCode(t, ValidateCanonicalSchema(raw), "schema_violation")
		})
	}

	t.Run("not ready with feature_available_at", func(t *testing.T) {
		raw := mutatedReport(t, func(_, i map[string]any) {
			i["feature_ready"] = false
			i["feature_available_at"] = "2026-11-30T04:31:00Z"
		})
		requireCode(t, ValidateCanonicalSchema(raw), "schema_violation")
	})
	t.Run("not ready missing feature_available_at", func(t *testing.T) {
		raw := mutatedReport(t, func(_, i map[string]any) {
			i["feature_ready"] = false
			delete(i, "feature_available_at")
		})
		requireCode(t, ValidateCanonicalSchema(raw), "schema_violation")
	})
	t.Run("rejected cannot be ready", func(t *testing.T) {
		raw := mutatedReport(t, func(_, i map[string]any) { ready(i); i["verification_status"] = "REJECTED" })
		requireCode(t, ValidateCanonicalSchema(raw), "schema_violation")
	})
	t.Run("unverified with qualifier", func(t *testing.T) {
		raw := mutatedReport(t, func(_, i map[string]any) {
			i["verification_status"] = "UNVERIFIED"
			i["verification_qualifier"] = "FULL"
		})
		requireCode(t, ValidateCanonicalSchema(raw), "schema_violation")
	})
	t.Run("NO_NEW_DATA with items", func(t *testing.T) {
		raw := mutatedReport(t, func(r, _ map[string]any) { r["status"] = "NO_NEW_DATA" })
		requireCode(t, ValidateCanonicalSchema(raw), "schema_violation")
	})
}

func TestSchemaRejectsNonUTCTimestamps(t *testing.T) {
	bad := []string{
		"2026-11-30T04:20:21+07:00",
		"2026-11-30T04:20:21",
		"2026-11-30T04:20:21z",
		"2026-13-45T04:20:21Z",
		"2026-11-30 04:20:21Z",
		"yesterday",
	}
	for _, ts := range bad {
		t.Run(ts, func(t *testing.T) {
			requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(r, _ map[string]any) { r["produced_at"] = ts })), "invalid_datetime")
			requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(_, i map[string]any) { i["observed_at"] = ts })), "invalid_datetime")
		})
	}
	// Fractional seconds in UTC remain valid; wrong JSON type is a plain violation.
	if err := ValidateCanonicalSchema(mutatedReport(t, func(r, _ map[string]any) { r["as_of"] = "2026-11-30T04:19:14.123456Z" })); err != nil {
		t.Fatal(err)
	}
	requireCode(t, ValidateCanonicalSchema(mutatedReport(t, func(r, _ map[string]any) { r["as_of"] = 1700000000 })), "schema_violation")
}

func TestSchemaFailsClosedOnUnsupportedConstructs(t *testing.T) {
	cases := map[string]string{
		"unknown keyword":    `{"patternProperties":{"^a":{}}}`,
		"else":               `{"if":{"type":"string"},"then":{},"else":{"type":"number"}}`,
		"external ref":       `{"$ref":"https://example.com/other.json"}`,
		"missing def":        `{"$ref":"#/$defs/nope","$defs":{}}`,
		"unsupported format": `{"format":"email"}`,
		"unknown type":       `{"type":"decimal"}`,
		"oneOf":              `{"oneOf":[{"type":"string"}]}`,
		"ref cycle":          `{"$ref":"#/$defs/a","$defs":{"a":{"$ref":"#/$defs/a"}}}`,
	}
	for name, schema := range cases {
		t.Run(name, func(t *testing.T) {
			v, err := newSchemaValidator([]byte(schema))
			if err != nil {
				t.Fatal(err)
			}
			err = v.Validate([]byte(`"x"`))
			if err == nil {
				t.Fatal("expected fail-closed error")
			}
			var unsup *unsupportedError
			if !errors.As(err, &unsup) {
				t.Fatalf("want unsupportedError, got %T: %v", err, err)
			}
			if isValidationError(err) {
				t.Fatal("unsupported construct must not masquerade as a ValidationError")
			}
		})
	}
}

func TestSchemaIgnoresAnnotations(t *testing.T) {
	v, err := newSchemaValidator([]byte(`{
		"$schema":"https://json-schema.org/draft/2020-12/schema","$id":"x","title":"t",
		"description":"d","default":1,"examples":[1],"deprecated":true,"type":"integer"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Validate([]byte(`3.0`)); err != nil {
		t.Fatal(err)
	}
	requireCode(t, v.Validate([]byte(`3.5`)), "schema_violation")
}

func TestSchemaSubsetKeywords(t *testing.T) {
	v, err := newSchemaValidator([]byte(`{
		"type":"object",
		"additionalProperties":{"type":"integer","minimum":1,"maximum":3},
		"properties":{"tags":{"type":"array","minItems":1,"items":{"type":"string"}},
		               "k":{"const":{"a":[1,2.0]}}},
		"not":{"required":["banned"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Validate([]byte(`{"x":2,"tags":["a"],"k":{"a":[1,2]}}`)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"x":4}`, `{"x":"2"}`, `{"tags":[]}`, `{"banned":1}`, `{"k":{"a":[1,3]}}`, `[]`,
	} {
		requireCode(t, v.Validate([]byte(bad)), "schema_violation")
	}
}
