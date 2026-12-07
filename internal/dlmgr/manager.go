// Package dlmgr runs several downloads at a time through Chrome's download
// manager and attributes every download to the request that caused it.
//
// Chrome writes each download to <Dir>/<GUID> (Browser.setDownloadBehavior
// allowAndName) and reports it with downloadWillBegin / downloadProgress
// events. The manager registers the URL it is about to trigger, then binds the
// GUID of the downloadWillBegin that matches it. It never attributes by order:
// an event that matches no pending request, or more than one, is cancelled and
// its file removed. A matched download must also announce the file name the
// caller expects, otherwise it is cancelled and the fetch fails.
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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/rs/zerolog"
	"golang.org/x/text/unicode/norm"

	"github.com/spraot/gphotos-cdp/internal/gperr"
)

var (
	// ErrStartTimeout: Chrome never reported the download after the trigger
	// (or the trigger itself failed or timed out).
	ErrStartTimeout = errors.New("download did not start")
	// ErrStalled: the download began but received no new bytes in time, or
	// fewer than MinBytesPerWindow in a whole window.
	ErrStalled = errors.New("download stalled")
	// ErrInterrupted: Chrome cancelled or interrupted the download (this is
	// also how HTTP errors on the download request surface).
	ErrInterrupted = errors.New("download interrupted by the browser")
	// ErrBadFile: the completed file is empty or does not have the announced size.
	ErrBadFile = errors.New("downloaded file is empty or has the wrong size")
	// ErrSizeMismatch: the completed file does not have the size the source announced.
	ErrSizeMismatch = errors.New("downloaded file does not have the expected size")
	// ErrNameMismatch: Chrome announced another file name than the expected one.
	ErrNameMismatch = errors.New("downloaded file name is not the expected one")
	// ErrInFlight: another fetch of the same resource is already waiting for
	// its download to begin, so events could not be told apart.
	ErrInFlight = errors.New("same download already in flight")
	// ErrBadURL: the URL is not an https URL on an allowed Google host.
	ErrBadURL = errors.New("download URL not allowed")
	// ErrClosed: the manager was closed.
	ErrClosed = errors.New("download manager closed")
)

// Trigger makes Chrome start downloading url. It returns once the request was
// issued, not when the download ends.
type Trigger func(ctx context.Context, url string) error

// CancelFunc cancels the Chrome download with this GUID.
type CancelFunc func(ctx context.Context, guid string) error

// Config configures a Manager.
type Config struct {
	Dir          string        // where Chrome writes <GUID> files (the download tmp dir)
	Slots        int           // concurrent downloads (default 4)
	StartTimeout time.Duration // trigger to downloadWillBegin (default 60s)
	// StartGate bounds how long one start (click until downloadWillBegin) may
	// keep the other starts waiting (default 15s, at most StartTimeout).
	StartGate    time.Duration
	StallTimeout time.Duration // no new bytes for this long cancels the download (default 90s)
	// MinBytesPerWindow: a download that received fewer bytes than this in a
	// whole StallTimeout window is cancelled, so a trickle cannot hold a slot
	// forever (default 1 MiB per 90 s window).
	MinBytesPerWindow int64
	// MaxDuration is a hard cap on one download, begin to end (default 60 min).
	MaxDuration time.Duration
	// PwuQuarantine: after a pwu (original of an edited item) request was aborted
	// before any download was bound to it, its slot stays unavailable this long, so
	// that a late event of the aborted request cannot be taken for the next one
	// (default 10 s).
	PwuQuarantine time.Duration
	// DiskLow, if set, reports whether the disk is almost full. It is read when
	// Chrome interrupts a download, before the partial file is removed (removing it
	// frees space and would hide the cause).
	DiskLow func() bool
	// ConfirmStop, if set, is asked when a child frame navigates to what looks like
	// a sign-in or block page: it re-checks the main tab and the session and returns
	// the stop error (gperr.ErrSignedOut / ErrBlocked) if one confirms, nil
	// otherwise. Without it such a navigation is never a trip; main-frame
	// navigations always are.
	ConfirmStop func(context.Context) error
	// After BackoffAfter consecutive failed fetches (default 3), each new
	// fetch first waits BackoffBase, doubling per further failure up to BackoffMax.
	BackoffAfter int
	BackoffBase  time.Duration // default 2s
	BackoffMax   time.Duration // default 60s
	Trigger      Trigger
	Cancel       CancelFunc
	// OnClose, if set, runs once from Close.
	OnClose func()
	Logger  zerolog.Logger
}

// Request describes one download.
type Request struct {
	URL string
	// ExpectName is the file name Chrome must announce (content-disposition),
	// compared after NFC normalisation and tolerating Chrome's replacement of
	// characters by '_'. Empty disables the check.
	ExpectName string
	// AnyExt ignores the extension in that comparison (an edited photo may
	// come in another format than the original).
	AnyExt bool
	// AltName is a second name Chrome may announce instead of ExpectName,
	// compared the same way but with AltAnyExt for the extension (a motion photo
	// comes as a zip, or as the photo alone with the video inside it). Empty: none.
	AltName   string
	AltAnyExt bool
	// ExpectSize is the exact size in bytes of the file; 0 disables the check. It is
	// not applied to a file accepted under another extension (AnyExt: a converted
	// file) or under AltName.
	ExpectSize int64
	// AllowUnnamed accepts a download Chrome announces as "download" (the response
	// named no file it could use), only with ExpectSize set: the size is then the check.
	AllowUnnamed bool
	// NeedTotal: the server must announce the file's length (Chrome then checks the
	// bytes received against it). For a file whose exact size is not known, so that a
	// short file is never published.
	NeedTotal bool
}

// unnamed is the name Chrome announces when the response gives none it can use.
func unnamed(suggested string) bool { return suggested == "" || suggested == "download" }

// acceptName is the begin-time name check of a request.
func (r Request) acceptName(suggested string) bool {
	switch {
	case r.ExpectName == "":
		return true
	case namesMatch(r.ExpectName, suggested, r.AnyExt):
		return true
	case r.AltName != "" && namesMatch(r.AltName, suggested, r.AltAnyExt):
		return true
	}
	return r.AllowUnnamed && r.ExpectSize > 0 && unnamed(suggested)
}

// sizeToCheck is the size the completed file must have: ExpectSize, unless the file
// was accepted as a converted one (another extension) or under AltName.
func (r Request) sizeToCheck(suggested string) int64 {
	if r.ExpectSize <= 0 || r.ExpectName == "" || unnamed(suggested) {
		return r.ExpectSize
	}
	// the same name, the extension's case aside (IMG_1.JPG announced as IMG_1.jpg)
	if !namesMatch(r.ExpectName, suggested, true) || !strings.EqualFold(filepath.Ext(r.ExpectName), filepath.Ext(suggested)) {
		return 0
	}
	return r.ExpectSize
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
	stateMismatch
)

type download struct {
	req    Request
	pwu    bool // the original of an edited item: redirects to rd-pwu/<other token>
	notify chan struct{}
	// below guarded by Manager.mu
	state     state
	guid      string
	suggested string
	received  int64
	total     int64
	aborted   bool // given up on by its fetch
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
	slots chan struct{}
	// startMu serialises "click -> downloadWillBegin": a second anchor click in
	// the same frame cancels a navigation that has not committed yet (the
	// download is silently lost).
	startMu sync.Mutex
	pwu     chan struct{} // at most one pwu request in flight: its redirect target is matched by pattern

	mu       sync.Mutex
	pending  map[*download]struct{} // triggered, no downloadWillBegin matched yet
	byGUID   map[string]*download   // bound and not yet finished
	early    map[string]earlyEvent  // progress seen before its downloadWillBegin
	dead     map[string]time.Time   // GUIDs we cancelled: remove their file when Chrome reports the end
	finished map[string]struct{}    // GUIDs handed to the caller: ignore late events
	closed   bool
	failures int          // consecutive failed fetches
	activity atomic.Int64 // bumped by every browser event
	tripErr  error        // a stop page was seen (sign-in, captcha...): everything ends with it
}

const (
	earlyTTL = 30 * time.Second
	deadTTL  = 10 * time.Minute
	mapCap   = 1000
)

// New creates a Manager. cfg.Dir, cfg.Trigger and cfg.Cancel are required.
func New(cfg Config) *Manager {
	if cfg.Slots <= 0 {
		cfg.Slots = 4
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 60 * time.Second
	}
	if cfg.StallTimeout <= 0 {
		cfg.StallTimeout = 90 * time.Second
	}
	if cfg.StartGate <= 0 {
		cfg.StartGate = 15 * time.Second
	}
	if cfg.MinBytesPerWindow <= 0 {
		cfg.MinBytesPerWindow = 1 << 20
	}
	if cfg.MaxDuration <= 0 {
		cfg.MaxDuration = 60 * time.Minute
	}
	if cfg.PwuQuarantine <= 0 {
		cfg.PwuQuarantine = 10 * time.Second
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
		slots:    make(chan struct{}, cfg.Slots),
		pwu:      make(chan struct{}, 1),
		pending:  map[*download]struct{}{},
		byGUID:   map[string]*download{},
		early:    map[string]earlyEvent{},
		dead:     map[string]time.Time{},
		finished: map[string]struct{}{},
	}
	return m
}

// Activity counts the browser download events seen so far; a value that stops
// changing means no bytes are moving.
func (m *Manager) Activity() int64 { return m.activity.Load() }

// Trip records a stop condition (gperr.ErrSignedOut / ErrBlocked, seen in a
// navigation of the page): every running and later fetch ends with it. The
// first error wins.
func (m *Manager) Trip(err error) {
	m.mu.Lock()
	if m.tripErr == nil {
		m.tripErr = err
	}
	all := make([]*download, 0, len(m.pending)+len(m.byGUID))
	for d := range m.pending {
		all = append(all, d)
	}
	for _, d := range m.byGUID {
		all = append(all, d)
	}
	m.mu.Unlock()
	for _, d := range all {
		signal(d)
	}
}

func (m *Manager) tripped() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tripErr
}

// Slots returns the number of concurrent downloads.
func (m *Manager) Slots() int { return m.cfg.Slots }

// ValidateDownloadURL accepts only https URLs without user info or port on
// *.googleusercontent.com, *.usercontent.google.com or lh3.google.com. URLs come from parsed network
// responses and end up in a page click: nothing else may get through.
func ValidateDownloadURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: unparsable", ErrBadURL)
	}
	if u.Scheme != "https" || u.Opaque != "" {
		return fmt.Errorf("%w: scheme %q", ErrBadURL, u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("%w: user info", ErrBadURL)
	}
	if u.Port() != "" {
		return fmt.Errorf("%w: port", ErrBadURL)
	}
	if !allowedHost(u.Hostname()) {
		return fmt.Errorf("%w: host %q", ErrBadURL, u.Hostname())
	}
	return nil
}

func allowedHost(h string) bool {
	h = strings.ToLower(h)
	return h == "lh3.google.com" || strings.HasSuffix(h, ".googleusercontent.com") ||
		strings.HasSuffix(h, ".usercontent.google.com") // photos.fife.usercontent.google.com: the host of the photo base URLs
}

// isPwuRequest: lh3.google.com/pwu/<token> redirects to
// <host>.googleusercontent.com/rd-pwu/<another token>=..., so the event URL
// cannot be compared with the request.
func isPwuRequest(u *url.URL) bool {
	return strings.EqualFold(u.Hostname(), "lh3.google.com") && strings.HasPrefix(u.EscapedPath(), "/pwu/")
}

func isRdPwu(u *url.URL) bool {
	return strings.HasSuffix(strings.ToLower(u.Hostname()), ".googleusercontent.com") && strings.HasPrefix(u.EscapedPath(), "/rd-pwu/")
}

// sameResource compares scheme, host and path (query and fragment ignored).
func sameResource(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host) && a.EscapedPath() == b.EscapedPath()
}

func (d *download) matches(ev *url.URL) bool {
	if req, err := url.Parse(d.req.URL); err == nil && sameResource(req, ev) {
		return true
	}
	return d.pwu && isRdPwu(ev)
}

// namesMatch compares the announced and the expected file name.
func namesMatch(expected, got string, anyExt bool) bool {
	e, g := norm.NFC.String(expected), norm.NFC.String(got)
	if anyExt {
		e, g = strings.TrimSuffix(e, filepath.Ext(e)), strings.TrimSuffix(g, filepath.Ext(g))
	}
	cmp := func(e, g string) bool {
		if e == g {
			return true
		}
		re, rg := []rune(e), []rune(g)
		if len(re) != len(rg) {
			return false
		}
		for i := range re {
			// Chrome replaces characters it cannot keep by '_'.
			if re[i] != rg[i] && rg[i] != '_' {
				return false
			}
		}
		return true
	}
	if cmp(e, g) {
		return true
	}
	if dec, err := url.QueryUnescape(e); err == nil && cmp(dec, g) {
		return true
	}
	return false
}

// Fetch triggers the download of req.URL and blocks until Chrome completed it,
// returning the file in the tmp dir. On any error nothing is left in the tmp
// dir and the Chrome download is cancelled. The caller owns the file of a
// successful Result (see Discard).
func (m *Manager) Fetch(ctx context.Context, req Request) (Result, error) {
	if err := ValidateDownloadURL(req.URL); err != nil {
		return Result{}, err
	}
	pu, _ := url.Parse(req.URL)
	if err := m.tripped(); err != nil {
		return Result{}, err
	}
	if err := m.backoff(ctx); err != nil {
		return Result{}, err
	}
	m.prune()
	var d *download
	if isPwuRequest(pu) {
		select {
		case m.pwu <- struct{}{}:
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
		defer func() {
			// Aborted before any download was bound to it: a late begin event of
			// this request could still arrive and be taken for the next one.
			m.mu.Lock()
			unbound := d != nil && d.guid == "" && d.aborted
			m.mu.Unlock()
			if unbound {
				time.AfterFunc(m.cfg.PwuQuarantine, func() { <-m.pwu })
				return
			}
			<-m.pwu
		}()
	}
	select {
	case m.slots <- struct{}{}:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	defer func() { <-m.slots }()

	d = &download{req: req, pwu: isPwuRequest(pu), notify: make(chan struct{}, 1)}
	res, err := m.fetch(ctx, d)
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

// startSerialised runs the trigger and holds the start gate until the browser
// reported the download (or StartGate passed): clicks that overlap lose
// downloads.
func (m *Manager) startSerialised(ctx context.Context, d *download) error {
	m.startMu.Lock()
	defer m.startMu.Unlock()
	t0 := time.Now()
	tctx, cancel := context.WithTimeout(ctx, m.cfg.StartTimeout)
	err := m.cfg.Trigger(tctx, d.req.URL)
	cancel()
	if err != nil {
		return err
	}
	triggered := time.Since(t0)
	defer func() {
		m.cfg.Logger.Debug().Dur("trigger", triggered.Round(time.Millisecond)).Dur("start", time.Since(t0).Round(time.Millisecond)).
			Str("url", redact(d.req.URL)).Msg("download start")
	}()
	gate := min(m.cfg.StartGate, m.cfg.StartTimeout)
	timer := time.NewTimer(gate)
	defer timer.Stop()
	for {
		if snap, closed := m.snapshot(d); closed || snap.state != statePending || m.tripped() != nil {
			return nil
		}
		select {
		case <-d.notify:
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

func (m *Manager) fetch(ctx context.Context, d *download) (Result, error) {
	req := d.req
	if err := m.register(d); err != nil {
		return Result{}, err
	}

	err := m.startSerialised(ctx, d)
	if err != nil {
		m.abort(d)
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if errors.Is(err, gperr.ErrSignedOut) || errors.Is(err, gperr.ErrBlocked) {
			return Result{}, err
		}
		// A trigger that failed or timed out while the run is alive is a
		// failure of this download, not of the run: no %w on the cause.
		return Result{}, fmt.Errorf("%w: trigger: %v", ErrStartTimeout, err)
	}

	timer := time.NewTimer(m.cfg.StartTimeout)
	defer timer.Stop()
	began := false
	lastReceived := int64(-1)
	var windowStart time.Time
	var windowBytes int64
	maxTimer := time.NewTimer(m.cfg.MaxDuration)
	defer maxTimer.Stop()
	for {
		snap, closed := m.snapshot(d)
		if closed {
			m.abort(d)
			return Result{}, ErrClosed
		}
		if terr := m.tripped(); terr != nil {
			m.abort(d)
			return Result{}, terr
		}
		switch snap.state {
		case stateCompleted:
			return m.finish(d, snap)
		case stateCanceled:
			m.forget(d, false)
			low := m.cfg.DiskLow != nil && m.cfg.DiskLow() // before the partial file is removed
			m.removeFile(snap.guid)
			if low {
				return Result{}, fmt.Errorf("%w (%s): the disk is almost full: %w", ErrInterrupted, snap.suggested, syscall.ENOSPC)
			}
			return Result{}, fmt.Errorf("%w (%s)", ErrInterrupted, snap.suggested)
		case stateMismatch:
			m.abort(d)
			return Result{}, fmt.Errorf("%w: announced %q, expected %q", ErrNameMismatch, snap.suggested, req.ExpectName)
		case stateBegun:
			if !began {
				began = true
				windowStart, windowBytes = time.Now(), snap.received
			}
			if snap.received > lastReceived {
				lastReceived = snap.received
				timer.Reset(m.cfg.StallTimeout)
			}
			if time.Since(windowStart) >= m.cfg.StallTimeout {
				if snap.received-windowBytes < m.cfg.MinBytesPerWindow {
					m.abort(d)
					return Result{}, fmt.Errorf("%w (only %d bytes in the last %s)", ErrStalled, snap.received-windowBytes, m.cfg.StallTimeout)
				}
				windowStart, windowBytes = time.Now(), snap.received
			}
		}
		select {
		case <-ctx.Done():
			m.abort(d)
			return Result{}, ctx.Err()
		case <-d.notify:
		case <-maxTimer.C:
			if snap2, _ := m.snapshot(d); snap2.state == stateCompleted {
				return m.finish(d, snap2)
			}
			m.abort(d)
			return Result{}, fmt.Errorf("%w (download exceeded %s)", ErrStalled, m.cfg.MaxDuration)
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
		if pu, err := url.Parse(d.req.URL); err == nil && p.matches(pu) {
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
	if d.req.NeedTotal && s.total <= 0 {
		m.forget(d, false)
		_ = os.Remove(path)
		return Result{}, fmt.Errorf("%w: no length announced, %d bytes on disk", ErrBadFile, st.Size())
	}
	if want := d.req.sizeToCheck(s.suggested); want > 0 && st.Size() != want {
		m.forget(d, false)
		_ = os.Remove(path)
		return Result{}, fmt.Errorf("%w: %d bytes on disk, %d expected", ErrSizeMismatch, st.Size(), want)
	}
	m.forget(d, true)
	return Result{GUID: s.guid, SuggestedFilename: s.suggested, Path: path, Bytes: st.Size()}, nil
}

// abort gives up on d: the Chrome download (if it began) is cancelled and its
// file removed; a download that begins later is cancelled as unattributable.
func (m *Manager) abort(d *download) {
	m.mu.Lock()
	delete(m.pending, d)
	d.aborted = true
	guid := d.guid
	if guid != "" {
		delete(m.byGUID, guid)
		m.dead[guid] = time.Now()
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

// prune bounds the bookkeeping maps: entries whose terminal event never came
// are dropped by age, and by count as a last resort.
func (m *Manager) prune() {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for g, ev := range m.early {
		if now.Sub(ev.at) > earlyTTL || len(m.early) > mapCap {
			delete(m.early, g)
			if ev.state == stateCompleted || ev.state == stateCanceled {
				m.removeFile(g)
			}
		}
	}
	for g, at := range m.dead {
		if now.Sub(at) > deadTTL || len(m.dead) > mapCap {
			delete(m.dead, g)
			m.removeFile(g)
		}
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
	m.activity.Add(1)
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
	evURL, perr := url.Parse(rawURL)
	hostOK := perr == nil && evURL.Scheme == "https" && allowedHost(evURL.Hostname())
	if hostOK {
		for p := range m.pending {
			if p.matches(evURL) {
				match = p
				n++
			}
		}
	}
	if n != 1 {
		m.dead[guid] = time.Now()
		m.mu.Unlock()
		m.cfg.Logger.Warn().Str("guid", guid).Int("candidates", n).Bool("host_allowed", hostOK).Str("url", redact(rawURL)).
			Msg("download matches no single pending request, cancelling it")
		go m.cancelAndRemove(guid)
		return
	}
	delete(m.pending, match)
	match.guid = guid
	match.suggested = suggested
	match.state = stateBegun
	if !match.req.acceptName(suggested) {
		match.state = stateMismatch // the waiting fetch cancels it and fails
	}
	m.byGUID[guid] = match
	if ev, ok := m.early[guid]; ok {
		delete(m.early, guid)
		applyProgress(match, ev.state, ev.received, ev.total)
	}
	signal(match)
	m.mu.Unlock()
}

func (m *Manager) onProgress(guid string, s state, received, total int64) {
	m.activity.Add(1)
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
	m.early[guid] = earlyEvent{state: s, received: received, total: total, at: time.Now()}
}

func applyProgress(d *download, s state, received, total int64) {
	if d.state == stateCompleted || d.state == stateCanceled || d.state == stateMismatch {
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

// redact keeps host and path length only: media URLs embed access tokens.
func redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparsable)"
	}
	return fmt.Sprintf("%s (%s, path %d chars)", u.Host, u.Scheme, len(u.Path))
}
