package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// DEMO EXECUTION-PLANE QUOTES (DMVP-01, DMVP-07).
//
// A submission must be sized and bounded against the book of the venue that
// will actually execute it. r1 had no way to read one: the Demo quotes in the
// risk check were supplied by callers and, in practice, by fixtures.
//
// This read is UNSIGNED and carries no credential — a book ticker is public
// data even on the Demo plane — and it has its own small path allowlist, so
// adding it does not widen the signed read-only allowlist in client.go.

// PathBookTicker is the best bid and ask for one symbol.
const PathBookTicker = "/fapi/v1/ticker/bookTicker"

// unsignedPaths is the allowlist for this file.
var unsignedPaths = map[string]bool{
	PathBookTicker: true,
}

// BookTicker is the Demo plane's best bid and ask, in EXACT decimal strings as
// the venue publishes them.
type BookTicker struct {
	Symbol   string `json:"symbol"`
	BidPrice string `json:"bidPrice"`
	BidQty   string `json:"bidQty"`
	AskPrice string `json:"askPrice"`
	AskQty   string `json:"askQty"`
	Time     int64  `json:"time"`
}

// BookTicker reads the best bid and ask for one symbol.
//
// The values are returned as the venue's own strings. Converting them to a
// float here would throw away exactness before the caller has even decided
// what to do with them.
func (c *Client) BookTicker(ctx context.Context, symbol string) (BookTicker, error) {
	if strings.TrimSpace(symbol) == "" {
		return BookTicker{}, errors.New("demo: a book-ticker read needs a symbol")
	}
	q := url.Values{}
	q.Set("symbol", strings.ToUpper(symbol))
	var out BookTicker
	if err := c.getUnsigned(ctx, PathBookTicker, q, &out); err != nil {
		return BookTicker{}, err
	}
	if !strings.EqualFold(out.Symbol, symbol) {
		return BookTicker{}, fmt.Errorf("%w: the venue answered for %q, not %q", ErrVenuePayload,
			out.Symbol, symbol)
	}
	if strings.TrimSpace(out.BidPrice) == "" || strings.TrimSpace(out.AskPrice) == "" {
		return BookTicker{}, fmt.Errorf("%w: the book ticker carries no bid or ask", ErrVenuePayload)
	}
	return out, nil
}

// getUnsigned issues ONE bounded, credential-free GET on an allowlisted path.
func (c *Client) getUnsigned(ctx context.Context, path string, q url.Values, out any) error {
	if !unsignedPaths[path] {
		return fmt.Errorf("%w: %s", ErrPathNotAllowed, path)
	}
	base := "https://" + DemoHost
	if c.testBase != nil {
		base = c.testBase.Scheme + "://" + c.testBase.Host
	}
	u := base + path
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	// Deliberately NO credential header: this read needs none, and sending one
	// where it is not needed is how a key ends up in an unexpected log.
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
	resp, derr := c.hc.Do(req)
	if derr != nil {
		if errors.Is(derr, ErrRedirectRefused) {
			return ErrRedirectRefused
		}
		return fmt.Errorf("demo: request to %s failed (%s)", path, classifyTransport(derr))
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
			Code int64 `json:"code"`
		}
		if json.Unmarshal(body, &ep) == nil {
			ve.Code = ep.Code
		}
		return ve
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%w: %s", ErrVenuePayload, path)
	}
	return nil
}
