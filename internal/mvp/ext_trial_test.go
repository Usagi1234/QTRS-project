package mvp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"qtrs/internal/demo"
	"strings"
	"sync"
	"testing"
	"time"
)

func trialTest(t *testing.T) *trialBook {
	t.Helper()
	b, err := openTrial(filepath.Join(t.TempDir(), "book"), strings.Repeat("a", 64), true, time.Now().Add(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func resumeTrial(t *testing.T, b *trialBook) *trialBook {
	t.Helper()
	r, err := openTrial(b.dir, b.id, false, b.until)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func TestExtMechanicalRestart(t *testing.T) {
	b := trialTest(t)
	ctx := context.Background()
	for _, phase := range []string{"long", "short"} {
		h := newSynthHarness(t, ScenarioNominal, nil)
		if err := b.advance(phase); err != nil {
			t.Fatal(err)
		}
		if err := b.bind(h.svc.Process); err != nil {
			t.Fatal(err)
		}
		h.command("/start")
		h.stepUntil(3, "protected", filledAndProtected)
		h.command("/stop")
		if !filledAndProtected(h.status()) {
			t.Fatal("stop lost protection")
		}
		if phase == "short" {
			if err := b.advance("recovery"); err != nil {
				t.Fatal(err)
			}
			b = resumeTrial(t, b)
			h = newSynthHarness(t, ScenarioNominal, h)
			if err := b.bind(h.svc.Process); err != nil {
				t.Fatal(err)
			}
			if b.admit() {
				t.Fatal("restart reopened admission")
			}
		}
		if err := b.finish(ctx, h.rt); err != nil {
			t.Fatalf("finish %s: %v; %v %+v", phase, err, h.svc.Venue.Mutations(), b.history)
		}
		if len(h.svc.Venue.Mutations()) != 6 || len(h.svc.Venue.OpenConditional()) != 0 || h.svc.Venue.Position() != 0 {
			t.Fatal(h.svc.Venue.Mutations())
		}
		h.stop()
	}
	if b.counts["wire"] != 12 || b.counts["cancel"] != 4 || b.advance("preflight") != nil || b.admit() {
		t.Fatal(b.counts)
	}
}
func TestExtLimits(t *testing.T) {
	b := trialTest(t)
	entry := demo.OrderRequest{Type: "MARKET", Quantity: "0.001", Side: "BUY", ClientOrderID: "e"}
	if b.place(entry) == nil || b.advance("long") != nil {
		t.Fatal("setup")
	}
	if b.place(entry) != nil || b.place(entry) == nil {
		t.Fatal("slot")
	}
	safety := demo.OrderRequest{Type: "MARKET", Quantity: "0.001", Side: "SELL", ReduceOnly: true}
	for i := 1; i < 60; i++ {
		safety.ClientOrderID = fmt.Sprintf("exit-%d", i)
		if err := b.place(safety); err != nil {
			t.Fatal(i, err)
		}
		if i == 48 {
			b = resumeTrial(t, b)
		}
	}
	if b.place(safety) == nil || b.counts["wire"] != 60 {
		t.Fatal("hard cap")
	}
	b = trialTest(t)
	if b.advance("long") != nil {
		t.Fatal("phase")
	}
	b.counts["wire"] = 35
	if b.place(entry) == nil {
		t.Fatal("insufficient reserve")
	}
	for k, n := range map[string]int{"demo": 12000, "public": 3000, "sql": 20000, "write": 10000, "audit": 3000, "ws": 8} {
		b.counts[k] = n - 1
		if b.reserve(k) != nil || b.reserve(k) == nil {
			t.Fatal(k)
		}
	}
}
func TestExtNoForeignCancel(t *testing.T) {
	for _, mode := range []string{"prefix", "number", "family", "position"} {
		t.Run(mode, func(t *testing.T) {
			b := trialTest(t)
			h := newSynthHarness(t, ScenarioNominal, nil)
			if b.advance("long") != nil || b.bind(h.svc.Process) != nil {
				t.Fatal("bind")
			}
			h.command("/start")
			h.stepUntil(3, "native stop", filledAndProtected)
			id := h.entryID() + "-stop"
			a := b.owned[id]
			switch mode {
			case "prefix":
				id = "qtrs-long-1234567891234567890-stop"
			case "number":
				a.Number++
				b.owned[id] = a
			case "family":
				a.Algo = false
				b.owned[id] = a
			case "position":
				if b.position(VenuePosition{Side: SideShort, BaseQty: 1}) == nil {
					t.Fatal("foreign")
				}
			}
			if h.svc.Process.venue.CancelOrder(context.Background(), id) == nil || len(h.svc.Venue.Mutations()) != 3 {
				t.Fatal(h.svc.Venue.Mutations())
			}
		})
	}
}
func TestExtUsageRestart(t *testing.T) {
	t.Setenv(testKeyEnv, testKeyValue)
	b := trialTest(t)
	if err := b.add(trialEvent{Kind: "preflight"}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"gpt", "claude"} {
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
		if _, err = p.ProposeEntry(context.Background(), testBrief(t)); err != nil {
			t.Fatal(kind, err)
		}
		if stub.LastBody["temperature"] != nil || stub.LastBody["service_tier"] == nil {
			t.Fatal("framing")
		}
		if _, err = p.ProposeEntry(context.Background(), testBrief(t)); err == nil {
			t.Fatal("preflight duplicated")
		}
		b = resumeTrial(t, b)
	}
	// EXT-R4-03: the charged, settled usage of two paid calls is NOT the AI
	// admission prerequisite any more. The stage advances only once each
	// provider's validated preflight PASS is persisted, and the charge alone
	// must be refused.
	if b.counts["usage"] != 2 || b.advance("ai") == nil {
		t.Fatal("two charged calls alone still admitted the AI stage", b.counts)
	}
	for _, k := range []string{"gpt", "claude"} {
		if err := b.preflightPass(k); err != nil {
			t.Fatal("a validated preflight pass could not be recorded", k, err)
		}
		if b.preflightPass(k) == nil {
			t.Fatal("a second pass of the same provider was recorded", k)
		}
		b = resumeTrial(t, b)
	}
	if b.counts["pass-gpt"] != 1 || b.counts["pass-claude"] != 1 || b.advance("ai") != nil {
		t.Fatal(b.counts)
	}
	for i := 1; i < 12; i++ {
		for _, k := range []string{"gpt", "claude"} {
			if b.paid(k) != nil || b.usage(k, 6000) != nil {
				t.Fatal(i)
			}
		}
	}
	if resumeTrial(t, b).paid("claude") == nil {
		t.Fatal("paid cap")
	}
}
func TestExtUnknownSpendAndCompetingWriter(t *testing.T) {
	b := trialTest(t)
	if b.add(trialEvent{Kind: "preflight"}) != nil {
		t.Fatal("phase")
	}
	stale := resumeTrial(t, b)
	if b.paid("gpt") != nil || b.usage("gpt", 0) == nil || resumeTrial(t, b).paid("claude") == nil || stale.paid("claude") == nil {
		t.Fatal("ambiguity")
	}
	if _, err := openTrial(b.dir, strings.Repeat("b", 64), false, b.until); err == nil {
		t.Fatal("pin")
	}
	if _, err := openTrial(b.dir, b.id, true, b.until); err == nil {
		t.Fatal("reset")
	}
}
func TestExtConcurrentCap(t *testing.T) {
	b := trialTest(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = b.reserve("ws") }()
	}
	wg.Wait()
	if resumeTrial(t, b).counts["ws"] != 8 {
		t.Fatal(b.counts)
	}
}
func TestExtRecordingBoundaries(t *testing.T) {
	raw, err := os.ReadFile("../../migrations/drafts/0005_demo_mvp_draft.sql")
	if err != nil {
		t.Fatal(err)
	}
	// 24 statements since the asset change: the twelve original tables and
	// their indexes, plus demo_position_episodes and its session index.
	ops, err := trialDDL(raw)
	if err != nil || len(ops) != 24 {
		t.Fatalf("pinned DDL: %d statements, %v", len(ops), err)
	}
	if _, err = trialDDL(append(raw, ' ')); err == nil {
		t.Fatal("unpinned DDL")
	}
	var wire bytes.Buffer
	l := &trialLoss{w: &wire, r: strings.NewReader("reply")}
	l.armed.Store(true)
	q := []byte("Q\x00\x00\x00\x0bcommit\x00")
	if _, err = l.Write(q); err != nil || !bytes.Equal(q, wire.Bytes()) {
		t.Fatal("commit not sent")
	}
	_, err = l.Read(make([]byte, 10))
	if err != io.ErrUnexpectedEOF || ClassifyCommit(err) != CommitUnknown {
		t.Fatal(err)
	}
	s := &trialSQL{book: trialTest(t), failAudit: true}
	if _, err = s.Exec(context.Background(), "INSERT INTO demo_audit_events"); err != errTrial {
		t.Fatal("fault missed")
	}
}
