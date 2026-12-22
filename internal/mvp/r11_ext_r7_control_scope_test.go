package mvp

// QTRS-DEMO-EXT-PLAN-001/r7: channel-scoped control authorization (EXT-R7-01).
//
// The Owner changed the control requirement: the Demo channel holds only them,
// so any signed human user of the EXACT approved application + guild + channel
// may issue the existing /start, /stop, /status and /close-session. The old
// single-Owner policy stays the DEFAULT and is regression-tested here too.
//
// Nothing in this file reaches a real Discord object, venue, provider or
// network endpoint: every request is locally signed harness traffic delivered
// through httptest over the loopback interface.

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// memberBody builds a signed interaction body for an arbitrary channel user.
func memberBody(h *discordHarness, id, name, user string) string {
	d := h.cfg.Discord
	return interactionBody(id, name, user, d.ChannelID, d.GuildID, d.ApplicationID)
}

// postSignedAt signs a body over an arbitrary timestamp, so the freshness check
// can be exercised without moving the harness clock the controller reads.
func postSignedAt(t *testing.T, h *discordHarness, body string, unix int64) *httptest.ResponseRecorder {
	t.Helper()
	ts := fmt.Sprintf("%d", unix)
	sig := ed25519.Sign(h.priv, append([]byte(ts), body...))
	req := httptest.NewRequest(http.MethodPost, "/interactions", strings.NewReader(body))
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
	req.Header.Set("X-Signature-Timestamp", ts)
	w := httptest.NewRecorder()
	h.recv.ServeHTTP(w, req)
	return w
}

// newChannelScopedHarness switches the already-composed policy to the
// channel-scoped control requirement and removes the Owner user id entirely,
// so nothing in the accepted paths can be passing because of it.
func newChannelScopedHarness(t *testing.T) *discordHarness {
	t.Helper()
	h := newDiscordHarness(t)
	h.cfg.Discord.ControlAuthorization = ControlAuthorizationChannelMembers
	h.cfg.Discord.OwnerUserID = ""
	if err := h.cfg.Validate(); err != nil {
		t.Fatalf("the channel-scoped policy must validate: %v", err)
	}
	return h
}

// EXT-R7-01 positive: TWO DIFFERENT users of the approved channel each issue a
// real control command and each takes effect, with no Owner user id configured
// at all.
func TestExtR7TwoDifferentChannelUsersMayControlTheSession(t *testing.T) {
	h := newChannelScopedHarness(t)
	ctx := context.Background()

	if w := h.post(memberBody(h, "r7-a-start", "start", "member-a-901"), nil); w.Code != http.StatusOK {
		t.Fatalf("the first channel user's /start answered %d, want 200", w.Code)
	}
	if st := h.recv.ctl.Status(ctx); st.ControlState != ControlStarted {
		t.Fatalf("the first channel user's /start left control %q, want %q", st.ControlState, ControlStarted)
	}
	if w := h.post(memberBody(h, "r7-b-stop", "stop", "member-b-902"), nil); w.Code != http.StatusOK {
		t.Fatalf("the second channel user's /stop answered %d, want 200", w.Code)
	}
	if st := h.recv.ctl.Status(ctx); st.ControlState != ControlStopped {
		t.Fatalf("the second channel user's /stop left control %q, want %q", st.ControlState, ControlStopped)
	}
	if w := h.post(memberBody(h, "r7-c-status", "status", "member-c-903"), nil); w.Code != http.StatusOK {
		t.Fatalf("a third channel user's /status answered %d, want 200", w.Code)
	}
	h.recv.mu.Lock()
	accepted, scope, names := h.recv.Accepted, h.recv.OutOfScope, append([]string{}, h.recv.HandledNames...)
	h.recv.mu.Unlock()
	t.Logf("accepted=%d out_of_scope=%d handled=%v", accepted, scope, names)
	if accepted != 3 || scope != 0 {
		t.Fatalf("accepted=%d out_of_scope=%d: three distinct channel users must all be authorized",
			accepted, scope)
	}
	// The refusal vocabulary must match the policy actually in force.
	res := h.recv.ctl.Handle(ctx, Command{Name: "/stop", UserID: "", ChannelID: h.cfg.Discord.ChannelID,
		GuildID: h.cfg.Discord.GuildID, InteractionID: "r7-empty", AtUTC: h.clock.UTC()})
	if res.Accepted || res.Refusal != ErrUnauthorizedControl.Error() {
		t.Fatalf("an identityless command was answered %+v", res)
	}
}

// EXT-R7-01 negative: channel scope is the WHOLE trust boundary, so every one
// of the pinned bindings, the signature, the freshness and the replay check
// must still refuse — including a bot identity inside the approved channel.
func TestExtR7ChannelScopeRefusesEverythingOutsideIt(t *testing.T) {
	h := newChannelScopedHarness(t)
	d := h.cfg.Discord
	ctx := context.Background()

	// A valid, signed, in-scope delivery first: it is the control.
	if w := h.post(memberBody(h, "r7-ok", "status", "member-a-901"), nil); w.Code != http.StatusOK {
		t.Fatalf("an in-scope /status answered %d, want 200", w.Code)
	}

	outOfScope := map[string]string{
		"another channel":     interactionBody("r7-n1", "stop", "member-a-901", "other-channel", d.GuildID, d.ApplicationID),
		"another guild":       interactionBody("r7-n2", "stop", "member-a-901", d.ChannelID, "other-guild", d.ApplicationID),
		"another application": interactionBody("r7-n3", "stop", "member-a-901", d.ChannelID, d.GuildID, "other-app"),
		"no user at all":      fmt.Sprintf(`{"id":"r7-n4","application_id":%q,"type":2,"guild_id":%q,"channel_id":%q,"data":{"name":"stop"}}`, d.ApplicationID, d.GuildID, d.ChannelID),
		"a bot identity": fmt.Sprintf(`{"id":"r7-n5","application_id":%q,"type":2,"guild_id":%q,"channel_id":%q,`+
			`"member":{"user":{"id":"bot-999","bot":true}},"data":{"name":"stop"}}`, d.ApplicationID, d.GuildID, d.ChannelID),
	}
	for name, body := range outOfScope {
		before := h.recv.ctl.Status(ctx).ControlState
		w := h.post(body, nil)
		h.recv.mu.Lock()
		last := h.recv.LastRefusal
		h.recv.mu.Unlock()
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "ใช้คำสั่งนี้ที่นี่ไม่ได้") {
			t.Fatalf("%s answered %d %q, want the identical scope refusal", name, w.Code, w.Body.String())
		}
		if last != ErrInteractionScope.Error() {
			t.Fatalf("%s was refused as %q, want the scope refusal", name, last)
		}
		if after := h.recv.ctl.Status(ctx).ControlState; after != before {
			t.Fatalf("%s changed control state %q -> %q", name, before, after)
		}
		// The refusal must still name none of the bindings.
		for _, leak := range []string{d.ChannelID, d.GuildID, d.ApplicationID} {
			if leak != "" && strings.Contains(w.Body.String(), leak) {
				t.Fatalf("%s leaked %q", name, leak)
			}
		}
	}

	// An unverifiable signature never reaches the scope check at all.
	w := h.post(memberBody(h, "r7-n6", "stop", "member-a-901"), func(r *http.Request) {
		r.Header.Set("X-Signature-Ed25519", strings.Repeat("00", 64))
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a mis-signed channel-user command answered %d, want 401", w.Code)
	}

	// A valid signature over a stale timestamp is still refused.
	if w := postSignedAt(t, h, memberBody(h, "r7-n7", "stop", "member-a-901"),
		h.clock.Add(-10*maxInteractionAge).Unix()); w.Code != http.StatusUnauthorized {
		t.Fatalf("a stale channel-user command answered %d, want 401", w.Code)
	}

	// REPLAY: the same interaction id from the same channel user executes once.
	if w := h.post(memberBody(h, "r7-start", "start", "member-a-901"), nil); w.Code != http.StatusOK {
		t.Fatalf("the first /start answered %d", w.Code)
	}
	if st := h.recv.ctl.Status(ctx); st.ControlState != ControlStarted {
		t.Fatalf("control is %q after /start", st.ControlState)
	}
	if w := h.post(memberBody(h, "r7-b-stop2", "stop", "member-b-902"), nil); w.Code != http.StatusOK {
		t.Fatalf("the second user's /stop answered %d", w.Code)
	}
	replay := h.post(memberBody(h, "r7-start", "start", "member-a-901"), nil)
	if !strings.Contains(replay.Body.String(), "ทำไปแล้ว") {
		t.Fatalf("a replayed /start answered %q", replay.Body.String())
	}
	if st := h.recv.ctl.Status(ctx); st.ControlState != ControlStopped {
		t.Fatalf("a replayed /start restarted the session: control is %q", st.ControlState)
	}
}

// EXT-R7-01 reserve: the safety reserve must recognise an authorized CHANNEL
// user, not the old Owner id. With the ordinary Discord allowance spent, a
// /stop from a user that is not the Owner is still answered and still stops the
// session, while ordinary traffic is refused and the ceiling and the protocol
// cap are unchanged.
func TestExtR7SafetyReserveRecognisesAuthorizedChannelUsers(t *testing.T) {
	h := newChannelScopedHarness(t)
	b := trialTest(t)
	if err := b.advance("long"); err != nil {
		t.Fatalf("advancing the package book failed: %v", err)
	}
	h.recv.ctl.trial = b
	ctx := context.Background()

	if w := h.post(memberBody(h, "r7-res-start", "start", "member-a-901"), nil); w.Code != http.StatusOK {
		t.Fatalf("the channel user's /start answered %d", w.Code)
	}
	if st := h.recv.ctl.Status(ctx); st.ControlState != ControlStarted {
		t.Fatalf("control is %q after /start", st.ControlState)
	}
	for i := 0; i < 107; i++ {
		if w := h.post(fmt.Sprintf(`{"type":1,"id":"r7-ping-%d"}`, i), nil); w.Code != http.StatusOK {
			t.Fatalf("ping %d answered %d", i, w.Code)
		}
	}
	// Ordinary traffic is now inside the reserve and must be refused, including
	// a would-be control command from outside the approved channel.
	ordinary := []string{
		memberBody(h, "r7-res-status", "status", "member-b-902"),
		interactionBody("r7-res-foreign", "stop", "member-b-902", "other-channel", h.cfg.Discord.GuildID,
			h.cfg.Discord.ApplicationID),
		`{"type":1,"id":"r7-res-ping"}`,
	}
	for i, body := range ordinary {
		if w := h.post(body, nil); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("ordinary delivery %d answered %d inside the reserve, want 503", i, w.Code)
		}
	}
	// The safety control from a DIFFERENT, non-Owner channel user is honoured.
	if w := h.post(memberBody(h, "r7-res-stop", "stop", "member-b-902"), nil); w.Code != http.StatusOK {
		t.Fatalf("an authorized channel user's /stop answered %d inside the reserve, want 200", w.Code)
	}
	if st := h.recv.ctl.Status(ctx); st.ControlState != ControlStopped {
		t.Fatalf("the reserved /stop left control %q, want %q", st.ControlState, ControlStopped)
	}
	for i := 0; i < 11; i++ {
		if w := h.post(memberBody(h, fmt.Sprintf("r7-res-stop-%d", i), "stop", "member-c-903"), nil); w.Code != http.StatusOK {
			t.Fatalf("reserved control %d answered %d", i, w.Code)
		}
	}
	if w := h.post(memberBody(h, "r7-res-spent", "stop", "member-c-903"), nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("the ceiling was exceeded: answered %d", w.Code)
	}
	b.mu.Lock()
	discord, protocol := b.counts["discord"], b.counts["protocol"]
	b.mu.Unlock()
	t.Logf("book discord=%d protocol=%d", discord, protocol)
	if discord != trialLimits["discord"] {
		t.Fatalf("the Discord family charged %d, want the unchanged ceiling %d", discord,
			trialLimits["discord"])
	}
	if protocol > extProtocolAllowance {
		t.Fatalf("the protocol allowance moved to %d, want at most %d", protocol, extProtocolAllowance)
	}
}

// The historic policy is the DEFAULT and is unchanged: another user of the same
// approved channel is refused, and the refusal still names nothing.
func TestExtR7OwnerOnlyRemainsTheDefaultPolicy(t *testing.T) {
	h := newDiscordHarness(t)
	ctx := context.Background()
	if h.cfg.Discord.channelScopedControl() {
		t.Fatal("the shipped policy must default to the single-Owner requirement")
	}
	before := h.recv.ctl.Status(ctx).ControlState
	w := h.post(memberBody(h, "r7-default", "start", "someone-else-404"), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "ใช้คำสั่งนี้ที่นี่ไม่ได้") {
		t.Fatalf("a non-Owner command answered %d %q", w.Code, w.Body.String())
	}
	if after := h.recv.ctl.Status(ctx).ControlState; after != before {
		t.Fatalf("a non-Owner command changed control %q -> %q", before, after)
	}
	res := h.recv.ctl.Handle(ctx, Command{Name: "/stop", UserID: "someone-else-404",
		ChannelID: h.cfg.Discord.ChannelID, GuildID: h.cfg.Discord.GuildID,
		InteractionID: "r7-default-direct", AtUTC: h.clock.UTC()})
	if res.Accepted || res.Refusal != ErrNotOwner.Error() {
		t.Fatalf("the owner-only refusal changed: %+v", res)
	}
	// The Owner themselves is still accepted under the default policy.
	if w := h.post(h.ownerBody("r7-default-owner", "status"), nil); w.Code != http.StatusOK {
		t.Fatalf("the Owner's own /status answered %d", w.Code)
	}
}

// The policy value itself is validated: an unknown mode never falls back to the
// wider one, and channel-scoped control requires both pinned identifiers.
func TestExtR7ControlAuthorizationIsValidated(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(*DiscordPolicy)
		wantError bool
	}{
		{"default owner policy", func(d *DiscordPolicy) {}, false},
		{"owner policy without an owner id", func(d *DiscordPolicy) {
			d.ControlAuthorization = ControlAuthorizationOwnerUser
			d.OwnerUserID = ""
		}, true},
		{"unknown policy value", func(d *DiscordPolicy) { d.ControlAuthorization = "everyone" }, true},
		{"channel policy without an application", func(d *DiscordPolicy) {
			d.ControlAuthorization = ControlAuthorizationChannelMembers
			d.OwnerUserID = ""
			d.GuildID = "guild-1"
		}, true},
		{"channel policy without a guild", func(d *DiscordPolicy) {
			d.ControlAuthorization = ControlAuthorizationChannelMembers
			d.OwnerUserID = ""
			d.ApplicationID = "app-1"
		}, true},
		{"channel policy fully pinned, no owner id", func(d *DiscordPolicy) {
			d.ControlAuthorization = ControlAuthorizationChannelMembers
			d.OwnerUserID = ""
			d.GuildID = "guild-1"
			d.ApplicationID = "app-1"
		}, false},
	}
	for _, c := range cases {
		cfg := loopbackConfig(t)
		c.mutate(cfg.Discord)
		err := cfg.Validate()
		if c.wantError && err == nil {
			t.Fatalf("%s was accepted by the loader", c.name)
		}
		if !c.wantError && err != nil {
			t.Fatalf("%s was refused by the loader: %v", c.name, err)
		}
		if !c.wantError {
			// An in-process caller must always have an identity to act with,
			// or the rehearsal runner and the loopback cannot start a stage.
			if cfg.Discord.controlCaller() == "" {
				t.Fatalf("%s leaves no in-process control identity", c.name)
			}
			if !cfg.Discord.authorizedControlUser(cfg.Discord.controlCaller()) {
				t.Fatalf("%s rejects its own in-process control identity", c.name)
			}
		}
	}
	// The redacted summary must state which policy is in force.
	cfg := loopbackConfig(t)
	cfg.Discord.ControlAuthorization = ControlAuthorizationChannelMembers
	cfg.Discord.GuildID, cfg.Discord.ApplicationID = "guild-1", "app-1"
	sum, _ := cfg.Resolved()["discord"].(map[string]any)
	if sum["control_authorization"] != ControlAuthorizationChannelMembers {
		t.Fatalf("the policy summary reports %v", sum["control_authorization"])
	}
}

// EXT-R7-01 on the guarded disposable database: the control AUDIT path records
// the identity that actually acted, two different channel users are both
// recorded, and the replay guard still refuses a repeated interaction id. The
// whole test runs inside a transaction that is always rolled back, and the
// baseline fingerprint is compared before and after.
func TestExtR7SQLChannelUserCommandsAreRecordedWithTheirOwnIdentity(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	base := r2VerifyBaseline(t, ctx, pool)
	t.Log("before", base)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewPGStore(tx, ExtVersion)
		if err != nil {
			t.Fatal(err)
		}
		h := newExtR4Harness(t, ActionLong, nil)
		h.rt.run.db = db
		h.rt.eng.recorder = db
		d := h.rt.cfg.Discord
		d.ControlAuthorization = ControlAuthorizationChannelMembers
		d.OwnerUserID = ""
		h.rt.eng.SetHealth(Health{DatabaseAvailable: true, AIAvailable: true, FeedUsable: true,
			ControlState: ControlStopped})

		first := h.rt.ctl.Handle(ctx, Command{Name: "/start", InteractionID: "r7-sql-a",
			UserID: "member-a-901", ChannelID: d.ChannelID, GuildID: d.GuildID, AtUTC: h.now()})
		dup := h.rt.ctl.Handle(ctx, Command{Name: "/start", InteractionID: "r7-sql-a",
			UserID: "member-a-901", ChannelID: d.ChannelID, GuildID: d.GuildID, AtUTC: h.now()})
		stop := h.rt.ctl.Handle(ctx, Command{Name: "/stop", InteractionID: "r7-sql-b",
			UserID: "member-b-902", ChannelID: d.ChannelID, GuildID: d.GuildID, AtUTC: h.now()})
		foreign := h.rt.ctl.Handle(ctx, Command{Name: "/stop", InteractionID: "r7-sql-c",
			UserID: "member-c-903", ChannelID: "other-channel", GuildID: d.GuildID, AtUTC: h.now()})

		rows, err := tx.Query(ctx, `SELECT interaction_id, command_name, requested_by, accepted
			FROM demo_control_commands ORDER BY interaction_id`)
		if err != nil {
			t.Fatal(err)
		}
		type rec struct {
			id, name, by string
			ok           bool
		}
		var got []rec
		for rows.Next() {
			var r rec
			if err := rows.Scan(&r.id, &r.name, &r.by, &r.ok); err != nil {
				t.Fatal(err)
			}
			got = append(got, r)
		}
		rows.Close()
		t.Logf("start=%v/%q duplicate=%v/%q stop=%v/%q foreign=%v/%q rows=%+v",
			first.Accepted, first.Refusal, dup.Accepted, dup.Refusal, stop.Accepted, stop.Refusal,
			foreign.Accepted, foreign.Refusal, got)

		if !stop.Accepted {
			t.Fatalf("an authorized channel user's /stop was refused: %q", stop.Refusal)
		}
		if h.status().ControlState != ControlStopped {
			t.Fatalf("control is %q after the channel user's /stop", h.status().ControlState)
		}
		if dup.Accepted || dup.Refusal == "" {
			t.Fatalf("a repeated interaction id was executed again: %+v", dup)
		}
		if foreign.Accepted || foreign.Refusal != ErrWrongChannel.Error() {
			t.Fatalf("a command from outside the approved channel was answered %+v", foreign)
		}
		byID := map[string]rec{}
		for _, r := range got {
			byID[r.id] = r
		}
		if byID["r7-sql-a"].by != "member-a-901" || byID["r7-sql-b"].by != "member-b-902" ||
			byID["r7-sql-c"].by != "member-c-903" {
			t.Fatalf("the audit rows do not carry the acting identities: %+v", got)
		}
		if byID["r7-sql-b"].name != "/stop" || !byID["r7-sql-b"].ok {
			t.Fatalf("the accepted /stop was not recorded as accepted: %+v", byID["r7-sql-b"])
		}
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != base {
		t.Fatal("changed baseline")
	} else {
		t.Log("after", after)
	}
}
