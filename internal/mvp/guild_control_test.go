package mvp

import (
	"context"
	"fmt"
	"testing"
)

// guild_members accepts every channel of the pinned guild, and nothing else.
func TestGuildMembersMayControlFromAnyChannelOfTheGuildOnly(t *testing.T) {
	h := newDiscordHarness(t)
	d := h.cfg.Discord
	d.ControlAuthorization, d.OwnerUserID = ControlAuthorizationGuildMembers, ""
	if err := h.cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	state := func() string { return h.recv.ctl.Status(context.Background()).ControlState }

	h.post(interactionBody("g1", "start", "member-a", "channel-one", d.GuildID, d.ApplicationID), nil)
	if state() != ControlStarted {
		t.Fatal("/start from another channel of the guild was refused")
	}
	for name, body := range map[string]string{
		"another guild":       interactionBody("n1", "stop", "member-a", "channel-one", "other-guild", d.ApplicationID),
		"another application": interactionBody("n2", "stop", "member-a", "channel-one", d.GuildID, "other-app"),
		"no channel":          interactionBody("n3", "stop", "member-a", "", d.GuildID, d.ApplicationID),
		"no user":             interactionBody("n4", "stop", "", "channel-one", d.GuildID, d.ApplicationID),
		"a bot": fmt.Sprintf(`{"id":"n5","application_id":%q,"type":2,"guild_id":%q,"channel_id":"channel-one",`+
			`"member":{"user":{"id":"bot-9","bot":true}},"data":{"name":"stop"}}`, d.ApplicationID, d.GuildID),
	} {
		h.post(body, nil)
		if state() != ControlStarted {
			t.Fatalf("%s stopped the session", name)
		}
	}
	h.post(interactionBody("g2", "stop", "member-b", "channel-two", d.GuildID, d.ApplicationID), nil)
	if state() != ControlStopped {
		t.Fatal("/stop from a third channel of the guild was refused")
	}
}

func TestGuildMembersNeedsAPinnedGuildAndApplication(t *testing.T) {
	for _, clear := range []func(*DiscordPolicy){
		func(d *DiscordPolicy) { d.GuildID = "" },
		func(d *DiscordPolicy) { d.ApplicationID = "" },
	} {
		h := newDiscordHarness(t)
		h.cfg.Discord.ControlAuthorization = ControlAuthorizationGuildMembers
		clear(h.cfg.Discord)
		if h.cfg.Validate() == nil {
			t.Fatal("an unpinned scope was accepted")
		}
	}
}
