package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/rs/zerolog/log"

	"github.com/spraot/gphotos-cdp/internal/dlmgr"
	"github.com/spraot/gphotos-cdp/internal/engine"
	"github.com/spraot/gphotos-cdp/internal/gperr"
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

// webSourceFactory builds the engine.Source over the signed-in photos.google.com
// page of ctx (internal/gpweb). It is nil until that package is integrated, in
// which case the api engine reports itself unavailable.
var webSourceFactory func(ctx context.Context) (engine.Source, error)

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

// runAPIEngine runs -list, -albums or a sync with the api engine. ctx is the
// session window; startupCtx bounds the setup.
func (s *Session) runAPIEngine(ctx, startupCtx context.Context, workers int) error {
	var location string
	if err := chromedp.Run(startupCtx, chromedp.Location(&location)); err != nil {
		return fmt.Errorf("%w: read location: %v", errAPIUnavailable, err)
	}
	if err := gperr.ClassifyLocation(location); err != nil {
		return err
	}
	if webSourceFactory == nil {
		return fmt.Errorf("%w: no web source is built into this binary", errAPIUnavailable)
	}
	src, err := webSourceFactory(startupCtx)
	if err != nil {
		if errors.Is(err, gperr.ErrSignedOut) || errors.Is(err, gperr.ErrBlocked) {
			return err
		}
		return fmt.Errorf("%w: %w", errAPIUnavailable, err)
	}

	if *albumsFlag {
		_, err := engine.ListAlbums(ctx, src, os.Stdout)
		return err
	}
	if *listFlag {
		_, err := engine.ListItems(ctx, engine.ListConfig{
			Source: src, Album: *albumIdFlag, From: fromDate, To: toDate, Limit: *nItemsFlag, Out: os.Stdout,
		})
		return err
	}

	mgr, err := dlmgr.NewChrome(ctx, dlmgr.Config{
		Dir:          s.downloadDirTmp,
		Slots:        workers,
		StartTimeout: 60 * time.Second,
		StallTimeout: 90 * time.Second,
		Logger:       log.Logger,
	}, dlmgr.TriggerMode(*dlTriggerFlag))
	if err != nil {
		return fmt.Errorf("%w: %w", errAPIUnavailable, err)
	}
	defer mgr.Close()

	_, err = engine.Run(ctx, engine.Config{
		DownloadDir: s.downloadDir,
		Source:      src,
		Downloader:  mgr,
		Album:       *albumIdFlag,
		From:        fromDate,
		To:          toDate,
		Limit:       *nItemsFlag,
		Workers:     workers,
		MaxFailures: *maxFailuresFlag,
		Sidecars:    *sidecarsFlag,
		Removed:     *removedFlag,
		Logger:      log.Logger,
	})
	return err
}

// handleAPIResult decides what a failed api run means. It returns true when
// the caller should continue with the DOM engine; otherwise it exits the
// process on error.
func (s *Session) handleAPIResult(ctx context.Context, mode string, err error) (fallback bool) {
	if err == nil {
		return false
	}
	canFallBack := mode == engineAuto && !*listFlag && !*albumsFlag &&
		(errors.Is(err, errAPIUnavailable) || errors.Is(err, gperr.ErrSchemaDrift))
	if canFallBack {
		log.Warn().Err(err).Msg("api engine cannot be used, falling back to the DOM engine for this run")
		return true
	}
	captureScreenshot(ctx, filepath.Join(s.downloadDir, "error"))
	if errors.Is(err, gperr.ErrSignedOut) {
		// The wrapper greps for "login failed".
		log.Fatal().Msgf("%s (%v)", gperr.ErrSignedOut.Error(), err)
	}
	log.Fatal().Msgf("failure during api sync: %v", err)
	return false
}
