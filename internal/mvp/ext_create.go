package mvp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
)

func commandDigest(rows []ExtDiscordCommand) string {
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	v, _ := json.Marshal(rows)
	return fmt.Sprintf("%x", sha256.Sum256(v))
}
func (r *ExtDiscordRegistrar) createPlan(rows []ExtDiscordCommand) (ExtRegistrationPlan, error) {
	var p ExtRegistrationPlan
	seen := map[string]ExtDiscordCommand{}
	ids := map[string]bool{}
	if rows == nil {
		return p, errTrial
	}
	for _, c := range rows {
		if !isDigits(c.ID) || c.Name == "" || c.ApplicationID != r.ApplicationID || c.GuildID != r.GuildID || ids[c.ID] || seen[c.Name].ID != "" {
			return p, errTrial
		}
		ids[c.ID] = true
		seen[c.Name] = c
		p.Existing = append(p.Existing, c.Name)
	}
	for _, w := range ExtDiscordCommands() {
		c, ok := seen[w.Name]
		if !ok {
			p.Created = append(p.Created, w.Name)
			continue
		}
		if !c.Owned(r.ApplicationID, r.GuildID) || !c.matches(w) || c.Type != 1 || c.Permissions != nil || c.NSFW || c.DefaultPermission != nil && !*c.DefaultPermission {
			return p, errTrial
		}
		p.Unchanged = append(p.Unchanged, w.Name)
	}
	return p, nil
}
func (r *ExtDiscordRegistrar) createOnly(ctx context.Context, dry bool) (ExtRegistrationPlan, error) {
	var p ExtRegistrationPlan
	if dry {
		if _, err := r.Application(ctx); err != nil {
			return p, err
		}
	}
	rows, err := r.ListCommands(ctx)
	if err != nil {
		return p, err
	}
	p, err = r.createPlan(rows)
	if err != nil {
		return p, err
	}
	hash := commandDigest(rows)
	b := r.book
	err = b.record(func() (trialEvent, bool) {
		if dry {
			return trialEvent{Kind: "command-plan", ID: hash}, b.counts["command-plan"] == 0
		}
		for _, e := range b.history {
			if e.Kind == "command-plan" && e.ID == hash {
				return trialEvent{Kind: "command-apply"}, b.counts["command-apply"] == 0 && b.counts["registrar"]+len(p.Created)+1+6 <= 16 && b.counts["discord"]+len(p.Created)+1+3 <= 96
			}
		}
		return trialEvent{}, false
	})
	if dry || err != nil {
		return p, err
	}
	for _, name := range p.Created {
		for _, w := range ExtDiscordCommands() {
			if name != w.Name {
				continue
			}
			var c ExtDiscordCommand
			if err := r.do(ctx, http.MethodPost, r.commandsPath(), w, &c); err != nil || c.Name != name {
				return p, errTrial
			}
			rows = append(rows, c)
			if _, err = r.createPlan(rows); err != nil {
				return p, err
			}
		}
	}
	after, err := r.ListCommands(ctx)
	if err != nil || commandDigest(after) != commandDigest(rows) {
		return p, errTrial
	}
	return p, b.once("commands-verified", 1)
}
