package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/obra/feedback/internal/adapters/all"
	"github.com/obra/feedback/internal/auth"
	"github.com/obra/feedback/internal/capture"
	"github.com/obra/feedback/internal/cdp"
	"github.com/obra/feedback/internal/config"
	"github.com/obra/feedback/internal/db"
	"github.com/obra/feedback/internal/enrich"
	"github.com/obra/feedback/internal/media"
	"github.com/obra/feedback/internal/server"
	"github.com/obra/feedback/internal/supervisor"
	"github.com/obra/feedback/internal/version"
)

const usageText = `Feedback: single-user headed browser feed capture and Atom/JSON exporter

Usage:
  feedback <command> [flags]

Commands:
  serve                         Run the HTTP server, scheduler, and browser supervisor
  reset-password                Set or replace the admin password in SQLite
    --password-stdin            Read the new password from standard input
  version, --version, -v        Print build version information
  help, --help, -h              Show this help text
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = io.WriteString(stderr, usageText)
		return 2
	}

	switch args[0] {
	case "serve":
		if len(args) > 1 {
			_, _ = fmt.Fprintf(stderr, "unexpected argument %q for serve\n", args[1])
			return 2
		}
		if err := runServe(ctx, stdout, stderr); err != nil {
			_, _ = fmt.Fprintf(stderr, "serve error: %v\n", err)
			return 1
		}
		return 0

	case "reset-password":
		return runResetPassword(ctx, args[1:], stdin, stdout, stderr)

	case "version", "--version", "-v":
		if len(args) > 1 {
			_, _ = fmt.Fprintf(stderr, "unexpected argument %q for %s\n", args[1], args[0])
			return 2
		}
		_, _ = fmt.Fprintf(stdout, "feedback %s\n", version.String())
		return 0

	case "help", "--help", "-h":
		if len(args) > 1 {
			_, _ = fmt.Fprintf(stderr, "unexpected argument %q for %s\n", args[1], args[0])
			return 2
		}
		_, _ = io.WriteString(stdout, usageText)
		return 0

	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usageText)
		return 2
	}
}

func runServe(ctx context.Context, stdout, stderr io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	store, err := db.Open(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() { _ = store.Close() }()

	authMgr, err := auth.NewManager(store, cfg)
	if err != nil {
		return fmt.Errorf("init auth: %w", err)
	}

	reg := all.NewDefaultRegistry()
	unshortener := enrich.NewUnshortener(store, nil)
	maxMediaBytes := int64(cfg.MediaMaxMB) * 1024 * 1024
	mediaCache := media.NewCache(store, cfg.MediaDir, maxMediaBytes, nil)
	browser := cdp.NewClient(cfg.ChromeCDPURL)
	sched := capture.NewScheduler(store, reg, browser, unshortener, mediaCache, capture.Options{
		BaseURL: cfg.PublicURL,
	})
	sup := supervisor.New(cfg, sched.IsBusy)

	if !cfg.NoSupervisor {
		if err := sup.Start(ctx); err != nil {
			return fmt.Errorf("start supervisor: %w", err)
		}
	}

	runCtx, cancelBg := context.WithCancel(ctx)
	defer cancelBg()

	sched.Start(runCtx)

	var pruneWg sync.WaitGroup
	pruneWg.Add(1)
	go func() {
		defer pruneWg.Done()
		runMediaPruneLoop(runCtx, mediaCache)
	}()

	handler := server.New(server.Deps{
		Config:     cfg,
		Store:      store,
		Auth:       authMgr,
		Registry:   reg,
		Media:      mediaCache,
		Scheduler:  sched,
		Browser:    browser,
		Supervisor: sup,
	})

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		cancelBg()
		sched.Stop()
		pruneWg.Wait()
		if !cfg.NoSupervisor {
			supCtx, supCancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = sup.Stop(supCtx)
			supCancel()
		}
		return fmt.Errorf("listen %s: %w", cfg.Addr, err)
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           handler,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveErrCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErrCh <- err
	}()

	_, _ = fmt.Fprintf(stdout, "Feedback %s listening on %s\n", version.String(), ln.Addr().String())

	var serveErr error
	select {
	case serveErr = <-serveErrCh:
	case <-ctx.Done():
	}

	httpShutdownCtx, httpShutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer httpShutdownCancel()

	if err := srv.Shutdown(httpShutdownCtx); err != nil && serveErr == nil {
		serveErr = fmt.Errorf("http shutdown: %w", err)
	}
	if serveErr == nil {
		if err := <-serveErrCh; err != nil {
			serveErr = err
		}
	} else {
		select {
		case <-serveErrCh:
		default:
		}
	}

	cancelBg()
	sched.Stop()
	pruneWg.Wait()

	if !cfg.NoSupervisor {
		supStopCtx, supStopCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer supStopCancel()
		if err := sup.Stop(supStopCtx); err != nil && stderr != nil {
			_, _ = fmt.Fprintf(stderr, "supervisor stop warning: %v\n", err)
		}
	}

	return serveErr
}

func runMediaPruneLoop(ctx context.Context, cache *media.Cache) {
	if cache == nil {
		return
	}
	_, _ = cache.Prune(ctx)

	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = cache.Prune(ctx)
		}
	}
}

func runResetPassword(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var useStdin bool
	for _, arg := range args {
		switch arg {
		case "--password-stdin":
			useStdin = true
		default:
			_, _ = fmt.Fprintf(stderr, "unknown flag %q for reset-password\n", arg)
			return 2
		}
	}

	cfg, err := config.Load()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "load config: %v\n", err)
		return 1
	}

	var pw string
	if useStdin {
		raw, err := io.ReadAll(io.LimitReader(stdin, 4096))
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "read password from stdin: %v\n", err)
			return 1
		}
		pw = strings.TrimRight(string(raw), "\r\n")
	} else {
		fd := int(os.Stdin.Fd())
		if !term.IsTerminal(fd) {
			_, _ = io.WriteString(stderr, "stdin is not a terminal; pass --password-stdin\n")
			return 1
		}
		_, _ = io.WriteString(stderr, "New password: ")
		first, err := term.ReadPassword(fd)
		_, _ = io.WriteString(stderr, "\n")
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "read password: %v\n", err)
			return 1
		}
		_, _ = io.WriteString(stderr, "Confirm password: ")
		second, err := term.ReadPassword(fd)
		_, _ = io.WriteString(stderr, "\n")
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "read password confirmation: %v\n", err)
			return 1
		}
		if string(first) != string(second) {
			_, _ = io.WriteString(stderr, "passwords do not match\n")
			return 1
		}
		pw = string(first)
	}

	store, err := db.Open(cfg.DBPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "open db: %v\n", err)
		return 1
	}
	defer func() { _ = store.Close() }()

	authMgr, err := auth.NewManager(store, cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "init auth: %v\n", err)
		return 1
	}

	if err := authMgr.ResetPassword(ctx, pw); err != nil {
		_, _ = fmt.Fprintf(stderr, "reset password: %v\n", err)
		return 1
	}

	if cfg.Password != "" || cfg.PasswordHash != "" {
		_, _ = io.WriteString(stderr, "note: FEEDBACK_PASSWORD or FEEDBACK_PASSWORD_HASH is set in the environment and takes precedence over the SQLite password\n")
	}
	_, _ = io.WriteString(stdout, "Password updated and existing sessions invalidated.\n")
	return 0
}
