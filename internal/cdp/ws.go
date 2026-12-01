package cdp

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
	"sync"
	"time"
)

const (
	wsGUID                  = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSFrameSize          = 64 << 20 // 64 MiB max frame/message payload
	defaultHandshakeTimeout = 10 * time.Second
)

// WSConn is a minimal zero-dependency RFC 6455 WebSocket client connection.
type WSConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
}

// DialWS connects to a ws:// or wss:// endpoint and performs the RFC 6455 handshake.
func DialWS(ctx context.Context, rawURL string) (*WSConn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("cdp/ws: parse url: %w", err)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, fmt.Errorf("cdp/ws: unsupported scheme %q (expected ws or wss)", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, errors.New("cdp/ws: missing host")
	}
	host := u.Host
	if u.Port() == "" {
		defaultPort := "80"
		if u.Scheme == "wss" {
			defaultPort = "443"
		}
		host = net.JoinHostPort(u.Hostname(), defaultPort)
	}

	var conn net.Conn
	if u.Scheme == "wss" {
		td := &tls.Dialer{Config: &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}}
		conn, err = td.DialContext(ctx, "tcp", host)
	} else {
		var d net.Dialer
		conn, err = d.DialContext(ctx, "tcp", host)
	}
	if err != nil {
		return nil, fmt.Errorf("cdp/ws: dial %s: %w", host, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(defaultHandshakeTimeout))
	}
	handshakeDone := make(chan struct{})
	var wg sync.WaitGroup
	var stopOnce sync.Once
	stopWatcher := func() {
		stopOnce.Do(func() {
			close(handshakeDone)
		})
		wg.Wait()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-handshakeDone:
		}
	}()
	defer stopWatcher()

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = conn.Close()
		return nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}

	reqStr := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, wsKey,
	)
	if _, err := io.WriteString(conn, reqStr); err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("cdp/ws: write handshake: %w", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("cdp/ws: read handshake response: %w", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("cdp/ws: unexpected status %d", resp.StatusCode)
	}
	if !headerHasToken(resp.Header, "Upgrade", "websocket") || !headerHasToken(resp.Header, "Connection", "upgrade") {
		_ = conn.Close()
		return nil, errors.New("cdp/ws: missing Upgrade: websocket or Connection: Upgrade header")
	}

	expectedAccept := computeAccept(wsKey)
	if resp.Header.Get("Sec-WebSocket-Accept") != expectedAccept {
		_ = conn.Close()
		return nil, errors.New("cdp/ws: invalid Sec-WebSocket-Accept")
	}
	stopWatcher()
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})

	return &WSConn{conn: conn, br: br}, nil
}

func headerHasToken(h http.Header, key, want string) bool {
	for _, v := range h.Values(key) {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), want) {
				return true
			}
		}
	}
	return false
}

func computeAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// WriteText sends a masked text frame.
func (w *WSConn) WriteText(payload []byte) error {
	return w.writeFrame(0x1, payload)
}

func (w *WSConn) writeFrame(opcode byte, payload []byte) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if w.conn == nil {
		return errors.New("cdp/ws: connection closed")
	}

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	n := len(payload)
	idx := 2
	switch {
	case n <= 125:
		hdr[1] = 0x80 | byte(n)
	case n <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}

	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(hdr[idx:idx+4], mask[:])
	idx += 4

	frame := make([]byte, idx+n)
	copy(frame[:idx], hdr[:idx])
	for i := 0; i < n; i++ {
		frame[idx+i] = payload[i] ^ mask[i%4]
	}

	_, err := w.conn.Write(frame)
	return err
}

// ReadMessage reads the next complete text/binary message, handling control frames
// and enforcing RFC 6455 fragmentation and size invariants.
func (w *WSConn) ReadMessage() ([]byte, error) {
	var assembled []byte
	inFragment := false
	for {
		fin, opcode, payload, err := w.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case 0x8: // Close
			var reply []byte
			if len(payload) >= 2 {
				reply = payload[:2]
			}
			_ = w.writeFrame(0x8, reply)
			return nil, io.EOF
		case 0x9: // Ping
			_ = w.writeFrame(0xA, payload)
			continue
		case 0xA: // Pong
			continue
		case 0x0: // Continuation
			if !inFragment {
				return nil, errors.New("cdp/ws: unexpected continuation frame")
			}
			if uint64(len(assembled))+uint64(len(payload)) > maxWSFrameSize {
				return nil, fmt.Errorf("cdp/ws: message too large (exceeds %d bytes)", maxWSFrameSize)
			}
			assembled = append(assembled, payload...)
			if fin {
				return assembled, nil
			}
		case 0x1, 0x2: // Text, Binary
			if inFragment {
				return nil, errors.New("cdp/ws: new data frame before fragmented message completed")
			}
			if fin {
				return payload, nil
			}
			inFragment = true
			assembled = append(assembled[:0], payload...)
		default:
			return nil, fmt.Errorf("cdp/ws: unsupported opcode %d", opcode)
		}
	}
}

func (w *WSConn) readFrame() (bool, byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(w.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	if hdr[0]&0x70 != 0 {
		return false, 0, nil, fmt.Errorf("cdp/ws: unexpected non-zero RSV bits (0x%02x)", hdr[0]&0x70)
	}
	fin := (hdr[0] & 0x80) != 0
	opcode := hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7f)

	if opcode >= 0x8 {
		if !fin {
			return false, 0, nil, errors.New("cdp/ws: fragmented control frame")
		}
		if length > 125 {
			return false, 0, nil, fmt.Errorf("cdp/ws: control frame payload too large (%d bytes)", length)
		}
	}

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > maxWSFrameSize {
		return false, 0, nil, fmt.Errorf("cdp/ws: frame too large (%d bytes, max %d)", length, maxWSFrameSize)
	}

	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(w.br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}

	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(w.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
	}
	if opcode == 0x8 && len(payload) == 1 {
		return false, 0, nil, errors.New("cdp/ws: invalid 1-byte close frame payload")
	}
	return fin, opcode, payload, nil
}

// Close closes the underlying TCP connection.
func (w *WSConn) Close() error {
	if w == nil || w.conn == nil {
		return nil
	}
	return w.conn.Close()
}
