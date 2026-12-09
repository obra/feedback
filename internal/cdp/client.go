package cdp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	healthCheckTimeout     = 2 * time.Second
	defaultNetworkQuietFor = 500 * time.Millisecond
	defaultNetworkMaxWait  = 15 * time.Second
	maxResponseBodyBytes   = 4 << 20 // 4 MiB
	maxWSReadLimit         = 16 << 20
)

// CapturedResponse holds a passively observed HTTP response and its body from Chrome CDP.
type CapturedResponse struct {
	RequestID string
	URL       string
	Status    int
	MIMEType  string
	Body      []byte
}

// PageInfo holds metadata about the current page loaded in a tab.
type PageInfo struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	BodySnippet string `json:"body"`
}

// TabSession represents an attached CDP page session used for one capture visit.
type TabSession interface {
	Navigate(ctx context.Context, targetURL string) error
	WaitNetworkQuiet(ctx context.Context, quietFor, maxWait time.Duration) error
	ScrollWheel(ctx context.Context, deltaY float64) error
	EvalString(ctx context.Context, js string) (string, error)
	CurrentPageInfo(ctx context.Context) (PageInfo, error)
	ExtractSSRBlobs(ctx context.Context) ([][]byte, error)
	CookiesForURL(ctx context.Context, targetURL string) (string, error)
	CapturedResponses(ctx context.Context) ([]CapturedResponse, error)
	Close(ctx context.Context) error
}

// Browser manages CDP connections to a running Chromium/Chrome instance.
type Browser interface {
	HealthCheck(ctx context.Context) error
	OpenCaptureTab(ctx context.Context, platform string, matcher func(url, mime string, status int) bool) (TabSession, error)
	NavigateVisibleTab(ctx context.Context, targetURL string) error
}

// Client implements Browser over Chrome's HTTP and WebSocket DevTools protocol.
type Client struct {
	httpEndpoint string
	httpClient   *http.Client
	wsDialer     *websocket.Dialer

	mu         sync.Mutex
	captureIDs map[string]struct{}
}

// NewClient returns a CDP client targeting Chrome's HTTP DevTools endpoint (e.g. http://127.0.0.1:9222).
func NewClient(httpEndpoint string) *Client {
	return &Client{
		httpEndpoint: strings.TrimRight(strings.TrimSpace(httpEndpoint), "/"),
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		wsDialer: &websocket.Dialer{
			HandshakeTimeout: 5 * time.Second,
		},
		captureIDs: make(map[string]struct{}),
	}
}

type jsonTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

type jsonVersion struct {
	Browser              string `json:"Browser"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// HealthCheck queries /json/version with a 2s timeout and confirms webSocketDebuggerUrl is present.
func (c *Client) HealthCheck(ctx context.Context) error {
	if c.httpEndpoint == "" {
		return errors.New("cdp http endpoint is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	hctx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(hctx, http.MethodGet, c.httpEndpoint+"/json/version", nil)
	if err != nil {
		return fmt.Errorf("build cdp health request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("cdp /json/version: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("cdp /json/version: HTTP %d", resp.StatusCode)
	}

	var ver jsonVersion
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ver); err != nil {
		return fmt.Errorf("decode cdp /json/version: %w", err)
	}
	if strings.TrimSpace(ver.WebSocketDebuggerURL) == "" {
		return errors.New("cdp /json/version missing webSocketDebuggerUrl")
	}
	return nil
}

// OpenCaptureTab opens a clean isolated tab for capture, attaches CDP domains, and records matched responses.
func (c *Client) OpenCaptureTab(ctx context.Context, platform string, matcher func(url, mime string, status int) bool) (TabSession, error) {
	if c.httpEndpoint == "" {
		return nil, errors.New("cdp http endpoint is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	target, err := c.openNewTab(ctx, "about:blank")
	if err != nil {
		return nil, err
	}
	if target.ID != "" {
		c.markCaptureTab(target.ID, true)
	}

	cleanupNewTab := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if target.ID != "" {
			c.markCaptureTab(target.ID, false)
			_ = c.closeTab(closeCtx, target.ID)
		}
	}

	sess, err := c.attachSession(ctx, target, matcher)
	if err != nil {
		cleanupNewTab()
		return nil, err
	}

	for _, domain := range []string{"Page.enable", "Network.enable", "Runtime.enable"} {
		if _, err := sess.call(ctx, domain, nil); err != nil {
			_ = sess.Close(ctx)
			return nil, fmt.Errorf("cdp %s: %w", domain, err)
		}
	}

	return sess, nil
}

// NavigateVisibleTab finds (or creates) an interactive page tab, activates it, and navigates to targetURL.
func (c *Client) NavigateVisibleTab(ctx context.Context, targetURL string) error {
	if c.httpEndpoint == "" {
		return errors.New("cdp http endpoint is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	targets, err := c.listTargets(ctx)
	if err != nil {
		return err
	}

	var chosen jsonTarget
	var found bool
	for _, t := range targets {
		if t.Type == "page" && strings.TrimSpace(t.WebSocketDebuggerURL) != "" && !c.isCaptureTab(t.ID) {
			chosen = t
			found = true
			break
		}
	}
	if !found {
		chosen, err = c.openNewTab(ctx, "about:blank")
		if err != nil {
			return err
		}
	}

	if chosen.ID != "" {
		_ = c.activateTabHTTP(ctx, chosen.ID)
	}

	sess, err := c.attachDetachedSession(ctx, chosen)
	if err != nil {
		return err
	}
	defer sess.closeWSOnly()

	_, _ = sess.call(ctx, "Page.enable", nil)
	if chosen.ID != "" {
		_, _ = sess.call(ctx, "Target.activateTarget", map[string]any{"targetId": chosen.ID})
	}
	return sess.Navigate(ctx, targetURL)
}

func (c *Client) markCaptureTab(id string, active bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if active {
		c.captureIDs[id] = struct{}{}
	} else {
		delete(c.captureIDs, id)
	}
}

func (c *Client) isCaptureTab(id string) bool {
	if id == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.captureIDs[id]
	return ok
}

func (c *Client) listTargets(ctx context.Context) ([]jsonTarget, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.httpEndpoint+"/json/list", nil)
	if err != nil {
		return nil, fmt.Errorf("build cdp /json/list request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cdp /json/list: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("cdp /json/list: HTTP %d", resp.StatusCode)
	}

	var targets []jsonTarget
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&targets); err != nil {
		return nil, fmt.Errorf("decode cdp /json/list: %w", err)
	}
	return targets, nil
}

func (c *Client) openNewTab(ctx context.Context, initialURL string) (jsonTarget, error) {
	endpoint := c.httpEndpoint + "/json/new"
	if initialURL != "" {
		endpoint += "?" + initialURL
	}

	resp, err := c.doWith405Fallback(ctx, http.MethodPut, http.MethodGet, endpoint)
	if err != nil {
		return jsonTarget{}, fmt.Errorf("cdp /json/new: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return jsonTarget{}, fmt.Errorf("cdp /json/new: HTTP %d", resp.StatusCode)
	}

	var target jsonTarget
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&target); err != nil {
		return jsonTarget{}, fmt.Errorf("decode cdp /json/new: %w", err)
	}
	if strings.TrimSpace(target.WebSocketDebuggerURL) == "" {
		return jsonTarget{}, errors.New("cdp /json/new missing webSocketDebuggerUrl")
	}
	return target, nil
}

func (c *Client) closeTab(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	endpoint := c.httpEndpoint + "/json/close/" + url.PathEscape(id)
	resp, err := c.doWith405Fallback(ctx, http.MethodGet, http.MethodPut, endpoint)
	if err != nil {
		return fmt.Errorf("cdp /json/close: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (c *Client) activateTabHTTP(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	endpoint := c.httpEndpoint + "/json/activate/" + url.PathEscape(id)
	resp, err := c.doWith405Fallback(ctx, http.MethodGet, http.MethodPut, endpoint)
	if err != nil {
		return fmt.Errorf("cdp /json/activate: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (c *Client) doWith405Fallback(ctx context.Context, primaryMethod, fallbackMethod, endpoint string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, primaryMethod, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusMethodNotAllowed {
		return resp, nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	fbReq, err := http.NewRequestWithContext(ctx, fallbackMethod, endpoint, nil)
	if err != nil {
		return nil, err
	}
	return c.httpClient.Do(fbReq)
}

func (c *Client) attachSession(ctx context.Context, target jsonTarget, matcher func(url, mime string, status int) bool) (*tabSession, error) {
	return c.newTabSession(ctx, target, matcher, true)
}

func (c *Client) attachDetachedSession(ctx context.Context, target jsonTarget) (*tabSession, error) {
	return c.newTabSession(ctx, target, nil, false)
}

func (c *Client) newTabSession(ctx context.Context, target jsonTarget, matcher func(url, mime string, status int) bool, ownsTarget bool) (*tabSession, error) {
	conn, _, err := c.wsDialer.DialContext(ctx, target.WebSocketDebuggerURL, nil)
	if err != nil {
		return nil, fmt.Errorf("dial cdp websocket %q: %w", target.WebSocketDebuggerURL, err)
	}

	s := &tabSession{
		client:       c,
		targetID:     target.ID,
		ownsTarget:   ownsTarget,
		conn:         conn,
		matcher:      matcher,
		pending:      make(map[int64]chan cdpResponse),
		inflight:     make(map[string]struct{}),
		matchedIdx:   make(map[string]int),
		lastActivity: time.Now(),
		netNotify:    make(chan struct{}),
		done:         make(chan struct{}),
	}

	conn.SetReadLimit(maxWSReadLimit)
	conn.SetPingHandler(func(appData string) error {
		s.writeMu.Lock()
		err := conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
		s.writeMu.Unlock()
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})

	go s.readLoop()
	return s, nil
}

type cdpRequest struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *cdpError) Error() string {
	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

type cdpEnvelope struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *cdpError       `json:"error,omitempty"`
}

type cdpResponse struct {
	Result json.RawMessage
	Err    error
}

type matchedMeta struct {
	RequestID string
	URL       string
	Status    int
	MIMEType  string
}

type tabSession struct {
	client     *Client
	targetID   string
	ownsTarget bool
	conn       *websocket.Conn
	matcher    func(url, mime string, status int) bool

	nextID  atomic.Int64
	writeMu sync.Mutex

	mu           sync.Mutex
	closed       bool
	pending      map[int64]chan cdpResponse
	inflight     map[string]struct{}
	matched      []matchedMeta
	matchedIdx   map[string]int
	lastActivity time.Time
	netNotify    chan struct{}

	done      chan struct{}
	closeOnce sync.Once
}

func (s *tabSession) readLoop() {
	defer func() {
		s.mu.Lock()
		s.closed = true
		for id := range s.pending {
			delete(s.pending, id)
		}
		if s.netNotify != nil {
			close(s.netNotify)
			s.netNotify = nil
		}
		s.mu.Unlock()
		close(s.done)
	}()

	for {
		_, raw, err := s.conn.ReadMessage()
		if err != nil {
			return
		}
		var msg cdpEnvelope
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg.ID != 0 {
			s.mu.Lock()
			ch := s.pending[msg.ID]
			delete(s.pending, msg.ID)
			s.mu.Unlock()
			if ch != nil {
				var rpcErr error
				if msg.Error != nil {
					rpcErr = msg.Error
				}
				ch <- cdpResponse{Result: msg.Result, Err: rpcErr}
			}
			continue
		}
		if msg.Method != "" {
			s.handleEvent(msg.Method, msg.Params)
		}
	}
}

func (s *tabSession) handleEvent(method string, params json.RawMessage) {
	switch method {
	case "Network.requestWillBeSent":
		var p struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(params, &p) == nil {
			s.mu.Lock()
			if p.RequestID != "" {
				s.inflight[p.RequestID] = struct{}{}
			}
			s.touchNetworkLocked()
			s.mu.Unlock()
		}
	case "Network.loadingFinished", "Network.loadingFailed":
		var p struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(params, &p) == nil {
			s.mu.Lock()
			if p.RequestID != "" {
				delete(s.inflight, p.RequestID)
			}
			s.touchNetworkLocked()
			s.mu.Unlock()
		}
	case "Network.responseReceived":
		var p struct {
			RequestID string `json:"requestId"`
			Response  struct {
				URL      string `json:"url"`
				Status   int    `json:"status"`
				MIMEType string `json:"mimeType"`
			} `json:"response"`
		}
		if json.Unmarshal(params, &p) != nil || p.RequestID == "" {
			return
		}
		isStatusSignal := p.Response.Status == http.StatusUnauthorized ||
			p.Response.Status == http.StatusForbidden ||
			p.Response.Status == http.StatusTooManyRequests
		matches := s.matcher != nil && s.matcher(p.Response.URL, p.Response.MIMEType, p.Response.Status)

		s.mu.Lock()
		if isStatusSignal || matches {
			meta := matchedMeta{
				RequestID: p.RequestID,
				URL:       p.Response.URL,
				Status:    p.Response.Status,
				MIMEType:  p.Response.MIMEType,
			}
			if idx, exists := s.matchedIdx[p.RequestID]; exists {
				s.matched[idx] = meta
			} else {
				s.matchedIdx[p.RequestID] = len(s.matched)
				s.matched = append(s.matched, meta)
			}
		}
		s.touchNetworkLocked()
		s.mu.Unlock()
	}
}

func (s *tabSession) touchNetworkLocked() {
	s.lastActivity = time.Now()
	if s.netNotify != nil {
		close(s.netNotify)
		s.netNotify = make(chan struct{})
	}
}

func (s *tabSession) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := s.nextID.Add(1)
	ch := make(chan cdpResponse, 1)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errors.New("cdp session closed")
	}
	s.pending[id] = ch
	s.mu.Unlock()

	req := cdpRequest{ID: id, Method: method, Params: params}
	s.writeMu.Lock()
	err := s.conn.WriteJSON(req)
	s.writeMu.Unlock()
	if err != nil {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, fmt.Errorf("write cdp %s: %w", method, err)
	}

	select {
	case resp := <-ch:
		return resp.Result, resp.Err
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, ctx.Err()
	case <-s.done:
		return nil, errors.New("cdp connection closed")
	}
}

func (s *tabSession) Navigate(ctx context.Context, targetURL string) error {
	raw, err := s.call(ctx, "Page.navigate", map[string]any{"url": targetURL})
	if err != nil {
		return err
	}
	var res struct {
		ErrorText string `json:"errorText"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &res) == nil && res.ErrorText != "" {
		return fmt.Errorf("page navigation failed: %s", res.ErrorText)
	}
	s.mu.Lock()
	s.touchNetworkLocked()
	s.mu.Unlock()
	return nil
}

func (s *tabSession) WaitNetworkQuiet(ctx context.Context, quietFor, maxWait time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if quietFor < 0 {
		quietFor = defaultNetworkQuietFor
	}
	if maxWait <= 0 {
		maxWait = defaultNetworkMaxWait
	}

	start := time.Now()
	deadline := start.Add(maxWait)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := time.Now()
		if !now.Before(deadline) {
			return nil
		}

		s.mu.Lock()
		inFlightCount := len(s.inflight)
		lastAct := s.lastActivity
		notify := s.netNotify
		s.mu.Unlock()

		baseline := start
		if lastAct.After(baseline) {
			baseline = lastAct
		}

		if inFlightCount == 0 {
			quietAt := baseline.Add(quietFor)
			if !now.Before(quietAt) {
				return nil
			}
			waitFor := quietAt.Sub(now)
			if untilDeadline := deadline.Sub(now); waitFor > untilDeadline {
				waitFor = untilDeadline
			}
			timer := time.NewTimer(waitFor)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-s.done:
				timer.Stop()
				return errors.New("cdp connection closed")
			case <-timer.C:
				// Re-check loop condition in case network went active concurrently.
			case <-notify:
				timer.Stop()
			}
			continue
		}

		timer := time.NewTimer(deadline.Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-s.done:
			timer.Stop()
			return errors.New("cdp connection closed")
		case <-timer.C:
			return nil
		case <-notify:
			timer.Stop()
		}
	}
}

func (s *tabSession) ScrollWheel(ctx context.Context, deltaY float64) error {
	_, err := s.call(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type":   "mouseWheel",
		"x":      720,
		"y":      480,
		"deltaX": 0,
		"deltaY": deltaY,
	})
	return err
}

func (s *tabSession) evalRaw(ctx context.Context, js string) (json.RawMessage, error) {
	raw, err := s.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    js,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return nil, err
	}

	var resp struct {
		Result struct {
			Type  string          `json:"type"`
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode Runtime.evaluate response: %w", err)
	}
	if resp.ExceptionDetails != nil {
		msg := strings.TrimSpace(resp.ExceptionDetails.Text)
		if msg == "" {
			msg = "javascript exception"
		}
		return nil, errors.New(msg)
	}
	return resp.Result.Value, nil
}

func (s *tabSession) EvalString(ctx context.Context, js string) (string, error) {
	val, err := s.evalRaw(ctx, js)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(string(val))
	if trimmed == "" || trimmed == "null" {
		return "", nil
	}
	var str string
	if json.Unmarshal(val, &str) == nil {
		return str, nil
	}
	return trimmed, nil
}

func (s *tabSession) CurrentPageInfo(ctx context.Context) (PageInfo, error) {
	const js = `(() => ({url: location.href || "", title: document.title || "", body: (document.body?.innerText || "").slice(0, 1200)}))()`
	val, err := s.evalRaw(ctx, js)
	if err != nil {
		return PageInfo{}, err
	}
	val = unwrapJSONString(val)
	var info PageInfo
	if len(val) > 0 {
		if err := json.Unmarshal(val, &info); err != nil {
			return PageInfo{}, fmt.Errorf("decode CurrentPageInfo: %w", err)
		}
	}
	return info, nil
}

func (s *tabSession) ExtractSSRBlobs(ctx context.Context) ([][]byte, error) {
	const js = `Array.from(document.querySelectorAll('script[type="application/json"][data-sjs]')).map(s => s.textContent || '')`
	val, err := s.evalRaw(ctx, js)
	if err != nil {
		return nil, err
	}
	val = unwrapJSONString(val)
	if len(val) == 0 || string(val) == "null" {
		return nil, nil
	}
	var items []string
	if err := json.Unmarshal(val, &items); err != nil {
		return nil, fmt.Errorf("decode ExtractSSRBlobs: %w", err)
	}
	out := make([][]byte, 0, len(items))
	for _, item := range items {
		if strings.TrimSpace(item) != "" {
			out = append(out, []byte(item))
		}
	}
	return out, nil
}

func (s *tabSession) CookiesForURL(ctx context.Context, targetURL string) (string, error) {
	params := map[string]any{}
	if strings.TrimSpace(targetURL) != "" {
		params["urls"] = []string{targetURL}
	}
	raw, err := s.call(ctx, "Network.getCookies", params)
	if err != nil {
		return "", err
	}
	var res struct {
		Cookies []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("decode Network.getCookies: %w", err)
	}
	parts := make([]string, 0, len(res.Cookies))
	for _, ck := range res.Cookies {
		if ck.Name != "" {
			parts = append(parts, ck.Name+"="+ck.Value)
		}
	}
	return strings.Join(parts, "; "), nil
}

func (s *tabSession) CapturedResponses(ctx context.Context) ([]CapturedResponse, error) {
	s.mu.Lock()
	metas := make([]matchedMeta, len(s.matched))
	copy(metas, s.matched)
	s.mu.Unlock()

	out := make([]CapturedResponse, 0, len(metas))
	for _, m := range metas {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		isStatusSignal := m.Status == http.StatusUnauthorized ||
			m.Status == http.StatusForbidden ||
			m.Status == http.StatusTooManyRequests

		raw, err := s.call(ctx, "Network.getResponseBody", map[string]any{
			"requestId": m.RequestID,
		})
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			var rpcErr *cdpError
			if errors.As(err, &rpcErr) {
				if isStatusSignal {
					out = append(out, CapturedResponse{
						RequestID: m.RequestID,
						URL:       m.URL,
						Status:    m.Status,
						MIMEType:  m.MIMEType,
					})
				}
				continue
			}
			if isStatusSignal {
				out = append(out, CapturedResponse{
					RequestID: m.RequestID,
					URL:       m.URL,
					Status:    m.Status,
					MIMEType:  m.MIMEType,
				})
				continue
			}
			return out, err
		}

		var bodyRes struct {
			Body          string `json:"body"`
			Base64Encoded bool   `json:"base64Encoded"`
		}
		if err := json.Unmarshal(raw, &bodyRes); err != nil {
			if isStatusSignal {
				out = append(out, CapturedResponse{
					RequestID: m.RequestID,
					URL:       m.URL,
					Status:    m.Status,
					MIMEType:  m.MIMEType,
				})
			}
			continue
		}

		var data []byte
		if bodyRes.Base64Encoded {
			decoded, err := base64.StdEncoding.DecodeString(bodyRes.Body)
			if err != nil {
				if isStatusSignal {
					out = append(out, CapturedResponse{
						RequestID: m.RequestID,
						URL:       m.URL,
						Status:    m.Status,
						MIMEType:  m.MIMEType,
					})
				}
				continue
			}
			data = decoded
		} else {
			data = []byte(bodyRes.Body)
		}

		if len(data) > maxResponseBodyBytes {
			data = data[:maxResponseBodyBytes]
		}

		out = append(out, CapturedResponse{
			RequestID: m.RequestID,
			URL:       m.URL,
			Status:    m.Status,
			MIMEType:  m.MIMEType,
			Body:      data,
		})
	}
	return out, nil
}

func (s *tabSession) closeWSOnly() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()

		s.writeMu.Lock()
		_ = s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		s.writeMu.Unlock()
		_ = s.conn.Close()
		<-s.done
	})
}

func (s *tabSession) Close(ctx context.Context) error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()

		s.writeMu.Lock()
		_ = s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		s.writeMu.Unlock()
		_ = s.conn.Close()
		<-s.done

		if s.ownsTarget && s.targetID != "" && s.client != nil {
			s.client.markCaptureTab(s.targetID, false)
			closeCtx := ctx
			if closeCtx == nil || closeCtx.Err() != nil {
				var cancel context.CancelFunc
				closeCtx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
			}
			closeErr = s.client.closeTab(closeCtx, s.targetID)
		}
	})
	return closeErr
}

func unwrapJSONString(raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, `"`) {
		var inner string
		if json.Unmarshal(raw, &inner) == nil {
			return json.RawMessage(inner)
		}
	}
	return json.RawMessage(trimmed)
}
