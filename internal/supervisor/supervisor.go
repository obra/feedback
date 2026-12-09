package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/obra/feedback/internal/cdp"
	"github.com/obra/feedback/internal/config"
)

const (
	StateDisabled  = "disabled"
	StateStarting  = "starting"
	StateRunning   = "running"
	StateRecycling = "recycling"
	StateStopped   = "stopped"
)

const (
	defaultStartupDelay     = 150 * time.Millisecond
	defaultBackoffBase      = 1 * time.Second
	defaultBackoffMax       = 30 * time.Second
	defaultStopGrace        = 10 * time.Second
	defaultRecyclePause     = 2 * time.Second
	defaultBusyPollInterval = 2 * time.Second
	stableResetWindow       = 30 * time.Second
	defaultX11LockPath      = "/tmp/.X99-lock"
	defaultX11SocketPath    = "/tmp/.X11-unix/X99"
	defaultX11WaitTimeout   = 2 * time.Second
)

// ProcessSpec describes a managed child process and its command line and environment.
type ProcessSpec struct {
	Name string
	Path string
	Args []string
	Env  []string
}

// Process abstracts a running child process so Supervisor can be tested deterministically offline.
type Process interface {
	Wait() error
	Signal(sig os.Signal) error
	Kill() error
}

type execProcess struct {
	cmd    *exec.Cmd
	stdout *linePrefixWriter
	stderr *linePrefixWriter
}

func (p *execProcess) Wait() error {
	err := p.cmd.Wait()
	if p.stdout != nil {
		p.stdout.Flush()
	}
	if p.stderr != nil {
		p.stderr.Flush()
	}
	return err
}

func (p *execProcess) Signal(sig os.Signal) error {
	if p.cmd.Process == nil {
		return errors.New("process not started")
	}
	return p.cmd.Process.Signal(sig)
}

func (p *execProcess) Kill() error {
	if p.cmd.Process == nil {
		return errors.New("process not started")
	}
	return p.cmd.Process.Kill()
}

// Supervisor launches and monitors Xvfb, fluxbox, x11vnc, websockify, and headed Chrome.
type Supervisor struct {
	cfg    config.Config
	busyFn func() bool

	// Injectable hooks & timings (set to production defaults in New).
	startProc        func(spec ProcessSpec) (Process, error)
	lookPath         func(file string) (string, error)
	healthCheck      func(ctx context.Context) error
	startupDelay     time.Duration
	backoffBase      time.Duration
	backoffMax       time.Duration
	stopGrace        time.Duration
	recyclePause     time.Duration
	recycleInterval  time.Duration
	busyPollInterval time.Duration
	logWriter        io.Writer
	x11LockPath      string
	x11SocketPath    string
	x11WaitTimeout   time.Duration

	logMu     sync.Mutex
	mu        sync.Mutex
	state     string
	started   bool
	order     []string
	children  map[string]*managedChild
	stopCh    chan struct{}
	bgCancel  context.CancelFunc
	bgWg      sync.WaitGroup
	childWg   sync.WaitGroup
	recycleMu sync.Mutex
}

// New constructs a Supervisor using cfg and an optional busyFn checked before recycling Chrome.
func New(cfg config.Config, busyFn func() bool) *Supervisor {
	initialState := StateStopped
	if cfg.NoSupervisor {
		initialState = StateDisabled
	}
	var recInt time.Duration
	if cfg.ChromeRecycleHours > 0 {
		recInt = time.Duration(cfg.ChromeRecycleHours) * time.Hour
	}
	cdpClient := cdp.NewClient(cfg.ChromeCDPURL)
	s := &Supervisor{
		cfg:              cfg,
		busyFn:           busyFn,
		lookPath:         exec.LookPath,
		healthCheck:      cdpClient.HealthCheck,
		startupDelay:     defaultStartupDelay,
		backoffBase:      defaultBackoffBase,
		backoffMax:       defaultBackoffMax,
		stopGrace:        defaultStopGrace,
		recyclePause:     defaultRecyclePause,
		recycleInterval:  recInt,
		busyPollInterval: defaultBusyPollInterval,
		logWriter:        os.Stderr,
		x11LockPath:      defaultX11LockPath,
		x11SocketPath:    defaultX11SocketPath,
		x11WaitTimeout:   defaultX11WaitTimeout,
		state:            initialState,
		children:         make(map[string]*managedChild),
	}
	s.startProc = s.defaultStartProcess
	return s
}

// State returns the supervisor's current lifecycle state.
func (s *Supervisor) State() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// ChromeOK reports whether Chrome's CDP endpoint passes a health check.
func (s *Supervisor) ChromeOK(ctx context.Context) bool {
	if s.healthCheck == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return s.healthCheck(ctx) == nil
}

// Specs returns the ordered list of child process specifications managed by the supervisor.
func (s *Supervisor) Specs() []ProcessSpec {
	cdpPort := extractPortOrDefault(s.cfg.ChromeCDPURL, "9222")
	vncPort := extractPortOrDefault(s.cfg.VNCUpstream, "6080")
	chromePath := s.resolveChromeBinary()

	chromeArgs := make([]string, 0, 12)
	if profileDir := strings.TrimSpace(s.cfg.ChromeProfileDir); profileDir != "" {
		chromeArgs = append(chromeArgs, "--user-data-dir="+profileDir)
	}
	chromeArgs = append(chromeArgs,
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port="+cdpPort,
		"--window-size=1440,960",
		"--window-position=0,0",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-dev-shm-usage",
		"--disable-background-timer-throttling",
		"--disable-renderer-backgrounding",
		"about:blank",
	)

	return []ProcessSpec{
		{
			Name: "xvfb",
			Path: "Xvfb",
			Args: []string{":99", "-screen", "0", "1440x960x24", "-ac", "+extension", "GLX", "+render", "-noreset"},
		},
		{
			Name: "fluxbox",
			Path: "fluxbox",
			Env:  []string{"DISPLAY=:99"},
		},
		{
			Name: "x11vnc",
			Path: "x11vnc",
			Args: []string{"-display", ":99", "-rfbport", "5900", "-listen", "127.0.0.1", "-forever", "-shared", "-nopw"},
		},
		{
			Name: "websockify",
			Path: "websockify",
			Args: []string{"--web", "/usr/share/novnc", "127.0.0.1:" + vncPort, "127.0.0.1:5900"},
		},
		{
			Name: "chrome",
			Path: chromePath,
			Args: chromeArgs,
			Env:  []string{"DISPLAY=:99"},
		},
	}
}

// Start launches all supervised processes in order and starts background monitoring and Chrome recycle scheduling.
func (s *Supervisor) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if s.cfg.NoSupervisor {
		s.state = StateDisabled
		s.mu.Unlock()
		return nil
	}
	if s.started {
		s.mu.Unlock()
		return nil
	}
	s.state = StateStarting
	s.started = true
	s.stopCh = make(chan struct{})
	s.children = make(map[string]*managedChild)
	s.order = nil
	bgCtx, bgCancel := context.WithCancel(context.Background())
	s.bgCancel = bgCancel
	s.mu.Unlock()

	specs := s.Specs()
	for i, spec := range specs {
		if err := ctx.Err(); err != nil {
			_ = s.Stop(context.Background())
			return err
		}

		var beforeStart func()
		switch spec.Name {
		case "xvfb":
			beforeStart = s.cleanX11Locks
		case "chrome":
			beforeStart = s.cleanChromeLocks
		}
		if beforeStart != nil {
			beforeStart()
		}

		proc, err := s.startProc(spec)
		if err != nil {
			s.logLine(spec.Name, fmt.Sprintf("launch error: %v", err))
			_ = s.Stop(context.Background())
			return fmt.Errorf("start %s: %w", spec.Name, err)
		}

		childName := spec.Name
		mc := &managedChild{
			spec:        spec,
			startProc:   s.startProc,
			beforeStart: beforeStart,
			logFn:       func(msg string) { s.logLine(childName, msg) },
			backoffBase: s.backoffBase,
			backoffMax:  s.backoffMax,
			cmdCh:       make(chan childCmd, 4),
			stoppedCh:   make(chan struct{}),
		}

		s.mu.Lock()
		if !s.started {
			s.mu.Unlock()
			terminateProc(proc, spawnWaiter(proc), s.stopGrace)
			return nil
		}
		s.order = append(s.order, spec.Name)
		s.children[spec.Name] = mc
		s.childWg.Add(1)
		s.mu.Unlock()

		go func(m *managedChild, p Process) {
			defer s.childWg.Done()
			m.supervise(p)
		}(mc, proc)

		if spec.Name == "xvfb" {
			if _, isReal := proc.(*execProcess); isReal {
				if err := s.waitForX11Socket(ctx); err != nil {
					return err
				}
				if s.isStopping() {
					return nil
				}
			}
		}

		if i < len(specs)-1 && s.startupDelay > 0 {
			timer := time.NewTimer(s.startupDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				_ = s.Stop(context.Background())
				return ctx.Err()
			case <-s.stopCh:
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}
	}

	s.mu.Lock()
	if s.started && s.state == StateStarting {
		s.state = StateRunning
	}
	recInt := s.recycleInterval
	shouldStartRecycle := s.started && recInt > 0
	if shouldStartRecycle {
		s.bgWg.Add(1)
	}
	s.mu.Unlock()

	if shouldStartRecycle {
		go func() {
			defer s.bgWg.Done()
			s.runRecycleLoop(bgCtx, recInt)
		}()
	}

	return nil
}

// Stop gracefully stops the background recycle loop and all supervised child processes in reverse order.
func (s *Supervisor) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if s.cfg.NoSupervisor {
		s.state = StateDisabled
		s.mu.Unlock()
		return nil
	}
	if !s.started {
		s.state = StateStopped
		s.mu.Unlock()
		return nil
	}
	s.started = false
	s.state = StateStopped
	if s.bgCancel != nil {
		s.bgCancel()
	}
	if s.stopCh != nil {
		close(s.stopCh)
	}
	children := make(map[string]*managedChild, len(s.children))
	for k, v := range s.children {
		children[k] = v
	}
	grace := s.stopGrace
	s.mu.Unlock()

	s.bgWg.Wait()

	effectiveGrace := func() time.Duration {
		g := grace
		if deadline, ok := ctx.Deadline(); ok {
			rem := time.Until(deadline)
			if rem <= 0 {
				return time.Nanosecond
			}
			if rem < g {
				return rem
			}
		}
		return g
	}

	// Stop Chrome first while Xvfb is still alive so the profile flushes cleanly.
	if chrome, ok := children["chrome"]; ok && chrome != nil {
		delete(children, "chrome")
		chromeDone := make(chan struct{})
		go func() {
			_ = chrome.send(childCmd{kind: cmdStop, grace: effectiveGrace()})
			<-chrome.stoppedCh
			close(chromeDone)
		}()
		select {
		case <-chromeDone:
		case <-ctx.Done():
			for _, mc := range children {
				if mc != nil {
					go func(child *managedChild) {
						_ = child.send(childCmd{kind: cmdStop, grace: time.Nanosecond})
					}(mc)
				}
			}
			return ctx.Err()
		}
	}

	var stopWg sync.WaitGroup
	if len(children) > 0 {
		restGrace := effectiveGrace()
		for _, mc := range children {
			if mc == nil {
				continue
			}
			stopWg.Add(1)
			go func(child *managedChild) {
				defer stopWg.Done()
				_ = child.send(childCmd{kind: cmdStop, grace: restGrace})
			}(mc)
		}
	}

	doneCh := make(chan struct{})
	go func() {
		stopWg.Wait()
		s.childWg.Wait()
		close(doneCh)
	}()

	select {
	case <-doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RecycleChrome waits until busyFn() returns false (or ctx cancels), gracefully stops Chrome,
// cleans stale lock files, waits recyclePause (1s), and restarts Chrome.
func (s *Supervisor) RecycleChrome(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.recycleMu.Lock()
	defer s.recycleMu.Unlock()

	s.mu.Lock()
	if s.cfg.NoSupervisor {
		s.mu.Unlock()
		return errors.New("supervisor is disabled")
	}
	if !s.started {
		s.mu.Unlock()
		return errors.New("supervisor is not running")
	}
	chromeChild := s.children["chrome"]
	stopCh := s.stopCh
	grace := s.stopGrace
	pause := s.recyclePause
	pollInt := s.busyPollInterval
	s.mu.Unlock()

	if chromeChild == nil {
		return errors.New("chrome child not initialized")
	}

	if err := s.waitNotBusy(ctx, stopCh, pollInt); err != nil {
		return err
	}

	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return errors.New("supervisor stopped")
	}
	s.state = StateRecycling
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if s.started && s.state == StateRecycling {
			s.state = StateRunning
		}
		s.mu.Unlock()
	}()

	if err := chromeChild.send(childCmd{kind: cmdPause, grace: grace}); err != nil {
		return err
	}

	s.cleanChromeLocks()

	if pause > 0 {
		timer := time.NewTimer(pause)
		select {
		case <-stopCh:
			timer.Stop()
			return errors.New("supervisor stopped")
		case <-timer.C:
		}
	}

	return chromeChild.send(childCmd{kind: cmdResume})
}

func (s *Supervisor) waitNotBusy(ctx context.Context, stopCh <-chan struct{}, pollInt time.Duration) error {
	if pollInt <= 0 {
		pollInt = defaultBusyPollInterval
	}
	for s.busyFn != nil && s.busyFn() {
		timer := time.NewTimer(pollInt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-stopCh:
			timer.Stop()
			return errors.New("supervisor stopped")
		case <-timer.C:
		}
	}
	return nil
}

func (s *Supervisor) runRecycleLoop(ctx context.Context, interval time.Duration) {
	timer := time.NewTimer(interval)
	defer timer.Stop()

	pollInt := s.busyPollInterval
	if pollInt <= 0 {
		pollInt = defaultBusyPollInterval
	}

	recycleDue := false
	for {
		if !recycleDue {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				recycleDue = true
			}
		}

		if s.busyFn != nil && s.busyFn() {
			deferTimer := time.NewTimer(pollInt)
			select {
			case <-ctx.Done():
				deferTimer.Stop()
				return
			case <-deferTimer.C:
			}
			continue
		}

		if err := s.RecycleChrome(ctx); err != nil && ctx.Err() != nil {
			return
		}
		recycleDue = false
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(interval)
	}
}

func (s *Supervisor) resolveChromeBinary() string {
	candidates := []string{"google-chrome-stable", "chromium", "chromium-browser"}
	for _, cand := range candidates {
		if s.lookPath != nil {
			if p, err := s.lookPath(cand); err == nil && strings.TrimSpace(p) != "" {
				return p
			}
		}
	}
	return "google-chrome-stable"
}

func (s *Supervisor) cleanChromeLocks() {
	dir := strings.TrimSpace(s.cfg.ChromeProfileDir)
	if dir == "" {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	for _, name := range []string{"SingletonLock", "SingletonCookie", "SingletonSocket"} {
		_ = os.Remove(filepath.Join(dir, name))
	}
}

func (s *Supervisor) cleanX11Locks() {
	s.mu.Lock()
	lockPath := s.x11LockPath
	sockPath := s.x11SocketPath
	s.mu.Unlock()

	for _, p := range []string{lockPath, sockPath} {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.logLine("xvfb", fmt.Sprintf("remove stale X11 file %s: %v", p, err))
		}
	}
}

func (s *Supervisor) isStopping() bool {
	s.mu.Lock()
	stopCh := s.stopCh
	started := s.started
	s.mu.Unlock()
	if !started {
		return true
	}
	select {
	case <-stopCh:
		return true
	default:
		return false
	}
}

func (s *Supervisor) waitForX11Socket(ctx context.Context) error {
	s.mu.Lock()
	sockPath := strings.TrimSpace(s.x11SocketPath)
	timeout := s.x11WaitTimeout
	stopCh := s.stopCh
	s.mu.Unlock()

	if sockPath == "" || timeout <= 0 {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(sockPath); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			s.logLine("xvfb", fmt.Sprintf("timed out waiting for X11 socket %s after %v", sockPath, timeout))
			return nil
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = s.Stop(context.Background())
			return ctx.Err()
		case <-stopCh:
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func (s *Supervisor) logLine(name, line string) {
	s.mu.Lock()
	w := s.logWriter
	s.mu.Unlock()
	if w == nil {
		return
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	_, _ = fmt.Fprintf(w, "[supervisor:%s] %s\n", name, line)
}

type linePrefixWriter struct {
	mu   sync.Mutex
	emit func(string)
	buf  []byte
}

func (w *linePrefixWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		idx := bytes.IndexByte(w.buf, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimSuffix(string(w.buf[:idx]), "\r")
		w.emit(line)
		w.buf = w.buf[idx+1:]
	}
	const maxPartialBytes = 16 * 1024
	if len(w.buf) >= maxPartialBytes {
		w.emit(string(w.buf))
		w.buf = w.buf[:0]
	}
	return len(p), nil
}

func (w *linePrefixWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) == 0 {
		return
	}
	line := strings.TrimSuffix(string(w.buf), "\r")
	w.emit(line)
	w.buf = w.buf[:0]
}

func extractPortOrDefault(rawURL, defPort string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err == nil && u.Port() != "" {
		return u.Port()
	}
	return defPort
}

func (s *Supervisor) defaultStartProcess(spec ProcessSpec) (Process, error) {
	cmd := exec.Command(spec.Path, spec.Args...)
	if len(spec.Env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), spec.Env)
	}
	emit := func(line string) {
		s.logLine(spec.Name, line)
	}
	outW := &linePrefixWriter{emit: emit}
	errW := &linePrefixWriter{emit: emit}
	cmd.Stdout = outW
	cmd.Stderr = errW
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execProcess{cmd: cmd, stdout: outW, stderr: errW}, nil
}

func mergeEnv(base, overrides []string) []string {
	env := make([]string, 0, len(base)+len(overrides))
	overrideKeys := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if k, _, ok := strings.Cut(kv, "="); ok {
			overrideKeys[k] = struct{}{}
		}
	}
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, replaced := overrideKeys[k]; replaced {
				continue
			}
		}
		env = append(env, kv)
	}
	env = append(env, overrides...)
	return env
}

func backoffDuration(attempt int, base, max time.Duration) time.Duration {
	if base <= 0 {
		base = defaultBackoffBase
	}
	if max <= 0 {
		max = defaultBackoffMax
	}
	if attempt <= 0 {
		if base > max {
			return max
		}
		return base
	}
	d := base
	for i := 0; i < attempt; i++ {
		if d >= max {
			return max
		}
		if d > max/2 {
			return max
		}
		d *= 2
	}
	if d > max {
		return max
	}
	return d
}

type childCmdKind int

const (
	cmdStop childCmdKind = iota
	cmdPause
	cmdResume
)

type childCmd struct {
	kind  childCmdKind
	grace time.Duration
	ack   chan error
}

type managedChild struct {
	spec        ProcessSpec
	startProc   func(ProcessSpec) (Process, error)
	beforeStart func()
	logFn       func(string)
	backoffBase time.Duration
	backoffMax  time.Duration
	cmdCh       chan childCmd
	stoppedCh   chan struct{}
}

func (mc *managedChild) send(cmd childCmd) error {
	cmd.ack = make(chan error, 1)
	select {
	case mc.cmdCh <- cmd:
	case <-mc.stoppedCh:
		return nil
	}
	select {
	case err := <-cmd.ack:
		return err
	case <-mc.stoppedCh:
		return nil
	}
}

func (mc *managedChild) supervise(initial Process) {
	defer func() {
		close(mc.stoppedCh)
	}()

	curProc := initial
	startedAt := time.Now()
	var waitDone chan error
	if curProc != nil {
		waitDone = spawnWaiter(curProc)
	}

	paused := false
	attempt := 0

	for {
		if curProc != nil {
			select {
			case err := <-waitDone:
				curProc = nil
				if err != nil && mc.logFn != nil {
					mc.logFn(fmt.Sprintf("exited: %v", err))
				}
				if time.Since(startedAt) >= stableResetWindow {
					attempt = 0
				}
			case cmd := <-mc.cmdCh:
				terminateProc(curProc, waitDone, cmd.grace)
				curProc = nil
				switch cmd.kind {
				case cmdStop:
					cmd.ack <- nil
					return
				case cmdPause:
					paused = true
					cmd.ack <- nil
				case cmdResume:
					paused = false
					attempt = 0
					var err error
					curProc, waitDone, startedAt, err = mc.launch()
					if err != nil {
						attempt++
					}
					cmd.ack <- err
				}
			}
			continue
		}

		if paused {
			cmd := <-mc.cmdCh
			switch cmd.kind {
			case cmdStop:
				cmd.ack <- nil
				return
			case cmdPause:
				cmd.ack <- nil
			case cmdResume:
				paused = false
				attempt = 0
				var err error
				curProc, waitDone, startedAt, err = mc.launch()
				if err != nil {
					attempt++
				}
				cmd.ack <- err
			}
			continue
		}

		delay := backoffDuration(attempt, mc.backoffBase, mc.backoffMax)
		timer := time.NewTimer(delay)
		select {
		case cmd := <-mc.cmdCh:
			timer.Stop()
			switch cmd.kind {
			case cmdStop:
				cmd.ack <- nil
				return
			case cmdPause:
				paused = true
				cmd.ack <- nil
			case cmdResume:
				paused = false
				attempt = 0
				var err error
				curProc, waitDone, startedAt, err = mc.launch()
				if err != nil {
					attempt++
				}
				cmd.ack <- err
			}
		case <-timer.C:
			curProc, waitDone, startedAt, _ = mc.launch()
			attempt++
		}
	}
}

func (mc *managedChild) launch() (Process, chan error, time.Time, error) {
	if mc.beforeStart != nil {
		mc.beforeStart()
	}
	p, err := mc.startProc(mc.spec)
	if err != nil {
		if mc.logFn != nil {
			mc.logFn(fmt.Sprintf("launch error: %v", err))
		}
		return nil, nil, time.Time{}, err
	}
	return p, spawnWaiter(p), time.Now(), nil
}

func spawnWaiter(p Process) chan error {
	ch := make(chan error, 1)
	go func() {
		ch <- p.Wait()
	}()
	return ch
}

func terminateProc(p Process, waitDone <-chan error, grace time.Duration) {
	if p == nil {
		return
	}
	_ = p.Signal(syscall.SIGTERM)
	if grace <= 0 {
		grace = defaultStopGrace
	}
	timer := time.NewTimer(grace)
	select {
	case <-waitDone:
		timer.Stop()
		return
	case <-timer.C:
		_ = p.Kill()
		<-waitDone
	}
}
