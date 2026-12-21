package mvp

// Focused acceptance of the Owner-approved S04_ONLY scope (ask_ui
// 2843d78d-8a46-4798-aab8-8c4e5c802cd2, action approve_s04). Every case binds
// the REAL receipt through the real BindRun with the common pins intact: the
// only difference between the two scopes under test is the tunnel evidence.
// Nothing here opens a tunnel, reads a credential or reaches a service.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

const (
	s04Plan   = "/Users/usagi/OpenBot/Shared/Transfers/qtrs-xau-ext-plan-001-final"
	s04Parent = "/Users/usagi/OpenBot/Shared/Transfers/qtrs-demo-ext-plan-001-r6-final/serve-parent.zsh"
	// The accepted funding policy text. Its digest IS fundingAcceptance, so the
	// fixture reads the successor text rather than the superseded one.
	s04Accept = "/Users/usagi/OpenBot/Shared/Transfers/qtrs-rh01-pin-closure-001/A5_0_FUNDING_ACCEPTANCE_RH01.md"
)

// s04Env is one attended package as it exists on disk: the private book, the
// receipt whose digest IS the approval identity, and the run/proofs evidence.
type s04Env struct {
	book   *trialBook
	guard  RunGuard
	dir    string
	policy string
	start  time.Time
	now    time.Time
}

func (e *s04Env) bind(step string) error {
	return (&ExtTrial{book: e.book}).BindRun("receipt", step, "run/bindings.json", "")
}

// stage walks the fixture to a later stage the way the operator does: the book
// is bound once during setup, the S1 and policy tags are present, and only then
// does the stage and the clock move. Nothing about the scope is bypassed.
func (e *s04Env) stage(t *testing.T, phase string, at time.Time) {
	t.Helper()
	if err := e.bind("inventory"); err != nil {
		t.Fatal(err)
	}
	if err := e.book.mark("s1", "3:CROSSED"); err != nil {
		t.Fatal(err)
	}
	if err := e.book.mark("policy", e.policy); err != nil {
		t.Fatal(err)
	}
	e.book.phase = phase
	e.book.counts["N2c-ok"] = 1
	e.book.now = func() time.Time { return at }
}

// s04Fixture builds a REAL receipt for the requested scope. restricted selects
// the S04_ONLY receipt (no tunnel proof, no origin, no providers, the parent
// helper pinned directly); otherwise the original full-scope receipt is built
// unchanged, so each case has its own control.
func s04Fixture(t *testing.T, restricted bool, edit func(*RunGuard)) *s04Env {
	t.Helper()
	wd, _ := os.Getwd()
	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
	if err := os.MkdirAll("run/proofs", 0700); err != nil {
		t.Fatal(err)
	}
	put := func(raw []byte) string {
		h := digest(raw)
		if err := os.WriteFile(filepath.Join("run/proofs", h), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return h
	}
	now := time.Date(2026, 12, 14, 6, 10, 0, 0, time.UTC)
	start := now.Add(-10 * time.Minute)
	policy, err := os.ReadFile(filepath.Join(s04Plan, "POLICY.template.yaml"))
	if err != nil {
		t.Skipf("the approved policy template is not reachable: %v", err)
	}
	s := strings.NewReplacer("trading_enabled: false", "trading_enabled: true",
		"providers_enabled: false", "providers_enabled: true",
		"interactions_enabled: false", "interactions_enabled: true",
		"expected_leverage: 0", "expected_leverage: 3",
		"REQUIRED_FROM_S1", "CROSSED", "fx_rate_thb_per_usd: 0", "fx_rate_thb_per_usd: 32",
		"REQUIRED_RFC3339", start.Format(time.RFC3339), "REQUIRED_OWNER_SOURCE", "synthetic").Replace(string(policy))
	if err = os.WriteFile("run/ext-r2.yaml", []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig("run/ext-r2.yaml")
	if err != nil || !guardPolicy(cfg) {
		t.Fatalf("fixture policy invalid: %v", err)
	}
	fx, _ := cfg.Risk.Capital.OwnerFX()
	fxraw, _ := json.Marshal(fx)
	raw, err := os.ReadFile(filepath.Join(s04Plan, "BINDINGS.proposed.json"))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Service json.RawMessage `json:"service"`
	}
	if err = json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile("run/bindings.json", env.Service, 0600); err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	report, err := os.ReadFile(s04Accept)
	if err != nil {
		t.Skipf("the accepted funding report is not reachable: %v", err)
	}
	if digest(report) != fundingAcceptance {
		t.Fatalf("the fixture policy text is not the one the code pins: %s", digest(report))
	}
	evidence := put([]byte("synthetic review/weight/config/quota"))
	book := filepath.Join(dir, "shared")
	// The ONE timing delta of the Owner-authorized two-hour session: a restricted
	// book carries a 105-minute open authority (hard end +120m with the declared
	// close-out grace), the deferred full scope keeps its original five hours.
	// Evidence expiry is deliberately independent of the window.
	until := start.Add(5 * time.Hour)
	if restricted {
		until = start.Add(extS04Approved)
	}
	fresh := start.Add(6 * time.Hour)
	g := RunGuard{Plan: approvedManifest, Book: book, Binary: digest(binary), Policy: "S1_BOUND",
		Bindings: digest(env.Service), Review: evidence, AccountRef: evidence, FXProof: put(fxraw),
		Start: start, Until: until,
		Weights: map[string]WeightProof{"synthetic": {Evidence: Evidence{evidence, start, fresh}, Upper: 1, Minute: 1, Total: 1}}}
	g.FundingAcceptance = put(report)
	g.FundingSource, g.FundingDependencies, g.FundingEgress = put([]byte("fixture source")), put([]byte("fixture dependencies")), put([]byte("fixture egress"))
	g.Weights[market.PublicHost+" GET "+demo.PathTime+" all"] = WeightProof{Evidence{evidence, start, g.Until}, 1, 900, 1000}
	g.Weights[demo.DemoHost+" GET "+demo.PathFundingInfo+" all"] = WeightProof{Evidence{evidence, start, g.Until}, 1, 900, 1000}
	if restricted {
		g.Scope, g.ParentHelper = ExtScopeS04Only, s04Parent
	} else {
		var tunnel TunnelBinding
		tunnel.Helper = s04Parent
		tunnel.Version = "synthetic"
		tunnel.Binary = digest(binary)
		tunnel.Argv = []string{exe, "no-execution"}
		tunnel.ConfigDigest, tunnel.QuotaProof = evidence, evidence
		tunnel.Origin = "https://example.invalid"
		tunnel.Upstream = "127.0.0.1:8787"
		tunnel.Path = "/interactions"
		tunnel.Launches = 1
		tunnel.NoInspection, tunnel.NoUpdates, tunnel.NoReconnect, tunnel.NoOverage = true, true, true, true
		tunnel.StopSignal = "TERM"
		tunnel.WaitSeconds = 1
		tunnel.Destinations = append(tunnel.Destinations, struct {
			Host, Protocol, SNI                 string
			Port, Connections, KeepaliveSeconds int
		}{"example.invalid", "tls", "example.invalid", 443, 1, 30})
		traw, _ := json.Marshal(tunnel)
		g.TunnelProof, g.Origin, g.TunnelExpiry = put(traw), tunnel.Origin, g.Until
	}
	if edit != nil {
		edit(&g)
	}
	receipt, _ := json.Marshal(g)
	if err = os.WriteFile("receipt", receipt, 0600); err != nil {
		t.Fatal(err)
	}
	b, err := openTrial(book, digest(receipt), true, g.Until)
	if err != nil {
		t.Fatal(err)
	}
	b.now = func() time.Time { return now }
	return &s04Env{book: b, guard: g, dir: dir, policy: digest([]byte(s)), start: start, now: now}
}

// TestS04RealBindRunScopes is the positive binding of the restricted scope and
// the unchanged control of the full scope, through the real BindRun.
func TestS04RealBindRunScopes(t *testing.T) {
	for _, restricted := range []bool{false, true} {
		name := "full"
		if restricted {
			name = ExtScopeS04Only
		}
		t.Run(name, func(t *testing.T) {
			e := s04Fixture(t, restricted, nil)
			if err := e.bind("inventory"); err != nil {
				t.Fatal(err)
			}
			if e.book.guard.restricted() != restricted {
				t.Fatal("bound scope disagrees with the receipt")
			}
			if (&ExtTrial{book: e.book}).RestrictedScope() != restricted {
				t.Fatal("operator surface disagrees with the bound receipt")
			}
			// The common proof loop is enforced in BOTH scopes.
			w := e.guard.Weights["synthetic"]
			if err := os.Remove(filepath.Join("run/proofs", w.Digest)); err != nil {
				t.Fatal(err)
			}
			if e.guard.launchProof() {
				t.Fatal("a missing weight digest was accepted")
			}
		})
	}
}

// TestS04ReceiptRefusals: an unknown, partial, mixed or edited scope is refused
// instead of interpreted, in either direction.
func TestS04ReceiptRefusals(t *testing.T) {
	cases := map[string]struct {
		restricted bool
		edit       func(*RunGuard)
	}{
		"unknown scope":            {false, func(g *RunGuard) { g.Scope = "S04" }},
		"case-shifted scope":       {true, func(g *RunGuard) { g.Scope = "s04_only" }},
		"padded scope":             {true, func(g *RunGuard) { g.Scope = ExtScopeS04Only + " " }},
		"restricted with origin":   {true, func(g *RunGuard) { g.Origin = "https://example.invalid" }},
		"restricted with tunnel":   {true, func(g *RunGuard) { g.TunnelProof = strings.Repeat("b", 64) }},
		"restricted with expiry":   {true, func(g *RunGuard) { g.TunnelExpiry = g.Until }},
		"restricted with previous": {true, func(g *RunGuard) { g.PreviousEndpoint = "https://old.invalid" }},
		"restricted with provider": {true, func(g *RunGuard) {
			g.Providers = map[string]ProviderProof{"gpt": {Model: "gpt-6.2-sol"}}
		}},
		"restricted without parent": {true, func(g *RunGuard) { g.ParentHelper = "" }},
		"restricted relative parent": {true, func(g *RunGuard) {
			g.ParentHelper = "serve-parent.zsh"
		}},
		"restricted unpinned parent": {true, func(g *RunGuard) {
			g.ParentHelper = filepath.Join(s04Plan, "RUNBOOK.md")
		}},
		"full scope with parent field": {false, func(g *RunGuard) { g.ParentHelper = s04Parent }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := s04Fixture(t, c.restricted, c.edit)
			if err := e.bind("inventory"); err == nil {
				t.Fatal("the receipt was accepted")
			}
			if e.book.guard != nil {
				t.Fatal("a refused receipt was bound to the book")
			}
		})
	}
	t.Run("edited receipt", func(t *testing.T) {
		e := s04Fixture(t, true, nil)
		raw, err := os.ReadFile("receipt")
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile("receipt", append(raw, ' '), 0600); err != nil {
			t.Fatal(err)
		}
		if err = e.bind("inventory"); err == nil {
			t.Fatal("an edited receipt was accepted")
		}
	})
}

// TestS04StepScope: the restricted book binds only the allowed operator steps,
// and the full-scope control still binds the ingress steps it always did.
func TestS04StepScope(t *testing.T) {
	allowed := []string{"inventory", "diagnose", "books", "no-send", "n2-observe", "advance"}
	denied := []string{"discord-plan", "discord-apply", "discord-endpoint", "status", "open", ""}
	t.Run(ExtScopeS04Only, func(t *testing.T) {
		for _, step := range allowed {
			e := s04Fixture(t, true, nil)
			if step == "advance" {
				// The book is bound by an earlier step before a stage moves:
				// that rule is unchanged and not part of this scope.
				if err := e.bind("inventory"); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.bind(step); err != nil {
				t.Fatal(step, err)
			}
		}
		for _, step := range denied {
			e := s04Fixture(t, true, nil)
			if err := e.bind(step); err == nil {
				t.Fatal("step accepted under the restricted scope:", step)
			}
		}
	})
	t.Run("full", func(t *testing.T) {
		for _, step := range []string{"inventory", "discord-plan", "discord-endpoint"} {
			e := s04Fixture(t, false, nil)
			if err := e.bind(step); err != nil {
				t.Fatal(step, err)
			}
		}
	})
}

// TestS04ServeLaunches: the restricted recovery stage gets ONE launch, it must
// begin with the declared headroom before T+120m, and the full-scope control
// keeps its two launches under the original rules.
func TestS04ServeLaunches(t *testing.T) {
	t.Run("restricted single recovery launch", func(t *testing.T) {
		e := s04Fixture(t, true, nil)
		e.stage(t, "recovery", e.start.Add(100*time.Minute))
		if err := e.bind("serve"); err != nil {
			t.Fatal(err)
		}
		if err := e.bind("serve"); err == nil {
			t.Fatal("a second N3 launch was reserved")
		}
	})
	t.Run("restricted launch headroom", func(t *testing.T) {
		e := s04Fixture(t, true, nil)
		e.stage(t, "recovery", e.start.Add(120*time.Minute-extS04LaunchHeadroom))
		if err := e.bind("serve"); err == nil {
			t.Fatal("a launch without the declared headroom was reserved")
		}
		if e.book.counts["serve-recovery"] != 0 {
			t.Fatal("a refused launch consumed the reservation")
		}
	})
	t.Run("restricted recovery bound", func(t *testing.T) {
		e := s04Fixture(t, true, nil)
		e.stage(t, "recovery", e.start.Add(100*time.Minute))
		if err := e.bind("serve"); err != nil {
			t.Fatal(err)
		}
		if e.book.late() {
			t.Fatal("inside the bound and already late")
		}
		e.book.now = func() time.Time { return e.start.Add(120 * time.Minute) }
		if !e.book.late() {
			t.Fatal("the T+120m bound does not end the restricted stage")
		}
		stop, why := e.book.terminal()
		if !stop || why == "" {
			t.Fatal("the bound does not make the stage terminal")
		}
	})
	t.Run("restricted deferred stages", func(t *testing.T) {
		for _, phase := range []string{"preflight", "ai"} {
			e := s04Fixture(t, true, nil)
			e.stage(t, phase, e.start.Add(100*time.Minute))
			e.book.counts["endpoint-verified"] = 1
			if err := e.bind("serve"); err == nil {
				t.Fatal("a deferred stage was served:", phase)
			}
		}
	})
	t.Run("full scope two recovery launches", func(t *testing.T) {
		e := s04Fixture(t, false, nil)
		e.stage(t, "recovery", e.start.Add(100*time.Minute))
		if err := e.bind("serve"); err != nil {
			t.Fatal(err)
		}
		if err := e.bind("serve"); err != nil {
			t.Fatal("the original second launch was lost:", err)
		}
		if err := e.bind("serve"); err == nil {
			t.Fatal("a third launch was reserved")
		}
	})
}

// steppingClock returns a clock that reads `before` for its first `reads` calls
// and `after` from then on, counting every read. It models ordinary forward time
// during a wait: a suspended process, a contended book lock, or an O_EXCL replay
// between the early refusal and the durable reservation.
func steppingClock(reads int, before, after time.Time) (func() time.Time, *int) {
	calls := 0
	return func() time.Time {
		calls++
		if calls <= reads {
			return before
		}
		return after
	}, &calls
}

// TestS04LaunchBoundaryAtReservation is the regression control for S04-I1-01.
// No alignment of the clock reads may let the N3 slot be taken at or after the
// restricted cutoff, and a refused launch must leave the slot unspent.
func TestS04LaunchBoundaryAtReservation(t *testing.T) {
	const cutoff = 120*time.Minute - extS04LaunchHeadroom // T+105m
	t.Run("restricted recovery crossing the cutoff", func(t *testing.T) {
		for reads := 0; reads <= 4; reads++ {
			e := s04Fixture(t, true, nil)
			e.stage(t, "recovery", e.start.Add(100*time.Minute))
			clock, calls := steppingClock(reads, e.start.Add(cutoff-time.Nanosecond), e.start.Add(cutoff))
			e.book.now = clock
			err := e.bind("serve")
			if err == nil {
				t.Fatalf("reads=%d calls=%d: the slot was taken at or after the cutoff", reads, *calls)
			}
			if e.book.counts["serve-recovery"] != 0 {
				t.Fatalf("reads=%d: a refused launch consumed the reservation", reads)
			}
		}
	})
	t.Run("restricted recovery entirely before the cutoff", func(t *testing.T) {
		e := s04Fixture(t, true, nil)
		e.stage(t, "recovery", e.start.Add(cutoff-time.Minute))
		if err := e.bind("serve"); err != nil {
			t.Fatal("a launch wholly inside the headroom was refused:", err)
		}
		if e.book.counts["serve-recovery"] != 1 {
			t.Fatal("the accepted launch did not consume its single slot")
		}
	})
	t.Run("restricted recovery exactly at the cutoff", func(t *testing.T) {
		e := s04Fixture(t, true, nil)
		e.stage(t, "recovery", e.start.Add(cutoff))
		if err := e.bind("serve"); err == nil {
			t.Fatal("a launch exactly at the cutoff was accepted")
		}
		if e.book.counts["serve-recovery"] != 0 {
			t.Fatal("a refused launch consumed the reservation")
		}
	})
	// The cutoff belongs to the restricted scope alone: a full-scope recovery
	// launch across T+105m is unaffected and still gets both of its launches.
	t.Run("full scope unaffected by the cutoff", func(t *testing.T) {
		e := s04Fixture(t, false, nil)
		e.stage(t, "recovery", e.start.Add(100*time.Minute))
		clock, _ := steppingClock(2, e.start.Add(cutoff-time.Nanosecond), e.start.Add(cutoff))
		e.book.now = clock
		if err := e.bind("serve"); err != nil {
			t.Fatal("the full scope lost a launch to the restricted cutoff:", err)
		}
		if err := e.bind("serve"); err != nil {
			t.Fatal("the full scope lost its second launch:", err)
		}
	})
	// The stage deadline is re-decided inside the reservation in BOTH scopes:
	// a full-scope LONG launch that crosses T+80m while it waits is refused and
	// spends nothing.
	t.Run("full scope crossing its own stage deadline", func(t *testing.T) {
		e := s04Fixture(t, false, nil)
		e.stage(t, "recovery", e.start.Add(70*time.Minute))
		e.book.phase = "long"
		clock, calls := steppingClock(3, e.start.Add(80*time.Minute-time.Nanosecond), e.start.Add(80*time.Minute))
		e.book.now = clock
		if err := e.bind("serve"); err == nil {
			t.Fatalf("calls=%d: a late full-scope launch was reserved", *calls)
		}
		if e.book.counts["serve-long"] != 0 {
			t.Fatal("a refused late launch consumed the reservation")
		}
	})
}

// TestS04CompetingHandlesAtBoundary: two handles of the SAME book race for the
// one slot while the clock crosses the cutoff. At most one may win, and after
// the cutoff a replaying handle must win nothing.
func TestS04CompetingHandlesAtBoundary(t *testing.T) {
	const cutoff = 120*time.Minute - extS04LaunchHeadroom
	e := s04Fixture(t, true, nil)
	e.stage(t, "recovery", e.start.Add(100*time.Minute))
	var mu sync.Mutex
	reads := 0
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		reads++
		if reads <= 3 {
			return e.start.Add(cutoff - time.Nanosecond)
		}
		return e.start.Add(cutoff)
	}
	e.book.now = clock
	other := resumeTrial(t, e.book)
	other.now = clock
	var wg sync.WaitGroup
	out := make(chan error, 2)
	for _, b := range []*trialBook{e.book, other} {
		wg.Add(1)
		go func(b *trialBook) {
			defer wg.Done()
			out <- (&ExtTrial{book: b}).BindRun("receipt", "serve", "run/bindings.json", "")
		}(b)
	}
	wg.Wait()
	close(out)
	won := 0
	for err := range out {
		if err == nil {
			won++
		}
	}
	if won > 1 {
		t.Fatal("both handles reserved the one N3 launch:", won)
	}
	// Whatever happened above, a handle replaying the book after the cutoff
	// cannot obtain a launch.
	late := resumeTrial(t, e.book)
	late.now = func() time.Time { return e.start.Add(cutoff) }
	if err := (&ExtTrial{book: late}).BindRun("receipt", "serve", "run/bindings.json", ""); err == nil {
		t.Fatal("a replaying handle launched at the cutoff")
	}
	if n := late.counts["serve-recovery"]; n != won {
		t.Fatalf("the reservation count moved outside an accepted launch: %d vs %d", n, won)
	}
}

// TestS04ExternalDenials: every external effect the scope defers is refused at
// its own entry point, not only by the absence of evidence.
func TestS04ExternalDenials(t *testing.T) {
	e := s04Fixture(t, true, nil)
	if err := e.bind("inventory"); err != nil {
		t.Fatal(err)
	}
	b := e.book
	b.phase = "recovery"
	b.now = func() time.Time { return e.start.Add(140 * time.Minute) }

	// Registrar, including the restoration direction.
	if b.registrar("GET", false) == nil || b.registrar("PATCH", true) == nil {
		t.Fatal("registration was reserved")
	}
	// The registrar is refused BEFORE the credential variable is read: the
	// variable is deliberately absent, and construction still fails for scope.
	if _, err := os.LookupEnv("QTRS_DISCORD_REG_TOKEN"); err {
		t.Skip("the registration credential is present in this environment")
	}
	if _, err := (&ExtTrial{book: b}).NewExtDiscordRegistrar("1581404590522245352",
		"830547334122307604", "QTRS_DISCORD_REG_TOKEN", ExtAuthBot); err == nil {
		t.Fatal("a registrar was constructed under the restricted scope")
	}
	// Paid providers: reservation and request binding alike.
	if b.paid("gpt") == nil || b.paid("claude") == nil {
		t.Fatal("a paid call was reserved")
	}
	if b.guard.requestBound(b.now(), "gpt", "gpt-6.2-sol", []byte("fixture")) {
		t.Fatal("a provider request was bound")
	}
	if b.counts["gpt"] != 0 || b.counts["claude"] != 0 || b.counts["registrar"] != 0 || b.counts["discord"] != 0 {
		t.Fatal(b.counts)
	}
	// The deferred stages are not reachable, and "closed" is not synthesized.
	for _, phase := range []string{"preflight", "ai", "closed"} {
		b.phase = "recovery"
		if b.advance(phase) == nil {
			t.Fatal("a deferred stage was entered:", phase)
		}
	}
}

// TestS04RestrictedInteractions: a signed, well-formed local request reaches no
// controller. The refusal is bounded by the persistent protocol allowance and
// degrades to a bare status instead of promising to stop answering.
func TestS04RestrictedInteractions(t *testing.T) {
	e := s04Fixture(t, true, nil)
	if err := e.bind("inventory"); err != nil {
		t.Fatal(err)
	}
	h, err := (&ExtTrial{book: e.book}).RestrictedInteractions()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	post := func() (int, int64) {
		res, err := http.Post(srv.URL+"/interactions", "application/json",
			strings.NewReader(`{"type":2,"id":"1","data":{"name":"start"}}`))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.StatusCode, res.ContentLength
	}
	status, length := post()
	if status != http.StatusForbidden || length == 0 {
		t.Fatal(status, length)
	}
	if e.book.counts["protocol"] != 1 {
		t.Fatal("the refusal was not charged to the bounded allowance", e.book.counts)
	}
	e.book.counts["protocol"] = trialLimits["protocol"]
	status, length = post()
	if status != http.StatusForbidden || length > 0 {
		t.Fatal("an exhausted allowance still produced a body", status, length)
	}
	// A full-scope book has no restricted handler to select.
	full := s04Fixture(t, false, nil)
	if err := full.bind("inventory"); err != nil {
		t.Fatal(err)
	}
	if _, err := (&ExtTrial{book: full.book}).RestrictedInteractions(); err == nil {
		t.Fatal("the refusal handler was produced for a full-scope book")
	}
}

// TestS04ReceiptPrecheck is the LOCAL precheck the operator runs before a book
// exists. It reports the bound scope and refuses an unknown one.
func TestS04ReceiptPrecheck(t *testing.T) {
	e := s04Fixture(t, true, nil)
	scope, err := ExtReceiptScope("receipt")
	if err != nil || scope != ExtScopeS04Only {
		t.Fatal(scope, err)
	}
	raw, err := os.ReadFile("receipt")
	if err != nil {
		t.Fatal(err)
	}
	var g RunGuard
	if err = json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	g.Scope = "S0-S4"
	bad, _ := json.Marshal(g)
	if err = os.WriteFile("bad-receipt", bad, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = ExtReceiptScope("bad-receipt"); err == nil {
		t.Fatal("an unknown scope passed the precheck")
	}
	if _, err = ExtReceiptScope(filepath.Join(e.dir, "absent")); err == nil {
		t.Fatal("a missing receipt passed the precheck")
	}
}
