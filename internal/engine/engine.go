package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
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
	detailsChunk   = 25
	maxWorkers     = 8
)

// Config configures Run.
type Config struct {
	DownloadDir string
	Source      Source
	Downloader  Downloader

	Album    string    // album key; empty = whole library
	From, To time.Time // wall-clock capture time bounds, From inclusive, To exclusive; zero = open
	Limit    int       // stop after this many new items; negative = no limit
	Workers  int       // concurrent items (1..8, default 4)

	MaxFailures int // consecutive item failures that end the run; 0 = no cap
	Sidecars    bool
	Removed     bool // write .removed after a complete library listing

	ProgressEvery time.Duration // default 10s
	Logger        zerolog.Logger
}

// Summary is the outcome of a run.
type Summary struct {
	Listed     int // items in range
	New        int // of which not on disk yet (capped by Limit)
	Downloaded int
	Skipped    int // already on disk
	Failed     int
	Bytes      int64
	Wall       time.Duration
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
	if cfg.ProgressEvery <= 0 {
		cfg.ProgressEvery = 10 * time.Second
	}
	e := &engine{cfg: cfg, log: cfg.Logger, start: time.Now()}
	defer func() {
		sum = e.summary()
		sum.Wall = time.Since(e.start)
		e.log.Info().Int("listed", sum.Listed).Int("new", sum.New).Int("downloaded", sum.Downloaded).
			Int("skipped", sum.Skipped).Int("failed", sum.Failed).Int64("bytes", sum.Bytes).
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
	bytes                     atomic.Int64
	dlStart                   atomic.Int64 // unix nano when the download phase began
	toDo                      atomic.Int64 // items the download phase is going to process
	done                      atomic.Int64 // items finished (ok or failed)
}

func (e *engine) summary() Summary {
	return Summary{
		Listed: int(e.listed.Load()), New: int(e.newItems.Load()), Downloaded: int(e.downloaded.Load()),
		Skipped: int(e.skipped.Load()), Failed: int(e.failed.Load()), Bytes: e.bytes.Load(),
	}
}

func (e *engine) run(ctx context.Context) (err error) {
	dl := e.cfg.DownloadDir
	e.tmpDir = filepath.Join(dl, tmpDirName)
	if err := os.MkdirAll(e.tmpDir, 0o700); err != nil {
		return err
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

// list pages through the source and returns the in-range items not on disk.
// complete is true for a full, unbounded, unlimited library listing: the only
// case where absence from the listing means something.
func (e *engine) list(ctx context.Context, local map[string]struct{}) (missing []Item, seen map[string]struct{}, complete bool, err error) {
	p := newPager(e.cfg.Source, e.cfg.Album, e.cfg.From, e.cfg.To)
	limited := e.cfg.Limit >= 0
	// A few spare candidates stand in for items that fail while -n counts successes.
	stopAt := e.cfg.Limit
	if limited && stopAt > 0 {
		stopAt += max(e.cfg.MaxFailures, 5)
	}
	reachedEnd, err := p.each(ctx, func(items []Item) (bool, error) {
		for _, it := range items {
			e.listed.Add(1)
			if _, onDisk := local[it.Key]; onDisk {
				has, err := dirHasFiles(e.cfg.DownloadDir, it.Key)
				if err != nil {
					return false, err
				}
				if has {
					e.skipped.Add(1)
					continue
				}
			}
			missing = append(missing, it)
		}
		return limited && len(missing) >= stopAt, nil
	})
	if err != nil {
		return nil, nil, false, err
	}
	if limited && e.cfg.Limit == 0 {
		missing = nil
	}
	unbounded := e.cfg.From.IsZero() && e.cfg.To.IsZero() && e.cfg.Album == ""
	if unbounded && e.listed.Load() == 0 && len(local) > 0 {
		return nil, nil, false, fmt.Errorf("%w: the listing is empty but %d items are on disk", gperr.ErrSchemaDrift, len(local))
	}
	complete = reachedEnd && unbounded && !limited
	return missing, p.seen, complete, nil
}

func (e *engine) writeRemoved(local, seen map[string]struct{}) error {
	var gone []string
	for id := range local {
		if _, ok := seen[id]; !ok {
			gone = append(gone, id)
		}
	}
	path := filepath.Join(e.cfg.DownloadDir, removedName)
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
	item Item
	err  error
}

// runState is the failure accounting shared by the workers.
type runState struct {
	mu     sync.Mutex
	streak int
	fatal  error
}

func (e *engine) download(ctx context.Context, missing []Item) error {
	ctx, cancel := context.WithCancel(ctx)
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
	e.feed(ctx, missing, budget, jobs)
	close(jobs)
	wg.Wait()
	stopProgress()

	st.mu.Lock()
	fatal := st.fatal
	st.mu.Unlock()
	if fatal != nil {
		return fatal
	}
	return ctx.Err()
}

// feed resolves details chunk by chunk and hands items to the workers.
func (e *engine) feed(ctx context.Context, missing []Item, b *budget, jobs chan<- job) {
	for start := 0; start < len(missing); start += detailsChunk {
		chunk := missing[start:min(start+detailsChunk, len(missing))]
		keys := make([]string, len(chunk))
		for i, it := range chunk {
			keys[i] = it.Key
		}
		details, derr := e.cfg.Source.Details(ctx, keys)
		for _, it := range chunk {
			j := job{item: it, err: derr}
			if derr == nil {
				d, ok := details[it.Key]
				if !ok {
					j.err = errors.New("source returned no details for the item")
				} else {
					j.item.apply(d)
				}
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

func (e *engine) handle(ctx context.Context, j job, b *budget, st *runState, setFatal func(error)) {
	id := j.item.Key
	e.fails.attempted(id)

	err := j.err
	var bytes int64
	if err == nil {
		bytes, err = e.processItem(ctx, j.item)
	}
	e.done.Add(1)
	if err == nil {
		e.downloaded.Add(1)
		e.bytes.Add(bytes)
		b.success()
		st.mu.Lock()
		st.streak = 0
		st.mu.Unlock()
		return
	}
	b.fail()
	if ctx.Err() != nil {
		// The run is ending: this is an interruption, not an item failure.
		if !errors.Is(err, context.Canceled) && isRunLevel(err) {
			setFatal(err)
		}
		return
	}
	if isRunLevel(err) {
		e.log.Error().Err(err).Str("id", id).Msg("run-level error")
		setFatal(err)
		return
	}
	e.failed.Add(1)
	e.log.Warn().Err(err).Str("id", id).Msg("item failed, skipping")
	e.fails.record(id, time.Now(), err)
	if werr := e.fails.flush(); werr != nil {
		setFatal(werr)
		return
	}

	st.mu.Lock()
	if !e.fails.wasFailing(id) {
		st.streak++
	}
	tooMany := e.cfg.MaxFailures > 0 && st.streak >= e.cfg.MaxFailures
	streak := st.streak
	st.mu.Unlock()
	if tooMany {
		setFatal(fmt.Errorf("stopping after %d consecutive item failures, last: %w", streak, err))
	}
}

// isRunLevel: errors that end the run rather than skip one item.
func isRunLevel(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, gperr.ErrSchemaDrift) ||
		errors.Is(err, gperr.ErrSignedOut) ||
		errors.Is(err, gperr.ErrBlocked) ||
		errors.Is(err, dlmgr.ErrClosed) ||
		errors.Is(err, syscall.ENOSPC)
}

// processItem downloads every file of one item and publishes them, with the
// sidecar, only once all of them are complete. On failure nothing is left in
// <dldir>/<id>/.
func (e *engine) processItem(ctx context.Context, it Item) (int64, error) {
	targets, err := e.cfg.Source.DownloadTargets(ctx, it)
	if err != nil {
		return 0, fmt.Errorf("download targets: %w", err)
	}
	if len(targets) == 0 {
		return 0, errors.New("no download target for the item")
	}

	results := make([]dlmgr.Result, 0, len(targets))
	discardAll := func() {
		for _, r := range results {
			e.cfg.Downloader.Discard(r)
		}
	}
	for _, t := range targets {
		res, err := e.cfg.Downloader.Fetch(ctx, t.URL)
		if err != nil {
			discardAll()
			return 0, fmt.Errorf("download: %w", err)
		}
		results = append(results, res)
	}
	// The run may have ended while the last file was completing.
	if err := ctx.Err(); err != nil {
		discardAll()
		return 0, err
	}

	names, err := finalNames(targets, results)
	if err != nil {
		discardAll()
		return 0, err
	}
	var total int64
	for _, r := range results {
		total += r.Bytes
	}

	stage, err := os.MkdirTemp(e.tmpDir, "stage-*")
	if err != nil {
		discardAll()
		return 0, err
	}
	defer os.RemoveAll(stage)
	mtime := it.MTime()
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

	if e.cfg.Sidecars {
		if err := sidecar.Write(e.cfg.DownloadDir, buildSidecar(it, names)); err != nil {
			return 0, fmt.Errorf("sidecar: %w", err)
		}
	}
	if err := publish(stage, filepath.Join(e.cfg.DownloadDir, it.Key), names); err != nil {
		return 0, err
	}
	e.log.Debug().Str("id", it.Key).Strs("files", names).Int64("bytes", total).Msg("item downloaded")
	return total, nil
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
			return nil, fmt.Errorf("unexpected zip download %q (expected %q)", name, t.FileName)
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

// publish moves the staged files into dst. A missing dst appears in one
// atomic rename of the whole staging directory. A leftover dst without any
// non-empty file (a stale empty placeholder) receives the files one by one.
func publish(stage, dst string, names []string) error {
	if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
		return os.Rename(stage, dst)
	} else if err != nil {
		return err
	}
	var placed []string
	for _, n := range names {
		to := filepath.Join(dst, n)
		if err := os.Rename(filepath.Join(stage, n), to); err != nil {
			for _, p := range placed {
				_ = os.Remove(p)
			}
			return err
		}
		placed = append(placed, to)
	}
	return nil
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
}

func newBudget(ctx context.Context, n int) *budget {
	b := &budget{remaining: n}
	b.cond = sync.NewCond(&b.mu)
	context.AfterFunc(ctx, func() {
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
