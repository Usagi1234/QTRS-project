package mvp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type botCall struct{ path, auth, body string }

// botHarness is a loopback Discord: the bot endpoint answers botStatus in
// order (the last one repeats) and the webhook always accepts.
func botHarness(t *testing.T, botStatus ...int) (*WebhookNotifier, func() []botCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []botCall
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, botCall{r.URL.Path, r.Header.Get("Authorization"), string(b)})
		if strings.HasPrefix(r.URL.Path, "/channels/") {
			w.WriteHeader(botStatus[min(n, len(botStatus)-1)])
			n++
		}
	}))
	t.Cleanup(srv.Close)
	wn := newWebhookNotifier(srv.URL + "/hook")
	wn.useBot(srv.URL, "42", "secret-token")
	return wn, func() []botCall {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := wn.Close(ctx); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
}

func TestTheBotPostsTheCardWithItsButtons(t *testing.T) {
	n, done := botHarness(t, http.StatusOK)
	n.NotifyCard("a", Card{Title: "one", Buttons: closeButton(SideLong, "x")})
	got := done()
	if len(got) != 1 || got[0].path != "/channels/42/messages" || got[0].auth != "Bot secret-token" ||
		!strings.Contains(got[0].body, `"custom_id":"qtrs-close:x"`) || strings.Contains(got[0].body, "secret-token") {
		t.Fatalf("%+v", got)
	}
}

// A refused bot must neither lose the notice nor give its token to the webhook.
func TestARefusedBotFallsBackToTheWebhook(t *testing.T) {
	n, done := botHarness(t, http.StatusForbidden)
	n.NotifyCard("a", Card{Title: "one"})
	got := done()
	if len(got) != 2 || got[1].path != "/hook" || got[1].auth != "" || !strings.Contains(got[1].body, "one") {
		t.Fatalf("%+v", got)
	}
	if sent, failed, _ := n.Stats(); sent != 1 || failed != 0 {
		t.Fatalf("sent=%d failed=%d", sent, failed)
	}
}

func TestABotRetryCarriesTheSameNonce(t *testing.T) {
	n, done := botHarness(t, http.StatusBadGateway, http.StatusOK)
	n.NotifyCard("a", Card{Title: "one"})
	got := done()
	if len(got) != 2 || got[0].body != got[1].body {
		t.Fatalf("%+v", got)
	}
	var m struct {
		Nonce        string
		EnforceNonce bool `json:"enforce_nonce"`
	}
	if json.Unmarshal([]byte(got[1].body), &m) != nil || m.Nonce == "" || len(m.Nonce) > 25 || !m.EnforceNonce {
		t.Fatalf("%+v", m)
	}
}

// Discord drops a message whose nonce it has just seen, so two notices made at
// the same instant must not share one.
func TestTwoNoticesOfTheSameInstantHaveDifferentNonces(t *testing.T) {
	n, done := botHarness(t, http.StatusOK)
	at := time.Now().UTC()
	n.queue <- notifyItem{card: Card{Title: "one"}, atUTC: at}
	n.queue <- notifyItem{card: Card{Title: "two"}, atUTC: at}
	seen := map[string]bool{}
	for _, c := range done() {
		var m struct{ Nonce string }
		if json.Unmarshal([]byte(c.body), &m) != nil || m.Nonce == "" || len(m.Nonce) > 25 {
			t.Fatalf("%+v", c)
		}
		seen[m.Nonce] = true
	}
	if len(seen) != 2 {
		t.Fatalf("%v", seen)
	}
}

func TestTheBotIsUsedOnlyWhenItsTokenIsPresent(t *testing.T) {
	cfg := loadNotifierTestConfig(t, true)
	cfg.Discord.BotTokenEnvVar = "QTRS_TEST_BOT_TOKEN"
	t.Setenv("QTRS_TEST_WEBHOOK", "http://127.0.0.1:1/hook")
	t.Setenv("QTRS_TEST_BOT_TOKEN", "")
	if n := NewNotifier(cfg).(*WebhookNotifier); n.botURL != "" {
		t.Fatal("a missing token enabled the bot")
	}
	t.Setenv("QTRS_TEST_BOT_TOKEN", "x")
	if n := NewNotifier(cfg).(*WebhookNotifier); n.botURL != discordAPI+"/channels/"+cfg.Discord.ChannelID+"/messages" {
		t.Fatal(n.botURL)
	}
	cfg.Discord.BotTokenEnvVar = "MTU4.abc.def"
	if cfg.Validate() == nil {
		t.Fatal("a token was accepted in place of a variable name")
	}
}
