package schedule

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"qtrs/internal/delivery"
	"qtrs/internal/notification"
)

// Handoff is the authenticated pre-claim identity the scheduler passes to the graph.
//
// Authenticity comes from the HMAC signature; AUTHORITY comes from the ledger, which
// the graph verifier re-reads, so a forged body cannot manufacture a claim. Single-use
// is enforced by the ledger consume (SlotLedger.MarkCollecting), not by this struct.
//
// It carries no secret, no credential and no market data. The extra fields are
// consumed by the verifier and are NOT emitted by it (design G-8: the preflight
// answer list, order and HARD <=500 char budget stay unchanged).
type Handoff struct {
	ReportID       string    `json:"report_id"`
	LeaseOwner     string    `json:"lease_owner"`
	FenceToken     int64     `json:"fence_token"`
	BoundaryUTC    time.Time `json:"boundary_utc"`
	OccurrenceUTC  time.Time `json:"occurrence_utc"`
	WorkflowID     string    `json:"workflow_id"`
	Asset          string    `json:"asset"`
	KeyVersion     string    `json:"key_version"`
	RunMode        string    `json:"run_mode"`
	LiveCollection bool      `json:"live_collection"`
	SessionID      string    `json:"session_id"`
	SessionEpoch   int64     `json:"session_epoch"`
	SchedulerRunID string    `json:"scheduler_run_id"`
	HandoffVersion int       `json:"handoff_version"`
}

// HandoffVersion is the wire version of the handoff contract.
const HandoffVersion = 1

// RunModeLive is the only run mode the webhook path may carry. Fixture mode stays
// MANUAL-ONLY and is rejected on this path (design G-5).
const RunModeLive = "live"

// Validate refuses any handoff the webhook path must not carry. The graph verifier
// performs the authoritative rejection; this is the sender-side mirror so a malformed
// handoff never leaves the machine.
func (h Handoff) Validate() error {
	if h.HandoffVersion != HandoffVersion {
		return fmt.Errorf("handoff_version must be %d", HandoffVersion)
	}
	if h.RunMode != RunModeLive || !h.LiveCollection {
		return errors.New("webhook handoff requires run_mode=live and live_collection=true")
	}
	if strings.TrimSpace(h.ReportID) == "" || strings.TrimSpace(h.LeaseOwner) == "" {
		return errors.New("handoff requires report_id and lease_owner")
	}
	if h.FenceToken <= 0 {
		return errors.New("handoff requires a positive fence_token")
	}
	if h.KeyVersion != "v2" {
		return errors.New("handoff requires key_version v2")
	}
	if !h.BoundaryUTC.UTC().Equal(h.OccurrenceUTC.UTC()) {
		return errors.New("handoff boundary_utc must equal occurrence_utc")
	}
	if h.SessionEpoch == 0 || strings.TrimSpace(h.SessionID) == "" {
		return errors.New("handoff requires session_id and session_epoch")
	}
	if strings.TrimSpace(h.WorkflowID) == "" || strings.TrimSpace(h.Asset) == "" {
		return errors.New("handoff requires workflow_id and asset")
	}
	return nil
}

// EnvelopeType is the documented top-level "type" for a QTRS handoff.
const EnvelopeType = "qtrs.handoff"

// Envelope is the documented OpenBot request body. The platform REQUIRES a top-level
// "type" string, so a bare flat Handoff does not conform to the published contract.
// "occurredAt" is deliberately omitted so the platform stamps its own receipt time -
// a producer-supplied receipt timestamp is never trusted.
type Envelope struct {
	Type string  `json:"type"`
	Data Handoff `json:"data"`
}

// Body renders the canonical signed body: the documented envelope wrapping the handoff.
//
// These are the EXACT bytes that are both signed and sent. The published contract says
// "use the exact body bytes that you send", so signing the inner Handoff while sending
// the envelope would produce a silent signature rejection. BuildRequest therefore signs
// this return value and HTTPSender writes it unchanged - no re-marshal anywhere.
func (h Handoff) Body() ([]byte, error) {
	if err := h.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(Envelope{Type: EnvelopeType, Data: h})
}

// qtrsDeliveryNamespace is the fixed UUID namespace for deterministic delivery ids.
var qtrsDeliveryNamespace = [16]byte{
	0x9f, 0x1c, 0x6b, 0x2d, 0x4e, 0x58, 0x4a, 0x31,
	0xb7, 0x0c, 0x2d, 0x55, 0x8e, 0x41, 0xa3, 0x6f,
}

// DeliveryID derives a stable, deterministic delivery id from the occurrence key
// (RFC 4122 v5, SHA-1 over namespace+name). Every bounded retry of the same occurrence
// therefore carries the SAME delivery id, while each attempt re-signs with a fresh
// timestamp inside the relay's 5-minute window.
//
// It settles only same-id replay (class R-a). A re-signed body under a NEW delivery id
// (R-b) and simultaneous deliveries (R-c) are legitimate new deliveries to the relay
// and are stopped only by the ledger consume.
func DeliveryID(key delivery.SlotKey) string {
	h := sha1.New()
	h.Write(qtrsDeliveryNamespace[:])
	h.Write([]byte(key.String()))
	sum := h.Sum(nil)
	var u [16]byte
	copy(u[:], sum[:16])
	u[6] = (u[6] & 0x0f) | 0x50 // version 5
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// Sign returns the OpenBot-family signature: "sha256=" plus the lowercase hexadecimal
// HMAC-SHA256, keyed with the secret as given, over the bytes
// "<timestamp>.<deliveryId>.<body>". This matches the documented X-OpenBot header family
// exactly and is deliberately NOT the Standard-Webhooks form, which uses a different
// value format ("v1,<base64>") and a different preimage order ("<id>.<timestamp>.<body>").
// ONE format is implemented end to end: there are no dual headers, no fallback and no
// re-send on 401.
func Sign(secret []byte, unixTS int64, deliveryID string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "%d.%s.", unixTS, deliveryID)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// SecretMinLen is the shortest signing secret accepted. Shorter, missing, unreadable or
// world-readable secrets fail closed: no request is built and nothing is sent.
const SecretMinLen = 24

// SecretMaxBytes bounds how much is read from the secret file.
const SecretMaxBytes = 4096

// LoadSecret reads the scheduler-only signing secret, fail-closed on every doubt.
//
// Hardening (QTRS-P3-SCHEDULER-HARDEN-001 item 1). The validation is performed on the
// OPEN DESCRIPTOR, not on the path, so there is no Lstat+ReadFile TOCTOU window: the
// bytes returned always come from the very inode that passed every check.
//
//  1. opened with O_NOFOLLOW|O_CLOEXEC, so a symlink at the final component is refused
//     by the kernel instead of being followed;
//  2. Fstat on that descriptor must report a REGULAR file;
//  3. the permission bits must be EXACTLY 0600 - not merely "no group/other bits",
//     so 0700, 0400 and friends are refused;
//  4. the file owner must equal the current EFFECTIVE uid;
//  5. the link count must be 1, so a hardlink alias to another file is refused;
//  6. the descriptor's device+inode must differ from every excluded path (the producer
//     CLI env file and any other caller-supplied alias), which catches hardlinks,
//     symlinked directories and ".." paths that resolve to the same inode. A declared
//     exclusion whose metadata cannot be read is itself a refusal (HARDEN-M2): the
//     distinctness claim is only ever made when the comparison actually took place.
//     What this does NOT establish: that the declared path is the installation's real
//     producer env file. The declaration is operator-asserted;
//  7. the read is bounded by SecretMaxBytes.
//
// The file is NEVER created by the scheduler, never logged, never placed in argv and
// never written into any artifact. Excluded paths are compared by metadata only - their
// contents are never read.
func LoadSecret(path string, excludedPaths ...string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("scheduler secret file path required (fail closed)")
	}
	// O_NOFOLLOW makes the kernel refuse a symlinked final component; opening first and
	// validating the descriptor removes the path-revalidation race entirely.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("scheduler secret unavailable (fail closed; symlinks refused): %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("scheduler secret unstattable (fail closed): %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("scheduler secret must be a regular file, found mode %s (fail closed)", info.Mode())
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		return nil, fmt.Errorf("scheduler secret file must be exactly 0600, found %#o (fail closed)", perm)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("scheduler secret ownership unverifiable on this platform (fail closed)")
	}
	if int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("scheduler secret must be owned by the running user (uid mismatch; fail closed)")
	}
	if st.Nlink != 1 {
		return nil, fmt.Errorf("scheduler secret has %d links; hardlink aliases are refused (fail closed)", st.Nlink)
	}
	for _, excluded := range excludedPaths {
		if strings.TrimSpace(excluded) == "" {
			continue
		}
		// Metadata only: the excluded file is never opened or read.
		//
		// HARDEN-M2: a declared exclusion that cannot be stat'ed FAILS CLOSED. Previously
		// this branch did `continue`, so a mistyped, deleted or permission-invisible
		// producer path satisfied the required-flag check yet silently produced no
		// exclusion at all - the guarantee did not match the wording. Refusing here makes
		// the enforced statement true: the comparison either happened, or nothing is sent.
		einfo, serr := os.Stat(excluded)
		if serr != nil {
			return nil, fmt.Errorf("declared producer/excluded path cannot be inspected, so the scheduler secret cannot be proven distinct from it (fail closed): %w", serr)
		}
		est, ok := einfo.Sys().(*syscall.Stat_t)
		if !ok {
			return nil, errors.New("declared producer/excluded path yields no device+inode metadata on this platform, so distinctness is unprovable (fail closed)")
		}
		if est.Dev == st.Dev && est.Ino == st.Ino {
			return nil, errors.New("scheduler secret resolves to an excluded file (producer env or alias); a separate scheduler-only secret is required (fail closed)")
		}
	}

	raw, err := io.ReadAll(io.LimitReader(f, SecretMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("scheduler secret unreadable (fail closed): %w", err)
	}
	if len(raw) > SecretMaxBytes {
		return nil, fmt.Errorf("scheduler secret larger than %d bytes (fail closed)", SecretMaxBytes)
	}
	secret := []byte(strings.TrimSpace(string(raw)))
	if len(secret) < SecretMinLen {
		return nil, fmt.Errorf("scheduler secret shorter than %d bytes (fail closed)", SecretMinLen)
	}
	return secret, nil
}

// SignedRequest is one delivery attempt. Secret material appears only inside Signature.
type SignedRequest struct {
	URL        string
	DeliveryID string
	TimestampU int64
	Body       []byte
	Signature  string
}

// The documented OpenBot header family. Exactly these three are sent; the
// Standard-Webhooks "webhook-*" names are NOT sent, because this sender's value format
// and preimage order belong to this family and mixing them conforms to neither.
const (
	HeaderTimestamp  = "X-OpenBot-Timestamp"
	HeaderDeliveryID = "X-OpenBot-Delivery-Id"
	HeaderSignature  = "X-OpenBot-Signature"
)

// Headers renders the signing headers for one attempt. It is the single source of truth
// for what goes on the wire, so a test can assert the contract without opening a socket.
func Headers(req SignedRequest) map[string]string {
	return map[string]string{
		HeaderTimestamp:  strconv.FormatInt(req.TimestampU, 10),
		HeaderDeliveryID: req.DeliveryID,
		HeaderSignature:  req.Signature,
	}
}

// Response is a transport result. Status 0 means the outcome is indeterminate.
type Response struct {
	Status int
	Body   string
}

// Sender delivers one signed request. Tests use an in-process fake: no socket is ever
// opened in tests, so "no real network" holds by construction.
type Sender interface {
	Send(ctx context.Context, req SignedRequest) (Response, error)
}

// BuildRequest renders and signs one attempt for the given handoff.
func BuildRequest(url string, secret []byte, key delivery.SlotKey, h Handoff, now time.Time) (SignedRequest, error) {
	if strings.TrimSpace(url) == "" {
		return SignedRequest{}, errors.New("route url required")
	}
	if len(secret) < SecretMinLen {
		return SignedRequest{}, errors.New("signing secret missing or too short (fail closed)")
	}
	body, err := h.Body()
	if err != nil {
		return SignedRequest{}, err
	}
	id := DeliveryID(key)
	ts := now.UTC().Unix()
	return SignedRequest{
		URL:        url,
		DeliveryID: id,
		TimestampU: ts,
		Body:       body,
		Signature:  Sign(secret, ts, id, body),
	}, nil
}

// HTTPSender is the production transport. It is never exercised by tests, because tests
// must open no socket; it is reached only when the Owner runs the scheduler against a
// real route, which no stage below Stage 4 authorises.
type HTTPSender struct {
	Client *http.Client
}

// Send implements Sender. Redirects are refused and the response body is truncated.
func (s *HTTPSender) Send(ctx context.Context, req SignedRequest) (Response, error) {
	client := s.Client
	if client == nil {
		client = &http.Client{
			Timeout: 20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("redirects refused")
			},
		}
	}
	// bytes.NewReader, not a string round-trip: the signed bytes and the sent bytes must
	// be identical, and ContentLength is then set from the same buffer.
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for name, value := range Headers(req) {
		httpReq.Header.Set(name, value)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		// Status 0 with an error is indeterminate: the request may or may not have landed.
		return Response{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return Response{Status: resp.StatusCode, Body: string(body)}, nil
}

// Outcome classifies one attempt. The classes are deliberately distinct: 202 is
// acceptance, never completion, and "ignored busy" is NOT a collection.
type Outcome string

const (
	// OutcomeAccepted: 2xx. The platform accepted the delivery. Not success, not completion.
	OutcomeAccepted Outcome = "accepted"
	// OutcomeIgnored: accepted but explicitly ignored (busy / refused / inactive / filter).
	OutcomeIgnored Outcome = "ignored"
	// OutcomeRetryable: determinate transport failure (429 / 5xx) - bounded retry allowed.
	OutcomeRetryable Outcome = "retryable"
	// OutcomePermanent: determinate rejection (4xx other than 429) - never retried.
	OutcomePermanent Outcome = "permanent"
	// OutcomeIndeterminate: request may have been delivered, response never arrived.
	OutcomeIndeterminate Outcome = "indeterminate"
)

var ignoredBodyPattern = regexp.MustCompile(`(?i)"?(ignored|busy|refused|inactive)"?`)

// Classify maps a transport result onto an Outcome.
func Classify(resp Response, err error) Outcome {
	if err != nil {
		return OutcomeIndeterminate
	}
	switch {
	case resp.Status == 0:
		return OutcomeIndeterminate
	case resp.Status == http.StatusTooManyRequests:
		return OutcomeRetryable
	case resp.Status >= 500:
		return OutcomeRetryable
	case resp.Status >= 200 && resp.Status < 300:
		if ignoredBodyPattern.MatchString(resp.Body) {
			return OutcomeIgnored
		}
		return OutcomeAccepted
	default:
		return OutcomePermanent
	}
}

var (
	anyURLPattern      = regexp.MustCompile(`(?i)\bhttps?://[^\s"'<>]+`)
	signaturePattern   = regexp.MustCompile(`(?i)\bsha256=[A-Za-z0-9+/=_-]+`)
	whsecPattern       = regexp.MustCompile(`(?i)\bwhsec_[A-Za-z0-9+/=_-]+`)
	sigHeaderKVPattern = regexp.MustCompile(`(?i)\b(webhook|svix|x-openbot)-signature\s*[:=]\s*\S+`)
)

// Redact removes credential-shaped and route-shaped substrings from free text before it
// reaches any log, exec-log line, receipt or artifact. Route URLs are treated as
// secret-equivalent, so ALL http(s) URLs are masked - not only the Discord pattern that
// notification.RedactSecrets covers, which is applied afterwards for bearer/token pairs.
func Redact(s string) string {
	out := whsecPattern.ReplaceAllString(s, "[REDACTED_SECRET]")
	out = sigHeaderKVPattern.ReplaceAllString(out, "$1-signature=[REDACTED_SIGNATURE]")
	out = signaturePattern.ReplaceAllString(out, "[REDACTED_SIGNATURE]")
	out = anyURLPattern.ReplaceAllString(out, "[REDACTED_URL]")
	return notification.RedactSecrets(out)
}
