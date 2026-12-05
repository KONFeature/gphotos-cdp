package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/spraot/gphotos-cdp/internal/dlmgr"
	"github.com/spraot/gphotos-cdp/internal/gperr"
)

func manyItems(n int) ([]string, []Item) {
	k := ids(n)
	var items []Item
	for i, id := range k {
		items = append(items, item(id, time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC).Add(-time.Duration(i)*time.Hour), 0))
	}
	return k, items
}

func TestBadDownloadURLsFailTheItemWithoutFetching(t *testing.T) {
	for _, u := range []string{
		"javascript:alert(1)", "http://lh3.googleusercontent.com/pw/x", "https://evil.test/pw/x",
		"https://x.googleusercontent.com.evil.test/pw/x", "https://u:p@lh3.googleusercontent.com/pw/x",
	} {
		dldir := t.TempDir()
		id := ids(1)[0]
		src := newSource(day(id, 1))
		src.targets = func(Item) []Target { return []Target{{URL: u, FileName: "a.jpg"}} }
		dl := newDL(t, dldir)
		sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
		if err != nil || sum.Failed != 1 || len(dl.fetched) != 0 {
			t.Errorf("%s: err=%v sum=%+v fetched=%v", u, err, sum, dl.fetched)
		}
	}
}

func TestExpectedNameIsRequiredAndPassedToTheDownloader(t *testing.T) {
	dldir := t.TempDir()
	id := ids(1)[0]
	src := newSource(day(id, 1))
	src.details[id] = Details{FileName: "IMG_7.jpg", Edited: true}
	src.targets = func(it Item) []Target {
		return []Target{
			{URL: dlURL("edit"), FileName: it.FileName, IsEdited: true},
			{URL: dlURL("orig"), FileName: it.FileName, IsOriginal: true},
		}
	}
	dl := newDL(t, dldir)
	dl.suggested[dlURL("edit")] = "IMG_7.jpg"
	dl.suggested[dlURL("orig")] = "IMG_7.jpg"
	if _, err := Run(context.Background(), quietCfg(dldir, src, dl)); err != nil {
		t.Fatal(err)
	}
	if len(dl.requests) != 2 || dl.requests[0].ExpectName != "IMG_7.jpg" || !dl.requests[0].AnyExt ||
		dl.requests[1].ExpectName != "IMG_7.jpg" || dl.requests[1].AnyExt {
		t.Errorf("requests: %+v", dl.requests)
	}

	// no expected name: the item fails before any download
	dldir2 := t.TempDir()
	src2 := newSource(day(id, 1))
	src2.targets = func(Item) []Target { return []Target{{URL: dlURL("x")}} }
	dl2 := newDL(t, dldir2)
	sum, err := Run(context.Background(), quietCfg(dldir2, src2, dl2))
	if err != nil || sum.Failed != 1 || len(dl2.fetched) != 0 {
		t.Errorf("%v %+v %v", err, sum, dl2.fetched)
	}

	// a name mismatch reported by the manager fails the item and publishes nothing
	dldir3 := t.TempDir()
	dl3 := newDL(t, dldir3)
	dl3.errs[dlURL(id)] = fmt.Errorf("%w: announced x", dlmgr.ErrNameMismatch)
	sum, err = Run(context.Background(), quietCfg(dldir3, newSource(day(id, 1)), dl3))
	if err != nil || sum.Failed != 1 || exists(filepath.Join(dldir3, id)) {
		t.Errorf("%v %+v", err, sum)
	}
}

func TestTimeoutsAreItemErrorsOnlyWhileTheRunIsAlive(t *testing.T) {
	live := context.Background()
	if isRunLevel(live, context.DeadlineExceeded) || isRunLevel(live, context.Canceled) ||
		isRunLevel(live, fmt.Errorf("%w: trigger: x", dlmgr.ErrStartTimeout)) {
		t.Error("a timeout of one item must not end the run")
	}
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	if !isRunLevel(dead, context.Canceled) {
		t.Error("cancelled run ctx must be run-level")
	}
	dldir := t.TempDir()
	id := ids(1)[0]
	dl := newDL(t, dldir)
	dl.errs[dlURL(id)] = fmt.Errorf("trigger download: %w", context.DeadlineExceeded)
	sum, err := Run(live, quietCfg(dldir, newSource(day(id, 1)), dl))
	if err != nil || sum.Failed != 1 {
		t.Errorf("%v %+v", err, sum)
	}
}

func TestStartSweepsLeftoversOfAnInterruptedRun(t *testing.T) {
	dldir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dldir, "tmp", "stage-abc"), 0o700))
	must(os.WriteFile(filepath.Join(dldir, "tmp", "stage-abc", "video.mp4"), []byte("big"), 0o600))
	must(os.WriteFile(filepath.Join(dldir, "tmp", "some-guid"), []byte("x"), 0o600))
	must(os.WriteFile(filepath.Join(dldir, "tmp", "x.crdownload"), []byte("x"), 0o600))
	must(os.WriteFile(filepath.Join(dldir, ".failed.123.tmp"), []byte("x"), 0o600))
	must(os.MkdirAll(filepath.Join(dldir, ".meta"), 0o755))
	must(os.WriteFile(filepath.Join(dldir, ".meta", ".AF1QipX.456.tmp"), []byte("x"), 0o600))
	must(os.WriteFile(filepath.Join(dldir, ".meta", "AF1QipKEEP0001.json"), []byte("{}"), 0o600))
	placeholder(t, dldir, "AF1QipKEEP0001", "keep.jpg", "data")

	if _, err := Run(context.Background(), quietCfg(dldir, newSource(day("AF1QipKEEP0001", 1)), newDL(t, dldir))); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"tmp/stage-abc", "tmp/some-guid", "tmp/x.crdownload", ".failed.123.tmp", ".meta/.AF1QipX.456.tmp"} {
		if exists(filepath.Join(dldir, p)) {
			t.Errorf("%s not swept", p)
		}
	}
	if !exists(filepath.Join(dldir, ".meta", "AF1QipKEEP0001.json")) || !exists(filepath.Join(dldir, "AF1QipKEEP0001", "keep.jpg")) {
		t.Error("real data was swept")
	}
}

func TestPublishReplacesEmptyPlaceholderAtomicallyAndRefusesRealContent(t *testing.T) {
	dldir := t.TempDir()
	id := ids(1)[0]
	placeholder(t, dldir, id, "old.jpg", "") // an old crash's empty file
	src := newSource(day(id, 1))
	src.details[id] = Details{FileName: "IMG_1.jpg", Edited: true}
	src.targets = func(it Item) []Target {
		return []Target{
			{URL: dlURL("e"), FileName: it.FileName, IsEdited: true},
			{URL: dlURL("o"), FileName: it.FileName, IsOriginal: true},
		}
	}
	dl := newDL(t, dldir)
	dl.suggested[dlURL("e")], dl.suggested[dlURL("o")] = "IMG_1.jpg", "IMG_1.jpg"
	if _, err := Run(context.Background(), quietCfg(dldir, src, dl)); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Join(dldir, id))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if fmt.Sprint(names) != "[IMG_1.jpg IMG_1_original.jpg]" {
		t.Errorf("folder holds %v", names)
	}

	// direct checks on publish
	stage := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(stage, "a.jpg"), []byte("a"), 0o600))
	dst := filepath.Join(t.TempDir(), "AF1QipX")
	must(os.MkdirAll(filepath.Join(dst, "sub"), 0o700))
	if err := publish(stage, dst); err == nil {
		t.Error("a folder with a subdirectory was replaced")
	}
	must(os.RemoveAll(dst))
	must(os.MkdirAll(dst, 0o700))
	must(os.WriteFile(filepath.Join(dst, "real.jpg"), []byte("real"), 0o600))
	if err := publish(stage, dst); err == nil || readFile(t, filepath.Join(dst, "real.jpg")) != "real" {
		t.Error("a folder with real content was replaced")
	}
}

func TestPagerStopsOnCursorCycles(t *testing.T) {
	k := ids(4)
	src := &cycleSource{fakeSource: newSource(day(k[0], 4), day(k[1], 3)), pages: [][]Item{
		{day(k[0], 4), day(k[1], 3)}, {day(k[2], 2), day(k[3], 1)},
	}}
	dldir := t.TempDir()
	_, err := Run(context.Background(), quietCfg(dldir, src, newDL(t, dldir)))
	if !errors.Is(err, gperr.ErrSchemaDrift) {
		t.Fatalf("want drift, got %v", err)
	}
	if src.calls > 12 {
		t.Errorf("%d requests before giving up", src.calls)
	}
}

// cycleSource pages A -> B -> A -> B ... forever, re-sending the same keys.
type cycleSource struct {
	*fakeSource
	pages [][]Item
	calls int
}

func (c *cycleSource) ListPage(ctx context.Context, cursor string, from, to time.Time) ([]Item, int, string, error) {
	c.calls++
	i := c.calls % 2
	return c.pages[i], len(c.pages[i]), "c" + strconv.Itoa(i), nil
}

func TestInterruptedDownloadOnAFullDiskIsRunLevel(t *testing.T) {
	for name, tc := range map[string]struct {
		free  uint64
		fatal bool
	}{"disk full": {0, true}, "disk fine": {100 << 30, false}} {
		t.Run(name, func(t *testing.T) {
			dldir := t.TempDir()
			id := ids(1)[0]
			dl := newDL(t, dldir)
			dl.errs[dlURL(id)] = fmt.Errorf("%w (x.jpg)", dlmgr.ErrInterrupted)
			cfg := quietCfg(dldir, newSource(day(id, 1)), dl)
			cfg.FreeBytes = func(string) (uint64, error) { return tc.free, nil }
			sum, err := Run(context.Background(), cfg)
			if tc.fatal {
				if !errors.Is(err, syscall.ENOSPC) || sum.Failed != 0 {
					t.Errorf("%v %+v", err, sum)
				}
			} else if err != nil || sum.Failed != 1 {
				t.Errorf("%v %+v", err, sum)
			}
		})
	}
}

func TestSidecarFailureAfterPublishKeepsTheItem(t *testing.T) {
	dldir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dldir, ".meta"), []byte("a file, so .meta cannot be a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := ids(1)[0]
	sum, err := Run(context.Background(), quietCfg(dldir, newSource(day(id, 1)), newDL(t, dldir)))
	if err != nil || sum.Downloaded != 1 || !exists(filepath.Join(dldir, id, id+".jpg")) {
		t.Fatalf("%v %+v", err, sum)
	}
}

func TestSidecarOnlyAfterFilesAreInPlace(t *testing.T) {
	dldir := t.TempDir()
	id := ids(1)[0]
	// The folder holds a real file: publish refuses, so no sidecar may exist.
	src := newSource(day(id, 1))
	dl := newDL(t, dldir)
	dl.hook = func(ctx context.Context, url string) error {
		placeholder(t, dldir, id, "appeared.jpg", "real") // appears while downloading
		return nil
	}
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil || sum.Failed != 1 {
		t.Fatalf("%v %+v", err, sum)
	}
	if exists(filepath.Join(dldir, ".meta", id+".json")) {
		t.Error("sidecar written for an item that was not published")
	}
}

func TestMTimeWithoutOffsetSurvivesDSTFallBack(t *testing.T) {
	old := time.Local
	defer func() { time.Local = old }()
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	time.Local = paris
	// 2026-10-25: 02:30 happens twice in Paris; this is the second one (UTC+1).
	instant := time.Date(2026, 10, 25, 1, 30, 7, 0, time.UTC)
	it := item("AF1QipTEST0009", instant, 0)
	it.HasTZOffset = false
	if got := it.MTime(); !got.Equal(instant) {
		t.Errorf("MTime = %v, want the instant %v", got, instant)
	}
	// With an offset it is still the instant (not the wall clock read in Local).
	it = item("AF1QipTEST0010", time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), time.Hour)
	if got, want := it.MTime(), time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("MTime = %v, want %v", got, want)
	}
}

func TestToBoundIsInclusiveLikeStock(t *testing.T) {
	dldir := t.TempDir()
	k := ids(2)
	src := newSource(
		item(k[0], time.Date(2026, 3, 22, 0, 0, 0, 0, time.UTC), 0), // exactly at the end bound
		item(k[1], time.Date(2026, 3, 21, 12, 0, 0, 0, time.UTC), 0),
	)
	cfg := quietCfg(dldir, src, newDL(t, dldir))
	cfg.To = time.Date(2026, 3, 22, 0, 0, 0, 0, time.UTC)
	sum, err := Run(context.Background(), cfg)
	if err != nil || sum.Downloaded != 2 {
		t.Fatalf("%v %+v", err, sum)
	}
}

func TestRemovedRefusesSuspiciousLists(t *testing.T) {
	t.Run("many local folders missing", func(t *testing.T) {
		dldir := t.TempDir()
		k := ids(2)
		for i := 0; i < 80; i++ {
			placeholder(t, dldir, "AF1QipOLD"+strconv.Itoa(1000+i), "a.jpg", "x")
		}
		cfg := quietCfg(dldir, newSource(day(k[0], 2), day(k[1], 1)), newDL(t, dldir))
		cfg.Removed = true
		if _, err := Run(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		if exists(filepath.Join(dldir, ".removed")) {
			t.Error(".removed written for a list that looks like a truncated listing")
		}
	})
	t.Run("listing shorter than the last complete one", func(t *testing.T) {
		dldir := t.TempDir()
		k, items := manyItems(10)
		for _, id := range k {
			placeholder(t, dldir, id, "a.jpg", "x")
		}
		placeholder(t, dldir, "AF1QipGONE0001", "a.jpg", "x")
		cfg := quietCfg(dldir, newSource(items...), newDL(t, dldir))
		cfg.Removed = true
		if _, err := Run(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		if readFile(t, filepath.Join(dldir, ".removed")) != "AF1QipGONE0001" {
			t.Fatal("normal case broken")
		}
		if strings.TrimSpace(readFile(t, filepath.Join(dldir, ".meta", ".library_count"))) != "10" {
			t.Error("library count not stored")
		}
		os.Remove(filepath.Join(dldir, ".removed"))
		cfg.Source = newSource(items[:5]...) // listing ends early
		if _, err := Run(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		if exists(filepath.Join(dldir, ".removed")) {
			t.Error(".removed written after a truncated listing")
		}
	})
}

func TestAlbumSyncJoinsOnDedupKeyAndKeepsAlbumOnlyItemsUnderTheirScopedKey(t *testing.T) {
	dldir := t.TempDir()
	k := ids(4)
	src := newSource(day(k[0], 4), day(k[1], 3), day(k[2], 2), day(k[3], 1))
	// album keys are album-scoped; only the dedup key matches the library
	a0, a1, a2, a3, a4 := day("ALBUMSCOPED0001", 4), day("ALBUMSCOPED0002", 2), day("ALBUMSCOPED0003", 9), day("ALBUMSCOPED0004", 8), day("ALBUMSCOPED0005", 7)
	a0.DedupKey, a1.DedupKey, a2.DedupKey, a3.DedupKey, a4.DedupKey = "DEDUP-"+k[0], "DEDUP-"+k[2], "DEDUP-NOT-IN-LIBRARY", "DEDUP-NOT-IN-LIBRARY-EITHER", "DEDUP-NOT-IN-LIBRARY-THIRD"
	a2.IsVideo = true // other people's video (a2) and photos (a3, a4): all are fetched, but the source cannot resolve a4
	src.albumItems = map[string][]Item{"ALBUMKEY1234": {a0, a1, a2, a3, a4}}
	album := &albumSeen{}
	src.targetsErr = func(it Item) error {
		if it.Album != "" {
			if it.Album != "ALBUMKEY1234" {
				return errors.New("wrong album context")
			}
			album.seen = append(album.seen, it.Key)
			if it.Key == "ALBUMSCOPED0005" {
				return fmt.Errorf("%w: no share key", ErrAlbumPhotoUnfetchable)
			}
		}
		return nil
	}
	dl := newDL(t, dldir)
	cfg := quietCfg(dldir, src, dl)
	cfg.Album = "ALBUMKEY1234"
	sum, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Downloaded != 4 || sum.AlbumOnly != 3 || sum.AlbumUnfetchable != 1 || sum.Failed != 1 {
		t.Errorf("summary %+v", sum)
	}
	for _, id := range []string{"ALBUMSCOPED0003", "ALBUMSCOPED0004"} {
		if !exists(filepath.Join(dldir, id, id+".jpg")) {
			t.Errorf("album-only item %s not saved under its album-scoped key", id)
		}
	}
	if exists(filepath.Join(dldir, "ALBUMSCOPED0005")) || !strings.Contains(readFile(t, filepath.Join(dldir, ".failed")), "ALBUMSCOPED0005") {
		t.Error("an album photo the source cannot resolve must fail like any item: not saved, listed in .failed")
	}
	if len(album.seen) < 3 {
		t.Errorf("album-only items are looked up in the album context: %v", album.seen)
	}
	for _, id := range []string{k[0], k[2]} {
		if !exists(filepath.Join(dldir, id, id+".jpg")) {
			t.Errorf("library id %s not downloaded", id)
		}
	}
	if exists(filepath.Join(dldir, "ALBUMSCOPED0001")) || exists(filepath.Join(dldir, k[1])) {
		t.Error("wrong folders created")
	}
}

func TestListWithDedupKeyAndResolve(t *testing.T) {
	k := ids(3)
	src := newSource(day(k[0], 3), day(k[1], 2), day(k[2], 1))
	a0, a1 := day("ALBUMSCOPED0001", 3), day("ALBUMSCOPED0002", 9)
	a0.DedupKey, a1.DedupKey = "DEDUP-"+k[1], "DEDUP-ELSEWHERE"
	src.albumItems = map[string][]Item{"ALBUMKEY1234": {a0, a1}}

	var out bytes.Buffer
	if _, err := ListItems(context.Background(), ListConfig{Source: src, Limit: -1, Out: &out}); err != nil {
		t.Fatal(err)
	}
	var l map[string]any
	_ = json.Unmarshal([]byte(strings.Split(out.String(), "\n")[0]), &l)
	if l["dedup_key"] != "DEDUP-"+k[0] {
		t.Errorf("library line: %v", l)
	}
	if _, ok := l["library_id"]; ok {
		t.Error("library_id on a library listing")
	}

	out.Reset()
	calls := src.pageCalls
	if _, err := ListItems(context.Background(), ListConfig{Source: src, Album: "ALBUMKEY1234", Limit: -1, Out: &out}); err != nil {
		t.Fatal(err)
	}
	if src.pageCalls != calls {
		t.Error("the library was listed without -resolve")
	}
	if strings.Contains(out.String(), "library_id") || !strings.Contains(out.String(), `"dedup_key":"DEDUP-`+k[1]) {
		t.Errorf("album without resolve: %s", out.String())
	}

	out.Reset()
	if _, err := ListItems(context.Background(), ListConfig{Source: src, Album: "ALBUMKEY1234", Resolve: true, Limit: -1, Out: &out}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var r0, r1 map[string]any
	_ = json.Unmarshal([]byte(lines[0]), &r0)
	_ = json.Unmarshal([]byte(lines[1]), &r1)
	if r0["id"] != "ALBUMSCOPED0001" || r0["library_id"] != k[1] {
		t.Errorf("resolved line: %v", r0)
	}
	if _, ok := r1["library_id"]; ok {
		t.Errorf("unresolvable item got a library_id: %v", r1)
	}
}

func TestStaleTargetsAreRefreshedBeforeUse(t *testing.T) {
	dldir := t.TempDir()
	id := ids(1)[0]
	src := newSource(day(id, 1))
	var calls atomic.Int32
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cfg := quietCfg(dldir, src, newDL(t, dldir))
	cfg.Now = func() time.Time { return base.Add(time.Duration(calls.Add(1)-1) * 10 * time.Minute) }
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(src.targetCalls) != 2 || len(src.targetCalls[1]) != 1 {
		t.Errorf("target calls: %v", src.targetCalls)
	}
	// fresh targets are not asked for again
	dldir2 := t.TempDir()
	src2 := newSource(day(id, 1))
	if _, err := Run(context.Background(), quietCfg(dldir2, src2, newDL(t, dldir2))); err != nil {
		t.Fatal(err)
	}
	if len(src2.targetCalls) != 1 {
		t.Errorf("target calls: %v", src2.targetCalls)
	}
}

func TestSessionCheckOnStartTimeoutsAndBeforeTheStreakStop(t *testing.T) {
	_, items := manyItems(6)
	k := ids(6)
	mk := func() (string, *fakeDL, Config) {
		dldir := t.TempDir()
		dl := newDL(t, dldir)
		for _, id := range k {
			dl.errs[dlURL(id)] = fmt.Errorf("%w within 60s", dlmgr.ErrStartTimeout)
		}
		cfg := quietCfg(dldir, newSource(items...), dl)
		cfg.MaxFailures = 3
		return dldir, dl, cfg
	}
	_, _, cfg := mk()
	var checks int
	cfg.CheckSession = func(context.Context) error { checks++; return gperr.ErrSignedOut }
	if _, err := Run(context.Background(), cfg); !errors.Is(err, gperr.ErrSignedOut) || checks != 1 {
		t.Errorf("err=%v checks=%d", err, checks)
	}
	_, _, cfg = mk()
	cfg.CheckSession = func(context.Context) error { return nil }
	if _, err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "consecutive") {
		t.Errorf("err=%v", err)
	}
	// a session that died only shows when the streak stops the run
	dldir := t.TempDir()
	dl := newDL(t, dldir)
	for _, id := range k {
		dl.errs[dlURL(id)] = dlmgr.ErrStalled
	}
	cfg = quietCfg(dldir, newSource(items...), dl)
	cfg.MaxFailures = 3
	cfg.CheckSession = func(context.Context) error { return gperr.ErrSignedOut }
	if _, err := Run(context.Background(), cfg); !errors.Is(err, gperr.ErrSignedOut) {
		t.Errorf("streak stop did not report the signed-out session: %v", err)
	}
}

func TestSmallLimitAsksDetailsForFewItems(t *testing.T) {
	dldir := t.TempDir()
	_, items := manyItems(60)
	src := newSource(items...)
	cfg := quietCfg(dldir, src, newDL(t, dldir))
	cfg.Limit = 3
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(src.detailsKeys) == 0 || len(src.detailsKeys[0]) > 3 {
		t.Errorf("details calls: %v", src.detailsKeys)
	}
	// unlimited runs batch ~50 per request
	dldir2 := t.TempDir()
	src2 := newSource(items...)
	if _, err := Run(context.Background(), quietCfg(dldir2, src2, newDL(t, dldir2))); err != nil {
		t.Fatal(err)
	}
	if len(src2.detailsKeys) != 2 || len(src2.detailsKeys[0]) != 50 {
		t.Errorf("details calls: %v", src2.detailsKeys)
	}
}

func TestZipDownloadIsRejectedAndLogged(t *testing.T) {
	dldir := t.TempDir()
	id := ids(1)[0]
	src := newSource(day(id, 1))
	dl := newDL(t, dldir)
	dl.suggested[dlURL(id)] = "PXL_0001.MP.zip"
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil || sum.Failed != 1 || exists(filepath.Join(dldir, id)) {
		t.Fatalf("%v %+v", err, sum)
	}
	if lines := failedLines(t, dldir); len(lines) != 1 || !strings.Contains(lines[0], "zip") {
		t.Errorf(".failed: %v", lines)
	}
	if left := dl.tmpLeft(t); len(left) != 0 {
		t.Errorf("tmp: %v", left)
	}
}

func TestFormatFailedLine(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600))
	got := FormatFailedLine("AF1QipTEST0001", at, "boom\twith  tabs\nand\r\nlines")
	want := "AF1QipTEST0001\t2026-01-02T02:04:05Z\tboom with tabs and lines\n"
	if got != want {
		t.Errorf("%q != %q", got, want)
	}
}

func TestTargetResolveRunsInTheWorkerRightBeforeTheDownload(t *testing.T) {
	dldir := t.TempDir()
	k := ids(2)
	src := newSource(day(k[0], 2), day(k[1], 1))
	var resolved atomic.Int32
	src.targets = func(it Item) []Target {
		return []Target{{FileName: it.FileName, IsVideo: true, Resolve: func(context.Context) (string, error) {
			resolved.Add(1)
			if it.Key == k[1] {
				return "", errors.New("pLFTfd refused")
			}
			return dlURL(it.Key), nil
		}}}
	}
	if len(src.targetCalls) != 0 {
		t.Fatal("setup")
	}
	dl := newDL(t, dldir)
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil || sum.Downloaded != 1 || sum.Failed != 1 || resolved.Load() != 2 {
		t.Fatalf("%v %+v resolved=%d", err, sum, resolved.Load())
	}
	if !exists(filepath.Join(dldir, k[0], k[0]+".jpg")) || exists(filepath.Join(dldir, k[1])) {
		t.Error("wrong files")
	}
}

type albumSeen struct{ seen []string }

func TestOneBadItemDoesNotFailItsBatch(t *testing.T) {
	dldir := t.TempDir()
	k := ids(5)
	var items []Item
	for i, id := range k {
		items = append(items, day(id, 10-i))
	}
	src := newSource(items...)
	src.targetsErr = func(it Item) error {
		if it.Key == k[2] {
			return errors.New("rpc VrseUb failed with code [5]")
		}
		return nil
	}
	sum, err := Run(context.Background(), quietCfg(dldir, src, newDL(t, dldir)))
	if err != nil || sum.Downloaded != 4 || sum.Failed != 1 {
		t.Fatalf("%v %+v", err, sum)
	}
	if exists(filepath.Join(dldir, k[2])) || !exists(filepath.Join(dldir, k[3])) {
		t.Error("wrong folders")
	}
	if lines := failedLines(t, dldir); len(lines) != 1 || !strings.HasPrefix(lines[0], k[2]+"\t") {
		t.Errorf(".failed: %v", lines)
	}
}

func TestArchivedItemsAreSkippedUnlessAsked(t *testing.T) {
	k := ids(4)
	mk := func() *fakeSource {
		src := newSource(day(k[0], 4), day(k[1], 3), day(k[2], 2), day(k[3], 1))
		src.targets = func(it Item) []Target {
			return []Target{{URL: dlURL(it.Key), FileName: it.FileName, Archived: it.Key == k[1] || it.Key == k[2]}}
		}
		return src
	}
	dldir := t.TempDir()
	cfg := quietCfg(dldir, mk(), newDL(t, dldir))
	cfg.Sidecars = true
	sum, err := Run(context.Background(), cfg)
	if err != nil || sum.Downloaded != 2 || sum.SkippedArchived != 2 || sum.Failed != 0 {
		t.Fatalf("%v %+v", err, sum)
	}
	if exists(filepath.Join(dldir, k[1])) || !exists(filepath.Join(dldir, k[0])) {
		t.Error("wrong folders")
	}

	// -n counts the items that were saved, not the archived ones that were passed over
	dldir = t.TempDir()
	cfg = quietCfg(dldir, mk(), newDL(t, dldir))
	cfg.Limit = 2
	sum, err = Run(context.Background(), cfg)
	if err != nil || sum.Downloaded != 2 || !exists(filepath.Join(dldir, k[3])) {
		t.Fatalf("%v %+v", err, sum)
	}

	dldir = t.TempDir()
	cfg = quietCfg(dldir, mk(), newDL(t, dldir))
	cfg.IncludeArchived = true
	cfg.Sidecars = true
	sum, err = Run(context.Background(), cfg)
	if err != nil || sum.Downloaded != 4 || sum.SkippedArchived != 0 {
		t.Fatalf("%v %+v", err, sum)
	}
	if !strings.Contains(readFile(t, filepath.Join(dldir, ".meta", k[1]+".json")), `"archived": true`) {
		t.Error("sidecar lacks archived")
	}
}
