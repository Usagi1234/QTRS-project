package mvp

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
)

// Exact decimals for the order boundary (DMVP-07).
//
// Binary floats are fine for an indicator average. They are NOT fine for a
// quantity or a price that is sent to an exchange: 0.1+0.2 is not 0.3, and a
// quantity that is one unit off a step filter is rejected by the venue — or,
// worse, silently adjusted. Every number that leaves this process as an order
// instruction therefore passes through Dec, which is an exact base-10 value
// with a fixed scale, parsed from and rendered to the venue's own string form.
//
// Scale: 1e-8. That covers every BTCUSDT USDⓈ-M filter observed on the Demo
// plane (tick 0.10, step 0.0001) with six orders of magnitude to spare, and
// keeps an int64 mantissa valid up to about 9.2e10 — far beyond any price or
// quantity this MVP can submit.

// ErrDecimal marks an unusable decimal value.
var ErrDecimal = errors.New("mvp: value is not an exact usable decimal")

const (
	decDigits = 8
	decScale  = int64(100_000_000)
)

// Dec is an exact decimal with a fixed scale of 1e-8.
type Dec struct{ units int64 }

var (
	decBigScale = big.NewInt(decScale)
	decMaxInt64 = big.NewInt(math.MaxInt64)
	decMinInt64 = big.NewInt(math.MinInt64)
)

// DecZero is the zero value, stated explicitly so a caller never writes Dec{}.
var DecZero = Dec{}

// ParseDec reads an exact decimal from the venue's string form.
//
// It deliberately refuses anything that is not a plain fixed-point number:
// exponents, `NaN`, `Inf`, embedded spaces, a second sign or more than eight
// fractional digits. A venue that starts sending a form this does not accept
// must be handled explicitly, not rounded silently.
func ParseDec(s string) (Dec, error) {
	in := strings.TrimSpace(s)
	if in == "" {
		return DecZero, fmt.Errorf("%w: empty string", ErrDecimal)
	}
	neg := false
	switch in[0] {
	case '+':
		in = in[1:]
	case '-':
		neg = true
		in = in[1:]
	}
	if in == "" {
		return DecZero, fmt.Errorf("%w: sign with no digits", ErrDecimal)
	}
	intPart, fracPart := in, ""
	if i := strings.IndexByte(in, '.'); i >= 0 {
		intPart, fracPart = in[:i], in[i+1:]
	}
	if intPart == "" && fracPart == "" {
		return DecZero, fmt.Errorf("%w: %q has no digits", ErrDecimal, s)
	}
	if len(fracPart) > decDigits {
		return DecZero, fmt.Errorf("%w: %q carries more than %d fractional digits",
			ErrDecimal, s, decDigits)
	}
	digits := intPart + fracPart
	if digits == "" {
		return DecZero, fmt.Errorf("%w: %q has no digits", ErrDecimal, s)
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return DecZero, fmt.Errorf("%w: %q is not a plain fixed-point number", ErrDecimal, s)
		}
	}
	// Scale the fraction up to exactly decDigits places.
	padded := digits + strings.Repeat("0", decDigits-len(fracPart))
	n, ok := new(big.Int).SetString(padded, 10)
	if !ok {
		return DecZero, fmt.Errorf("%w: %q cannot be scaled", ErrDecimal, s)
	}
	if neg {
		n.Neg(n)
	}
	if n.Cmp(decMaxInt64) > 0 || n.Cmp(decMinInt64) < 0 {
		return DecZero, fmt.Errorf("%w: %q is out of the supported range", ErrDecimal, s)
	}
	return Dec{units: n.Int64()}, nil
}

// MustParseDec is ParseDec for a constant that is known good. It panics only
// on a programming error, never on venue input.
func MustParseDec(s string) Dec {
	d, err := ParseDec(s)
	if err != nil {
		panic(err)
	}
	return d
}

// DecFromFloat converts a computed float to an exact decimal, refusing
// anything non-finite or out of range. `name` appears in the error so an
// operator knows which number was rejected.
func DecFromFloat(f float64, name string) (Dec, error) {
	if err := requireFinite(f, name); err != nil {
		return DecZero, err
	}
	scaled := f * float64(decScale)
	if scaled >= math.MaxInt64 || scaled <= math.MinInt64 {
		return DecZero, fmt.Errorf("%w: %s=%v is out of the supported range", ErrDecimal, name, f)
	}
	return Dec{units: int64(math.Round(scaled))}, nil
}

// Float renders the value as a float, for indicators and reports only.
func (d Dec) Float() float64 { return float64(d.units) / float64(decScale) }

// Units exposes the raw scaled mantissa, for a storage column or a test.
func (d Dec) Units() int64 { return d.units }

// String renders the exact value with no exponent and no trailing zero noise.
// This is the form sent to the venue.
func (d Dec) String() string {
	neg := d.units < 0
	u := d.units
	if neg {
		u = -u
	}
	whole := u / decScale
	frac := u % decScale
	out := fmt.Sprintf("%d", whole)
	if frac != 0 {
		f := strings.TrimRight(fmt.Sprintf("%08d", frac), "0")
		out += "." + f
	}
	if neg {
		out = "-" + out
	}
	return out
}

// IsZero, Sign and Cmp are the comparisons a caller needs; there is no
// floating-point equality anywhere in this type.
func (d Dec) IsZero() bool { return d.units == 0 }

// Sign returns -1, 0 or 1.
func (d Dec) Sign() int {
	switch {
	case d.units < 0:
		return -1
	case d.units > 0:
		return 1
	}
	return 0
}

// Cmp compares two values.
func (d Dec) Cmp(o Dec) int {
	switch {
	case d.units < o.units:
		return -1
	case d.units > o.units:
		return 1
	}
	return 0
}

// Add returns d+o, refusing an overflow instead of wrapping.
func (d Dec) Add(o Dec) (Dec, error) {
	sum := d.units + o.units
	if (d.units > 0 && o.units > 0 && sum < 0) || (d.units < 0 && o.units < 0 && sum > 0) {
		return DecZero, fmt.Errorf("%w: addition overflowed", ErrDecimal)
	}
	return Dec{units: sum}, nil
}

// Sub returns d-o.
func (d Dec) Sub(o Dec) (Dec, error) {
	return d.Add(Dec{units: -o.units})
}

// Mul returns d*o, computed through a wide intermediate and rounded half away
// from zero at the fixed scale.
func (d Dec) Mul(o Dec) (Dec, error) {
	prod := new(big.Int).Mul(big.NewInt(d.units), big.NewInt(o.units))
	q, r := new(big.Int).QuoRem(prod, decBigScale, new(big.Int))
	// Round half away from zero.
	twice := new(big.Int).Abs(new(big.Int).Mul(r, big.NewInt(2)))
	if twice.Cmp(decBigScale) >= 0 {
		if prod.Sign() < 0 {
			q.Sub(q, big.NewInt(1))
		} else {
			q.Add(q, big.NewInt(1))
		}
	}
	if q.Cmp(decMaxInt64) > 0 || q.Cmp(decMinInt64) < 0 {
		return DecZero, fmt.Errorf("%w: multiplication overflowed", ErrDecimal)
	}
	return Dec{units: q.Int64()}, nil
}

// Div returns d/o, rounded half away from zero at the fixed scale.
func (d Dec) Div(o Dec) (Dec, error) {
	if o.units == 0 {
		return DecZero, fmt.Errorf("%w: division by zero", ErrDecimal)
	}
	num := new(big.Int).Mul(big.NewInt(d.units), decBigScale)
	den := big.NewInt(o.units)
	q, r := new(big.Int).QuoRem(num, den, new(big.Int))
	twice := new(big.Int).Abs(new(big.Int).Mul(r, big.NewInt(2)))
	if twice.Cmp(new(big.Int).Abs(den)) >= 0 {
		if num.Sign()*den.Sign() < 0 {
			q.Sub(q, big.NewInt(1))
		} else {
			q.Add(q, big.NewInt(1))
		}
	}
	if q.Cmp(decMaxInt64) > 0 || q.Cmp(decMinInt64) < 0 {
		return DecZero, fmt.Errorf("%w: division overflowed", ErrDecimal)
	}
	return Dec{units: q.Int64()}, nil
}

// FloorToStep rounds DOWN to a multiple of step, which is the only safe
// direction for an order quantity: rounding up can exceed a risk bound or a
// max-quantity filter.
func (d Dec) FloorToStep(step Dec) (Dec, error) {
	if step.units <= 0 {
		return DecZero, fmt.Errorf("%w: step must be positive", ErrDecimal)
	}
	q := d.units / step.units
	if d.units < 0 && d.units%step.units != 0 {
		q--
	}
	return Dec{units: q * step.units}, nil
}

// RoundToTick rounds to the NEAREST multiple of tick, which is what a venue
// does to a price. A protective price is checked against the position side
// after rounding, never assumed still correct.
func (d Dec) RoundToTick(tick Dec) (Dec, error) {
	if tick.units <= 0 {
		return DecZero, fmt.Errorf("%w: tick must be positive", ErrDecimal)
	}
	q := d.units / tick.units
	rem := d.units % tick.units
	if rem != 0 {
		if rem*2 >= tick.units {
			q++
		} else if -rem*2 >= tick.units {
			q--
		}
	}
	return Dec{units: q * tick.units}, nil
}

// IsMultipleOf reports whether the value sits exactly on a filter grid.
func (d Dec) IsMultipleOf(step Dec) bool {
	if step.units <= 0 {
		return false
	}
	return d.units%step.units == 0
}

// requireFinite is the single guard against NaN and ±Inf entering any
// calculation, bound or stored value.
func requireFinite(f float64, name string) error {
	if math.IsNaN(f) {
		return fmt.Errorf("%w: %s is NaN", ErrDecimal, name)
	}
	if math.IsInf(f, 0) {
		return fmt.Errorf("%w: %s is infinite", ErrDecimal, name)
	}
	return nil
}
