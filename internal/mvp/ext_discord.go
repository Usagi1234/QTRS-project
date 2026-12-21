package mvp

// DISCORD COMMAND REGISTRATION for the attended rehearsal (EXT-P01, EXT-P02).
//
// Two properties this file exists to guarantee:
//
//  1. The registration credential is read from the environment INSIDE this
//     process and put only in an Authorization header of an outbound request.
//     It is never a flag, never a shell word, never in argv of anything, never
//     written to a file, never logged and never part of a URL. The token TYPE
//     is explicit: a bot token is sent as "Bot <token>", an OAuth2 bearer
//     token as "Bearer <token>"; nothing is guessed from the token's shape.
//
//  2. Nothing is ever bulk-written or deleted. The existing guild command list
//     is READ first. A wanted command is created one at a time (POST), or
//     edited by its exact command id (PATCH) only when the existing command of
//     that name is confirmed to be a QTRS command. A name collision with a
//     command this package does not own STOPS the step; the pre-existing
//     command is left exactly as it was. There is no PUT (bulk overwrite) and
//     no DELETE in this file at all.
//
// The application's interactions endpoint is read, and updated only on an
// explicit, separate confirmation; the previous value is returned so the
// operator can restore it.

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
	"strings"
	"time"
)

// extCommandMarker is the ownership marker carried in the description of every
// command this package may edit. A same-named command without it is foreign.
const extCommandMarker = "[QTRS-DEMO-EXT]"

// ExtDiscordCommands are the four control commands, frozen.
func ExtDiscordCommands() []ExtCommandSpec {
	return []ExtCommandSpec{
		{Name: "start", Description: extCommandMarker + " open admission for one Demo research session"},
		{Name: "stop", Description: extCommandMarker + " close admission; management of an open position continues"},
		{Name: "status", Description: extCommandMarker + " report session, exposure, protection and budget state"},
		{Name: "close-session", Description: extCommandMarker + " close the session; refuses unless flat or handover is confirmed",
			Options: []ExtCommandOption{{Type: 5, Name: "handover",
				Description: "the Owner takes over an open position in the Demo UI"}}},
	}
}

// ExtCommandOption is one command option. Type 5 is BOOLEAN.
type ExtCommandOption struct {
	Type        int    `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required,omitempty"`
}

// ExtCommandSpec is one wanted command.
type ExtCommandSpec struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	Options     []ExtCommandOption `json:"options,omitempty"`
}

// ExtDiscordAuth selects the credential TYPE. There is no default.
type ExtDiscordAuth string

const (
	// ExtAuthBot is a bot token, sent as "Bot <token>".
	ExtAuthBot ExtDiscordAuth = "bot"
	// ExtAuthBearer is an OAuth2 access token, sent as "Bearer <token>".
	ExtAuthBearer ExtDiscordAuth = "bearer"
)

// ExtDiscordRegistrar performs the bounded registration requests.
type ExtDiscordRegistrar struct {
	// ApplicationID and GuildID pin the Owner's application and server.
	ApplicationID string
	GuildID       string
	// TokenEnv names the environment variable holding the credential. Only
	// the NAME appears in configuration, reports and command lines.
	TokenEnv string
	// Auth is the credential type. It must be set explicitly.
	Auth ExtDiscordAuth

	// base overrides the API root in tests. Empty means the real API.
	base string
	// book reserves every request before it is attempted.
	book *trialBook
	hc   *http.Client
}

// NewExtDiscordRegistrar builds the registrar. It makes no request.
func (t *ExtTrial) NewExtDiscordRegistrar(appID, guildID, tokenEnv string, auth ExtDiscordAuth) (*ExtDiscordRegistrar, error) {
	if t == nil || appID == "" || guildID == "" || tokenEnv == "" {
		return nil, errTrial
	}
	// A restricted book performs no registration of any kind. The refusal is
	// here, at construction, so it happens BEFORE the credential variable is
	// ever read and before any request can be built.
	if t.book != nil && t.book.guard.restricted() {
		return nil, errTrial
	}
	if auth != ExtAuthBot && auth != ExtAuthBearer {
		return nil, errors.New("mvp: the Discord credential type must be stated explicitly as bot or bearer")
	}
	if !isDigits(appID) || !isDigits(guildID) {
		return nil, errors.New("mvp: the Discord application and guild ids must be snowflakes")
	}
	if strings.ContainsAny(tokenEnv, "=\n\r ") {
		return nil, errTrial
	}
	return &ExtDiscordRegistrar{ApplicationID: appID, GuildID: guildID, TokenEnv: tokenEnv, Auth: auth,
		book: t.book, hc: &http.Client{Transport: safeTransport(), Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("mvp: a redirect of a credentialed Discord request is refused")
			}}}, nil
}

func isDigits(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ExtDiscordCommand is one command as the API reports it.
type ExtDiscordCommand struct {
	Type              int     `json:"type"`
	Permissions       *string `json:"default_member_permissions"`
	NSFW              bool    `json:"nsfw"`
	DefaultPermission *bool   `json:"default_permission,omitempty"`
	ID                string  `json:"id"`
	ApplicationID     string  `json:"application_id"`
	GuildID           string  `json:"guild_id"`
	Name              string  `json:"name"`
	Description       string  `json:"description"`
	// Options are the command's options AS REGISTERED. They are read and
	// compared, because the mandatory handover option of /close-session is part
	// of the command's contract: a command with the right description and no
	// option is NOT the command this package needs (R2-R3-07).
	Options []ExtCommandOption `json:"options"`
}

// matches reports whether the registered command already equals the wanted
// spec in every field this package registers: description and the full option
// list, in order, with each option's type, name, description and required flag.
func (c ExtDiscordCommand) matches(want ExtCommandSpec) bool {
	if c.Description != want.Description || len(c.Options) != len(want.Options) {
		return false
	}
	for i, o := range want.Options {
		if c.Options[i] != o {
			return false
		}
	}
	return true
}

// Owned reports whether this registrar may edit the command: it must belong to
// the pinned application and guild and carry the ownership marker.
func (c ExtDiscordCommand) Owned(appID, guildID string) bool {
	return c.ApplicationID == appID && c.GuildID == guildID && strings.Contains(c.Description, extCommandMarker)
}

// ExtRegistrationPlan is what a registration did or would do, per command.
type ExtRegistrationPlan struct {
	Existing  []string          `json:"existing_commands"`
	Created   []string          `json:"created"`
	Edited    []string          `json:"edited"`
	Unchanged []string          `json:"unchanged"`
	Conflicts map[string]string `json:"collisions,omitempty"`
}

// ListCommands READS the existing guild commands. It mutates nothing and is
// the required first step: a registration that has not read the existing list
// cannot know whether a name collides.
func (r *ExtDiscordRegistrar) ListCommands(ctx context.Context) ([]ExtDiscordCommand, error) {
	var out []ExtDiscordCommand
	err := r.do(ctx, http.MethodGet, r.commandsPath(), nil, &out)
	return out, err
}

// EnsureCommands brings the four frozen commands into existence WITHOUT
// touching anything else. dryRun returns the plan and issues no write.
func (r *ExtDiscordRegistrar) EnsureCommands(ctx context.Context, dryRun bool) (ExtRegistrationPlan, error) {
	if r.book != nil && r.book.guard != nil {
		return r.createOnly(ctx, dryRun)
	}
	plan := ExtRegistrationPlan{Conflicts: map[string]string{}}
	existing, err := r.ListCommands(ctx)
	if err != nil {
		return plan, err
	}
	byName := map[string]ExtDiscordCommand{}
	for _, c := range existing {
		plan.Existing = append(plan.Existing, c.Name)
		if _, dup := byName[c.Name]; dup {
			return plan, errors.New("mvp: the guild reports two commands with the same name; registration stops")
		}
		byName[c.Name] = c
	}
	for _, want := range ExtDiscordCommands() {
		cur, found := byName[want.Name]
		switch {
		case !found:
			if !dryRun {
				if err := r.do(ctx, http.MethodPost, r.commandsPath(), want, nil); err != nil {
					return plan, err
				}
			}
			plan.Created = append(plan.Created, want.Name)
		case !cur.Owned(r.ApplicationID, r.GuildID):
			// A pre-existing command of the same name that this package does
			// not own is left untouched and reported.
			plan.Conflicts[want.Name] = cur.ID
		case cur.matches(want):
			plan.Unchanged = append(plan.Unchanged, want.Name)
		default:
			if !dryRun {
				if err := r.do(ctx, http.MethodPatch, r.commandsPath()+"/"+url.PathEscape(cur.ID), want, nil); err != nil {
					return plan, err
				}
			}
			plan.Edited = append(plan.Edited, want.Name)
		}
	}
	if len(plan.Conflicts) > 0 {
		return plan, fmt.Errorf("mvp: %d command name(s) in this guild are not QTRS commands; nothing was changed for them",
			len(plan.Conflicts))
	}
	return plan, nil
}

// ExtApplication is the subset of the application object this step needs.
type ExtApplication struct {
	ID                      string `json:"id"`
	InteractionsEndpointURL string `json:"interactions_endpoint_url"`
}

// Application READS the current application, including the interactions
// endpoint that is about to be changed, so the previous value is recorded
// before any change and can be restored afterwards.
func (r *ExtDiscordRegistrar) Application(ctx context.Context) (ExtApplication, error) {
	return r.application(ctx, false)
}

func (r *ExtDiscordRegistrar) application(ctx context.Context, closeOut bool) (ExtApplication, error) {
	var app ExtApplication
	if err := r.request(ctx, http.MethodGet, "/applications/@me", nil, &app, closeOut); err != nil {
		return app, err
	}
	if app.ID != r.ApplicationID {
		return app, errors.New("mvp: the credential belongs to a different application than the approved one")
	}
	return app, nil
}

// SetInteractionsEndpoint points the application at the approved HTTPS
// endpoint. It is a MUTATION of a shared application object: it is performed
// only when confirm is true, it refuses anything but an https URL, and it
// returns the PREVIOUS value for restoration. Discord verifies the endpoint
// with a signed PING before accepting it, so the listener must already be
// serving.
func (r *ExtDiscordRegistrar) SetInteractionsEndpoint(ctx context.Context, endpoint string, confirm bool) (previous string, err error) {
	pinned, pinnedKnown := "", false
	if r.book != nil {
		pinned, pinnedKnown = r.book.endpointPin()
	}
	// Only the first confirmed update establishes a restoration target.
	restore := pinnedKnown && endpoint == pinned
	if !restore && (pinnedKnown || r.book == nil || r.book.window() != trialOpen) {
		return "", errors.New("mvp: only the exact pinned endpoint may be restored")
	}
	app, err := r.application(ctx, restore)
	if err != nil {
		return "", err
	}
	if r.book != nil && r.book.guard != nil {
		expected := r.book.guard.Origin + "/interactions"
		if !confirm || (!restore && (endpoint != expected || app.InteractionsEndpointURL != r.book.guard.PreviousEndpoint || app.InteractionsEndpointURL == expected)) || restore && app.InteractionsEndpointURL != expected {
			return "", errTrial
		}
	}
	if endpoint == "" && !restore {
		if app.InteractionsEndpointURL == "" && confirm {
			return "", nil // already unset, no PATCH or restoration authority
		}
		return app.InteractionsEndpointURL, errTrial
	}
	// An EMPTY endpoint is the legitimate RESTORE of an application that had no
	// interactions endpoint before the rehearsal. It is sent as an explicit JSON
	// null, which is how the field is unset, and it still needs the same
	// confirmation as any other change (R2-R3-07).
	if endpoint != "" {
		u, perr := url.Parse(endpoint)
		if perr != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return app.InteractionsEndpointURL, errors.New("mvp: the interactions endpoint must be a plain https URL")
		}
	}
	if !confirm {
		return app.InteractionsEndpointURL, errors.New("mvp: changing the interactions endpoint needs an explicit confirmation")
	}
	// The value this package is about to replace is pinned BEFORE the change,
	// once, so the close-out has an authentic target even after a restart.
	if !restore && r.book != nil && !pinnedKnown && confirm {
		if perr := r.book.pinEndpoint(app.InteractionsEndpointURL); perr != nil {
			return app.InteractionsEndpointURL, perr
		}
	}
	body := map[string]any{"interactions_endpoint_url": endpoint}
	if endpoint == "" {
		body["interactions_endpoint_url"] = nil
	}
	if err := r.request(ctx, http.MethodPatch, "/applications/@me", body, nil, restore); err != nil {
		return app.InteractionsEndpointURL, err
	}
	if r.book != nil && r.book.guard != nil {
		checked, e := r.application(ctx, restore)
		if e != nil || checked.InteractionsEndpointURL != endpoint {
			return "", errTrial
		}
		if !restore {
			if err := r.book.once("endpoint-verified", 1); err != nil {
				return "", err
			}
		}
	}
	return app.InteractionsEndpointURL, nil
}

func (r *ExtDiscordRegistrar) commandsPath() string {
	return "/applications/" + url.PathEscape(r.ApplicationID) + "/guilds/" + url.PathEscape(r.GuildID) + "/commands"
}

// do issues ONE bounded request. The credential is read here, used in the
// header of this request only, and never returned, stored or logged. Every
// attempt is reserved in the book BEFORE it is dispatched, so a reject, a
// timeout and an unknown outcome all count.
func (r *ExtDiscordRegistrar) do(ctx context.Context, method, path string, payload, out any) error {
	return r.request(ctx, method, path, payload, out, false)
}

// request is do with the one deadline policy made explicit. closeOut marks a
// request that RESTORES an external object this package changed; it is the only
// registration request permitted inside the declared close-out grace, because
// undoing our own change is part of closing out, while making a new change
// after the approved end would extend the authority (EXT-R3-02).
func (r *ExtDiscordRegistrar) request(ctx context.Context, method, path string, payload, out any,
	closeOut bool) error {
	if r.book != nil && r.book.guard != nil {
		if r.ApplicationID != "1581404590522245352" || r.GuildID != "830547334122307604" || r.TokenEnv != "QTRS_DISCORD_REG_TOKEN" || r.Auth != ExtAuthBot {
			return errTrial
		}
		if !(method == "GET" && (path == r.commandsPath() || path == "/applications/@me") || method == "POST" && path == r.commandsPath() || method == "PATCH" && path == "/applications/@me") {
			return errTrial
		}
		if err := r.book.registrar(method, closeOut); err != nil {
			return err
		}
	}
	base := "https://discord.com/api/v10"
	if r.base != "" {
		base = r.base
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if len(raw) > 8<<10 {
			return errTrial
		}
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return errTrial
	}
	token := strings.TrimSpace(os.Getenv(r.TokenEnv))
	if token == "" {
		return fmt.Errorf("mvp: the environment variable named for the Discord credential is empty")
	}
	prefix := "Bot "
	if r.Auth == ExtAuthBearer {
		prefix = "Bearer "
	}
	req.Header.Set("Authorization", prefix+token)
	token = ""
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "qtrs-demo-ext/1 (research)")

	if r.book != nil {
		if err := r.book.reserveOrdinary("discord", closeOut); err != nil {
			return err
		}
	}
	resp, derr := r.hc.Do(req)
	if derr != nil {
		// The error can carry the request, which carries the header, so the
		// transport error is never wrapped into the message.
		return errors.New("mvp: the Discord registration request did not complete")
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, (256<<10)+1))
	if rerr != nil || len(raw) > 256<<10 {
		return errors.New("mvp: the Discord response could not be read")
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return errors.New("mvp: Discord rate limited the registration; the attempt is counted and the step stops")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("mvp: Discord answered HTTP %d for %s", resp.StatusCode, method)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errors.New("mvp: the Discord response was not the expected JSON")
	}
	return nil
}
