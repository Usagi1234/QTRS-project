package notification

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPDiscordTransportRequiresChannelAndMessageID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.RawQuery, "wait=true") {
			t.Errorf("expected wait=true query, got %q", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"m1","channel_id":"c-expected"}`)
	}))
	defer srv.Close()

	tr := &HTTPDiscordTransport{
		WebhookURL:        srv.URL,
		Wait:              true,
		ExpectedChannelID: "c-expected",
		Client:            srv.Client(),
	}
	res := tr.Send(context.Background(), []byte(`{"content":"x"}`))
	if res.Kind != "sent" || res.MessageID != "m1" || res.ChannelID != "c-expected" {
		t.Fatalf("got %+v", res)
	}
}

func TestHTTPDiscordTransportMissingAckIsUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	tr := &HTTPDiscordTransport{WebhookURL: srv.URL, ExpectedChannelID: "c1", Client: srv.Client()}
	res := tr.Send(context.Background(), []byte(`{}`))
	if res.Kind != "unknown" {
		t.Fatalf("expected unknown, got %+v", res)
	}
}

func TestHTTPDiscordTransportChannelMismatchPermanent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"m1","channel_id":"other"}`)
	}))
	defer srv.Close()
	tr := &HTTPDiscordTransport{WebhookURL: srv.URL, ExpectedChannelID: "c-expected", Client: srv.Client()}
	res := tr.Send(context.Background(), []byte(`{}`))
	if res.Kind != "permanent" {
		t.Fatalf("expected permanent, got %+v", res)
	}
}

func TestHTTPDiscordTransportRequiresExpectedChannel(t *testing.T) {
	tr := &HTTPDiscordTransport{WebhookURL: "http://example.invalid", ExpectedChannelID: ""}
	res := tr.Send(context.Background(), []byte(`{}`))
	if res.Kind != "permanent" {
		t.Fatalf("expected permanent, got %+v", res)
	}
}

func TestAcceptancePayloadIsSynthetic(t *testing.T) {
	raw, err := AcceptancePayload()
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	// APR-020: acceptance identity lives in the DB channel column + canonical event_key,
	// not in the wire body. Synthetic = exact fixed test content; wire = Discord API keys only.
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("payload json: %v", err)
	}
	if len(m) != 2 || m["content"] != FixedAcceptanceContent {
		t.Fatalf("payload must be exactly {content: FixedAcceptanceContent, allowed_mentions}: %s", s)
	}
	if _, ok := m["allowed_mentions"]; !ok {
		t.Fatalf("missing allowed_mentions: %s", s)
	}
	if strings.Contains(s, ChannelDiscordAcceptance) || strings.Contains(s, "qtrs_kind") {
		t.Fatalf("internal channel marker must not be on the wire: %s", s)
	}
	if !strings.Contains(s, "ไม่ใช่ข่าวหรือสัญญาณซื้อขาย") {
		t.Fatal("missing not-news/not-signal disclaimer")
	}
	if strings.Contains(s, "Bearer ") || strings.Contains(strings.ToLower(s), "webhook") {
		t.Fatal("payload must not embed secrets")
	}
	if strings.Contains(s, "VERIFIED") {
		t.Fatal("must not forge VERIFIED news")
	}
	if !strings.Contains(s, "ทดสอบ QTRS Phase 3") {
		t.Fatal("missing fixed Thai body")
	}
}
