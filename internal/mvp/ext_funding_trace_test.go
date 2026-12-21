package mvp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"qtrs/internal/demo"
	"qtrs/internal/market"
	"strings"
	"testing"
	"time"
)

// Synthetic engine execution with explicit SQL-free schedule reads. A synthetic
// credential is accepted only by the in-memory handler.
func TestFundingCallerTrace(t *testing.T) {
	b, n := fundingBook(t)
	base := b.guard.Start
	*n = base.Add(time.Minute)
	b.guard.Start = base
	b.phase = "setup"
	ctx := context.Background()
	wall := *n
	simulated := func() time.Time { return wall.Add(n.Sub(base.Add(time.Minute))) }
	cfg := freshConfig(t)
	*cfg.Account.ExpectedLeverage = 3
	cfg.Account.ExpectedMarginType = "CROSSED"
	venue, e := NewSyntheticVenue(cfg, ScenarioNominal, simulated)
	if e != nil {
		t.Fatal(e)
	}
	defer venue.Close()
	client, e := demo.NewSyntheticLoopbackClient(venue.BaseURL())
	if e != nil {
		t.Fatal(e)
	}
	pub := market.NewPublicClient()
	count := 0
	fixture := fundingWire(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("X-MBX-USED-WEIGHT-1M", "1")
		if req.Method == "POST" {
			w.Header().Set("X-MBX-ORDER-COUNT-10S", "1")
			w.Header().Set("X-MBX-ORDER-COUNT-1M", "1")
		}
		p := req.URL.Path
		if p == demo.PathFundingInfo || p == demo.PathFundingRate {
			count++
			t.Logf("slot=%02d T+%ds %s %s %s limit=%s", count, int(n.Sub(base).Seconds()), b.phase, req.Host, p, req.URL.Query().Get("limit"))
		}
		switch p {
		case demo.PathCommissionRate:
			fmt.Fprint(w, `{"symbol":"XAUUSDT","makerCommissionRate":"0.0001","takerCommissionRate":"0.0004"}`)
		case demo.PathLeverageBracket:
			fmt.Fprint(w, `[{"symbol":"XAUUSDT","brackets":[{"initialLeverage":10,"notionalCap":10000}]}]`)
		case market.PathOpenInterestHist:
			fmt.Fprintf(w, `[{"symbol":"XAUUSDT","sumOpenInterest":"10","sumOpenInterestValue":"37000","timestamp":%d}]`, simulated().UnixMilli())
		case market.PathExchangeInfo:
			if req.Host == market.PublicHost {
				fmt.Fprint(w, `{"symbols":[{"symbol":"XAUUSDT","contractType":"TRADIFI_PERPETUAL","baseAsset":"XAU","quoteAsset":"USDT","status":"TRADING"}]}`)
			} else {
				venue.serve(w, req)
			}
		case demo.PathFundingRate:
			fmt.Fprintf(w, `[{"symbol":"XAUUSDT","fundingTime":%d,"fundingRate":"0.0001"}]`, simulated().Truncate(8*time.Hour).UnixMilli())
		default:
			venue.serve(w, req)
		}
		return w.Result(), nil
	})
	attach := func(host string) fundingWire {
		return func(req *http.Request) (*http.Response, error) {
			req.URL.Scheme = "https"
			req.URL.Host = host
			req.Host = host
			q := req.URL.Query()
			if req.GetBody != nil {
				r, _ := req.GetBody()
				raw, _ := io.ReadAll(r)
				r.Close()
				q, _ = url.ParseQuery(string(raw))
			}
			sym := q.Get("symbol")
			if sym == "" {
				sym = "all"
			}
			k := strings.TrimSpace(host + " " + req.Method + " " + req.URL.Path + " " + sym + " " + q.Get("limit"))
			if req.URL.Path != demo.PathFundingRate {
				v := int64(5)
				if req.URL.Path == demo.PathOpenOrders || req.URL.Path == demo.PathOpenAlgoOrders {
					v = 1
					if sym == "all" {
						v = 40
					}
				}
				b.guard.Weights[k] = WeightProof{Evidence{strings.Repeat("a", 64), base, b.until}, v, 900, 9999}
			}
			res, err := (rateTransport{fixture, b, host}).RoundTrip(req)
			if err != nil {
				t.Log("refused", k, err)
			}
			return res, err
		}
	}
	client.SetTrialTransport(attach(demo.DemoHost), nil)
	pub.SetTrialTransport(attach(market.PublicHost), nil)
	inv, e := b.inventory(ctx, client, pub)
	if e != nil || !inv.Public || !inv.Funding || count != 2 {
		t.Fatal(inv, e, count, b.counts, b.history[len(b.history)-1])
	}
	bars, e := NewPublicBars(pub, "XAUUSDT", "15m", simulated)
	if e != nil {
		t.Fatal(e)
	}

	var schedule executionFunding
	var h *synthHarness
	attachProcess := func() {
		venue = h.svc.Venue
		simulated = h.now
		bars.now = h.now
		h.rt.observe = bars.Observations
		c := h.svc.Process.client
		g := b.guard
		b.guard = nil
		if err := b.bind(h.svc.Process); err != nil {
			t.Fatal(err)
		}
		b.guard = g
		b.wsMatched = true
		c.SetTrialTransport(attach(demo.DemoHost), nil)
		schedule = executionFunding{h.svc.Process}
	}
	step := func(active bool) {
		if active {
			h.clock.Add(int64(30 * time.Second))
			*n = n.Add(30 * time.Second)
			h.rt.episode.Active = true
			if s := schedule.FundingScheduleRead(ctx, h.now(), 4*time.Hour); !s.ReadOK || len(s.SettlementHistory) == 0 {
				t.Fatal("history", b.counts)
			}
		}
		rep, e := h.rt.Step(ctx)
		if e != nil {
			t.Fatal(e)
		}
		t.Log(b.phase, rep.Action, rep.Detail, venue.Position(), len(venue.OpenConditional()))
		if b.phase == "long" && venue.Position() <= 0 || b.phase != "long" && venue.Position() >= 0 || len(venue.OpenConditional()) != 2 {
			t.Fatal("protection", h.rt.Actions, b.counts)
		}
	}
	b.counts["N2c-ok"] = 1
	for i, phase := range []string{"long", "short"} {
		*n = base.Add(time.Duration(60+i*30) * time.Minute)
		if e = b.advance(phase); e != nil {
			t.Fatal(e)
		}
		h = newSynthHarness(t, ScenarioNominal, nil)
		attachProcess()
		h.command("/start")
		step(false)
		fill := h.now()
		h.rt.episode.FirstProvenFillUTC = fill
		step(true)
		if i == 1 {
			if e = b.advance("recovery"); e != nil {
				t.Fatal(e)
			}
			g := b.guard
			b = resumeTrial(t, b)
			b.guard = g
			b.now = func() time.Time { return *n }
			b.mono = b.now
			h = newSynthHarness(t, ScenarioNominal, h)
			attachProcess()
			h.rt.episode.FirstProvenFillUTC = fill
			step(true)
			if count != 15 || b.slots(*n) != 8 {
				t.Fatal(count, b.slots(*n))
			}
			// Stress one more management cycle before closeout with the position still protected.
			step(true)
			if count != 17 || b.slots(*n) != 10 || b.guardAdmission() || !b.active || b.counts["rate-halt"] != 0 {
				t.Fatal("11th dispatch or unsafe cap", count, b.counts)
			}
			if done, why := b.terminal(); !done || !strings.Contains(why, "funding budget") {
				t.Fatal(why)
			}
			t.Log("additional recovery cycle: funding cap, no new risk, INCOMPLETE")
		}
		if e := b.finish(ctx, h.rt); e != nil {
			t.Fatal("finish", e, b.counts)
		}
		if venue.Position() != 0 || len(venue.OpenConditional()) != 0 {
			t.Fatal("not flat")
		}
		if _, err := b.inventory(ctx, client, pub); err != nil {
			t.Fatal("flat read", err)
		}
		t.Log("closeout inventory", phase, count)
		h.stop()
	}
}
