package cdp

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func writeServerTextFrame(w io.Writer, payload []byte) error {
	var hdr [10]byte
	hdr[0] = 0x81 // FIN + Text
	n := len(payload)
	idx := 2
	switch {
	case n <= 125:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}
	if _, err := w.Write(hdr[:idx]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func readClientFrame(r *bufio.Reader) ([]byte, byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, 0, err
	}
	opcode := hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7f)
	if length == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return nil, 0, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return nil, 0, err
		}
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, 0, err
	}
	if masked {
		for i := range data {
			data[i] ^= mask[i%4]
		}
	}
	return data, opcode, nil
}

func TestCDPClientAndWS(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_, _ = w.Write([]byte(`{"Browser":"Chrome/130.0"}`))
		case "/json/list":
			wsURL := "ws://" + strings.TrimPrefix(srvURL, "http://") + "/devtools/page/1"
			_, _ = fmt.Fprintf(w, `[{"id":"1","title":"Test","type":"page","url":"about:blank","webSocketDebuggerUrl":%q}]`, wsURL)
		case "/devtools/page/1":
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", 500)
				return
			}
			key := r.Header.Get("Sec-WebSocket-Key")
			accept := computeAccept(key)
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
			_ = rw.Flush()

			for {
				data, opcode, err := readClientFrame(rw.Reader)
				if err != nil || opcode == 0x8 {
					return
				}
				var req rpcRequest
				if err := json.Unmarshal(data, &req); err != nil {
					return
				}
				var result any
				switch req.Method {
				case "Page.navigate":
					result = map[string]any{"frameId": "F1"}
				case "Runtime.evaluate":
					result = map[string]any{"result": map[string]any{"value": 42}}
				case "Page.captureScreenshot":
					result = map[string]any{"data": "iVBORw0KGgo="}
				default:
					result = map[string]any{}
				}
				respBytes, _ := json.Marshal(map[string]any{
					"id":     req.ID,
					"result": result,
				})
				if err := writeServerTextFrame(conn, respBytes); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ver, err := VersionInfo(ctx, srv.URL)
	if err != nil || !strings.Contains(string(ver), "Chrome/130.0") {
		t.Fatalf("VersionInfo failed: %v, %s", err, ver)
	}

	targets, err := ListTargets(ctx, srv.URL)
	if err != nil || len(targets) != 1 {
		t.Fatalf("ListTargets failed: %v, %+v", err, targets)
	}

	conn, err := Connect(ctx, targets[0].WebSocketDebuggerURL)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer conn.Close()

	nav, err := conn.Navigate(ctx, "https://example.com")
	if err != nil || !strings.Contains(string(nav), "F1") {
		t.Fatalf("Navigate failed: %v, %s", err, nav)
	}

	eval, err := conn.Evaluate(ctx, "21*2")
	if err != nil || !strings.Contains(string(eval), "42") {
		t.Fatalf("Evaluate failed: %v, %s", err, eval)
	}

	shot, err := conn.Screenshot(ctx)
	if err != nil || shot != "iVBORw0KGgo=" {
		t.Fatalf("Screenshot failed: %v, %q", err, shot)
	}
}
