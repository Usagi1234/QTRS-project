// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r5 → r6.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   /Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/tmp/demo-mvp-r5-review/independent_demo_r5_test.go
//   SHA-256 83752e9c260226f01933354b7d5ef708fbdb943ef17e9734b034523b52efa69b
// described in DEMO_MVP_001_R5_INDEPENDENT_REVIEW.md
//   SHA-256 b922a689db4a7e323191886b2d5d381ffd8ad92f78f4c8362171f078c31365a5
// The properties in this file that FAILED against frozen r5 are recorded in
// that report. Bodies, inputs and assertions are byte-identical to the source
// after this comment. Do not weaken them.

package demo

import (
	"fmt"
	"math/big"
	"testing"
)

// Compare against an independent rational-number oracle, including a last
// decimal digit much smaller than float64 resolution. No network needed.
func TestIndependentR5DecimalComparisonMatchesRationalOracle(t *testing.T) {
	vals := []string{"0", "00.000000", "0.000000000000000000000000000001", "0.002", "00.002000", "0.002000000000000000000000000001", "1", "1.000000000000000000000000000001", "1.000000000000000000000000000002", "99999999999999999999999999999999"}
	n := 0
	for _, a := range vals {
		for _, b := range vals {
			if !exactDecimal(a) || !exactDecimal(b) {
				t.Fatal("invalid oracle test input")
			}
			ra, ok := new(big.Rat).SetString(a)
			if !ok {
				t.Fatal(a)
			}
			rb, ok := new(big.Rat).SetString(b)
			if !ok {
				t.Fatal(b)
			}
			if got, want := cmpExactDecimal(a, b), ra.Cmp(rb); got != want {
				t.Fatal(fmt.Sprintf("cmp %s %s got %d want %d", a, b, got, want))
			}
			n++
		}
	}
	t.Logf("%d exact comparison pairs match rational oracle", n)
}
