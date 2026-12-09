package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/obra/feedback/internal/auth"
	"github.com/obra/feedback/internal/config"
	"github.com/obra/feedback/internal/db"
	"github.com/obra/feedback/internal/version"
)

func TestCLIVersionAndHelp(t *testing.T) {
	for _, args := range [][]string{{"version"}, {"--version"}, {"-v"}} {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("run(%v) code = %d, stderr=%s", args, code, stderr.String())
		}
		want := "feedback " + version.String() + "\n"
		if stdout.String() != want {
			t.Fatalf("run(%v) stdout = %q, want %q", args, stdout.String(), want)
		}
	}

	// Trailing arg on version fails with exit 2.
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"version", "extra"}, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Fatalf("run(version extra) code = %d, want 2", code)
	}

	// Help variants succeed with zero emdashes.
	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}} {
		stdout.Reset()
		stderr.Reset()
		code := run(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("run(%v) code = %d, stderr=%s", args, code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "serve") || !strings.Contains(out, "reset-password") || strings.Contains(out, "—") {
			t.Fatalf("unexpected help output:\n%s", out)
		}
	}

	// Unknown command exits 2.
	stdout.Reset()
	stderr.Reset()
	if code := run(context.Background(), []string{"bogus"}, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Fatalf("run(bogus) code = %d, want 2", code)
	}
}

func TestCLIResetPasswordStdin(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "feedback.db")
	t.Setenv("FEEDBACK_DB_PATH", dbPath)
	t.Setenv("FEEDBACK_MEDIA_DIR", filepath.Join(tmp, "media"))

	// Seed DB and issue a pre-reset session cookie.
	store, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	mgr, err := auth.NewManager(store, config.Config{DBPath: dbPath})
	if err != nil {
		t.Fatalf("auth.NewManager: %v", err)
	}
	if err := mgr.SetupPassword(context.Background(), "old-secret-password"); err != nil {
		t.Fatalf("SetupPassword: %v", err)
	}
	rec := httptest.NewRecorder()
	if err := mgr.IssueSessionCookie(rec, httptest.NewRequest(http.MethodPost, "http://localhost:8090/login", nil)); err != nil {
		t.Fatalf("IssueSessionCookie: %v", err)
	}
	oldCookie := rec.Result().Cookies()[0]
	_ = store.Close()

	// Too-short password fails.
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"reset-password", "--password-stdin"}, strings.NewReader("short\n"), &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit for short password")
	}

	// Unknown flag exits 2.
	stdout.Reset()
	stderr.Reset()
	if code := run(context.Background(), []string{"reset-password", "--unknown"}, strings.NewReader("valid-pass-123\n"), &stdout, &stderr); code != 2 {
		t.Fatalf("unknown flag exit = %d, want 2", code)
	}

	// Valid password updates DB, invalidates old sessions, and leaks zero password bytes.
	const newPW = "new-strong-password-456"
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"reset-password", "--password-stdin"}, strings.NewReader(newPW+"\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("reset-password failed: code=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), newPW) || strings.Contains(stderr.String(), newPW) {
		t.Fatalf("password leaked to output!")
	}

	store2, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer store2.Close()
	mgr2, err := auth.NewManager(store2, config.Config{DBPath: dbPath})
	if err != nil {
		t.Fatalf("auth.NewManager 2: %v", err)
	}
	if ok, err := mgr2.VerifyPassword(context.Background(), newPW); err != nil || !ok {
		t.Fatalf("VerifyPassword new = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, _ := mgr2.VerifyPassword(context.Background(), "old-secret-password"); ok {
		t.Fatalf("old password should not verify")
	}
	req := httptest.NewRequest(http.MethodGet, "http://localhost:8090/", nil)
	req.AddCookie(oldCookie)
	if mgr2.IsAuthenticated(req) {
		t.Fatalf("old session cookie remained valid after reset-password")
	}
}

func TestCLIServeGracefulShutdown(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("FEEDBACK_ADDR", "127.0.0.1:0")
	t.Setenv("FEEDBACK_DB_PATH", filepath.Join(tmp, "feedback.db"))
	t.Setenv("FEEDBACK_MEDIA_DIR", filepath.Join(tmp, "media"))
	t.Setenv("FEEDBACK_NO_SUPERVISOR", "true")

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"serve"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("serve exit code = %d, stderr = %s", code, stderr.String())
	}
}

func TestCLIServeBaseContextClosesActiveWebSocketOnShutdown(t *testing.T) {
	upgrader := websocket.Upgrader{
		Subprotocols: []string{"binary"},
		CheckOrigin:  func(r *http.Request) bool { return true },
	}
	var upstreamClosed atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/websockify" {
			http.NotFound(w, r)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() {
			upstreamClosed.Store(true)
			_ = conn.Close()
		}()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	tmp := t.TempDir()
	t.Setenv("FEEDBACK_ADDR", addr)
	t.Setenv("FEEDBACK_DB_PATH", filepath.Join(tmp, "feedback.db"))
	t.Setenv("FEEDBACK_MEDIA_DIR", filepath.Join(tmp, "media"))
	t.Setenv("FEEDBACK_NO_SUPERVISOR", "true")
	t.Setenv("FEEDBACK_AUTH_DISABLED", "true")
	t.Setenv("FEEDBACK_VNC_UPSTREAM", upstream.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan int, 1)
	var stdout, stderr bytes.Buffer
	go func() {
		doneCh <- run(ctx, []string{"serve"}, strings.NewReader(""), &stdout, &stderr)
	}()

	var wsConn *websocket.Conn
	dialer := websocket.Dialer{Subprotocols: []string{"binary"}}
	headers := http.Header{"Origin": []string{"http://" + addr}}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c, resp, err := dialer.Dial("ws://"+addr+"/vnc/websockify", headers)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			wsConn = c
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if wsConn == nil {
		cancel()
		<-doneCh
		t.Fatalf("failed to connect websocket to %s", addr)
	}
	defer func() { _ = wsConn.Close() }()

	cancel()
	_ = wsConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	_, _, readErr := wsConn.ReadMessage()
	if readErr == nil {
		t.Fatalf("expected active VNC websocket to close promptly when serve context cancelled")
	}
	if netErr, ok := readErr.(net.Error); ok && netErr.Timeout() {
		t.Fatalf("timed out waiting for active VNC websocket close on serve context cancellation (missing BaseContext)")
	}
	<-doneCh
}
