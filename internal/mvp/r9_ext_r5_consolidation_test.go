package mvp

// QTRS-DEMO-EXT-PLAN-001/r5 consolidation regressions.
//
// Each test here pins one of the six counterexamples of the r4 independent
// review at the boundary the review named. The reviewer's own probes are kept
// byte-identical in reviewer_ext_r4_independent_test.go and are NOT edited;
// these tests assert the stronger, explicit properties the fixes must hold.
//
// Nothing in this file reaches a real venue, provider, Discord object or
// network endpoint: every request is locally signed harness traffic or an
// in-process stub.

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// EXT-R4-05. The promised protocol-body allowance is a PACKAGE ceiling, so it
// must be spent in the book and must not come back when the receiver does. A
// second, process-equivalent receiver resuming the same book serves no body at
// all, yet still answers with a bare HTTP status: the endpoint never promises
// to stop answering HTTP.
func TestExtR5ProtocolAllowanceIsPersistentAndStillAnswers(t *testing.T) {
	b := trialTest(t)
	bodies := make([]int, 2)
	statuses := make([]int, 2)
	for generation := 0; generation < 2; generation++ {
		h := newDiscordHarness(t)
		h.recv.ctl.trial = resumeTrial(t, b)
		for i := 0; i < extProtocolAllowance; i++ {
			w := h.post(`{"type":1}`, func(r *http.Request) {
				r.Header.Set("X-Signature-Ed25519", strings.Repeat("00", 64))
			})
			if w.Body.Len() > 0 {
				bodies[generation]++
			}
			if w.Code == http.StatusUnauthorized {
				statuses[generation]++
			}
		}
	}
	live := resumeTrial(t, b)
	live.mu.Lock()
	if err := live.syncLocked(); err != nil {
		live.mu.Unlock()
		t.Fatalf("resyncing the package book failed: %v", err)
	}
	spent := live.counts["protocol"]
	live.mu.Unlock()

	t.Logf("bodies per generation=%v refusal statuses per generation=%v book protocol=%d ceiling=%d",
		bodies, statuses, spent, extProtocolAllowance)
	if bodies[0] != extProtocolAllowance {
		t.Fatalf("the first receiver served %d bodies, want the whole declared allowance %d",
			bodies[0], extProtocolAllowance)
	}
	if bodies[1] != 0 {
		t.Fatalf("a restarted receiver served %d more bodies: the allowance is not persistent", bodies[1])
	}
	if spent != extProtocolAllowance {
		t.Fatalf("the book charged %d protocol answers, want %d", spent, extProtocolAllowance)
	}
	if statuses[0] != extProtocolAllowance || statuses[1] != extProtocolAllowance {
		t.Fatalf("the endpoint stopped answering HTTP after the allowance: %v", statuses)
	}
}

// EXT-R4-05. A VERIFIED, in-scope interaction is charged to the Discord family
// before it is answered, so it must neither consume nor be silenced by the
// separate unauthenticated allowance. With the protocol family deliberately
// exhausted, the Owner's own command is still answered with a real body.
func TestExtR5AuthenticatedRepliesAreSeparateFromTheProtocolAllowance(t *testing.T) {
	b := trialTest(t)
	h := newDiscordHarness(t)
	h.recv.ctl.trial = resumeTrial(t, b)
	for i := 0; i < extProtocolAllowance; i++ {
		h.post(`{"type":1}`, func(r *http.Request) {
			r.Header.Set("X-Signature-Ed25519", strings.Repeat("00", 64))
		})
	}
	h.recv.mu.Lock()
	unauth := h.recv.ProtocolRefusals
	h.recv.mu.Unlock()

	d := h.cfg.Discord
	body := interactionBody("ext-r5-status-1", "status", d.OwnerUserID, d.ChannelID, d.GuildID, d.ApplicationID)
	w := h.post(body, nil)

	h.recv.mu.Lock()
	after, billed := h.recv.ProtocolRefusals, h.recv.BilledRefusals
	h.recv.mu.Unlock()
	live := resumeTrial(t, b)
	live.mu.Lock()
	_ = live.syncLocked()
	discord, protocol := live.counts["discord"], live.counts["protocol"]
	live.mu.Unlock()

	t.Logf("verified reply status=%d bytes=%d protocol refusals %d->%d billed=%d book discord=%d protocol=%d",
		w.Code, w.Body.Len(), unauth, after, billed, discord, protocol)
	if w.Code != http.StatusOK || w.Body.Len() == 0 {
		t.Fatal("an authenticated, charged command reply was silenced by the unauthenticated allowance")
	}
	if after != unauth {
		t.Fatal("an authenticated reply consumed the separate unauthenticated allowance")
	}
	if discord == 0 {
		t.Fatal("the authenticated reply was not charged to the Discord family")
	}
	if protocol != extProtocolAllowance {
		t.Fatalf("the protocol family moved to %d while an authenticated reply was served", protocol)
	}
}

// EXT-R4-05. The refusal path must stay available through the declared
// close-out grace and must stop with it, like every other counted family.
func TestExtR5ProtocolAllowanceFollowsTheOneDeadline(t *testing.T) {
	b := trialTest(t)
	h := newDiscordHarness(t)
	book := resumeTrial(t, b)
	h.recv.ctl.trial = book

	send := func() (int, int) {
		w := h.post(`{"type":1}`, func(r *http.Request) {
			r.Header.Set("X-Signature-Ed25519", strings.Repeat("00", 64))
		})
		return w.Code, w.Body.Len()
	}
	openCode, openBody := send()

	grace := book.until.Add(trialCloseOutGrace / 2)
	book.now = func() time.Time { return grace }
	graceCode, graceBody := send()

	past := book.until.Add(trialCloseOutGrace + time.Minute)
	book.now = func() time.Time { return past }
	endedCode, endedBody := send()

	t.Logf("open=%d/%d grace=%d/%d ended=%d/%d", openCode, openBody, graceCode, graceBody, endedCode, endedBody)
	if openBody == 0 || graceBody == 0 {
		t.Fatal("the endpoint went silent while the package was still allowed to answer")
	}
	if endedBody != 0 {
		t.Fatal("a body was still produced after the declared grace ended")
	}
	if endedCode != http.StatusUnauthorized {
		t.Fatalf("the endpoint stopped answering HTTP after the grace: status %d", endedCode)
	}
}

// extR5PreflightStage runs ONE real preflight cycle through the production
// runtime against two local provider stubs, with the given decision bodies.
// No credential and no network endpoint outside the test server is involved.
func extR5PreflightStage(t *testing.T, gptDecision, claudeDecision string) (*trialBook, StepReport, int) {
	t.Helper()
	h := newSynthHarness(t, ScenarioNominal, nil)
	b := trialTest(t)
	if err := b.add(trialEvent{Kind: "preflight"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(testKeyEnv, testKeyValue)
	g := newProviderStub(t, `{"model":"gpt-6.2-sol","service_tier":"default",`+
		openAIReply(gptDecision, `{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}`)[1:])
	c := newProviderStub(t, `{"model":"claude-sonnet-5-5","content":[{"type":"text","text":`+
		strconvQuote(claudeDecision)+`}],"stop_reason":"end_turn","usage":{"service_tier":"standard",`+
		`"speed":"standard","input_tokens":100,"output_tokens":20}}`)
	gpt, err := newHTTPProviderForTestBase(g.srv.URL, "gpt", ProviderOpenAI, "gpt-6.2-sol", testKeyEnv)
	if err != nil {
		t.Fatal(err)
	}
	claude, err := newHTTPProviderForTestBase(c.srv.URL, "claude", ProviderAnthropic,
		"claude-sonnet-5-5", testKeyEnv)
	if err != nil {
		t.Fatal(err)
	}
	h.rt.run.proposer, h.rt.run.checker = gpt, claude
	h.rt.run.db, _ = NewPGStore(&independentExtR3RecordingSpy{}, ExtVersion)
	if err := b.bind(h.svc.Process); err != nil {
		t.Fatal(err)
	}
	rep, err := h.rt.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return b, rep, g.Calls + c.Calls
}

func strconvQuote(s string) string { return strconv.Quote(s) }

// EXT-R4-03. A preflight answer that is framed and billed correctly but whose
// decision fails the strict contract records NO pass, so the AI stage stays
// closed — while the spend of both calls stays charged and is never reset.
func TestExtR5InvalidPreflightChargesSpendAndRecordsNoPass(t *testing.T) {
	b, rep, calls := extR5PreflightStage(t,
		`{"action":"NO_TRADE","confidence":2}`, `{"action":"NO_TRADE","confidence":2}`)
	err := b.advance("ai")
	t.Logf("detail=%s calls=%d counts=%v advance=%v phase=%s", rep.Detail, calls, b.counts, err, b.phase)
	if calls != 2 {
		t.Fatalf("the preflight did not reach both providers exactly once: %d", calls)
	}
	if b.counts["gpt"] != 1 || b.counts["claude"] != 1 || b.counts["usage"] != 2 {
		t.Fatalf("the failed preflight spend was not charged and settled: %v", b.counts)
	}
	if b.counts["pass-gpt"] != 0 || b.counts["pass-claude"] != 0 {
		t.Fatalf("a rejected answer recorded an admission pass: %v", b.counts)
	}
	if err == nil || b.phase != "preflight" {
		t.Fatal("two rejected preflight answers still admitted the AI stage")
	}
	if b.preflightDue() {
		t.Fatal("the rejected preflight is due again, which would be an extra paid retry")
	}
}

// EXT-R4-03. One valid and one invalid provider is still not an admission: the
// pass is per provider and BOTH are required.
func TestExtR5OneValidProviderIsNotAnAdmission(t *testing.T) {
	b, rep, _ := extR5PreflightStage(t,
		`{"action":"NO_TRADE","confidence":0.5}`, `{"action":"NO_TRADE","confidence":2}`)
	err := b.advance("ai")
	t.Logf("detail=%s counts=%v advance=%v", rep.Detail, b.counts, err)
	if b.counts["pass-gpt"] != 1 || b.counts["pass-claude"] != 0 {
		t.Fatalf("the per-provider passes do not match the per-provider answers: %v", b.counts)
	}
	if err == nil {
		t.Fatal("a single validated provider admitted the AI stage")
	}
}

// EXT-R4-03. Two validated answers record one pass each, the passes survive a
// restart of the book, and only then does the AI stage open.
func TestExtR5ValidatedPreflightPassesPersistAndAdmit(t *testing.T) {
	b, rep, _ := extR5PreflightStage(t,
		`{"action":"NO_TRADE","confidence":0.5}`, `{"action":"NO_TRADE","confidence":0.5}`)
	resumed := resumeTrial(t, b)
	err := resumed.advance("ai")
	t.Logf("detail=%s counts=%v advance=%v phase=%s", rep.Detail, resumed.counts, err, resumed.phase)
	if resumed.counts["pass-gpt"] != 1 || resumed.counts["pass-claude"] != 1 {
		t.Fatalf("the validated passes did not survive the restart: %v", resumed.counts)
	}
	if err != nil || resumed.phase != "ai" {
		t.Fatalf("a fully validated preflight does not admit the AI stage: %v", err)
	}
}

// EXT-R4-04. The restoration permitted inside the declared grace is the EXACT
// pinned previous value — nothing else. The pin is written to the book before
// the package's own update, so it survives a restart of the registrar and of
// the process, and an arbitrary "restore" to a different endpoint is refused
// without dispatching anything.
func TestExtR5OnlyThePinnedPreviousEndpointIsRestorableInGrace(t *testing.T) {
	t.Setenv(extTokenEnv, extTokenValue)
	stub := newDiscordStub(t, nil)
	reg, b := extRegistrar(t, stub, ExtAuthBot)
	ctx := context.Background()
	const old = "https://old-owner.example/interactions"
	const trial = "https://new-trial.example/interactions"
	stub.endpoint = old

	prev, err := reg.SetInteractionsEndpoint(ctx, trial, true)
	if err != nil || prev != old || stub.endpoint != trial {
		t.Fatalf("the package update did not happen as declared: %v %q %q", err, prev, stub.endpoint)
	}
	pin, known := b.endpointPin()
	if !known || pin != old {
		t.Fatalf("the previous endpoint was not pinned to the package update: %q %v", pin, known)
	}

	// A fresh registrar on the SAME book is the restart: it knows the pin only
	// because the book carries it.
	resumed, err := (&ExtTrial{book: resumeTrial(t, b)}).NewExtDiscordRegistrar("100", "200",
		extTokenEnv, ExtAuthBot)
	if err != nil {
		t.Fatal(err)
	}
	resumed.base = stub.srv.URL
	end := b.until
	resumed.book.now = func() time.Time { return end.Add(time.Second) }

	before := len(stub.methods)
	if _, err := resumed.SetInteractionsEndpoint(ctx, "https://attacker.example/i", true); err == nil {
		t.Fatal("an arbitrary endpoint was accepted as a restoration inside the grace")
	}
	if len(stub.methods) != before || stub.endpoint != trial {
		t.Fatalf("a refused restoration still dispatched a request: %v %q", stub.methods[before:], stub.endpoint)
	}
	if _, err := resumed.SetInteractionsEndpoint(ctx, old, true); err != nil {
		t.Fatalf("the exact pinned previous endpoint could not be restored inside the grace: %v", err)
	}
	if stub.endpoint != old {
		t.Fatalf("the restoration did not put the pinned value back: %q", stub.endpoint)
	}
}

// EXT-R4-04. An application that had NO endpoint is restored with an explicit
// null, and that remains available inside the grace.
func TestExtR5NullRestoreOfAnEmptyPreviousEndpoint(t *testing.T) {
	t.Setenv(extTokenEnv, extTokenValue)
	stub := newDiscordStub(t, nil)
	reg, b := extRegistrar(t, stub, ExtAuthBot)
	ctx := context.Background()
	stub.endpoint = ""
	if _, err := reg.SetInteractionsEndpoint(ctx, "https://new-trial.example/i", true); err != nil {
		t.Fatal(err)
	}
	if pin, known := b.endpointPin(); !known || pin != "" {
		t.Fatalf("the empty previous value was not pinned: %q %v", pin, known)
	}
	end := b.until
	b.now = func() time.Time { return end.Add(time.Second) }
	if _, err := reg.SetInteractionsEndpoint(ctx, "", true); err != nil {
		t.Fatalf("the null restoration was refused inside the grace: %v", err)
	}
	if stub.endpoint != "" {
		t.Fatalf("the endpoint was not unset: %q", stub.endpoint)
	}
	// Past the grace nothing is restorable any more: the one deadline is final.
	b.now = func() time.Time { return end.Add(trialCloseOutGrace + time.Minute) }
	if _, err := reg.SetInteractionsEndpoint(ctx, "", true); err == nil {
		t.Fatal("a restoration was accepted after the declared grace ended")
	}
}

// EXT-R4-02: the known-absent evidence must refuse every incomplete proof. The
// two routes it accepts are a venue route (the venue's own lookup of this
// identity reports no such order and a complete reconciliation proves the
// account flat) and a store-only route with no venue leg at all, where the
// persistent book proves that no attempt was ever made. Zero wire attempts, a
// named source and a real read time are required on BOTH.
func TestExtR5AbsentEvidenceRefusesEveryIncompleteProof(t *testing.T) {
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	venue := AbsentEntryEvidence{IntentID: "i-1", ClientOrderID: "c-1", LookupSupported: true,
		FlatProven: true, Source: "startup-recovery", AtUTC: now}
	book := AbsentEntryEvidence{IntentID: "i-1", ClientOrderID: "c-1", BookProvenNoSend: true,
		Source: "ext-n2c-store-only-book-zero-wire", AtUTC: now}
	if !venue.valid() || !book.valid() {
		t.Fatalf("a complete proof was refused: venue=%v book=%v", venue.valid(), book.valid())
	}
	bad := map[string]AbsentEntryEvidence{}
	add := func(name string, base AbsentEntryEvidence, mut func(*AbsentEntryEvidence)) {
		e := base
		mut(&e)
		bad[name] = e
	}
	add("no intent id", venue, func(e *AbsentEntryEvidence) { e.IntentID = " " })
	add("no client order id", venue, func(e *AbsentEntryEvidence) { e.ClientOrderID = "" })
	add("a wire attempt exists", venue, func(e *AbsentEntryEvidence) { e.WireAttempts = 1 })
	add("a wire attempt exists on the book route", book, func(e *AbsentEntryEvidence) { e.WireAttempts = 1 })
	add("no lookup and no book proof", venue, func(e *AbsentEntryEvidence) { e.LookupSupported = false })
	add("the venue found the order", venue, func(e *AbsentEntryEvidence) { e.LookupFound = true })
	add("the account was not proven flat", venue, func(e *AbsentEntryEvidence) { e.FlatProven = false })
	add("a position remains", venue, func(e *AbsentEntryEvidence) { e.PositionBaseQty = 0.001 })
	add("an order of this identity is open", venue, func(e *AbsentEntryEvidence) { e.OpenOrdersForID = 1 })
	add("no source", book, func(e *AbsentEntryEvidence) { e.Source = "" })
	add("no read time", book, func(e *AbsentEntryEvidence) { e.AtUTC = time.Time{} })
	for name, e := range bad {
		if e.valid() {
			t.Fatalf("incomplete evidence was accepted: %s", name)
		}
	}
	if venue.fingerprint() == book.fingerprint() {
		t.Fatal("two different proofs share one evidence fingerprint")
	}
	t.Logf("accepted routes=2 refused incomplete proofs=%d venue=%s book=%s", len(bad),
		venue.fingerprint(), book.fingerprint())
}

// EXT-R4-06: a FLAT short must still reach the stage the plan requires next, so
// the recovery stage cannot be skipped and the order stays forward-only.
func TestExtR5FlatShortStillReachesTheNextRequiredStage(t *testing.T) {
	b := trialTest(t)
	if err := b.advance("long"); err != nil {
		t.Fatalf("advance long: %v", err)
	}
	for _, e := range []trialEvent{{Kind: "entry", ID: "long-entry"}, {Kind: "flat"}} {
		if err := b.add(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.advance("short"); err != nil {
		t.Fatalf("advance short: %v", err)
	}
	// The SHORT is CLOSED deterministically here: this is the flat route, the
	// ordinary outcome when the protected crash opportunity does not arise.
	for _, e := range []trialEvent{{Kind: "entry", ID: "short-entry"}, {Kind: "flat"}} {
		if err := b.add(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.advance("preflight"); err == nil {
		t.Fatal("the recovery stage was skipped straight to preflight")
	}
	if err := b.advance("recovery"); err != nil {
		t.Fatalf("a flat short could not reach the required next stage: %v", err)
	}
	if err := b.advance("short"); err == nil {
		t.Fatal("the stage order went backwards")
	}
	t.Logf("phase=%s counts=%v", b.phase, b.counts)
}

// EXT-R4-02. The executable N2c chain on the approved disposable target, inside
// an ALWAYS-ROLLBACK transaction: an ordinary committed intent is left
// unresolved while the audit write fails, the fault is then removed, the
// identity is settled through the ORDINARY recorded path on genuine
// identity-specific evidence, and the REAL startup of the shared composition
// then reaches the next stage instead of restoring AMBIGUOUS_UNKNOWN.
//
// Nothing is resent, nothing is deleted and no guard exception is added: the
// earlier history of the identity is compared row by row before and after.
func TestExtR5SQLN2cFaultRemovedSettlementUnblocksStartup(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := r2VerifyBaseline(t, ctx, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		store, err := NewPGStore(tx, ExtVersion)
		if err != nil {
			t.Fatal(err)
		}
		id, at := "EXT-N2-N2c-r5-aaaaaaaaaa", loopbackAt.Add(-time.Minute)
		in := Intent{SessionID: id, IntentID: id + "-intent", ClientOrderID: id + "-client",
			Symbol: "BTCUSDT", Side: SideLong, BaseQty: .001, ReferencePx: 60000, StopPrice: 59700,
			TakeProfit: 60450, DecisionNote: "EXT-001 NO WIRE", CreatedUTC: at}
		if err = store.OpenSession(ctx, id, at, ExtVersion); err != nil {
			t.Fatal(err)
		}
		if err = store.CommitIntent(ctx, in); err != nil {
			t.Fatal(err)
		}
		// N2c: the audit write is refused, so nothing is resolved and the
		// intent stays exactly as a restart would find it.
		b := trialTest(t)
		faulted, ferr := NewPGStore(&trialSQL{Conn: tx.Conn(), book: b, failAudit: true}, ExtVersion)
		if ferr != nil {
			t.Fatal(ferr)
		}
		if aerr := faulted.RecordAudit(ctx, AuditRecord{SessionID: id, IntentID: in.IntentID,
			Kind: "EXT_N2C_AUDIT_FAULT", Detail: "rollback-only", AtUTC: at}); aerr == nil {
			t.Fatal("the armed audit fault did not refuse the write")
		}
		if state, rerr := store.Recover(ctx); rerr != nil || !extUnresolved(state, in.IntentID) {
			t.Fatalf("the refused audit write did not leave the intent unresolved: %v", rerr)
		}
		// The fault is removed. The refusal above stays in the history: it is
		// not retried into a different outcome.
		clean, cerr := NewPGStore(&trialSQL{Conn: tx.Conn(), book: b}, ExtVersion)
		if cerr != nil {
			t.Fatal(cerr)
		}
		if aerr := clean.RecordAudit(ctx, AuditRecord{SessionID: id, IntentID: in.IntentID,
			Kind: "EXT_N2C_AUDIT_FAULT_CLEARED", Detail: "rollback-only", AtUTC: at}); aerr != nil {
			t.Fatalf("the audit write still failed after the fault was removed: %v", aerr)
		}
		pre, perr := store.EntryTrail(ctx, in.ClientOrderID)
		if perr != nil || !pre.IntentCommitted || !pre.Unresolved {
			t.Fatalf("guard before the settlement: %+v %v", pre, perr)
		}
		attempts := b.wireAttemptsFor(in.ClientOrderID)
		ev := AbsentEntryEvidence{IntentID: in.IntentID, ClientOrderID: in.ClientOrderID,
			WireAttempts: attempts, BookProvenNoSend: attempts == 0,
			Source: "ext-n2c-store-only-book-zero-wire", AtUTC: at}
		if attempts != 0 {
			t.Fatalf("the package book recorded %d wire attempts for an identity that was never sent",
				attempts)
		}
		// A settlement of a DIFFERENT identity, or one without the evidence,
		// must be refused before anything is written.
		other := ev
		other.ClientOrderID = in.ClientOrderID + "-not-mine"
		if err = store.SettleAbsentEntry(ctx, other); err == nil {
			t.Fatal("an identity with no committed intent was settled")
		}
		unproven := ev
		unproven.BookProvenNoSend, unproven.WireAttempts = false, 1
		if err = store.SettleAbsentEntry(ctx, unproven); err == nil {
			t.Fatal("an identity with an unproven absence was settled")
		}
		if err = store.SettleAbsentEntry(ctx, ev); err != nil {
			t.Fatalf("the proven absence was not settled: %v", err)
		}
		post, qerr := store.EntryTrail(ctx, in.ClientOrderID)
		if qerr != nil || post.Unresolved || len(post.Kinds) != len(pre.Kinds)+1 {
			t.Fatalf("guard after the settlement: %+v %v", post, qerr)
		}
		for i := range pre.Kinds {
			if post.Kinds[i] != pre.Kinds[i] || post.Statuses[i] != pre.Statuses[i] {
				t.Fatal("the earlier history of the identity changed during its settlement")
			}
		}
		if !strings.HasPrefix(post.Statuses[len(post.Statuses)-1], "RESOLVED_ABSENT_NO_WIRE|") {
			t.Fatalf("the settlement did not use the production vocabulary: %v", post.Statuses)
		}
		if state, rerr := store.Recover(ctx); rerr != nil || extUnresolved(state, in.IntentID) {
			t.Fatalf("the production recovery guard still blocks a restart: %v", rerr)
		}
		// The REAL startup of the shared composition now runs over the same
		// settled database, and the next stage is admitted.
		h := newExtR4Harness(t, ActionLong, nil)
		h.rt.run.db = store
		sb := trialTest(t)
		if sb.advance("long") != nil || sb.bind(h.svc.Process) != nil {
			t.Fatal("bind")
		}
		res, serr := (&ExtTrial{book: sb}).StartStage(ctx, h.svc.Process)
		exp := h.rt.eng.Exposure()
		t.Logf("settlement=%s startup accepted=%v err=%v state=%s client=%q trail=%v",
			ev.fingerprint(), res.Accepted, serr, exp.State, exp.ClientID, post.Statuses)
		if exp.State == SlotAmbiguous && exp.ClientID == in.ClientOrderID {
			t.Fatal("the settled N2c residue still restores an AMBIGUOUS slot")
		}
		if !res.Accepted || serr != nil {
			t.Fatalf("the next stage was not admitted after the settlement: %v", serr)
		}
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != before {
		t.Fatal("baseline changed")
	}
	t.Log(fmt.Sprintf("after rollback baseline=%s", before))
}
