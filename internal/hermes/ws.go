package hermes

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// A minimal RFC 6455 WebSocket client on the standard library, enough for the gateway's loopback
// endpoint (docs/protocols/hermes.md §3.1): the opening handshake with subprotocols, masked client
// frames, fragmented messages, ping/pong and the closing handshake. No extensions (no compression),
// no TLS: the gateway listens on 127.0.0.1 only and agentd refuses any other address.

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11" // RFC 6455 §1.3

	opCont   = 0x0
	opText   = 0x1
	opBinary = 0x2
	opClose  = 0x8
	opPing   = 0x9
	opPong   = 0xA

	// wsMaxMessage bounds one message: the Python client accepts 8 MiB because a session.resume
	// answer carries the whole history (§3.1).
	wsMaxMessage = 8 << 20
	wsWriteWait  = 10 * time.Second
)

// errWSClosed is a connection the server closed (close frame) or that is gone.
var errWSClosed = errors.New("gateway connection closed")

func wsAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

type wsConn struct {
	c  net.Conn
	br *bufio.Reader

	wmu sync.Mutex
	// mask returns the masking key of the next frame (random; tests fix it).
	mask func() [4]byte

	closeOnce sync.Once
}

func randomMask() [4]byte {
	var m [4]byte
	_, _ = rand.Read(m[:])
	return m
}

// loopbackHost reports whether a URL host names this machine only.
func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// dialWS opens a ws:// URL on a loopback address, offering protocols in that order, and returns the
// connection when the server selected want. No Origin header is sent: the gateway refuses browser
// origins (§3.1). Errors never quote the offered protocols, which hold the ticket.
func dialWS(ctx context.Context, rawURL string, protocols []string, want string) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "ws" || u.Host == "" {
		return nil, errors.New("gateway URL is not a ws:// URL")
	}
	if !loopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("gateway URL host %q is not a loopback address", u.Hostname())
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return nil, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(10 * time.Second)
	}
	_ = c.SetDeadline(deadline)
	var kb [16]byte
	_, _ = rand.Read(kb[:])
	key := base64.StdEncoding.EncodeToString(kb[:])
	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n", u.RequestURI(), u.Host)
	fmt.Fprintf(&req, "Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n", key)
	if len(protocols) > 0 {
		fmt.Fprintf(&req, "Sec-WebSocket-Protocol: %s\r\n", strings.Join(protocols, ", "))
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(c, req.String()); err != nil {
		c.Close()
		return nil, err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("gateway handshake: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		c.Close()
		return nil, fmt.Errorf("gateway refused the connection: %s", resp.Status)
	}
	switch {
	case !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") || !headerHasToken(resp.Header, "Connection", "upgrade"):
		c.Close()
		return nil, errors.New("gateway handshake: not a websocket upgrade")
	case resp.Header.Get("Sec-WebSocket-Accept") != wsAccept(key):
		c.Close()
		return nil, errors.New("gateway handshake: wrong Sec-WebSocket-Accept")
	case resp.Header.Get("Sec-WebSocket-Protocol") != want:
		c.Close()
		return nil, fmt.Errorf("gateway did not select protocol %s", want)
	case resp.Header.Get("Sec-WebSocket-Extensions") != "":
		c.Close()
		return nil, errors.New("gateway handshake: an extension agentd did not offer")
	}
	_ = c.SetDeadline(time.Time{})
	return &wsConn{c: c, br: br, mask: randomMask}, nil
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// appendFrame appends one masked client frame (FIN set) to buf.
func appendFrame(buf []byte, op byte, payload []byte, mask [4]byte) []byte {
	buf = append(buf, 0x80|op)
	switch n := len(payload); {
	case n < 126:
		buf = append(buf, 0x80|byte(n))
	case n <= 0xffff:
		buf = append(buf, 0x80|126)
		buf = binary.BigEndian.AppendUint16(buf, uint16(n))
	default:
		buf = append(buf, 0x80|127)
		buf = binary.BigEndian.AppendUint64(buf, uint64(n))
	}
	buf = append(buf, mask[:]...)
	start := len(buf)
	buf = append(buf, payload...)
	for i := range payload {
		buf[start+i] ^= mask[i%4]
	}
	return buf
}

func (w *wsConn) writeFrame(op byte, payload []byte) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	frame := appendFrame(make([]byte, 0, len(payload)+14), op, payload, w.mask())
	_ = w.c.SetWriteDeadline(time.Now().Add(wsWriteWait))
	_, err := w.c.Write(frame)
	return err
}

// WriteText sends one text message.
func (w *wsConn) WriteText(b []byte) error { return w.writeFrame(opText, b) }

// readFrame reads one frame. Server frames must not be masked (RFC 6455 §5.1).
func (w *wsConn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(w.br, h[:]); err != nil {
		return
	}
	fin, op = h[0]&0x80 != 0, h[0]&0x0f
	if h[0]&0x70 != 0 {
		return false, 0, nil, errors.New("websocket: reserved bits set")
	}
	if h[1]&0x80 != 0 {
		return false, 0, nil, errors.New("websocket: masked server frame")
	}
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		var b [2]byte
		if _, err = io.ReadFull(w.br, b[:]); err != nil {
			return
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err = io.ReadFull(w.br, b[:]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	if op >= opClose && (!fin || n > 125) {
		return false, 0, nil, errors.New("websocket: bad control frame")
	}
	if n > wsMaxMessage {
		return false, 0, nil, fmt.Errorf("websocket: frame of %d bytes is over the limit", n)
	}
	payload = make([]byte, n)
	_, err = io.ReadFull(w.br, payload)
	return
}

// ReadMessage returns the next text or binary message: fragments are joined, pings answered, pongs
// skipped. A close frame is answered and ends the connection with errWSClosed.
func (w *wsConn) ReadMessage() ([]byte, error) {
	var msg []byte
	started := false
	for {
		fin, op, payload, err := w.readFrame()
		if err != nil {
			w.Close()
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return nil, errWSClosed
			}
			return nil, err
		}
		switch op {
		case opPing:
			if err := w.writeFrame(opPong, payload); err != nil {
				w.Close()
				return nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			echo := payload
			if len(echo) > 2 {
				echo = echo[:2] // the status code, without the reason
			}
			w.closeWith(echo)
			return nil, errWSClosed
		case opText, opBinary:
			if started {
				w.Close()
				return nil, errors.New("websocket: new message inside a fragmented one")
			}
			started, msg = true, payload
		case opCont:
			if !started {
				w.Close()
				return nil, errors.New("websocket: continuation without a message")
			}
			msg = append(msg, payload...)
		default:
			w.Close()
			return nil, fmt.Errorf("websocket: unknown opcode %d", op)
		}
		if len(msg) > wsMaxMessage {
			w.Close()
			return nil, errors.New("websocket: message over the limit")
		}
		if fin {
			return msg, nil
		}
	}
}

// Close sends a normal closure (1000) and closes the connection, once.
func (w *wsConn) Close() { w.closeWith([]byte{0x03, 0xe8}) }

func (w *wsConn) closeWith(payload []byte) {
	w.closeOnce.Do(func() {
		_ = w.writeFrame(opClose, payload)
		_ = w.c.Close()
	})
}
