package schedule

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qtrs/internal/delivery"
)

func testHandoff(occ time.Time) Handoff {
	return Handoff{
		ReportID: "rep-1", LeaseOwner: "inv-1", FenceToken: 1,
		BoundaryUTC: occ, OccurrenceUTC: occ, WorkflowID: "wf", Asset: "BTCUSDT",
		KeyVersion: "v2", RunMode: RunModeLive, LiveCollection: true,
		SessionID: "s1", SessionEpoch: 99, SchedulerRunID: "sched-1", HandoffVersion: HandoffVersion,
	}
}

// Test 8 — the delivery id is deterministic per occurrence and distinct across occurrences.
func TestDeliveryIDIsStablePerOccurrence(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	k1 := delivery.SlotKeyV2("wf", "BTCUSDT", occ)
	k2 := delivery.SlotKeyV2("wf", "BTCUSDT", occ.Add(4*time.Hour))
	a, b := DeliveryID(k1), DeliveryID(k1)
	if a != b {
		t.Fatalf("delivery id not deterministic: %s vs %s", a, b)
	}
	if a == DeliveryID(k2) {
		t.Fatalf("distinct occurrences must not share a delivery id")
	}
	if len(a) != 36 || a[14] != '5' {
		t.Fatalf("delivery id %s is not a v5 UUID shape", a)
	}
}

// The signature is HMAC-SHA256 over "<timestamp>.<deliveryId>.<body>" and changes with
// the timestamp, which is what lets a retry reuse the delivery id and still be fresh.
func TestSignatureCoversTimestampDeliveryIDAndBody(t *testing.T) {
	secret := []byte(testSecret)
	body := []byte(`{"a":1}`)
	got := Sign(secret, 1796505308, "del-1", body)
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "1796505308.del-1.")
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got != want {
		t.Fatalf("signature=%s want %s", got, want)
	}
	if Sign(secret, 1796505309, "del-1", body) == got {
		t.Fatalf("signature must change with the timestamp")
	}
	if Sign(secret, 1796505308, "del-2", body) == got {
		t.Fatalf("signature must cover the delivery id")
	}
	if Sign([]byte(testSecret+"x"), 1796505308, "del-1", body) == got {
		t.Fatalf("signature must depend on the secret")
	}
}

// HARDEN item 1 — strict secret validation, all on synthetic TempDir files. No real
// secret and no producer file is ever created, opened or read by these tests.
func TestLoadSecretStrictValidation(t *testing.T) {
	dir := t.TempDir()
	write := func(name, mode string, perm os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(testSecret+"\n"), perm); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, perm); err != nil { // defeat umask
			t.Fatal(err)
		}
		return p
	}

	if _, err := LoadSecret(""); err == nil {
		t.Fatalf("empty path must fail closed")
	}
	if _, err := LoadSecret(filepath.Join(dir, "absent")); err == nil {
		t.Fatalf("missing file must fail closed")
	}
	// A directory is not a regular file.
	if _, err := LoadSecret(dir); err == nil {
		t.Fatalf("directory must fail closed")
	}

	// Exact 0600 only: owner-only-but-not-0600 modes are now refused as well.
	for _, perm := range []os.FileMode{0o644, 0o640, 0o604, 0o700, 0o400, 0o666} {
		p := write("mode"+perm.String(), "", perm)
		_, err := LoadSecret(p)
		if err == nil {
			t.Fatalf("mode %#o must fail closed", perm)
		}
		if perm == 0o700 && !strings.Contains(err.Error(), "exactly 0600") {
			t.Fatalf("0700 must be refused as not-exactly-0600, got %v", err)
		}
	}

	good := write("good", "", 0o600)
	secret, err := LoadSecret(good)
	if err != nil {
		t.Fatalf("0600 regular file rejected: %v", err)
	}
	if string(secret) != testSecret {
		t.Fatalf("secret was not trimmed cleanly")
	}

	// A symlink to a valid secret is refused by the kernel (O_NOFOLLOW), so a swapped
	// link cannot redirect the scheduler at another file.
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSecret(link); err == nil || !strings.Contains(err.Error(), "symlinks refused") {
		t.Fatalf("symlink must fail closed, got %v", err)
	}

	// A hardlink alias means the same bytes are reachable under another name.
	hard := filepath.Join(dir, "hard")
	if err := os.Link(good, hard); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSecret(hard); err == nil || !strings.Contains(err.Error(), "hardlink aliases are refused") {
		t.Fatalf("hardlink must fail closed, got %v", err)
	}
	if _, err := LoadSecret(good); err == nil {
		t.Fatalf("the original must also be refused while a second link exists")
	}
	if err := os.Remove(hard); err != nil {
		t.Fatal(err)
	}

	// Oversized files are refused before any use.
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, make([]byte, SecretMaxBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSecret(big); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("oversized secret must fail closed, got %v", err)
	}

	short := filepath.Join(dir, "short")
	if err := os.WriteFile(short, []byte("tiny"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSecret(short); err == nil || !strings.Contains(err.Error(), "shorter than") {
		t.Fatalf("short secret must fail closed, got %v", err)
	}
}

// HARDEN item 1 — the secret must not be the producer env file or any alias of it. The
// comparison is by device+inode on the OPEN descriptor, so path tricks do not help, and
// the excluded file is never opened or read.
func TestLoadSecretRefusesProducerAliases(t *testing.T) {
	dir := t.TempDir()
	producer := filepath.Join(dir, "qtrs-producer-cli.env")
	if err := os.WriteFile(producer, []byte("SYNTHETIC_FIXTURE_NOT_A_SECRET_VALUE_0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Same file by the same path.
	if _, err := LoadSecret(producer, producer); err == nil || !strings.Contains(err.Error(), "excluded file") {
		t.Fatalf("producer path must be refused, got %v", err)
	}
	// Same inode reached through a different, non-symlink path spelling.
	alias := filepath.Join(dir, ".", "qtrs-producer-cli.env")
	if _, err := LoadSecret(alias, producer); err == nil || !strings.Contains(err.Error(), "excluded file") {
		t.Fatalf("aliased spelling must be refused, got %v", err)
	}
	// A genuinely separate scheduler secret is accepted.
	sched := filepath.Join(dir, "scheduler-webhook.secret")
	if err := os.WriteFile(sched, []byte(testSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSecret(sched, producer); err != nil {
		t.Fatalf("a separate scheduler secret must be accepted: %v", err)
	}
	// An empty exclusion entry means "none declared" and must not block a valid secret.
	// The CLI already refuses a missing or blank --producer-env-file, so this is only the
	// library's tolerance for an unset variadic slot.
	if _, err := LoadSecret(sched, ""); err != nil {
		t.Fatalf("blank exclusion entry must be ignored: %v", err)
	}
}

// HARDEN-M2 — a DECLARED exclusion whose metadata cannot be read must fail closed. Before
// this fix the loop did `continue`, so a mistyped or deleted producer path passed the
// required-flag check and silently produced no exclusion at all. Both cases below use
// portable, deterministic stat errors on synthetic t.TempDir() fixtures: ENOENT for an
// absent path and ENOTDIR for a path that traverses a regular file. Neither the secret
// nor the declared file is ever read for content.
func TestLoadSecretFailsClosedOnUnstattableExclusion(t *testing.T) {
	dir := t.TempDir()
	sched := filepath.Join(dir, "scheduler-webhook.secret")
	if err := os.WriteFile(sched, []byte(testSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	// Control: the secret itself is valid, so any refusal below comes from the exclusion.
	if _, err := LoadSecret(sched); err != nil {
		t.Fatalf("control: secret must be valid on its own: %v", err)
	}

	regular := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(regular, []byte("SYNTHETIC_FIXTURE_NOT_A_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		excluded string
	}{
		// os.Stat => ENOENT. A mistyped or removed producer path.
		{"nonexistent declared path", filepath.Join(dir, "absent.env")},
		// os.Stat => ENOTDIR: a non-directory component in the middle of the path. This is
		// a metadata failure that is NOT simple absence, and it needs no chmod and no root.
		{"metadata failure via non-directory component", filepath.Join(regular, "qtrs.env")},
		// Same class, reached through a deeper unreadable prefix.
		{"metadata failure under a non-directory prefix", filepath.Join(regular, "nested", "qtrs.env")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadSecret(sched, tc.excluded)
			if err == nil {
				t.Fatal("an uninspectable declared exclusion must fail closed, got nil error")
			}
			if !strings.Contains(err.Error(), "cannot be inspected") {
				t.Fatalf("wrong failure reason, got %v", err)
			}
		})
	}

	// Regression guard for the pair the fix must not disturb: same file still refused as an
	// alias, genuinely distinct files still accepted.
	producer := filepath.Join(dir, "qtrs-producer-cli.env")
	if err := os.WriteFile(producer, []byte("SYNTHETIC_FIXTURE_NOT_A_SECRET_VALUE_0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSecret(producer, producer); err == nil || !strings.Contains(err.Error(), "excluded file") {
		t.Fatalf("same-file exclusion must still be refused, got %v", err)
	}
	if _, err := LoadSecret(sched, producer); err != nil {
		t.Fatalf("distinct existing files must still be accepted: %v", err)
	}
}

// Test 17 — the webhook handoff contract: fixture mode and non-live modes are rejected
// by the sender too, so a malformed handoff never leaves the machine.
//
// LIMIT: trigger-source isolation (a "Run time: " line in a webhook body must not reach
// the native-schedule path) is a Stage 3 GRAPH contract and cannot be tested here; this
// test covers only the sender-side mirror.
func TestHandoffValidationRejectsNonLiveAndIncompleteIdentity(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	base := testHandoff(occ)
	if err := base.Validate(); err != nil {
		t.Fatalf("valid handoff rejected: %v", err)
	}
	cases := map[string]func(h *Handoff){
		"fixture run mode":    func(h *Handoff) { h.RunMode = "fixture" },
		"live_collection off": func(h *Handoff) { h.LiveCollection = false },
		"missing report id":   func(h *Handoff) { h.ReportID = "" },
		"missing owner":       func(h *Handoff) { h.LeaseOwner = "" },
		"zero fence":          func(h *Handoff) { h.FenceToken = 0 },
		"wrong key version":   func(h *Handoff) { h.KeyVersion = "v1" },
		"boundary mismatch":   func(h *Handoff) { h.BoundaryUTC = occ.Add(time.Minute) },
		"zero epoch":          func(h *Handoff) { h.SessionEpoch = 0 },
		"missing session":     func(h *Handoff) { h.SessionID = "" },
		"missing asset":       func(h *Handoff) { h.Asset = "" },
		"wrong version":       func(h *Handoff) { h.HandoffVersion = 0 },
	}
	for name, mutate := range cases {
		h := base
		mutate(&h)
		if err := h.Validate(); err == nil {
			t.Fatalf("%s must be rejected", name)
		}
		if _, err := BuildRequest("https://relay.example/v1/webhooks/x", []byte(testSecret),
			delivery.SlotKeyV2("wf", "BTCUSDT", occ), h, occ); err == nil {
			t.Fatalf("%s must not produce a signed request", name)
		}
	}
}

// Classification keeps acceptance, ignore, retryable, permanent and indeterminate apart.
func TestClassifyOutcomes(t *testing.T) {
	cases := []struct {
		name string
		resp Response
		err  error
		want Outcome
	}{
		{"accepted", Response{Status: 202, Body: `{"status":"accepted"}`}, nil, OutcomeAccepted},
		{"busy", Response{Status: 202, Body: `{"status":"ignored","reason":"busy"}`}, nil, OutcomeIgnored},
		{"paused refused", Response{Status: 202, Body: `{"reason":"refused"}`}, nil, OutcomeIgnored},
		{"rate limited", Response{Status: http.StatusTooManyRequests}, nil, OutcomeRetryable},
		{"server error", Response{Status: 503}, nil, OutcomeRetryable},
		{"bad signature", Response{Status: 401, Body: "invalid signature"}, nil, OutcomePermanent},
		{"payload too large", Response{Status: 413}, nil, OutcomePermanent},
		{"transport error", Response{}, errors.New("connection reset"), OutcomeIndeterminate},
		{"zero status", Response{Status: 0}, nil, OutcomeIndeterminate},
	}
	for _, c := range cases {
		if got := Classify(c.resp, c.err); got != c.want {
			t.Fatalf("%s: outcome=%s want %s", c.name, got, c.want)
		}
	}
}

// Test 19 — redaction: route URLs, signatures, whsec_ material, bearer tokens and
// token=/secret= pairs never reach a log, receipt or artifact.
func TestRedactRemovesRouteAndCredentialShapes(t *testing.T) {
	raw := strings.Join([]string{
		"POST https://signal.openbot.run/v1/webhooks/01J2ZZZ failed",
		"webhook-signature: sha256=deadbeefcafe",
		"secret whsec_AAAABBBBCCCCDDDDEEEEFFFF",
		"Authorization: Bearer abc.def-123",
		"token=supersecretvalue",
	}, " | ")
	out := Redact(raw)
	for _, leaked := range []string{
		"signal.openbot.run", "01J2ZZZ", "deadbeefcafe",
		"whsec_AAAABBBBCCCCDDDDEEEEFFFF", "abc.def-123", "supersecretvalue",
	} {
		if strings.Contains(out, leaked) {
			t.Fatalf("redaction leaked %q: %s", leaked, out)
		}
	}
	for _, marker := range []string{"[REDACTED_URL]", "[REDACTED_SIGNATURE]", "[REDACTED_SECRET]"} {
		if !strings.Contains(out, marker) {
			t.Fatalf("expected %s in %s", marker, out)
		}
	}
}

// BuildRequest refuses an empty route and a missing secret, and produces headers-free
// material: the secret appears nowhere except inside the signature.
func TestBuildRequestFailsClosedAndHidesSecret(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	key := delivery.SlotKeyV2("wf", "BTCUSDT", occ)
	h := testHandoff(occ)
	if _, err := BuildRequest("", []byte(testSecret), key, h, occ); err == nil {
		t.Fatalf("empty route must fail closed")
	}
	if _, err := BuildRequest("https://relay.example/x", []byte("short"), key, h, occ); err == nil {
		t.Fatalf("short secret must fail closed")
	}
	req, err := BuildRequest("https://relay.example/x", []byte(testSecret), key, h, occ)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(req.Body), testSecret) || strings.Contains(req.Signature, testSecret) {
		t.Fatalf("secret material must never appear in the request body or signature")
	}
	if req.DeliveryID != DeliveryID(key) {
		t.Fatalf("request must carry the deterministic delivery id")
	}
	if req.TimestampU != occ.Unix() {
		t.Fatalf("request timestamp must come from the injected clock")
	}
}
