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
	for _, want := range []string{"inner_width", "inner_height", "dpr: window.devicePixelRatio", "r.right <= 0 || r.bottom <= 0 || r.left >= vw || r.top >= vh"} {
		if !strings.Contains(domSummaryJS, want) {
			t.Fatalf("domSummaryJS missing %q", want)
		}
	}
}
