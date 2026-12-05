package delivery

import "time"

// Clock is the production time seam (C-13). Tests inject FakeClock via Now fields / Clock values.
type Clock interface {
	Now() time.Time
}

// SystemClock uses the wall clock in UTC.
type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now().UTC() }

// FuncClock adapts a Now func into Clock.
type FuncClock struct{ F func() time.Time }

func (c FuncClock) Now() time.Time {
	if c.F == nil {
		return time.Now().UTC()
	}
	return c.F().UTC()
}
