package demo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// healthyVenue installs the full read-only surface as it was actually observed
// on the Demo plane on 2026-12-11, so the diagnosis under test runs against the
// shape that produced the finding.
func healthyVenue(t *testing.T) *venueFixture {
	t.Helper()
	f := newVenueFixture(t)
	f.on(PathTime, fmt.Sprintf(`{"serverTime":%d}`, time.Now().UnixMilli()))
	f.on(PathAccountV3, accountV3NoCapability)
	f.on(PathAccountV2, accountV2WithCapability)
	f.on(PathAPITradingStatus, `{"indicators":{},"updateTime":1765000000000}`)
	f.on(PathBalanceV3, `[{"asset":"USDT","balance":"5000","availableBalance":"5000",
	  "marginAvailable":true},{"asset":"USDC","balance":"5000","availableBalance":"5000",
	  "marginAvailable":true},{"asset":"BTC","balance":"0.01","availableBalance":"0.01",
	  "marginAvailable":true}]`)
	f.on(PathPositionSideDual, `{"dualSidePosition":false}`)
	f.on(PathMultiAssetMargin, `{"multiAssetsMargin":false}`)
	f.on(PathPositionRiskV3, `[]`)
	f.on(PathOpenOrders, `[]`)
	f.on(PathExchangeInfo, `{"symbols":[{"symbol":"BTCUSDT","status":"TRADING",
	  "contractType":"PERPETUAL","pricePrecision":2,"quantityPrecision":4,
	  "orderTypes":["LIMIT","MARKET","STOP","STOP_MARKET","TAKE_PROFIT","TAKE_PROFIT_MARKET",
	                "TRAILING_STOP_MARKET"],
	  "filters":[{"filterType":"PRICE_FILTER","tickSize":"0.10"},
	             {"filterType":"LOT_SIZE","stepSize":"0.0001","minQty":"0.0001","maxQty":"1000"},
	             {"filterType":"MIN_NOTIONAL","notional":"50"},
	             {"filterType":"MARKET_LOT_SIZE","maxQty":"120"}]}]}`)
	f.on(PathCommissionRate, `{"symbol":"BTCUSDT","makerCommissionRate":"0.000200",
	  "takerCommissionRate":"0.000400"}`)
	f.on(PathLeverageBracket, `[{"symbol":"BTCUSDT","brackets":[
	  {"initialLeverage":125,"notionalCap":50000}]}]`)
	return f
}

// TestTheDiagnosisProvesTheCanTradeRootCause reproduces the finding: the newer
// account endpoint does not send the capability booleans at all, and an absent
// boolean decodes to false.
func TestTheDiagnosisProvesTheCanTradeRootCause(t *testing.T) {
	f := healthyVenue(t)
	d := Diagnose(context.Background(), f.client(), "BTCUSDT")

	if d.Verdict != VerdictProven {
		t.Fatalf("verdict %s, want PROVEN\nroot cause: %s\nevidence: %v",
			d.Verdict, d.RootCause, d.Evidence)
	}
	for _, want := range []string{
		"does NOT carry canTrade", "an absent boolean into false", PathAccountV2,
		"CURRENTLY reports canTrade=true", "does NOT establish that an order would be accepted",
	} {
		if !strings.Contains(d.RootCause, want) {
			t.Fatalf("the root cause must state %q:\n%s", want, d.RootCause)
		}
	}
	// THE SCOPE OF THE CLAIM IS THE ASSERTION. An earlier version of this test
	// required six ruled-out causes including "a withheld account permission"
	// and "unfunded account". Those are not supported by the reads that were
	// made: the finding explains ONE endpoint version's omission, and a
	// reported flag is not an accepted order. The test now pins the narrow
	// claim AND the limitations, so the overclaim cannot come back.
	joined := strings.Join(d.RuledOut, " | ")
	for _, want := range []string{"reported canTrade=false", "credential rejection on the reads",
		"clock or recvWindow failure on the reads"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("the ruled-out list must cover %q: %v", want, d.RuledOut)
		}
	}
	for _, forbidden := range []string{"a withheld account permission: the newer endpoint",
		"unfunded account:", "venue-side quantitative restriction:"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("the ruled-out list overclaims %q: %v", forbidden, d.RuledOut)
		}
	}
	limits := strings.Join(d.Limitations, " | ")
	for _, want := range []string{"ORDER READINESS IS NOT ESTABLISHED",
		"does NOT rule out a withheld account permission", "READING TAKEN AT ONE INSTANT"} {
		if !strings.Contains(limits, want) {
			t.Fatalf("the limitations must state %q: %v", want, d.Limitations)
		}
	}
	if strings.Contains(strings.Join(d.NextProof, " "), "No fix is needed on the venue side") {
		t.Fatalf("the finding must not claim that nothing is needed on the venue side: %v", d.NextProof)
	}
	if !strings.Contains(strings.Join(d.NextProof, " "), "remains unproven by any read") {
		t.Fatalf("the finding must say what is still unproven: %v", d.NextProof)
	}
	// Every step is a read, and every one of them succeeded.
	if len(d.Steps) < 10 {
		t.Fatalf("the whole read sequence must be recorded: %+v", d.Steps)
	}
	for _, s := range d.Steps {
		if s.Outcome != "OK" {
			t.Fatalf("step %s failed unexpectedly: %s", s.Path, s.Detail)
		}
		if !readOnlyPaths[s.Path] {
			t.Fatalf("step %s is not an allowlisted read", s.Path)
		}
	}
	if d.ClockVerdict != "WITHIN_RECV_WINDOW" {
		t.Fatalf("clock verdict %s", d.ClockVerdict)
	}
	if d.RequestCount != len(f.Seen) {
		t.Fatalf("the request count %d must match the requests the venue saw %d",
			d.RequestCount, len(f.Seen))
	}
}

func TestTheDiagnosisIssuesOnlyAllowlistedReadsAndNoMutation(t *testing.T) {
	f := healthyVenue(t)
	Diagnose(context.Background(), f.client(), "BTCUSDT")
	for _, p := range f.Seen {
		if !readOnlyPaths[p] {
			t.Fatalf("the diagnosis requested a non-allowlisted path %s", p)
		}
		for _, mutating := range []string{
			"/fapi/v1/order", "/fapi/v1/order/test", "/fapi/v1/leverage", "/fapi/v1/marginType",
			"/fapi/v1/positionMargin", "/fapi/v1/allOpenOrders", "/fapi/v1/batchOrders",
			"/fapi/v1/countdownCancelAll", "/fapi/v1/listenKey",
		} {
			if p == mutating {
				t.Fatalf("the diagnosis must never touch %s", p)
			}
		}
	}
	// positionSide/dual is read as a GET; there is no path that could change it.
	if _, ok := readOnlyPaths["/fapi/v1/positionSide/dual"]; !ok {
		t.Fatal("the position-mode read must be allowlisted")
	}
}

func TestTheDiagnosisReportIsSafeToWriteDown(t *testing.T) {
	f := healthyVenue(t)
	d := Diagnose(context.Background(), f.client(), "BTCUSDT")
	body, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	text := string(body)
	for _, forbidden := range []string{testKey, testSecret, "signature=", "X-MBX-APIKEY"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("the report leaked %q", forbidden)
		}
	}
	if !strings.Contains(d.CredentialNote, "never logged") {
		t.Fatalf("the credential note must be a redaction, got %q", d.CredentialNote)
	}
	if strings.Contains(d.CredentialNote, testKey) {
		t.Fatal("the credential note must not contain the key")
	}
}

func TestTheDiagnosisReportsNotReproducedWhenTheVenueSaysCanTradeIsTrue(t *testing.T) {
	f := healthyVenue(t)
	// A venue whose current endpoint DOES report the capability.
	f.on(PathAccountV3, accountV2WithCapability)
	d := Diagnose(context.Background(), f.client(), "BTCUSDT")
	if d.Verdict != VerdictNotReproduced {
		t.Fatalf("verdict %s, want NOT_REPRODUCED: %s", d.Verdict, d.RootCause)
	}
	if !strings.Contains(d.RootCause, "historical") {
		t.Fatalf("the earlier observation must stay on record as historical: %s", d.RootCause)
	}
}

func TestATriggeredTradingStatusIsAProvenVenueSideRestriction(t *testing.T) {
	f := healthyVenue(t)
	// The capability is reported, and it is false, with a venue-side indicator.
	f.on(PathAccountV3, `{"canTrade":false,"canDeposit":true,"canWithdraw":true,
	  "totalWalletBalance":"5000","availableBalance":"5000"}`)
	f.on(PathAPITradingStatus, `{"indicators":{"BTCUSDT":[
	  {"indicator":"UFR","isLocked":true,"plannedRecoverTime":1765000000000}]}}`)
	d := Diagnose(context.Background(), f.client(), "BTCUSDT")
	if d.Verdict != VerdictProven {
		t.Fatalf("verdict %s, want PROVEN: %s", d.Verdict, d.RootCause)
	}
	if !strings.Contains(d.RootCause, "trading-status indicator") {
		t.Fatalf("the root cause must name the indicator: %s", d.RootCause)
	}
}

func TestAnUnfundedAccountIsReportedAsProbableNotProven(t *testing.T) {
	f := healthyVenue(t)
	f.on(PathAccountV3, `{"canTrade":false,"canDeposit":true,"canWithdraw":true,
	  "totalWalletBalance":"0.00000000","availableBalance":"0.00000000"}`)
	f.on(PathBalanceV3, `[{"asset":"USDT","balance":"0","availableBalance":"0",
	  "marginAvailable":false}]`)
	d := Diagnose(context.Background(), f.client(), "BTCUSDT")
	if d.Verdict != VerdictProbable {
		t.Fatalf("verdict %s, want PROBABLE: %s", d.Verdict, d.RootCause)
	}
	if !strings.Contains(d.RootCause, "PROBABLE, not") {
		t.Fatalf("an unproven cause must say so: %s", d.RootCause)
	}
	if len(d.NextProof) == 0 {
		t.Fatal("an unproven cause must state what would prove it")
	}
	if strings.Contains(strings.Join(d.NextProof, " "), "place an order") {
		t.Fatal("the next step must never propose an order")
	}
}

func TestACredentialRejectionIsProvenAndStopsTheCapabilityQuestion(t *testing.T) {
	f := healthyVenue(t)
	for _, p := range []string{PathAccountV3, PathAccountV2, PathAPITradingStatus, PathBalanceV3,
		PathPositionRiskV3, PathOpenOrders, PathCommissionRate, PathLeverageBracket,
		PathPositionSideDual, PathMultiAssetMargin} {
		f.onStatus(p, http.StatusUnauthorized, `{"code":-2015,"msg":"Invalid API-key"}`)
	}
	d := Diagnose(context.Background(), f.client(), "BTCUSDT")
	if d.Verdict != VerdictProven {
		t.Fatalf("verdict %s, want PROVEN: %s", d.Verdict, d.RootCause)
	}
	if !strings.Contains(d.RootCause, "-2015") {
		t.Fatalf("the root cause must name the venue code: %s", d.RootCause)
	}
}

func TestAClockRejectionIsReportedAsAClockProblemNotAPermissionProblem(t *testing.T) {
	f := healthyVenue(t)
	f.onStatus(PathAccountV3, http.StatusBadRequest,
		`{"code":-1021,"msg":"Timestamp for this request is outside of the recvWindow."}`)
	d := Diagnose(context.Background(), f.client(), "BTCUSDT")
	if d.Verdict != VerdictProven {
		t.Fatalf("verdict %s, want PROVEN: %s", d.Verdict, d.RootCause)
	}
	if !strings.Contains(d.RootCause, "clock problem, not a permission problem") {
		t.Fatalf("the two causes must not be confused: %s", d.RootCause)
	}
}

func TestAnUnreadableAccountIsLabelledUnknownRatherThanGuessed(t *testing.T) {
	f := healthyVenue(t)
	f.onStatus(PathAccountV3, http.StatusInternalServerError, `{"code":-1000,"msg":"server error"}`)
	f.onStatus(PathAccountV2, http.StatusInternalServerError, `{"code":-1000,"msg":"server error"}`)
	d := Diagnose(context.Background(), f.client(), "BTCUSDT")
	if d.Verdict != VerdictUnknown {
		t.Fatalf("verdict %s, want UNKNOWN: %s", d.Verdict, d.RootCause)
	}
	if !strings.Contains(d.RootCause, "UNKNOWN") {
		t.Fatalf("the report must say the cause is unknown: %s", d.RootCause)
	}
	if len(d.NextProof) == 0 {
		t.Fatal("an unknown cause must state what would settle it")
	}
	// The failures themselves are the evidence, and they are recorded.
	if len(d.Evidence) == 0 {
		t.Fatal("the failed steps must be reported as evidence")
	}
}

func TestADiagnosisContinuesAfterAPartialFailure(t *testing.T) {
	f := healthyVenue(t)
	f.onStatus(PathLeverageBracket, http.StatusBadRequest, `{"code":-1121,"msg":"Invalid symbol."}`)
	d := Diagnose(context.Background(), f.client(), "BTCUSDT")
	failed := 0
	for _, s := range d.Steps {
		if s.Outcome == "FAILED" {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("exactly one step failed, counted %d", failed)
	}
	if d.Verdict != VerdictProven {
		t.Fatalf("one failed optional read must not change the finding: %s / %s", d.Verdict, d.RootCause)
	}
	if d.Leverage != nil {
		t.Fatal("a failed read must not be reported as a result")
	}
}
