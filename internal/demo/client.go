// Package demo contains the Demo (testnet) USDⓈ-M futures execution-plane
// client for QTRS-DEMO-MVP-001.
//
// Scope and safety, by construction rather than by review:
//
//   - The host is a COMPILED-IN CONSTANT. There is no configuration field for
//     it, no redirect is followed and no fallback endpoint exists, so a Demo
//     request can never reach the live authenticated venue.
//   - Only READ-ONLY paths are on the allowlist, and only GET is implemented.
//     There is no method that places, amends or cancels an order, and no
//     method that mutates leverage, margin, position mode or any other
//     account setting. Those are NOT approved for this task, so the code to
//     perform them does not exist here.
//   - Credentials are read from the environment into memory once. They are
//     never written to a file, never passed as a process argument, never
//     logged and never included in an error. Every error returned from this
//     package is built from the venue's status and numeric code only.
//   - Demo data is execution-capability state. It must never be stored or
//     served as public market history (see market.ErrDemoAsPublicHistory).
package demo

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// DemoHost is the ONLY host this client contacts. Official Binance USDⓈ-M
// futures Demo (testnet) REST base, verified 2026-12-11 against
// developers.binance.com/docs/derivatives (USDⓈ-M futures general info).
const DemoHost = "demo-fapi.binance.com"

// DemoWSHost is the official Demo WebSocket base host. It is recorded here for
// the market-data path; this package does not open a WebSocket.
const DemoWSHost = "demo-fstream.binance.com"

// Read-only paths. Anything not listed is refused before a request is built.
const (
	PathTime             = "/fapi/v1/time"
	PathExchangeInfo     = "/fapi/v1/exchangeInfo"
	PathAccountV3        = "/fapi/v3/account"
	PathAccountV2        = "/fapi/v2/account"
	PathBalanceV3        = "/fapi/v3/balance"
	PathBalanceV2        = "/fapi/v2/balance"
	PathPositionRiskV3   = "/fapi/v3/positionRisk"
	PathPositionRiskV2   = "/fapi/v2/positionRisk"
	PathSymbolConfig     = "/fapi/v1/symbolConfig"
	PathOpenAlgoOrders   = "/fapi/v1/openAlgoOrders"
	PathOpenOrders       = "/fapi/v1/openOrders"
	PathPositionSideDual = "/fapi/v1/positionSide/dual"
	PathMultiAssetMargin = "/fapi/v1/multiAssetsMargin"
	PathLeverageBracket  = "/fapi/v1/leverageBracket"
	PathCommissionRate   = "/fapi/v1/commissionRate"
	PathAPITradingStatus = "/fapi/v1/apiTradingStatus"
	PathPremiumIndex     = "/fapi/v1/premiumIndex"
	PathFundingInfo      = "/fapi/v1/fundingInfo"
	PathFundingRate      = "/fapi/v1/fundingRate"
)

var readOnlyPaths = map[string]bool{
	PathTime:           true,
	PathExchangeInfo:   true,
	PathAccountV3:      true,
	PathAccountV2:      true,
	PathBalanceV3:      true,
	PathBalanceV2:      true,
	PathPositionRiskV3: true,
	PathPositionRiskV2: true,
	PathOpenOrders:     true, PathSymbolConfig: true, PathOpenAlgoOrders: true,
	PathPositionSideDual: true,
	PathMultiAssetMargin: true,
	PathLeverageBracket:  true,
	PathCommissionRate:   true,
	PathAPITradingStatus: true,
	PathPremiumIndex:     true,
	PathFundingInfo:      true, PathFundingRate: true,
}

// signedPaths marks the paths that require an API key and a signature.
var signedPaths = map[string]bool{
	PathAccountV3:      true,
	PathAccountV2:      true,
	PathBalanceV3:      true,
	PathBalanceV2:      true,
	PathPositionRiskV3: true,
	PathPositionRiskV2: true,
	PathOpenOrders:     true, PathSymbolConfig: true, PathOpenAlgoOrders: true,
	PathPositionSideDual: true,
	PathMultiAssetMargin: true,
	PathLeverageBracket:  true,
	PathCommissionRate:   true,
	PathAPITradingStatus: true,
}

// Errors. Each class is distinct so a caller stops the right path instead of
// probing alternatives.
var (
	ErrPathNotAllowed      = errors.New("demo: request path is not on the read-only allowlist")
	ErrHostNotAllowed      = errors.New("demo: request host is not the approved Demo host")
	ErrRedirectRefused     = errors.New("demo: redirects are refused")
	ErrCredentialsMissing  = errors.New("demo: Demo API credentials are not present in the environment")
	ErrCredentialsRejected = errors.New("demo: the venue rejected the Demo credentials")
	ErrClockSkew           = errors.New("demo: local clock is too far from the venue clock to sign a request")
	ErrResponseTooLarge    = errors.New("demo: response exceeded the size cap")
	ErrVenuePayload        = errors.New("demo: venue payload did not match the expected shape")
	ErrUnexpectedStatus    = errors.New("demo: unexpected HTTP status")
	// ErrWriteNotApproved is returned by every mutating operation. No real
	// Demo order, test order, cancellation, protection placement or account
	// setting change is approved for QTRS-DEMO-MVP-001.
	ErrWriteNotApproved = errors.New(
		"demo: mutating the Demo account is NOT approved for this task (no order, test order, cancel, " +
			"protection placement, leverage, margin or position-mode change)")
)

// VenueError is a non-2xx Demo response reduced to its status, the venue's own
// numeric code and the path. The raw body is never retained, so a venue
// message can never carry a credential or an account identifier into a log.
type VenueError struct {
	Status int
	Code   int64
	Path   string
}

func (e *VenueError) Error() string {
	return fmt.Sprintf("demo: venue returned HTTP %d (code %d) for %s", e.Status, e.Code, e.Path)
}

// Is maps status/code pairs to the semantic classes a caller must branch on.
func (e *VenueError) Is(target error) bool {
	switch target {
	case ErrUnexpectedStatus:
		return true
	case ErrCredentialsRejected:
		// -2015 invalid key / permissions / IP, -2014 bad key format,
		// -1022 bad signature, -1099 not found/authenticated.
		return e.Code == -2015 || e.Code == -2014 || e.Code == -1022 || e.Code == -1099 ||
			e.Status == http.StatusUnauthorized
	case ErrClockSkew:
		// -1021 timestamp outside recvWindow.
		return e.Code == -1021
	}
	return false
}

// Credentials holds the Demo API key and secret in memory only.
//
// The secret is never exposed: there is no accessor, no String method and no
// JSON tag, and the struct is never logged. Redacted reports a safe
// description instead.
type Credentials struct {
	key    string
	secret string
}

// LoadCredentialsFromEnv reads the Demo credentials from the process
// environment. Nothing is copied to disk and nothing is placed in argv.
func LoadCredentialsFromEnv() (*Credentials, error) {
	key := strings.TrimSpace(os.Getenv("BINANCE_DEMO_API_KEY"))
	secret := strings.TrimSpace(os.Getenv("BINANCE_DEMO_SECRET_KEY"))
	if key == "" || secret == "" {
		return nil, ErrCredentialsMissing
	}
	return &Credentials{key: key, secret: secret}, nil
}

// Redacted describes the credentials without revealing them: only whether each
// part is present and how long it is.
func (c *Credentials) Redacted() string {
	if c == nil {
		return "absent"
	}
	return fmt.Sprintf("api_key present (%d chars), secret present (%d chars), values never logged",
		len(c.key), len(c.secret))
}

// Client is a bounded, redirect-refusing, READ-ONLY Demo client.
type Client struct {
	trialDispatch func(string, string, url.Values) error
	// BeforeRead is an optional pre-dispatch reservation for attended trials.
	BeforeRead func(string) error
	hc         *http.Client
	creds      *Credentials

	// MaxBodyBytes caps every response body.
	MaxBodyBytes int64
	// RecvWindow is the venue's signature validity window in milliseconds.
	RecvWindow int64
	// MaxClockSkew is the largest local-vs-venue offset this client will sign
	// with. Beyond it, signing is refused instead of silently failing.
	MaxClockSkew time.Duration

	// offsetMS is the measured venue-minus-local clock offset, applied to every
	// signed timestamp so a local clock drift does not look like a credential
	// failure.
	offsetMS atomic.Int64
	// offsetKnown records whether SyncClock has run.
	offsetKnown atomic.Bool

	// RequestCount counts actual HTTP requests issued.
	RequestCount int
	// LastWeightHeaders records the venue's own rate headers as observations.
	LastWeightHeaders map[string]string
	// testBase, when set, replaces scheme+host so tests can drive the client
	// against a LOOPBACK stub. It is never set by any production path and is
	// refused for a non-loopback target.
	testBase *url.URL
}

// NewClient builds a read-only Demo client for the compiled-in Demo host.
func NewClient(creds *Credentials) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = true
	return &Client{
		hc: &http.Client{
			Transport: tr,
			Timeout:   20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return ErrRedirectRefused
			},
		},
		creds:             creds,
		MaxBodyBytes:      8 << 20,
		RecvWindow:        5000,
		MaxClockSkew:      30 * time.Second,
		LastWeightHeaders: map[string]string{},
	}
}

// NewLoopbackClientForTest builds a client bound to a loopback stub. It refuses
// any non-loopback base, so a test can never be redirected at a real venue.
func NewLoopbackClientForTest(base string, creds *Credentials) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("demo: unusable test base: %w", err)
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if !(host == "localhost" || (ip != nil && ip.IsLoopback())) {
		return nil, fmt.Errorf("%w: a test base must be loopback", ErrHostNotAllowed)
	}
	c := NewClient(creds)
	c.testBase = u
	return c, nil
}

// SyntheticAPIKey and SyntheticSecret are the FIXED, PUBLIC, NON-SECRET
// credentials of the synthetic loopback venue (R3-06). They authorise nothing
// anywhere: a client holding them can only be built for a loopback base.
const (
	SyntheticAPIKey = "qtrs-synthetic-loopback-key-not-a-credential"
	SyntheticSecret = "qtrs-synthetic-loopback-secret-not-a-credential"
)

// NewSyntheticLoopbackClient builds the production client type bound to a
// LOOPBACK synthetic venue, signing with the fixed synthetic credentials. Real
// credentials are never loaded for it, and a non-loopback base is refused.
func NewSyntheticLoopbackClient(base string) (*Client, error) {
	return NewLoopbackClientForTest(base, &Credentials{key: SyntheticAPIKey, secret: SyntheticSecret})
}

// IsLoopback reports whether this client is bound to a loopback base rather
// than the compiled-in Demo host.
func (c *Client) IsLoopback() bool { return c != nil && c.testBase != nil }

// LoopbackActivation is the activation for a client bound to a LOOPBACK
// synthetic venue: both switches are on only for such a client, so the real
// Demo host can never be activated by it.
func LoopbackActivation(c *Client) Activation {
	if !c.IsLoopback() {
		return Activation{Note: "loopback activation refused: the client is not bound to a loopback venue"}
	}
	return Activation{PolicyTradingEnabled: true, OperatorApproved: true,
		Note: "synthetic loopback venue only: no Demo host is reachable from this client"}
}

// endpoint builds the absolute URL for an allowlisted path and asserts the
// host it is about to contact.
func (c *Client) endpoint(path string, q url.Values) (string, error) {
	if !readOnlyPaths[path] {
		return "", fmt.Errorf("%w: %s", ErrPathNotAllowed, path)
	}
	base := "https://" + DemoHost
	if c.testBase != nil {
		base = c.testBase.Scheme + "://" + c.testBase.Host
	}
	u, err := url.Parse(base + path)
	if err != nil {
		return "", err
	}
	u.RawQuery = q.Encode()
	if c.testBase == nil && u.Hostname() != DemoHost {
		return "", ErrHostNotAllowed
	}
	return u.String(), nil
}

// SyncClock reads the venue clock once and records the offset. It is a public,
// unsigned call, so it works before any credential is proven.
func (c *Client) SyncClock(ctx context.Context) (offset time.Duration, roundTrip time.Duration, err error) {
	start := time.Now()
	var out struct {
		ServerTime int64 `json:"serverTime"`
	}
	if err := c.getJSON(ctx, PathTime, url.Values{}, &out); err != nil {
		return 0, 0, err
	}
	rt := time.Since(start)
	if out.ServerTime <= 0 {
		return 0, rt, fmt.Errorf("%w: serverTime missing", ErrVenuePayload)
	}
	// Estimate the venue clock at the midpoint of the round trip.
	localMid := start.Add(rt / 2).UnixMilli()
	c.offsetMS.Store(out.ServerTime - localMid)
	c.offsetKnown.Store(true)
	return time.Duration(c.offsetMS.Load()) * time.Millisecond, rt, nil
}

// ClockOffset reports the measured offset, and whether it has been measured.
func (c *Client) ClockOffset() (time.Duration, bool) {
	return time.Duration(c.offsetMS.Load()) * time.Millisecond, c.offsetKnown.Load()
}

// sign appends the timestamp, recvWindow and HMAC-SHA256 signature. The secret
// is used here and nowhere else, and it never leaves this function.
func (c *Client) sign(q url.Values) (url.Values, error) {
	if c.creds == nil {
		return nil, ErrCredentialsMissing
	}
	if c.offsetKnown.Load() {
		if skew := time.Duration(c.offsetMS.Load()) * time.Millisecond; skew > c.MaxClockSkew || skew < -c.MaxClockSkew {
			return nil, fmt.Errorf("%w: measured offset %s exceeds %s", ErrClockSkew, skew, c.MaxClockSkew)
		}
	}
	signed := url.Values{}
	for k, v := range q {
		signed[k] = v
	}
	signed.Set("recvWindow", strconv.FormatInt(c.RecvWindow, 10))
	signed.Set("timestamp", strconv.FormatInt(time.Now().UnixMilli()+c.offsetMS.Load(), 10))
	payload := signed.Encode()
	mac := hmac.New(sha256.New, []byte(c.creds.secret))
	_, _ = mac.Write([]byte(payload))
	signed.Set("signature", hex.EncodeToString(mac.Sum(nil)))
	return signed, nil
}

// getJSON issues ONE bounded GET and decodes the response.
func (c *Client) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	return c.readJSON(ctx, path, q, out, nil)
}

// readJSON repeats a signed read ONCE after re-reading the venue clock when the
// venue (or this client) refused its timestamp. The local clock can be stepped
// while the process runs, which makes the offset measured at startup wrong.
func (c *Client) readJSON(ctx context.Context, path string, q url.Values, out any, proof *ReadProvenance) error {
	err := c.readOnce(ctx, path, q, out, proof)
	if signedPaths[path] && c.clockRefreshed(ctx, err) {
		return c.readOnce(ctx, path, q, out, proof)
	}
	return err
}

// clockRefreshed re-measures the venue clock after a timestamp refusal and
// reports whether it succeeded. An attended trial counts every request, so it
// never sends this extra one.
func (c *Client) clockRefreshed(ctx context.Context, err error) bool {
	if !errors.Is(err, ErrClockSkew) || c.trialDispatch != nil {
		return false
	}
	_, _, serr := c.SyncClock(ctx)
	return serr == nil
}

func (c *Client) readOnce(ctx context.Context, path string, q url.Values, out any, proof *ReadProvenance) error {
	if signedPaths[path] {
		s, err := c.sign(q)
		if err != nil {
			return err
		}
		q = s
	}
	endpoint, err := c.endpoint(path, q)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if signedPaths[path] {
		if c.creds == nil {
			return ErrCredentialsMissing
		}
		req.Header.Set("X-MBX-APIKEY", c.creds.key)
	}
	if c.BeforeRead != nil {
		if err := c.BeforeRead(path); err != nil {
			return err
		}
	}
	if c.trialDispatch != nil {
		if e := c.trialDispatch("GET", path, q); e != nil {
			return e
		}
	}
	c.RequestCount++
	resp, err := c.hc.Do(req)
	if err != nil {
		if errors.Is(err, ErrRedirectRefused) {
			return ErrRedirectRefused
		}
		// The URL in a transport error can contain the signed query, so it is
		// never propagated.
		return fmt.Errorf("demo: request to %s failed (%s)", path, classifyTransport(err))
	}
	for k, v := range resp.Header {
		uk := strings.ToUpper(k)
		if strings.HasPrefix(uk, "X-MBX-USED-WEIGHT") || strings.HasPrefix(uk, "X-MBX-ORDER-COUNT") {
			c.LastWeightHeaders[uk] = strings.Join(v, ",")
		}
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, c.MaxBodyBytes+1))
	_ = resp.Body.Close()
	if rerr != nil {
		return fmt.Errorf("demo: reading the response for %s failed", path)
	}
	if int64(len(body)) > c.MaxBodyBytes {
		return ErrResponseTooLarge
	}
	if resp.StatusCode != http.StatusOK {
		ve := &VenueError{Status: resp.StatusCode, Path: path}
		var ep struct {
			Code int64  `json:"code"`
			Msg  string `json:"msg"`
		}
		if json.Unmarshal(body, &ep) == nil {
			ve.Code = ep.Code
		}
		return ve
	}
	if proof != nil {
		sum := sha256.Sum256(body)
		*proof = ReadProvenance{Path: path, Host: req.URL.Hostname(), AtUTC: time.Now().UTC(),
			PayloadSHA256: hex.EncodeToString(sum[:]), PayloadBytes: len(body)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%w: %s", ErrVenuePayload, path)
	}
	return nil
}

// ReadProvenance is where one read came from and what exactly it returned.
type ReadProvenance struct {
	Path          string    `json:"path"`
	Host          string    `json:"host"`
	AtUTC         time.Time `json:"at_utc"`
	PayloadSHA256 string    `json:"payload_sha256"`
	PayloadBytes  int       `json:"payload_bytes"`
}

func classifyTransport(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "network timeout"
	}
	var de *net.DNSError
	if errors.As(err, &de) {
		return "dns resolution failed"
	}
	return "transport error"
}

// SetTrialTransport attaches the attended, pre-dispatch quota check before use.
func (c *Client) SetTrialTransport(t http.RoundTripper, check func(string, string, url.Values) error) {
	c.hc.Transport = t
	c.trialDispatch = check
}
