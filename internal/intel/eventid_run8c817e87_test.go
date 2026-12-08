package intel

import "testing"

// Pinned regression vector for QTRS-P3-EVENT-ID-FINAL-001.
//
// Provenance: the retained upstream payload of the failed Phase-3 run
// 8c817e87-111e-4b8a-a4a6-e286ade86cb0 / report 01M970P6JJTB9BX6GKXSPXM2X3,
// preserved outside the repository at
//
//	<app-support>/QTRS/spool-scratch-p3-live-ids/upstream/01M970P6JJTB9BX6GKXSPXM2X3.upstream.json
//
// The run failed with `local quarantine: event_id_mismatch` because the
// producer AUTHORED the digest instead of deriving it. These literals are
// copied from that retained file; the test is self-contained so it does not
// depend on machine-local state.
//
// DATA_CONTRACT §7.4 is unchanged by this task. The expected digest below was
// cross-checked against an independent implementation of §7.4's pinned Python
// json.dumps(sort_keys=True, separators=(',', ':'), ensure_ascii=False) form,
// which produced the same 64-hex value.
const (
	run8c817e87Asset = "BTCUSDT"
	run8c817e87Title = "Bitquery รายงานการทดลองธุรกรรม Bitcoin แบบ PQSB จำนวน 228 รายการ พร้อมข้อจำกัดด้านความปลอดภัย"
	run8c817e87URL   = "https://www.bitquery.io/investigations/quantum-safe-bitcoin-transactions-onchain"
	run8c817e87Src   = "Bitquery"
	run8c817e87Pub   = "2026-12-06T13:00:00Z"

	// What the producer put in the payload. Reproducible by no variant of the
	// §7.4 normalization rules, so it was not a normalization disagreement.
	run8c817e87ProducerEventID = "v1:sha256:cc5497c32c8e009ee158aff0749751ec2de09529e9e42ab3b6410c68b15f9b6e"
	// What §7.4 actually derives from the same fields.
	run8c817e87DerivedEventID = "v1:sha256:7dc6a3e057f3e149e30f778177812067a050ff93f1e16f893ea3f43f2d596a91"
)

func run8c817e87Item(eventID string) Item {
	url := run8c817e87URL
	src := run8c817e87Src
	pub := run8c817e87Pub
	return Item{
		EventID:     eventID,
		Title:       run8c817e87Title,
		URL:         &url,
		Source:      &src,
		PublishedAt: &pub,
	}
}

// The identity derivation is stable for the retained inputs.
func TestEventIDDerivationForRun8c817e87(t *testing.T) {
	url := run8c817e87URL
	src := run8c817e87Src
	pub := run8c817e87Pub

	sourceKey := DeriveSourceKey(&url, &src)
	if sourceKey != "bitquery.io" {
		t.Fatalf("source_key: got %q want %q (lowercase host, leading www. stripped)", sourceKey, "bitquery.io")
	}
	day := PublishedAtOrDay(&pub)
	if day != "2026-12-06" {
		t.Fatalf("published_at_or_day: got %q want %q", day, "2026-12-06")
	}
	// Thai script is caseless, but the title also carries Latin tokens, which
	// §7.4 lowercases. Pin the exact normalized form that the digest is built
	// from, so a change in normalization cannot silently move article identity.
	const wantTitle = "bitquery รายงานการทดลองธุรกรรม bitcoin แบบ pqsb จำนวน 228 รายการ พร้อมข้อจำกัดด้านความปลอดภัย"
	if got := NormalizeTitle(run8c817e87Title); got != wantTitle {
		t.Fatalf("title_normalized:\n got %q\nwant %q", got, wantTitle)
	}

	got := ComputeEventID(run8c817e87Asset, sourceKey, url, day, NormalizeTitle(run8c817e87Title))
	if got != run8c817e87DerivedEventID {
		t.Fatalf("derived event_id: got %s want %s", got, run8c817e87DerivedEventID)
	}
}

// Negative mismatch validation must stay strict: the producer-authored digest
// is still rejected. This guards against any future "fix" that makes the
// pipeline accept a claimed digest.
func TestVerifyEventIDStillRejectsRun8c817e87ProducerDigest(t *testing.T) {
	if run8c817e87ProducerEventID == run8c817e87DerivedEventID {
		t.Fatal("test vector is degenerate: producer and derived digests are equal")
	}
	err := VerifyEventID(run8c817e87Asset, run8c817e87Item(run8c817e87ProducerEventID))
	if err == nil {
		t.Fatal("VerifyEventID accepted the producer-authored digest; mismatch validation was weakened")
	}
	if err.Error() != "event_id mismatch" {
		t.Fatalf("unexpected error: %v", err)
	}
}

// The same item with the derived digest verifies, which is what makes the
// deterministic derivation step a real fix rather than a suppression.
func TestVerifyEventIDAcceptsRun8c817e87DerivedDigest(t *testing.T) {
	if err := VerifyEventID(run8c817e87Asset, run8c817e87Item(run8c817e87DerivedEventID)); err != nil {
		t.Fatalf("derived digest failed verification: %v", err)
	}
}

// Normalization edges that the derivation relies on, pinned so a refactor of
// the helpers cannot silently change article identity.
func TestEventIDNormalizationEdges(t *testing.T) {
	withWWW := "https://WWW.Bitquery.IO:443/x"
	if got := DeriveSourceKey(&withWWW, nil); got != "bitquery.io" {
		t.Fatalf("host normalization: got %q want %q", got, "bitquery.io")
	}
	srcOnly := "  Bitquery   Research  "
	if got := DeriveSourceKey(nil, &srcOnly); got != "bitquery research" {
		t.Fatalf("source fallback: got %q want %q", got, "bitquery research")
	}
	if got := DeriveSourceKey(nil, nil); got != "" {
		t.Fatalf("absent identity inputs must yield empty source_key, got %q", got)
	}
	if got := NormalizeTitle("  Hello   WORLD\tagain\n"); got != "hello world again" {
		t.Fatalf("title normalization: got %q", got)
	}
	nano := "2026-12-06T23:59:59.123456789Z"
	if got := PublishedAtOrDay(&nano); got != "2026-12-06" {
		t.Fatalf("RFC3339Nano day: got %q", got)
	}
	bad := "not-a-timestamp"
	if got := PublishedAtOrDay(&bad); got != "" {
		t.Fatalf("unparsable published_at must yield empty day, got %q", got)
	}
	if got := PublishedAtOrDay(nil); got != "" {
		t.Fatalf("absent published_at must yield empty day, got %q", got)
	}
}
