package mvp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func syntheticCounters(t *testing.T, g *RunGuard, framing int, split string) {
	t.Helper()
	if err := os.MkdirAll("run/proofs", 0700); err != nil {
		t.Fatal(err)
	}
	put := func(v any) string {
		raw, e := json.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		h := digest(raw)
		if e = os.WriteFile(filepath.Join("run/proofs", h), raw, 0600); e != nil {
			t.Fatal(e)
		}
		return h
	}
	var vocab [][]byte
	for i := 0; i < 256; i++ {
		vocab = append(vocab, []byte{byte(i)})
	}
	vocab = append(vocab, []byte("th"), []byte("the"), []byte("he"))
	g.Providers = map[string]ProviderProof{}
	for k, m := range map[string]string{"gpt": "gpt-6.2-sol", "claude": "claude-sonnet-5-5"} {
		p := ProviderProof{Evidence: Evidence{put("synthetic price " + m), g.Start, g.Until}, Tokenizer: g.Binary, Model: m, Vocabulary: put(vocab), Entitlement: put("synthetic entitlement " + m), Framing: framing, MaxOutput: 1200, NanoUSDPerToken: 10000}
		p.Contract = put(tokenContract{counterAlgorithm, m, g.Binary, p.Vocabulary, p.Digest, p.Entitlement, put("synthetic framing " + m), split, p.AsOf, p.Expires, framing, 1200, 10000})
		g.Providers[k] = p
	}
}

func TestGuardXAULiveBodies(t *testing.T) {
	base := testBrief(t)
	wd, e := os.Getwd()
	if e != nil {
		t.Fatal(e)
	}
	if e = os.Chdir(t.TempDir()); e != nil {
		t.Fatal(e)
	}
	defer func() {
		if e := os.Chdir(wd); e != nil {
			t.Fatal(e)
		}
	}()
	t.Setenv(testKeyEnv, testKeyValue)
	for _, kind := range []string{"gpt", "claude"} {
		t.Run(kind, func(t *testing.T) {
			b, now := guardedFixture(t)
			g := b.guard
			g.Binary = digest([]byte("test binary"))
			b.phase = "preflight"
			model, wire := "gpt-6.2-sol", ProviderOpenAI
			raw := `{"model":"gpt-6.2-sol","service_tier":"default",` + openAIReply(`{"action":"NO_TRADE","confidence":0.5}`, `{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}`)[1:]
			if kind == "claude" {
				model, wire = "claude-sonnet-5-5", ProviderAnthropic
				raw = `{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"{\"action\":\"NO_TRADE\",\"confidence\":0.5}"}],"stop_reason":"end_turn","usage":{"service_tier":"standard","speed":"standard","input_tokens":100,"output_tokens":20}}`
			}
			stub := newProviderStub(t, raw)
			p, err := newHTTPProviderForTestBase(stub.srv.URL, kind, wire, model, testKeyEnv)
			if err != nil {
				t.Fatal(err)
			}
			p.trial = b
			p.MaxOutputTokens = 1200
			p.MaxUSDPerToken = 0.00001
			brief := base
			brief.Symbol = "XAUUSDT"
			brief.Instrument = InstrumentContextFor(brief.Symbol, now)
			ctx := context.Background()
			deny := func() {
				t.Helper()
				if _, e := p.ProposeEntry(ctx, brief); e == nil || stub.Calls != 0 || b.counts[kind] != 0 || b.pending != "" {
					t.Fatal("unexpected charge or wire")
				}
			}
			deny()
			syntheticCounters(t, g, 4799, "(?s).+")
			if !g.loadCounters(now) {
				t.Fatal("load overflow fixture")
			}
			deny()
			syntheticCounters(t, g, 20, "[a-z]+")
			if !g.loadCounters(now) {
				t.Fatal("load incomplete segmentation fixture")
			}
			deny()
			for _, field := range []string{"model", "price", "expiry", "vocab", "algorithm", "framing", "overflow"} {
				syntheticCounters(t, g, 20, "(?s).+")
				q := g.Providers[kind]
				switch field {
				case "model":
					q.Model = "unknown"
				case "price":
					q.NanoUSDPerToken = 9999
				case "expiry":
					q.Expires = now
				case "vocab":
					q.Vocabulary = digest(nil)
				case "algorithm":
					q.Contract = q.Digest
				case "framing":
					q.Framing++
				case "overflow":
					q.Framing = int(^uint(0) >> 1)
				}
				g.Providers[kind] = q
				if g.loadCounters(now) {
					t.Fatal(field)
				}
				deny()
			}
			syntheticCounters(t, g, 20, "(?s).+")
			if !g.loadCounters(now) {
				t.Fatal("valid counter")
			}
			if n, ok := g.Providers[kind].counter.count("thethe"); !ok || n != 2 {
				t.Fatal("ranked merges", n)
			}
			receipt, _ := json.Marshal(g)
			call := func() {
				t.Helper()
				if _, e := p.ProposeEntry(ctx, brief); e != nil {
					t.Fatal(e)
				}
			}
			call()
			if kind == "gpt" {
				options, _ := stub.LastBody["prompt_cache_options"].(map[string]any)
				if options["mode"] != "explicit" {
					t.Error("implicit caching allowed")
				}
				for _, key := range []string{"cached_tokens", "cache_write_tokens"} {
					bad := strings.Replace(raw, `"prompt_tokens":120`, `"prompt_tokens":120,"prompt_tokens_details":{"`+key+`":1}`, 1)
					if p.trialUsage([]byte(bad), RawResponse{UsageReported: true}, 4800) {
						t.Error("accepted", key)
					}
				}
				delete(stub.LastBody, "prompt_cache_options")
				old, err := json.Marshal(stub.LastBody)
				if err != nil || g.liveBound(now, kind, model, old) != 0 {
					t.Error("implicit template accepted")
				}
			}
			b.phase = "ai"
			b.aiEnd = b.until
			brief.DataAgeMS++
			call()
			brief.AsOfUTC = now.Format(time.RFC3339Nano)
			brief.LastClose = 3500.5
			age := int64(33)
			brief.MarkPriceAgeMS = &age
			brief.MarkPrice = &brief.LastClose
			call()
			brief.OpenPosition = &BriefPosition{Side: "LONG", BaseQuantity: .014, EntryPrice: 3500}
			stub.Reply = strings.ReplaceAll(raw, "NO_TRADE", "CLOSE")
			if answer, e := p.ReviewPosition(ctx, brief); e != nil || answer.Action != "CLOSE" {
				t.Fatal(e)
			}
			after, _ := json.Marshal(g)
			if string(after) != string(receipt) || stub.Calls != 4 || b.counts[kind] != 4 || b.counts["usage"] != 4 {
				t.Fatal("receipt or accounting", b.counts)
			}
			b.now = func() time.Time { return g.Until }
			if _, e := p.ReviewPosition(ctx, brief); e == nil || stub.Calls != 4 || b.counts[kind] != 4 {
				t.Fatal("expired")
			}
			b.now = func() time.Time { return now }
			stub.Reply = strings.NewReplacer("prompt_tokens\":120", "prompt_tokens\":4700", "total_tokens\":150", "total_tokens\":4730", "input_tokens\":100", "input_tokens\":4700").Replace(raw)
			if _, e := p.ProposeEntry(ctx, brief); e == nil || b.pending != kind || stub.Calls != 5 || b.counts[kind] != 5 {
				t.Fatal("contradictory usage settled")
			}
			if _, e := p.ProposeEntry(ctx, brief); e == nil || stub.Calls != 5 || b.counts[kind] != 5 {
				t.Fatal("retry after contradiction")
			}
		})
	}
}
