package mvp

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// THE INCOMING COMMAND TRANSPORT (DMVP-10).
//
// A webhook is OUTGOING. It can post a message; it cannot receive one. r1
// described the Discord webhook as the control surface and then had no way for
// a command to arrive at all: Controller.Handle existed and nothing could call
// it from outside the process.
//
// This is the incoming side: an HTTP endpoint that accepts Discord
// INTERACTIONS, verifies each one's Ed25519 signature against the
// application's public key, enforces the Owner / channel / guild scope, rejects
// replays by interaction id, and only then hands a Command to the controller.
//
// Everything about it fails closed:
//
//   - it is not served at all unless discord.interactions_enabled is true;
//   - enabling it without a verification key is refused by config validation;
//   - an unsigned, mis-signed, stale, out-of-scope or replayed request is
//     refused before it can reach any engine state;
//   - a refusal never says which part of the scope did not match, so the
//     endpoint cannot be used to discover the Owner id, channel or guild.

// Interaction transport errors.
var (
	ErrInteractionUnverified = errors.New("mvp: the interaction signature did not verify")
	ErrInteractionStale      = errors.New("mvp: the interaction timestamp is outside the accepted window")
	ErrInteractionScope      = errors.New("mvp: the interaction is outside the authorized command scope")
	ErrInteractionReplay     = errors.New("mvp: this interaction has already been handled")
	ErrInteractionDisabled   = errors.New("mvp: the incoming interaction transport is not enabled")
)

// Discord interaction types.
const (
	interactionPing               = 1
	interactionApplicationCommand = 2
	interactionComponent          = 3
)

// Discord interaction response types.
const (
	responsePong                      = 1
	responseChannelMessageWithSource  = 4
	responseUpdateMessage             = 7
	responseEphemeralMessageFlagsOnly = 64
)

// maxInteractionBodyBytes caps the body this endpoint will read.
const maxInteractionBodyBytes = 64 << 10

// maxInteractionAge bounds how old a signed request may be. The signature
// covers the timestamp, so this is what stops a captured valid request from
// being replayed later — independently of the interaction-id check.
const maxInteractionAge = 5 * time.Minute

// InteractionReceiver serves the incoming interaction endpoint.
type InteractionReceiver struct {
	cfg *Config
	ctl *Controller
	now func() time.Time

	publicKey ed25519.PublicKey
	// cleaner serves /del; nil without a bot token.
	cleaner *channelCleaner
	// late posts the result of a /start that outlasted the reply window; nil
	// without a card notifier, and then /start keeps the reply deadline.
	late func(Card)

	mu sync.Mutex
	// seen remembers handled interaction ids, so a redelivery is recognised
	// even before the controller's own replay memory is consulted.
	seen map[string]time.Time

	// Counters make the endpoint's behaviour auditable without logging bodies.
	Accepted   int
	Unverified int
	OutOfScope int
	Replays    int
	Stale      int
	Pings      int
	// ProtocolRefusals counts the responses served from the fixed allowance
	// above: every one of them is a refusal to a caller this endpoint could not
	// authenticate, or the notice that the counted budget is spent.
	ProtocolRefusals int
	// BilledRefusals counts the refusals to a VERIFIED, fresh request whose
	// answer was already charged to the Discord family. They are kept apart
	// from the unauthenticated allowance above so neither bound is confused
	// with the other (EXT-R4-05).
	BilledRefusals int
	LastHandled    string
	LastRefusal    string
	HandledNames   []string
}

// NewInteractionReceiver builds the receiver.
//
// It returns ErrInteractionDisabled when the policy has not enabled the
// transport, so a caller cannot accidentally serve a command endpoint by
// constructing one.
func NewInteractionReceiver(cfg *Config, ctl *Controller, now func() time.Time) (*InteractionReceiver, error) {
	if cfg == nil || ctl == nil {
		return nil, errors.New("mvp: the interaction receiver needs a policy and a controller")
	}
	if cfg.Discord.InteractionsEnabled == nil || !*cfg.Discord.InteractionsEnabled {
		return nil, fmt.Errorf("%w: discord.interactions_enabled is false", ErrInteractionDisabled)
	}
	name := strings.TrimSpace(cfg.Discord.PublicKeyEnvVar)
	if name == "" {
		return nil, fmt.Errorf("%w: no public-key environment variable is configured", ErrConfigInvalid)
	}
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil, fmt.Errorf("%w: %s is empty, so no interaction could be verified", ErrConfigInvalid, name)
	}
	key, err := hex.DecodeString(raw)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: %s does not contain a hex Ed25519 public key", ErrConfigInvalid, name)
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &InteractionReceiver{cfg: cfg, ctl: ctl, now: now, publicKey: ed25519.PublicKey(key),
		cleaner: newChannelCleaner(cfg), seen: map[string]time.Time{}}, nil
}

// interactionEnvelope is the part of a Discord interaction this code reads.
type interactionEnvelope struct {
	ID            string `json:"id"`
	ApplicationID string `json:"application_id"`
	Type          int    `json:"type"`
	GuildID       string `json:"guild_id"`
	ChannelID     string `json:"channel_id"`
	Token         string `json:"token"`
	Member        *struct {
		User *struct {
			ID  string `json:"id"`
			Bot bool   `json:"bot"`
		} `json:"user"`
		Permissions string `json:"permissions"`
	} `json:"member"`
	// Message is the message a pressed button belongs to.
	Message *struct {
		ID string `json:"id"`
	} `json:"message"`
	User *struct {
		ID  string `json:"id"`
		Bot bool   `json:"bot"`
	} `json:"user"`
	Data *struct {
		Name     string `json:"name"`
		CustomID string `json:"custom_id"`
		Options  []struct {
			Name  string          `json:"name"`
			Value json.RawMessage `json:"value"`
		} `json:"options"`
	} `json:"data"`
}

func (e interactionEnvelope) userID() string {
	if e.Member != nil && e.Member.User != nil {
		return e.Member.User.ID
	}
	if e.User != nil {
		return e.User.ID
	}
	return ""
}

// human reports whether the acting identity is a person rather than another
// application. The channel-scoped policy authorizes the channel's HUMAN users,
// so an interaction attributed to a bot account is out of scope even inside the
// approved channel.
func (e interactionEnvelope) human() bool {
	if e.Member != nil && e.Member.User != nil {
		return !e.Member.User.Bot
	}
	if e.User != nil {
		return !e.User.Bot
	}
	return false
}

// ServeHTTP handles one interaction.
//
// The order of checks is the security property: signature, then freshness,
// then replay, then scope, then the command itself. Nothing touches engine
// state until all of them have passed.
func (r *InteractionReceiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		r.refuse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxInteractionBodyBytes+1))
	if err != nil || len(body) > maxInteractionBodyBytes {
		r.refuse(w, http.StatusBadRequest, "unusable request")
		return
	}

	// 1. SIGNATURE. The signature covers timestamp+body, so neither can be
	//    changed without invalidating it.
	sig := req.Header.Get("X-Signature-Ed25519")
	ts := req.Header.Get("X-Signature-Timestamp")
	if !r.verify(sig, ts, body) {
		r.mu.Lock()
		r.Unverified++
		r.LastRefusal = ErrInteractionUnverified.Error()
		r.mu.Unlock()
		// 401 with no detail: a verification endpoint that explains itself
		// helps an attacker converge.
		r.refuse(w, http.StatusUnauthorized, "invalid request signature")
		return
	}

	// 2. FRESHNESS. A valid signature on an old request is still a replay.
	if !r.fresh(ts) {
		r.mu.Lock()
		r.Stale++
		r.LastRefusal = ErrInteractionStale.Error()
		r.mu.Unlock()
		r.refuse(w, http.StatusUnauthorized, "invalid request signature")
		return
	}

	var env interactionEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		r.refuse(w, http.StatusBadRequest, "unusable request")
		return
	}

	// Only a fresh, scoped safety command may use the final twelve replies.
	// Every PONG costs one unit, including identical deliveries.
	replay := false
	if t := r.ctl.trial; t != nil {
		name, id := "", ""
		if env.Type == interactionApplicationCommand && env.Data != nil {
			name, id = "/"+strings.ToLower(strings.TrimSpace(env.Data.Name)), env.ID
		}
		control := id != "" && (name == "/stop" || name == "/close-session") && r.inScope(&env)
		ping := env.Type == interactionPing
		if ping {
			id = "ping:" + strings.ToLower(sig)
		} else if id != "" {
			id = "cmd:" + id
		}
		var err error
		replay, err = t.interaction(id, control, ping || control || name == "/status")
		if err != nil {
			detail := "EXT-001: the Discord budget of this package is exhausted; nothing was done"
			// A previously answered validation delivery needs no further body.
			// This empty transport acknowledgement is never a new PONG.
			if ping && replay {
				w.WriteHeader(http.StatusOK)
				return
			}
			r.mu.Lock()
			r.LastRefusal = "EXT-001 Discord budget exhausted"
			r.mu.Unlock()
			// The budget is spent, so no interaction reply is produced: the
			// exhaustion notice itself would be one more unbudgeted response.
			// It is reported through the bounded allowance instead.
			r.refuse(w, http.StatusServiceUnavailable, detail)
			return
		}
	}

	// A PING is answered with a PONG and changes nothing. Discord sends it to
	// validate the endpoint.
	if env.Type == interactionPing {
		r.mu.Lock()
		r.Pings++
		r.mu.Unlock()
		r.reply(w, map[string]any{"type": responsePong})
		return
	}
	var pressed press
	button := false
	if env.Type == interactionComponent && env.Data != nil && r.ctl.trial == nil {
		pressed, button = parsePress(env.Data.CustomID)
		button = button || isDelPress(env.Data.CustomID)
	}
	if env.Type != interactionApplicationCommand && !button || env.Data == nil {
		r.refuseBilled(w, http.StatusBadRequest, "unsupported interaction type")
		return
	}

	// 3. REPLAY. Every interaction id is handled at most once.
	if env.ID == "" {
		r.refuseBilled(w, http.StatusBadRequest, "the interaction carries no id")
		return
	}
	if replay || !r.remember(env.ID) {
		r.mu.Lock()
		r.Replays++
		r.LastRefusal = ErrInteractionReplay.Error()
		r.mu.Unlock()
		r.reply(w, ephemeral("คำสั่งนี้ทำไปแล้ว ไม่ได้ทำซ้ำ"))
		return
	}

	// 4. SCOPE. Owner identity, channel and — when configured — guild and
	//    application. The refusal is identical for every mismatch, so the
	//    endpoint cannot be used to discover any of them.
	d := r.cfg.Discord
	if !r.inScope(&env) {
		r.mu.Lock()
		r.OutOfScope++
		r.LastRefusal = ErrInteractionScope.Error()
		r.mu.Unlock()
		r.reply(w, ephemeral("ใช้คำสั่งนี้ที่นี่ไม่ได้"))
		return
	}

	// 5. The command itself, with the transport's own identity attached so the
	//    controller can recognise a redelivery.
	cmd := Command{
		Name: "/" + strings.ToLower(strings.TrimSpace(env.Data.Name)), UserID: env.userID(),
		ChannelID: env.ChannelID, GuildID: env.GuildID, InteractionID: env.ID, AtUTC: r.now().UTC(),
	}
	if button || cmd.Name == "/del" && r.ctl.trial == nil {
		var out map[string]any
		switch {
		case !button:
			out = r.handleDel(&env)
		case isDelPress(env.Data.CustomID):
			cmd.Name, out = "button:del", r.handleDelPress(&env)
		default:
			cmd.Name = "button:" + strings.ToLower(string(pressed.side))
			pressed.cmd = cmd
			out = cardReply(r.ctl.Press(pressed))
		}
		r.handled(cmd.Name)
		r.reply(w, out)
		return
	}
	for _, o := range env.Data.Options {
		if strings.EqualFold(o.Name, "handover") {
			var b bool
			if json.Unmarshal(o.Value, &b) == nil {
				cmd.Handover = b
			}
		}
	}
	timeout := 10 * time.Second
	if d.CommandTimeout != nil && *d.CommandTimeout > 0 {
		timeout = *d.CommandTimeout
	}
	if cmd.Name == "/start" && r.late != nil {
		r.handled(cmd.Name)
		r.reply(w, cardReply(r.startWithin(req.Context(), cmd, timeout)))
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()
	res := r.ctl.Handle(ctx, cmd)

	r.handled(cmd.Name)
	r.reply(w, cardReply(replyCard(r.cfg, res)))
}

// startBudget bounds a /start. It reads the whole account before it records a
// session, which with an open position takes longer than Discord waits; cutting
// it off midway also broke the recording connection.
const startBudget = 20 * time.Second

// startWithin answers with the result of /start when it is ready in time, and
// otherwise says it is working and posts the result when it is known.
func (r *InteractionReceiver) startWithin(ctx context.Context, cmd Command, reply time.Duration) Card {
	done := make(chan Card, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startBudget)
		defer cancel()
		done <- replyCard(r.cfg, r.ctl.Handle(ctx, cmd))
	}()
	t := time.NewTimer(reply)
	defer t.Stop()
	select {
	case c := <-done:
		return c
	case <-t.C:
		go func() { r.late(<-done) }()
		return Card{Title: "⏳ กำลังเริ่ม", Text: "กำลังเช็คบัญชี เดี๋ยวแจ้งผลในห้องนี้", Color: cardGrey}
	}
}

func (r *InteractionReceiver) handled(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Accepted++
	r.LastHandled = name
	if len(r.HandledNames) < 64 {
		r.HandledNames = append(r.HandledNames, name)
	}
}

// verify checks the Ed25519 signature over timestamp+body.
func (r *InteractionReceiver) verify(sigHex, ts string, body []byte) bool {
	if sigHex == "" || ts == "" {
		return false
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	msg := make([]byte, 0, len(ts)+len(body))
	msg = append(msg, ts...)
	msg = append(msg, body...)
	return ed25519.Verify(r.publicKey, msg, sig)
}

// fresh bounds the age of a signed request.
func (r *InteractionReceiver) fresh(ts string) bool {
	var secs int64
	if _, err := fmt.Sscanf(ts, "%d", &secs); err != nil {
		return false
	}
	at := time.Unix(secs, 0).UTC()
	age := r.now().UTC().Sub(at)
	if age < 0 {
		age = -age
	}
	return age <= maxInteractionAge
}

// remember records an interaction id and reports whether it is new. Old
// entries are dropped, so the memory stays bounded.
func (r *InteractionReceiver) remember(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now().UTC()
	for k, at := range r.seen {
		if now.Sub(at) > 2*maxInteractionAge {
			delete(r.seen, k)
		}
	}
	if _, dup := r.seen[id]; dup {
		return false
	}
	r.seen[id] = now
	return true
}

// inScope is the ONE scope predicate of the transport: an authorized control
// identity, the channel and, when configured, the guild and the application.
// Both the reservation class and the scope refusal read it, so they can never
// disagree.
//
// Under the channel-scoped policy the authorized identity is any signed HUMAN
// user of the approved channel (EXT-R7-01), which is why the channel, guild and
// application comparisons below are the whole of the trust boundary. Only
// guild_members accepts every channel; guild and application stay exact.
func (r *InteractionReceiver) inScope(env *interactionEnvelope) bool {
	d := r.cfg.Discord
	if !d.authorizedControlUser(env.userID()) || !env.human() || !d.controlChannel(env.ChannelID) {
		return false
	}
	if d.channelScopedControl() {
		// Channel-scoped control is bound to BOTH pinned identifiers; config
		// validation requires them, and an unpinned one must never widen the
		// scope at runtime.
		if strings.TrimSpace(d.GuildID) == "" || strings.TrimSpace(d.ApplicationID) == "" {
			return false
		}
	}
	if want := strings.TrimSpace(d.GuildID); want != "" && env.GuildID != want {
		return false
	}
	if want := strings.TrimSpace(d.ApplicationID); want != "" && env.ApplicationID != want {
		return false
	}
	return true
}

func (r *InteractionReceiver) reply(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(payload)
}

// Plain protocol refusals, including exhaustion notices for signed requests,
// share a persistent body allowance. Bare HTTP statuses have no body cost.
const extProtocolAllowance = 64

func (r *InteractionReceiver) refuse(w http.ResponseWriter, status int, msg string) {
	r.mu.Lock()
	left := extProtocolAllowance - r.ProtocolRefusals
	r.ProtocolRefusals++
	r.mu.Unlock()
	body := left > 0
	if body && r.ctl != nil {
		if t := r.ctl.trial; t != nil {
			// A refusal is close-out work: it opens no exposure and touches no
			// shared Discord object, so it stays permitted inside the declared
			// grace and stops at its end like every other family.
			err := t.reserve("protocol")
			if err != nil {
				err = t.reserveSafety("protocol")
			}
			if err != nil {
				body = false
			}
		}
	}
	if !body {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg+"\n")
}

// refuseBilled answers a request whose signature and freshness were verified
// and whose answer was ALREADY charged to the Discord family. It is bounded by
// that reservation, so it must not be charged a second time to the separate
// unauthenticated allowance.
func (r *InteractionReceiver) refuseBilled(w http.ResponseWriter, status int, msg string) {
	r.mu.Lock()
	r.BilledRefusals++
	r.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg+"\n")
}

// ephemeral builds a reply only the caller sees. A status answer can name a
// blocker, and a channel anyone can read is not the place for it.
func ephemeral(content string) map[string]any {
	return map[string]any{
		"type": responseChannelMessageWithSource,
		"data": map[string]any{"content": content, "flags": responseEphemeralMessageFlagsOnly},
	}
}
