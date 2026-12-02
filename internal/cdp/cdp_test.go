package cdp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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
			_, _ = fmt.Fprintf(w, `[{"id":"1","title":"Test","type":"page","url":"about:blank","webSocketDebuggerUrl":%q},{"id":"2","title":"SW","type":"service_worker","url":"sw.js","webSocketDebuggerUrl":""}]`, wsURL)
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
					if strings.Contains(fmt.Sprint(req.Params), "querySelectorAll") {
						result = map[string]any{"result": map[string]any{"value": map[string]any{"title": "Test", "items": []any{map[string]any{"tag": "button", "selector": "button#go", "text": "Go"}}}}}
					} else {
						result = map[string]any{"result": map[string]any{"value": 42}}
					}
				case "Page.captureScreenshot":
					pBytes, _ := json.Marshal(req.Params)
					result = map[string]any{"data": "shot:" + string(pBytes)}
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
	if err != nil || len(targets) != 2 {
		t.Fatalf("ListTargets failed: %v, %+v", err, targets)
	}
	pageOnly, err := ListTargetsFiltered(ctx, srv.URL, false)
	if err != nil || len(pageOnly) != 1 || pageOnly[0].Type != "page" {
		t.Fatalf("ListTargetsFiltered failed: %v, %+v", err, pageOnly)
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

	dom, err := conn.DOMSummary(ctx)
	if err != nil || !strings.Contains(string(dom), "button#go") {
		t.Fatalf("DOMSummary failed: %v, %s", err, dom)
	}

	shot, err := conn.Screenshot(ctx)
	if err != nil || !strings.Contains(shot, `"format":"jpeg"`) || !strings.Contains(shot, `"quality":60`) {
		t.Fatalf("Screenshot default JPEG failed: %v, %q", err, shot)
	}

	clipShot, err := conn.CaptureScreenshot(ctx, &ScreenshotOptions{
		Format: "png",
		Clip:   &ViewportClip{X: 10, Y: 20, Width: 300, Height: 200, Scale: 0.5},
	})
	if err != nil || !strings.Contains(clipShot, `"format":"png"`) || !strings.Contains(clipShot, `"scale":0.5`) {
		t.Fatalf("CaptureScreenshot clip failed: %v, %q", err, clipShot)
	}
}

func TestResolveTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/list" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`[
			{"id":"sw1","title":"Service Worker","type":"service_worker","url":"https://example.com/sw.js","webSocketDebuggerUrl":""},
			{"id":"p1","title":"Example Docs","type":"page","url":"https://example.com/docs","webSocketDebuggerUrl":"ws://127.0.0.1/devtools/page/p1"},
			{"id":"p2","title":"GitHub Dashboard","type":"page","url":"https://github.com/dashboard","webSocketDebuggerUrl":"ws://127.0.0.1/devtools/page/p2"}
		]`))
	}))
	defer srv.Close()

	ctx := context.Background()

	// Empty query -> first page target (skips service_worker).
	got, err := ResolveTarget(ctx, srv.URL, "")
	if err != nil || got.ID != "p1" {
		t.Fatalf("ResolveTarget(\"\") = %+v, %v; want p1", got, err)
	}

	// Exact ID match (including non-page if explicitly requested by ID).
	got, err = ResolveTarget(ctx, srv.URL, "p2")
	if err != nil || got.ID != "p2" {
		t.Fatalf("ResolveTarget(\"p2\") = %+v, %v; want p2", got, err)
	}

	// Case-insensitive title substring.
	got, err = ResolveTarget(ctx, srv.URL, "github")
	if err != nil || got.ID != "p2" {
		t.Fatalf("ResolveTarget(\"github\") = %+v, %v; want p2", got, err)
	}

	// Case-insensitive URL substring prefers page over service_worker.
	got, err = ResolveTarget(ctx, srv.URL, "EXAMPLE.COM")
	if err != nil || got.ID != "p1" {
		t.Fatalf("ResolveTarget(\"EXAMPLE.COM\") = %+v, %v; want p1", got, err)
	}

	// Not found.
	if _, err := ResolveTarget(ctx, srv.URL, "nonexistent"); err == nil {
		t.Fatal("expected error for nonexistent target")
	}
}

func TestDialWSEdgeCases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Unsupported scheme.
	if _, err := DialWS(ctx, "http://127.0.0.1:9222/ws"); err == nil {
		t.Fatal("expected error for http scheme")
	}

	// Missing host.
	if _, err := DialWS(ctx, "ws:///devtools/page/1"); err == nil {
		t.Fatal("expected error for missing host")
	}

	// Non-101 status and invalid Sec-WebSocket-Accept.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad-status":
			http.Error(w, "nope", http.StatusBadRequest)
		case "/bad-accept":
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: wrong\r\n\r\n")
			_ = rw.Flush()
		case "/hang":
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			// Hold connection open without sending HTTP response.
			time.Sleep(500 * time.Millisecond)
		}
	}))
	defer srv.Close()

	wsBase := "ws://" + strings.TrimPrefix(srv.URL, "http://")

	if _, err := DialWS(ctx, wsBase+"/bad-status"); err == nil {
		t.Fatal("expected error for non-101 status")
	}
	if _, err := DialWS(ctx, wsBase+"/bad-accept"); err == nil || !strings.Contains(err.Error(), "Sec-WebSocket-Accept") {
		t.Fatalf("expected invalid Sec-WebSocket-Accept error, got: %v", err)
	}

	// Context cancellation during handshake must unblock promptly.
	cancelCtx, cancelNow := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelNow()
	if _, err := DialWS(cancelCtx, wsBase+"/hang"); err == nil {
		t.Fatal("expected error when context cancels during handshake")
	}
}

func TestConnCloseAndReadLoopEdgeCases(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", computeAccept(key))
		_ = rw.Flush()

		switch r.URL.Path {
		case "/events-and-close":
			// Send an unsolicited event (no id), then read 1 request and reply, then close.
			_ = writeServerTextFrame(conn, []byte(`{"method":"Page.loadEventFired","params":{}}`))
			data, opcode, err := readClientFrame(rw.Reader)
			if err != nil || opcode == 0x8 {
				return
			}
			var req rpcRequest
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}
			respBytes, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{"ok": true}})
			_ = writeServerTextFrame(conn, respBytes)

			// Wait for next request, then abruptly close without replying.
			_, _, _ = readClientFrame(rw.Reader)
		}
	}))
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://") + "/events-and-close"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	conn, err := Connect(ctx, wsURL)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// First call should ignore unsolicited event and resolve normally.
	res, err := conn.Call(ctx, "Test.ping", nil)
	if err != nil || !strings.Contains(string(res), `"ok":true`) {
		t.Fatalf("Call failed: %v, %s", err, res)
	}

	// Second call: server closes connection instead of replying -> must return closed error.
	if _, err := conn.Call(ctx, "Test.hangThenClose", nil); err == nil {
		t.Fatal("expected error when server closes mid-call")
	}

	// Close() must be idempotent and subsequent Call() must fail cleanly.
	if err := conn.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := conn.Call(ctx, "Test.afterClose", nil); err == nil {
		t.Fatal("expected error calling after Close()")
	}
}

func TestDialWSCancelAfterReturnDoesNotExpireConn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		accept := computeAccept(r.Header.Get("Sec-WebSocket-Key"))
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		_ = rw.Flush()

		data, opcode, err := readClientFrame(rw.Reader)
		if err != nil || opcode != 0x1 {
			return
		}
		_ = writeServerTextFrame(rw, append([]byte("echo:"), data...))
		_ = rw.Flush()
	}))
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	for i := 0; i < 20; i++ {
		dialCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ws, err := DialWS(dialCtx, wsURL)
		if err != nil {
			cancel()
			t.Fatalf("DialWS iteration %d: %v", i, err)
		}
		// Cancel dial context immediately after DialWS returns; the live
		// connection must not have its deadline expired by a lingering watcher.
		cancel()
		time.Sleep(time.Millisecond)

		if err := ws.WriteText([]byte("ping")); err != nil {
			_ = ws.Close()
			t.Fatalf("WriteText iteration %d: %v", i, err)
		}
		msg, err := ws.ReadMessage()
		_ = ws.Close()
		if err != nil {
			t.Fatalf("ReadMessage iteration %d: %v", i, err)
		}
		if string(msg) != "echo:ping" {
			t.Fatalf("iteration %d: got %q, want %q", i, msg, "echo:ping")
		}
	}
}

func TestReadFrameMaxSize(t *testing.T) {
	var hdr [10]byte
	hdr[0] = 0x82 // FIN + Binary
	hdr[1] = 127  // 64-bit extended payload length
	binary.BigEndian.PutUint64(hdr[2:10], maxWSFrameSize+1)

	ws := &WSConn{br: bufio.NewReader(bytes.NewReader(hdr[:]))}
	_, _, _, err := ws.readFrame()
	if err == nil {
		t.Fatal("expected error for oversized frame, got nil")
	}
	if !strings.Contains(err.Error(), "too large") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCaptureScreenshotScaleUsesViewportSizeAndClick(t *testing.T) {
	var mouseEvents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		accept := computeAccept(r.Header.Get("Sec-WebSocket-Key"))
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
			case "Runtime.evaluate":
				pStr := fmt.Sprint(req.Params)
				switch {
				case strings.Contains(pStr, "window.innerWidth"):
					result = map[string]any{"result": map[string]any{"value": map[string]any{"w": 1280, "h": 720}}}
				case strings.Contains(pStr, `"button#missing"`):
					result = map[string]any{"result": map[string]any{"value": map[string]any{"error": "element not found"}}}
				case strings.Contains(pStr, `"button#submit"`):
					result = map[string]any{"result": map[string]any{"value": map[string]any{"x": 120.5, "y": 45.5}}}
				default:
					result = map[string]any{"result": map[string]any{"value": nil}}
				}
			case "Page.captureScreenshot":
				pBytes, _ := json.Marshal(req.Params)
				result = map[string]any{"data": string(pBytes)}
			case "Input.dispatchMouseEvent":
				pBytes, _ := json.Marshal(req.Params)
				mouseEvents = append(mouseEvents, string(pBytes))
				result = map[string]any{}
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
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := Connect(ctx, "ws://"+strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer conn.Close()

	// Scale without Clip should query viewport size (1280x720), not hardcode 1920x1080.
	shot, err := conn.CaptureScreenshot(ctx, &ScreenshotOptions{Scale: 0.5})
	if err != nil {
		t.Fatalf("CaptureScreenshot scale: %v", err)
	}
	if !strings.Contains(shot, `"width":1280`) || !strings.Contains(shot, `"height":720`) || !strings.Contains(shot, `"scale":0.5`) {
		t.Fatalf("expected viewport 1280x720 clip at scale 0.5, got %s", shot)
	}
	if strings.Contains(shot, "1920") || strings.Contains(shot, "1080") {
		t.Fatalf("unexpected hardcoded 1920x1080 in %s", shot)
	}

	// ClickSelector missing element.
	if err := conn.ClickSelector(ctx, "button#missing"); err == nil || !strings.Contains(err.Error(), "element not found") {
		t.Fatalf("expected element not found error, got %v", err)
	}

	// ClickSelector valid element dispatches mouseMoved, mousePressed, mouseReleased.
	if err := conn.ClickSelector(ctx, "button#submit"); err != nil {
		t.Fatalf("ClickSelector: %v", err)
	}
	if len(mouseEvents) != 3 {
		t.Fatalf("expected 3 mouse events, got %d: %v", len(mouseEvents), mouseEvents)
	}
	if !strings.Contains(mouseEvents[0], `"type":"mouseMoved"`) ||
		!strings.Contains(mouseEvents[1], `"type":"mousePressed"`) || !strings.Contains(mouseEvents[1], `"button":"left"`) ||
		!strings.Contains(mouseEvents[2], `"type":"mouseReleased"`) || !strings.Contains(mouseEvents[2], `"x":120.5`) {
		t.Fatalf("unexpected mouse events: %v", mouseEvents)
	}

	// Verify domSummaryJS includes viewport clipping and viewport/dpr metadata.
	for _, want := range []string{"inner_width", "inner_height", "dpr: window.devicePixelRatio", "r.right <= 0 || r.bottom <= 0 || r.left >= vw || r.top >= vh", "CSS.escape", "nth-of-type"} {
		if !strings.Contains(domSummaryJS, want) {
			t.Fatalf("domSummaryJS missing %q", want)
		}
	}
}

func writeRawServerFrame(w io.Writer, b0, b1 byte, payload []byte) error {
	if _, err := w.Write([]byte{b0, b1}); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

func TestWSFragmentationControlFramesAndProtocolErrors(t *testing.T) {
	// 1. Fragmented text message with interleaved Ping -> client replies Pong and assembles message,
	// followed by a 2-byte Close frame echoed back.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		accept := computeAccept(r.Header.Get("Sec-WebSocket-Key"))
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		if r.URL.Path == "/missing-upgrade" {
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
			_ = rw.Flush()
			return
		}

		_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: keep-alive, Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		_ = rw.Flush()

		// Fragment 1 (FIN=0, Text=0x1): "hel"
		_ = writeRawServerFrame(conn, 0x01, 3, []byte("hel"))
		// Interleaved Ping (FIN=1, Ping=0x9): "hb"
		_ = writeRawServerFrame(conn, 0x89, 2, []byte("hb"))
		// Read client's Pong
		pongData, pongOp, err := readClientFrame(rw.Reader)
		if err != nil || pongOp != 0xA || string(pongData) != "hb" {
			return
		}
		// Continuation (FIN=1, Cont=0x0): "lo!"
		_ = writeRawServerFrame(conn, 0x80, 3, []byte("lo!"))

		// Send 2-byte Close (1000 normal closure)
		_ = writeRawServerFrame(conn, 0x88, 2, []byte{0x03, 0xe8})
		_, _, _ = readClientFrame(rw.Reader)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	wsBase := "ws://" + strings.TrimPrefix(srv.URL, "http://")

	if _, err := DialWS(ctx, wsBase+"/missing-upgrade"); err == nil || !strings.Contains(err.Error(), "Upgrade") {
		t.Fatalf("expected missing Upgrade header error, got %v", err)
	}

	ws, err := DialWS(ctx, wsBase+"/frag")
	if err != nil {
		t.Fatalf("DialWS: %v", err)
	}
	defer ws.Close()

	msg, err := ws.ReadMessage()
	if err != nil || string(msg) != "hello!" {
		t.Fatalf("ReadMessage fragmented = %q, %v; want \"hello!\"", msg, err)
	}
	if _, err := ws.ReadMessage(); err != io.EOF {
		t.Fatalf("expected io.EOF on close frame, got %v", err)
	}

	// 2. Protocol violations in frame headers.
	badFrames := []struct {
		name string
		raw  []byte
		want string
	}{
		{"rsv bit set", []byte{0x91, 0x00}, "RSV"},
		{"fragmented ping", []byte{0x09, 0x00}, "fragmented control"},
		{"oversized ping", []byte{0x89, 126, 0x00, 126}, "control frame payload too large"},
		{"1-byte close", []byte{0x88, 0x01, 0x03}, "1-byte close"},
		{"unexpected continuation", []byte{0x80, 0x02, 'h', 'i'}, "unexpected continuation"},
		{"new data mid-fragment", []byte{0x01, 0x01, 'a', 0x81, 0x01, 'b'}, "before fragmented message completed"},
	}
	for _, tc := range badFrames {
		c := &WSConn{br: bufio.NewReader(bytes.NewReader(tc.raw))}
		_, err := c.ReadMessage()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: expected error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestCDPErrorDataFormatNormalizationAndPreCancelledCall(t *testing.T) {
	var mousePayloads []string
	var receivedFrames int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_, _ = w.Write([]byte(`{"Browser":"Chrome/131.0"}`))
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		accept := computeAccept(r.Header.Get("Sec-WebSocket-Key"))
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
			receivedFrames++
			var req rpcRequest
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}
			var resp map[string]any
			switch req.Method {
			case "Page.navigate":
				resp = map[string]any{
					"id": req.ID,
					"error": map[string]any{
						"code":    -32602,
						"message": "Invalid parameters",
						"data":    "Cannot navigate to invalid URL",
					},
				}
			case "Runtime.evaluate":
				resp = map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"exceptionDetails": map[string]any{
							"text": "Uncaught",
							"exception": map[string]any{
								"description": "SyntaxError: invalid selector",
							},
						},
					},
				}
			case "Page.captureScreenshot":
				pBytes, _ := json.Marshal(req.Params)
				resp = map[string]any{"id": req.ID, "result": map[string]any{"data": string(pBytes)}}
			case "Input.dispatchMouseEvent":
				pBytes, _ := json.Marshal(req.Params)
				mousePayloads = append(mousePayloads, string(pBytes))
				resp = map[string]any{"id": req.ID, "result": map[string]any{}}
			default:
				resp = map[string]any{"id": req.ID, "result": map[string]any{}}
			}
			b, _ := json.Marshal(resp)
			_ = writeServerTextFrame(conn, b)
		}
	}))
	defer srv.Close()

	// BaseURL without http:// scheme should normalize cleanly.
	bareHost := strings.TrimPrefix(srv.URL, "http://")
	ver, err := VersionInfo(context.Background(), bareHost)
	if err != nil || !strings.Contains(string(ver), "131.0") {
		t.Fatalf("VersionInfo bare host failed: %v, %s", err, ver)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := Connect(ctx, "ws://"+bareHost)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer conn.Close()

	// Pre-cancelled context must NOT write a frame over WS.
	cancelledCtx, cancelImm := context.WithCancel(context.Background())
	cancelImm()
	if _, err := conn.Navigate(cancelledCtx, "https://example.com"); err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if receivedFrames != 0 {
		t.Fatalf("expected 0 frames sent for pre-cancelled Call, got %d", receivedFrames)
	}

	// rpcError.Data detail included in error string.
	if _, err := conn.Navigate(ctx, "bad://url"); err == nil || !strings.Contains(err.Error(), "Cannot navigate to invalid URL") {
		t.Fatalf("expected rpcError data detail, got %v", err)
	}

	// ClickSelector surfaces exception.description rather than bare "Uncaught".
	if err := conn.ClickSelector(ctx, "button#:bad"); err == nil || !strings.Contains(err.Error(), "SyntaxError: invalid selector") {
		t.Fatalf("expected exception description in ClickSelector error, got %v", err)
	}

	// CaptureScreenshot normalizes "JPG" -> "jpeg" and rejects unsupported formats.
	shot, err := conn.CaptureScreenshot(ctx, &ScreenshotOptions{Format: "JPG", Quality: 75})
	if err != nil || !strings.Contains(shot, `"format":"jpeg"`) || !strings.Contains(shot, `"quality":75`) {
		t.Fatalf("CaptureScreenshot JPG normalization failed: %v, %s", err, shot)
	}
	if _, err := conn.CaptureScreenshot(ctx, &ScreenshotOptions{Format: "bmp"}); err == nil {
		t.Fatal("expected error for unsupported screenshot format bmp")
	}

	// DispatchMouse with button="none" on mouseMoved omits clickCount; right mousePressed sets buttons=2.
	if err := conn.DispatchMouse(ctx, "mouseMoved", 10, 20, "none"); err != nil {
		t.Fatalf("DispatchMouse mouseMoved: %v", err)
	}
	if err := conn.DispatchMouse(ctx, "mousePressed", 10, 20, "right"); err != nil {
		t.Fatalf("DispatchMouse mousePressed: %v", err)
	}
	if len(mousePayloads) != 2 || strings.Contains(mousePayloads[0], "clickCount") || !strings.Contains(mousePayloads[1], `"buttons":2`) {
		t.Fatalf("unexpected mouse payloads: %v", mousePayloads)
	}
}

func startMockWSServer(t *testing.T, handler func(req rpcRequest, writeEvent func(method string, params any)) (any, *rpcError)) (string, *atomic.Int32) {
	t.Helper()
	var dials atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		accept := computeAccept(r.Header.Get("Sec-WebSocket-Key"))
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		dials.Add(1)
		defer conn.Close()
		_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		_ = rw.Flush()

		var wmu sync.Mutex
		writeJSON := func(v any) {
			b, _ := json.Marshal(v)
			wmu.Lock()
			_ = writeServerTextFrame(rw, b)
			_ = rw.Flush()
			wmu.Unlock()
		}
		writeEvent := func(method string, params any) {
			writeJSON(map[string]any{"method": method, "params": params})
		}

		for {
			data, opcode, err := readClientFrame(rw.Reader)
			if err != nil || opcode == 0x8 {
				return
			}
			var req rpcRequest
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}
			res, rpcErr := handler(req, writeEvent)
			resp := map[string]any{"id": req.ID}
			if rpcErr != nil {
				resp["error"] = rpcErr
			} else if res != nil {
				resp["result"] = res
			} else {
				resp["result"] = map[string]any{}
			}
			writeJSON(resp)
		}
	}))
	t.Cleanup(srv.Close)
	return "ws://" + strings.TrimPrefix(srv.URL, "http://"), &dials
}

func TestPool(t *testing.T) {
	wsBase, dials := startMockWSServer(t, func(req rpcRequest, _ func(string, any)) (any, *rpcError) {
		return map[string]any{"ok": true}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	pool := NewPool()
	defer pool.CloseAll()

	c1, err := pool.GetOrConnect(ctx, wsBase+"/p1")
	if err != nil {
		t.Fatalf("GetOrConnect 1: %v", err)
	}
	c2, err := pool.GetOrConnect(ctx, wsBase+"/p1")
	if err != nil {
		t.Fatalf("GetOrConnect 2: %v", err)
	}
	if c1 != c2 {
		t.Fatal("expected pooled connection reuse")
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("expected 1 dial, got %d", got)
	}

	// Closing externally forces reconnect on next GetOrConnect.
	_ = c1.Close()
	c3, err := pool.GetOrConnect(ctx, wsBase+"/p1")
	if err != nil {
		t.Fatalf("GetOrConnect after Close: %v", err)
	}
	if c3 == c1 {
		t.Fatal("expected new connection after Close")
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("expected 2 dials, got %d", got)
	}

	// Invalidate closes and removes cached connection.
	pool.Invalidate(wsBase + "/p1")
	if !c3.IsClosed() {
		t.Fatal("expected invalidated connection to be closed")
	}
	c4, err := pool.GetOrConnect(ctx, wsBase+"/p1")
	if err != nil {
		t.Fatalf("GetOrConnect after Invalidate: %v", err)
	}
	if c4 == c3 {
		t.Fatal("expected new connection after Invalidate")
	}

	// Second target + CloseAll.
	c5, err := pool.GetOrConnect(ctx, wsBase+"/p2")
	if err != nil {
		t.Fatalf("GetOrConnect p2: %v", err)
	}
	if err := pool.CloseAll(); err != nil {
		t.Fatalf("CloseAll: %v", err)
	}
	if !c4.IsClosed() || !c5.IsClosed() {
		t.Fatal("expected all pooled connections closed after CloseAll")
	}
}

func TestNavigateWaitAndWaits(t *testing.T) {
	var pageEnabled atomic.Bool
	var evalCount atomic.Int32
	wsURL, _ := startMockWSServer(t, func(req rpcRequest, writeEvent func(string, any)) (any, *rpcError) {
		switch req.Method {
		case "Page.enable":
			pageEnabled.Store(true)
			return map[string]any{}, nil
		case "Page.navigate":
			pBytes, _ := json.Marshal(req.Params)
			if strings.Contains(string(pBytes), "dom") {
				go func() {
					time.Sleep(15 * time.Millisecond)
					writeEvent("Page.domContentLoadedEventFired", map[string]any{"timestamp": 1.0})
				}()
			} else if strings.Contains(string(pBytes), "load") {
				go func() {
					time.Sleep(15 * time.Millisecond)
					writeEvent("Page.loadEventFired", map[string]any{"timestamp": 2.0})
				}()
			}
			return map[string]any{"frameId": "F1"}, nil
		case "Runtime.evaluate":
			n := evalCount.Add(1)
			pBytes, _ := json.Marshal(req.Params)
			if strings.Contains(string(pBytes), "never") {
				return map[string]any{"result": map[string]any{"value": false}}, nil
			}
			// True on 3rd poll.
			return map[string]any{"result": map[string]any{"value": n >= 3}}, nil
		default:
			return map[string]any{}, nil
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := Connect(ctx, wsURL)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer conn.Close()

	// "none" should not require Page.enable or events.
	if _, err := conn.NavigateWait(ctx, "https://example.com/none", "none"); err != nil {
		t.Fatalf("NavigateWait none: %v", err)
	}
	if pageEnabled.Load() {
		t.Fatal("Page.enable should not be called for waitUntil=none")
	}

	// "load" waits for Page.loadEventFired.
	if _, err := conn.NavigateWait(ctx, "https://example.com/load", "load"); err != nil {
		t.Fatalf("NavigateWait load: %v", err)
	}
	if !pageEnabled.Load() {
		t.Fatal("expected Page.enable to be called for waitUntil=load")
	}

	// "domcontentloaded" waits for Page.domContentLoadedEventFired.
	if _, err := conn.NavigateWait(ctx, "https://example.com/dom", "domcontentloaded"); err != nil {
		t.Fatalf("NavigateWait domcontentloaded: %v", err)
	}

	// Invalid waitUntil.
	if _, err := conn.NavigateWait(ctx, "https://example.com", "networkidle"); err == nil {
		t.Fatal("expected error for unsupported waitUntil")
	}

	// WaitForSelector succeeds after polling.
	evalCount.Store(0)
	if err := conn.WaitForSelector(ctx, "#ready", time.Second); err != nil {
		t.Fatalf("WaitForSelector: %v", err)
	}
	if evalCount.Load() < 3 {
		t.Fatalf("expected at least 3 polls, got %d", evalCount.Load())
	}

	// WaitForFunction times out when always false.
	if err := conn.WaitForFunction(ctx, "window.never === true", 120*time.Millisecond); err == nil {
		t.Fatal("expected timeout error from WaitForFunction")
	}
}

func TestNativeInputAndScroll(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	var payloads []string

	wsURL, _ := startMockWSServer(t, func(req rpcRequest, _ func(string, any)) (any, *rpcError) {
		pBytes, _ := json.Marshal(req.Params)
		mu.Lock()
		calls = append(calls, req.Method)
		payloads = append(payloads, string(pBytes))
		mu.Unlock()

		if req.Method == "Runtime.evaluate" {
			if strings.Contains(string(pBytes), "#missing") {
				return map[string]any{"result": map[string]any{"value": map[string]any{"error": "element not found"}}}, nil
			}
			return map[string]any{"result": map[string]any{"value": map[string]any{"ok": true}}}, nil
		}
		return map[string]any{}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := Connect(ctx, wsURL)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer conn.Close()

	if err := conn.TypeText(ctx, "hello world"); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	if err := conn.FillSelector(ctx, "#email", "a@b.com"); err != nil {
		t.Fatalf("FillSelector: %v", err)
	}
	if err := conn.FillSelector(ctx, "#missing", "x"); err == nil || !strings.Contains(err.Error(), "element not found") {
		t.Fatalf("expected element not found error, got %v", err)
	}
	if err := conn.PressKey(ctx, "Enter"); err != nil {
		t.Fatalf("PressKey Enter: %v", err)
	}
	if err := conn.PressKey(ctx, "a"); err != nil {
		t.Fatalf("PressKey a: %v", err)
	}
	if err := conn.Scroll(ctx, 10, 250); err != nil {
		t.Fatalf("Scroll: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(calls, ",")
	if !strings.Contains(joined, "Input.insertText") {
		t.Fatalf("expected Input.insertText, got %v", calls)
	}
	if !strings.Contains(joined, "Input.dispatchKeyEvent,Input.dispatchKeyEvent") {
		t.Fatalf("expected keyDown+keyUp Input.dispatchKeyEvent, got %v", calls)
	}
	if !strings.Contains(payloads[len(payloads)-1], `"type":"mouseWheel"`) || !strings.Contains(payloads[len(payloads)-1], `"deltaY":250`) {
		t.Fatalf("unexpected Scroll payload: %s", payloads[len(payloads)-1])
	}
}

func TestResolveTargetErrorContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
			{"id":"sw1","title":"SW","type":"service_worker","url":"https://example.com/sw.js"},
			{"id":"p1","title":"Docs","type":"page","url":"https://example.com/docs"},
			{"id":"p2","title":"Home","type":"page","url":"https://example.com/"}
		]`))
	}))
	defer srv.Close()

	_, err := ResolveTarget(context.Background(), srv.URL, "does-not-exist")
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	for _, want := range []string{"p1", "Docs", "https://example.com/docs", "p2", "Home"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected %q in error message %q", want, msg)
		}
	}
	if strings.Contains(msg, "sw1") {
		t.Fatalf("did not expect non-page target sw1 in error message %q", msg)
	}
}
