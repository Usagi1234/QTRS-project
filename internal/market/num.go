package market

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// Dec is an exact base-10 decimal: value = unscaled / 10^scale.
//
// Prices and quantities never pass through float64 anywhere in this package.
// Binance returns plain decimal strings; they are parsed into Dec, carried as
// Dec, summed as Dec, and written to NUMERIC columns as decimal strings.
type Dec struct {
	unscaled big.Int
	scale    int32
}

var (
	// ErrNotDecimal is returned for anything that is not a plain decimal.
	ErrNotDecimal = errors.New("market: value is not a plain decimal string")
	// ErrNegative is returned when a non-negative value was required.
	ErrNegative = errors.New("market: value must not be negative")
)

// ParseDec parses a plain decimal string such as "0.10" or "-12345.678".
// Exponent notation, NaN, Inf, spaces and empty strings are rejected so that
// no lossy or ambiguous numeric ever enters the pipeline.
func ParseDec(s string) (Dec, error) {
	if s != strings.TrimSpace(s) || s == "" {
		return Dec{}, fmt.Errorf("%w: %q", ErrNotDecimal, s)
	}
	body := s
	neg := false
	switch body[0] {
	case '+':
		body = body[1:]
	case '-':
		neg = true
		body = body[1:]
	}
	if body == "" {
		return Dec{}, fmt.Errorf("%w: %q", ErrNotDecimal, s)
	}
	intPart, fracPart := body, ""
	if i := strings.IndexByte(body, '.'); i >= 0 {
		intPart = body[:i]
		fracPart = body[i+1:]
		if strings.IndexByte(fracPart, '.') >= 0 {
			return Dec{}, fmt.Errorf("%w: %q", ErrNotDecimal, s)
		}
	}
	if intPart == "" && fracPart == "" {
		return Dec{}, fmt.Errorf("%w: %q", ErrNotDecimal, s)
	}
	for _, part := range []string{intPart, fracPart} {
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return Dec{}, fmt.Errorf("%w: %q", ErrNotDecimal, s)
			}
		}
	}
	digits := intPart + fracPart
	if digits == "" {
		return Dec{}, fmt.Errorf("%w: %q", ErrNotDecimal, s)
	}
	var d Dec
	if _, ok := d.unscaled.SetString(digits, 10); !ok {
		return Dec{}, fmt.Errorf("%w: %q", ErrNotDecimal, s)
	}
	if neg {
		d.unscaled.Neg(&d.unscaled)
	}
	d.scale = int32(len(fracPart))
	return d, nil
}

// MustParseDec is ParseDec for compile-time constants in tests and fixtures.
func MustParseDec(s string) Dec {
	d, err := ParseDec(s)
	if err != nil {
		panic(err)
	}
	return d
}

// ParseNonNegativeDec parses and rejects negative values (volumes, counts).
func ParseNonNegativeDec(s string) (Dec, error) {
	d, err := ParseDec(s)
	if err != nil {
		return Dec{}, err
	}
	if d.Sign() < 0 {
		return Dec{}, fmt.Errorf("%w: %q", ErrNegative, s)
	}
	return d, nil
}

// Scale returns the number of digits after the decimal point.
func (d Dec) Scale() int32 { return d.scale }

// Sign returns -1, 0 or +1.
func (d Dec) Sign() int { return d.unscaled.Sign() }

// IsZero reports whether the value is exactly zero.
func (d Dec) IsZero() bool { return d.unscaled.Sign() == 0 }

// String renders the canonical decimal form, preserving the parsed scale.
func (d Dec) String() string {
	if d.scale == 0 {
		return d.unscaled.String()
	}
	neg := d.unscaled.Sign() < 0
	abs := new(big.Int).Abs(&d.unscaled).String()
	for int32(len(abs)) <= d.scale {
		abs = "0" + abs
	}
	cut := int32(len(abs)) - d.scale
	out := abs[:cut] + "." + abs[cut:]
	if neg {
		out = "-" + out
	}
	return out
}

// rescale returns the unscaled integer of d expressed at the target scale.
// Only upscaling is performed, which is always exact.
func (d Dec) rescaleTo(scale int32) *big.Int {
	out := new(big.Int).Set(&d.unscaled)
	if scale <= d.scale {
		return out
	}
	mul := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale-d.scale)), nil)
	return out.Mul(out, mul)
}

func maxScale(a, b Dec) int32 {
	if a.scale > b.scale {
		return a.scale
	}
	return b.scale
}

// AddDec returns a+b exactly. The result scale is max(scale(a), scale(b)).
func AddDec(a, b Dec) Dec {
	s := maxScale(a, b)
	var out Dec
	out.scale = s
	out.unscaled.Add(a.rescaleTo(s), b.rescaleTo(s))
	return out
}

// SumDec adds a slice exactly. The zero value of Dec is exact zero.
func SumDec(values []Dec) Dec {
	var acc Dec
	for _, v := range values {
		acc = AddDec(acc, v)
	}
	return acc
}

// CmpDec compares a and b exactly: -1, 0 or +1.
func CmpDec(a, b Dec) int {
	s := maxScale(a, b)
	return a.rescaleTo(s).Cmp(b.rescaleTo(s))
}

// EqualDec reports exact numeric equality, ignoring trailing-zero differences.
func EqualDec(a, b Dec) bool { return CmpDec(a, b) == 0 }

// MaxDec returns the larger of a and b, preserving the winner's own text form.
func MaxDec(a, b Dec) Dec {
	if CmpDec(a, b) >= 0 {
		return a
	}
	return b
}

// MinDec returns the smaller of a and b.
func MinDec(a, b Dec) Dec {
	if CmpDec(a, b) <= 0 {
		return a
	}
	return b
}

// Column precision of the market schema. PostgreSQL silently ROUNDS a value
// whose scale exceeds the column scale, so every value is checked against its
// column before it can reach SQL. Nothing is rounded locally either: an
// out-of-range value is an error, never a quietly adjusted number.
const (
	// PriceQtyPrecision/PriceQtyScale match NUMERIC(38,12) used for prices,
	// quantities and open interest.
	PriceQtyPrecision int32 = 38
	PriceQtyScale     int32 = 12
	// FundingRatePrecision/FundingRateScale match NUMERIC(38,18).
	FundingRatePrecision int32 = 38
	FundingRateScale     int32 = 18
)

var (
	// ErrScaleTooLarge is returned when a value has more decimal places than
	// its target column can store exactly.
	ErrScaleTooLarge = errors.New("market: value has more decimal places than the column stores exactly")
	// ErrMagnitudeTooLarge is returned when a value needs more significant
	// digits than the target column allows.
	ErrMagnitudeTooLarge = errors.New("market: value exceeds the column precision")
)

// significantDigits returns the number of digits in the unscaled integer,
// ignoring the sign. Exact zero counts as one digit.
func (d Dec) significantDigits() int32 {
	abs := new(big.Int).Abs(&d.unscaled).String()
	return int32(len(abs))
}

// trimmedScale returns the smallest scale that still represents the value
// exactly, i.e. the scale after dropping trailing zeros in the fraction.
// "0.100" has scale 3 but trimmed scale 1; it fits a NUMERIC(_,1) column
// exactly, so rejecting it would be wrong.
func (d Dec) trimmedScale() int32 {
	if d.scale <= 0 || d.unscaled.Sign() == 0 {
		if d.unscaled.Sign() == 0 {
			return 0
		}
		return d.scale
	}
	u := new(big.Int).Abs(&d.unscaled)
	ten := big.NewInt(10)
	q, r := new(big.Int), new(big.Int)
	scale := d.scale
	for scale > 0 {
		q.QuoRem(u, ten, r)
		if r.Sign() != 0 {
			break
		}
		u.Set(q)
		scale--
	}
	return scale
}

// FitsNumeric reports whether d can be stored in NUMERIC(precision, scale)
// with no rounding and no overflow. It is the single gate used before any
// decimal is rendered into SQL.
func FitsNumeric(d Dec, precision, scale int32) error {
	ts := d.trimmedScale()
	if ts > scale {
		return fmt.Errorf("%w: value %s needs scale %d, column stores %d",
			ErrScaleTooLarge, d.String(), ts, scale)
	}
	// Integer digits required, independent of the stored scale.
	intDigits := d.significantDigits() - d.scale
	if intDigits < 1 {
		intDigits = 1
	}
	if intDigits > precision-scale {
		return fmt.Errorf("%w: value %s needs %d integer digits, column allows %d",
			ErrMagnitudeTooLarge, d.String(), intDigits, precision-scale)
	}
	return nil
}

// RequirePriceQty enforces NUMERIC(38,12) for a price, quantity or open
// interest value. The field name is included so a rejection says which value
// failed without printing a whole record.
func RequirePriceQty(field string, d Dec) error {
	if err := FitsNumeric(d, PriceQtyPrecision, PriceQtyScale); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}

// RequireFundingRate enforces NUMERIC(38,18) for a funding rate.
func RequireFundingRate(field string, d Dec) error {
	if err := FitsNumeric(d, FundingRatePrecision, FundingRateScale); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}

// SQLNumeric renders d for a NUMERIC(38,12) column after checking that it
// fits exactly. Callers must use this instead of String() on any write path.
func SQLNumeric(field string, d Dec) (string, error) {
	if err := RequirePriceQty(field, d); err != nil {
		return "", err
	}
	return d.String(), nil
}

// SQLFundingRate renders d for a NUMERIC(38,18) column after checking fit.
func SQLFundingRate(field string, d Dec) (string, error) {
	if err := RequireFundingRate(field, d); err != nil {
		return "", err
	}
	return d.String(), nil
}
