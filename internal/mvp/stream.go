package mvp

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"
)

// The LIVE STREAM adapter (DMVP-01).
//
// r1 shipped a dependency-free RFC 6455 client (WSConn) and the BarStream
// interface the feed consumes, and nothing connected the two. This is the
// missing piece: a dialer that opens the venue's kline stream and presents it
// as a BarStream, with a read deadline so a silent connection is treated as a
// dead one rather than waited on forever.

// wsBarStream adapts one WebSocket connection to the BarStream the feed reads.
type wsBarStream struct {
	conn *WSConn
	// readTimeout bounds one Recv. A venue stream that goes quiet is a
	// RECONNECT condition, not something to block on: the feed's own
	// reconnect-and-reconcile loop then repairs the window.
	readTimeout time.Duration
}

// Recv returns the next payload, or ErrWSClosed when the stream ended.
func (s *wsBarStream) Recv(ctx context.Context) (StreamMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.readTimeout > 0 {
		if err := s.conn.SetReadDeadline(time.Now().Add(s.readTimeout)); err != nil {
			return nil, err
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = s.conn.conn.Close() })
	defer stop()
	msg, err := s.conn.ReadMessage()
	if err != nil {
		return nil, err
	}
	return StreamMessage(msg), nil
}

// Close closes the underlying connection.
func (s *wsBarStream) Close() error { return s.conn.Close() }

var _ BarStream = (*wsBarStream)(nil)

// NewKlineStreamDialer builds the StreamDialer the feed reconnects with.
//
// The host is pinned to the public production stream host: a configurable host
// in a market-data path is a way to end up making decisions on another
// market's prices, or on a host nobody audited.
func NewKlineStreamDialer(symbol, interval string, readTimeout time.Duration) (StreamDialer, error) {
	sym := strings.TrimSpace(symbol)
	if sym == "" {
		return nil, fmt.Errorf("%w: a stream needs a symbol", ErrInvalidMarketData)
	}
	if strings.TrimSpace(interval) == "" {
		return nil, fmt.Errorf("%w: a stream needs an interval", ErrInvalidMarketData)
	}
	if readTimeout <= 0 {
		readTimeout = 90 * time.Second
	}
	path := KlineStreamPath(sym, interval)
	return func(ctx context.Context) (BarStream, error) {
		conn, err := DialWS(ctx, PublicStreamHost, path)
		if err != nil {
			return nil, err
		}
		return &wsBarStream{conn: conn, readTimeout: readTimeout}, nil
	}, nil
}

// NewPipeStreamDialer is the LOOPBACK seam used by tests.
//
// It dials nothing: the caller supplies an already-connected transport, which
// in the tests is an in-process pipe. There is deliberately no way to point the
// production dialer at a substituted host — a configurable market-data endpoint
// is a way to end up trading on data nobody audited.
func NewPipeStreamDialer(connect func(context.Context) (net.Conn, error),
	readTimeout time.Duration) StreamDialer {
	return func(ctx context.Context) (BarStream, error) {
		c, err := connect(ctx)
		if err != nil {
			return nil, err
		}
		return &wsBarStream{conn: NewWSConnFromNetConn(c, PublicStreamHost), readTimeout: readTimeout}, nil
	}
}
