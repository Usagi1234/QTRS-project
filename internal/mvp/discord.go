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
)

// Discord interaction response types.
const (
	responsePong                      = 1
	responseChannelMessageWithSource  = 4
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

	mu sync.Mutex
	// seen remembers handled interaction ids, so a redelivery is recognised
	// even before the controller's own replay memory is consulted.
	seen map[string]time.Time

	// Counters make the endpoint's behaviour auditable without logging bodies.
	Accepted     int
	Unverified   int
	OutOfScope   int
	Replays      int
	Stale        int
	Pings        int
	LastHandled  string
	LastRefusal  string
	HandledNames []string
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
		seen: map[string]time.Time{}}, nil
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
			ID string `json:"id"`
		} `json:"user"`
	} `json:"member"`
	User *struct {
		ID string `json:"id"`
	} `json:"user"`
	Data *struct {
		Name    string `json:"name"`
		Options []struct {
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

	// A PING is answered with a PONG and changes nothing. Discord sends it to
	// validate the endpoint.
	if env.Type == interactionPing {
		r.mu.Lock()
		r.Pings++
		r.mu.Unlock()
		r.reply(w, map[string]any{"type": responsePong})
		return
	}
	if env.Type != interactionApplicationCommand || env.Data == nil {
		r.refuse(w, http.StatusBadRequest, "unsupported interaction type")
		return
	}

	// 3. REPLAY. Every interaction id is handled at most once.
	if env.ID == "" {
		r.refuse(w, http.StatusBadRequest, "the interaction carries no id")
		return
	}
	if !r.remember(env.ID) {
		r.mu.Lock()
		r.Replays++
		r.LastRefusal = ErrInteractionReplay.Error()
		r.mu.Unlock()
		r.reply(w, ephemeral("this command was already handled; nothing was done again"))
		return
	}

	// 4. SCOPE. Owner identity, channel and — when configured — guild and
	//    application. The refusal is identical for every mismatch, so the
	//    endpoint cannot be used to discover any of them.
	d := r.cfg.Discord
	inScope := env.userID() == d.OwnerUserID && env.ChannelID == d.ChannelID
	if want := strings.TrimSpace(d.GuildID); want != "" && env.GuildID != want {
		inScope = false
	}
	if want := strings.TrimSpace(d.ApplicationID); want != "" && env.ApplicationID != want {
		inScope = false
	}
	if !inScope {
		r.mu.Lock()
		r.OutOfScope++
		r.LastRefusal = ErrInteractionScope.Error()
		r.mu.Unlock()
		r.reply(w, ephemeral("this command is not authorized here"))
		return
	}

	// 5. The command itself, with the transport's own identity attached so the
	//    controller can recognise a redelivery.
	cmd := Command{
		Name: "/" + strings.ToLower(strings.TrimSpace(env.Data.Name)), UserID: env.userID(),
		ChannelID: env.ChannelID, GuildID: env.GuildID, InteractionID: env.ID, AtUTC: r.now().UTC(),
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
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()
	res := r.ctl.Handle(ctx, cmd)

	r.mu.Lock()
	r.Accepted++
	r.LastHandled = cmd.Name
	if len(r.HandledNames) < 64 {
		r.HandledNames = append(r.HandledNames, cmd.Name)
	}
	r.mu.Unlock()

	r.reply(w, ephemeral(summarize(res)))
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

func (r *InteractionReceiver) reply(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(payload)
}

func (r *InteractionReceiver) refuse(w http.ResponseWriter, status int, msg string) {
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

// summarize turns a command result into the one line the Owner sees. It carries
// no identifier and no credential.
func summarize(res CommandResult) string {
	var b strings.Builder
	b.WriteString(res.Command)
	if res.Accepted {
		b.WriteString(": accepted")
	} else {
		b.WriteString(": refused")
	}
	if res.Refusal != "" {
		b.WriteString(" — " + res.Refusal)
	} else if res.Message != "" {
		b.WriteString(" — " + res.Message)
	}
	if res.Status != nil {
		s := res.Status
		fmt.Fprintf(&b, "\nstate=%s slot=%s side=%s filled=%.8f protected=%t new_entry=%t",
			orUnknown(s.ControlState), orUnknown(s.SlotState), orUnknown(s.Side), s.FilledBaseQty,
			s.Protected, s.NewEntryAllowed)
		fmt.Fprintf(&b, "\nfeed=%t age=%s ai=%t db=%t management=%s orders=%d/%d(session/day) calls=%d tokens=%d cost_bound_usd=%.5f unknown_usage=%d audit_gaps=%d", s.FeedUsable, s.DataAge, s.AIAvailable, s.DatabaseAvailable, s.ExposureManagementState, s.OrdersSession, s.OrdersToday, s.AICallsToday, s.AITokensToday, s.AICostUSDToday, s.AIUsageUnknownCalls, len(s.AuditIncomplete))
		if s.LastError != "" {
			fmt.Fprint(&b, "\nlast_error=true")
		}
		if len(s.EntryBlockers) > 0 {
			fmt.Fprintf(&b, "\nblocked: %s", strings.Join(s.EntryBlockers, "; "))
		}
		if s.EmergencyExitRequired {
			fmt.Fprintf(&b, "\nEMERGENCY: %s", orUnknown(s.EmergencyReason))
		}
	}
	out := b.String()
	if len(out) > 1800 {
		out = out[:1800] + "…"
	}
	return out
}
