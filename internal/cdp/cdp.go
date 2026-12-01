package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const maxHTTPJSONBytes = 16 << 20 // 16 MiB

var cdpHTTPClient = &http.Client{Timeout: 5 * time.Second}

// Target represents a Chrome DevTools target from /json/list.
type Target struct {
	ID                   string `json:"id"`
	Title                string `json:"title"`
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func normalizeBaseURL(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b != "" && !strings.Contains(b, "://") {
		b = "http://" + b
	}
	return b
}

// VersionInfo fetches /json/version from a Chrome remote debugging endpoint.
func VersionInfo(ctx context.Context, baseURL string) (json.RawMessage, error) {
	return httpGetJSON(ctx, normalizeBaseURL(baseURL)+"/json/version")
}

// ListTargets fetches /json/list from a Chrome remote debugging endpoint.
func ListTargets(ctx context.Context, baseURL string) ([]Target, error) {
	raw, err := httpGetJSON(ctx, normalizeBaseURL(baseURL)+"/json/list")
	if err != nil {
		return nil, err
	}
	var targets []Target
	if err := json.Unmarshal(raw, &targets); err != nil {
		return nil, fmt.Errorf("cdp: decode targets: %w", err)
	}
	return targets, nil
}

// ListTargetsFiltered fetches /json/list and, unless verbose is true, keeps only page targets.
func ListTargetsFiltered(ctx context.Context, baseURL string, verbose bool) ([]Target, error) {
	targets, err := ListTargets(ctx, baseURL)
	if err != nil {
		return nil, err
	}
	return FilterTargets(targets, verbose), nil
}

// FilterTargets filters targets to page targets unless verbose is true.
func FilterTargets(targets []Target, verbose bool) []Target {
	if verbose {
		return targets
	}
	out := make([]Target, 0, len(targets))
	for _, t := range targets {
		if t.Type == "page" {
			out = append(out, t)
		}
	}
	return out
}

// ResolveTarget selects a target from /json/list:
// - when targetOrQuery is empty, it returns the first "page" target
// - otherwise it matches by exact ID, or by case-insensitive URL/title substring (preferring "page" targets).
func ResolveTarget(ctx context.Context, baseURL, targetOrQuery string) (*Target, error) {
	targets, err := ListTargets(ctx, baseURL)
	if err != nil {
		return nil, err
	}
	if targetOrQuery == "" {
		for i := range targets {
			if targets[i].Type == "page" {
				t := targets[i]
				return &t, nil
			}
		}
		if len(targets) > 0 {
			return nil, fmt.Errorf("cdp: no page targets found (%d non-page targets open)", len(targets))
		}
		return nil, fmt.Errorf("cdp: no page targets found")
	}
	for i := range targets {
		if targets[i].ID == targetOrQuery {
			t := targets[i]
			return &t, nil
		}
	}
	q := strings.ToLower(targetOrQuery)
	for _, wantPage := range []bool{true, false} {
		for i := range targets {
			if wantPage && targets[i].Type != "page" {
				continue
			}
			if strings.Contains(strings.ToLower(targets[i].URL), q) || strings.Contains(strings.ToLower(targets[i].Title), q) {
				t := targets[i]
				return &t, nil
			}
		}
	}
	return nil, fmt.Errorf("cdp: target %q not found", targetOrQuery)
}

func httpGetJSON(ctx context.Context, endpoint string) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := cdpHTTPClient.Do(req)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("cdp: GET %s: %w (is Chrome/Chromium running with --remote-debugging-port?)", endpoint, err)
		}
		return nil, fmt.Errorf("cdp: GET %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cdp: GET %s returned %d", endpoint, resp.StatusCode)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxHTTPJSONBytes)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("cdp: decode %s: %w", endpoint, err)
	}
	return raw, nil
}

// Conn is a Chrome DevTools Protocol session over a native WebSocket connection.
type Conn struct {
	ws      *WSConn
	nextID  atomic.Int64
	mu      sync.Mutex
	pending map[int64]chan rpcResponse
	closed  chan struct{}
	closing bool
}

type rpcRequest struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type rpcResponse struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func formatRPCError(method string, e *rpcError) error {
	if len(e.Data) > 0 && string(e.Data) != "null" {
		var detail string
		if json.Unmarshal(e.Data, &detail) != nil {
			detail = string(e.Data)
		}
		if detail != "" {
			return fmt.Errorf("cdp: %s error (%d): %s (%s)", method, e.Code, e.Message, detail)
		}
	}
	return fmt.Errorf("cdp: %s error (%d): %s", method, e.Code, e.Message)
}

// Connect opens a CDP WebSocket session to wsURL.
func Connect(ctx context.Context, wsURL string) (*Conn, error) {
	ws, err := DialWS(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	c := &Conn{
		ws:      ws,
		pending: make(map[int64]chan rpcResponse),
		closed:  make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

func (c *Conn) readLoop() {
	defer close(c.closed)
	for {
		msg, err := c.ws.ReadMessage()
		if err != nil {
			c.mu.Lock()
			for id, ch := range c.pending {
				close(ch)
				delete(c.pending, id)
			}
			c.mu.Unlock()
			return
		}
		var resp rpcResponse
		if err := json.Unmarshal(msg, &resp); err != nil || resp.ID == 0 {
			// Ignore unsolicited events when not subscribed.
			continue
		}
		c.mu.Lock()
		ch, ok := c.pending[resp.ID]
		if ok {
			delete(c.pending, resp.ID)
		}
		c.mu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

// Call invokes a CDP method and waits for its response.
func (c *Conn) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id := c.nextID.Add(1)
	ch := make(chan rpcResponse, 1)

	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return nil, fmt.Errorf("cdp: connection closed waiting for %s", method)
	}
	select {
	case <-c.closed:
		c.mu.Unlock()
		return nil, fmt.Errorf("cdp: connection closed waiting for %s", method)
	default:
	}
	c.pending[id] = ch
	c.mu.Unlock()

	payload, err := json.Marshal(rpcRequest{
		ID:     id,
		Method: method,
		Params: params,
	})
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}

	if err := c.ws.WriteText(payload); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}

	select {
	case <-c.closed:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("cdp: connection closed waiting for %s", method)
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	case resp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("cdp: connection closed waiting for %s", method)
		}
		if resp.Error != nil {
			return nil, formatRPCError(method, resp.Error)
		}
		return resp.Result, nil
	}
}

// Navigate navigates the target to url via Page.navigate.
func (c *Conn) Navigate(ctx context.Context, url string) (json.RawMessage, error) {
	return c.Call(ctx, "Page.navigate", map[string]any{"url": url})
}

// Evaluate evaluates a JS expression via Runtime.evaluate.
func (c *Conn) Evaluate(ctx context.Context, expr string) (json.RawMessage, error) {
	return c.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
	})
}

// ViewportClip defines a region and scale for Page.captureScreenshot.
type ViewportClip struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	Scale  float64 `json:"scale"`
}

// ScreenshotOptions configures Page.captureScreenshot.
type ScreenshotOptions struct {
	Format  string        `json:"format,omitempty"`
	Quality int           `json:"quality,omitempty"`
	Clip    *ViewportClip `json:"clip,omitempty"`
	Scale   float64       `json:"scale,omitempty"`
}

// CaptureScreenshot captures a screenshot (defaulting to JPEG quality 60) and returns base64 data.
func (c *Conn) CaptureScreenshot(ctx context.Context, opts *ScreenshotOptions) (string, error) {
	format := "jpeg"
	quality := 60
	params := map[string]any{}

	if opts != nil {
		if f := strings.ToLower(strings.TrimSpace(opts.Format)); f != "" {
			if f == "jpg" {
				f = "jpeg"
			}
			format = f
		}
		if opts.Quality > 0 && opts.Quality <= 100 {
			quality = opts.Quality
		}
		validScale := opts.Scale > 0 && !math.IsNaN(opts.Scale) && !math.IsInf(opts.Scale, 0)
		if opts.Clip != nil {
			clip := *opts.Clip
			if (clip.Scale <= 0 || math.IsNaN(clip.Scale) || math.IsInf(clip.Scale, 0)) && validScale {
				clip.Scale = opts.Scale
			}
			if clip.Scale <= 0 || math.IsNaN(clip.Scale) || math.IsInf(clip.Scale, 0) {
				clip.Scale = 1
			}
			params["clip"] = clip
		} else if validScale && opts.Scale != 1 {
			w, h, err := c.viewportSize(ctx)
			if err != nil {
				return "", err
			}
			if w > 0 && h > 0 {
				params["clip"] = ViewportClip{X: 0, Y: 0, Width: w, Height: h, Scale: opts.Scale}
			}
		}
	}

	switch format {
	case "jpeg", "png", "webp":
	default:
		return "", fmt.Errorf("cdp: unsupported screenshot format %q (expected jpeg, png, or webp)", format)
	}

	params["format"] = format
	if format == "jpeg" || format == "webp" {
		params["quality"] = quality
	}

	raw, err := c.Call(ctx, "Page.captureScreenshot", params)
	if err != nil {
		return "", err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	return out.Data, nil
}

// Screenshot captures a default JPEG screenshot via CaptureScreenshot (returns base64 data).
func (c *Conn) Screenshot(ctx context.Context) (string, error) {
	return c.CaptureScreenshot(ctx, nil)
}

const domSummaryJS = `(() => {
  const vw = window.innerWidth;
  const vh = window.innerHeight;
  const esc = (s) => (typeof CSS !== 'undefined' && CSS.escape) ? CSS.escape(s) : String(s).replace(/([^a-zA-Z0-9_-])/g, '\\$1');
  const uniqueSel = (el) => {
    const tag = el.tagName.toLowerCase();
    if (el.id) {
      const byId = tag + '#' + esc(el.id);
      try { if (document.querySelector(byId) === el) return byId; } catch (_) {}
    }
    if (el.name) {
      const byName = tag + '[name=' + JSON.stringify(String(el.name)) + ']';
      try { if (document.querySelector(byName) === el) return byName; } catch (_) {}
    }
    const parts = [];
    let cur = el;
    while (cur && cur.nodeType === 1 && cur !== document.documentElement) {
      const cTag = cur.tagName.toLowerCase();
      if (cur.id) {
        const idSel = cTag + '#' + esc(cur.id);
        try {
          if (document.querySelector(idSel) === cur) {
            parts.unshift(idSel);
            break;
          }
        } catch (_) {}
      }
      if (cTag === 'body') {
        parts.unshift('body');
        break;
      }
      let idx = 1;
      for (let sib = cur.previousElementSibling; sib; sib = sib.previousElementSibling) {
        if (sib.tagName === cur.tagName) idx++;
      }
      parts.unshift(cTag + ':nth-of-type(' + idx + ')');
      cur = cur.parentElement;
    }
    return parts.join(' > ') || tag;
  };
  const els = document.querySelectorAll('a,button,input:not([type="hidden"]),select,textarea,summary,[role="button"],[role="link"],[role="checkbox"],[role="tab"],[role="menuitem"]');
  const out = [];
  for (const el of els) {
    if (out.length >= 80) break;
    const r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) continue;
    if (r.right <= 0 || r.bottom <= 0 || r.left >= vw || r.top >= vh) continue;
    const st = getComputedStyle(el);
    if (st.visibility === 'hidden' || st.visibility === 'collapse' || st.display === 'none') continue;
    const sel = uniqueSel(el);
    const text = (el.innerText || el.value || el.placeholder || el.getAttribute('aria-label') || el.getAttribute('title') || '').trim().replace(/\s+/g, ' ').slice(0, 80);
    const item = {
      tag: el.tagName.toLowerCase(),
      selector: sel,
      text,
      x: Math.round(r.left + r.width / 2),
      y: Math.round(r.top + r.height / 2),
      w: Math.round(r.width),
      h: Math.round(r.height)
    };
    const href = typeof el.href === 'string' ? el.href : (el.getAttribute('href') || '');
    if (href) item.href = href.slice(0, 120);
    if (el.type && typeof el.type === 'string') item.type = el.type;
    out.push(item);
  }
  return {
    title: document.title,
    url: location.href,
    inner_width: vw,
    inner_height: vh,
    dpr: window.devicePixelRatio || 1,
    chrome_top: Math.max(0, Math.round(window.outerHeight - window.innerHeight)),
    items: out
  };
})()`

// DOMSummary extracts visible interactive elements (links, buttons, inputs) with selectors and short text.
func (c *Conn) DOMSummary(ctx context.Context) (json.RawMessage, error) {
	return c.Evaluate(ctx, domSummaryJS)
}

// DispatchMouse sends Input.dispatchMouseEvent.
func (c *Conn) DispatchMouse(ctx context.Context, eventType string, x, y float64, button string) error {
	params := map[string]any{
		"type": eventType,
		"x":    x,
		"y":    y,
	}
	btn := strings.ToLower(strings.TrimSpace(button))
	if btn != "" {
		params["button"] = btn
		if btn != "none" && (eventType == "mousePressed" || eventType == "mouseReleased") {
			params["clickCount"] = 1
			if eventType == "mousePressed" {
				switch btn {
				case "left":
					params["buttons"] = 1
				case "right":
					params["buttons"] = 2
				case "middle":
					params["buttons"] = 4
				}
			}
		}
	}
	_, err := c.Call(ctx, "Input.dispatchMouseEvent", params)
	return err
}

type evalExceptionDetails struct {
	Text      string `json:"text"`
	Exception *struct {
		Description string `json:"description"`
	} `json:"exception"`
}

func (e *evalExceptionDetails) message() string {
	if e == nil {
		return ""
	}
	if e.Exception != nil && e.Exception.Description != "" {
		return e.Exception.Description
	}
	return e.Text
}

// ClickAt dispatches a left mouse click at CSS viewport coordinates (x, y).
func (c *Conn) ClickAt(ctx context.Context, x, y float64) error {
	if err := c.DispatchMouse(ctx, "mouseMoved", x, y, ""); err != nil {
		return err
	}
	if err := c.DispatchMouse(ctx, "mousePressed", x, y, "left"); err != nil {
		return err
	}
	return c.DispatchMouse(ctx, "mouseReleased", x, y, "left")
}

// ClickSelector scrolls the first element matching selector into view and clicks its center.
func (c *Conn) ClickSelector(ctx context.Context, selector string) error {
	if strings.TrimSpace(selector) == "" {
		return fmt.Errorf("cdp: click selector: empty selector")
	}
	selJSON, err := json.Marshal(selector)
	if err != nil {
		return err
	}
	expr := fmt.Sprintf(`(() => {
  const el = document.querySelector(%s);
  if (!el) return {error: "element not found"};
  el.scrollIntoView({block: "center", inline: "center"});
  const r = el.getBoundingClientRect();
  if (r.width <= 0 || r.height <= 0) return {error: "element has zero size"};
  return {x: r.left + r.width / 2, y: r.top + r.height / 2};
})()`, string(selJSON))

	raw, err := c.Evaluate(ctx, expr)
	if err != nil {
		return err
	}
	var out struct {
		ExceptionDetails *evalExceptionDetails `json:"exceptionDetails"`
		Result           struct {
			Value struct {
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
				Error string  `json:"error"`
			} `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("cdp: parse click target: %w", err)
	}
	if out.ExceptionDetails != nil {
		return fmt.Errorf("cdp: click %q: %s", selector, out.ExceptionDetails.message())
	}
	if out.Result.Value.Error != "" {
		return fmt.Errorf("cdp: click %q: %s", selector, out.Result.Value.Error)
	}
	return c.ClickAt(ctx, out.Result.Value.X, out.Result.Value.Y)
}

func (c *Conn) viewportSize(ctx context.Context) (float64, float64, error) {
	raw, err := c.Evaluate(ctx, `({w: window.innerWidth, h: window.innerHeight})`)
	if err != nil {
		return 0, 0, err
	}
	var out struct {
		ExceptionDetails *evalExceptionDetails `json:"exceptionDetails"`
		Result           struct {
			Value struct {
				W float64 `json:"w"`
				H float64 `json:"h"`
			} `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, 0, fmt.Errorf("cdp: parse viewport size: %w", err)
	}
	if out.ExceptionDetails != nil {
		return 0, 0, fmt.Errorf("cdp: query viewport size: %s", out.ExceptionDetails.message())
	}
	return out.Result.Value.W, out.Result.Value.H, nil
}

// DispatchKey sends Input.dispatchKeyEvent.
func (c *Conn) DispatchKey(ctx context.Context, eventType, text string) error {
	_, err := c.Call(ctx, "Input.dispatchKeyEvent", map[string]any{
		"type": eventType,
		"text": text,
	})
	return err
}

// Close closes the CDP WebSocket connection.
func (c *Conn) Close() error {
	if c == nil || c.ws == nil {
		return nil
	}
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return nil
	}
	c.closing = true
	c.mu.Unlock()
	return c.ws.Close()
}
