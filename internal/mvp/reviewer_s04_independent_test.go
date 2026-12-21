// ADOPTED INDEPENDENT REVIEW PROBES — QTRS-S04-ONLY-001 / r1 → r2.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   review_evidence.zip of
//   /Users/usagi/OpenBot/Shared/Transfers/87299420-9eef-4e41-bb9a-2acb1afd155e
//   review_evidence.zip SHA-256 c96ece288f71762122aa8cb5820a1a6c78c8711feadb7496d6f6a0a1f8c69966
//   probes_test.go      SHA-256 c362468b01b6148d179b31612b849b688675696077dee4a7dec5ae0727b92f88
//   combined_test.go    SHA-256 ecdba5b82e6a372d21ffd2dd0d61e44473ad722e280ff6469b8b7cf6d574f258
//   REPORT_TH.md        SHA-256 414e445444ffd5324dcabf56cd61e7734635e8534ee14124a4e2f901cb97d5f4
// TestIndependentS04DeadlineAtReservation is finding S04-I1-01 (HIGH) of that
// report: against the frozen r1 tree it logged
//   clock calls=5 result=<nil> reservation=1
// (review_evidence.zip!probes.log) and FAILED. The Reviewer ran the probes
// through a -overlay and patched nothing in the project; they are adopted here
// so the correction stays checked by the same assertions.
//
// Bodies, inputs and assertions are byte-identical to the Reviewer source after
// this comment, with ONE documented selection: the standalone probes_test.go in
// the zip steps the clock after call 2, while combined_test.go — the overlay the
// Reviewer actually executed, and the run recorded in probes.log — steps it
// after call 3. The r1 tree PASSES the first alignment by accident of call order
// (review_evidence.zip!probe.preboundary.log, clock calls=3) and FAILS the
// second, so the executed alignment is the one adopted. Only gofmt was applied.
// Do not weaken them.

package mvp

import (
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"
)

func TestIndependentS04DeadlineAtReservation(t *testing.T) {
	e := s04Fixture(t, true, nil)
	e.stage(t, "recovery", e.start.Add(100*time.Minute))
	calls := 0
	e.book.now = func() time.Time {
		calls++
		if calls <= 3 {
			return e.start.Add(105*time.Minute - time.Nanosecond)
		}
		return e.start.Add(105 * time.Minute)
	}
	err := e.bind("serve")
	t.Logf("clock calls=%d result=%v reservation=%d", calls, err, e.book.counts["serve-recovery"])
	if err == nil || e.book.counts["serve-recovery"] != 0 {
		t.Fatal("N3 reserved at/after cutoff: check must be re-evaluated inside durable reservation")
	}
}
func TestIndependentS04TwoHandles(t *testing.T) {
	e := s04Fixture(t, true, nil)
	e.stage(t, "recovery", e.start.Add(100*time.Minute))
	other := resumeTrial(t, e.book)
	other.now = e.book.now
	var wg sync.WaitGroup
	rs := make(chan error, 2)
	for _, b := range []*trialBook{e.book, other} {
		wg.Add(1)
		go func(b *trialBook) {
			defer wg.Done()
			rs <- (&ExtTrial{book: b}).BindRun("receipt", "serve", "run/bindings.json", "")
		}(b)
	}
	wg.Wait()
	close(rs)
	success := 0
	for err := range rs {
		if err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatal(success)
	}
	reopened := resumeTrial(t, e.book)
	reopened.now = e.book.now
	if (&ExtTrial{book: reopened}).BindRun("receipt", "serve", "run/bindings.json", "") == nil {
		t.Fatal("replay launched again")
	}
}
func TestIndependentS04UpgradeRefused(t *testing.T) {
	e := s04Fixture(t, true, nil)
	if e.bind("inventory") != nil {
		t.Fatal("bind")
	}
	raw, _ := os.ReadFile("receipt")
	var g RunGuard
	if json.Unmarshal(raw, &g) != nil {
		t.Fatal("decode")
	}
	g.Scope = ""
	g.ParentHelper = ""
	edited, _ := json.Marshal(g)
	if os.WriteFile("receipt", edited, 0600) != nil {
		t.Fatal("write")
	}
	if e.bind("inventory") == nil {
		t.Fatal("scope changed")
	}
}
