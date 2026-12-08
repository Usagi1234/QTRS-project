package schedule

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"qtrs/internal/delivery"
)

// INTEGRATION-CLOSEOUT item A. ONE documented OpenBot format, end to end.
//
// These tests open NO socket: the HTTP path is exercised through an in-memory
// http.RoundTripper, so the real HTTPSender code runs while nothing leaves the process.
// There are no outbound requests anywhere in this file.

const (
	goldenSecret     = "qtrs-scheduler-webhook-secret-0123456789"
	goldenTimestampU = int64(1767225600)

	// Golden body: the DOCUMENTED envelope wrapping the flat handoff. A bare flat handoff
	// does not conform, because the platform requires a top-level "type" string.
	goldenBody = `{"type":"qtrs.handoff","data":{"report_id":"rep-golden-0001",` +
		`"lease_owner":"owner-golden","fence_token":9,"boundary_utc":"2026-01-01T00:00:00Z",` +
		`"occurrence_utc":"2026-01-01T00:00:00Z","workflow_id":"wf-golden","asset":"BTCUSDT",` +
		`"key_version":"v2","run_mode":"live","live_collection":true,"session_id":"sess-golden",` +
		`"session_epoch":3,"scheduler_run_id":"sched-golden","handoff_version":1}}`

	// Golden delivery id: RFC 4122 v5 over the fixed namespace and the SlotKey string.
	goldenDeliveryID = "265e034a-a926-5427-86a7-5394c550c94a"

	// Golden signature: "sha256=" + lowercase hex HMAC-SHA256, key = the secret as given,
	// over "<timestamp>.<deliveryId>.<body>".
	goldenSignature = "sha256=ad547d7ba5c3f34b44fa7ae2f6c6003f4653c16ffd23922613cc2ec10b6c5190"
)

func goldenHandoff() (Handoff, delivery.SlotKey) {
	occ := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := Handoff{
		ReportID: "rep-golden-0001", LeaseOwner: "owner-golden", FenceToken: 9,
		BoundaryUTC: occ, OccurrenceUTC: occ,
		WorkflowID: "wf-golden", Asset: "BTCUSDT", KeyVersion: "v2",
		RunMode: RunModeLive, LiveCollection: true,
		SessionID: "sess-golden", SessionEpoch: 3,
		SchedulerRunID: "sched-golden", HandoffVersion: HandoffVersion,
	}
	return h, delivery.SlotKeyV2("wf-golden", "BTCUSDT", occ)
}

// independentSignature re-implements the documented contract from the specification text
// alone, WITHOUT calling Sign, so the assertion is a real cross-check and not a tautology.
// Documented: "sha256=" plus the lowercase hexadecimal HMAC-SHA256 of the bytes
// "<timestamp>.<deliveryId>.<body>", keyed with the secret.
func independentSignature(secret string, ts int64, deliveryID string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte("."))
	mac.Write([]byte(deliveryID))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestGoldenVectorBodyDeliveryIDAndSignature(t *testing.T) {
	h, key := goldenHandoff()

	body, err := h.Body()
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != goldenBody {
		t.Fatalf("body bytes changed.\n got: %s\nwant: %s", body, goldenBody)
	}
	// The envelope, asserted explicitly rather than only through the golden string.
	if !strings.HasPrefix(string(body), `{"type":"qtrs.handoff","data":{`) {
		t.Fatalf("body must be the documented envelope, got %s", body)
	}

	if got := DeliveryID(key); got != goldenDeliveryID {
		t.Fatalf("delivery id must be stable: got %s want %s", got, goldenDeliveryID)
	}

	want := independentSignature(goldenSecret, goldenTimestampU, goldenDeliveryID, body)
	if want != goldenSignature {
		t.Fatalf("the independent contract no longer matches the frozen golden value:\n got %s\nwant %s", want, goldenSignature)
	}
	if got := Sign([]byte(goldenSecret), goldenTimestampU, goldenDeliveryID, body); got != want {
		t.Fatalf("Sign disagrees with the independent contract:\n got %s\nwant %s", got, want)
	}
}

// The delivery id must stay stable across attempts for the same occurrence (same-id
// replay, class R-a) and must differ for a different occurrence.
func TestDeliveryIDStableAcrossAttempts(t *testing.T) {
	h, key := goldenHandoff()
	first, err := BuildRequest("https://example.invalid/hook", []byte(goldenSecret), key, h, time.Unix(goldenTimestampU, 0))
	if err != nil {
		t.Fatal(err)
	}
	second, err := BuildRequest("https://example.invalid/hook", []byte(goldenSecret), key, h, time.Unix(goldenTimestampU+120, 0))
	if err != nil {
		t.Fatal(err)
	}
	if first.DeliveryID != second.DeliveryID {
		t.Fatalf("delivery id must be stable per occurrence: %s vs %s", first.DeliveryID, second.DeliveryID)
	}
	if first.Signature == second.Signature {
		t.Fatal("each attempt must re-sign with its own timestamp")
	}
	other := delivery.SlotKeyV2("wf-golden", "BTCUSDT", time.Date(2026, 1, 1, 4, 0, 0, 0, time.UTC))
	if DeliveryID(other) == first.DeliveryID {
		t.Fatal("a different occurrence must get a different delivery id")
	}
}

func TestBuildRequestSignsExactlyTheBytesItSends(t *testing.T) {
	h, key := goldenHandoff()
	req, err := BuildRequest("https://example.invalid/hook", []byte(goldenSecret), key, h, time.Unix(goldenTimestampU, 0))
	if err != nil {
		t.Fatal(err)
	}
	if string(req.Body) != goldenBody {
		t.Fatalf("request body is not the enveloped bytes: %s", req.Body)
	}
	if req.Signature != independentSignature(goldenSecret, req.TimestampU, req.DeliveryID, req.Body) {
		t.Fatal("signature must cover the exact bytes carried in Body")
	}
}

// capturingTransport is an in-memory http.RoundTripper. No listener, no socket, no
// network: the request never leaves the process.
type capturingTransport struct {
	gotMethod  string
	gotHeaders http.Header
	gotBody    []byte
	status     int
}

func (c *capturingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.gotMethod = r.Method
	c.gotHeaders = r.Header.Clone()
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		c.gotBody = b
	}
	status := c.status
	if status == 0 {
		status = http.StatusAccepted
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d accepted", status),
		Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		Header:     make(http.Header),
		Request:    r,
	}, nil
}

// The real HTTPSender is exercised, so what it actually puts on the wire is asserted:
// exactly the three documented X-OpenBot headers, the enveloped body unchanged, and NONE
// of the Standard-Webhooks names. There are no dual headers and no fallback.
func TestHTTPSenderWireContractWithoutSocket(t *testing.T) {
	h, key := goldenHandoff()
	req, err := BuildRequest("https://example.invalid/hook", []byte(goldenSecret), key, h, time.Unix(goldenTimestampU, 0))
	if err != nil {
		t.Fatal(err)
	}
	tr := &capturingTransport{}
	sender := &HTTPSender{Client: &http.Client{Transport: tr}}

	resp, err := sender.Send(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != http.StatusAccepted {
		t.Fatalf("status=%d", resp.Status)
	}

	if tr.gotMethod != http.MethodPost {
		t.Fatalf("method=%s", tr.gotMethod)
	}
	if ct := tr.gotHeaders.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type=%q", ct)
	}
	if got := tr.gotHeaders.Get(HeaderTimestamp); got != strconv.FormatInt(goldenTimestampU, 10) {
		t.Fatalf("%s=%q", HeaderTimestamp, got)
	}
	if got := tr.gotHeaders.Get(HeaderDeliveryID); got != goldenDeliveryID {
		t.Fatalf("%s=%q", HeaderDeliveryID, got)
	}
	if got := tr.gotHeaders.Get(HeaderSignature); got != goldenSignature {
		t.Fatalf("%s=%q", HeaderSignature, got)
	}
	// The superseded family must not be present in any spelling.
	for _, stale := range []string{"webhook-id", "webhook-timestamp", "webhook-signature",
		"svix-id", "svix-timestamp", "svix-signature"} {
		if v := tr.gotHeaders.Get(stale); v != "" {
			t.Fatalf("stale header %s must not be sent, got %q", stale, v)
		}
	}
	// Signed bytes == sent bytes, byte for byte.
	if string(tr.gotBody) != goldenBody {
		t.Fatalf("sent body differs from the signed body:\n got: %s\nwant: %s", tr.gotBody, goldenBody)
	}
}

// Headers() is the single source of truth for the wire, so it must agree with what the
// sender emits and must carry nothing else.
func TestHeadersHelperMatchesSender(t *testing.T) {
	h, key := goldenHandoff()
	req, err := BuildRequest("https://example.invalid/hook", []byte(goldenSecret), key, h, time.Unix(goldenTimestampU, 0))
	if err != nil {
		t.Fatal(err)
	}
	hdr := Headers(req)
	if len(hdr) != 3 {
		t.Fatalf("exactly three signing headers expected, got %d: %v", len(hdr), hdr)
	}
	if hdr[HeaderTimestamp] != strconv.FormatInt(goldenTimestampU, 10) ||
		hdr[HeaderDeliveryID] != goldenDeliveryID || hdr[HeaderSignature] != goldenSignature {
		t.Fatalf("headers disagree with the golden vector: %v", hdr)
	}
}

// 202 is ACCEPTANCE, never completion. The classification must not change with the new
// wire format.
func TestAcceptedIsNotCompletion(t *testing.T) {
	if got := Classify(Response{Status: http.StatusAccepted, Body: `{"status":"queued"}`}, nil); got != OutcomeAccepted {
		t.Fatalf("202 must classify as accepted, got %s", got)
	}
	if got := Classify(Response{Status: http.StatusAccepted, Body: `{"status":"ignored","reason":"busy"}`}, nil); got == OutcomeAccepted {
		t.Fatal("202 ignored/busy must NOT be accepted")
	}
	if got := Classify(Response{Status: http.StatusOK}, nil); got != OutcomeAccepted {
		t.Fatalf("2xx must classify as accepted, got %s", got)
	}
}

// A non-conforming handoff never reaches the wire: Body() refuses first.
func TestNonConformingHandoffNeverRendersABody(t *testing.T) {
	h, _ := goldenHandoff()
	for name, mutate := range map[string]func(*Handoff){
		"fixture mode":       func(x *Handoff) { x.RunMode = "fixture" },
		"not live":           func(x *Handoff) { x.LiveCollection = false },
		"wrong wire version": func(x *Handoff) { x.HandoffVersion = 2 },
		"wrong key version":  func(x *Handoff) { x.KeyVersion = "v1" },
		"boundary mismatch":  func(x *Handoff) { x.BoundaryUTC = x.OccurrenceUTC.Add(time.Hour) },
		"no session epoch":   func(x *Handoff) { x.SessionEpoch = 0 },
	} {
		bad := h
		mutate(&bad)
		if _, err := bad.Body(); err == nil {
			t.Fatalf("%s: a non-conforming handoff must not render a body", name)
		}
	}
}
