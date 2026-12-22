package mvp

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TESTS FOR THE INCOMING COMMAND TRANSPORT.
//
// Everything here runs against httptest over the loopback interface. No real
// Discord endpoint is contacted and no real application key exists: the test
// mints its own Ed25519 keypair, so the verification path is exercised with a
// key whose private half is known only to the test.

type discordHarness struct {
	recv   *InteractionReceiver
	priv   ed25519.PrivateKey
	cfg    *Config
	clock  *time.Time
	engine *Engine
}

func newDiscordHarness(t *testing.T) *discordHarness {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("minting a test keypair failed: %v", err)
	}
	const envVar = "QTRS_TEST_DISCORD_PUBLIC_KEY"
	t.Setenv(envVar, hex.EncodeToString(pub))

	cfg := loopbackConfig(t)
	enabled := true
	cfg.Discord.InteractionsEnabled = &enabled
	cfg.Discord.PublicKeyEnvVar = envVar
	cfg.Discord.GuildID = "guild-authorized"
	cfg.Discord.ApplicationID = "app-authorized"

	l, err := NewLoopback(cfg, ScenarioNominal, ActionLong, loopbackAt)
	if err != nil {
		t.Fatalf("composing the loopback failed: %v", err)
	}
	if err := l.Prepare(context.Background(), false); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	recv, err := NewInteractionReceiver(cfg, l.Runtime.Controller(), l.Runtime.now)
	if err != nil {
		t.Fatalf("building the receiver failed: %v", err)
	}
	return &discordHarness{recv: recv, priv: priv, cfg: cfg, clock: l.Clock, engine: l.Runtime.Engine()}
}

// post signs the body the way Discord does and delivers it.
func (h *discordHarness) post(body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	ts := fmt.Sprintf("%d", h.clock.Unix())
	sig := ed25519.Sign(h.priv, append([]byte(ts), body...))
	req := httptest.NewRequest(http.MethodPost, "/interactions", strings.NewReader(body))
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
	req.Header.Set("X-Signature-Timestamp", ts)
	if mutate != nil {
		mutate(req)
	}
	w := httptest.NewRecorder()
	h.recv.ServeHTTP(w, req)
	return w
}

func interactionBody(id, name, user, channel, guild, app string) string {
	return fmt.Sprintf(`{"id":%q,"application_id":%q,"type":2,"guild_id":%q,"channel_id":%q,`+
		`"member":{"user":{"id":%q}},"data":{"name":%q}}`, id, app, guild, channel, user, name)
}

func (h *discordHarness) ownerBody(id, name string) string {
	return interactionBody(id, name, h.cfg.Discord.OwnerUserID, h.cfg.Discord.ChannelID,
		h.cfg.Discord.GuildID, h.cfg.Discord.ApplicationID)
}

func TestTheInteractionTransportIsOffUnlessTheOwnerEnablesIt(t *testing.T) {
	cfg := loopbackConfig(t)
	l, err := NewLoopback(cfg, ScenarioNominal, ActionLong, loopbackAt)
	if err != nil {
		t.Fatalf("composing the loopback failed: %v", err)
	}
	// The shipped policy leaves it off, and that must be enough to refuse
	// construction: a command endpoint must not come into being by accident.
	if _, err := NewInteractionReceiver(cfg, l.Runtime.Controller(), nil); !errors.Is(err,
		ErrInteractionDisabled) {
		t.Fatalf("a disabled transport was constructed: %v", err)
	}

	enabled := true
	cfg.Discord.InteractionsEnabled = &enabled
	cfg.Discord.PublicKeyEnvVar = ""
	if _, err := NewInteractionReceiver(cfg, l.Runtime.Controller(), nil); err == nil {
		t.Fatal("the transport was enabled with no verification key configured")
	}
	cfg.Discord.PublicKeyEnvVar = "QTRS_TEST_DISCORD_PUBLIC_KEY_ABSENT"
	if _, err := NewInteractionReceiver(cfg, l.Runtime.Controller(), nil); err == nil {
		t.Fatal("the transport was enabled with an empty verification key")
	}
	t.Setenv("QTRS_TEST_DISCORD_PUBLIC_KEY_ABSENT", "not-hex")
	if _, err := NewInteractionReceiver(cfg, l.Runtime.Controller(), nil); err == nil {
		t.Fatal("the transport accepted a key that is not a hex Ed25519 key")
	}
	t.Setenv("QTRS_TEST_DISCORD_PUBLIC_KEY_ABSENT", hex.EncodeToString([]byte("too short")))
	if _, err := NewInteractionReceiver(cfg, l.Runtime.Controller(), nil); err == nil {
		t.Fatal("the transport accepted a key of the wrong length")
	}
}

func TestAnUnsignedOrMisSignedInteractionIsRefusedBeforeAnythingHappens(t *testing.T) {
	h := newDiscordHarness(t)
	body := h.ownerBody("i-1", "start")

	cases := map[string]func(*http.Request){
		"no signature header": func(r *http.Request) { r.Header.Del("X-Signature-Ed25519") },
		"no timestamp header": func(r *http.Request) { r.Header.Del("X-Signature-Timestamp") },
		"signature not hex":   func(r *http.Request) { r.Header.Set("X-Signature-Ed25519", "zzzz") },
		"signature of the wrong length": func(r *http.Request) {
			r.Header.Set("X-Signature-Ed25519", hex.EncodeToString([]byte("short")))
		},
		"a valid signature over a different timestamp": func(r *http.Request) {
			r.Header.Set("X-Signature-Timestamp", fmt.Sprintf("%d", h.clock.Unix()+1))
		},
	}
	for name, mutate := range cases {
		w := h.post(body, mutate)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s produced %d, want 401", name, w.Code)
		}
		// The refusal must not say what was wrong, and must not leak the Owner
		// id, the channel or the guild.
		for _, leak := range []string{h.cfg.Discord.OwnerUserID, h.cfg.Discord.ChannelID,
			h.cfg.Discord.GuildID} {
			if leak != "" && strings.Contains(w.Body.String(), leak) {
				t.Fatalf("%s leaked %q", name, leak)
			}
		}
	}
	// A body change with a signature over the ORIGINAL body must fail too.
	ts := fmt.Sprintf("%d", h.clock.Unix())
	sig := ed25519.Sign(h.priv, append([]byte(ts), body...))
	tampered := h.ownerBody("i-1", "close-session")
	req := httptest.NewRequest(http.MethodPost, "/interactions", strings.NewReader(tampered))
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
	req.Header.Set("X-Signature-Timestamp", ts)
	w := httptest.NewRecorder()
	h.recv.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a tampered body was accepted with %d", w.Code)
	}

	if h.recv.Accepted != 0 {
		t.Fatalf("%d unverified interactions reached the controller", h.recv.Accepted)
	}
	if h.engine.Accounting().SessionID != "" {
		t.Fatal("an unverified interaction started a session")
	}
	if h.recv.Unverified == 0 {
		t.Fatal("the refusals were not counted")
	}
}

func TestAValidlySignedButOldInteractionIsStillRefused(t *testing.T) {
	h := newDiscordHarness(t)
	body := h.ownerBody("i-old", "start")
	// Sign with a timestamp well outside the window; the signature itself is
	// perfectly valid, which is exactly the captured-request case.
	ts := fmt.Sprintf("%d", h.clock.Add(-30*time.Minute).Unix())
	sig := ed25519.Sign(h.priv, append([]byte(ts), body...))
	req := httptest.NewRequest(http.MethodPost, "/interactions", strings.NewReader(body))
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
	req.Header.Set("X-Signature-Timestamp", ts)
	w := httptest.NewRecorder()
	h.recv.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a stale interaction produced %d, want 401", w.Code)
	}
	if h.recv.Stale != 1 || h.recv.Accepted != 0 {
		t.Fatalf("stale=%d accepted=%d", h.recv.Stale, h.recv.Accepted)
	}
	// A FUTURE timestamp is just as unacceptable.
	ts = fmt.Sprintf("%d", h.clock.Add(30*time.Minute).Unix())
	sig = ed25519.Sign(h.priv, append([]byte(ts), body...))
	req = httptest.NewRequest(http.MethodPost, "/interactions", strings.NewReader(body))
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
	req.Header.Set("X-Signature-Timestamp", ts)
	w = httptest.NewRecorder()
	h.recv.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a future-dated interaction produced %d, want 401", w.Code)
	}
}

func TestOnlyTheOwnerInTheAuthorizedChannelGuildAndApplicationIsObeyed(t *testing.T) {
	h := newDiscordHarness(t)
	d := h.cfg.Discord
	cases := map[string]string{
		"another user":        interactionBody("s-1", "start", "someone-else", d.ChannelID, d.GuildID, d.ApplicationID),
		"another channel":     interactionBody("s-2", "start", d.OwnerUserID, "other-channel", d.GuildID, d.ApplicationID),
		"another guild":       interactionBody("s-3", "start", d.OwnerUserID, d.ChannelID, "other-guild", d.ApplicationID),
		"another application": interactionBody("s-4", "start", d.OwnerUserID, d.ChannelID, d.GuildID, "other-app"),
		"no user at all": fmt.Sprintf(`{"id":"s-5","application_id":%q,"type":2,"guild_id":%q,`+
			`"channel_id":%q,"data":{"name":"start"}}`, d.ApplicationID, d.GuildID, d.ChannelID),
	}
	var refusals []string
	for name, body := range cases {
		w := h.post(body, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s produced %d; an out-of-scope command is answered, not errored", name, w.Code)
		}
		var reply struct {
			Data struct {
				Content string `json:"content"`
				Flags   int    `json:"flags"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatalf("%s: the reply must be JSON: %v", name, err)
		}
		if reply.Data.Flags != 64 {
			t.Fatalf("%s: the refusal must be ephemeral, flags=%d", name, reply.Data.Flags)
		}
		refusals = append(refusals, reply.Data.Content)
		for _, leak := range []string{d.OwnerUserID, d.ChannelID, d.GuildID, d.ApplicationID} {
			if leak != "" && strings.Contains(reply.Data.Content, leak) {
				t.Fatalf("%s leaked %q", name, leak)
			}
		}
	}
	// Every mismatch must look the same: a different message per mismatch tells
	// a prober which part they got right.
	for _, r := range refusals {
		if r != refusals[0] {
			t.Fatalf("the refusals differ by cause: %q vs %q", refusals[0], r)
		}
	}
	if h.recv.Accepted != 0 || h.recv.OutOfScope != len(cases) {
		t.Fatalf("accepted=%d out_of_scope=%d of %d", h.recv.Accepted, h.recv.OutOfScope, len(cases))
	}
	if h.engine.Accounting().SessionID != "" {
		t.Fatal("an out-of-scope command started a session")
	}
}

func TestARedeliveredInteractionChangesNothing(t *testing.T) {
	h := newDiscordHarness(t)
	body := h.ownerBody("i-dup", "start")

	first := h.post(body, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("the first delivery produced %d", first.Code)
	}
	session := h.engine.Accounting().SessionID
	if session == "" {
		t.Fatal("the authorized /start did not open a session")
	}

	// Discord retries a delivery it did not see answered. The same interaction
	// id must not execute twice.
	second := h.post(body, nil)
	if second.Code != http.StatusOK {
		t.Fatalf("the redelivery produced %d", second.Code)
	}
	if !strings.Contains(second.Body.String(), "ทำไปแล้ว") {
		t.Fatalf("the redelivery was not recognised: %s", second.Body.String())
	}
	if h.recv.Replays != 1 {
		t.Fatalf("replays=%d", h.recv.Replays)
	}
	if got := h.engine.Accounting().SessionID; got != session {
		t.Fatalf("the redelivery opened a second session: %s then %s", session, got)
	}
	if h.recv.Accepted != 1 {
		t.Fatalf("the redelivery reached the controller: accepted=%d", h.recv.Accepted)
	}
}

func TestAPingIsAnsweredWithAPongAndNothingElse(t *testing.T) {
	h := newDiscordHarness(t)
	w := h.post(`{"id":"p-1","type":1}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("a ping produced %d", w.Code)
	}
	var reply map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("the pong must be JSON: %v", err)
	}
	if reply["type"] != float64(1) {
		t.Fatalf("the ping was not answered with a pong: %v", reply)
	}
	if h.recv.Pings != 1 || h.recv.Accepted != 0 {
		t.Fatalf("pings=%d accepted=%d", h.recv.Pings, h.recv.Accepted)
	}
	if h.engine.Accounting().SessionID != "" {
		t.Fatal("a ping changed engine state")
	}
}

func TestTheTransportRefusesEverythingItCannotUnderstand(t *testing.T) {
	h := newDiscordHarness(t)

	// A GET is not an interaction.
	req := httptest.NewRequest(http.MethodGet, "/interactions", nil)
	w := httptest.NewRecorder()
	h.recv.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("a GET produced %d", w.Code)
	}

	// Signed but unparseable, an unsupported type, and no interaction id.
	for name, body := range map[string]string{
		"not JSON":         `{not json`,
		"unsupported type": `{"id":"x-1","type":99,"data":{"name":"start"}}`,
		"no data":          `{"id":"x-2","type":2}`,
		"no id":            h.ownerBody("", "start"),
	} {
		w := h.post(body, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s produced %d, want 400", name, w.Code)
		}
	}
	if h.recv.Accepted != 0 {
		t.Fatalf("accepted=%d", h.recv.Accepted)
	}
}

func TestAnAuthorizedStatusCommandAnswersEphemerallyWithoutLeakingIdentifiers(t *testing.T) {
	h := newDiscordHarness(t)
	if w := h.post(h.ownerBody("a-1", "start"), nil); w.Code != http.StatusOK {
		t.Fatalf("/start produced %d", w.Code)
	}
	w := h.post(h.ownerBody("a-2", "status"), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("/status produced %d", w.Code)
	}
	var reply struct {
		Type int `json:"type"`
		Data struct {
			Embeds []json.RawMessage `json:"embeds"`
			Flags  int               `json:"flags"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("the reply must be JSON: %v", err)
	}
	if len(reply.Data.Embeds) != 1 {
		t.Fatalf("a status answer is one card: %s", w.Body.String())
	}
	card := string(reply.Data.Embeds[0])
	if reply.Data.Flags != 64 {
		t.Fatalf("a status answer naming blockers must be ephemeral, flags=%d", reply.Data.Flags)
	}
	if !strings.Contains(card, "กำลังเทรด") || !strings.Contains(card, "โพซิชัน") {
		t.Fatalf("the status answer is not usable: %q", card)
	}
	for _, leak := range []string{h.cfg.Discord.OwnerUserID, h.cfg.Discord.ChannelID,
		h.cfg.Discord.GuildID, h.cfg.Discord.ApplicationID} {
		if leak != "" && strings.Contains(card, leak) {
			t.Fatalf("the status answer leaked %q", leak)
		}
	}
	if h.recv.Accepted != 2 {
		t.Fatalf("accepted=%d", h.recv.Accepted)
	}
	if len(card) > 1900 {
		t.Fatalf("the answer is %d characters, beyond what Discord accepts", len(card))
	}
}

func TestTheReceiverRefusesAnOversizedBody(t *testing.T) {
	h := newDiscordHarness(t)
	big := strings.Repeat("a", maxInteractionBodyBytes+10)
	w := h.post(fmt.Sprintf(`{"id":"b-1","type":2,"data":{"name":%q}}`, big), nil)
	if w.Code != http.StatusBadRequest && w.Code != http.StatusUnauthorized {
		t.Fatalf("an oversized body produced %d", w.Code)
	}
	if h.recv.Accepted != 0 {
		t.Fatalf("accepted=%d", h.recv.Accepted)
	}
}
