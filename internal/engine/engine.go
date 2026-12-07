package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/text/unicode/norm"

	"github.com/spraot/gphotos-cdp/internal/dlmgr"
	"github.com/spraot/gphotos-cdp/internal/gperr"
	"github.com/spraot/gphotos-cdp/internal/sidecar"
)

const (
	originalSuffix = "_original"
	detailsChunk   = 50
	maxWorkers     = 8

	defaultTargetsMaxAge = 2 * time.Minute
	defaultMinFree       = 2 << 30
	libraryCountName     = ".library_count"
)

// Config configures Run.
type Config struct {
	DownloadDir string
	Source      Source
	Downloader  Downloader

	// Album is an album key: its items are joined to the library by DedupKey
	// (album keys are album-scoped), which lists the whole library first.
	Album    string
	From, To time.Time // wall-clock capture time bounds, both inclusive; zero = open
	Limit    int       // stop after this many new items; negative = no limit
	Workers  int       // concurrent items (1..8, default 4)

	// MaxFailures: consecutive failures of new items that end the run; 0 = no
	// cap. Items that were already in .failed count towards their own streak,
	// which ends the run at 4 x MaxFailures, so a night where Google refuses
	// everything still stops. Known-permanent errors (zip downloads) count in
	// neither.
	MaxFailures int
	Sidecars    bool
	Removed     bool // write .removed after a complete library listing
	// IncludeArchived also downloads archived items. By default they are
	// skipped, as the stock tool never saw them (it reads the main grid).
	IncludeArchived bool

	// TargetsMaxAge: download targets older than this are asked for again
	// before use (video URLs are short-lived). Default 2 minutes.
	TargetsMaxAge time.Duration
	// CheckSession, if set, reports whether the session is still signed in
	// (gperr.ErrSignedOut otherwise). It is consulted when downloads fail to
	// start and before a run ends on consecutive failures.
	CheckSession func(ctx context.Context) error
	// FreeBytes reports the free space of the filesystem of a directory (default:
	// statfs). A download interrupted by Chrome while less than MinFreeBytes
	// (default 2 GiB) is free is treated as a full disk.
	FreeBytes    func(dir string) (uint64, error)
	MinFreeBytes uint64
	Now          func() time.Time

	// NoProgressTimeout ends the run when nothing moved for this long (no item
	// finished, no listing request answered, no download bytes): default 20 min.
	NoProgressTimeout time.Duration
	ProgressEvery     time.Duration // default 10s
	Logger            zerolog.Logger
}

// Summary is the outcome of a run.
type Summary struct {
	Listed           int // items in range
	New              int // of which not on disk yet (capped by Limit)
	Downloaded       int
	Skipped          int // already on disk
	Failed           int
	SkippedArchived  int // archived items left alone (see Config.IncludeArchived)
	AlbumOnly        int // album items not in the library, saved under their album-scoped key
	AlbumUnfetchable int // album-only photos the source could not resolve (counted as failed items too)
	Bytes            int64
	Wall             time.Duration
	ListingDone      bool // the listing finished without error (downloads may still have failed)
}

// Run lists, diffs and downloads. Item errors are recorded in .failed and
// skipped; run-level errors (cancellation, signed out, schema drift, disk
// full, too many consecutive failures) are returned.
func Run(ctx context.Context, cfg Config) (sum Summary, err error) {
	if cfg.Source == nil || cfg.Downloader == nil || cfg.DownloadDir == "" {
		return sum, errors.New("engine: Source, Downloader and DownloadDir are required")
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 4
	}
	cfg.Workers = min(cfg.Workers, maxWorkers)
	if cfg.NoProgressTimeout <= 0 {
		cfg.NoProgressTimeout = 20 * time.Minute
	}
	if cfg.ProgressEvery <= 0 {
		cfg.ProgressEvery = 10 * time.Second
	}
	if cfg.TargetsMaxAge <= 0 {
		cfg.TargetsMaxAge = defaultTargetsMaxAge
	}
	if cfg.FreeBytes == nil {
		cfg.FreeBytes = freeBytes
	}
	if cfg.MinFreeBytes == 0 {
		cfg.MinFreeBytes = defaultMinFree
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	e := &engine{cfg: cfg, log: cfg.Logger, start: time.Now()}
	defer func() {
		sum = e.summary()
		sum.Wall = time.Since(e.start)
		e.log.Info().Int("listed", sum.Listed).Int("new", sum.New).Int("downloaded", sum.Downloaded).
			Int("skipped", sum.Skipped).Int("skipped_archived", sum.SkippedArchived).Int("album_unfetchable", sum.AlbumUnfetchable).Int("failed", sum.Failed).Int64("bytes", sum.Bytes).
			Dur("wall", sum.Wall.Round(time.Millisecond)).Msg("summary")
	}()
	return sum, e.run(ctx)
}

type engine struct {
	cfg   Config
	log   zerolog.Logger
	start time.Time

	tmpDir string
	fails  *failureLog

	listed, newItems, skipped atomic.Int64
	downloaded, failed        atomic.Int64
	albumOnly                 atomic.Int64
	skippedArchived           atomic.Int64
	albumUnfetchable          atomic.Int64
	bytes                     atomic.Int64
	listingDone               atomic.Bool
	dlStart                   atomic.Int64 // unix nano when the download phase began
	toDo                      atomic.Int64 // items the download phase is going to process
	done                      atomic.Int64 // items finished (ok or failed)
	progress                  atomic.Int64 // bumped by anything that moved (deadman)
}

func (e *engine) summary() Summary {
	return Summary{
		Listed: int(e.listed.Load()), New: int(e.newItems.Load()), Downloaded: int(e.downloaded.Load()),
		Skipped: int(e.skipped.Load()), Failed: int(e.failed.Load()), AlbumOnly: int(e.albumOnly.Load()), SkippedArchived: int(e.skippedArchived.Load()), AlbumUnfetchable: int(e.albumUnfetchable.Load()),
		Bytes: e.bytes.Load(), ListingDone: e.listingDone.Load(),
	}
}

func (e *engine) run(ctx context.Context) (err error) {
	dl := e.cfg.DownloadDir
	e.tmpDir = filepath.Join(dl, tmpDirName)
	if err := os.MkdirAll(e.tmpDir, 0o700); err != nil {
		return err
	}
	if err := sweepScratch(dl); err != nil {
		return fmt.Errorf("clean leftovers of an interrupted run: %w", err)
	}
	local, err := scanLocal(dl)
	if err != nil {
		return err
	}
	e.fails, err = loadFailureLog(dl)
	if err != nil {
		return fmt.Errorf("read %s: %w", failedName, err)
	}
	defer func() {
		if ferr := e.fails.flush(); ferr != nil {
			e.log.Error().Err(ferr).Msg("could not write .failed")
			if err == nil {
				err = ferr
			}
		}
	}()

	missing, seen, complete, err := e.list(ctx, local)
	if err != nil {
		return err
	}
	e.listingDone.Store(true)
	planned := len(missing)
	if e.cfg.Limit >= 0 {
		planned = min(planned, e.cfg.Limit)
	}
	e.newItems.Store(int64(planned))
	e.log.Info().Int("listed", int(e.listed.Load())).Int("new", planned).Int("skipped", int(e.skipped.Load())).Msg("listing done")

	if complete && e.cfg.Removed {
		if err := e.writeRemoved(local, seen); err != nil {
			return err
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return e.download(ctx, missing)
}

// consider applies the diff to one listed item: on disk (skipped) or missing.
func (e *engine) consider(it Item, local map[string]struct{}, missing *[]Item) error {
	e.listed.Add(1)
	if _, onDisk := local[it.Key]; onDisk {
		has, err := dirHasFiles(e.cfg.DownloadDir, it.Key)
		if err != nil {
			return err
		}
		if has {
			e.skipped.Add(1)
			e.fails.resolved(it.Key)
			return nil
		}
	}
	*missing = append(*missing, it)
	return nil
}

// list pages through the source and returns the in-range items not on disk.
// complete is true for a full, unbounded, unlimited library listing: the only
// case where absence from the listing means something.
func (e *engine) list(ctx context.Context, local map[string]struct{}) (missing []Item, seen map[string]struct{}, complete bool, err error) {
	limited := e.cfg.Limit >= 0
	// A few spare candidates stand in for items that fail while -n counts successes.
	stopAt := e.cfg.Limit
	if limited && stopAt > 0 {
		stopAt += max(e.cfg.MaxFailures, 5)
	}
	// Items that failed in an earlier run and are retried do not count: they would
	// eat the -n window on every run when they fail every time.
	counted, fresh := 0, 0
	enough := func() bool {
		for ; counted < len(missing); counted++ {
			if !e.fails.wasFailing(missing[counted].Key) {
				fresh++
			}
		}
		return limited && fresh >= stopAt
	}

	if e.cfg.Album != "" {
		missing, err = e.listAlbum(ctx, local, enough)
		return missing, nil, false, err
	}

	p := newPager(e.cfg.Source, "", e.cfg.From, e.cfg.To)
	reachedEnd, err := p.each(ctx, func(items []Item) (bool, error) {
		for _, it := range items {
			if err := e.consider(it, local, &missing); err != nil {
				return false, err
			}
		}
		return enough(), nil
	})
	if err != nil {
		return nil, nil, false, err
	}
	if limited && e.cfg.Limit == 0 {
		missing = nil
	}
	unbounded := e.cfg.From.IsZero() && e.cfg.To.IsZero()
	if unbounded && e.listed.Load() == 0 && len(local) > 0 {
		return nil, nil, false, fmt.Errorf("%w: the listing is empty but %d items are on disk", gperr.ErrSchemaDrift, len(local))
	}
	complete = reachedEnd && unbounded && !limited
	return missing, p.seen, complete, nil
}

// listAlbum resolves an album's items to library items: album keys are
// album-scoped, so the whole library is listed and joined on DedupKey.
func (e *engine) listAlbum(ctx context.Context, local map[string]struct{}, enough func() bool) ([]Item, error) {
	byDedup, err := libraryByDedup(ctx, e.cfg.Source, e.log)
	if err != nil {
		return nil, err
	}
	var missing []Item
	taken := map[string]struct{}{}
	p := newPager(e.cfg.Source, e.cfg.Album, time.Time{}, time.Time{})
	_, err = p.each(ctx, func(items []Item) (bool, error) {
		for _, ai := range items {
			lib, ok := byDedup[ai.DedupKey]
			if ai.DedupKey == "" || !ok {
				// Not in the library (e.g. someone else's photo in a shared
				// album): saved under its album-scoped key, as the dom engine
				// does, and resolved in the context of the album.
				lib = ai
				lib.Album = e.cfg.Album
				e.albumOnly.Add(1)
			}
			if _, dup := taken[lib.Key]; dup {
				continue
			}
			taken[lib.Key] = struct{}{}
			if err := e.consider(lib, local, &missing); err != nil {
				return false, err
			}
		}
		return enough(), nil
	})
	if err != nil {
		return nil, err
	}
	if n := e.albumOnly.Load(); n > 0 {
		e.log.Info().Int64("album_only", n).Msg("album items that are not in the library are saved under their album-scoped key")
	}
	if e.cfg.Limit == 0 {
		missing = nil
	}
	return missing, nil
}

// libraryByDedup lists the whole library and indexes it by DedupKey.
func libraryByDedup(ctx context.Context, src Source, log zerolog.Logger) (map[string]Item, error) {
	log.Info().Msg("listing the whole library to resolve album items to library ids")
	byDedup := map[string]Item{}
	p := newPager(src, "", time.Time{}, time.Time{})
	if _, err := p.each(ctx, func(items []Item) (bool, error) {
		for _, it := range items {
			if it.DedupKey == "" {
				log.Warn().Str("id", it.Key).Msg("library item without a dedup key, it cannot be matched with album items")
				continue
			}
			if _, dup := byDedup[it.DedupKey]; !dup {
				byDedup[it.DedupKey] = it
			}
		}
		return false, nil
	}); err != nil {
		return nil, err
	}
	return byDedup, nil
}

func (e *engine) writeRemoved(local, seen map[string]struct{}) error {
	var gone []string
	for id := range local {
		if _, ok := seen[id]; !ok {
			gone = append(gone, id)
		}
	}
	path := filepath.Join(e.cfg.DownloadDir, removedName)
	countPath := filepath.Join(e.cfg.DownloadDir, sidecar.DirName, libraryCountName)

	// A truncated listing must not turn into a long .removed: refuse a list
	// that is large compared to the local mirror, or a listing much shorter
	// than the last complete one.
	if limit := max(50, len(local)/20); len(gone) > limit {
		e.log.Error().Int("count", len(gone)).Int("local", len(local)).
			Msg("refusing to write .removed: too many local folders are missing from the listing, which looks like a truncated listing")
		return nil
	}
	listed := len(seen)
	if prev, err := os.ReadFile(countPath); err == nil {
		if n, perr := strconv.Atoi(strings.TrimSpace(string(prev))); perr == nil && n > 0 && listed*10 < n*9 {
			e.log.Error().Int("listed", listed).Int("previous", n).
				Msg("refusing to write .removed: the listing is more than 10% shorter than the last complete one")
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(countPath), 0o755); err != nil {
		return err
	}
	if err := writeFileAtomic(countPath, []byte(strconv.Itoa(listed)+"\n"), 0o644); err != nil {
		return err
	}

	if len(gone) == 0 {
		// A stale advisory list must not outlive the state it described.
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	sort.Strings(gone)
	e.log.Info().Int("count", len(gone)).Msg("local folders not found in the library listing, list saved to .removed (nothing was deleted)")
	return writeFileAtomic(path, []byte(strings.Join(gone, "\n")), 0o644)
}

// job is an item ready to download, or the failure to prepare it.
type job struct {
	item       Item
	targets    []Target
	resolvedAt time.Time
	err        error
}

// runState is the failure accounting shared by the workers.
type runState struct {
	mu         sync.Mutex
	streak     int // consecutive failures of items that were not in .failed
	prevStreak int // consecutive failures of items that already were
	fatal      error
}

func (e *engine) download(parent context.Context, missing []Item) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	e.toDo.Store(int64(len(missing)))
	if e.cfg.Limit >= 0 {
		e.toDo.Store(int64(min(len(missing), e.cfg.Limit)))
	}
	e.dlStart.Store(time.Now().UnixNano())
	st := &runState{}
	setFatal := func(err error) {
		st.mu.Lock()
		if st.fatal == nil {
			st.fatal = err
		}
		st.mu.Unlock()
		cancel()
	}

	limit := math.MaxInt
	if e.cfg.Limit >= 0 {
		limit = e.cfg.Limit
	}
	budget := newBudget(ctx, limit)
	defer budget.stop()

	jobs := make(chan job)
	var wg sync.WaitGroup
	for range e.cfg.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				e.handle(ctx, j, budget, st, setFatal)
			}
		}()
	}

	stopProgress := e.progressLogger(ctx)
	stopDeadman := e.deadman(ctx, setFatal)
	e.feed(ctx, missing, budget, jobs)
	close(jobs)
	wg.Wait()
	stopProgress()
	stopDeadman()

	if err := parent.Err(); err != nil {
		return err // cancelled from outside: report that, not a consequence of it
	}
	st.mu.Lock()
	fatal := st.fatal
	st.mu.Unlock()
	if fatal != nil {
		return fatal
	}
	return ctx.Err()
}

// activityReporter is implemented by downloaders that can tell whether bytes
// are still coming (dlmgr.Manager).
type activityReporter interface{ Activity() int64 }

// deadman ends the run when nothing moved for NoProgressTimeout: no item
// finished, no targets were resolved and the downloader saw no event.
func (e *engine) deadman(ctx context.Context, setFatal func(error)) (stop func()) {
	done := make(chan struct{})
	timeout := e.cfg.NoProgressTimeout
	tick := min(max(timeout/10, 5*time.Millisecond), 30*time.Second)
	mark := func() int64 {
		n := e.progress.Load()
		if a, ok := e.cfg.Downloader.(activityReporter); ok {
			n += a.Activity()
		}
		return n
	}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		t := time.NewTicker(tick)
		defer t.Stop()
		last, since := mark(), time.Now()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if cur := mark(); cur != last {
					last, since = cur, time.Now()
				} else if time.Since(since) >= timeout {
					setFatal(fmt.Errorf("no progress for %s: the run is stuck", timeout))
					return
				}
			}
		}
	}()
	return func() { close(done); <-exited }
}

// feed resolves details and download targets chunk by chunk (about 50 items
// per request) and hands items to the workers. With -n the chunks never reach
// further than the places still open.
func (e *engine) feed(ctx context.Context, missing []Item, b *budget, jobs chan<- job) {
	for i := 0; i < len(missing); {
		n := min(detailsChunk, max(1, b.want()))
		chunk := append([]Item(nil), missing[i:min(i+n, len(missing))]...)
		i += len(chunk)
		resolved := e.resolveChunk(ctx, chunk)
		e.progress.Add(1)
		for _, j := range resolved {
			if j.err == nil && j.item.Archived && !e.cfg.IncludeArchived {
				// The stock tool reads the main grid, which hides archived items.
				e.skippedArchived.Add(1)
				e.toDo.Add(-1)
				continue
			}
			if !b.acquire() {
				return
			}
			select {
			case jobs <- j:
			case <-ctx.Done():
				b.fail()
				return
			}
		}
	}
}

// resolveChunk resolves a chunk of items; when a batched request fails for a
// reason that is not run-level, the items are retried one by one so that one
// bad item (e.g. an album-only item the source cannot resolve) does not fail
// its 49 neighbours.
func (e *engine) resolveChunk(ctx context.Context, chunk []Item) []job {
	jobs := e.resolveBatch(ctx, chunk)
	if len(chunk) < 2 {
		return jobs
	}
	failed := 0
	for _, j := range jobs {
		if j.err != nil {
			if isRunLevel(ctx, j.err) {
				return jobs
			}
			failed++
		}
	}
	if failed < len(jobs) {
		return jobs
	}
	e.log.Warn().Int("items", len(chunk)).Err(jobs[0].err).Msg("batched lookup failed, retrying the items one by one")
	out := make([]job, 0, len(chunk))
	for _, it := range chunk {
		out = append(out, e.resolveBatch(ctx, []Item{it})...)
	}
	return out
}

func (e *engine) resolveBatch(ctx context.Context, chunk []Item) []job {
	keys := make([]string, len(chunk))
	for i, it := range chunk {
		keys[i] = it.Key
	}
	jobs := make([]job, len(chunk))
	for i, it := range chunk {
		jobs[i] = job{item: it}
	}
	failAll := func(err error) []job {
		for i := range jobs {
			jobs[i].err = err
		}
		return jobs
	}

	details, err := e.cfg.Source.Details(ctx, keys)
	if err != nil {
		return failAll(fmt.Errorf("details: %w", err))
	}
	var ready []Item
	var readyIdx []int
	for i := range jobs {
		d, ok := details[jobs[i].item.Key]
		if !ok {
			jobs[i].err = errors.New("source returned no details for the item")
			continue
		}
		jobs[i].item.apply(d)
		ready = append(ready, jobs[i].item)
		readyIdx = append(readyIdx, i)
	}
	if len(ready) == 0 {
		return jobs
	}
	targets, err := e.cfg.Source.DownloadTargets(ctx, ready)
	if err != nil {
		for _, i := range readyIdx {
			jobs[i].err = fmt.Errorf("download targets: %w", err)
		}
		return jobs
	}
	now := e.cfg.Now()
	for _, i := range readyIdx {
		jobs[i].targets = targets[jobs[i].item.Key]
		jobs[i].resolvedAt = now
		for _, t := range jobs[i].targets {
			if t.Archived {
				jobs[i].item.Archived = true
			}
		}
	}
	return jobs
}

func (e *engine) handle(ctx context.Context, j job, b *budget, st *runState, setFatal func(error)) {
	id := j.item.Key
	err := j.err
	var bytes int64
	if err == nil {
		bytes, err = e.processItem(ctx, j)
	}
	e.done.Add(1)
	e.progress.Add(1)
	if err == nil {
		e.downloaded.Add(1)
		e.bytes.Add(bytes)
		b.success()
		e.fails.resolved(id)
		st.mu.Lock()
		st.streak, st.prevStreak = 0, 0
		st.mu.Unlock()
		return
	}
	b.fail()
	if ctx.Err() != nil {
		// The run is ending: this is an interruption, not an item failure.
		if !errors.Is(err, context.Canceled) && isRunLevel(ctx, err) {
			setFatal(err)
		}
		return
	}
	if isRunLevel(ctx, err) {
		e.log.Error().Err(err).Str("id", id).Msg("run-level error")
		setFatal(err)
		return
	}
	e.failed.Add(1)
	if errors.Is(err, ErrAlbumPhotoUnfetchable) {
		e.albumUnfetchable.Add(1)
	}
	e.log.Warn().Err(err).Str("id", id).Msg("item failed, skipping")
	wasFailing := e.fails.wasFailing(id)
	e.fails.record(id, time.Now(), err)
	if werr := e.fails.flushIfDue(time.Now()); werr != nil {
		setFatal(werr)
		return
	}
	// Downloads that cannot start are what a dead session looks like.
	if e.cfg.CheckSession != nil && errors.Is(err, dlmgr.ErrStartTimeout) {
		if serr := e.cfg.CheckSession(ctx); serr != nil {
			setFatal(serr)
			return
		}
	}

	st.mu.Lock()
	if !errors.Is(err, errUnsupportedZip) && !errors.Is(err, ErrAlbumPhotoUnfetchable) { // permanent: it will fail on every run
		if wasFailing {
			st.prevStreak++
		} else {
			st.streak++
		}
	}
	tooMany := e.cfg.MaxFailures > 0 && (st.streak >= e.cfg.MaxFailures || st.prevStreak >= 4*e.cfg.MaxFailures)
	streak := max(st.streak, st.prevStreak)
	st.mu.Unlock()
	if tooMany {
		if e.cfg.CheckSession != nil {
			if serr := e.cfg.CheckSession(ctx); serr != nil {
				setFatal(serr)
				return
			}
		}
		setFatal(fmt.Errorf("stopping after %d consecutive item failures, last: %w", streak, err))
	}
}

// isRunLevel: errors that end the run rather than skip one item. A context
// error is a run-level one only when the run's own context is done: a trigger
// or request that merely timed out is a failure of that item.
func isRunLevel(ctx context.Context, err error) bool {
	return ctx.Err() != nil ||
		errors.Is(err, gperr.ErrSchemaDrift) ||
		errors.Is(err, gperr.ErrSignedOut) ||
		errors.Is(err, gperr.ErrBlocked) ||
		errors.Is(err, dlmgr.ErrClosed) ||
		errors.Is(err, syscall.ENOSPC)
}

var errUnsupportedZip = errors.New("unexpected zip download")

// processItem downloads every file of one item and publishes them, then
// writes the sidecar, only once all of them are complete. On failure nothing
// is left in <dldir>/<id>/.
func (e *engine) processItem(ctx context.Context, j job) (int64, error) {
	it := j.item
	targets := j.targets
	if len(targets) == 0 {
		return 0, errors.New("no download target for the item")
	}
	if e.cfg.Now().Sub(j.resolvedAt) > e.cfg.TargetsMaxAge {
		// Short-lived URLs (videos) waited too long for a free worker.
		m, err := e.cfg.Source.DownloadTargets(ctx, []Item{it})
		if err != nil {
			return 0, fmt.Errorf("download targets (refresh): %w", err)
		}
		if targets = m[it.Key]; len(targets) == 0 {
			return 0, errors.New("no download target for the item")
		}
	}
	targets = append([]Target(nil), targets...)
	for i := range targets {
		if targets[i].URL == "" && targets[i].Resolve != nil {
			u, err := targets[i].Resolve(ctx)
			if err != nil {
				return 0, fmt.Errorf("download url: %w", err)
			}
			targets[i].URL = u
		}
		t := targets[i]
		if err := dlmgr.ValidateDownloadURL(t.URL); err != nil {
			return 0, err
		}
		if t.FileName == "" {
			return 0, errors.New("the source gave no expected file name for a download")
		}
		if t.IsOriginal || t.IsEdited {
			it.Edited = true
		}
	}

	results := make([]dlmgr.Result, 0, len(targets))
	discardAll := func() {
		for _, r := range results {
			e.cfg.Downloader.Discard(r)
		}
	}
	for _, t := range targets {
		req := dlmgr.Request{URL: t.URL, ExpectName: t.FileName, AnyExt: t.IsEdited || t.Loose}
		switch {
		case t.IsArchive:
			// A motion photo comes as a zip (iPhone: the photo and its .mov) or as
			// the photo alone, the video inside it (Samsung). Its size is unknown
			// either way: the exact name is the check.
			req.ExpectName, req.AnyExt = archiveName, false
			req.AltName, req.AltAnyExt = t.FileName, t.Loose
		case !t.IsEdited && !t.Loose:
			// The details give the size of the original: exact for the original of
			// an edited item, a plain photo and a video. The edited version's size
			// is not known. A plain photo or video may come in another format than
			// its name says (a png for a .jpg: the size is then not checked), or
			// as a file Chrome can only call "download" (the size is the check).
			// The original of an edited item stays strict: its name pairs it.
			if t.NoSize {
				req.NeedTotal = true
			} else {
				req.ExpectSize = it.Size
			}
			if !t.IsOriginal {
				req.AnyExt = true
				req.AllowUnnamed = req.ExpectSize > 0
			}
		}
		res, err := e.cfg.Downloader.Fetch(ctx, req)
		if err != nil {
			discardAll()
			if errors.Is(err, dlmgr.ErrInterrupted) && e.diskLow() {
				return 0, fmt.Errorf("download interrupted with the disk almost full: %w", syscall.ENOSPC)
			}
			return 0, fmt.Errorf("download: %w", err)
		}
		results = append(results, res)
	}
	// The run may have ended while the last file was completing.
	if err := ctx.Err(); err != nil {
		discardAll()
		return 0, err
	}

	archive := targets[0].IsArchive
	for _, t := range targets {
		if t.IsArchive != archive || (archive && len(targets) != 1) {
			discardAll()
			return 0, fmt.Errorf("%w: a zip is only supported as the single file of an item", errUnsupportedZip)
		}
	}
	if archive && results[0].SuggestedFilename != archiveName {
		archive = false // the photo alone: saved as is
	}
	var names []string
	var err error
	if !archive {
		names, err = finalNames(targets, results)
		if err != nil {
			discardAll()
			if errors.Is(err, errUnsupportedZip) {
				e.log.Warn().Str("id", it.Key).Msg("zip download rejected: the item is probably a motion photo, which the api engine cannot save; use -engine dom for it")
			}
			return 0, err
		}
	}
	var total int64
	for _, r := range results {
		total += r.Bytes
	}

	stage, err := os.MkdirTemp(e.tmpDir, tmpStagePrefix+"*")
	if err != nil {
		discardAll()
		return 0, err
	}
	defer os.RemoveAll(stage)
	mtime := it.MTime()
	if archive {
		names, err = extractArchive(results[0].Path, stage, mtime)
		discardAll() // the zip itself is not kept
		if err != nil {
			return 0, err
		}
		if !hasStem(names, targets[0].FileName) {
			return 0, fmt.Errorf("%w: no file named like %q in the zip (found %s)", errBadArchive, targets[0].FileName, strings.Join(names, ", "))
		}
	} else {
		for i, r := range results {
			dst := filepath.Join(stage, names[i])
			if err := os.Rename(r.Path, dst); err != nil {
				discardAll()
				return 0, err
			}
			if err := os.Chtimes(dst, mtime, mtime); err != nil {
				discardAll()
				return 0, err
			}
		}
	}
	// Media files are not fsynced (the cost on a hard disk is high): after a
	// power loss an empty file may be published; the next run re-downloads it
	// because an item counts as downloaded only with a non-empty file.
	if err := publish(stage, filepath.Join(e.cfg.DownloadDir, it.Key)); err != nil {
		return 0, err
	}
	if e.cfg.Sidecars {
		// After the publish: a crash in between leaves a downloaded item without
		// sidecar, never a sidecar describing files that are not there.
		if err := sidecar.Write(e.cfg.DownloadDir, buildSidecar(it, names)); err != nil {
			if errors.Is(err, syscall.ENOSPC) {
				return 0, fmt.Errorf("sidecar: %w", err)
			}
			e.log.Error().Err(err).Str("id", it.Key).Msg("item downloaded but its sidecar could not be written")
		}
	}
	e.log.Debug().Str("id", it.Key).Strs("files", names).Int64("bytes", total).Msg("item downloaded")
	return total, nil
}

// DiskAlmostFull reports whether less than minFree bytes (Config.MinFreeBytes; 0 means
// the default, 2 GiB) are free on the filesystem of dir; an unreadable value is "no".
func DiskAlmostFull(dir string, minFree uint64) bool {
	if minFree == 0 {
		minFree = defaultMinFree
	}
	free, err := freeBytes(dir)
	return err == nil && free < minFree
}

func (e *engine) diskLow() bool {
	free, err := e.cfg.FreeBytes(e.cfg.DownloadDir)
	return err == nil && free < e.cfg.MinFreeBytes
}

// finalNames picks the file name of each result: Chrome's suggested name (the
// content-disposition of the response), else the Source's, NFC-normalised;
// the original of an edited item gets the _original suffix.
func finalNames(targets []Target, results []dlmgr.Result) ([]string, error) {
	names := make([]string, len(targets))
	used := map[string]struct{}{}
	for i, t := range targets {
		name := results[i].SuggestedFilename
		if name == "" || name == "download" {
			name = t.FileName
		}
		name = norm.NFC.String(filepath.Base(strings.ReplaceAll(name, "\x00", "")))
		if name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
			return nil, fmt.Errorf("no usable file name (suggested %q, source %q)", results[i].SuggestedFilename, t.FileName)
		}
		if strings.HasSuffix(strings.ToLower(name), ".zip") && !strings.HasSuffix(strings.ToLower(t.FileName), ".zip") {
			return nil, fmt.Errorf("%w: %q (expected %q)", errUnsupportedZip, name, t.FileName)
		}
		if t.IsOriginal {
			ext := filepath.Ext(name)
			name = strings.TrimSuffix(name, ext) + originalSuffix + ext
		}
		if _, dup := used[name]; dup {
			return nil, fmt.Errorf("two files of the item would be named %q", name)
		}
		used[name] = struct{}{}
		names[i] = name
	}
	return names, nil
}

// publish makes the staged files appear as dst. A missing dst appears in one
// atomic rename of the whole staging directory. A leftover dst (an empty
// placeholder of an old crash) is replaced the same way, so the only visible
// states are "absent" and "complete"; it is removed only when it holds nothing
// but empty files.
func publish(stage, dst string) error {
	entries, err := os.ReadDir(dst)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		for _, en := range entries {
			info, err := en.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() > 0 {
				return fmt.Errorf("%s already holds %q, refusing to replace it", filepath.Base(dst), en.Name())
			}
		}
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
	}
	return os.Rename(stage, dst)
}

func buildSidecar(it Item, files []string) sidecar.Meta {
	m := sidecar.Meta{
		ID:        it.Key,
		Files:     files,
		Width:     it.Width,
		Height:    it.Height,
		Video:     it.IsVideo,
		Favourite: it.Favourite, Archived: it.Archived, Edited: it.Edited,
		Latitude: it.Lat, Longitude: it.Lng, Place: it.Place,
		Caption: it.Caption, Camera: it.Camera,
		VideoDurationMs: it.DurationMs,
	}
	if it.CaptureMs != 0 {
		m.CaptureTimeUTC = time.UnixMilli(it.CaptureMs).UTC().Format(time.RFC3339)
		if it.HasTZOffset {
			off := it.TZOffsetMs
			m.TimezoneOffsetMs = &off
			zone := time.FixedZone("", int(off/1000))
			m.CaptureTimeLocal = time.UnixMilli(it.CaptureMs).In(zone).Format(time.RFC3339)
		}
	}
	if it.UploadMs != 0 {
		m.UploadTimeUTC = time.UnixMilli(it.UploadMs).UTC().Format(time.RFC3339)
	}
	return m
}

// budget hands out the right to start an item so that -n counts successes:
// a failed item gives its place back; the feeder stops once every place is
// held by a success and nothing is in flight.
type budget struct {
	mu        sync.Mutex
	cond      *sync.Cond
	remaining int
	inflight  int
	cancelled bool
	stop      func() bool
}

// want is the number of places still open.
func (b *budget) want() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.remaining
}

func newBudget(ctx context.Context, n int) *budget {
	b := &budget{remaining: n}
	b.cond = sync.NewCond(&b.mu)
	b.stop = context.AfterFunc(ctx, func() {
		b.mu.Lock()
		b.cancelled = true
		b.cond.Broadcast()
		b.mu.Unlock()
	})
	return b
}

func (b *budget) acquire() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for {
		if b.cancelled {
			return false
		}
		if b.remaining > 0 {
			b.remaining--
			b.inflight++
			return true
		}
		if b.inflight == 0 {
			return false
		}
		b.cond.Wait()
	}
}

func (b *budget) success() {
	b.mu.Lock()
	b.inflight--
	b.cond.Broadcast()
	b.mu.Unlock()
}

func (b *budget) fail() {
	b.mu.Lock()
	b.inflight--
	b.remaining++
	b.cond.Broadcast()
	b.mu.Unlock()
}

// progressLogger logs a progress line every cfg.ProgressEvery until stopped.
func (e *engine) progressLogger(ctx context.Context) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(e.cfg.ProgressEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				e.logProgress()
			}
		}
	}()
	return func() { close(done); <-finished }
}

func (e *engine) logProgress() {
	elapsed := time.Since(time.Unix(0, e.dlStart.Load())).Seconds()
	done, total := e.done.Load(), e.toDo.Load()
	bytes := e.bytes.Load()
	ev := e.log.Info().Int64("items", done).Int64("of", total).Int64("failed", e.failed.Load()).
		Float64("MB", math.Round(float64(bytes)/1e4)/100)
	if elapsed > 0 {
		ev = ev.Float64("MB/s", math.Round(float64(bytes)/elapsed/1e4)/100)
	}
	if done > 0 && total > done {
		eta := time.Duration(float64(total-done) / float64(done) * elapsed * float64(time.Second))
		ev = ev.Dur("eta", eta.Round(time.Second))
	}
	ev.Msg("progress")
}
