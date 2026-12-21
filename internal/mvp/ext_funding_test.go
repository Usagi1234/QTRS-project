package mvp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"qtrs/internal/demo"
	"qtrs/internal/market"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFundingMissingHeader(t *testing.T) {
	b, _ := guardedFixture(t)
	b.observeRate(demo.DemoHost, &http.Response{StatusCode: 200})
	if b.counts["rate-halt"] != 1 {
		t.Fatal("missing telemetry accepted")
	}
}
func TestFundingScope(t *testing.T) {
	b, n := guardedFixture(t)
	b.guard.Weights[demo.DemoHost+" GET "+demo.PathFundingRate+" XAUUSDT 64"] = WeightProof{Evidence{strings.Repeat("a", 64), n, n.Add(time.Hour)}, 1, 1200, 3000}
	if b.weight(demo.DemoHost, "GET", demo.PathFundingRate, url.Values{"symbol": {"XAUUSDT"}, "limit": {"64", "201"}}) == nil {
		t.Fatal("duplicate and unapproved scope admitted")
	}
}

type fundingWire func(*http.Request) (*http.Response, error)

func (f fundingWire) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func fundingReply(n int) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"X-Mbx-Used-Weight-1m": {fmt.Sprint(n)}}, Body: http.NoBody}
}
func fundingBook(t *testing.T) (*trialBook, *time.Time) {
	b, n := guardedFixture(t)
	original := b
	var err error
	b, err = openTrial(filepath.Join(t.TempDir(), "book"), original.id, true, original.until)
	if err != nil {
		t.Fatal(err)
	}
	b.guard = original.guard
	b.now = func() time.Time { return n }
	b.mono = b.now
	b.guard.FundingAcceptance = fundingAcceptance
	for _, k := range []string{"GET " + demo.PathFundingInfo + " all", "GET " + demo.PathPremiumIndex + " XAUUSDT", "GET " + demo.PathTime + " all", "DELETE " + demo.PathOrder + " XAUUSDT", "POST " + demo.PathOrder + " XAUUSDT"} {
		b.guard.Weights[demo.DemoHost+" "+k] = WeightProof{Evidence{strings.Repeat("a", 64), n, b.until}, 1, 1200, 10000}
	}
	return b, &n
}
func hit(b *trialBook, path string, fn fundingWire) error {
	req, _ := http.NewRequest("GET", "https://"+demo.DemoHost+path, nil)
	if fn == nil {
		fn = func(*http.Request) (*http.Response, error) { return fundingReply(1), nil }
	}
	_, e := (rateTransport{fn, b, demo.DemoHost}).RoundTrip(req)
	return e
}
func TestFundingBoundary(t *testing.T) {
	b, n := fundingBook(t)
	for i := 0; i < 10; i++ {
		if err := hit(b, demo.PathFundingInfo, nil); err != nil {
			t.Fatal(i, err)
		}
	}
	if b.guardAdmission() {
		t.Fatal("admission")
	}
	base := *n
	for _, d := range []time.Duration{0, 299999 * time.Millisecond, 300 * time.Second, 300001 * time.Millisecond} {
		*n = base.Add(d)
		if (hit(b, demo.PathFundingInfo, nil) == nil) != (d > 300*time.Second) {
			t.Fatal(d)
		}
	}
	r := resumeTrial(t, b)
	r.guard = b.guard
	r.now = b.now
	if r.slots(*n) != 1 {
		t.Fatal("replay failed to retain exactly the fresh slot")
	}
	for i := 0; i < 9; i++ {
		if hit(r, demo.PathFundingInfo, nil) != nil {
			t.Fatal(i)
		}
	}
	if hit(r, demo.PathFundingInfo, nil) == nil {
		t.Fatal("restart freed slot")
	}
	if hit(r, demo.PathTime, nil) != nil {
		t.Fatal("safety read")
	}
	for _, method := range []string{"DELETE", "POST"} {
		req, _ := http.NewRequest(method, "https://"+demo.DemoHost+demo.PathOrder, strings.NewReader("reduceOnly=true&symbol=XAUUSDT&type=MARKET"))
		_, err := (rateTransport{fundingWire(func(*http.Request) (*http.Response, error) {
			r := fundingReply(1)
			r.Header.Set("X-MBX-ORDER-COUNT-1M", "1")
			r.Header.Set("X-MBX-ORDER-COUNT-10S", "1")
			return r, nil
		}), r, demo.DemoHost}).RoundTrip(req)
		if err != nil || r.inFlight() {
			t.Fatal("local cap ate safety", err)
		}
	}
}
func TestFundingClockAndCrash(t *testing.T) {
	for _, d := range []time.Duration{-time.Second, 301 * time.Second} {
		b, n := fundingBook(t)
		b.mono = nil
		if hit(b, demo.PathFundingInfo, nil) != nil {
			t.Fatal()
		}
		*n = n.Add(d)
		if hit(b, demo.PathFundingInfo, nil) == nil {
			t.Fatal(d)
		}
	}
	b, n := fundingBook(t)
	if b.charge(demo.DemoHost, "GET", demo.PathFundingInfo, nil, true) != nil {
		t.Fatal()
	}
	*n = n.Add(time.Hour)
	r := resumeTrial(t, b)
	r.guard = b.guard
	r.now = b.now
	if hit(r, demo.PathTime, nil) == nil || r.guardAdmission() {
		t.Fatal("lost pending")
	}
}
func TestFundingHalt(t *testing.T) {
	for _, v := range []string{"missing", "-1", "18446744073709551616", "dup", "unknown", "bad", "429", "418", "timeout", "503", "9900"} {
		t.Run(v, func(t *testing.T) {
			b, _ := fundingBook(t)
			hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) {
				resp := fundingReply(0)
				switch v {
				case "missing":
					resp.Header = nil
				case "dup":
					resp.Header.Add("X-MBX-USED-WEIGHT-1M", "1")
				case "unknown":
					resp.Header.Add("X-MBX-USED-WEIGHT-2M", "2")
				case "429":
					resp.StatusCode = 429
				case "418":
					resp.StatusCode = 418
				case "503":
					resp.StatusCode = 503
				case "timeout":
					return nil, context.DeadlineExceeded
				default:
					resp.Header.Set("X-MBX-USED-WEIGHT-1M", v)
				}
				return resp, nil
			})
			r := resumeTrial(t, b)
			r.guard = b.guard
			r.now = b.now
			if r.counts["rate-halt"] != 1 || hit(r, demo.PathTime, nil) == nil {
				t.Fatal("halt lost")
			}
			for _, m := range []string{"DELETE", "POST"} {
				if r.charge(demo.DemoHost, m, demo.PathOrder, url.Values{"symbol": {"XAUUSDT"}, "reduceOnly": {"true"}}, true) == nil {
					t.Fatal("halt bypass")
				}
			}
			if done, why := r.terminal(); !done || !strings.Contains(why, "HANDOVER") {
				t.Fatal(why)
			}
		})
	}
}
func TestFundingPending(t *testing.T) {
	b, _ := fundingBook(t)
	if hit(b, demo.PathTime, nil) != nil {
		t.Fatal()
	}
	r := resumeTrial(t, b)
	r.guard = b.guard
	r.now = b.now
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- hit(b, demo.PathFundingRate+"?limit=64&symbol=XAUUSDT", func(*http.Request) (*http.Response, error) { close(entered); <-release; return fundingReply(12), nil })
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no dispatch")
	}
	if hit(r, demo.PathTime, nil) == nil || hit(r, demo.PathFundingInfo, nil) == nil {
		t.Fatal("concurrent dispatch")
	}
	close(release)
	if e := <-done; e != nil || b.inFlight() || b.counts["funding-unknown"] != 1 {
		t.Fatal(e)
	}
	if b.history[b.seq-1].Qty != "11" {
		t.Fatal("observed increase not retained")
	}
}
func TestFundingExact(t *testing.T) {
	b, _ := fundingBook(t)
	for _, s := range []string{"", "0", "201", "24", "64&limit=64", "18446744073709551616", "64&startTime=1", "64&symbol=BTCUSDT"} {
		if hit(b, demo.PathFundingRate+"?limit="+s+"&symbol=XAUUSDT", nil) == nil {
			t.Fatal(s)
		}
	}
	if b.counts["funding-unknown"] != 0 {
		t.Fatal()
	}
}
func TestFundingProcesses(t *testing.T) {
	wd, _ := os.Getwd()
	dir := t.TempDir()
	if e := os.Chdir(dir); e != nil {
		t.Fatal(e)
	}
	defer os.Chdir(wd)
	os.MkdirAll("run/proofs", 0700)
	put := func(raw []byte) string {
		h := digest(raw)
		if e := os.WriteFile(filepath.Join("run/proofs", h), raw, 0600); e != nil {
			t.Fatal(e)
		}
		return h
	}
	now := time.Date(2026, 12, 14, 6, 10, 0, 0, time.UTC)
	start := now.Add(-10 * time.Minute)
	policy, e := os.ReadFile("/Users/usagi/OpenBot/Shared/Transfers/qtrs-xau-ext-plan-001-final/POLICY.template.yaml")
	if e != nil {
		t.Fatal(e)
	}
	s := strings.NewReplacer("trading_enabled: false", "trading_enabled: true", "providers_enabled: false", "providers_enabled: true", "interactions_enabled: false", "interactions_enabled: true", "expected_leverage: 0", "expected_leverage: 3", "REQUIRED_FROM_S1", "CROSSED", "fx_rate_thb_per_usd: 0", "fx_rate_thb_per_usd: 32", "REQUIRED_RFC3339", start.Format(time.RFC3339), "REQUIRED_OWNER_SOURCE", "synthetic").Replace(string(policy))
	os.WriteFile("run/ext-r2.yaml", []byte(s), 0600)
	cfg, e := LoadConfig("run/ext-r2.yaml")
	if e != nil {
		t.Fatal(e)
	}
	if !guardPolicy(cfg) {
		t.Fatal("fixture policy invalid")
	}
	fx, _ := cfg.Risk.Capital.OwnerFX()
	fxraw, _ := json.Marshal(fx)
	raw, _ := os.ReadFile("/Users/usagi/OpenBot/Shared/Transfers/qtrs-xau-ext-plan-001-final/BINDINGS.proposed.json")
	var env struct {
		Service json.RawMessage `json:"service"`
	}
	json.Unmarshal(raw, &env)
	os.WriteFile("run/bindings.json", env.Service, 0600)
	exe, _ := os.Executable()
	binary, _ := os.ReadFile(exe)
	evidence := put([]byte("synthetic review/weight/config/quota"))
	var tunnel TunnelBinding
	tunnel.Helper = "/Users/usagi/OpenBot/Shared/Transfers/qtrs-demo-ext-plan-001-r6-final/serve-parent.zsh"
	tunnel.Version = "synthetic"
	tunnel.Binary = digest(binary)
	tunnel.Argv = []string{exe, "no-execution"}
	tunnel.ConfigDigest = evidence
	tunnel.QuotaProof = evidence
	tunnel.Origin = "https://example.invalid"
	tunnel.Upstream = "127.0.0.1:8787"
	tunnel.Path = "/interactions"
	tunnel.Launches = 1
	tunnel.NoInspection = true
	tunnel.NoUpdates = true
	tunnel.NoReconnect = true
	tunnel.NoOverage = true
	tunnel.StopSignal = "TERM"
	tunnel.WaitSeconds = 1
	tunnel.Destinations = append(tunnel.Destinations, struct {
		Host, Protocol, SNI                 string
		Port, Connections, KeepaliveSeconds int
	}{"example.invalid", "tls", "example.invalid", 443, 1, 30})
	traw, _ := json.Marshal(tunnel)
	book := filepath.Join(dir, "shared")
	g := RunGuard{Plan: approvedManifest, Book: book, Binary: digest(binary), Policy: "S1_BOUND", Bindings: digest(env.Service), Review: evidence, AccountRef: evidence, FXProof: put(fxraw), TunnelProof: put(traw), Origin: tunnel.Origin, Start: start, Until: start.Add(5 * time.Hour), TunnelExpiry: start.Add(5 * time.Hour), Weights: map[string]WeightProof{"synthetic": {Evidence: Evidence{evidence, start, start.Add(6 * time.Hour)}, Upper: 1, Minute: 1, Total: 1}}}
	report, e := os.ReadFile(s04Accept)
	if e != nil {
		t.Fatal(e)
	}
	if digest(report) != fundingAcceptance {
		t.Fatalf("the fixture policy text is not the one the code pins: %s", digest(report))
	}
	g.FundingAcceptance = put(report)
	g.FundingSource, g.FundingDependencies, g.FundingEgress = put([]byte("fixture source")), put([]byte("fixture dependencies")), put([]byte("fixture egress"))
	g.Weights[market.PublicHost+" GET "+demo.PathTime+" all"] = WeightProof{Evidence{evidence, start, g.Until}, 1, 900, 1000}
	g.Weights[demo.DemoHost+" GET "+demo.PathFundingInfo+" all"] = WeightProof{Evidence{evidence, start, g.Until}, 1, 900, 1000}
	raw, _ = json.Marshal(g)
	if err := os.WriteFile("receipt", raw, 0600); err != nil {
		t.Fatal(err)
	}
	b, e := openTrial(book, digest(raw), true, g.Until)
	if e != nil {
		t.Fatal(e)
	}
	b.now = func() time.Time { return now }
	if e = (&ExtTrial{book: b}).BindRun("receipt", "inventory", "run/bindings.json", ""); e != nil {
		t.Fatal(e)
	}
	req, _ := http.NewRequest("GET", "https://"+market.PublicHost+demo.PathTime, nil)
	if _, err := (rateTransport{fundingWire(func(*http.Request) (*http.Response, error) { return fundingReply(1), nil }), b, market.PublicHost}).RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 9; i++ {
		if hit(b, demo.PathFundingInfo, nil) != nil {
			t.Fatal(i)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.Command(exe, "-test.run=^TestFundingWorker$")
			cmd.Env = append(os.Environ(), "FUNDING_FIXTURE=yes", fmt.Sprintf("FUNDING_SIDE=%d", i))
			if out, e := cmd.CombinedOutput(); e != nil {
				t.Errorf("%v %s", e, out)
			}
		}()
	}
	wg.Wait()
	r := resumeTrial(t, b)
	if r.counts["observed"] != 11 || r.slots(now) != 10 {
		t.Fatal(r.counts)
	}
	if e := os.WriteFile("receipt", append(raw, ' '), 0600); e != nil {
		t.Fatal(e)
	}
	if (&ExtTrial{book: b}).BindRun("receipt", "inventory", "", "") == nil {
		t.Fatal("edited")
	}
}
func TestFundingWorker(t *testing.T) {
	if os.Getenv("FUNDING_FIXTURE") != "yes" {
		return
	}
	raw, err := os.ReadFile("receipt")
	if err != nil {
		t.Fatal(err)
	}
	var g RunGuard
	if json.Unmarshal(raw, &g) != nil {
		t.Fatal()
	}
	b, e := openTrial(g.Book, digest(raw), false, g.Until)
	if e != nil {
		t.Fatal(e)
	}
	b.now = func() time.Time { return g.Start.Add(10 * time.Minute) }
	if e = (&ExtTrial{book: b}).BindRun("receipt", "inventory", "run/bindings.json", ""); e != nil {
		t.Fatal(e)
	}
	switch os.Getenv("FUNDING_SIDE") {
	case "0":
		_ = hit(b, demo.PathFundingInfo, nil)
	case "1":
		_ = hit(b, demo.PathFundingRate+"?limit=64&symbol=XAUUSDT", nil)
	default:
		req, _ := http.NewRequest("GET", "https://"+market.PublicHost+demo.PathFundingRate+"?endTime=86400001&limit=24&startTime=1&symbol=XAUUSDT", nil)
		_, _ = (rateTransport{fundingWire(func(*http.Request) (*http.Response, error) { return fundingReply(1), nil }), b, market.PublicHost}).RoundTrip(req)
	}
}
func TestFundingHistoryGap(t *testing.T) {
	a := time.Unix(1000, 0)
	fill := a.Add(time.Minute)
	for i, h := range [][]time.Time{nil, {fill.Add(time.Minute)}, {a, a}, {a, a.Add(-time.Hour)}, {a, a.Add(2 * time.Hour)}} {
		if coversFunding(h, fill, time.Hour) {
			t.Fatal(i)
		}
	}
	if !coversFunding([]time.Time{a, a.Add(time.Hour)}, fill, time.Hour) {
		t.Fatal()
	}
}
func TestFundingResetAndCrash(t *testing.T) {
	b, n := fundingBook(t)
	if hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) { return fundingReply(12), nil }) != nil {
		t.Fatal()
	}
	*n = n.Add(time.Minute)
	if hit(b, demo.PathTime, nil) != nil {
		t.Fatal("valid minute reset")
	}
	if hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) { return fundingReply(0), nil }) == nil {
		t.Fatal("in-window decrease")
	}
	c, _ := fundingBook(t)
	if err := os.WriteFile(c.next(), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if hit(c, demo.PathTime, nil) == nil || !c.broken {
		t.Fatal("partial ledger")
	}
}

func TestFundingDurabilityAndDeadline(t *testing.T) {
	b, n := fundingBook(t)
	b.afterSync = func() error { return os.ErrInvalid }
	wire := fundingWire(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected wire"); return nil, nil })
	if hit(b, demo.PathFundingInfo, wire) == nil || !b.broken {
		t.Fatal("sync failure")
	}
	r := resumeTrial(t, b)
	r.guard = b.guard
	r.now = b.now
	if !r.inFlight() || hit(r, demo.PathTime, wire) == nil {
		t.Fatal("restart")
	}
	b, n = fundingBook(t)
	*n = b.until.Add(15 * time.Minute)
	if hit(b, demo.PathTime, wire) == nil || b.charge(demo.DemoHost, "DELETE", demo.PathOrder, url.Values{"symbol": {"XAUUSDT"}}, true) == nil {
		t.Fatal("late safety")
	}
}

func TestFundingTelemetryAndBinding(t *testing.T) {
	b, _ := fundingBook(t)
	if b.guard.validFundingAcceptance() {
		t.Fatal("missing pins")
	}
	if hit(b, demo.PathFundingRate+"?limit=64&symbol=XAUUSDT", nil) == nil {
		t.Fatal("no baseline")
	}
	if err := hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) {
		r := fundingReply(1)
		r.Header.Set("X-MBX-ORDER-COUNT-10S", "2")
		return r, nil
	}); err == nil || b.counts["rate-halt"] != 1 {
		t.Fatal("competing orders")
	}
	b, _ = fundingBook(t)
	_ = hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) {
		r := fundingReply(1)
		r.StatusCode = 429
		r.Header.Set("Retry-After", "10")
		return r, nil
	})
	if _, why := b.terminal(); !strings.Contains(why, "429 retry-after=10") {
		t.Fatal(why)
	}
	req, _ := http.NewRequest("GET", "https://"+market.PublicHost+demo.PathFundingRate+"?endTime=86400001&limit=24&startTime=1&symbol=XAUUSDT", nil)
	if _, err := (rateTransport{fundingWire(func(*http.Request) (*http.Response, error) { t.Fatal("cross host"); return nil, nil }), b, market.PublicHost}).RoundTrip(req); err == nil {
		t.Fatal("halt")
	}
}

func TestFundingHaltOwnedProtection(t *testing.T) {
	b, _ := fundingBook(t)
	if err := b.add(trialEvent{Kind: "entry", ID: "entry", Qty: "0.014", Side: "BUY"}); err != nil {
		t.Fatal(err)
	}
	stop := demo.OrderRequest{ClientOrderID: "native-stop", Type: "STOP_MARKET", Side: "SELL", Quantity: "0.014", StopPrice: "3700", ReduceOnly: true}
	if err := b.place(stop); err != nil {
		t.Fatal(err)
	}
	if err := b.ack(stop, demo.OrderReport{OrderID: 23, ClientOrderID: stop.ClientOrderID, Symbol: "XAUUSDT"}); err != nil {
		t.Fatal(err)
	}
	_ = hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) { r := fundingReply(1); r.StatusCode = 418; return r, nil })
	r := resumeTrial(t, b)
	r.guard = b.guard
	r.now = b.now
	done, why := r.terminal()
	for _, v := range []string{"native-stop:venue=23", "trigger=3700", "0.014", "UNKNOWN", "418"} {
		if !done || !strings.Contains(why, v) {
			t.Fatal(why)
		}
	}
	if !r.active || r.place(stop) == nil || r.counts["cancel"] != 0 || r.counts["flat"] != 0 {
		t.Fatal(r.counts)
	}
}
