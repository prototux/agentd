package hermes

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

// RFC 6455 examples: the handshake key/accept pair (§1.3) and a masked "Hello" (§5.7).
func TestWSRFCVectors(t *testing.T) {
	if got := wsAccept("dGhlIHNhbXBsZSBub25jZQ=="); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("accept %s", got)
	}
	got := appendFrame(nil, opText, []byte("Hello"), [4]byte{0x37, 0xfa, 0x21, 0x3d})
	want := []byte{0x81, 0x85, 0x37, 0xfa, 0x21, 0x3d, 0x7f, 0x9f, 0x4d, 0x51, 0x58}
	if !bytes.Equal(got, want) {
		t.Fatalf("frame % x, want % x", got, want)
	}
	// 256 bytes use the 16-bit length, 65536 the 64-bit one.
	if f := appendFrame(nil, opBinary, make([]byte, 256), [4]byte{}); f[1] != 0x80|126 || f[2] != 1 || f[3] != 0 {
		t.Fatalf("16-bit length % x", f[:4])
	}
	if f := appendFrame(nil, opBinary, make([]byte, 65536), [4]byte{}); f[1] != 0x80|127 || !bytes.Equal(f[2:10], []byte{0, 0, 0, 0, 0, 1, 0, 0}) {
		t.Fatalf("64-bit length % x", f[:10])
	}
}

// TestWSRead: an unmasked fragmented "Hello" with a ping between the fragments (§5.4, §5.7); the ping is
// answered with a masked pong of the same payload; a close frame is echoed and ends the connection.
func TestWSRead(t *testing.T) {
	client, server := net.Pipe()
	ws := &wsConn{c: client, br: bufio.NewReader(client), mask: func() [4]byte { return [4]byte{1, 2, 3, 4} }}
	got := make(chan []byte, 1)
	go func() {
		b, err := ws.ReadMessage()
		if err != nil {
			t.Error(err)
		}
		got <- b
		_, err = ws.ReadMessage()
		got <- []byte(errors.Join(err).Error())
	}()
	write := func(b ...byte) {
		if _, err := server.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	write(0x01, 0x03, 'H', 'e', 'l')
	write(0x89, 0x02, 'h', 'b')
	pong := make([]byte, 8)
	if _, err := io.ReadFull(server, pong); err != nil {
		t.Fatal(err)
	}
	if want := []byte{0x8A, 0x82, 1, 2, 3, 4, 'h' ^ 1, 'b' ^ 2}; !bytes.Equal(pong, want) {
		t.Fatalf("pong % x", pong)
	}
	write(0x80, 0x02, 'l', 'o')
	if b := <-got; string(b) != "Hello" {
		t.Fatalf("message %q", b)
	}
	write(0x88, 0x02, 0x03, 0xe8)
	echo := make([]byte, 8)
	if _, err := io.ReadFull(server, echo); err != nil {
		t.Fatal(err)
	}
	if echo[0] != 0x88 || echo[1] != 0x82 {
		t.Fatalf("close echo % x", echo)
	}
	if e := <-got; string(e) != errWSClosed.Error() {
		t.Fatalf("after close: %s", e)
	}
}

func TestWSRefusesMaskedServerFrames(t *testing.T) {
	client, server := net.Pipe()
	ws := &wsConn{c: client, br: bufio.NewReader(client), mask: randomMask}
	go func() {
		server.Write([]byte{0x81, 0x81, 0, 0, 0, 0, 'x'})
		io.Copy(io.Discard, server)
	}()
	if _, err := ws.ReadMessage(); err == nil || !strings.Contains(err.Error(), "masked") {
		t.Fatalf("masked server frame: %v", err)
	}
}

func TestDialRefusesRemoteHosts(t *testing.T) {
	for _, u := range []string{"ws://192.0.2.10:41877/api/ws", "wss://127.0.0.1:1/api/ws", "http://127.0.0.1:1/"} {
		if _, err := dialWS(context.Background(), u, []string{gatewayProtocol}, gatewayProtocol); err == nil {
			t.Errorf("%s dialed", u)
		}
	}
}
