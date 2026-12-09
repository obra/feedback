package capture

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/obra/feedback/internal/adapters"
	"github.com/obra/feedback/internal/cdp"
	"github.com/obra/feedback/internal/db"
	"github.com/obra/feedback/internal/enrich"
	"github.com/obra/feedback/internal/media"
	"github.com/obra/feedback/internal/model"
)

const (
	globalPausedSettingKey     = "global_paused"
	domFallbackWarning         = "using DOM fallback: no JSON payloads matched"
	defaultNetworkQuietFor     = 500 * time.Millisecond
	defaultNetworkMaxWait      = 15 * time.Second
	defaultGraceSuppressWindow = 5 * time.Second
)

var errVNCPaused = errors.New("capture paused while browser view is open")

// Options configures timing and scrolling behavior for the capture Scheduler.
type Options struct {
	BaseURL        string
	VNCGracePeriod time.Duration
	ScrollMinPause time.Duration
	ScrollMaxPause time.Duration
	ScrollCount    int
	TickInterval   time.Duration
}

// Scheduler serializes gentle CDP capture visits and coordinates VNC human-mode auto-pausing
// and per-platform challenge circuit breakers.
type Scheduler struct {
	store       *db.Store
	reg         *adapters.Registry
	browser     cdp.Browser
	unshortener *enrich.Unshortener
	mediaCache  *media.Cache
	opts        Options

	networkQuietFor time.Duration
	networkMaxWait  time.Duration
	nowFn           func() time.Time

	activeVNC    atomic.Int64
	capturing    atomic.Bool
	globalPaused atomic.Bool

	pauseMu              sync.Mutex
	vncDisconnectedAt    time.Time
	graceSuppressedUntil time.Time
	vncWakeCh            chan struct{}
	nextCancelID         uint64
	visitCancels         map[uint64]context.CancelFunc

	captureMu sync.Mutex

	runMu     sync.Mutex
	running   bool
	runCancel context.CancelFunc
	wg        sync.WaitGroup
}

// NewScheduler constructs a capture Scheduler with sensible defaults applied to zero-valued Options fields.
func NewScheduler(
	store *db.Store,
	reg *adapters.Registry,
	browser cdp.Browser,
	unshortener *enrich.Unshortener,
	mediaCache *media.Cache,
	opts Options,
) *Scheduler {
	if opts.VNCGracePeriod <= 0 {
		opts.VNCGracePeriod = 30 * time.Second
	}
	if opts.ScrollMinPause <= 0 {
		opts.ScrollMinPause = 2 * time.Second
	}
	if opts.ScrollMaxPause <= 0 {
		opts.ScrollMaxPause = 5 * time.Second
	}
	if opts.ScrollMaxPause < opts.ScrollMinPause {
		opts.ScrollMaxPause = opts.ScrollMinPause
	}
	if opts.ScrollCount <= 0 {
		opts.ScrollCount = 2
	}
	if opts.TickInterval <= 0 {
		opts.TickInterval = 15 * time.Second
	}

	return &Scheduler{
		store:           store,
		reg:             reg,
		browser:         browser,
		unshortener:     unshortener,
		mediaCache:      mediaCache,
		opts:            opts,
		networkQuietFor: defaultNetworkQuietFor,
		networkMaxWait:  defaultNetworkMaxWait,
		nowFn:           func() time.Time { return time.Now().UTC() },
		vncWakeCh:       make(chan struct{}),
	}
}

func (s *Scheduler) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

// VNCConnected increments the active VNC client counter and interrupts any in-flight scroll sleep.
func (s *Scheduler) VNCConnected() {
	s.pauseMu.Lock()
	s.activeVNC.Add(1)
	s.vncDisconnectedAt = time.Time{}
	s.graceSuppressedUntil = time.Time{}
	if s.vncWakeCh != nil {
		close(s.vncWakeCh)
		s.vncWakeCh = make(chan struct{})
	}
	for id, cancel := range s.visitCancels {
		cancel()
		delete(s.visitCancels, id)
	}
	s.pauseMu.Unlock()
}

// VNCDisconnected decrements the active VNC client counter and starts the VNC grace period when zero.
func (s *Scheduler) VNCDisconnected() {
	s.pauseMu.Lock()
	if s.activeVNC.Load() > 0 {
		if s.activeVNC.Add(-1) == 0 {
			now := s.now()
			if s.graceSuppressedUntil.IsZero() || !now.Before(s.graceSuppressedUntil) {
				s.vncDisconnectedAt = now
			}
		}
	}
	s.pauseMu.Unlock()
}

// ActiveVNC returns the current number of active VNC clients.
func (s *Scheduler) ActiveVNC() int64 {
	return s.activeVNC.Load()
}

// ClearVNCGrace clears any remaining post-VNC grace delay immediately (for explicit "Resume Capture").
func (s *Scheduler) ClearVNCGrace() {
	s.pauseMu.Lock()
	s.vncDisconnectedAt = time.Time{}
	s.graceSuppressedUntil = s.now().Add(defaultGraceSuppressWindow)
	s.pauseMu.Unlock()
}

// IsBusy reports whether Chrome is currently serving a VNC session or running a capture visit.
func (s *Scheduler) IsBusy() bool {
	return s.activeVNC.Load() > 0 || s.capturing.Load()
}

func (s *Scheduler) withVNCInterrupt(parent context.Context) (context.Context, context.CancelFunc) {
	visitCtx, cancel := context.WithCancel(parent)
	s.pauseMu.Lock()
	if s.activeVNC.Load() > 0 {
		s.pauseMu.Unlock()
		cancel()
		return visitCtx, cancel
	}
	id := s.nextCancelID
	s.nextCancelID++
	if s.visitCancels == nil {
		s.visitCancels = make(map[uint64]context.CancelFunc)
	}
	s.visitCancels[id] = cancel
	s.pauseMu.Unlock()

	return visitCtx, func() {
		s.pauseMu.Lock()
		delete(s.visitCancels, id)
		s.pauseMu.Unlock()
		cancel()
	}
}

// IsGlobalPaused reads the persisted global pause setting from SQLite.
func (s *Scheduler) IsGlobalPaused(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.store != nil {
		if val, ok, err := s.store.GetSetting(ctx, globalPausedSettingKey); err == nil {
			paused := ok && (val == "true" || val == "1")
			s.globalPaused.Store(paused)
			return paused
		}
	}
	return s.globalPaused.Load()
}

// SetGlobalPaused persists the global pause flag in SQLite.
func (s *Scheduler) SetGlobalPaused(ctx context.Context, paused bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	val := "false"
	if paused {
		val = "true"
	}
	if s.store != nil {
		if err := s.store.SetSetting(ctx, globalPausedSettingKey, val); err != nil {
			return err
		}
	}
	s.globalPaused.Store(paused)
	return nil
}

// IsPaused reports true when globally paused, a VNC client is open, or within the VNC disconnect grace period.
func (s *Scheduler) IsPaused(ctx context.Context) bool {
	if s.activeVNC.Load() > 0 {
		return true
	}
	s.pauseMu.Lock()
	discAt := s.vncDisconnectedAt
	s.pauseMu.Unlock()
	if !discAt.IsZero() && s.now().Sub(discAt) < s.opts.VNCGracePeriod {
		return true
	}
	return s.IsGlobalPaused(ctx)
}

// Start launches the background polling scheduler loop until ctx cancels or Stop is called.
func (s *Scheduler) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	s.runMu.Lock()
	if s.running {
		s.runMu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.running = true
	s.runCancel = cancel
	s.wg.Add(1)
	s.runMu.Unlock()

	go func() {
		defer s.wg.Done()
		s.loop(runCtx)
	}()
}

// Stop stops the background polling scheduler loop and waits for any running tick to finish.
func (s *Scheduler) Stop() {
	s.runMu.Lock()
	if !s.running {
		s.runMu.Unlock()
		return
	}
	cancel := s.runCancel
	s.running = false
	s.runCancel = nil
	s.runMu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

func (s *Scheduler) loop(ctx context.Context) {
	ticker := time.NewTicker(s.opts.TickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runDueTick(ctx)
		}
	}
}

func (s *Scheduler) runDueTick(ctx context.Context) {
	if s.store == nil {
		return
	}
	visited := make(map[int64]struct{})
	for {
		if ctx.Err() != nil || s.IsPaused(ctx) {
			return
		}
		due, err := s.store.DueSources(ctx, s.now())
		if err != nil || len(due) == 0 {
			return
		}
		var picked *model.Source
		for i := range due {
			if _, seen := visited[due[i].ID]; !seen {
				picked = &due[i]
				break
			}
		}
		if picked == nil {
			return
		}
		visited[picked.ID] = struct{}{}

		s.captureMu.Lock()
		_, _ = s.captureSourceLocked(ctx, *picked)
		s.captureMu.Unlock()
	}
}

// TriggerSource immediately runs one serialized capture visit for sourceID, returning captured post count.
func (s *Scheduler) TriggerSource(ctx context.Context, sourceID int64) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.ActiveVNC() > 0 {
		return 0, errVNCPaused
	}
	if s.store == nil {
		return 0, errors.New("capture store is nil")
	}
	src, err := s.store.GetSource(ctx, sourceID)
	if err != nil {
		return 0, err
	}

	s.captureMu.Lock()
	defer s.captureMu.Unlock()

	if s.ActiveVNC() > 0 {
		return 0, errVNCPaused
	}
	return s.captureSourceLocked(ctx, src)
}

func (s *Scheduler) captureSourceLocked(ctx context.Context, src model.Source) (int, error) {
	if s.ActiveVNC() > 0 {
		return 0, errVNCPaused
	}
	plat, err := s.store.GetPlatform(ctx, src.Platform)
	if err != nil {
		return 0, err
	}
	if !plat.Enabled {
		return 0, fmt.Errorf("platform %s is disabled", src.Platform)
	}
	adapter, ok := s.reg.Get(src.Platform)
	if !ok {
		msg := fmt.Sprintf("no adapter registered for platform %q", src.Platform)
		s.recordSourceFailure(ctx, src, msg)
		return 0, errors.New(msg)
	}
	targetURL, err := adapter.TargetURL(src)
	if err != nil {
		s.recordSourceFailure(ctx, src, err.Error())
		return 0, err
	}
	if s.browser == nil {
		return 0, errors.New("cdp browser is nil")
	}

	s.capturing.Store(true)
	defer s.capturing.Store(false)

	visitCtx, visitCancel := s.withVNCInterrupt(ctx)
	defer visitCancel()

	tab, err := s.browser.OpenCaptureTab(visitCtx, src.Platform, adapter.MatchResponse)
	if err != nil {
		if s.ActiveVNC() > 0 && ctx.Err() == nil {
			return 0, errVNCPaused
		}
		s.recordSourceFailure(ctx, src, err.Error())
		return 0, err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tab.Close(closeCtx)
	}()

	if s.ActiveVNC() > 0 {
		return 0, errVNCPaused
	}
	if err := tab.Navigate(visitCtx, targetURL); err != nil {
		if s.ActiveVNC() > 0 && ctx.Err() == nil {
			return 0, errVNCPaused
		}
		s.recordSourceFailure(ctx, src, err.Error())
		return 0, err
	}
	if err := tab.WaitNetworkQuiet(visitCtx, s.networkQuietFor, s.networkMaxWait); err != nil {
		if s.ActiveVNC() > 0 && ctx.Err() == nil {
			return 0, errVNCPaused
		}
		s.recordSourceFailure(ctx, src, err.Error())
		return 0, err
	}
	if s.ActiveVNC() > 0 {
		return 0, errVNCPaused
	}

	if info, infoErr := tab.CurrentPageInfo(visitCtx); infoErr == nil {
		if kind, reason := adapter.DetectChallenge(info.URL, info.Title, info.BodySnippet); kind != adapters.ChallengeNone {
			return s.handleChallenge(ctx, src, plat, kind, reason)
		}
	}
	if earlyResps, rerr := tab.CapturedResponses(visitCtx); rerr == nil {
		if kind, reason := detectStatusChallenge(adapter, src.Platform, earlyResps); kind != adapters.ChallengeNone {
			return s.handleChallenge(ctx, src, plat, kind, reason)
		}
	}

	if preJS := adapter.PreScrollJS(src); preJS != "" {
		if s.ActiveVNC() > 0 {
			return 0, errVNCPaused
		}
		if _, err := tab.EvalString(visitCtx, preJS); err != nil {
			if s.ActiveVNC() > 0 && ctx.Err() == nil {
				return 0, errVNCPaused
			}
			s.recordSourceFailure(ctx, src, err.Error())
			return 0, err
		}
		if err := tab.WaitNetworkQuiet(visitCtx, s.networkQuietFor, s.networkMaxWait); err != nil {
			if s.ActiveVNC() > 0 && ctx.Err() == nil {
				return 0, errVNCPaused
			}
			s.recordSourceFailure(ctx, src, err.Error())
			return 0, err
		}
	}

	for i := 0; i < s.opts.ScrollCount; i++ {
		if s.ActiveVNC() > 0 {
			return 0, errVNCPaused
		}
		deltaY := 500 + rand.Float64()*400
		if err := tab.ScrollWheel(visitCtx, deltaY); err != nil {
			if s.ActiveVNC() > 0 && ctx.Err() == nil {
				return 0, errVNCPaused
			}
			s.recordSourceFailure(ctx, src, err.Error())
			return 0, err
		}
		if s.ActiveVNC() > 0 {
			return 0, errVNCPaused
		}
		pause := randomPause(s.opts.ScrollMinPause, s.opts.ScrollMaxPause)
		if err := s.sleepInterruptible(visitCtx, pause); err != nil {
			return 0, err
		}
	}

	if s.ActiveVNC() > 0 {
		return 0, errVNCPaused
	}
	resps, err := tab.CapturedResponses(visitCtx)
	if err != nil {
		if s.ActiveVNC() > 0 && ctx.Err() == nil {
			return 0, errVNCPaused
		}
		s.recordSourceFailure(ctx, src, err.Error())
		return 0, err
	}
	if kind, reason := detectStatusChallenge(adapter, src.Platform, resps); kind != adapters.ChallengeNone {
		return s.handleChallenge(ctx, src, plat, kind, reason)
	}

	var capturedPosts []model.CapturedPost
	seenPostIDs := make(map[string]struct{})
	appendUnique := func(batch []model.CapturedPost) {
		for _, p := range batch {
			if p.RemoteID == "" {
				continue
			}
			if _, dup := seenPostIDs[p.RemoteID]; dup {
				continue
			}
			seenPostIDs[p.RemoteID] = struct{}{}
			capturedPosts = append(capturedPosts, p)
		}
	}

	for _, r := range resps {
		if !adapter.MatchResponse(r.URL, r.MIMEType, r.Status) || len(r.Body) == 0 {
			continue
		}
		_ = s.store.SaveCaptureSample(ctx, src.ID, r.URL, r.Status, string(r.Body))
		pr, perr := adapter.ParseResponse(src, r.URL, r.Body)
		if perr != nil {
			continue
		}
		if pr.Challenge != adapters.ChallengeNone {
			return s.handleChallenge(ctx, src, plat, pr.Challenge, pr.Reason)
		}
		appendUnique(pr.Posts)
	}

	if adapter.NeedsSSRData() {
		if blobs, berr := tab.ExtractSSRBlobs(visitCtx); berr == nil {
			for _, blob := range blobs {
				pr, perr := adapter.ParseSSRBlob(src, blob)
				if perr != nil {
					continue
				}
				if pr.Challenge != adapters.ChallengeNone {
					return s.handleChallenge(ctx, src, plat, pr.Challenge, pr.Reason)
				}
				appendUnique(pr.Posts)
			}
		}
	}

	warningErr := ""
	if len(capturedPosts) == 0 {
		if info, infoErr := tab.CurrentPageInfo(visitCtx); infoErr == nil {
			if kind, reason := adapter.DetectChallenge(info.URL, info.Title, info.BodySnippet); kind != adapters.ChallengeNone {
				return s.handleChallenge(ctx, src, plat, kind, reason)
			}
		}
		if s.ActiveVNC() > 0 {
			return 0, errVNCPaused
		}
		if domJS := adapter.DOMFallbackJS(src); domJS != "" {
			if raw, derr := tab.EvalString(visitCtx, domJS); derr == nil && strings.TrimSpace(raw) != "" {
				if domPosts, perr := adapter.ParseDOMFallback(src, []byte(raw)); perr == nil && len(domPosts) > 0 {
					appendUnique(domPosts)
					warningErr = domFallbackWarning
				}
			}
		}
	}

	mediaCookies := make(map[string]string)
	now := s.now()
	savedCount := 0
	cachedAnyMedia := false

	for _, cp := range capturedPosts {
		if cp.Platform == "" {
			cp.Platform = src.Platform
		}
		if cp.RemoteID == "" {
			continue
		}
		s.enrichCapturedPost(ctx, tab, mediaCookies, &cp, &cachedAnyMedia)

		post := model.Post{
			Platform:           cp.Platform,
			RemoteID:           cp.RemoteID,
			ConversationID:     cp.ConversationID,
			InReplyToID:        cp.InReplyToID,
			InReplyToAuthor:    cp.InReplyToAuthor,
			ThreadRootRemoteID: cp.ThreadRootRemoteID,
			AuthorHandle:       cp.AuthorHandle,
			AuthorName:         cp.AuthorName,
			AuthorURL:          cp.AuthorURL,
			AuthorAvatarURL:    cp.AuthorAvatarURL,
			RepostedByHandle:   cp.RepostedByHandle,
			RepostedByName:     cp.RepostedByName,
			BodyText:           cp.BodyText,
			BodyHTML:           cp.BodyHTML,
			Permalink:          cp.Permalink,
			PublishedAt:        cp.PublishedAt,
			CapturedAt:         now,
			UpdatedAt:          now,
			OutboundURLs:       cp.OutboundURLs,
			Media:              cp.Media,
			QuotedPost:         cp.QuotedPost,
			Metrics:            cp.Metrics,
			IsReply:            cp.IsReply,
		}
		saved, err := s.store.UpsertPost(ctx, post)
		if err != nil {
			s.recordSourceFailure(ctx, src, err.Error())
			return savedCount, err
		}
		if err := s.store.LinkSourcePost(ctx, src.ID, saved.ID, now); err != nil {
			s.recordSourceFailure(ctx, src, err.Error())
			return savedCount, err
		}
		savedCount++
	}

	if cachedAnyMedia && s.mediaCache != nil {
		_, _ = s.mediaCache.Prune(ctx)
	}

	if err := s.store.UpdatePlatformStatus(ctx, src.Platform, model.StatusActive, "", nil, true); err != nil {
		return savedCount, err
	}
	nextPoll := computeNextPoll(now, src.IntervalMinSec, src.IntervalMaxSec)
	if err := s.store.RecordSourcePoll(ctx, src.ID, now, nextPoll, warningErr, savedCount); err != nil {
		return savedCount, err
	}
	return savedCount, nil
}

func (s *Scheduler) enrichCapturedPost(ctx context.Context, tab cdp.TabSession, mediaCookies map[string]string, cp *model.CapturedPost, cachedAny *bool) {
	if s.unshortener != nil {
		cp.OutboundURLs = s.resolveOutboundList(ctx, cp.OutboundURLs)
		if cp.QuotedPost != nil {
			cp.QuotedPost.OutboundURLs = s.resolveOutboundList(ctx, cp.QuotedPost.OutboundURLs)
		}
	}
	if s.mediaCache != nil {
		cp.Media = s.cacheMediaList(ctx, tab, mediaCookies, cp.Media, cachedAny)
		if cp.QuotedPost != nil {
			cp.QuotedPost.Media = s.cacheMediaList(ctx, tab, mediaCookies, cp.QuotedPost.Media, cachedAny)
		}
	}
}

func (s *Scheduler) resolveOutboundList(ctx context.Context, list []model.OutboundURL) []model.OutboundURL {
	if len(list) == 0 {
		return list
	}
	out := make([]model.OutboundURL, len(list))
	copy(out, list)
	for i := range out {
		target := strings.TrimSpace(out[i].ResolvedURL)
		if target == "" {
			target = strings.TrimSpace(out[i].RawURL)
		}
		if target == "" {
			continue
		}
		if resolved := s.unshortener.Resolve(ctx, target); resolved != "" {
			out[i].ResolvedURL = resolved
		}
	}
	return out
}

func (s *Scheduler) cacheMediaList(ctx context.Context, tab cdp.TabSession, mediaCookies map[string]string, list []model.MediaRef, cachedAny *bool) []model.MediaRef {
	if len(list) == 0 {
		return list
	}
	out := make([]model.MediaRef, len(list))
	copy(out, list)
	for i := range out {
		srcURL := strings.TrimSpace(out[i].SourceURL)
		if srcURL == "" {
			continue
		}
		cookieHeader := s.cookiesForMediaURL(ctx, tab, mediaCookies, srcURL)
		asset, err := s.mediaCache.FetchAndStore(ctx, srcURL, cookieHeader)
		if err != nil || asset == nil {
			continue
		}
		out[i].LocalSHA256 = asset.SHA256
		out[i].LocalExt = asset.Ext
		out[i].MIMEType = asset.MIMEType
		out[i].ByteSize = asset.ByteSize
		*cachedAny = true
	}
	return out
}

func (s *Scheduler) cookiesForMediaURL(ctx context.Context, tab cdp.TabSession, cache map[string]string, srcURL string) string {
	if tab == nil || s.ActiveVNC() > 0 {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(srcURL))
	if err != nil || u.Host == "" {
		return ""
	}
	hostKey := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	if cached, ok := cache[hostKey]; ok {
		return cached
	}
	ck, err := tab.CookiesForURL(ctx, srcURL)
	if err != nil {
		ck = ""
	}
	cache[hostKey] = ck
	return ck
}

func (s *Scheduler) handleChallenge(ctx context.Context, src model.Source, plat model.Platform, kind adapters.ChallengeKind, reason string) (int, error) {
	switch kind {
	case adapters.ChallengeLogin:
		if reason == "" {
			reason = fmt.Sprintf("%s login required", platformDisplayName(src.Platform))
		}
		_ = s.store.UpdatePlatformStatus(ctx, src.Platform, model.StatusNeedsLogin, reason, nil, false)
		_, _ = s.store.RecordSystemEvent(ctx, model.SystemEvent{
			Level:     "warn",
			Platform:  src.Platform,
			Kind:      model.StatusNeedsLogin,
			DedupeKey: "needs_login:" + src.Platform,
			Title:     "Log in to " + platformDisplayName(src.Platform),
			Message:   reason,
			ActionURL: "/browser",
		})
		s.recordSourceFailure(ctx, src, reason)
		return 0, fmt.Errorf("%s needs login: %s", src.Platform, reason)

	case adapters.ChallengeRateLimited:
		if reason == "" {
			reason = fmt.Sprintf("%s rate limited", platformDisplayName(src.Platform))
		}
		cooldown := rateLimitCooldown(plat.ConsecutiveErrors)
		cooldownUntil := s.now().Add(cooldown)
		_ = s.store.UpdatePlatformStatus(ctx, src.Platform, model.StatusRateLimited, reason, &cooldownUntil, false)
		if plat.ConsecutiveErrors >= 1 {
			_, _ = s.store.RecordSystemEvent(ctx, model.SystemEvent{
				Level:     "warn",
				Platform:  src.Platform,
				Kind:      model.StatusRateLimited,
				DedupeKey: "rate_limited:" + src.Platform,
				Title:     platformDisplayName(src.Platform) + " rate limited",
				Message:   reason,
				ActionURL: "/debug",
			})
		}
		now := s.now()
		_ = s.store.RecordSourcePoll(ctx, src.ID, now, cooldownUntil, reason, 0)
		return 0, fmt.Errorf("%s rate limited: %s", src.Platform, reason)
	default:
		return 0, nil
	}
}

func (s *Scheduler) recordSourceFailure(ctx context.Context, src model.Source, errMsg string) {
	now := s.now()
	nextPoll := computeNextPoll(now, src.IntervalMinSec, src.IntervalMaxSec)
	_ = s.store.RecordSourcePoll(ctx, src.ID, now, nextPoll, errMsg, 0)
}

func (s *Scheduler) sleepInterruptible(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		if s.ActiveVNC() > 0 {
			return errVNCPaused
		}
		return ctx.Err()
	}

	s.pauseMu.Lock()
	wakeCh := s.vncWakeCh
	s.pauseMu.Unlock()

	if s.ActiveVNC() > 0 {
		return errVNCPaused
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wakeCh:
		return errVNCPaused
	case <-timer.C:
		if s.ActiveVNC() > 0 {
			return errVNCPaused
		}
		return nil
	}
}

func detectStatusChallenge(adapter adapters.Adapter, platform string, resps []cdp.CapturedResponse) (adapters.ChallengeKind, string) {
	for _, r := range resps {
		if !isPlatformChallengeURL(adapter, platform, r.URL) {
			continue
		}
		if r.Status == http.StatusUnauthorized || r.Status == http.StatusForbidden {
			return adapters.ChallengeLogin, fmt.Sprintf("%s HTTP %d on %s", platformDisplayName(platform), r.Status, r.URL)
		}
	}
	for _, r := range resps {
		if !isPlatformChallengeURL(adapter, platform, r.URL) {
			continue
		}
		if r.Status == http.StatusTooManyRequests {
			return adapters.ChallengeRateLimited, fmt.Sprintf("%s HTTP 429 rate limited on %s", platformDisplayName(platform), r.URL)
		}
	}
	return adapters.ChallengeNone, ""
}

func isPlatformChallengeURL(adapter adapters.Adapter, platform, rawURL string) bool {
	if adapter != nil && adapter.MatchResponse(rawURL, "application/json", http.StatusOK) {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case model.PlatformX:
		return matchesDomain(host, "x.com") || matchesDomain(host, "twitter.com")
	case model.PlatformThreads:
		return matchesDomain(host, "threads.com") || matchesDomain(host, "threads.net")
	case model.PlatformLinkedIn:
		return matchesDomain(host, "linkedin.com")
	default:
		return false
	}
}

func matchesDomain(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func rateLimitCooldown(consecutiveErrors int) time.Duration {
	switch {
	case consecutiveErrors <= 0:
		return 30 * time.Minute
	case consecutiveErrors == 1:
		return 2 * time.Hour
	default:
		return 6 * time.Hour
	}
}

func computeNextPoll(now time.Time, minSec, maxSec int) time.Time {
	if minSec <= 0 {
		minSec = 900
	}
	if maxSec < minSec {
		maxSec = minSec
	}
	delaySec := minSec
	if maxSec > minSec {
		delaySec += rand.IntN(maxSec - minSec + 1)
	}
	return now.Add(time.Duration(delaySec) * time.Second)
}

func randomPause(minPause, maxPause time.Duration) time.Duration {
	if maxPause <= minPause {
		return minPause
	}
	span := maxPause - minPause
	return minPause + time.Duration(rand.Int64N(int64(span)+1))
}

func platformDisplayName(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case model.PlatformX:
		return "X"
	case model.PlatformThreads:
		return "Threads"
	case model.PlatformLinkedIn:
		return "LinkedIn"
	default:
		if p == "" {
			return "Platform"
		}
		return p
	}
}
