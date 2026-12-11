package market

import (
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestDecimalIsExactWhereFloatIsNot(t *testing.T) {
	// The classic binary-floating-point failure: 0.1+0.1+0.1 != 0.3.
	var f float64
	for i := 0; i < 3; i++ {
		f += 0.1
	}
	if f == 0.3 {
		t.Skip("float64 behaved exactly on this platform; the exactness test below still applies")
	}

	a := MustParseDec("0.1")
	sum := SumDec([]Dec{a, a, a})
	if got := sum.String(); got != "0.3" {
		t.Fatalf("exact decimal sum = %q, want \"0.3\"", got)
	}
	if !EqualDec(sum, MustParseDec("0.3")) {
		t.Fatal("exact decimal sum must equal 0.3")
	}
}

func TestDecimalPreservesVenueTextForm(t *testing.T) {
	for _, s := range []string{"0.10", "61234.50", "0.000000010000", "1000", "-0.25"} {
		d, err := ParseDec(s)
		if err != nil {
			t.Fatalf("ParseDec(%q): %v", s, err)
		}
		if got := d.String(); got != s {
			t.Fatalf("round trip of %q produced %q", s, got)
		}
	}
}

func TestDecimalRejectsLossyOrAmbiguousInput(t *testing.T) {
	for _, s := range []string{"", " ", "1.2.3", "1e5", "1E5", "NaN", "Inf", "0x10", "1,5", "1 ", "--1", "+", ".", "abc"} {
		if _, err := ParseDec(s); !errors.Is(err, ErrNotDecimal) {
			t.Fatalf("ParseDec(%q) must reject the input, got %v", s, err)
		}
	}
	if _, err := ParseNonNegativeDec("-1"); !errors.Is(err, ErrNegative) {
		t.Fatalf("negative volume must be rejected, got %v", err)
	}
}

func TestDecimalCompareAcrossScales(t *testing.T) {
	if !EqualDec(MustParseDec("1.50"), MustParseDec("1.5")) {
		t.Fatal("1.50 and 1.5 must compare equal")
	}
	if CmpDec(MustParseDec("1.5"), MustParseDec("1.50001")) >= 0 {
		t.Fatal("1.5 must be less than 1.50001")
	}
	if got := MaxDec(MustParseDec("61000.10"), MustParseDec("61000.2")).String(); got != "61000.2" {
		t.Fatalf("MaxDec = %q", got)
	}
	if got := MinDec(MustParseDec("61000.10"), MustParseDec("61000.2")).String(); got != "61000.10" {
		t.Fatalf("MinDec = %q", got)
	}
}

func TestDecimalSumOfManySmallValuesStaysExact(t *testing.T) {
	// 1000 additions of 0.001 must be exactly 1.000, which float64 cannot
	// guarantee.
	vals := make([]Dec, 0, 1000)
	for i := 0; i < 1000; i++ {
		vals = append(vals, MustParseDec("0.001"))
	}
	sum := SumDec(vals)
	if !EqualDec(sum, MustParseDec("1")) {
		t.Fatalf("sum of 1000 x 0.001 = %q, want exactly 1", sum.String())
	}
	// Document the float comparison for the record.
	var f float64
	for i := 0; i < 1000; i++ {
		f += 0.001
	}
	if strconv.FormatFloat(f, 'f', -1, 64) == "1" && sum.String() != "1.000" {
		t.Log("float64 happened to be exact here; decimal path is exact by construction")
	}
}

func TestZeroValueDecIsExactZero(t *testing.T) {
	var z Dec
	if !z.IsZero() || z.Sign() != 0 {
		t.Fatal("zero value Dec must be exact zero")
	}
	if got := AddDec(z, MustParseDec("2.5")).String(); got != "2.5" {
		t.Fatalf("zero + 2.5 = %q", got)
	}
}

func TestFitsNumericRejectsRoundingAndOverflow(t *testing.T) {
	cases := []struct {
		value   string
		wantErr error
	}{
		// Exactly at the limit: 12 decimals is fine.
		{"0.000000000001", nil},
		{"60000.123456789012", nil},
		// Trailing zeros are not significant: this needs scale 1, not 15.
		{"0.100000000000000", nil},
		{"-60000.000000000001", nil},
		// 13 decimals would be silently rounded by NUMERIC(38,12).
		{"0.0000000000001", ErrScaleTooLarge},
		{"60000.1234567890123", ErrScaleTooLarge},
		// NUMERIC(38,12) leaves 26 integer digits.
		{"12345678901234567890123456", nil},
		{"123456789012345678901234567", ErrMagnitudeTooLarge},
	}
	for _, tc := range cases {
		err := FitsNumeric(MustParseDec(tc.value), PriceQtyPrecision, PriceQtyScale)
		if tc.wantErr == nil && err != nil {
			t.Fatalf("FitsNumeric(%s) = %v, want nil", tc.value, err)
		}
		if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
			t.Fatalf("FitsNumeric(%s) = %v, want %v", tc.value, err, tc.wantErr)
		}
	}
}

func TestFundingRateScaleIsWiderThanPriceScale(t *testing.T) {
	// 18 decimals is valid for a funding rate and invalid for a price.
	rate := MustParseDec("-0.000012345678901234")
	if err := RequireFundingRate("funding_rate", rate); err != nil {
		t.Fatalf("funding rate with 18 decimals rejected: %v", err)
	}
	if err := RequirePriceQty("price", rate); !errors.Is(err, ErrScaleTooLarge) {
		t.Fatalf("an 18-decimal value must not pass the price gate, got %v", err)
	}
	if _, err := SQLFundingRate("funding_rate", MustParseDec("0.0000000000000000001")); !errors.Is(err, ErrScaleTooLarge) {
		t.Fatalf("19 decimals must be refused for a funding rate, got %v", err)
	}
}

func TestSQLNumericRefusesBeforeRenderingAndKeepsExactText(t *testing.T) {
	if _, err := SQLNumeric("base_volume", MustParseDec("0.0000000000001")); !errors.Is(err, ErrScaleTooLarge) {
		t.Fatalf("SQLNumeric must refuse an over-scale value, got %v", err)
	}
	got, err := SQLNumeric("quote_volume", MustParseDec("60.000000000001"))
	if err != nil {
		t.Fatalf("SQLNumeric: %v", err)
	}
	if got != "60.000000000001" {
		t.Fatalf("SQLNumeric rendered %q, want the exact input text", got)
	}
}

func TestExactSummationDoesNotDriftOrOverflow(t *testing.T) {
	// A float64 accumulator loses this; Dec must not.
	var acc Dec
	for i := 0; i < 1000; i++ {
		acc = AddDec(acc, MustParseDec("0.000000000001"))
	}
	if acc.String() != "0.000000001000" {
		t.Fatalf("sum of 1000 x 1e-12 = %s", acc.String())
	}
	if err := RequirePriceQty("sum", acc); err != nil {
		t.Fatalf("the exact sum must still fit the column: %v", err)
	}

	// Large magnitudes stay exact and are caught when they outgrow the column.
	big := MustParseDec("12345678901234567890123456")
	doubled := AddDec(big, big)
	if doubled.String() != "24691357802469135780246912" {
		t.Fatalf("exact doubling failed: %s", doubled.String())
	}
	if err := RequirePriceQty("doubled", doubled); err != nil {
		t.Fatalf("26 integer digits must still fit: %v", err)
	}
	overflow := AddDec(doubled, MustParseDec("90000000000000000000000000"))
	if err := RequirePriceQty("overflow", overflow); !errors.Is(err, ErrMagnitudeTooLarge) {
		t.Fatalf("27 integer digits must be refused, got %v", err)
	}
}

func TestAggregateOverflowIsReportedNotSilent(t *testing.T) {
	// Volumes that sum past the column precision must surface as an error at
	// validation time, not as a rounded row.
	base := MustParseDec("99999999999999999999999999")
	c := TradeCandle{
		Series:             tradeSeries(TF1m.Code, ProvenanceNative),
		OpenTime:           time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC),
		CloseTimeExclusive: time.Date(2200, 1, 1, 0, 1, 0, 0, time.UTC),
		Open:               MustParseDec("1.0"),
		High:               MustParseDec("1.0"),
		Low:                MustParseDec("1.0"),
		Close:              MustParseDec("1.0"),
		BaseVolume:         AddDec(base, base),
		QuoteVolume:        MustParseDec("1.0"),
		TakerBuyBase:       MustParseDec("0.0"),
		TakerBuyQuote:      MustParseDec("0.0"),
		IsFinal:            true,
		Temporal: Temporal{ObservedAt: time.Date(2200, 1, 1, 0, 1, 1, 0, time.UTC),
			AvailabilityAt: time.Date(2200, 1, 1, 0, 1, 1, 0, time.UTC)},
	}
	if err := c.Validate(); !errors.Is(err, ErrMagnitudeTooLarge) {
		t.Fatalf("an overflowing volume must be rejected, got %v", err)
	}
}
