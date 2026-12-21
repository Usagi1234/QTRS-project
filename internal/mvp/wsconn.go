package mvp

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// A minimal RFC 6455 client, written here rather than added as a dependency.
//
// It does exactly what a public market-data stream needs and nothing more:
// a TLS handshake, the upgrade request, masked client frames, text and binary
// data frames with continuation, an automatic pong for every ping, and a clean
// close. It never sends a credential: the public and Demo market streams are
// unauthenticated, and there is no field here to put a key in.

// WebSocket errors.
var (
	ErrWSHandshake = errors.New("mvp: websocket handshake failed")
	ErrWSProtocol  = errors.New("mvp: websocket protocol violation")
	ErrWSClosed    = errors.New("mvp: websocket connection closed")
	ErrWSHostNot   = errors.New("mvp: websocket host is not an approved stream host")
)

// Approved stream hosts. Public production market data and Demo market data
// are different planes and are never mixed in storage.
const (
	// PublicStreamHost carries public production USDⓈ-M futures streams.
	PublicStreamHost = "fstream.binance.com"
	// DemoStreamHost carries the Demo plane's streams.
	DemoStreamHost = "demo-fstream.binance.com"
)

// maxWSFrameBytes caps one message, so a hostile or broken peer cannot exhaust
// memory.
const maxWSFrameBytes = 4 << 20

// WSConn is one open client connection.
type WSConn struct {
	conn    net.Conn
	br      *bufio.Reader
	host    string
	release func() bool
	charge  func(int64) error
}

// DialWS opens a websocket to an approved stream host and path.
func DialWS(ctx context.Context, host, path string) (*WSConn, error) {
	if host != PublicStreamHost && host != DemoStreamHost {
		return nil, fmt.Errorf("%w: %s", ErrWSHostNot, host)
	}
	return openWS(ctx, host, path, (&net.Dialer{}).DialContext, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
}

func openWS(parent context.Context, host, path string, dial func(context.Context, string, string) (net.Conn, error), cfg *tls.Config) (*WSConn, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	u := url.URL{Scheme: "wss", Host: host, Path: path}
	raw, err := dial(ctx, "tcp", host+":443")
	if err != nil {
		return nil, fmt.Errorf("%w: dial", ErrWSHandshake)
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	okOpen := false
	defer func() {
		if !okOpen {
			stop()
			_ = raw.Close()
		}
	}()
	deadline, _ := ctx.Deadline()
	if raw.SetDeadline(deadline) != nil {
		return nil, ErrWSHandshake
	}
	tlsConn := tls.Client(raw, cfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("%w: tls", ErrWSHandshake)
	}
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("%w: key", ErrWSHandshake)
	}
	nonce := base64.StdEncoding.EncodeToString(key)
	req := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + nonce + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if dl, ok := ctx.Deadline(); ok {
		_ = tlsConn.SetDeadline(dl)
	}
	if _, err := io.WriteString(tlsConn, req); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("%w: request", ErrWSHandshake)
	}
	br := bufio.NewReaderSize(tlsConn, 64<<10)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("%w: response", ErrWSHandshake)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = raw.Close()
		return nil, fmt.Errorf("%w: status %d", ErrWSHandshake, resp.StatusCode)
	}
	sum := sha1.Sum([]byte(nonce + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		_ = raw.Close()
		return nil, fmt.Errorf("%w: accept mismatch", ErrWSHandshake)
	}
	if !stop() || ctx.Err() != nil || !time.Now().Before(deadline) || raw.SetDeadline(time.Time{}) != nil {
		return nil, ErrWSHandshake
	}
	okOpen = true
	release := context.AfterFunc(parent, func() { _ = raw.Close() })
	return &WSConn{conn: tlsConn, br: br, host: host, release: release}, nil
}

// NewWSConnFromNetConn wraps an already-connected transport. Tests use it with
// a loopback pipe, so the frame codec is exercised without a network.
func NewWSConnFromNetConn(c net.Conn, host string) *WSConn {
	return &WSConn{conn: c, br: bufio.NewReader(c), host: host}
}

// Close sends a close frame and closes the transport.
func (w *WSConn) Close() error {
	if w.release != nil {
		w.release()
	}
	_ = w.conn.SetWriteDeadline(time.Now().Add(time.Second))
	_ = w.writeFrame(0x8, []byte{0x03, 0xe8})
	return w.conn.Close()
}

// SetReadDeadline bounds the next read, which is how a silent peer is detected.
func (w *WSConn) SetReadDeadline(t time.Time) error { return w.conn.SetReadDeadline(t) }

// ReadMessage returns the next DATA message, answering pings transparently.
func (w *WSConn) ReadMessage() ([]byte, error) {
	var payload []byte
	for {
		fin, opcode, data, err := w.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case 0x0: // continuation
			payload = append(payload, data...)
		case 0x1, 0x2: // text, binary
			payload = append(payload[:0], data...)
		case 0x8: // close
			return nil, ErrWSClosed
		case 0x9: // ping: the pong must carry the ping's payload
			if err := w.writeFrame(0xA, data); err != nil {
				return nil, err
			}
			continue
		case 0xA: // pong
			continue
		default:
			return nil, fmt.Errorf("%w: opcode %d", ErrWSProtocol, opcode)
		}
		if fin {
			out := make([]byte, len(payload))
			copy(out, payload)
			return out, nil
		}
	}
}

func (w *WSConn) readFrame() (fin bool, opcode byte, data []byte, err error) {
	var h [2]byte
	if _, err := io.ReadFull(w.br, h[:]); err != nil {
		return false, 0, nil, err
	}
	fin = h[0]&0x80 != 0
	opcode = h[0] & 0x0f
	masked := h[1]&0x80 != 0
	length := int64(h[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	if length < 0 || length > maxWSFrameBytes {
		return false, 0, nil, fmt.Errorf("%w: frame of %d bytes exceeds the cap", ErrWSProtocol, length)
	}
	if w.charge != nil && w.charge(length) != nil {
		return false, 0, nil, errTrial
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(w.br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(w.br, buf); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range buf {
			buf[i] ^= mask[i%4]
		}
	}
	return fin, opcode, buf, nil
}

// writeFrame writes one masked client frame, as the protocol requires.
func (w *WSConn) writeFrame(opcode byte, payload []byte) error {
	var head []byte
	head = append(head, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		head = append(head, byte(0x80|n))
	case n <= 0xffff:
		head = append(head, 0x80|126, byte(n>>8), byte(n))
	default:
		head = append(head, 0x80|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		head = append(head, ext[:]...)
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	head = append(head, mask[:]...)
	body := make([]byte, n)
	copy(body, payload)
	for i := range body {
		body[i] ^= mask[i%4]
	}
	if _, err := w.conn.Write(append(head, body...)); err != nil {
		return err
	}
	return nil
}

// KlineStreamPath builds the combined-stream path for one symbol and interval.
// It is lower-cased because the venue requires it.
func KlineStreamPath(symbol, interval string) string {
	return "/ws/" + strings.ToLower(symbol) + "@kline_" + interval
}
