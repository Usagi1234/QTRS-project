package notification

import (
	"strings"
	"testing"
)

func TestComposeResearchSummaryRedactsAndClamps(t *testing.T) {
	long := make([]rune, 2500)
	for i := range long {
		long[i] = 'ก'
	}
	content := ComposeResearchSummary(
		"BTCUSDT",
		"หัวข้อทดสอบ",
		string(long),
		"The Block",
		[]string{"ข้อเท็จจริง A", "Bearer SUPERSECRETTOKEN"},
		[]string{"การประเมิน B", "api_key=abc123"},
		[]string{"https://discord.com/api/webhooks/123/secret-token", "https://example.com/a"},
	)
	for _, bad := range []string{"SUPERSECRETTOKEN", "abc123", "secret-token"} {
		if strings.Contains(content, bad) {
			t.Fatalf("secrets leaked (%s): %s", bad, content)
		}
	}
	if len([]rune(content)) > MaxDiscordContentRunes {
		t.Fatalf("content too long: %d", len([]rune(content)))
	}
	for _, need := range []string{"RESEARCH SIGNAL", "ข้อเท็จจริง", "การประเมิน"} {
		if !strings.Contains(content, need) {
			t.Fatalf("missing %q in %s", need, content)
		}
	}
}

func TestFakeTransportRecords(t *testing.T) {
	ft := &FakeTransport{
		Script: []SendResult{
			{Kind: "sent", Status: 204, Ack: "fake-ok", MessageID: "fake-1"},
			{Kind: "retryable", Status: 429},
			{Kind: "permanent", Status: 401},
		},
	}
	if ft.Send(nil, []byte(`{"content":"hi"}`)).Kind != "sent" || len(ft.Calls) != 1 {
		t.Fatalf("first call failed calls=%d", len(ft.Calls))
	}
	if ft.Send(nil, []byte("a")).Kind != "retryable" {
		t.Fatal("expected scripted retryable")
	}
	if ft.Send(nil, []byte("b")).Kind != "permanent" {
		t.Fatal("expected scripted permanent")
	}
}
