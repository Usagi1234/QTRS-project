package mvp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// /del removes messages from the channel it is used in. With a number it
// removes that many of the newest messages; without one it asks first, because
// a deleted message cannot be restored. Pinned messages are kept. It touches
// only Discord: no engine state, no exchange and no database.

const (
	delMax     = 1000
	delConfirm = 5 * time.Minute
	// delBound stays inside the 15 minutes an interaction token is valid.
	delBound  = 12 * time.Minute
	delLinger = 15 * time.Second
	// Discord bulk-deletes only messages younger than 14 days.
	delBulkAge = 14*24*time.Hour - time.Hour

	permAdministrator  = 1 << 3
	permManageMessages = 1 << 13
	discordEpochMS     = 1420070400000
)

var (
	errDelPermission = errors.New("mvp: the bot may not delete messages in this channel")
	errDelRequest    = errors.New("mvp: Discord refused the request")
)

type channelCleaner struct {
	api, token string
	client     *http.Client
	sleep      func(context.Context, time.Duration) error
	busy       atomic.Bool
	wg         sync.WaitGroup
}

// newChannelCleaner returns nil when no bot token is configured.
func newChannelCleaner(cfg *Config) *channelCleaner {
	name := strings.TrimSpace(cfg.Discord.BotTokenEnvVar)
	if name == "" {
		return nil
	}
	token := strings.TrimSpace(os.Getenv(name))
	if token == "" {
		return nil
	}
	return &channelCleaner{api: discordAPI, token: token, client: &http.Client{Timeout: 15 * time.Second},
		sleep: func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-t.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
}

func (e interactionEnvelope) mayManageMessages() bool {
	if e.Member == nil {
		return false
	}
	p, err := strconv.ParseUint(e.Member.Permissions, 10, 64)
	return err == nil && p&(permAdministrator|permManageMessages) != 0
}

// handleDel answers /del. The caller has already verified signature, freshness,
// replay and scope.
func (r *InteractionReceiver) handleDel(env *interactionEnvelope) map[string]any {
	switch {
	case !env.mayManageMessages():
		return ephemeral("ต้องมีสิทธิ์ Manage Messages ในเซิร์ฟเวอร์นี้ถึงจะใช้ /del ได้")
	case r.cleaner == nil:
		return ephemeral("ใช้ /del ไม่ได้ เพราะบอทยังไม่มี Bot Token")
	}
	if len(env.Data.Options) == 0 {
		return cardReply(Card{Title: "🧹 ลบข้อความทั้งห้องนี้?", Color: cardRed,
			Text: "ลบแล้วกู้คืนไม่ได้ (ข้อความที่ปักหมุดไว้จะไม่ถูกลบ)",
			Buttons: []cardButton{
				{buttonRed, "ลบทั้งหมด", fmt.Sprintf("qtrs-del:%s:%d", env.userID(), r.now().UTC().Add(delConfirm).Unix())},
				{buttonGrey, "ยกเลิก", "qtrs-nodel:" + env.userID()}}})
	}
	var n int
	if json.Unmarshal(env.Data.Options[0].Value, &n) != nil || n < 1 || n > delMax {
		return ephemeral(fmt.Sprintf("ใส่ตัวเลข 1 ถึง %d", delMax))
	}
	if !r.cleaner.start(*env, n, "") {
		return ephemeral("กำลังลบข้อความอยู่ รอให้เสร็จก่อน")
	}
	return cardReply(Card{Title: fmt.Sprintf("🧹 กำลังลบ %d ข้อความ", n), Color: cardGrey})
}

func isDelPress(id string) bool {
	return strings.HasPrefix(id, "qtrs-del:") || strings.HasPrefix(id, "qtrs-nodel:")
}

// handleDelPress answers the two buttons of the confirmation.
func (r *InteractionReceiver) handleDelPress(env *interactionEnvelope) map[string]any {
	f := strings.Split(env.Data.CustomID, ":")
	if len(f) < 2 || f[1] != env.userID() {
		return ephemeral("เฉพาะคนที่สั่ง /del ถึงจะกดได้")
	}
	if f[0] == "qtrs-nodel" {
		return cardUpdate(Card{Title: "ยกเลิกแล้ว ไม่ได้ลบอะไร", Color: cardGrey})
	}
	var until int64
	if len(f) == 3 {
		until, _ = strconv.ParseInt(f[2], 10, 64)
	}
	switch {
	case r.now().UTC().Unix() >= until:
		return cardUpdate(Card{Title: "หมดเวลายืนยันแล้ว พิมพ์ /del ใหม่", Color: cardGrey})
	case !env.mayManageMessages() || r.cleaner == nil || env.Message == nil:
		return ephemeral("ลบไม่ได้ ตรวจสิทธิ์ Manage Messages ก่อน")
	case !r.cleaner.start(*env, 0, env.Message.ID):
		return ephemeral("กำลังลบข้อความอยู่ รอให้เสร็จก่อน")
	}
	return cardUpdate(Card{Title: "🧹 กำลังลบข้อความทั้งห้อง", Text: "ข้อความเก่ากว่า 14 วันจะลบได้ช้า", Color: cardGrey})
}

// start deletes in the background and reports on the reply itself. limit 0
// means every message. It is false while another deletion runs.
func (c *channelCleaner) start(env interactionEnvelope, limit int, skip string) bool {
	if !c.busy.CompareAndSwap(false, true) {
		return false
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer c.busy.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), delBound)
		defer cancel()
		_ = c.sleep(ctx, time.Second) // let the reply reach Discord first
		n, err := c.purge(ctx, env.ChannelID, env.ID, skip, limit)
		card := Card{Title: fmt.Sprintf("🧹 ลบแล้ว %d ข้อความ", n), Color: cardGreen}
		if err != nil {
			card.Color = cardYellow
			card.Text = "ลบไม่ครบ ลองสั่ง /del อีกครั้ง"
			if errors.Is(err, errDelPermission) {
				card.Text = "บอทไม่มีสิทธิ์ Manage Messages หรือ Read Message History ในห้องนี้"
			}
		}
		rctx, rcancel := context.WithTimeout(context.Background(), time.Minute)
		defer rcancel()
		own := "/webhooks/" + url.PathEscape(env.ApplicationID) + "/" + url.PathEscape(env.Token) + "/messages/@original"
		m := card.message(time.Time{}, false)
		m["components"] = []any{}
		_, _, _ = c.call(rctx, http.MethodPatch, own, m, false)
		if err == nil && c.sleep(rctx, delLinger) == nil {
			_, _, _ = c.call(rctx, http.MethodDelete, own, nil, false)
		}
	}()
	return true
}

func snowflakeTime(id string) time.Time {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(int64(n>>22) + discordEpochMS).UTC()
}

// purge deletes messages older than the interaction, newest first.
func (c *channelCleaner) purge(ctx context.Context, channel, before, skip string, limit int) (int, error) {
	base := "/channels/" + url.PathEscape(channel) + "/messages"
	deleted := 0
	for limit == 0 || deleted < limit {
		status, body, err := c.call(ctx, http.MethodGet, base+"?limit=100&before="+url.QueryEscape(before), nil, true)
		if err != nil {
			return deleted, err
		}
		var page []struct {
			ID     string `json:"id"`
			Pinned bool   `json:"pinned"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &page) != nil {
			return deleted, errDelRequest
		}
		if len(page) == 0 {
			return deleted, nil
		}
		before = page[len(page)-1].ID
		var recent, single []string
		for _, m := range page {
			if m.Pinned || m.ID == skip || limit > 0 && deleted+len(recent)+len(single) >= limit {
				continue
			}
			if time.Since(snowflakeTime(m.ID)) < delBulkAge {
				recent = append(recent, m.ID)
			} else {
				single = append(single, m.ID)
			}
		}
		if len(recent) == 1 { // the bulk call needs at least two
			single, recent = append(recent, single...), nil
		}
		if len(recent) > 0 {
			if _, _, err := c.call(ctx, http.MethodPost, base+"/bulk-delete", map[string]any{"messages": recent}, true); err != nil {
				return deleted, err
			}
			deleted += len(recent)
		}
		for _, id := range single {
			status, body, err := c.call(ctx, http.MethodDelete, base+"/"+url.PathEscape(id), nil, true)
			switch {
			case status == http.StatusNotFound: // already gone
			case status == http.StatusForbidden && bytes.Contains(body, []byte("50021")): // a system notice
			case err != nil:
				return deleted, err
			default:
				deleted++
			}
		}
	}
	return deleted, nil
}

// call makes one API request, waiting out rate limits and short outages. The
// token goes only to the fixed API host, never to an interaction URL.
func (c *channelCleaner) call(ctx context.Context, method, path string, payload any, asBot bool) (int, []byte, error) {
	var raw []byte
	if payload != nil {
		var err error
		if raw, err = json.Marshal(payload); err != nil {
			return 0, nil, err
		}
	}
	failures := 0
	for {
		req, err := http.NewRequestWithContext(ctx, method, c.api+path, bytes.NewReader(raw))
		if err != nil {
			return 0, nil, errDelRequest
		}
		req.Header.Set("User-Agent", "DiscordBot (https://discord.com, 1.0)")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if asBot {
			req.Header.Set("Authorization", "Bot "+c.token)
		}
		status, wait := 0, time.Second
		var body []byte
		if resp, derr := c.client.Do(req); derr == nil {
			status = resp.StatusCode
			body, _ = io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			resp.Body.Close()
		}
		switch {
		case status >= 200 && status < 300:
			return status, body, nil
		case status == http.StatusTooManyRequests:
			var v struct {
				RetryAfter float64 `json:"retry_after"`
			}
			if json.Unmarshal(body, &v) == nil && v.RetryAfter > 0 {
				wait = time.Duration(v.RetryAfter*float64(time.Second)) + 50*time.Millisecond
			}
		case status == http.StatusForbidden || status == http.StatusUnauthorized:
			return status, body, errDelPermission
		case status == 0 || status >= 500 || !asBot && status == http.StatusNotFound:
			if failures++; failures >= 3 {
				return status, body, errDelRequest
			}
		default:
			return status, body, errDelRequest
		}
		if err := c.sleep(ctx, wait); err != nil {
			return status, body, err
		}
	}
}
