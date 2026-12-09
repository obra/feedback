package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/obra/feedback/internal/config"
)

type fakeProc struct {
	name       string
	ignoreTerm bool

	mu      sync.Mutex
	signals []os.Signal
	killed  bool
	exited  bool
	waitCh  chan error
}

func newFakeProc(name string, ignoreTerm bool) *fakeProc {
	return &fakeProc{
		name:       name,
		ignoreTerm: ignoreTerm,
		waitCh:     make(chan error, 1),
	}
}

func (p *fakeProc) Wait() error {
	return <-p.waitCh
}

func (p *fakeProc) Signal(sig os.Signal) error {
	p.mu.Lock()
	p.signals = append(p.signals, sig)
	ignore := p.ignoreTerm
	alreadyExited := p.exited
	if sig == syscall.SIGTERM && !ignore && !alreadyExited {
		p.exited = true
		p.waitCh <- nil
	}
	p.mu.Unlock()
	return nil
}

func (p *fakeProc) Kill() error {
	p.mu.Lock()
	p.killed = true
	if !p.exited {
		p.exited = true
		p.waitCh <- errors.New("killed")
	}
	p.mu.Unlock()
	return nil
}

func (p *fakeProc) crash(err error) {
	p.mu.Lock()
	if !p.exited {
		p.exited = true
		p.waitCh <- err
	}
	p.mu.Unlock()
}

type fakeHarness struct {
	mu          sync.Mutex
	started     []ProcessSpec
	procs       map[string][]*fakeProc
	ignoreTerm  map[string]bool
	onStartHook func(spec ProcessSpec)
}

func newFakeHarness() *fakeHarness {
	return &fakeHarness{
		procs:      make(map[string][]*fakeProc),
		ignoreTerm: make(map[string]bool),
	}
}

func (h *fakeHarness) start(spec ProcessSpec) (Process, error) {
	h.mu.Lock()
	if h.onStartHook != nil {
		h.onStartHook(spec)
	}
	h.started = append(h.started, spec)
	fp := newFakeProc(spec.Name, h.ignoreTerm[spec.Name])
	h.procs[spec.Name] = append(h.procs[spec.Name], fp)
	h.mu.Unlock()
	return fp, nil
}

func (h *fakeHarness) count(name string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.procs[name])
}

func (h *fakeHarness) startedNames() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, len(h.started))
	for i, s := range h.started {
		out[i] = s.Name
	}
	return out
}

func (h *fakeHarness) lastProc(name string) *fakeProc {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := h.procs[name]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

func waitForCond(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", msg)
}

func TestNoSupervisorDisabled(t *testing.T) {
	ctx := context.Background()
	h := newFakeHarness()
	var healthErr atomic.Bool

	cfg := config.Config{
		ChromeProfileDir: t.TempDir(),
		ChromeCDPURL:     "http://127.0.0.1:9222",
		NoSupervisor:     true,
	}
	sup := New(cfg, nil)
	sup.startProc = h.start
	sup.healthCheck = func(ctx context.Context) error {
		if healthErr.Load() {
			return errors.New("cdp down")
		}
		return nil
	}

	if got := sup.State(); got != "disabled" {
		t.Fatalf("initial State() = %q, want disabled", got)
	}
	if err := sup.Start(ctx); err != nil {
		t.Fatalf("Start() error: %v", err)
	}
	if got := sup.State(); got != "disabled" {
		t.Fatalf("after Start() State() = %q, want disabled", got)
	}
	if names := h.startedNames(); len(names) != 0 {
		t.Fatalf("expected zero started processes when disabled, got %v", names)
	}
	if !sup.ChromeOK(ctx) {
		t.Error("ChromeOK() = false, want true")
	}
	healthErr.Store(true)
	if sup.ChromeOK(ctx) {
		t.Error("ChromeOK() = true, want false when healthCheck fails")
	}
	if err := sup.Stop(ctx); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	if got := sup.State(); got != "disabled" {
		t.Fatalf("after Stop() State() = %q, want disabled", got)
	}
}

func TestBuildSpecsOrderArgsEnvAndChromeFallback(t *testing.T) {
	profileDir := filepath.Join(t.TempDir(), "chrome-profile")
	cfg := config.Config{
		ChromeProfileDir: profileDir,
		ChromeCDPURL:     "http://127.0.0.1:9222",
		VNCUpstream:      "http://127.0.0.1:6080",
	}

	t.Run("prefers google-chrome-stable", func(t *testing.T) {
		sup := New(cfg, nil)
		sup.lookPath = func(file string) (string, error) {
			if file == "google-chrome-stable" {
				return "/usr/bin/google-chrome-stable", nil
			}
			return "", errors.New("not found")
		}

		specs := sup.Specs()
		if len(specs) != 5 {
			t.Fatalf("len(Specs) = %d, want 5", len(specs))
		}

		gotOrder := []string{specs[0].Name, specs[1].Name, specs[2].Name, specs[3].Name, specs[4].Name}
		wantOrder := []string{"xvfb", "fluxbox", "x11vnc", "websockify", "chrome"}
		if !slices.Equal(gotOrder, wantOrder) {
			t.Fatalf("order = %v, want %v", gotOrder, wantOrder)
		}

		wantXvfb := []string{":99", "-screen", "0", "1440x960x24", "-ac", "+extension", "GLX", "+render", "-noreset"}
		if specs[0].Path != "Xvfb" || !slices.Equal(specs[0].Args, wantXvfb) {
			t.Errorf("xvfb spec = %+v", specs[0])
		}

		if specs[1].Path != "fluxbox" || !slices.Contains(specs[1].Env, "DISPLAY=:99") {
			t.Errorf("fluxbox spec = %+v", specs[1])
		}

		wantVNC := []string{"-display", ":99", "-rfbport", "5900", "-listen", "127.0.0.1", "-forever", "-shared", "-nopw"}
		if specs[2].Path != "x11vnc" || !slices.Equal(specs[2].Args, wantVNC) {
			t.Errorf("x11vnc spec = %+v", specs[2])
		}

		wantWS := []string{"--web", "/usr/share/novnc", "127.0.0.1:6080", "127.0.0.1:5900"}
		if specs[3].Path != "websockify" || !slices.Equal(specs[3].Args, wantWS) {
			t.Errorf("websockify spec = %+v", specs[3])
		}

		chrome := specs[4]
		if chrome.Path != "/usr/bin/google-chrome-stable" {
			t.Errorf("chrome path = %q, want /usr/bin/google-chrome-stable", chrome.Path)
		}
		if !slices.Contains(chrome.Env, "DISPLAY=:99") {
			t.Errorf("chrome env missing DISPLAY=:99: %v", chrome.Env)
		}

		requiredFlags := []string{
			"--user-data-dir=" + profileDir,
			"--remote-debugging-address=127.0.0.1",
			"--remote-debugging-port=9222",
			"--window-size=1440,960",
			"--window-position=0,0",
			"--no-first-run",
			"--no-default-browser-check",
			"--disable-dev-shm-usage",
			"--disable-background-timer-throttling",
			"--disable-renderer-backgrounding",
			"about:blank",
		}
		for _, f := range requiredFlags {
			if !slices.Contains(chrome.Args, f) {
				t.Errorf("chrome args missing %q: %v", f, chrome.Args)
			}
		}
		for _, forbidden := range []string{"--headless", "--headless=new", "--enable-automation"} {
			if slices.Contains(chrome.Args, forbidden) {
				t.Errorf("chrome args MUST NOT contain %q: %v", forbidden, chrome.Args)
			}
		}
	})

	t.Run("falls back to chromium when google-chrome-stable missing", func(t *testing.T) {
		sup := New(cfg, nil)
		sup.lookPath = func(file string) (string, error) {
			if file == "chromium" {
				return "/usr/bin/chromium", nil
			}
			return "", errors.New("not found")
		}
		specs := sup.Specs()
		if specs[4].Path != "/usr/bin/chromium" {
			t.Errorf("chrome fallback path = %q, want /usr/bin/chromium", specs[4].Path)
		}
	})
}

func TestStartCleansStaleSingletonLocksAndLaunchesInOrder(t *testing.T) {
	ctx := context.Background()
	profileDir := filepath.Join(t.TempDir(), "profile")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create stale Singleton* files including broken symlink (real Chrome creates SingletonLock as symlink).
	if err := os.Symlink("nonexistent-host-1234", filepath.Join(profileDir, "SingletonLock")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "SingletonCookie"), []byte("123"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "SingletonSocket"), []byte("456"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := newFakeHarness()
	var locksPresentOnChromeStart bool
	h.onStartHook = func(spec ProcessSpec) {
		if spec.Name == "chrome" {
			for _, name := range []string{"SingletonLock", "SingletonCookie", "SingletonSocket"} {
				if _, err := os.Lstat(filepath.Join(profileDir, name)); !errors.Is(err, os.ErrNotExist) {
					locksPresentOnChromeStart = true
				}
			}
		}
	}

	cfg := config.Config{
		ChromeProfileDir:   profileDir,
		ChromeCDPURL:       "http://127.0.0.1:9222",
		ChromeRecycleHours: 0,
	}
	sup := New(cfg, nil)
	sup.startProc = h.start
	sup.lookPath = func(s string) (string, error) { return s, nil }
	sup.startupDelay = time.Millisecond

	if err := sup.Start(ctx); err != nil {
		t.Fatalf("Start() error: %v", err)
	}
	defer func() { _ = sup.Stop(ctx) }()

	if locksPresentOnChromeStart {
		t.Error("expected stale Singleton* files/symlinks to be removed before Chrome launched")
	}
	if got := sup.State(); got != "running" {
		t.Errorf("State() = %q, want running", got)
	}
	wantOrder := []string{"xvfb", "fluxbox", "x11vnc", "websockify", "chrome"}
	if gotOrder := h.startedNames(); !slices.Equal(gotOrder, wantOrder) {
		t.Errorf("started order = %v, want %v", gotOrder, wantOrder)
	}

	if err := sup.Stop(ctx); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	if got := sup.State(); got != "stopped" {
		t.Errorf("State() after Stop = %q, want stopped", got)
	}
	// Idempotent Stop.
	if err := sup.Stop(ctx); err != nil {
		t.Fatalf("second Stop() error: %v", err)
	}
}

func TestCrashAutoRestartAndBoundedBackoff(t *testing.T) {
	wantBackoffs := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	for i, want := range wantBackoffs {
		if got := backoffDuration(i, time.Second, 30*time.Second); got != want {
			t.Errorf("backoffDuration(%d) = %v, want %v", i, got, want)
		}
	}

	ctx := context.Background()
	profileDir := filepath.Join(t.TempDir(), "profile")
	h := newFakeHarness()

	cfg := config.Config{
		ChromeProfileDir:   profileDir,
		ChromeCDPURL:       "http://127.0.0.1:9222",
		ChromeRecycleHours: 0,
	}
	sup := New(cfg, nil)
	sup.startProc = h.start
	sup.lookPath = func(s string) (string, error) { return s, nil }
	sup.startupDelay = time.Millisecond
	sup.backoffBase = 2 * time.Millisecond
	sup.backoffMax = 8 * time.Millisecond

	if err := sup.Start(ctx); err != nil {
		t.Fatalf("Start() error: %v", err)
	}
	defer func() { _ = sup.Stop(ctx) }()

	// Crash x11vnc twice and verify it restarts automatically.
	firstVNC := h.lastProc("x11vnc")
	firstVNC.crash(errors.New("exit status 1"))
	waitForCond(t, time.Second, func() bool { return h.count("x11vnc") >= 2 }, "x11vnc 1st restart")

	secondVNC := h.lastProc("x11vnc")
	secondVNC.crash(errors.New("exit status 1"))
	waitForCond(t, time.Second, func() bool { return h.count("x11vnc") >= 3 }, "x11vnc 2nd restart")

	// Crash chrome after planting a stale SingletonLock; verify lock is cleaned before restart.
	if err := os.WriteFile(filepath.Join(profileDir, "SingletonLock"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.lastProc("chrome").crash(errors.New("exit status 137"))
	waitForCond(t, time.Second, func() bool { return h.count("chrome") >= 2 }, "chrome restart after crash")
	if _, err := os.Lstat(filepath.Join(profileDir, "SingletonLock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected SingletonLock to be cleaned on chrome crash restart, got err=%v", err)
	}
}

func TestRecycleChromeBusyWaitCleanLocksAndSigkillFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("cancels cleanly while waiting on busyFn", func(t *testing.T) {
		h := newFakeHarness()
		cfg := config.Config{ChromeProfileDir: t.TempDir()}
		sup := New(cfg, func() bool { return true })
		sup.startProc = h.start
		sup.lookPath = func(s string) (string, error) { return s, nil }
		sup.startupDelay = time.Millisecond
		sup.busyPollInterval = 2 * time.Millisecond

		if err := sup.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sup.Stop(ctx) }()

		rctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		err := sup.RecycleChrome(rctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RecycleChrome() err = %v, want DeadlineExceeded", err)
		}
		if h.count("chrome") != 1 {
			t.Errorf("chrome count = %d, want 1 (should not recycle while busy)", h.count("chrome"))
		}
	})

	t.Run("stops chrome, cleans locks, waits, restarts chrome; escalates SIGKILL", func(t *testing.T) {
		profileDir := filepath.Join(t.TempDir(), "profile")
		if err := os.MkdirAll(profileDir, 0o755); err != nil {
			t.Fatal(err)
		}

		h := newFakeHarness()
		h.ignoreTerm["chrome"] = true // force SIGTERM grace expiration -> SIGKILL

		var busy atomic.Bool
		busy.Store(true)

		cfg := config.Config{ChromeProfileDir: profileDir}
		sup := New(cfg, busy.Load)
		sup.startProc = h.start
		sup.lookPath = func(s string) (string, error) { return s, nil }
		sup.startupDelay = time.Millisecond
		sup.busyPollInterval = 2 * time.Millisecond
		sup.stopGrace = 10 * time.Millisecond
		sup.recyclePause = 5 * time.Millisecond

		if err := sup.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sup.Stop(ctx) }()

		firstChrome := h.lastProc("chrome")
		if err := os.WriteFile(filepath.Join(profileDir, "SingletonCookie"), []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}

		go func() {
			time.Sleep(15 * time.Millisecond)
			busy.Store(false)
		}()

		if err := sup.RecycleChrome(ctx); err != nil {
			t.Fatalf("RecycleChrome() error: %v", err)
		}

		if got := sup.State(); got != "running" {
			t.Errorf("State() = %q, want running", got)
		}
		if h.count("chrome") != 2 {
			t.Errorf("chrome start count = %d, want 2", h.count("chrome"))
		}
		if h.count("xvfb") != 1 || h.count("x11vnc") != 1 {
			t.Errorf("expected Xvfb and x11vnc untouched during chrome recycle, counts: xvfb=%d x11vnc=%d", h.count("xvfb"), h.count("x11vnc"))
		}
		firstChrome.mu.Lock()
		gotKilled := firstChrome.killed
		gotSigs := append([]os.Signal(nil), firstChrome.signals...)
		firstChrome.mu.Unlock()
		if !slices.ContainsFunc(gotSigs, func(s os.Signal) bool { return s == syscall.SIGTERM }) || !gotKilled {
			t.Errorf("expected SIGTERM then SIGKILL fallback, sigs=%v killed=%v", gotSigs, gotKilled)
		}
		if _, err := os.Lstat(filepath.Join(profileDir, "SingletonCookie")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale SingletonCookie removed on recycle, err=%v", err)
		}
	})
}

func TestBackgroundRecycleTimerDefersWhileBusy(t *testing.T) {
	ctx := context.Background()
	h := newFakeHarness()
	var busy atomic.Bool
	busy.Store(true)

	cfg := config.Config{
		ChromeProfileDir:   t.TempDir(),
		ChromeRecycleHours: 1,
	}
	sup := New(cfg, busy.Load)
	sup.startProc = h.start
	sup.lookPath = func(s string) (string, error) { return s, nil }
	sup.startupDelay = time.Millisecond
	sup.busyPollInterval = 3 * time.Millisecond
	sup.stopGrace = 10 * time.Millisecond
	sup.recyclePause = 2 * time.Millisecond
	sup.recycleInterval = 15 * time.Millisecond

	if err := sup.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Stop(ctx) }()

	// Wait longer than recycleInterval while busy=true; Chrome must NOT recycle.
	time.Sleep(45 * time.Millisecond)
	if h.count("chrome") != 1 {
		t.Fatalf("chrome recycled while busy! count = %d, want 1", h.count("chrome"))
	}

	// Clear busy; deferred recycle should run promptly.
	busy.Store(false)
	waitForCond(t, time.Second, func() bool { return h.count("chrome") >= 2 }, "deferred background chrome recycle")
}

func TestStopChildrenConcurrentlyAndDefaultRecyclePause(t *testing.T) {
	if defaultRecyclePause != 2*time.Second {
		t.Errorf("defaultRecyclePause = %v, want 2s", defaultRecyclePause)
	}

	ctx := context.Background()
	h := newFakeHarness()
	for _, name := range []string{"xvfb", "fluxbox", "x11vnc", "websockify", "chrome"} {
		h.ignoreTerm[name] = true
	}

	cfg := config.Config{ChromeProfileDir: t.TempDir()}
	sup := New(cfg, nil)
	sup.startProc = h.start
	sup.lookPath = func(s string) (string, error) { return s, nil }
	sup.startupDelay = time.Millisecond
	sup.stopGrace = 45 * time.Millisecond

	if err := sup.Start(ctx); err != nil {
		t.Fatalf("Start() error: %v", err)
	}

	start := time.Now()
	if err := sup.Stop(ctx); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	elapsed := time.Since(start)
	// Sequential 5 * 45ms would take >= 225ms; concurrent stop should finish around 1x stopGrace.
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("Stop() took %v across 5 SIGTERM-ignoring children; expected concurrent stop (~45ms, <150ms)", elapsed)
	}

	for _, name := range []string{"xvfb", "fluxbox", "x11vnc", "websockify", "chrome"} {
		fp := h.lastProc(name)
		if fp == nil || !fp.killed {
			t.Errorf("expected %s to be SIGKILLed cleanly", name)
		}
	}
}
