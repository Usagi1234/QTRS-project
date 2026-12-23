package mvp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeChannel is a Discord channel over HTTP. IDs are real snowflakes.
type fakeChannel struct {
	mu      sync.Mutex
	msgs    map[string]bool // id -> pinned
	log     []string
	limited bool
	deny    bool
	edit    string
	leaked  bool
}

func snowflake(at time.Time, n int) string {
	return strconv.FormatUint(uint64(at.UnixMilli()-discordEpochMS)<<22+uint64(n), 10)
}

func (f *fakeChannel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	f.log = append(f.log, r.Method+" "+r.URL.Path)
	if strings.HasPrefix(r.URL.Path, "/webhooks/") {
		f.leaked = f.leaked || r.Header.Get("Authorization") != ""
		if r.Method == http.MethodPatch {
			f.edit = string(body)
		}
		return
	}
	switch {
	case f.deny:
		w.WriteHeader(http.StatusForbidden)
	case !f.limited:
		f.limited = true
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"retry_after":0.01}`)
	case r.Method == http.MethodGet:
		var ids []string
		for id := range f.msgs {
			if a, _ := strconv.ParseUint(id, 10, 64); a < mustUint(r.URL.Query().Get("before")) {
				ids = append(ids, id)
			}
		}
		sort.Slice(ids, func(i, j int) bool { return mustUint(ids[i]) > mustUint(ids[j]) })
		out := []map[string]any{}
		for _, id := range ids[:min(100, len(ids))] {
			out = append(out, map[string]any{"id": id, "pinned": f.msgs[id]})
		}
		_ = json.NewEncoder(w).Encode(out)
	case strings.HasSuffix(r.URL.Path, "/bulk-delete"):
		var v struct{ Messages []string }
		_ = json.Unmarshal(body, &v)
		if len(v.Messages) < 2 || len(v.Messages) > 100 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, id := range v.Messages {
			if time.Since(snowflakeTime(id)) > 14*24*time.Hour {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			delete(f.msgs, id)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		delete(f.msgs, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		w.WriteHeader(http.StatusNoContent)
	}
}

func mustUint(s string) uint64 { n, _ := strconv.ParseUint(s, 10, 64); return n }

func delRig(t *testing.T, recent, old int) (*discordHarness, *fakeChannel) {
	t.Helper()
	h := newDiscordHarness(t)
	f := &fakeChannel{msgs: map[string]bool{}}
	now := time.Now()
	for i := range recent {
		f.msgs[snowflake(now.Add(-time.Duration(i+1)*time.Minute), i)] = false
	}
	for i := range old {
		f.msgs[snowflake(now.Add(-time.Duration(20*24+i)*time.Hour), i)] = false
	}
	f.msgs[snowflake(now.Add(-30*time.Second), 7)] = true // pinned
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	h.recv.cleaner = &channelCleaner{api: srv.URL, token: "bot-secret", client: srv.Client(),
		sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
	return h, f
}

func (h *discordHarness) del(t *testing.T, id, perms, options string) string {
	t.Helper()
	d := h.cfg.Discord
	w := h.post(fmt.Sprintf(`{"id":%q,"application_id":%q,"type":2,"guild_id":%q,"channel_id":%q,"token":"tok",`+
		`"member":{"permissions":%q,"user":{"id":%q}},"data":{"name":"del","options":[%s]}}`,
		id, d.ApplicationID, d.GuildID, d.ChannelID, perms, d.OwnerUserID, options), nil)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	h.recv.cleaner.wg.Wait()
	return w.Body.String()
}

func TestDelWithANumberDeletesThatManyAndTidiesItsReply(t *testing.T) {
	h, f := delRig(t, 130, 0)
	h.del(t, snowflake(time.Now(), 1), "8192", `{"name":"count","value":120}`)
	if len(f.msgs) != 11 { // ten left and the pinned one
		t.Fatalf("%d messages remain: %v", len(f.msgs), f.log)
	}
	if !strings.Contains(f.edit, "ลบแล้ว 120") || f.log[len(f.log)-1] != "DELETE /webhooks/app-authorized/tok/messages/@original" || f.leaked {
		t.Fatalf("%s %v leaked=%v", f.edit, f.log, f.leaked)
	}
}

func TestDelWithoutANumberAsksFirst(t *testing.T) {
	h, f := delRig(t, 105, 3)
	owner := h.cfg.Discord.OwnerUserID
	ask := h.del(t, snowflake(time.Now(), 1), "8", "")
	if len(f.log) != 0 || !strings.Contains(ask, "กู้คืนไม่ได้") || !strings.Contains(ask, "qtrs-del:"+owner) {
		t.Fatalf("%v %s", f.log, ask)
	}
	yes := fmt.Sprintf("qtrs-del:%s:%d", owner, h.clock.Add(time.Minute).Unix())
	for name, body := range map[string]string{
		"someone else's":  h.componentBody("1", "qtrs-del:other:9999999999", owner, "8"),
		"expired":         h.componentBody("2", "qtrs-del:"+owner+":1", owner, "8"),
		"cancel":          h.componentBody("3", "qtrs-nodel:"+owner, owner, "8"),
		"permission lost": h.componentBody("4", yes, owner, "0"),
	} {
		h.post(body, nil)
		h.recv.cleaner.wg.Wait()
		if len(f.log) != 0 {
			t.Fatalf("%s deleted something", name)
		}
	}
	h.post(h.componentBody(snowflake(time.Now(), 2), yes, owner, "8"), nil)
	h.recv.cleaner.wg.Wait()
	if len(f.msgs) != 1 || !strings.Contains(f.edit, "ลบแล้ว 108") {
		t.Fatalf("%d remain, %s", len(f.msgs), f.edit)
	}
}

func TestDelIsRefusedWithoutPermission(t *testing.T) {
	h, f := delRig(t, 5, 0)
	for i, opt := range []string{`{"name":"count","value":2}`, ""} {
		if got := h.del(t, snowflake(time.Now(), i), "2048", opt); !strings.Contains(got, "Manage Messages") || len(f.log) != 0 {
			t.Fatal(got)
		}
	}
	for i, n := range []string{"0", "-1", "1001", `"x"`} {
		h.del(t, snowflake(time.Now(), 10+i), "8", `{"name":"count","value":`+n+`}`)
	}
	if len(f.log) != 0 {
		t.Fatal("a bad number reached Discord")
	}
	f.deny = true
	h.del(t, snowflake(time.Now(), 20), "8", `{"name":"count","value":2}`)
	if len(f.msgs) != 6 || !strings.Contains(f.edit, "ไม่มีสิทธิ์") {
		t.Fatalf("%s", f.edit)
	}
}
