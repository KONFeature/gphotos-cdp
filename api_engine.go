package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/rs/zerolog/log"

	"github.com/spraot/gphotos-cdp/internal/dlmgr"
	"github.com/spraot/gphotos-cdp/internal/engine"
	"github.com/spraot/gphotos-cdp/internal/gperr"
	"github.com/spraot/gphotos-cdp/internal/gpweb"
	gpwebcdp "github.com/spraot/gphotos-cdp/internal/gpweb/cdp"
	"github.com/spraot/gphotos-cdp/internal/websource"
)

const (
	engineAuto = "auto"
	engineAPI  = "api"
	engineDOM  = "dom"

	defaultAPIWorkers = 4
	maxAPIWorkers     = 8
)

// errAPIUnavailable marks failures to set the api engine up (as opposed to
// failures while it ran); in -engine auto they send the whole run to the DOM
// engine.
var errAPIUnavailable = errors.New("api engine unavailable")

// forceDriftEnv, when set, makes the first listing page of the api engine fail
// as schema drift. It exists to exercise the fallback to the DOM engine.
const forceDriftEnv = "GPHOTOS_CDP_FORCE_DRIFT"

// webSourceFactory builds the engine.Source over the signed-in photos.google.com
// tab of ctx (internal/gpweb). A nil factory makes the api engine report itself
// unavailable.
var webSourceFactory = func(ctx context.Context) (engine.Source, error) {
	var src engine.Source = websource.New(gpweb.New(&gpwebcdp.PageFetch{Ctx: ctx}), *archivedFlag)
	if os.Getenv(forceDriftEnv) != "" {
		src = driftSource{src}
	}
	return src, nil
}

// driftSource fails every listing page like a changed response layout would.
type driftSource struct{ engine.Source }

func (driftSource) ListPage(context.Context, string, time.Time, time.Time) ([]engine.Item, int, string, error) {
	return nil, 0, "", fmt.Errorf("%w: forced by %s", gperr.ErrSchemaDrift, forceDriftEnv)
}

// apiWorkers resolves -workers for the api engine: its default is 4, and an
// explicit value is clamped to 1..8.
func apiWorkers(explicit bool, flagValue int64) int {
	if !explicit {
		return defaultAPIWorkers
	}
	w := int(flagValue)
	if w < 1 {
		w = 1
	}
	if w > maxAPIWorkers {
		log.Warn().Msgf("-workers %d is above the maximum of %d for the api engine, using %d", flagValue, maxAPIWorkers, maxAPIWorkers)
		w = maxAPIWorkers
	}
	return w
}

// sessionCheck applies the shared stop-page classifier to the main page of ctx:
// gperr.ErrSignedOut for sign-in pages, gperr.ErrBlocked for captcha, "sorry" and
// "unusual traffic" pages. An unreadable page is not evidence of either.
func sessionCheck(ctx context.Context) error {
	st, err := readTabState(ctx)
	if err != nil {
		return nil
	}
	return gperr.ClassifyPage(st[0], st[1])
}

// fallbackCheck is sessionCheck for the decision to hand over to the DOM engine:
// an unreadable tab is an error too, because nothing says the session is fine.
func fallbackCheck(ctx context.Context) error {
	st, err := readTabState(ctx)
	if err != nil {
		return fmt.Errorf("the browser tab cannot be read: %w", err)
	}
	if err := gperr.ClassifyPage(st[0], st[1]); err != nil {
		return err
	}
	return pageLoaded(st[0])
}

// pageLoaded refuses the fallback when the tab is not on Google Photos, Chrome's
// network error page (chrome-error://) included: the DOM engine needs the same page,
// and a run started while the internet is down would otherwise blame the api.
func pageLoaded(loc string) error {
	if !strings.HasPrefix(loc, gphotosUrl+"/") && loc != gphotosUrl {
		return fmt.Errorf("the Google Photos page did not load (network down?): the tab is on %q", truncateURL(loc))
	}
	return nil
}

// truncateURL keeps the scheme, host and path of a URL for a log line.
func truncateURL(u string) string {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	if len(u) > 80 {
		u = u[:80]
	}
	return u
}

// pageChecker is the part of gpwebcdp.PageFetch that confirmStop uses.
type pageChecker interface {
	CheckPage(context.Context) error
	Session(context.Context) (gpweb.Session, error)
}

// confirmStop is asked when a child frame went to a sign-in or block page: it
// re-checks the main tab and does one session read, and returns the stop error
// (gperr.ErrSignedOut / ErrBlocked) only when one of them confirms it. Any other
// outcome, errors that are not stop errors included, is not a confirmation.
func confirmStop(ctx context.Context, pf pageChecker) error {
	err := pf.CheckPage(ctx)
	if err == nil {
		_, err = pf.Session(ctx)
	}
	var blocked *gpweb.ErrBlocked
	switch {
	case errors.As(err, &blocked):
		return fmt.Errorf("%w (confirmed: %v)", gperr.ErrBlocked, err)
	case errors.Is(err, gpweb.ErrSignedOut):
		return fmt.Errorf("%w (confirmed: %v)", gperr.ErrSignedOut, err)
	}
	return nil
}

// fallbackPageCheck is replaced by tests that have no browser.
var fallbackPageCheck = fallbackCheck

// readTabState returns the location and title of the main page of ctx.
func readTabState(ctx context.Context) ([2]string, error) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var st [2]string
	err := chromedp.Run(cctx, chromedp.Evaluate(`[location.href, document.title]`, &st))
	return st, err
}

// runAPIEngine runs -list, -albums or a sync with the api engine. ctx is the
// session window; startupCtx bounds the setup. Failures before anything ran
// wrap errAPIUnavailable.
func (s *Session) runAPIEngine(ctx, startupCtx context.Context, workers int) (engine.Summary, error) {
	var sum engine.Summary
	if err := sessionCheck(startupCtx); err != nil {
		return sum, err
	}
	if webSourceFactory == nil {
		return sum, fmt.Errorf("%w: no web source is built into this binary", errAPIUnavailable)
	}
	src, err := webSourceFactory(ctx)
	if err != nil {
		if errors.Is(err, gperr.ErrSignedOut) || errors.Is(err, gperr.ErrBlocked) {
			return sum, err
		}
		return sum, fmt.Errorf("%w: %w", errAPIUnavailable, err)
	}

	if *albumsFlag {
		_, err := engine.ListAlbums(ctx, src, os.Stdout)
		return sum, err
	}
	if *listFlag {
		_, err := engine.ListItems(ctx, engine.ListConfig{
			Source: src, Album: *albumIdFlag, From: fromDate, To: toDate, Limit: *nItemsFlag, Out: os.Stdout,
			Resolve: *resolveFlag, Logger: log.Logger,
		})
		return sum, err
	}

	// The disk check of the download manager reads the engine's own limit.
	var cfg engine.Config
	mgr, err := dlmgr.NewChrome(ctx, dlmgr.Config{
		Dir:          s.downloadDirTmp,
		Slots:        workers,
		StartTimeout: 90 * time.Second,
		StallTimeout: 90 * time.Second,
		Logger:       log.Logger,
		DiskLow:      func() bool { return engine.DiskAlmostFull(s.downloadDir, cfg.MinFreeBytes) },
		ConfirmStop:  func(c context.Context) error { return confirmStop(c, &gpwebcdp.PageFetch{Ctx: ctx}) },
	})
	if err != nil {
		return sum, fmt.Errorf("%w: %w", errAPIUnavailable, err)
	}
	defer mgr.Close()

	cfg = engine.Config{
		DownloadDir:     s.downloadDir,
		Source:          src,
		Downloader:      mgr,
		Album:           *albumIdFlag,
		From:            fromDate,
		To:              toDate,
		Limit:           *nItemsFlag,
		Workers:         workers,
		MaxFailures:     *maxFailuresFlag,
		Sidecars:        *sidecarsFlag,
		Removed:         *removedFlag,
		IncludeArchived: *archivedFlag,
		CheckSession:    sessionCheck,
		Logger:          log.Logger,
	}
	return engine.Run(ctx, cfg)
}

// handleAPIResult decides what a failed api run means. It returns true when
// the caller should continue with the DOM engine; otherwise it exits the
// process on error. The DOM engine takes over only when the api engine could
// not start, or hit schema drift before it listed or downloaded anything: after
// that, a 40k-item crawl would not be the right answer to one odd response.
func (s *Session) handleAPIResult(ctx context.Context, mode string, sum engine.Summary, err error) (fallback bool) {
	if err == nil {
		return false
	}
	fallback, err = decideFallback(ctx, mode, *listFlag || *albumsFlag, sum, err, fallbackPageCheck)
	if fallback {
		log.Error().Err(err).Msg("API ENGINE UNUSABLE, falling back to the slow DOM engine for this run")
		return true
	}
	// On the api path no error.html is written: the page holds session tokens.
	captureScreenshot(ctx, filepath.Join(s.downloadDir, "error"), false)
	if errors.Is(err, gperr.ErrSignedOut) {
		// The wrapper greps for "login failed".
		log.Fatal().Msg(signedOutMessage(err))
	}
	if errors.Is(err, gperr.ErrBlocked) {
		log.Fatal().Msgf("stopping: Google is blocking the session, not retrying: %v", err)
	}
	log.Fatal().Msgf("failure during api sync: %v", err)
	return false
}

// decideFallback applies shouldFallBack, then looks at the page again: the DOM
// engine would crawl a tab that may be on a sign-in or block page by now, so it
// never takes over when the check fails, which includes a tab that cannot be read.
// In that case the returned error wraps the check's (gperr.ErrSignedOut,
// gperr.ErrBlocked or the read error) and fallback is false.
func decideFallback(ctx context.Context, mode string, listing bool, sum engine.Summary, err error, check func(context.Context) error) (bool, error) {
	if !shouldFallBack(mode, listing, sum, err) {
		return false, err
	}
	if serr := check(ctx); serr != nil {
		return false, fmt.Errorf("%w (the api engine had failed with: %v)", serr, err)
	}
	return true, err
}

func shouldFallBack(mode string, listing bool, sum engine.Summary, err error) bool {
	nothingDone := !sum.ListingDone && sum.Downloaded == 0
	return mode == engineAuto && !listing &&
		(errors.Is(err, errAPIUnavailable) || (errors.Is(err, gperr.ErrSchemaDrift) && nothingDone))
}

// signedOutMessage starts with "login failed" and names the detection detail once.
func signedOutMessage(err error) string {
	detail := strings.TrimSpace(strings.Replace(err.Error(), gperr.ErrSignedOut.Error(), "", 1))
	detail = strings.Trim(detail, ": ")
	if detail == "" {
		return gperr.ErrSignedOut.Error()
	}
	return gperr.ErrSignedOut.Error() + " [" + detail + "]"
}
