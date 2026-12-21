package mvp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const extTokenEnv = "QTRS_EXT_TEST_DISCORD_TOKEN"
const extTokenValue = "MTI0NTY3.fake-token-for-a-local-test.not-a-credential"

type discordStub struct {
	srv     *httptest.Server
	methods []string
	paths   []string
	authz   []string
	queries []string
	bodies  []string
	// existing is the guild command list the stub reports.
	existing []ExtDiscordCommand
	endpoint string
}

func newDiscordStub(t *testing.T, existing []ExtDiscordCommand) *discordStub {
	t.Helper()
	s := &discordStub{existing: existing, endpoint: "https://old.example.invalid/interactions"}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 4096)
		n, _ := r.Body.Read(body)
		s.methods = append(s.methods, r.Method)
		s.paths = append(s.paths, r.URL.Path)
		s.authz = append(s.authz, r.Header.Get("Authorization"))
		s.queries = append(s.queries, r.URL.RawQuery)
		s.bodies = append(s.bodies, string(body[:n]))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/applications/@me" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(ExtApplication{ID: "100", InteractionsEndpointURL: s.endpoint})
		// EXT-R4-04: the stub now APPLIES an accepted endpoint change, the way
		// the real application object does, so a later GET reports what this
		// package actually left behind and a restoration can be verified
		// instead of assumed.
		case r.URL.Path == "/applications/@me" && r.Method == http.MethodPatch:
			var patch map[string]any
			if json.Unmarshal(body[:n], &patch) == nil {
				if v, ok := patch["interactions_endpoint_url"]; ok {
					url, _ := v.(string) // an explicit null unsets the field
					s.endpoint = url
				}
			}
			_, _ = w.Write([]byte(`{"id":"100"}`))
		case strings.HasSuffix(r.URL.Path, "/commands") && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(s.existing)
		default:
			_, _ = w.Write([]byte(`{"id":"999"}`))
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func extRegistrar(t *testing.T, stub *discordStub, auth ExtDiscordAuth) (*ExtDiscordRegistrar, *trialBook) {
	t.Helper()
	b := trialTest(t)
	reg, err := (&ExtTrial{book: b}).NewExtDiscordRegistrar("100", "200", extTokenEnv, auth)
	if err != nil {
		t.Fatal(err)
	}
	reg.base = stub.srv.URL
	return reg, b
}

func owned(name, desc string) ExtDiscordCommand {
	return ExtDiscordCommand{ID: "cmd-" + name, ApplicationID: "100", GuildID: "200", Name: name,
		Description: extCommandMarker + " " + desc}
}

// ownedAsWanted is a command the guild already holds in EXACTLY the wanted
// shape, options included. r2 compared descriptions only, so a /close-session
// without its mandatory handover option was claimed unchanged (EXT-R2-07).
func ownedAsWanted(want ExtCommandSpec) ExtDiscordCommand {
	c := owned(want.Name, strings.TrimPrefix(want.Description, extCommandMarker+" "))
	c.Options = want.Options
	return c
}

// The credential is read from the environment inside the process, carried only
// in the Authorization header of the request it authenticates, and typed
// explicitly. It never reaches a URL, a query string, a body or a report.
func TestExtDiscordCredentialStaysInTheHeader(t *testing.T) {
	t.Setenv(extTokenEnv, extTokenValue)
	for _, tc := range []struct {
		auth   ExtDiscordAuth
		prefix string
	}{{ExtAuthBot, "Bot "}, {ExtAuthBearer, "Bearer "}} {
		stub := newDiscordStub(t, nil)
		reg, book := extRegistrar(t, stub, tc.auth)
		if _, err := reg.ListCommands(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := stub.authz[0]; got != tc.prefix+extTokenValue {
			t.Fatalf("the credential must be sent as %q, got %q", tc.prefix+"<token>", got)
		}
		for i, p := range stub.paths {
			if strings.Contains(p, extTokenValue) || strings.Contains(stub.queries[i], extTokenValue) ||
				strings.Contains(stub.bodies[i], extTokenValue) {
				t.Fatal("the credential leaked outside the Authorization header")
			}
		}
		// The attempt is counted before it is dispatched.
		if book.counts["discord"] != 1 {
			t.Fatalf("the request was not reserved: %v", book.counts)
		}
	}

	// An unnamed or empty credential variable refuses before any request.
	stub := newDiscordStub(t, nil)
	reg, _ := extRegistrar(t, stub, ExtAuthBot)
	t.Setenv(extTokenEnv, "   ")
	if _, err := reg.ListCommands(context.Background()); err == nil {
		t.Fatal("an empty credential variable must refuse")
	}
	if len(stub.methods) != 0 {
		t.Fatal("a request was dispatched without a credential")
	}
	// The credential TYPE is never guessed.
	if _, err := (&ExtTrial{book: trialTest(t)}).NewExtDiscordRegistrar("100", "200", extTokenEnv, ""); err == nil {
		t.Fatal("the credential type must be explicit")
	}
}

// Registration reads first, writes one command at a time, edits only commands
// it owns, leaves a foreign name exactly as it was, and never bulk-writes or
// deletes anything.
func TestExtDiscordRegistersOnlyOwnedCommands(t *testing.T) {
	t.Setenv(extTokenEnv, extTokenValue)
	wanted := ExtDiscordCommands()
	stub := newDiscordStub(t, []ExtDiscordCommand{
		owned("status", "an older QTRS description"),
		{ID: "foreign-1", ApplicationID: "100", GuildID: "200", Name: "stop", Description: "someone else's stop"},
		{ID: "stop-other-guild", ApplicationID: "100", GuildID: "999", Name: "start", Description: extCommandMarker},
		ownedAsWanted(wanted[3]),
	})
	reg, book := extRegistrar(t, stub, ExtAuthBot)

	// The dry run reads and writes nothing.
	plan, err := reg.EnsureCommands(context.Background(), true)
	if err == nil {
		t.Fatal("a foreign command of the same name must stop the step")
	}
	// A same-named command of another application or guild is NOT ours either:
	// it is reported as a collision, never silently edited or replaced.
	if plan.Conflicts["stop"] != "foreign-1" || plan.Conflicts["start"] != "stop-other-guild" || len(plan.Conflicts) != 2 {
		t.Fatalf("the collision must be reported exactly: %+v", plan)
	}
	for _, m := range stub.methods {
		if m != http.MethodGet {
			t.Fatalf("the dry run issued %s", m)
		}
	}

	// Without the collision: create the missing ones, edit the stale owned one,
	// leave the identical one alone.
	stub2 := newDiscordStub(t, []ExtDiscordCommand{
		owned("status", "an older QTRS description"),
		ownedAsWanted(wanted[3]),
	})
	reg2, _ := extRegistrar(t, stub2, ExtAuthBot)
	plan, err = reg2.EnsureCommands(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(plan.Created, ",") != "start,stop" || strings.Join(plan.Edited, ",") != "status" ||
		strings.Join(plan.Unchanged, ",") != "close-session" {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	var posts, patches int
	for i, m := range stub2.methods {
		switch m {
		case http.MethodGet:
		case http.MethodPost:
			posts++
		case http.MethodPatch:
			patches++
			if !strings.HasSuffix(stub2.paths[i], "/commands/cmd-status") {
				t.Fatalf("an edit must address the exact command id, got %s", stub2.paths[i])
			}
		default:
			t.Fatalf("a registration must never issue %s", m)
		}
	}
	if posts != 2 || patches != 1 {
		t.Fatalf("expected 2 creates and 1 edit, got %d and %d", posts, patches)
	}
	// The first book counted its single read and nothing else: the refused
	// registration wrote nothing, and the second registrar has its own book.
	if book.counts["discord"] != 1 {
		t.Fatalf("the dry run must count exactly its read: %v", book.counts)
	}
}

// Changing the application's interactions endpoint is a mutation of shared
// state: it needs an explicit confirmation, refuses anything but https, and
// reports the previous value so it can be restored.
func TestExtDiscordEndpointChangeIsExplicitAndReversible(t *testing.T) {
	t.Setenv(extTokenEnv, extTokenValue)
	stub := newDiscordStub(t, nil)
	reg, _ := extRegistrar(t, stub, ExtAuthBot)
	ctx := context.Background()

	prev, err := reg.SetInteractionsEndpoint(ctx, "https://example.invalid/i", false)
	if err == nil {
		t.Fatal("an endpoint change without confirmation must refuse")
	}
	if prev != stub.endpoint {
		t.Fatalf("the previous endpoint must be reported: %q", prev)
	}
	if _, err = reg.SetInteractionsEndpoint(ctx, "http://example.invalid/i", true); err == nil {
		t.Fatal("a plaintext endpoint must refuse")
	}
	for _, m := range stub.methods {
		if m != http.MethodGet {
			t.Fatalf("a refused change issued %s", m)
		}
	}
	// The stub now applies an accepted change, so the reported previous value
	// is compared with what the object held BEFORE the PATCH, and the object is
	// checked to actually carry the new endpoint afterwards.
	was := stub.endpoint
	prev, err = reg.SetInteractionsEndpoint(ctx, "https://example.invalid/i", true)
	if err != nil || prev != was {
		t.Fatalf("confirmed change: %v %q", err, prev)
	}
	if stub.endpoint != "https://example.invalid/i" {
		t.Fatalf("the confirmed change was not applied to the application: %q", stub.endpoint)
	}
	if stub.methods[len(stub.methods)-1] != http.MethodPatch {
		t.Fatalf("the change must be a PATCH of the application: %v", stub.methods)
	}
}

// The package book caps Discord attempts like every other outbound family, and
// the cap survives a restart.
func TestExtDiscordAttemptsAreCapped(t *testing.T) {
	t.Setenv(extTokenEnv, extTokenValue)
	stub := newDiscordStub(t, nil)
	reg, book := extRegistrar(t, stub, ExtAuthBot)
	book.counts["discord"] = 107 // last ordinary attempt before the Owner reserve
	if _, err := reg.ListCommands(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.ListCommands(context.Background()); err == nil {
		t.Fatal("the Discord attempt cap was not enforced")
	}
	if len(stub.methods) != 1 {
		t.Fatalf("a refused attempt must not be dispatched: %v", stub.methods)
	}
}

// The rehearsal controls and the production composition are mechanically
// exclusive: production refuses the rehearsal config_version, and a rehearsal
// compose refuses every other version.
func TestExtVersionSeparatesRehearsalFromProduction(t *testing.T) {
	cfg, err := LoadConfig(examplePolicyPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConfigVersion = ExtVersion
	if _, err = ComposeDemo(cfg, nil, nil, ModelBinding{}, ModelBinding{}); err != ErrConfigInvalid {
		t.Fatalf("production composition must refuse the rehearsal version: %v", err)
	}
	cfg.ConfigVersion = "qtrs-demo-mvp-production"
	if _, err = (&ExtTrial{book: trialTest(t)}).Compose(cfg, nil, nil, ModelBinding{}, ModelBinding{}); err != ErrConfigInvalid {
		t.Fatalf("a rehearsal composition must refuse a production version: %v", err)
	}
}
