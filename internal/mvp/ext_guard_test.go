package mvp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"qtrs/internal/demo"
	"strings"
	"testing"
	"time"
)

func guardedFixture(t *testing.T) (*trialBook, time.Time) {
	b := trialTest(t)
	start := time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC)
	now := start.Add(140 * time.Minute)
	b.now = func() time.Time { return now }
	b.until = start.Add(5 * time.Hour)
	b.guard = &RunGuard{Start: start, Until: b.until, TunnelExpiry: b.until, Origin: "https://example.invalid", Weights: map[string]WeightProof{}}
	return b, now
}
func TestGuardXAUOpening(t *testing.T) {
	for _, phase := range []string{"TCP", "TLS", "Upgrade", "cancel", "cumulative"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			start := time.Now()
			if phase != "cancel" {
				var end context.CancelFunc
				ctx, end = context.WithTimeout(ctx, 280*time.Millisecond)
				defer end()
			}
			var addr string
			cfg := &tls.Config{ServerName: "example.com", RootCAs: x509.NewCertPool()}
			if phase != "TCP" && phase != "TLS" {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if phase == "cancel" {
						cancel()
					}
					select {
					case <-r.Context().Done():
					case <-time.After(2 * time.Second):
						t.Error("socket remained open")
					}
				}))
				defer srv.Close()
				cfg.RootCAs.AddCert(srv.Certificate())
				addr = srv.Listener.Addr().String()
			}
			dial := func(c context.Context, _, _ string) (net.Conn, error) {
				d, ok := c.Deadline()
				if !ok || time.Until(d) > 10*time.Second {
					t.Error("deadline")
				}
				if phase == "TCP" {
					<-c.Done()
					return nil, c.Err()
				}
				if phase == "TLS" {
					a, b := net.Pipe()
					t.Cleanup(func() { b.Close() })
					return a, nil
				}
				if phase == "cumulative" {
					time.Sleep(160 * time.Millisecond)
				}
				return (&net.Dialer{}).DialContext(c, "tcp", addr)
			}
			_, err := openWS(ctx, "example.com", "/", dial, cfg)
			if err == nil || time.Since(start) > 1*time.Second {
				t.Fatal("unbounded opening", err)
			}
			if phase == "cancel" && ctx.Err() == nil {
				t.Fatal("never reached Upgrade")
			}
		})
	}
}
func TestGuardXAUStreamLatch(t *testing.T) {
	b, at := guardedFixture(t)
	b.phase = "long"
	b.guard.Start = at.Add(-60 * time.Minute)
	b.guard.Until = b.guard.Start.Add(5 * time.Hour)
	b.wsUntil = at.Add(17 * time.Minute)
	if b.admit() || !b.canStart() {
		t.Fatal("startup or pre-wire gate")
	}
	rest := &fixtureREST{}
	f, _, tf := newTestFeed(t, rest)
	f.guard = b
	bar := Bar{Symbol: "XAUUSDT", OpenTimeUTC: fixedNow.Add(-tf), CloseTimeExclusive: fixedNow, Open: 3700, High: 3800, Low: 3699, Close: 3705, Volume: 12}
	rest.bars = []Bar{bar}
	msg := klinePayload(bar, "15m", true, true)
	f.verifyStream(context.Background(), msg)
	if !b.admit() {
		t.Fatal("matching bar refused")
	}
	rest.bars[0].Volume++
	f.verifyStream(context.Background(), msg)
	if b.admit() {
		t.Fatal("volume drift")
	}
	b.wsInvalid = false
	b.wsMatched = false
	b.wsUntil = at
	rest.bars[0] = bar
	f.verifyStream(context.Background(), msg)
	if b.admit() {
		t.Fatal("expired latch")
	}
	b.frameBytes = (128 << 20) - 1
	if b.frame(1) != nil || b.frame(1) == nil {
		t.Fatal("frame bytes")
	}
	b.frames = 100000
	if b.frame(0) == nil {
		t.Fatal("control frames")
	}
}
func TestGuardXAURegistrar(t *testing.T) {
	for _, mode := range []string{"create", "conflict", "duplicate", "drift", "option", "foreign", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			b, _ := guardedFixture(t)
			b.phase = "recovery"
			const app = "1581404590522245352"
			const guild = "830547334122307604"
			t.Setenv("QTRS_DISCORD_REG_TOKEN", "fixture")
			rows := []ExtDiscordCommand{}
			var posts, patch, lists int
			endpoint := ""
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if strings.HasSuffix(req.URL.Path, "/@me") {
					if req.Method == "PATCH" {
						var v struct {
							URL string `json:"interactions_endpoint_url"`
						}
						json.NewDecoder(req.Body).Decode(&v)
						endpoint = v.URL
						patch++
					}
					json.NewEncoder(w).Encode(map[string]string{"id": app, "interactions_endpoint_url": endpoint})
					return
				}
				if req.Method == "GET" {
					lists++
					if lists == 2 && mode != "create" {
						spec := ExtDiscordCommands()[3]
						c := ExtDiscordCommand{ID: "8", Type: 1, Name: spec.Name, Description: spec.Description, ApplicationID: app, GuildID: guild, Options: spec.Options}
						switch mode {
						case "disabled":
							c.DefaultPermission = new(bool)
						case "conflict":
							c.Description = "unowned"
						case "option":
							c.Options = nil
						case "duplicate":
							rows = append(rows, c)
						case "foreign":
							c.GuildID = "other"
						}
						rows = append(rows, c)
					}
					json.NewEncoder(w).Encode(rows)
					return
				}
				if req.Method != "POST" {
					t.Error("unexpected command mutation")
					return
				}
				posts++
				var c ExtDiscordCommand
				json.NewDecoder(req.Body).Decode(&c)
				c.Type = 1
				c.ID = fmt.Sprint(posts)
				c.ApplicationID = app
				c.GuildID = guild
				rows = append(rows, c)
				json.NewEncoder(w).Encode(c)
			}))
			defer srv.Close()
			r, err := (&ExtTrial{book: b}).NewExtDiscordRegistrar(app, guild, "QTRS_DISCORD_REG_TOKEN", ExtAuthBot)
			if err != nil {
				t.Fatal(err)
			}
			r.base = srv.URL
			ctx := context.Background()
			if _, err = r.EnsureCommands(ctx, true); err != nil {
				t.Fatal(err)
			}
			_, err = r.EnsureCommands(ctx, false)
			if mode != "create" {
				if err == nil || posts != 0 || patch != 0 {
					t.Fatal("not prevalidated")
				}
				return
			}
			if err != nil || posts != 4 || patch != 0 {
				t.Fatal(posts, err)
			}
			if _, err = r.SetInteractionsEndpoint(ctx, b.guard.Origin+"/interactions", true); err != nil {
				t.Fatal(err)
			}
			if _, err = r.SetInteractionsEndpoint(ctx, "", true); err != nil {
				t.Fatal(err)
			}
			if b.counts["registrar"] != 14 || b.counts["discord"] != 14 || patch != 2 {
				t.Fatal(b.counts)
			}
			if b.registrar("GET", true) != nil || b.registrar("GET", true) != nil || b.registrar("GET", true) == nil {
				t.Fatal("registrar cap")
			}
		})
	}
}
func TestGuardXAUWeightAndTime(t *testing.T) {
	b, now := guardedFixture(t)
	key := demo.DemoHost + " GET " + demo.PathOpenOrders + " all"
	read := func() error { return b.weight(demo.DemoHost, "GET", demo.PathOpenOrders, url.Values{}) }
	if read() == nil {
		t.Fatal("unproven")
	}
	p := WeightProof{Evidence{strings.Repeat("a", 64), now, now.Add(time.Hour)}, 39, 1200, 3000}
	b.guard.Weights[key] = p
	if read() == nil {
		t.Fatal("underweighted")
	}
	p.Upper = 300
	b.guard.Weights[key] = p
	for i := 0; i < 3; i++ {
		if read() != nil {
			t.Fatal(i)
		}
	}
	if read() == nil {
		t.Fatal("reserve lost")
	}
	b.phase = "recovery"
	if read() != nil || read() == nil {
		t.Fatal("safety cap")
	}
	b.now = func() time.Time { return now.Add(61 * time.Second) }
	if read() != nil {
		t.Fatal("rolling window")
	}
	b.now = func() time.Time { return now.Add(time.Hour) }
	if read() == nil {
		t.Fatal("expired proof")
	}
	if b.guard.window(b.until.Add(15*time.Minute)) || b.guard.window(b.guard.Start.Add(-time.Second)) {
		t.Fatal("authority extension")
	}
}
func TestGuardXAUBounds(t *testing.T) {
	b, now := guardedFixture(t)
	if b.reserveN("demo", 60, false) != nil || b.reserve("demo") == nil || b.reserveN("public", 20, false) != nil || b.reserve("public") == nil {
		t.Fatal("S1 caps")
	}
	if (&ExtTrial{book: b}).BindRun("", "serve", "", "") == nil {
		t.Fatal("unbound")
	}
	raw, e := os.ReadFile("../../migrations/drafts/0006_tradfi_asset_draft.sql")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = marketDDL(append(raw, ' ')); e == nil {
		t.Fatal("pin")
	}
	pin := strings.Repeat("c", 64)
	body := []byte("fixture")
	p := ProviderProof{Evidence: Evidence{pin, now, b.until}, Model: "gpt-6.2-sol", Tokenizer: pin, Vocabulary: pin, Entitlement: pin, Framing: 20, MaxOutput: 1200, NanoUSDPerToken: 10000, InputTokens: map[string]int{digest(body): 4780}}
	b.guard.Providers = map[string]ProviderProof{"gpt": p}
	if !b.guard.requestBound(now, "gpt", p.Model, body) || b.guard.requestBound(now, "gpt", p.Model, []byte("other")) {
		t.Fatal("unbound body")
	}
	p.InputTokens[digest(body)]++
	if b.guard.requestBound(now, "gpt", p.Model, body) {
		t.Fatal("over upper bound")
	}
}
func TestGuardXAUBoundRestart(t *testing.T) {
	b := trialTest(t)
	b.guard = &RunGuard{Start: time.Now(), Until: b.until}
	if !b.bindBook("diagnose") {
		t.Fatal("initial binding")
	}
	r := resumeTrial(t, b)
	if r.advance("long") == nil {
		t.Fatal("stripped receipt")
	}
	r.guard = b.guard
	if !r.bindBook("advance") || r.advance("long") == nil {
		t.Fatal("bypassed observer")
	}
	for _, status := range []int{200, 418, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			b := trialTest(t)
			b.observeRate(demo.DemoHost, &http.Response{StatusCode: 200, Header: http.Header{"X-Mbx-Used-Weight-1m": {"0"}}})
			if b.counts["rate-halt"] != 0 {
				t.Fatal("spurious halt")
			}
			b.observeRate(demo.DemoHost, &http.Response{StatusCode: status, Header: http.Header{"X-Mbx-Used-Weight-1m": {"1"}}})
			r := resumeTrial(t, b)
			if r.counts["rate-halt"] != 1 {
				t.Fatal("lost rate conflict")
			}
		})
	}
}

func TestGuardXAUSQLProspective(t *testing.T) {
	b := trialTest(t)
	b.guard = &RunGuard{}
	other := resumeTrial(t, b)
	other.guard = b.guard
	wrong := approvedTarget
	wrong.Port++
	check := func(book *trialBook, target RecordingTarget) {
		// Deliberately malformed input cannot dial. Reservation precedes parsing.
		if c, err := target.ConnectCounted(context.Background(), "not-a-dsn", &ExtTrial{book: book}); err == nil || c != nil {
			t.Fatal("unexpected connection")
		}
	}
	check(b, wrong)
	if b.counts["connection"] != 0 || b.counts["sql"] != 0 {
		t.Fatal("wrong target charged")
	}
	for i := 0; i < 34; i++ {
		check([]*trialBook{b, other}[i%2], approvedTarget)
	}
	r := resumeTrial(t, b)
	if r.counts["connection"] != 32 || r.counts["sql"] != 96 {
		t.Fatal(r.counts)
	}
}
func TestGuardXAUDeadlineAndEvidence(t *testing.T) {
	b, at := guardedFixture(t)
	b.phase = "preflight"
	b.now = func() time.Time { return at.Add(15 * time.Minute) }
	if b.paid("gpt") == nil {
		t.Fatal("late paid call")
	}
	b.phase = "long"
	if b.canStart() {
		t.Fatal("late mechanical start")
	}
	if b.guard.launchProof() {
		t.Fatal("missing attendance evidence")
	}
	b.phase = "setup"
	if b.bindBook("diagnose") {
		t.Fatal("late diagnosis")
	}
}
