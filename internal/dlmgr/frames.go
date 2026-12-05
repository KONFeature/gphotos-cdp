package dlmgr

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/rs/zerolog"

	"github.com/spraot/gphotos-cdp/internal/gperr"
)

// confirmTimeout bounds one confirmation of a suspicious child-frame navigation.
const confirmTimeout = 30 * time.Second

// frameWatcher turns frame navigations of the tab into Manager trips.
//
// A navigation of the main frame to a stop target trips at once. Google apps
// also load hidden accounts.google.com frames during normal use
// (RotateCookiesPage, ListAccounts, o/oauth2/iframe, bscframe...): a child frame
// is only a suspect when its path is a real sign-in, challenge or block page,
// and even then it trips only when confirm (a re-check of the main tab and one
// session read) reports a stop error. The trip is sticky, so a false positive
// would end a healthy nightly sync.
type frameWatcher struct {
	trip    func(error)
	confirm func(context.Context) error // nil: a suspect is never confirmed
	ctx     context.Context
	log     zerolog.Logger
	spawn   func(func()) // runs a confirmation; "go" in production

	mu       sync.Mutex
	mainID   cdp.FrameID
	checking atomic.Bool
}

func newFrameWatcher(ctx context.Context, mainID cdp.FrameID, trip func(error), confirm func(context.Context) error, log zerolog.Logger) *frameWatcher {
	return &frameWatcher{ctx: ctx, mainID: mainID, trip: trip, confirm: confirm, log: log, spawn: func(f func()) { go f() }}
}

func (w *frameWatcher) isMain(id cdp.FrameID) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return id != "" && id == w.mainID
}

// handle is the chromedp target listener.
func (w *frameWatcher) handle(ev any) {
	switch e := ev.(type) {
	case *page.EventFrameRequestedNavigation:
		w.navigation(w.isMain(e.FrameID), e.URL)
	case *page.EventFrameNavigated:
		if e.Frame == nil {
			return
		}
		// The main frame is the one with the tab's target id. A parentless frame
		// is not enough: an out-of-process iframe (RotateCookiesPage...) is the
		// root of its own session and may be reported without a parent. Only when
		// the target id is unknown is the first parentless frame taken as main.
		main := w.isMain(e.Frame.ID)
		if !main && e.Frame.ParentID == "" {
			w.mu.Lock()
			if w.mainID == "" {
				w.mainID, main = e.Frame.ID, true
			}
			w.mu.Unlock()
		}
		w.navigation(main, e.Frame.URL)
	}
}

func (w *frameWatcher) navigation(main bool, rawURL string) {
	if main {
		if err := navigationStop(rawURL); err != nil {
			w.trip(err)
		}
		return
	}
	err := childFrameStop(rawURL)
	if err == nil {
		w.logBenign(rawURL)
		return
	}
	if w.confirm == nil || !w.checking.CompareAndSwap(false, true) {
		return
	}
	path := pathOf(rawURL)
	w.spawn(func() {
		defer w.checking.Store(false)
		ctx, cancel := context.WithTimeout(w.ctx, confirmTimeout)
		defer cancel()
		if cerr := w.confirm(ctx); cerr != nil {
			w.trip(cerr)
			return
		}
		w.log.Warn().Str("path", path).Msg("a frame navigated to what looks like a sign-in or block page, but the main tab and the session are fine: carrying on")
	})
}

// logBenign logs, at debug level and with the path only (no query string), the
// accounts.google.* frames that are ignored, so a first nightly run shows what loads.
func (w *frameWatcher) logBenign(rawURL string) {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.HasPrefix(strings.ToLower(u.Hostname()), "accounts.google.") {
		return
	}
	w.log.Debug().Str("path", u.Path).Msg("ignoring a child frame on accounts.google.*")
}

func pathOf(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil {
		return u.Path
	}
	return ""
}

// childFrameStop classifies the navigation of a child frame: only the paths of a
// real sign-in, challenge or block page count, not any accounts.google.* page.
func childFrameStop(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	path := strings.ToLower(u.Path)
	switch {
	case strings.HasPrefix(host, "accounts.google."):
		real := (strings.Contains(path, "/servicelogin") && u.Query().Get("passive") != "true") ||
			strings.Contains(path, "/signin") ||
			strings.Contains(path, "accountchooser") ||
			strings.Contains(path, "signinchooser") ||
			strings.Contains(path, "/challenge") ||
			strings.Contains(path, "/checkcookie")
		if !real {
			return nil
		}
		return gperr.ClassifyLocation(rawURL)
	case strings.HasPrefix(host, "www.google.") && strings.HasPrefix(path, "/sorry/"):
		return gperr.ClassifyLocation(rawURL)
	}
	return nil
}
