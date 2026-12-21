package mvp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"qtrs/internal/demo"
)

// Override only the named response. All remaining calls use the shared
// synthetic venue, including signature verification and account inventory.
func xauProxy(t *testing.T, h *synthHarness, change func(string, map[string]any) any) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case demo.PathAccountV3, demo.PathAccountV2, demo.PathPremiumIndex, demo.PathFundingInfo, demo.PathFundingRate:
		default:
			h.svc.Venue.serve(w, r)
			return
		}
		rr := httptest.NewRecorder()
		h.svc.Venue.serve(rr, r)
		if rr.Code != 200 {
			w.WriteHeader(rr.Code)
			return
		}
		var body map[string]any
		if r.URL.Path != demo.PathFundingInfo && r.URL.Path != demo.PathFundingRate {
			if e := json.Unmarshal(rr.Body.Bytes(), &body); e != nil {
				t.Error(e)
				return
			}
		}
		if replacement := change(r.URL.Path, body); replacement != nil {
			if e := json.NewEncoder(w).Encode(replacement); e != nil {
				t.Error(e)
			}
		} else {
			_, _ = w.Write(rr.Body.Bytes())
		}
	}))
	t.Cleanup(srv.Close)
	c, e := demo.NewSyntheticLoopbackClient(srv.URL)
	if e != nil {
		t.Fatal(e)
	}
	if _, _, e = c.SyncClock(context.Background()); e != nil {
		t.Fatal(e)
	}
	h.svc.Process.client = c
}
func TestXAUR2BalanceReceipt(t *testing.T) {
	for _, mode := range []string{"absent", "old", "invalid", "slow", "backwards"} {
		t.Run(mode, func(t *testing.T) {
			h := newSynthHarness(t, ScenarioNominal, nil)
			defer h.stop()
			at := h.now()
			xauProxy(t, h, func(path string, obj map[string]any) any {
				if path != demo.PathAccountV3 && path != demo.PathAccountV2 {
					return nil
				}
				switch mode {
				case "absent":
					delete(obj, "updateTime")
				case "old":
					obj["updateTime"] = 1
				case "invalid":
					obj["availableBalance"] = "NaN"
				case "slow":
					h.clock.Add(int64(6 * time.Second))
				case "backwards":
					h.clock.Add(-int64(time.Second))
				}
				return obj
			})
			in, e := h.svc.Process.capitalInputs(context.Background())
			if mode == "absent" || mode == "old" {
				if e != nil || !in.ReadAtUTC.Equal(at) {
					t.Fatal(in.ReadAtUTC, e)
				}
				if validReceipt(at, at, at.Add(4*time.Minute), 3*time.Minute) || validReceipt(at, at.Add(time.Second), at, 3*time.Minute) {
					t.Fatal("stale or future accepted")
				}
			} else if e == nil {
				t.Fatal("unusable read accepted")
			}
		})
	}
}
func TestXAUR2DemoTerms(t *testing.T) {
	for _, mode := range []string{"valid", "foreign", "missing", "boundary", "missing-history", "wrong-history", "changed"} {
		t.Run(mode, func(t *testing.T) {
			h := newSynthHarness(t, ScenarioNominal, nil)
			defer h.stop()
			at := h.now()
			xauProxy(t, h, func(path string, obj map[string]any) any {
				switch path {
				case demo.PathPremiumIndex:
					if mode == "foreign" {
						obj["symbol"] = "BTCUSDT"
					}
					if mode == "boundary" {
						obj["nextFundingTime"] = at.UnixMilli()
					}
					if mode == "changed" {
						obj["nextFundingTime"] = at.Add(time.Hour).UnixMilli()
					}
					return obj
				case demo.PathFundingInfo:
					if mode == "missing" {
						return []any{}
					}
					if mode == "changed" {
						return []any{map[string]any{"symbol": "XAUUSDT", "fundingIntervalHours": 1, "adjustedFundingRateCap": "0.01", "adjustedFundingRateFloor": "-0.02"}}
					}
				case demo.PathFundingRate:
					if mode == "missing-history" {
						return []any{}
					}
					if mode == "wrong-history" {
						return []any{map[string]any{"symbol": "BTCUSDT", "fundingRate": "0", "fundingTime": at.UnixMilli()}}
					}
				}
				return nil
			})
			ctx := context.Background()
			in, e := h.svc.Process.capitalInputs(ctx)
			if e != nil {
				t.Fatal(e)
			}
			s := in.Funding
			if mode == "missing" || mode == "foreign" || mode == "boundary" {
				if s.ReadOK || s.SettledEvidenceKnown {
					t.Fatal("invalid execution evidence")
				}
				if _, err := s.PlannedSettlements(at, at.Add(4*time.Hour)); err == nil {
					t.Fatal("admission allowed")
				}
				return
			}
			if !s.ReadOK || s.Plane != "DEMO" || s.Symbol != "XAUUSDT" || !s.ReceiptUTC.Equal(at) || len(s.SettlementHistory) != 0 {
				t.Fatal(s)
			}
			if mode == "changed" {
				n, err := s.PlannedSettlements(at, at.Add(4*time.Hour))
				if err != nil || n != 4 || s.CapRateBps != 200 {
					t.Fatal(s, n, err)
				}
				return
			}
			h.rt.episode = EpisodeAnchor{Active: true, Symbol: "XAUUSDT", FirstProvenFillUTC: at.Add(-time.Hour)}
			s = h.rt.schedule(ctx, at, 3*time.Hour)
			if mode == "valid" {
				if !s.ReadOK || !s.HistoryReceiptUTC.Equal(at) || len(s.SettlementHistory) == 0 || s.SettledEvidenceKnown {
					t.Fatal(s)
				}
			} else if s.ReadOK || s.SettledEvidenceKnown {
				t.Fatal("missing count treated as known")
			}
		})
	}
}
