package notification

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCanonicalAcceptanceBudgetEventKeyConstant(t *testing.T) {
	want := "qtrs:p3-001:r1:discord_acceptance_budget"
	if CanonicalAcceptanceBudgetEventKey != want {
		t.Fatalf("got %q want %q", CanonicalAcceptanceBudgetEventKey, want)
	}
	if ChannelDiscordAcceptance != "discord_acceptance_test" {
		t.Fatalf("channel=%q", ChannelDiscordAcceptance)
	}
}

func TestAcceptancePayloadFixedContent(t *testing.T) {
	raw, err := AcceptancePayload()
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	content, _ := payload["content"].(string)
	if content != FixedAcceptanceContent {
		t.Fatalf("content mismatch")
	}
	if len(payload) != 2 {
		t.Fatalf("payload key count=%d want=2 keys=%v", len(payload), payload)
	}
	if _, ok := payload["content"]; !ok {
		t.Fatal("content key required")
	}
	if _, ok := payload["allowed_mentions"]; !ok {
		t.Fatal("allowed_mentions key required")
	}
	if _, ok := payload["qtrs_kind"]; ok {
		t.Fatal("qtrs_kind must be absent from acceptance wire payload")
	}
	mentions, ok := payload["allowed_mentions"].(map[string]any)
	if !ok {
		t.Fatalf("allowed_mentions type %T", payload["allowed_mentions"])
	}
	parse, ok := mentions["parse"].([]any)
	if !ok || len(parse) != 0 {
		t.Fatalf("allowed_mentions.parse=%v", mentions["parse"])
	}
	s := string(raw)
	if strings.Contains(s, "Bearer ") || strings.Contains(strings.ToLower(s), "webhook") {
		t.Fatal("payload must not embed secrets")
	}
}
