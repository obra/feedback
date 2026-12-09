package supervisor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	var logBuf syncLogBuffer
	sup.logWriter = &logBuf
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

func TestStopTerminatesChromeBeforeXvfbAndStopsRemainingConcurrently(t *testing.T) {
	ctx := context.Background()
	var termOrderMu sync.Mutex
	var events []string

	type trackedProc struct {
		*fakeProc
		name string
	}
	procs := make(map[string]*fakeProc)
	var procsMu sync.Mutex

	sup := New(config.Config{ChromeProfileDir: t.TempDir()}, nil)
	sup.lookPath = func(s string) (string, error) { return s, nil }
	sup.startupDelay = time.Millisecond
	sup.stopGrace = 45 * time.Millisecond
	sup.startProc = func(spec ProcessSpec) (Process, error) {
		ignoreTerm := spec.Name != "chrome"
		fp := newFakeProc(spec.Name, ignoreTerm)
		procsMu.Lock()
		procs[spec.Name] = fp
		procsMu.Unlock()
		return &trackedSignalProc{
			fakeProc: fp,
			onSignal: func(sig os.Signal) {
				termOrderMu.Lock()
				events = append(events, "sig:"+spec.Name)
				termOrderMu.Unlock()
			},
			onWaitDone: func() {
				termOrderMu.Lock()
				events = append(events, "exit:"+spec.Name)
				termOrderMu.Unlock()
			},
		}, nil
	}

	if err := sup.Start(ctx); err != nil {
		t.Fatalf("Start() error: %v", err)
	}

	start := time.Now()
	if err := sup.Stop(ctx); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed >= 120*time.Millisecond {
		t.Fatalf("Stop() took %v; expected chrome exit + concurrent stop of remaining 4 (~45ms)", elapsed)
	}

	termOrderMu.Lock()
	gotEvents := append([]string(nil), events...)
	termOrderMu.Unlock()

	chromeExitIdx := slices.Index(gotEvents, "exit:chrome")
	if chromeExitIdx == -1 {
		t.Fatalf("missing exit:chrome in events %v", gotEvents)
	}
	for _, other := range []string{"xvfb", "fluxbox", "x11vnc", "websockify"} {
		sigIdx := slices.Index(gotEvents, "sig:"+other)
		if sigIdx == -1 || sigIdx < chromeExitIdx {
			t.Fatalf("expected chrome to finish exiting before %s received SIGTERM; events=%v", other, gotEvents)
		}
	}
}

type trackedSignalProc struct {
	*fakeProc
	onSignal   func(os.Signal)
	onWaitDone func()
}

func (p *trackedSignalProc) Signal(sig os.Signal) error {
	if p.onSignal != nil {
		p.onSignal(sig)
	}
	return p.fakeProc.Signal(sig)
}

func (p *trackedSignalProc) Wait() error {
	err := p.fakeProc.Wait()
	if p.onWaitDone != nil {
		p.onWaitDone()
	}
	return err
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSupervisorLogsChildStdoutStderrAndErrors(t *testing.T) {
	ctx := context.Background()
	var logBuf syncLogBuffer

	sup := New(config.Config{ChromeProfileDir: t.TempDir()}, nil)
	sup.logWriter = &logBuf
	sup.startupDelay = time.Millisecond
	sup.backoffBase = 2 * time.Millisecond
	sup.backoffMax = 4 * time.Millisecond
	sup.stopGrace = 200 * time.Millisecond

	// 1. Real child process via sup.startProc pipes stdout, stderr, and partial tail lines with [supervisor:<name>] prefix.
	proc, err := sup.startProc(ProcessSpec{
		Name: "xvfb",
		Path: "sh",
		Args: []string{"-c", "echo out-line; echo err-line >&2; printf 'tail-no-nl'; exit 7"},
	})
	if err != nil {
		t.Fatalf("startProc real sh: %v", err)
	}
	if waitErr := proc.Wait(); waitErr == nil {
		t.Fatalf("expected non-zero exit from test shell script")
	}
	logs := logBuf.String()
	for _, want := range []string{
		"[supervisor:xvfb] out-line",
		"[supervisor:xvfb] err-line",
		"[supervisor:xvfb] tail-no-nl",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected log %q in:\n%s", want, logs)
		}
	}

	// 2. Non-nil crash exit errors and restart launch failures are logged with [supervisor:<name>].
	var logBuf2 syncLogBuffer
	h := newFakeHarness()
	var failNextFluxbox atomic.Bool
	sup2 := New(config.Config{ChromeProfileDir: t.TempDir()}, nil)
	sup2.logWriter = &logBuf2
	sup2.lookPath = func(s string) (string, error) { return s, nil }
	sup2.startupDelay = time.Millisecond
	sup2.backoffBase = 2 * time.Millisecond
	sup2.backoffMax = 4 * time.Millisecond
	sup2.startProc = func(spec ProcessSpec) (Process, error) {
		if spec.Name == "fluxbox" && failNextFluxbox.CompareAndSwap(true, false) {
			return nil, errors.New("fluxbox launch boom")
		}
		return h.start(spec)
	}
	if err := sup2.Start(ctx); err != nil {
		t.Fatalf("sup2.Start: %v", err)
	}
	defer func() { _ = sup2.Stop(ctx) }()

	failNextFluxbox.Store(true)
	h.lastProc("fluxbox").crash(errors.New("fluxbox exit 2"))
	waitForCond(t, time.Second, func() bool {
		s := logBuf2.String()
		return strings.Contains(s, "[supervisor:fluxbox]") &&
			strings.Contains(s, "fluxbox exit 2") &&
			strings.Contains(s, "fluxbox launch boom")
	}, "supervisor exit and launch error logs")
}

func TestStartCleansX11LocksAndWaitsForX11Socket(t *testing.T) {
	tmp := t.TempDir()
	xLock := filepath.Join(tmp, ".X99-lock")
	xSockDir := filepath.Join(tmp, ".X11-unix")
	if err := os.MkdirAll(xSockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	xSock := filepath.Join(xSockDir, "X99")
	if err := os.WriteFile(xLock, []byte("999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xSock, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build real executable stubs for Xvfb/fluxbox/x11vnc/websockify/google-chrome-stable so real *execProcess path runs.
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	xvfbScript := "#!/bin/sh\n" +
		"if [ -e \"" + xLock + "\" ] || [ -e \"" + xSock + "\" ]; then\n" +
		"  echo 'STALE_LOCKS_PRESENT' >&2\n" +
		"  touch \"" + filepath.Join(tmp, "xvfb-saw-stale") + "\"\n" +
		"  exit 1\n" +
		"fi\n" +
		"sleep 0.06\n" +
		"printf 'fresh' > \"" + xSock + "\"\n" +
		"trap 'exit 0' TERM INT\n" +
		"while :; do sleep 0.05; done\n"
	if err := os.WriteFile(filepath.Join(binDir, "Xvfb"), []byte(xvfbScript), 0o755); err != nil {
		t.Fatal(err)
	}
	fluxboxFlag := filepath.Join(tmp, "fluxbox-saw-socket")
	fluxboxRacedFlag := filepath.Join(tmp, "fluxbox-raced")
	fluxboxScript := "#!/bin/sh\n" +
		"if [ \"$(cat \"" + xSock + "\" 2>/dev/null)\" = \"fresh\" ]; then touch \"" + fluxboxFlag + "\"; else touch \"" + fluxboxRacedFlag + "\"; exit 1; fi\n" +
		"trap 'exit 0' TERM INT\n" +
		"while :; do sleep 0.05; done\n"
	if err := os.WriteFile(filepath.Join(binDir, "fluxbox"), []byte(fluxboxScript), 0o755); err != nil {
		t.Fatal(err)
	}
	idleScript := "#!/bin/sh\ntrap 'exit 0' TERM INT\nwhile :; do sleep 0.05; done\n"
	for _, name := range []string{"x11vnc", "websockify", "google-chrome-stable"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(idleScript), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var logBuf syncLogBuffer
	sup := New(config.Config{ChromeProfileDir: filepath.Join(tmp, "profile")}, nil)
	sup.logWriter = &logBuf
	sup.x11LockPath = xLock
	sup.x11SocketPath = xSock
	sup.x11WaitTimeout = 2 * time.Second
	sup.startupDelay = 5 * time.Millisecond
	sup.stopGrace = 200 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sup.Start(ctx); err != nil {
		t.Fatalf("Start() error: %v\nlogs:\n%s", err, logBuf.String())
	}
	defer func() { _ = sup.Stop(context.Background()) }()

	if _, err := os.Stat(filepath.Join(tmp, "xvfb-saw-stale")); err == nil {
		t.Fatalf("stale X11 locks were still present when Xvfb started")
	}
	if _, err := os.Stat(fluxboxRacedFlag); err == nil {
		t.Fatalf("fluxbox launched before Xvfb created X11 socket")
	}
	if strings.Contains(logBuf.String(), "STALE_LOCKS_PRESENT") {
		t.Fatalf("stale X11 locks were not removed before Xvfb started:\n%s", logBuf.String())
	}
	waitForCond(t, time.Second, func() bool {
		_, err := os.Stat(fluxboxFlag)
		return err == nil
	}, "fluxbox observing X99 socket created by Xvfb")
}
