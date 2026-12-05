package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spraot/gphotos-cdp/internal/dlmgr"
	"github.com/spraot/gphotos-cdp/internal/gperr"
)

// writeFailed pre-loads <dldir>/.failed like an earlier run left it.
func writeFailed(t *testing.T, dldir string, keys ...string) {
	t.Helper()
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(FormatFailedLine(k, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "earlier failure"))
	}
	if err := os.WriteFile(filepath.Join(dldir, ".failed"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLimitWindowIsNotEatenByItemsThatFailEveryRun(t *testing.T) {
	dldir := t.TempDir()
	k, items := manyItems(40)
	// the 12 newest items failed in an earlier run and fail again
	writeFailed(t, dldir, k[:12]...)
	src := newSource(items...)
	dl := newDL(t, dldir)
	for _, id := range k[:12] {
		dl.errs[dlURL(id)] = dlmgr.ErrStalled
	}
	cfg := quietCfg(dldir, src, dl)
	cfg.MaxFailures = 100 // not the subject of this test
	cfg.Limit = 3
	sum, err := Run(context.Background(), cfg)
	if err != nil || sum.Downloaded != 3 {
		t.Fatalf("%v %+v: -n 3 must still save 3 new items", err, sum)
	}
	for _, id := range k[12:15] {
		if !exists(filepath.Join(dldir, id)) {
			t.Errorf("fresh item %s not downloaded", id)
		}
	}
}

func TestItemsAlreadyInFailedStopTheRunAtFourTimesMaxFailures(t *testing.T) {
	dldir := t.TempDir()
	k, items := manyItems(30)
	writeFailed(t, dldir, k...)
	dl := newDL(t, dldir)
	for _, id := range k {
		dl.errs[dlURL(id)] = dlmgr.ErrStalled // a night where Google refuses everything
	}
	cfg := quietCfg(dldir, newSource(items...), dl)
	cfg.MaxFailures = 2
	sum, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "consecutive") {
		t.Fatalf("the run must stop: %v %+v", err, sum)
	}
	if sum.Failed != 8 {
		t.Errorf("stopped after %d failures, want 4 x MaxFailures = 8", sum.Failed)
	}
}

func TestPermanentZipFailuresDoNotCountTowardsTheStreak(t *testing.T) {
	dldir := t.TempDir()
	k, items := manyItems(12)
	dl := newDL(t, dldir)
	for _, id := range k[:8] {
		dl.suggested[dlURL(id)] = "MOTION.MP.zip"
	}
	cfg := quietCfg(dldir, newSource(items...), dl)
	cfg.MaxFailures = 3
	sum, err := Run(context.Background(), cfg)
	if err != nil || sum.Failed != 8 || sum.Downloaded != 4 {
		t.Fatalf("%v %+v", err, sum)
	}
}

func TestSuccessResetsBothStreaks(t *testing.T) {
	dldir := t.TempDir()
	k, items := manyItems(12)
	writeFailed(t, dldir, k[0], k[1], k[2], k[4], k[5], k[6])
	dl := newDL(t, dldir)
	for _, id := range []string{k[0], k[1], k[2], k[4], k[5], k[6]} {
		dl.errs[dlURL(id)] = dlmgr.ErrStalled
	}
	cfg := quietCfg(dldir, newSource(items...), dl)
	cfg.MaxFailures = 1 // previous failures stop at 4: k[3] succeeds between two runs of 3
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("%v", err)
	}
}

func TestLibraryItemWithoutDedupKeyIsSkippedNotDrift(t *testing.T) {
	dldir := t.TempDir()
	k := ids(3)
	src := newSource(day(k[0], 3), day(k[1], 2), day(k[2], 1))
	src.items[1].DedupKey = ""
	a0 := day("ALBUMSCOPED0001", 3)
	a0.DedupKey = "DEDUP-" + k[0]
	src.albumItems = map[string][]Item{"ALBUMKEY1234": {a0}}
	cfg := quietCfg(dldir, src, newDL(t, dldir))
	cfg.Album = "ALBUMKEY1234"
	sum, err := Run(context.Background(), cfg)
	if err != nil || sum.Downloaded != 1 || errors.Is(err, gperr.ErrSchemaDrift) {
		t.Fatalf("%v %+v", err, sum)
	}
}

// hangDL blocks until the run ends, then fails like a downloader that lost its browser.
type hangDL struct{ err error }

func (h hangDL) Fetch(ctx context.Context, _ dlmgr.Request) (dlmgr.Result, error) {
	<-ctx.Done()
	return dlmgr.Result{}, h.err
}
func (hangDL) Discard(dlmgr.Result) {}

func TestRunReturnsTheCancellationWhenCancelledFromOutside(t *testing.T) {
	dldir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	// the aborted fetch reports a run-level error caused by the cancellation
	_, err := Run(ctx, quietCfg(dldir, newSource(day(ids(1)[0], 1)), hangDL{err: gperr.ErrSignedOut}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestDeadmanEndsAStuckRun(t *testing.T) {
	dldir := t.TempDir()
	cfg := quietCfg(dldir, newSource(day(ids(1)[0], 1)), hangDL{err: context.Canceled})
	cfg.NoProgressTimeout = 150 * time.Millisecond
	t0 := time.Now()
	_, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "no progress") {
		t.Fatalf("got %v", err)
	}
	if time.Since(t0) > 5*time.Second {
		t.Errorf("deadman too slow: %v", time.Since(t0))
	}
}

func TestExpectSizeComesFromTheDetailsExceptForTheEditedVersion(t *testing.T) {
	dldir := t.TempDir()
	k := ids(2)
	src := newSource(day(k[0], 2), day(k[1], 1))
	src.details[k[0]] = Details{FileName: "IMG_1.jpg", Size: 1234, Edited: true}
	src.details[k[1]] = Details{FileName: "IMG_2.jpg", Size: 777}
	src.targets = func(it Item) []Target {
		if it.Key == k[0] {
			return []Target{
				{URL: dlURL("e"), FileName: it.FileName, IsEdited: true},
				{URL: dlURL("o"), FileName: it.FileName, IsOriginal: true},
			}
		}
		return []Target{{URL: dlURL(it.Key), FileName: it.FileName}}
	}
	dl := newDL(t, dldir)
	dl.suggested[dlURL("e")], dl.suggested[dlURL("o")] = "IMG_1.jpg", "IMG_1.jpg"
	if _, err := Run(context.Background(), quietCfg(dldir, src, dl)); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, r := range dl.requests {
		got[r.URL] = r.ExpectSize
	}
	if got[dlURL("e")] != 0 || got[dlURL("o")] != 1234 || got[dlURL(k[1])] != 777 {
		t.Errorf("expected sizes: %v", got)
	}
}

// overlapSource pages like the real timeline after the cursor fix: the next page starts at
// the last millisecond of the previous one, so items sharing it come again.
type overlapSource struct {
	*fakeSource
	pages [][]Item
}

func (o *overlapSource) ListPage(_ context.Context, cursor string, _, _ time.Time) ([]Item, int, string, error) {
	i := 0
	if cursor != "" {
		fmt.Sscanf(cursor, "p%d", &i)
	}
	next := ""
	if i+1 < len(o.pages) {
		next = fmt.Sprintf("p%d", i+1)
	}
	return o.pages[i], len(o.pages[i]), next, nil
}

func TestItemsSharingAMillisecondAcrossAPageBoundaryAreNeitherLostNorDuplicated(t *testing.T) {
	ms := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	mk := func(id string, at time.Time) Item { return item(id, at, 0) }
	a, b, c, d := mk("AF1QipSAME0001", ms.Add(time.Second)), mk("AF1QipSAME0002", ms), mk("AF1QipSAME0003", ms), mk("AF1QipSAME0004", ms.Add(-time.Second))
	// the boundary falls between b and c, which share a millisecond: the next page repeats b
	src := &overlapSource{fakeSource: newSource(), pages: [][]Item{{a, b}, {b, c, d}}}
	dldir := t.TempDir()
	dl := newDL(t, dldir)
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil || sum.Downloaded != 4 || sum.Listed != 4 {
		t.Fatalf("%v %+v", err, sum)
	}
	if len(dl.fetched) != 4 {
		t.Errorf("fetched %d times: a repeated item was downloaded twice", len(dl.fetched))
	}
}

// rawSource returns pages whose rows were all dropped by the Source itself
// (outside the bounds): raw > 0 with no item.
type rawSource struct {
	*fakeSource
	droppedPages int
}

func (r *rawSource) ListPage(_ context.Context, cursor string, _, _ time.Time) ([]Item, int, string, error) {
	i := 0
	fmt.Sscanf(cursor, "p%d", &i)
	if i >= r.droppedPages {
		return nil, 0, "", nil
	}
	return nil, 50, fmt.Sprintf("p%d", i+1), nil
}

func TestPageOutsideTheBoundsIsNotAnEmptyPage(t *testing.T) {
	src := &rawSource{fakeSource: newSource(), droppedPages: 10}
	p := newPager(src, "", time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), time.Time{})
	reached, err := p.each(context.Background(), func([]Item) (bool, error) { return false, nil })
	if err != nil || !reached {
		t.Fatalf("10 pages with rows but no item in range: reached=%v err=%v", reached, err)
	}
	// raw == 0 pages before the end still count
	src2 := &emptyRawSource{}
	_, err = newPager(src2, "", time.Time{}, time.Time{}).each(context.Background(), func([]Item) (bool, error) { return false, nil })
	if !errors.Is(err, gperr.ErrSchemaDrift) {
		t.Errorf("empty pages before the end: %v", err)
	}
}

type emptyRawSource struct{ *fakeSource }

func (e *emptyRawSource) ListPage(_ context.Context, cursor string, _, _ time.Time) ([]Item, int, string, error) {
	return nil, 0, cursor + "x", nil
}
