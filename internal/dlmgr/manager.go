// Package dlmgr runs several downloads at a time through Chrome's download
// manager and attributes every download to the request that caused it.
//
// Chrome writes each download to <Dir>/<GUID> (Browser.setDownloadBehavior
// allowAndName) and reports it with downloadWillBegin / downloadProgress
// events. The manager registers the URL it is about to trigger, then binds the
// GUID of the downloadWillBegin whose URL matches. It never attributes by
// order: an event that matches no pending request, or more than one, is
// cancelled and its file removed.
package dlmgr

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/rs/zerolog"
)

var (
	// ErrStartTimeout: Chrome never reported the download after the trigger.
	ErrStartTimeout = errors.New("download did not start")
	// ErrStalled: the download began but received no new bytes in time.
	ErrStalled = errors.New("download stalled")
	// ErrInterrupted: Chrome cancelled or interrupted the download (this is
	// also how HTTP errors on the download request surface).
	ErrInterrupted = errors.New("download interrupted by the browser")
	// ErrBadFile: the completed file is empty or does not have the announced size.
	ErrBadFile = errors.New("downloaded file is empty or has the wrong size")
	// ErrInFlight: another fetch of the same resource is already waiting for
	// its download to begin, so events could not be told apart.
	ErrInFlight = errors.New("same download already in flight")
	// ErrClosed: the manager was closed.
	ErrClosed = errors.New("download manager closed")
)

// Trigger makes Chrome start downloading url. slot identifies the helper tab
// the fetch owns (0..Slots-1); no two concurrent fetches share a slot. It
// returns once the request was issued, not when the download ends.
type Trigger func(ctx context.Context, slot int, url string) error

// CancelFunc cancels the Chrome download with this GUID.
type CancelFunc func(ctx context.Context, guid string) error

// Config configures a Manager.
type Config struct {
	Dir          string        // where Chrome writes <GUID> files (the download tmp dir)
	Slots        int           // concurrent downloads (default 4)
	StartTimeout time.Duration // trigger to downloadWillBegin (default 60s)
	StallTimeout time.Duration // no new bytes for this long cancels the download (default 60s)
	// After BackoffAfter consecutive failed fetches (default 3), each new
	// fetch first waits BackoffBase, doubling per further failure up to BackoffMax.
	BackoffAfter int
	BackoffBase  time.Duration // default 2s
	BackoffMax   time.Duration // default 60s
	Trigger      Trigger
	Cancel       CancelFunc
	// OnClose, if set, runs once from Close (e.g. to close helper tabs).
	OnClose func()
	Logger  zerolog.Logger
}

// Result is a completed download, waiting in the tmp dir.
type Result struct {
	GUID              string
	SuggestedFilename string // as announced by Chrome (content-disposition)
	Path              string // <Dir>/<GUID>
	Bytes             int64
}

type state int

const (
	statePending state = iota
	stateBegun
	stateCompleted
	stateCanceled
)

type download struct {
	url    string
	notify chan struct{}
	// below guarded by Manager.mu
	state     state
	guid      string
	suggested string
	received  int64
	total     int64
}

type earlyEvent struct {
	state    state
	received int64
	total    int64
	at       time.Time
}

// Manager is safe for concurrent use. Feed it Chrome's browser events with
// HandleEvent.
type Manager struct {
	cfg   Config
	slots chan int

	mu       sync.Mutex
	pending  map[*download]struct{} // triggered, no downloadWillBegin matched yet
	byGUID   map[string]*download   // bound and not yet finished
	early    map[string]earlyEvent  // progress seen before its downloadWillBegin
	dead     map[string]struct{}    // GUIDs we cancelled: remove their file when Chrome reports the end
	finished map[string]struct{}    // GUIDs handed to the caller: ignore late events
	closed   bool
	failures int // consecutive failed fetches
}

const earlyTTL = 30 * time.Second

// New creates a Manager. cfg.Dir, cfg.Trigger and cfg.Cancel are required.
func New(cfg Config) *Manager {
	if cfg.Slots <= 0 {
		cfg.Slots = 4
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 60 * time.Second
	}
	if cfg.StallTimeout <= 0 {
		cfg.StallTimeout = 60 * time.Second
	}
	if cfg.BackoffAfter <= 0 {
		cfg.BackoffAfter = 3
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = 2 * time.Second
	}
	if cfg.BackoffMax <= 0 {
		cfg.BackoffMax = 60 * time.Second
	}
	m := &Manager{
		cfg:      cfg,
		slots:    make(chan int, cfg.Slots),
		pending:  map[*download]struct{}{},
		byGUID:   map[string]*download{},
		early:    map[string]earlyEvent{},
		dead:     map[string]struct{}{},
		finished: map[string]struct{}{},
	}
	for i := 0; i < cfg.Slots; i++ {
		m.slots <- i
	}
	return m
}

// Slots returns the number of concurrent downloads.
func (m *Manager) Slots() int { return m.cfg.Slots }

// Fetch triggers the download of url and blocks until Chrome completed it,
// returning the file in the tmp dir. On any error nothing is left in the tmp
// dir and the Chrome download is cancelled. The caller owns the file of a
// successful Result (see Discard).
func (m *Manager) Fetch(ctx context.Context, rawURL string) (Result, error) {
	if err := m.backoff(ctx); err != nil {
		return Result{}, err
	}
	var slot int
	select {
	case slot = <-m.slots:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	defer func() { m.slots <- slot }()

	res, err := m.fetch(ctx, slot, rawURL)
	m.mu.Lock()
	if err == nil {
		m.failures = 0
	} else if ctx.Err() == nil && !errors.Is(err, ErrClosed) {
		m.failures++
	}
	m.mu.Unlock()
	return res, err
}

func (m *Manager) backoff(ctx context.Context) error {
	m.mu.Lock()
	n := m.failures - m.cfg.BackoffAfter
	m.mu.Unlock()
	if n < 0 {
		return nil
	}
	delay := m.cfg.BackoffBase
	for i := 0; i < n && delay < m.cfg.BackoffMax; i++ {
		delay *= 2
	}
	delay = min(delay, m.cfg.BackoffMax)
	m.cfg.Logger.Warn().Dur("delay", delay).Int("failures", n+m.cfg.BackoffAfter).Msg("download manager backing off after consecutive failures")
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) fetch(ctx context.Context, slot int, rawURL string) (Result, error) {
	d := &download{url: rawURL, notify: make(chan struct{}, 1)}
	if err := m.register(d); err != nil {
		return Result{}, err
	}

	tctx, cancel := context.WithTimeout(ctx, m.cfg.StartTimeout)
	err := m.cfg.Trigger(tctx, slot, rawURL)
	cancel()
	if err != nil {
		m.abort(d)
		return Result{}, fmt.Errorf("trigger download: %w", err)
	}

	timer := time.NewTimer(m.cfg.StartTimeout)
	defer timer.Stop()
	began := false
	lastReceived := int64(-1)
	for {
		snap, closed := m.snapshot(d)
		if closed {
			m.abort(d)
			return Result{}, ErrClosed
		}
		switch snap.state {
		case stateCompleted:
			return m.finish(d, snap)
		case stateCanceled:
			m.forget(d, false)
			m.removeFile(snap.guid)
			return Result{}, fmt.Errorf("%w (%s)", ErrInterrupted, snap.suggested)
		case stateBegun:
			if !began || snap.received > lastReceived {
				began = true
				lastReceived = snap.received
				timer.Reset(m.cfg.StallTimeout)
			}
		}
		select {
		case <-ctx.Done():
			m.abort(d)
			return Result{}, ctx.Err()
		case <-d.notify:
		case <-timer.C:
			if snap2, _ := m.snapshot(d); snap2.state == stateCompleted {
				return m.finish(d, snap2)
			}
			m.abort(d)
			if began {
				return Result{}, fmt.Errorf("%w (%d bytes received, none for %s)", ErrStalled, lastReceived, m.cfg.StallTimeout)
			}
			return Result{}, fmt.Errorf("%w within %s", ErrStartTimeout, m.cfg.StartTimeout)
		}
	}
}

// Discard removes the tmp file of a Result the caller does not want.
func (m *Manager) Discard(r Result) {
	if r.Path != "" {
		_ = os.Remove(r.Path)
	}
}

func (m *Manager) register(d *download) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	for p := range m.pending {
		if matchURL(p.url, d.url) {
			return ErrInFlight
		}
	}
	m.pending[d] = struct{}{}
	return nil
}

type snapshot struct {
	state     state
	guid      string
	suggested string
	received  int64
	total     int64
}

func (m *Manager) snapshot(d *download) (snapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return snapshot{d.state, d.guid, d.suggested, d.received, d.total}, m.closed
}

// forget drops d from the tables; markFinished keeps its GUID so late events
// for a file handed to the caller are ignored.
func (m *Manager) forget(d *download, markFinished bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pending, d)
	if d.guid != "" {
		delete(m.byGUID, d.guid)
		if markFinished {
			if len(m.finished) > 10000 {
				m.finished = map[string]struct{}{}
			}
			m.finished[d.guid] = struct{}{}
		}
	}
}

func (m *Manager) finish(d *download, s snapshot) (Result, error) {
	path := filepath.Join(m.cfg.Dir, s.guid)
	st, err := os.Stat(path)
	if err != nil {
		m.forget(d, false)
		return Result{}, fmt.Errorf("%w: %v", ErrBadFile, err)
	}
	if st.Size() == 0 || (s.total > 0 && st.Size() != s.total) {
		m.forget(d, false)
		_ = os.Remove(path)
		return Result{}, fmt.Errorf("%w: %d bytes on disk, %d announced", ErrBadFile, st.Size(), s.total)
	}
	m.forget(d, true)
	return Result{GUID: s.guid, SuggestedFilename: s.suggested, Path: path, Bytes: st.Size()}, nil
}

// abort gives up on d: the Chrome download (if it began) is cancelled and its
// file removed; a download that begins later is cancelled as unattributable.
func (m *Manager) abort(d *download) {
	m.mu.Lock()
	delete(m.pending, d)
	guid := d.guid
	if guid != "" {
		delete(m.byGUID, guid)
		m.dead[guid] = struct{}{}
	}
	m.mu.Unlock()
	if guid != "" {
		m.cancelAndRemove(guid)
	}
}

func (m *Manager) cancelAndRemove(guid string) {
	if m.cfg.Cancel != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := m.cfg.Cancel(ctx, guid); err != nil {
			m.cfg.Logger.Debug().Err(err).Str("guid", guid).Msg("cancel download")
		}
		cancel()
	}
	m.removeFile(guid)
}

func (m *Manager) removeFile(guid string) {
	if guid != "" {
		_ = os.Remove(filepath.Join(m.cfg.Dir, guid))
	}
}

// HandleEvent consumes Chrome browser events; other event types are ignored.
// It never blocks, so it can be called from chromedp.ListenBrowser.
func (m *Manager) HandleEvent(ev any) {
	switch e := ev.(type) {
	case *browser.EventDownloadWillBegin:
		m.onBegin(e.GUID, e.URL, e.SuggestedFilename)
	case *browser.EventDownloadProgress:
		var s state
		switch e.State {
		case browser.DownloadProgressStateCompleted:
			s = stateCompleted
		case browser.DownloadProgressStateCanceled:
			s = stateCanceled
		default:
			s = stateBegun
		}
		m.onProgress(e.GUID, s, int64(e.ReceivedBytes), int64(e.TotalBytes))
	}
}

func (m *Manager) onBegin(guid, rawURL, suggested string) {
	if suggested == "downloads.html" {
		return // Chrome's own downloads page
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if _, ok := m.byGUID[guid]; ok {
		m.mu.Unlock()
		return
	}
	if _, ok := m.finished[guid]; ok {
		m.mu.Unlock()
		return
	}
	var match *download
	n := 0
	for p := range m.pending {
		if matchURL(p.url, rawURL) {
			match = p
			n++
		}
	}
	if n != 1 {
		m.dead[guid] = struct{}{}
		m.mu.Unlock()
		m.cfg.Logger.Warn().Str("guid", guid).Int("candidates", n).Str("url", redact(rawURL)).
			Msg("download matches no single pending request, cancelling it")
		go m.cancelAndRemove(guid)
		return
	}
	delete(m.pending, match)
	match.guid = guid
	match.suggested = suggested
	match.state = stateBegun
	m.byGUID[guid] = match
	if ev, ok := m.early[guid]; ok {
		delete(m.early, guid)
		applyProgress(match, ev.state, ev.received, ev.total)
	}
	signal(match)
	m.mu.Unlock()
}

func (m *Manager) onProgress(guid string, s state, received, total int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	if d, ok := m.byGUID[guid]; ok {
		applyProgress(d, s, received, total)
		signal(d)
		return
	}
	if _, ok := m.finished[guid]; ok {
		return
	}
	if _, ok := m.dead[guid]; ok {
		if s == stateCompleted || s == stateCanceled {
			delete(m.dead, guid)
			m.removeFile(guid)
		}
		return
	}
	// Progress for a GUID whose downloadWillBegin we have not seen (yet).
	prev, had := m.early[guid]
	if had && (prev.state == stateCompleted || prev.state == stateCanceled) {
		return
	}
	now := time.Now()
	m.early[guid] = earlyEvent{state: s, received: received, total: total, at: now}
	for g, ev := range m.early {
		if now.Sub(ev.at) > earlyTTL {
			delete(m.early, g)
			if ev.state == stateCompleted || ev.state == stateCanceled {
				m.removeFile(g)
			}
		}
	}
}

func applyProgress(d *download, s state, received, total int64) {
	if d.state == stateCompleted || d.state == stateCanceled {
		return
	}
	d.state = s
	if received > d.received {
		d.received = received
	}
	if total > 0 {
		d.total = total
	}
}

func signal(d *download) {
	select {
	case d.notify <- struct{}{}:
	default:
	}
}

// Close cancels every active download, removes their files and stops
// processing events. It is idempotent.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	var guids []string
	for g, d := range m.byGUID {
		guids = append(guids, g)
		signal(d)
	}
	for g, ev := range m.early {
		if ev.state == stateCompleted || ev.state == stateCanceled {
			m.removeFile(g)
		}
	}
	for d := range m.pending {
		signal(d)
	}
	m.mu.Unlock()
	for _, g := range guids {
		m.cancelAndRemove(g)
	}
	if m.cfg.OnClose != nil {
		m.cfg.OnClose()
	}
}

// matchURL reports whether a download that Chrome announces for got belongs to
// a request for requested. Chrome reports the URL after redirects, so besides
// an exact match (query and fragment ignored) the opaque media token, the last
// path segment before any "=size-flags" suffix, may match when it is long
// enough to be unique.
func matchURL(requested, got string) bool {
	a, ta := urlKeys(requested)
	b, tb := urlKeys(got)
	if a != "" && a == b {
		return true
	}
	return ta != "" && ta == tb
}

const minTokenLen = 20

func urlKeys(raw string) (full, token string) {
	u, err := url.Parse(raw)
	if err != nil {
		return raw, ""
	}
	full = strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + u.EscapedPath()
	last := u.EscapedPath()
	if i := strings.LastIndex(last, "/"); i >= 0 {
		last = last[i+1:]
	}
	if i := strings.Index(last, "="); i >= 0 {
		last = last[:i]
	}
	if len(last) >= minTokenLen {
		token = last
	}
	return full, token
}

// redact keeps host and path length only: media URLs embed access tokens.
func redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparsable)"
	}
	return fmt.Sprintf("%s (path %d chars)", u.Host, len(u.Path))
}
