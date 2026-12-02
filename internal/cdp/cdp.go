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
	pages := FilterTargets(targets, false)
	if len(pages) == 0 {
		return nil, fmt.Errorf("cdp: target %q not found (no page targets available)", targetOrQuery)
	}
	avail := make([]string, 0, len(pages))
	for _, p := range pages {
		avail = append(avail, fmt.Sprintf("%s: %q (%s)", p.ID, p.Title, p.URL))
	}
	return nil, fmt.Errorf("cdp: target %q not found; available page targets: [%s]", targetOrQuery, strings.Join(avail, ", "))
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
	subs    map[uint64]eventSub
	nextSub uint64
	closed  chan struct{}
	closing bool
}

type eventSub struct {
	method string
	ch     chan json.RawMessage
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
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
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
		if err := json.Unmarshal(msg, &resp); err != nil {
			continue
		}
		if resp.ID == 0 {
			if resp.Method != "" {
				c.mu.Lock()
				for _, sub := range c.subs {
					if sub.method == resp.Method {
						select {
						case sub.ch <- resp.Params:
						default:
						}
					}
				}
				c.mu.Unlock()
			}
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

// IsClosed reports whether the connection has been closed or is closing.
func (c *Conn) IsClosed() bool {
	if c == nil || c.ws == nil {
		return true
	}
	c.mu.Lock()
	closing := c.closing
	c.mu.Unlock()
	if closing {
		return true
	}
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

func (c *Conn) subscribe(method string) (<-chan json.RawMessage, func()) {
	ch := make(chan json.RawMessage, 16)
	c.mu.Lock()
	if c.subs == nil {
		c.subs = make(map[uint64]eventSub)
	}
	c.nextSub++
	id := c.nextSub
	c.subs[id] = eventSub{method: method, ch: ch}
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		delete(c.subs, id)
		c.mu.Unlock()
	}
}

// Navigate navigates the target to url via Page.navigate.
func (c *Conn) Navigate(ctx context.Context, url string) (json.RawMessage, error) {
	return c.Call(ctx, "Page.navigate", map[string]any{"url": url})
}

// NavigateWait navigates the target to url and waits for the specified lifecycle event
// ("load", "domcontentloaded", or "none"; empty defaults to "load").
func (c *Conn) NavigateWait(ctx context.Context, url, waitUntil string) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	mode := strings.ToLower(strings.TrimSpace(waitUntil))
	if mode == "" {
		mode = "load"
	}
	var eventName string
	switch mode {
	case "none":
		return c.Navigate(ctx, url)
	case "load":
		eventName = "Page.loadEventFired"
	case "domcontentloaded":
		eventName = "Page.domContentLoadedEventFired"
	default:
		return nil, fmt.Errorf("cdp: unsupported waitUntil %q (expected load, domcontentloaded, or none)", waitUntil)
	}

	evCh, unsub := c.subscribe(eventName)
	defer unsub()

	if _, err := c.Call(ctx, "Page.enable", nil); err != nil {
		return nil, err
	}
	raw, err := c.Navigate(ctx, url)
	if err != nil {
		return raw, err
	}
	var navOut struct {
		ErrorText string `json:"errorText"`
	}
	if json.Unmarshal(raw, &navOut) == nil && navOut.ErrorText != "" {
		return raw, fmt.Errorf("cdp: navigate %s: %s", url, navOut.ErrorText)
	}

	select {
	case <-evCh:
		return raw, nil
	case <-c.closed:
		return raw, fmt.Errorf("cdp: connection closed waiting for %s", eventName)
	case <-ctx.Done():
		return raw, ctx.Err()
	}
}

// WaitForSelector polls until an element matching selector exists in the DOM or timeout/ctx expires.
func (c *Conn) WaitForSelector(ctx context.Context, selector string, timeout time.Duration) error {
	if strings.TrimSpace(selector) == "" {
		return fmt.Errorf("cdp: wait for selector: empty selector")
	}
	selJSON, err := json.Marshal(selector)
	if err != nil {
		return err
	}
	return c.WaitForFunction(ctx, fmt.Sprintf("Boolean(document.querySelector(%s))", string(selJSON)), timeout)
}

// WaitForFunction polls until expr (or the function it evaluates to) returns a truthy value.
func (c *Conn) WaitForFunction(ctx context.Context, expr string, timeout time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(expr) == "" {
		return fmt.Errorf("cdp: wait for function: empty expression")
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	wrapped := fmt.Sprintf(`(() => {
  const fn = (%s);
  return Boolean(typeof fn === 'function' ? fn() : fn);
})()`, expr)

	var lastErr error
	check := func() (bool, error) {
		raw, err := c.Evaluate(ctx, wrapped)
		if err != nil {
			if c.IsClosed() || ctx.Err() != nil {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		var out struct {
			ExceptionDetails *evalExceptionDetails `json:"exceptionDetails"`
			Result           struct {
				Value bool `json:"value"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			lastErr = fmt.Errorf("cdp: parse wait result: %w", err)
			return false, nil
		}
		if out.ExceptionDetails != nil {
			lastErr = fmt.Errorf("cdp: wait expression: %s", out.ExceptionDetails.message())
			return false, nil
		}
		return out.Result.Value, nil
	}

	if ok, err := check(); err != nil {
		return err
	} else if ok {
		return nil
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-c.closed:
			return fmt.Errorf("cdp: connection closed waiting for condition")
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("%w (last error: %v)", ctx.Err(), lastErr)
			}
			return ctx.Err()
		case <-ticker.C:
			if ok, err := check(); err != nil {
				return err
			} else if ok {
				return nil
			}
		}
	}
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

const pageCursorSnippet = `const __tetherMove = (cx, cy, pulse) => {
  try {
    const id = '__tether_cdp_cursor';
    let cur = document.getElementById(id);
    if (!cur) {
      cur = document.createElement('div');
      cur.id = id;
      cur.style.cssText = 'position:fixed;left:0;top:0;width:28px;height:28px;pointer-events:none;z-index:2147483647;transition:transform 160ms cubic-bezier(.22,1,.36,1),opacity 200ms ease;opacity:1;';
      cur.innerHTML = '<svg width="24" height="24" viewBox="0 0 24 24"><path d="M3 2l7 18 3-7 7-3z" fill="#38bdf8" stroke="#0d1117" stroke-width="1.5"/></svg>';
      (document.body || document.documentElement).appendChild(cur);
    }
    cur.style.opacity = '1';
    cur.style.transform = 'translate3d(' + (cx - 3) + 'px,' + (cy - 2) + 'px,0) scale(' + (pulse ? 0.85 : 1) + ')';
    clearTimeout(window.__tether_cdp_timer);
    window.__tether_cdp_timer = setTimeout(() => { if (cur) cur.style.opacity = '0'; }, 1800);
  } catch (_) {}
};`

// ShowPageCursor renders a non-intrusive virtual cyan cursor inside the page DOM
// at CSS viewport coordinates (x, y) without moving the user's OS cursor.
func (c *Conn) ShowPageCursor(ctx context.Context, x, y float64, pulse bool) error {
	expr := fmt.Sprintf(`(() => { %s __tetherMove(%f, %f, %v); })()`, pageCursorSnippet, x, y, pulse)
	_, err := c.Evaluate(ctx, expr)
	return err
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
  %s
  const el = document.querySelector(%s);
  if (!el) return {error: "element not found"};
  el.scrollIntoView({block: "center", inline: "center"});
  const r = el.getBoundingClientRect();
  if (r.width <= 0 || r.height <= 0) return {error: "element has zero size"};
  const cx = r.left + r.width / 2, cy = r.top + r.height / 2;
  __tetherMove(cx, cy, true);
  return {x: cx, y: cy};
})()`, pageCursorSnippet, string(selJSON))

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

// TypeText inserts text at the current focus using Input.insertText.
func (c *Conn) TypeText(ctx context.Context, text string) error {
	_, err := c.Call(ctx, "Input.insertText", map[string]any{
		"text": text,
	})
	return err
}

// FillSelector focuses the first element matching selector, sets its value, and dispatches input/change events.
func (c *Conn) FillSelector(ctx context.Context, selector, text string) error {
	if strings.TrimSpace(selector) == "" {
		return fmt.Errorf("cdp: fill selector: empty selector")
	}
	selJSON, err := json.Marshal(selector)
	if err != nil {
		return err
	}
	textJSON, err := json.Marshal(text)
	if err != nil {
		return err
	}
	expr := fmt.Sprintf(`(() => {
  %s
  const el = document.querySelector(%s);
  if (!el) return {error: "element not found"};
  el.scrollIntoView({block: "center", inline: "center"});
  const r = el.getBoundingClientRect();
  if (r.width > 0 && r.height > 0) __tetherMove(r.left + r.width / 2, r.top + r.height / 2, false);
  if (typeof el.focus === 'function') el.focus();
  const val = %s;
  if ('value' in el) {
    const proto = Object.getPrototypeOf(el);
    const desc = proto && Object.getOwnPropertyDescriptor(proto, 'value');
    if (desc && typeof desc.set === 'function') {
      desc.set.call(el, val);
    } else {
      el.value = val;
    }
  } else if (el.isContentEditable) {
    el.textContent = val;
  } else {
    return {error: "element is not fillable"};
  }
  el.dispatchEvent(new Event('input', {bubbles: true}));
  el.dispatchEvent(new Event('change', {bubbles: true}));
  return {ok: true};
})()`, pageCursorSnippet, string(selJSON), string(textJSON))

	raw, err := c.Evaluate(ctx, expr)
	if err != nil {
		return err
	}
	var out struct {
		ExceptionDetails *evalExceptionDetails `json:"exceptionDetails"`
		Result           struct {
			Value struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			} `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("cdp: parse fill target: %w", err)
	}
	if out.ExceptionDetails != nil {
		return fmt.Errorf("cdp: fill %q: %s", selector, out.ExceptionDetails.message())
	}
	if out.Result.Value.Error != "" {
		return fmt.Errorf("cdp: fill %q: %s", selector, out.Result.Value.Error)
	}
	return nil
}

type keySpec struct {
	key     string
	code    string
	vk      int
	text    string
	hasText bool
}

var namedKeys = map[string]keySpec{
	"enter":      {key: "Enter", code: "Enter", vk: 13, text: "\r", hasText: true},
	"return":     {key: "Enter", code: "Enter", vk: 13, text: "\r", hasText: true},
	"tab":        {key: "Tab", code: "Tab", vk: 9},
	"escape":     {key: "Escape", code: "Escape", vk: 27},
	"esc":        {key: "Escape", code: "Escape", vk: 27},
	"backspace":  {key: "Backspace", code: "Backspace", vk: 8},
	"delete":     {key: "Delete", code: "Delete", vk: 46},
	"arrowup":    {key: "ArrowUp", code: "ArrowUp", vk: 38},
	"arrowdown":  {key: "ArrowDown", code: "ArrowDown", vk: 40},
	"arrowleft":  {key: "ArrowLeft", code: "ArrowLeft", vk: 37},
	"arrowright": {key: "ArrowRight", code: "ArrowRight", vk: 39},
	"home":       {key: "Home", code: "Home", vk: 36},
	"end":        {key: "End", code: "End", vk: 35},
	"pageup":     {key: "PageUp", code: "PageUp", vk: 33},
	"pagedown":   {key: "PageDown", code: "PageDown", vk: 34},
	"space":      {key: " ", code: "Space", vk: 32, text: " ", hasText: true},
	" ":          {key: " ", code: "Space", vk: 32, text: " ", hasText: true},
}

func resolveKeySpec(key string) keySpec {
	if spec, ok := namedKeys[strings.ToLower(key)]; ok {
		return spec
	}
	spec := keySpec{key: key}
	runes := []rune(key)
	if len(runes) == 1 {
		r := runes[0]
		spec.text = key
		spec.hasText = true
		switch {
		case r >= 'a' && r <= 'z':
			upper := r - 'a' + 'A'
			spec.code = "Key" + string(upper)
			spec.vk = int(upper)
		case r >= 'A' && r <= 'Z':
			spec.code = "Key" + string(r)
			spec.vk = int(r)
		case r >= '0' && r <= '9':
			spec.code = "Digit" + string(r)
			spec.vk = int(r)
		}
	}
	return spec
}

// PressKey sends keyDown and keyUp events via Input.dispatchKeyEvent for a key name or character.
func (c *Conn) PressKey(ctx context.Context, key string) error {
	if key == "" {
		return fmt.Errorf("cdp: press key: empty key")
	}
	spec := resolveKeySpec(key)
	downParams := map[string]any{
		"type": "keyDown",
		"key":  spec.key,
	}
	upParams := map[string]any{
		"type": "keyUp",
		"key":  spec.key,
	}
	if spec.code != "" {
		downParams["code"] = spec.code
		upParams["code"] = spec.code
	}
	if spec.vk != 0 {
		downParams["windowsVirtualKeyCode"] = spec.vk
		downParams["nativeVirtualKeyCode"] = spec.vk
		upParams["windowsVirtualKeyCode"] = spec.vk
		upParams["nativeVirtualKeyCode"] = spec.vk
	}
	if spec.hasText {
		downParams["text"] = spec.text
		downParams["unmodifiedText"] = spec.text
	}
	if _, err := c.Call(ctx, "Input.dispatchKeyEvent", downParams); err != nil {
		return err
	}
	_, err := c.Call(ctx, "Input.dispatchKeyEvent", upParams)
	return err
}

// Scroll dispatches a mouseWheel event with the given deltas via Input.dispatchMouseEvent.
func (c *Conn) Scroll(ctx context.Context, deltaX, deltaY float64) error {
	_, err := c.Call(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type":   "mouseWheel",
		"x":      0,
		"y":      0,
		"deltaX": deltaX,
		"deltaY": deltaY,
	})
	return err
}

// SequenceStep represents one step in a batched CDP macro.
type SequenceStep struct {
	Action     string  `json:"action"` // navigate, wait, click, type, press_key, scroll, eval, sleep_ms
	URL        string  `json:"url,omitempty"`
	WaitUntil  string  `json:"wait_until,omitempty"`
	Selector   string  `json:"selector,omitempty"`
	Expression string  `json:"expression,omitempty"`
	Text       string  `json:"text,omitempty"`
	Submit     bool    `json:"submit,omitempty"`
	Key        string  `json:"key,omitempty"`
	X          float64 `json:"x,omitempty"`
	Y          float64 `json:"y,omitempty"`
	DeltaX     float64 `json:"delta_x,omitempty"`
	DeltaY     float64 `json:"delta_y,omitempty"`
	TimeoutMs  int     `json:"timeout_ms,omitempty"`
	SleepMs    int     `json:"sleep_ms,omitempty"`
}

// ExecuteSequence runs a sequence of CDP steps over the same persistent connection.
func (c *Conn) ExecuteSequence(ctx context.Context, steps []SequenceStep) error {
	for i, s := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		act := strings.ToLower(strings.TrimSpace(s.Action))
		switch act {
		case "navigate":
			if strings.TrimSpace(s.URL) == "" {
				return fmt.Errorf("cdp: step %d (navigate): url is required", i)
			}
			wu := s.WaitUntil
			if wu == "" {
				wu = "load"
			}
			if _, err := c.NavigateWait(ctx, s.URL, wu); err != nil {
				return fmt.Errorf("cdp: step %d (navigate): %w", i, err)
			}
		case "wait":
			timeout := 5 * time.Second
			if s.TimeoutMs > 0 {
				timeout = time.Duration(s.TimeoutMs) * time.Millisecond
			}
			if strings.TrimSpace(s.Selector) != "" {
				if err := c.WaitForSelector(ctx, s.Selector, timeout); err != nil {
					return fmt.Errorf("cdp: step %d (wait): %w", i, err)
				}
			} else if strings.TrimSpace(s.Expression) != "" {
				if err := c.WaitForFunction(ctx, s.Expression, timeout); err != nil {
					return fmt.Errorf("cdp: step %d (wait): %w", i, err)
				}
			} else {
				return fmt.Errorf("cdp: step %d (wait): selector or expression is required", i)
			}
		case "click":
			if strings.TrimSpace(s.Selector) != "" {
				if err := c.ClickSelector(ctx, s.Selector); err != nil {
					return fmt.Errorf("cdp: step %d (click): %w", i, err)
				}
			} else {
				if err := c.ClickAt(ctx, s.X, s.Y); err != nil {
					return fmt.Errorf("cdp: step %d (click): %w", i, err)
				}
			}
		case "type":
			if strings.TrimSpace(s.Selector) != "" {
				if err := c.FillSelector(ctx, s.Selector, s.Text); err != nil {
					return fmt.Errorf("cdp: step %d (type): %w", i, err)
				}
			} else {
				if err := c.TypeText(ctx, s.Text); err != nil {
					return fmt.Errorf("cdp: step %d (type): %w", i, err)
				}
			}
			if s.Submit {
				if err := c.PressKey(ctx, "Enter"); err != nil {
					return fmt.Errorf("cdp: step %d (type submit): %w", i, err)
				}
			}
		case "press_key":
			if err := c.PressKey(ctx, s.Key); err != nil {
				return fmt.Errorf("cdp: step %d (press_key): %w", i, err)
			}
		case "scroll":
			if err := c.Scroll(ctx, s.DeltaX, s.DeltaY); err != nil {
				return fmt.Errorf("cdp: step %d (scroll): %w", i, err)
			}
		case "eval":
			if _, err := c.Evaluate(ctx, s.Expression); err != nil {
				return fmt.Errorf("cdp: step %d (eval): %w", i, err)
			}
		case "sleep_ms":
			if s.SleepMs > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Duration(s.SleepMs) * time.Millisecond):
				}
			}
		default:
			return fmt.Errorf("cdp: step %d: unknown action %q", i, s.Action)
		}
	}
	return nil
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
