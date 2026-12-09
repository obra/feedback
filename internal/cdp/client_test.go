package cdp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type recordedRPC struct {
	ID     int64          `json:"id"`
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
}

type mockCDPServer struct {
	t          *testing.T
	httpSrv    *httptest.Server
	upgrader   websocket.Upgrader
	requirePut bool
	closePut   bool

	mu             sync.Mutex
	targets        []map[string]any
	newTabCalls    int
	newTabMethods  []string
	closeCalls     []string
	activateCalls  []string
	rpcs           []recordedRPC
	rpcTargets     map[string][]string
	activeConn     *websocket.Conn
	writeMu        sync.Mutex
	bodies         map[string]mockBody
	cookies        []map[string]string
	navErrorText   string
	evalHandler    func(expr string) (any, map[string]any)
	failActivateWS bool
}

type mockBody struct {
	body          string
	base64Encoded bool
	rpcError      string
}

func newMockCDPServer(t *testing.T) *mockCDPServer {
	t.Helper()
	m := &mockCDPServer{
		t:          t,
		upgrader:   websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }},
		bodies:     make(map[string]mockBody),
		rpcTargets: make(map[string][]string),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		wsURL := "ws" + strings.TrimPrefix(m.httpSrv.URL, "http") + "/devtools/browser/1"
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Browser":              "Chrome/132.0.0.0",
			"webSocketDebuggerUrl": wsURL,
		})
	})

	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		list := make([]map[string]any, len(m.targets))
		copy(list, m.targets)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(list)
	})

	mux.HandleFunc("/json/new", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.newTabMethods = append(m.newTabMethods, r.Method)
		reqPut := m.requirePut
		m.mu.Unlock()

		if reqPut && r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !reqPut && r.Method == http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		m.mu.Lock()
		m.newTabCalls++
		id := "tab-" + string(rune('0'+m.newTabCalls))
		wsURL := "ws" + strings.TrimPrefix(m.httpSrv.URL, "http") + "/devtools/page/" + id
		target := map[string]any{
			"id":                   id,
			"type":                 "page",
			"url":                  r.URL.RawQuery,
			"webSocketDebuggerUrl": wsURL,
		}
		m.targets = append(m.targets, target)
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(target)
	})

	mux.HandleFunc("/json/close/", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		usePut := m.closePut
		m.mu.Unlock()
		if usePut && r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/json/close/")
		m.mu.Lock()
		m.closeCalls = append(m.closeCalls, id)
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Target is closing"))
	})

	mux.HandleFunc("/json/activate/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/json/activate/")
		m.mu.Lock()
		m.activateCalls = append(m.activateCalls, id)
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Target activated"))
	})

	mux.HandleFunc("/devtools/page/", func(w http.ResponseWriter, r *http.Request) {
		targetID := strings.TrimPrefix(r.URL.Path, "/devtools/page/")
		conn, err := m.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		m.mu.Lock()
		m.activeConn = conn
		m.mu.Unlock()
		defer conn.Close()

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req recordedRPC
			if err := json.Unmarshal(raw, &req); err != nil {
				return
			}
			m.mu.Lock()
			m.rpcs = append(m.rpcs, req)
			m.rpcTargets[targetID] = append(m.rpcTargets[targetID], req.Method)
			m.mu.Unlock()

			resp := m.handleRPC(req)
			m.writeMu.Lock()
			err = conn.WriteJSON(resp)
			m.writeMu.Unlock()
			if err != nil {
				return
			}
		}
	})

	m.httpSrv = httptest.NewServer(mux)
	t.Cleanup(m.httpSrv.Close)
	return m
}

func (m *mockCDPServer) sendEvent(method string, params map[string]any) {
	m.mu.Lock()
	conn := m.activeConn
	m.mu.Unlock()
	if conn == nil {
		m.t.Fatal("sendEvent called with no active websocket connection")
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	if err := conn.WriteJSON(map[string]any{
		"method": method,
		"params": params,
	}); err != nil {
		m.t.Fatalf("sendEvent %s: %v", method, err)
	}
}

func (m *mockCDPServer) handleRPC(req recordedRPC) map[string]any {
	m.mu.Lock()
	navErr := m.navErrorText
	evalFn := m.evalHandler
	bodies := m.bodies
	cookies := m.cookies
	failActivate := m.failActivateWS
	m.mu.Unlock()

	switch req.Method {
	case "Page.enable", "Network.enable", "Runtime.enable", "Input.dispatchMouseEvent":
		return map[string]any{"id": req.ID, "result": map[string]any{}}
	case "Target.activateTarget":
		if failActivate {
			return map[string]any{"id": req.ID, "error": map[string]any{"code": -32601, "message": "not supported"}}
		}
		return map[string]any{"id": req.ID, "result": map[string]any{}}
	case "Page.navigate":
		res := map[string]any{"frameId": "frame-1"}
		if navErr != "" {
			res["errorText"] = navErr
		}
		return map[string]any{"id": req.ID, "result": res}
	case "Network.getResponseBody":
		reqID, _ := req.Params["requestId"].(string)
		b, ok := bodies[reqID]
		if !ok {
			return map[string]any{
				"id":    req.ID,
				"error": map[string]any{"code": -32000, "message": "No resource with given identifier found"},
			}
		}
		if b.rpcError != "" {
			return map[string]any{
				"id":    req.ID,
				"error": map[string]any{"code": -32000, "message": b.rpcError},
			}
		}
		return map[string]any{
			"id": req.ID,
			"result": map[string]any{
				"body":          b.body,
				"base64Encoded": b.base64Encoded,
			},
		}
	case "Network.getCookies":
		return map[string]any{
			"id":     req.ID,
			"result": map[string]any{"cookies": cookies},
		}
	case "Runtime.evaluate":
		expr, _ := req.Params["expression"].(string)
		if evalFn != nil {
			val, exc := evalFn(expr)
			if exc != nil {
				return map[string]any{
					"id":     req.ID,
					"result": map[string]any{"exceptionDetails": exc},
				}
			}
			return map[string]any{
				"id":     req.ID,
				"result": map[string]any{"result": map[string]any{"type": "object", "value": val}},
			}
		}
		return map[string]any{
			"id":     req.ID,
			"result": map[string]any{"result": map[string]any{"type": "string", "value": "ok"}},
		}
	default:
		return map[string]any{"id": req.ID, "result": map[string]any{}}
	}
}

func TestClientHealthCheck(t *testing.T) {
	ctx := context.Background()

	t.Run("healthy", func(t *testing.T) {
		m := newMockCDPServer(t)
		client := NewClient(m.httpSrv.URL)
		if err := client.HealthCheck(ctx); err != nil {
			t.Fatalf("HealthCheck() unexpected error: %v", err)
		}
	})

	t.Run("missing websocket debugger url", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"Browser": "Chrome"})
		}))
		defer srv.Close()

		client := NewClient(srv.URL)
		if err := client.HealthCheck(ctx); err == nil {
			t.Fatal("expected error when webSocketDebuggerUrl is empty")
		}
	})

	t.Run("non-200 status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "down", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		client := NewClient(srv.URL)
		if err := client.HealthCheck(ctx); err == nil {
			t.Fatal("expected error on HTTP 503")
		}
	})

	t.Run("respects 2s timeout or context cancel", func(t *testing.T) {
		var sawRequest atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawRequest.Store(true)
			<-r.Context().Done()
		}))
		defer srv.Close()

		cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		client := NewClient(srv.URL)
		if err := client.HealthCheck(cctx); err == nil {
			t.Fatal("expected timeout error")
		}
		if !sawRequest.Load() {
			t.Fatal("expected request to hit server")
		}
	})
}

func TestOpenCaptureTabPutFallbackAndClose(t *testing.T) {
	ctx := context.Background()

	t.Run("PUT /json/new succeeds and Close calls /json/close", func(t *testing.T) {
		m := newMockCDPServer(t)
		m.requirePut = true

		client := NewClient(m.httpSrv.URL)
		var _ Browser = client // compile-time interface check

		tab, err := client.OpenCaptureTab(ctx, "x", nil)
		if err != nil {
			t.Fatalf("OpenCaptureTab() error: %v", err)
		}
		if err := tab.Close(ctx); err != nil {
			t.Fatalf("Close() error: %v", err)
		}
		// Idempotent second Close.
		if err := tab.Close(ctx); err != nil {
			t.Fatalf("second Close() error: %v", err)
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.newTabMethods) != 1 || m.newTabMethods[0] != http.MethodPut {
			t.Errorf("newTabMethods = %v, want [PUT]", m.newTabMethods)
		}
		if len(m.closeCalls) != 1 || m.closeCalls[0] != "tab-1" {
			t.Errorf("closeCalls = %v, want [tab-1]", m.closeCalls)
		}

		var enabled []string
		for _, rpc := range m.rpcs {
			enabled = append(enabled, rpc.Method)
		}
		wantDomains := []string{"Page.enable", "Network.enable", "Runtime.enable"}
		for _, d := range wantDomains {
			found := false
			for _, got := range enabled {
				if got == d {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("expected %s to be called, got %v", d, enabled)
			}
		}
	})

	t.Run("405 on PUT falls back to GET", func(t *testing.T) {
		m := newMockCDPServer(t)
		m.requirePut = false
		m.closePut = true

		client := NewClient(m.httpSrv.URL)
		tab, err := client.OpenCaptureTab(ctx, "threads", nil)
		if err != nil {
			t.Fatalf("OpenCaptureTab() error: %v", err)
		}
		if err := tab.Close(ctx); err != nil {
			t.Fatalf("Close() error: %v", err)
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.newTabMethods) != 2 || m.newTabMethods[0] != http.MethodPut || m.newTabMethods[1] != http.MethodGet {
			t.Errorf("newTabMethods = %v, want [PUT GET]", m.newTabMethods)
		}
		if len(m.closeCalls) != 1 || m.closeCalls[0] != "tab-1" {
			t.Errorf("closeCalls = %v, want [tab-1]", m.closeCalls)
		}
	})
}

func TestCapturedResponsesMatchingBase64EvictedAndCap(t *testing.T) {
	ctx := context.Background()
	m := newMockCDPServer(t)
	m.requirePut = true

	hugePayload := bytes.Repeat([]byte("A"), (4<<20)+1024)
	encodedB64 := base64.StdEncoding.EncodeToString([]byte(`{"from":"b64"}`))

	m.bodies["req-json"] = mockBody{body: `{"ok":true}`, base64Encoded: false}
	m.bodies["req-b64"] = mockBody{body: encodedB64, base64Encoded: true}
	m.bodies["req-huge"] = mockBody{body: string(hugePayload), base64Encoded: false}
	m.bodies["req-evicted"] = mockBody{rpcError: "No resource with given identifier found"}
	// req-429 intentionally omitted from m.bodies so getResponseBody returns missing error.

	client := NewClient(m.httpSrv.URL)
	tab, err := client.OpenCaptureTab(ctx, "x", func(u, mime string, status int) bool {
		return status == 200 && strings.Contains(mime, "json") && strings.Contains(u, "/api/")
	})
	if err != nil {
		t.Fatalf("OpenCaptureTab() error: %v", err)
	}
	defer func() { _ = tab.Close(ctx) }()

	// Emit events on WebSocket.
	m.sendEvent("Network.responseReceived", map[string]any{
		"requestId": "req-ignored",
		"response": map[string]any{
			"url":      "https://x.com/img.png",
			"status":   200,
			"mimeType": "image/png",
		},
	})
	m.sendEvent("Network.responseReceived", map[string]any{
		"requestId": "req-json",
		"response": map[string]any{
			"url":      "https://x.com/api/home",
			"status":   200,
			"mimeType": "application/json",
		},
	})
	m.sendEvent("Network.responseReceived", map[string]any{
		"requestId": "req-b64",
		"response": map[string]any{
			"url":      "https://x.com/api/b64",
			"status":   200,
			"mimeType": "application/json; charset=utf-8",
		},
	})
	m.sendEvent("Network.responseReceived", map[string]any{
		"requestId": "req-huge",
		"response": map[string]any{
			"url":      "https://x.com/api/huge",
			"status":   200,
			"mimeType": "application/json",
		},
	})
	m.sendEvent("Network.responseReceived", map[string]any{
		"requestId": "req-evicted",
		"response": map[string]any{
			"url":      "https://x.com/api/evicted",
			"status":   200,
			"mimeType": "application/json",
		},
	})
	m.sendEvent("Network.responseReceived", map[string]any{
		"requestId": "req-429",
		"response": map[string]any{
			"url":      "https://x.com/other",
			"status":   429,
			"mimeType": "text/html",
		},
	})
	m.sendEvent("Network.responseReceived", map[string]any{
		"requestId": "req-401",
		"response": map[string]any{
			"url":      "https://x.com/api/auth",
			"status":   401,
			"mimeType": "text/plain",
		},
	})

	// Wait briefly until readLoop processes async events by performing a round-trip RPC.
	if _, err := tab.CookiesForURL(ctx, "https://x.com"); err != nil {
		t.Fatalf("sync RPC error: %v", err)
	}

	got, err := tab.CapturedResponses(ctx)
	if err != nil {
		t.Fatalf("CapturedResponses() error: %v", err)
	}

	byID := make(map[string]CapturedResponse, len(got))
	for _, r := range got {
		byID[r.RequestID] = r
	}

	if _, ok := byID["req-ignored"]; ok {
		t.Errorf("unmatched image/png response should not have been captured")
	}
	if _, ok := byID["req-evicted"]; ok {
		t.Errorf("evicted 200 response should be omitted gracefully")
	}
	if r, ok := byID["req-json"]; !ok || string(r.Body) != `{"ok":true}` || r.Status != 200 {
		t.Errorf("req-json mismatch: %+v", r)
	}
	if r, ok := byID["req-b64"]; !ok || string(r.Body) != `{"from":"b64"}` {
		t.Errorf("req-b64 mismatch: %+v (body=%q)", r, string(r.Body))
	}
	if r, ok := byID["req-huge"]; !ok || len(r.Body) != 4<<20 {
		t.Errorf("req-huge expected length 4MiB (%d), got %d (ok=%v)", 4<<20, len(r.Body), ok)
	}
	if r, ok := byID["req-429"]; !ok || r.Status != 429 {
		t.Errorf("expected 429 status to be recorded even without matcher or body: %+v (ok=%v)", r, ok)
	}
	if r, ok := byID["req-401"]; !ok || r.Status != 401 {
		t.Errorf("expected 401 status to be recorded even without body: %+v (ok=%v)", r, ok)
	}
}

func TestWaitNetworkQuiet(t *testing.T) {
	ctx := context.Background()

	t.Run("waits for in-flight finish plus quietFor", func(t *testing.T) {
		m := newMockCDPServer(t)
		m.requirePut = true
		client := NewClient(m.httpSrv.URL)
		tab, err := client.OpenCaptureTab(ctx, "x", nil)
		if err != nil {
			t.Fatalf("OpenCaptureTab() error: %v", err)
		}
		defer func() { _ = tab.Close(ctx) }()

		m.sendEvent("Network.requestWillBeSent", map[string]any{"requestId": "r1"})
		_, _ = tab.CookiesForURL(ctx, "https://x.com")

		go func() {
			time.Sleep(25 * time.Millisecond)
			m.sendEvent("Network.loadingFinished", map[string]any{"requestId": "r1"})
		}()

		start := time.Now()
		if err := tab.WaitNetworkQuiet(ctx, 15*time.Millisecond, 500*time.Millisecond); err != nil {
			t.Fatalf("WaitNetworkQuiet() error: %v", err)
		}
		elapsed := time.Since(start)
		if elapsed < 35*time.Millisecond {
			t.Errorf("WaitNetworkQuiet returned too early (%v), expected >= 35ms", elapsed)
		}
	})

	t.Run("bounds by maxWait when request never finishes", func(t *testing.T) {
		m := newMockCDPServer(t)
		m.requirePut = true
		client := NewClient(m.httpSrv.URL)
		tab, err := client.OpenCaptureTab(ctx, "x", nil)
		if err != nil {
			t.Fatalf("OpenCaptureTab() error: %v", err)
		}
		defer func() { _ = tab.Close(ctx) }()

		m.sendEvent("Network.requestWillBeSent", map[string]any{"requestId": "stuck"})
		_, _ = tab.CookiesForURL(ctx, "https://x.com")

		start := time.Now()
		if err := tab.WaitNetworkQuiet(ctx, 10*time.Millisecond, 40*time.Millisecond); err != nil {
			t.Fatalf("WaitNetworkQuiet() error on maxWait: %v", err)
		}
		if time.Since(start) < 35*time.Millisecond {
			t.Errorf("expected WaitNetworkQuiet to wait until maxWait")
		}
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		m := newMockCDPServer(t)
		m.requirePut = true
		client := NewClient(m.httpSrv.URL)
		tab, err := client.OpenCaptureTab(ctx, "x", nil)
		if err != nil {
			t.Fatalf("OpenCaptureTab() error: %v", err)
		}
		defer func() { _ = tab.Close(ctx) }()

		m.sendEvent("Network.requestWillBeSent", map[string]any{"requestId": "stuck"})
		_, _ = tab.CookiesForURL(ctx, "https://x.com")

		cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		err = tab.WaitNetworkQuiet(cctx, 10*time.Millisecond, 5*time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("WaitNetworkQuiet() err = %v, want DeadlineExceeded", err)
		}
	})
}

func TestNavigateScrollEvalPageInfoSSRAndCookies(t *testing.T) {
	ctx := context.Background()
	m := newMockCDPServer(t)
	m.requirePut = true
	m.cookies = []map[string]string{
		{"name": "auth_token", "value": "abc"},
		{"name": "ct0", "value": "xyz"},
	}
	m.evalHandler = func(expr string) (any, map[string]any) {
		switch {
		case strings.Contains(expr, "document.title") && strings.Contains(expr, "location.href"):
			return map[string]any{
				"url":   "https://x.com/home",
				"title": "Home / X",
				"body":  "Following For you",
			}, nil
		case strings.Contains(expr, "data-sjs"):
			return []string{`{"post":1}`, `{"post":2}`}, nil
		case expr == "throwNow()":
			return nil, map[string]any{"text": "Uncaught ReferenceError"}
		default:
			return "evaluated", nil
		}
	}

	client := NewClient(m.httpSrv.URL)
	tab, err := client.OpenCaptureTab(ctx, "x", nil)
	if err != nil {
		t.Fatalf("OpenCaptureTab() error: %v", err)
	}
	defer func() { _ = tab.Close(ctx) }()

	if err := tab.Navigate(ctx, "https://x.com/home"); err != nil {
		t.Fatalf("Navigate() error: %v", err)
	}

	m.mu.Lock()
	m.navErrorText = "net::ERR_NAME_NOT_RESOLVED"
	m.mu.Unlock()
	if err := tab.Navigate(ctx, "https://invalid.example"); err == nil || !strings.Contains(err.Error(), "ERR_NAME_NOT_RESOLVED") {
		t.Errorf("expected net::ERR_NAME_NOT_RESOLVED error, got %v", err)
	}

	if err := tab.ScrollWheel(ctx, 640); err != nil {
		t.Fatalf("ScrollWheel() error: %v", err)
	}

	info, err := tab.CurrentPageInfo(ctx)
	if err != nil {
		t.Fatalf("CurrentPageInfo() error: %v", err)
	}
	if info.URL != "https://x.com/home" || info.Title != "Home / X" || info.BodySnippet != "Following For you" {
		t.Errorf("CurrentPageInfo = %+v", info)
	}

	blobs, err := tab.ExtractSSRBlobs(ctx)
	if err != nil {
		t.Fatalf("ExtractSSRBlobs() error: %v", err)
	}
	if len(blobs) != 2 || string(blobs[0]) != `{"post":1}` || string(blobs[1]) != `{"post":2}` {
		t.Errorf("ExtractSSRBlobs = %q", blobs)
	}

	if _, err := tab.EvalString(ctx, "throwNow()"); err == nil {
		t.Error("expected JS exception error")
	}

	cookieHeader, err := tab.CookiesForURL(ctx, "https://x.com/home")
	if err != nil {
		t.Fatalf("CookiesForURL() error: %v", err)
	}
	if cookieHeader != "auth_token=abc; ct0=xyz" {
		t.Errorf("CookiesForURL = %q, want %q", cookieHeader, "auth_token=abc; ct0=xyz")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	var sawWheel bool
	for _, rpc := range m.rpcs {
		if rpc.Method == "Input.dispatchMouseEvent" {
			sawWheel = true
			if rpc.Params["type"] != "mouseWheel" || rpc.Params["deltaY"] != float64(640) || rpc.Params["x"] != float64(720) || rpc.Params["y"] != float64(480) {
				t.Errorf("unexpected mouseWheel params: %+v", rpc.Params)
			}
		}
	}
	if !sawWheel {
		t.Error("expected Input.dispatchMouseEvent RPC")
	}
}

func TestNavigateVisibleTab(t *testing.T) {
	ctx := context.Background()

	t.Run("picks existing normal page tab and skips service workers and capture tabs", func(t *testing.T) {
		m := newMockCDPServer(t)
		m.requirePut = true
		wsBase := "ws" + strings.TrimPrefix(m.httpSrv.URL, "http") + "/devtools/page/"
		m.targets = []map[string]any{
			{"id": "sw-1", "type": "service_worker", "url": "https://x.com/sw.js", "webSocketDebuggerUrl": wsBase + "sw-1"},
			{"id": "user-1", "type": "page", "url": "about:blank", "webSocketDebuggerUrl": wsBase + "user-1"},
		}

		client := NewClient(m.httpSrv.URL)
		if err := client.NavigateVisibleTab(ctx, "https://www.threads.com"); err != nil {
			t.Fatalf("NavigateVisibleTab() error: %v", err)
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.activateCalls) != 1 || m.activateCalls[0] != "user-1" {
			t.Errorf("activateCalls = %v, want [user-1]", m.activateCalls)
		}
		if len(m.closeCalls) != 0 {
			t.Errorf("visible tab should never be closed, got closeCalls=%v", m.closeCalls)
		}
		var navigatedTo string
		for _, rpc := range m.rpcs {
			if rpc.Method == "Page.navigate" {
				navigatedTo, _ = rpc.Params["url"].(string)
			}
		}
		if navigatedTo != "https://www.threads.com" {
			t.Errorf("navigatedTo = %q, want https://www.threads.com", navigatedTo)
		}
	})

	t.Run("creates new page tab if none eligible", func(t *testing.T) {
		m := newMockCDPServer(t)
		m.requirePut = true
		wsBase := "ws" + strings.TrimPrefix(m.httpSrv.URL, "http") + "/devtools/page/"
		m.targets = []map[string]any{
			{"id": "bg-1", "type": "background_page", "url": "chrome-extension://foo", "webSocketDebuggerUrl": wsBase + "bg-1"},
		}

		client := NewClient(m.httpSrv.URL)
		if err := client.NavigateVisibleTab(ctx, "https://www.linkedin.com"); err != nil {
			t.Fatalf("NavigateVisibleTab() error: %v", err)
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		if m.newTabCalls != 1 {
			t.Errorf("newTabCalls = %d, want 1", m.newTabCalls)
		}
		if len(m.closeCalls) != 0 {
			t.Errorf("visible tab should not be closed, got %v", m.closeCalls)
		}
	})

	t.Run("skips active capture tab", func(t *testing.T) {
		m := newMockCDPServer(t)
		m.requirePut = true

		client := NewClient(m.httpSrv.URL)
		capTab, err := client.OpenCaptureTab(ctx, "x", nil)
		if err != nil {
			t.Fatalf("OpenCaptureTab() error: %v", err)
		}
		defer func() { _ = capTab.Close(ctx) }()

		wsBase := "ws" + strings.TrimPrefix(m.httpSrv.URL, "http") + "/devtools/page/"
		m.mu.Lock()
		m.targets = append(m.targets, map[string]any{
			"id": "interactive-1", "type": "page", "url": "https://x.com", "webSocketDebuggerUrl": wsBase + "interactive-1",
		})
		m.mu.Unlock()

		if err := client.NavigateVisibleTab(ctx, "https://x.com/i/flow/login"); err != nil {
			t.Fatalf("NavigateVisibleTab() error: %v", err)
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.activateCalls) != 1 || m.activateCalls[0] != "interactive-1" {
			t.Errorf("activateCalls = %v, want [interactive-1] (should skip capture tab)", m.activateCalls)
		}
	})

	t.Run("opens new tab when only capture tab exists", func(t *testing.T) {
		m := newMockCDPServer(t)
		m.requirePut = true

		client := NewClient(m.httpSrv.URL)
		capTab, err := client.OpenCaptureTab(ctx, "x", nil)
		if err != nil {
			t.Fatalf("OpenCaptureTab() error: %v", err)
		}
		defer func() { _ = capTab.Close(ctx) }()

		// /json/list contains ONLY the open capture tab (tab-1).
		if err := client.NavigateVisibleTab(ctx, "https://www.threads.com"); err != nil {
			t.Fatalf("NavigateVisibleTab() error: %v", err)
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		if m.newTabCalls != 2 {
			t.Errorf("newTabCalls = %d, want 2 (must open new visible tab instead of reusing capture tab)", m.newTabCalls)
		}
		for _, method := range m.rpcTargets["tab-1"] {
			if method == "Page.navigate" {
				t.Errorf("NavigateVisibleTab hijacked capture tab tab-1 with Page.navigate")
			}
		}
		var navigatedOnNew bool
		for _, method := range m.rpcTargets["tab-2"] {
			if method == "Page.navigate" {
				navigatedOnNew = true
			}
		}
		if !navigatedOnNew {
			t.Errorf("expected Page.navigate on newly opened tab-2, got rpcTargets[tab-2]=%v", m.rpcTargets["tab-2"])
		}
	})
}

func TestConcurrentPingDuringRPCWrites(t *testing.T) {
	ctx := context.Background()
	m := newMockCDPServer(t)
	m.requirePut = true

	client := NewClient(m.httpSrv.URL)
	tab, err := client.OpenCaptureTab(ctx, "x", nil)
	if err != nil {
		t.Fatalf("OpenCaptureTab() error: %v", err)
	}
	defer func() { _ = tab.Close(ctx) }()

	var pongCount atomic.Int32
	m.mu.Lock()
	conn := m.activeConn
	m.mu.Unlock()
	conn.SetPongHandler(func(appData string) error {
		pongCount.Add(1)
		return nil
	})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			m.writeMu.Lock()
			_ = conn.WriteControl(websocket.PingMessage, []byte("hb"), time.Now().Add(time.Second))
			m.writeMu.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if _, err := tab.EvalString(ctx, "1+1"); err != nil {
				t.Errorf("EvalString failed during ping: %v", err)
				return
			}
		}
	}()
	wg.Wait()

	if pongCount.Load() == 0 {
		t.Errorf("expected Pong responses to server Ping frames")
	}

	// Verify 16 MiB WebSocket read limit rejects oversized frames instead of buffering unbounded payloads.
	oversized := make([]byte, (16<<20)+1024)
	oversized[0] = '{'
	oversized[len(oversized)-1] = '}'
	m.writeMu.Lock()
	_ = conn.WriteMessage(websocket.TextMessage, oversized)
	m.writeMu.Unlock()

	ts := tab.(*tabSession)
	select {
	case <-ts.done:
	case <-time.After(time.Second):
		t.Fatal("expected WebSocket readLoop to close on >16 MiB frame")
	}
}
