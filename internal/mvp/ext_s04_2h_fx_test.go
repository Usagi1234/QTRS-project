package mvp

// S04-2H-001 correction 2H-I3. The two-hour binder derives FXProof from bytes
// it serializes itself, and BindRun compares that digest against
// digest(json.Marshal(FXRate)) of the rate install-0005 reads from the policy
// config. A serializer that is merely "close" therefore produces a receipt the
// runtime refuses for a perfectly correct Owner quote, which is exactly what
// the Reviewer's overlay probe demonstrated for an integral rate and for a
// source carrying HTML characters.
//
// This test is the equivalence proof: every case the binder's serializer can
// emit is re-marshalled through the REAL FXRate type and must be byte-identical
// to the delivered bytes. It reads a corpus of files and nothing else: no
// network, no credential, no venue, no database.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// fxCorpusDir is the delivered corpus of the two-hour kit. The corpus is
// regenerated with `python3 -I fx_canonical.py --emit-corpus fx_corpus`.
const fxCorpusDir = "/Users/usagi/OpenBot/Shared/Transfers/qtrs-s04-2h-kit-002/fx_corpus"

func TestS04FXCanonicalMatchesGo(t *testing.T) {
	dir := fxCorpusDir
	if v := os.Getenv("QTRS_S04_FX_CORPUS"); v != "" {
		dir = v
	}
	raw, err := os.ReadFile(filepath.Join(dir, "INDEX.json"))
	if err != nil {
		t.Skipf("the delivered FX corpus is not reachable: %v", err)
	}
	var index []struct {
		Case     string `json:"case"`
		Bytes    int    `json:"bytes"`
		Bindable bool   `json:"bindable"`
	}
	if err = json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if len(index) < 20 {
		t.Fatalf("the corpus is too small to prove the format switch: %d cases", len(index))
	}
	bindable := 0
	for _, c := range index {
		file := filepath.Join(dir, c.Case+".json")
		delivered, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("%s: %v", c.Case, err)
		}
		if len(delivered) != c.Bytes {
			t.Fatalf("%s: the index claims %d bytes, the file has %d", c.Case, c.Bytes, len(delivered))
		}
		var fx FXRate
		// DisallowUnknownFields is what BindRun applies to the receipt; the FX
		// document must likewise carry exactly the four declared fields.
		dec := json.NewDecoder(bytes.NewReader(delivered))
		dec.DisallowUnknownFields()
		if err = dec.Decode(&fx); err != nil {
			t.Fatalf("%s: the delivered bytes do not decode into the real FXRate: %v", c.Case, err)
		}
		canonical, err := json.Marshal(fx)
		if err != nil {
			t.Fatalf("%s: %v", c.Case, err)
		}
		if string(canonical) != string(delivered) {
			t.Fatalf("%s: the serializer does not match encoding/json\n  delivered %s\n  go        %s",
				c.Case, string(delivered), string(canonical))
		}
		if c.Bindable {
			bindable++
			if fx.RateTHBPerUSD <= 0 || fx.Source == "" || fx.ObservedAtUTC.IsZero() {
				t.Fatalf("%s: a bindable case is not finite/positive/sourced/timed", c.Case)
			}
			if fx.Label != EvidenceLabel("OWNER_SUPPLIED") {
				t.Fatalf("%s: a bindable case does not carry the Owner label: %q", c.Case, fx.Label)
			}
		}
	}
	if bindable < 10 {
		t.Fatalf("too few bindable cases to be meaningful: %d", bindable)
	}
	t.Logf("FX canonical equivalence: %d cases byte-identical to encoding/json (%d bindable)",
		len(index), bindable)
}
