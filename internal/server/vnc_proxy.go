package server

import (
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

func newVNCHTTPProxy(upstreamRaw string) (*httputil.ReverseProxy, error) {
	u, err := url.Parse(strings.TrimSpace(upstreamRaw))
	if err != nil || u.Host == "" {
		return nil, errors.New("invalid VNCUpstream URL")
	}
	basePath := strings.TrimRight(u.Path, "/")
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u)
			stripped := strings.TrimPrefix(pr.In.URL.Path, "/vnc")
			if stripped == "" {
				stripped = "/"
			}
			if !strings.HasPrefix(stripped, "/") {
				stripped = "/" + stripped
			}
			pr.Out.URL.Path = basePath + stripped
			pr.Out.URL.RawPath = ""
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeJSONError(w, http.StatusBadGateway, "vnc upstream unavailable")
		},
	}
	return proxy, nil
}

func (s *Server) handleVNCProxy(w http.ResponseWriter, r *http.Request) {
	if (r.URL.Path == "/vnc" || r.URL.Path == "/vnc/") && !websocket.IsWebSocketUpgrade(r) {
		target := "/vnc/vnc.html"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}

	if websocket.IsWebSocketUpgrade(r) {
		s.handleVNCWebSocket(w, r)
		return
	}

	if s.vncProxy == nil {
		writeJSONError(w, http.StatusBadGateway, "vnc proxy not configured")
		return
	}
	s.vncProxy.ServeHTTP(w, r)
}

func (s *Server) handleVNCWebSocket(w http.ResponseWriter, r *http.Request) {
	if !s.sameOriginRequest(r) {
		writeJSONError(w, http.StatusForbidden, "forbidden websocket origin")
		return
	}

	upstreamWSURL, err := buildVNCWebSocketURL(s.cfg.VNCUpstream, r.URL)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "invalid vnc upstream")
		return
	}

	reqSubprotos := websocket.Subprotocols(r)
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		Subprotocols:     reqSubprotos,
	}
	upstreamConn, resp, err := dialer.DialContext(r.Context(), upstreamWSURL, nil)
	if resp != nil && resp.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "vnc websocket upstream unavailable")
		return
	}

	var negotiated []string
	if proto := upstreamConn.Subprotocol(); proto != "" {
		negotiated = []string{proto}
	}
	upgrader := websocket.Upgrader{
		HandshakeTimeout: 10 * time.Second,
		Subprotocols:     negotiated,
		// SameOriginWebSocket was enforced explicitly above so PublicURL behind proxies works cleanly.
		CheckOrigin: func(*http.Request) bool { return true },
	}
	// Mark VNC active before flushing HTTP 101 so capture pauses before the client sees the upgraded socket.
	if s.scheduler != nil {
		s.scheduler.VNCConnected()
		defer s.scheduler.VNCDisconnected()
	}

	clientConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		_ = upstreamConn.Close()
		return
	}

	clientSafe := newSafeWS(clientConn)
	upstreamSafe := newSafeWS(upstreamConn)
	setupWSPingPong(clientSafe, upstreamSafe)
	setupWSPingPong(upstreamSafe, clientSafe)

	done := make(chan struct{})
	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			close(done)
			_ = clientConn.Close()
			_ = upstreamConn.Close()
		})
	}

	var wg sync.WaitGroup
	wg.Add(3)

	go func() {
		defer wg.Done()
		defer closeBoth()
		pumpWS(upstreamSafe, clientSafe)
	}()

	go func() {
		defer wg.Done()
		defer closeBoth()
		pumpWS(clientSafe, upstreamSafe)
	}()

	go func() {
		defer wg.Done()
		select {
		case <-r.Context().Done():
			closeBoth()
		case <-done:
		}
	}()

	wg.Wait()
}

func buildVNCWebSocketURL(upstreamRaw string, reqURL *url.URL) (string, error) {
	u, err := url.Parse(strings.TrimSpace(upstreamRaw))
	if err != nil || u.Host == "" {
		return "", errors.New("invalid vnc upstream url")
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return "", errors.New("unsupported vnc upstream scheme")
	}

	stripped := strings.TrimPrefix(reqURL.Path, "/vnc")
	if stripped == "" {
		stripped = "/websockify"
	}
	if !strings.HasPrefix(stripped, "/") {
		stripped = "/" + stripped
	}
	u.Path = strings.TrimRight(u.Path, "/") + stripped
	u.RawQuery = reqURL.RawQuery
	u.Fragment = ""
	return u.String(), nil
}

type safeWS struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
}

func newSafeWS(conn *websocket.Conn) *safeWS {
	return &safeWS{conn: conn}
}

func (s *safeWS) writeMessage(messageType int, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.conn.WriteMessage(messageType, data)
}

func (s *safeWS) writeControl(messageType int, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.conn.WriteControl(messageType, data, time.Now().Add(time.Second))
}

func setupWSPingPong(src, dst *safeWS) {
	src.conn.SetPingHandler(func(appData string) error {
		err := dst.writeControl(websocket.PingMessage, []byte(appData))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})
	src.conn.SetPongHandler(func(appData string) error {
		err := dst.writeControl(websocket.PongMessage, []byte(appData))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})
}

func pumpWS(dst, src *safeWS) {
	for {
		mt, payload, err := src.conn.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) && isSendableCloseCode(ce.Code) {
				_ = dst.writeControl(websocket.CloseMessage, websocket.FormatCloseMessage(ce.Code, ce.Text))
			}
			return
		}
		if err := dst.writeMessage(mt, payload); err != nil {
			return
		}
	}
}

func isSendableCloseCode(code int) bool {
	return code >= 1000 && code != websocket.CloseNoStatusReceived && code != websocket.CloseAbnormalClosure && code != websocket.CloseTLSHandshake
}
