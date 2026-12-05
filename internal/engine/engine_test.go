package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/cdproto/browser"

	"github.com/spraot/gphotos-cdp/internal/dlmgr"
	"github.com/spraot/gphotos-cdp/internal/gperr"
)

func TestDownloadsMissingAndSkipsExisting(t *testing.T) {
	dldir := t.TempDir()
	k := ids(4)
	src := newSource(day(k[0], 4), day(k[1], 3), day(k[2], 2), day(k[3], 1))
	dl := newDL(t, dldir)
	placeholder(t, dldir, k[1], "have.jpg", "real") // downloaded: skipped
	placeholder(t, dldir, k[2], "empty.jpg", "")    // empty file only: not downloaded
	cfg := quietCfg(dldir, src, dl)
	sum, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Listed != 4 || sum.New != 3 || sum.Downloaded != 3 || sum.Skipped != 1 || sum.Failed != 0 {
		t.Errorf("summary %+v", sum)
	}
	if readFile(t, filepath.Join(dldir, k[1], "have.jpg")) != "real" {
		t.Error("existing item was touched")
	}
	for _, id := range []string{k[0], k[2], k[3]} {
		got := readFile(t, filepath.Join(dldir, id, id+".jpg"))
		if got != "bytes of "+dlURL(id) {
			t.Errorf("%s: content %q", id, got)
		}
		if !exists(filepath.Join(dldir, ".meta", id+".json")) {
			t.Errorf("%s: no sidecar", id)
		}
	}
	if exists(filepath.Join(dldir, ".meta", k[1]+".json")) {
		t.Error("skipped item got a sidecar")
	}
	if left := dl.tmpLeft(t); len(left) != 0 {
		t.Errorf("tmp not clean: %v", left)
	}
	// nothing but item folders, .meta and tmp at the root
	entries, _ := os.ReadDir(dldir)
	for _, e := range entries {
		if e.Name() != "tmp" && e.Name() != ".meta" && !strings.HasPrefix(e.Name(), "AF1Q") {
			t.Errorf("unexpected root entry %s", e.Name())
		}
	}
}

func TestEditedItemGetsBothFiles(t *testing.T) {
	dldir := t.TempDir()
	id := ids(1)[0]
	it := day(id, 5)
	src := newSource(it)
	src.details[id] = Details{FileName: "IMG_0001.jpg", Edited: true, Caption: "a caption", Camera: "Test Cam"}
	src.targets = func(it Item) []Target {
		return []Target{
			{URL: "https://lh3.googleusercontent.com/pw/edit", FileName: it.FileName, IsEdited: true},
			{URL: "https://lh3.googleusercontent.com/pw/orig", FileName: it.FileName, IsOriginal: true},
		}
	}
	dl := newDL(t, dldir)
	dl.suggested["https://lh3.googleusercontent.com/pw/edit"] = "IMG_0001.jpg"
	dl.suggested["https://lh3.googleusercontent.com/pw/orig"] = "IMG_0001.jpg"
	if _, err := Run(context.Background(), quietCfg(dldir, src, dl)); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dldir, id, "IMG_0001.jpg")); got != "bytes of https://lh3.googleusercontent.com/pw/edit" {
		t.Errorf("edit content %q", got)
	}
	if got := readFile(t, filepath.Join(dldir, id, "IMG_0001_original.jpg")); got != "bytes of https://lh3.googleusercontent.com/pw/orig" {
		t.Errorf("original content %q", got)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dldir, ".meta", id+".json"))), &meta); err != nil {
		t.Fatal(err)
	}
	files := fmt.Sprint(meta["files"])
	if files != "[IMG_0001.jpg IMG_0001_original.jpg]" || meta["edited"] != true || meta["caption"] != "a caption" || meta["camera"] != "Test Cam" {
		t.Errorf("sidecar: %v", meta)
	}
	// nothing but the two files in <id>/
	entries, _ := os.ReadDir(filepath.Join(dldir, id))
	if len(entries) != 2 {
		t.Errorf("item folder: %v", entries)
	}
}

func TestSecondFileFailureWritesNothing(t *testing.T) {
	dldir := t.TempDir()
	id := ids(1)[0]
	src := newSource(day(id, 5))
	src.details[id] = Details{FileName: "IMG_0001.jpg", Edited: true}
	src.targets = func(it Item) []Target {
		return []Target{
			{URL: "https://lh3.googleusercontent.com/pw/edit", FileName: it.FileName, IsEdited: true},
			{URL: "https://lh3.googleusercontent.com/pw/orig", FileName: it.FileName, IsOriginal: true},
		}
	}
	dl := newDL(t, dldir)
	dl.errs["https://lh3.googleusercontent.com/pw/orig"] = dlmgr.ErrStalled
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Failed != 1 || sum.Downloaded != 0 {
		t.Errorf("summary %+v", sum)
	}
	if exists(filepath.Join(dldir, id)) {
		t.Error("item folder exists after a failure")
	}
	if exists(filepath.Join(dldir, ".meta", id+".json")) {
		t.Error("sidecar written for a failed item")
	}
	if left := dl.tmpLeft(t); len(left) != 0 {
		t.Errorf("tmp not clean: %v", left)
	}
	lines := failedLines(t, dldir)
	if len(lines) != 1 {
		t.Fatalf(".failed: %v", lines)
	}
	parts := strings.Split(lines[0], "\t")
	if len(parts) != 3 || parts[0] != id || !strings.Contains(parts[2], "stalled") {
		t.Errorf(".failed line %q", lines[0])
	}
	if _, err := time.Parse(time.RFC3339, parts[1]); err != nil {
		t.Errorf("timestamp: %v", err)
	}
}

func TestMTimeFromOffsetMs(t *testing.T) {
	old := time.Local
	defer func() { time.Local = old }()
	time.Local = time.FixedZone("TESTZONE", -5*3600)

	// 03:04:05 UTC with a +1h zone: the photo's wall clock is 04:04:05, which
	// stock interprets in the local zone.
	it := item("AF1QipTEST0001", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), time.Hour)
	want := time.Date(2026, 1, 2, 4, 4, 5, 0, time.Local)
	if got := it.MTime(); !got.Equal(want) {
		t.Errorf("MTime = %v, want %v", got, want)
	}
	// negative offset and date rollover
	it = item("AF1QipTEST0002", time.Date(2026, 1, 1, 2, 0, 30, 0, time.UTC), -5*time.Hour-30*time.Minute)
	want = time.Date(2025, 12, 31, 20, 30, 30, 0, time.Local)
	if got := it.MTime(); !got.Equal(want) {
		t.Errorf("MTime = %v, want %v", got, want)
	}
	// no offset: the capture instant itself
	it = item("AF1QipTEST0003", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), 0)
	it.HasTZOffset = false
	if got := it.MTime(); !got.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("no-offset MTime = %v", got)
	}

	// and it is what lands on the files
	dldir := t.TempDir()
	id := "AF1QipTEST0001"
	src := newSource(item(id, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), time.Hour))
	if _, err := Run(context.Background(), quietCfg(dldir, src, newDL(t, dldir))); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dldir, id, id+".jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 1, 2, 4, 4, 5, 0, time.Local); !st.ModTime().Equal(want) {
		t.Errorf("file mtime %v, want %v", st.ModTime(), want)
	}
}

func TestSidecarContents(t *testing.T) {
	dldir := t.TempDir()
	id := ids(1)[0]
	it := item(id, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), 2*time.Hour)
	it.IsVideo, it.DurationMs, it.Favourite, it.Archived = true, 12000, true, true
	lat, lng := 10.5, -20.25
	it.Lat, it.Lng, it.Place = &lat, &lng, "Testville"
	src := newSource(it)
	src.details[id] = Details{FileName: "VID_1.mp4", Size: 99}
	cfg := quietCfg(dldir, src, newDL(t, dldir))
	cfg.IncludeArchived = true
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dldir, ".meta", id+".json"))), &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"schema_version": float64(1), "id": id,
		"capture_time_utc": "2026-01-02T03:04:05Z", "capture_time_local": "2026-01-02T05:04:05+02:00",
		"timezone_offset_ms": float64(7200000), "upload_time_utc": "2026-01-02T04:04:05Z",
		"width": float64(4000), "height": float64(3000), "video": true, "video_duration_ms": float64(12000),
		"favourite": true, "archived": true, "edited": false,
		"latitude": 10.5, "longitude": -20.25, "place": "Testville",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %v, want %v", k, m[k], v)
		}
	}
	if _, ok := m["caption"]; ok {
		t.Error("unknown caption must be omitted")
	}
	// the sidecar is outside the item folder
	if entries, _ := os.ReadDir(filepath.Join(dldir, id)); len(entries) != 1 {
		t.Errorf("item folder: %v", entries)
	}

	// -sidecars=false
	dldir2 := t.TempDir()
	cfg = quietCfg(dldir2, src, newDL(t, dldir2))
	cfg.IncludeArchived = true
	cfg.Sidecars = false
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dldir2, ".meta")) {
		t.Error(".meta created with sidecars disabled")
	}
}

func TestFailedFileRewrittenPerRun(t *testing.T) {
	dldir := t.TempDir()
	k := ids(5)
	// k0 failed before, succeeds now. k1 failed before, fails again.
	// k2 failed before and is not listed this run (kept). k3 failed before
	// and is listed with files on disk (dropped). k4 is a new failure.
	src := newSource(day(k[0], 5), day(k[1], 4), day(k[4], 3), day(k[3], 2))
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	prev := ""
	for _, id := range []string{k[0], k[1], k[2], k[3]} {
		prev += id + "\t" + old + "\told error\n"
	}
	if err := os.WriteFile(filepath.Join(dldir, ".failed"), []byte(prev), 0o644); err != nil {
		t.Fatal(err)
	}
	placeholder(t, dldir, k[3], "now.jpg", "x")
	dl := newDL(t, dldir)
	dl.errs[dlURL(k[1])] = dlmgr.ErrInterrupted
	dl.errs[dlURL(k[4])] = errors.New("boom\twith\ttabs\nand newline")
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Failed != 2 || sum.Downloaded != 1 {
		t.Errorf("summary %+v", sum)
	}
	lines := failedLines(t, dldir)
	got := map[string]string{}
	for _, l := range lines {
		p := strings.Split(l, "\t")
		if len(p) != 3 {
			t.Fatalf("malformed line %q", l)
		}
		if _, dup := got[p[0]]; dup {
			t.Errorf("duplicate id %s", p[0])
		}
		got[p[0]] = p[1] + "|" + p[2]
	}
	if len(got) != 3 {
		t.Fatalf(".failed ids: %v", got)
	}
	if _, ok := got[k[0]]; ok {
		t.Error("succeeded item still in .failed")
	}
	if _, ok := got[k[3]]; ok {
		t.Error("item with files still in .failed")
	}
	if !strings.HasPrefix(got[k[2]], old+"|old error") {
		t.Errorf("unattempted entry not kept as is: %q", got[k[2]])
	}
	if strings.HasPrefix(got[k[1]], old) || !strings.Contains(got[k[1]], "interrupted") {
		t.Errorf("repeated failure not refreshed: %q", got[k[1]])
	}
	if !strings.Contains(got[k[4]], "boom with tabs and newline") {
		t.Errorf("error text not flattened: %q", got[k[4]])
	}

	// a clean run removes the file
	dl.errs = map[string]error{}
	if _, err := Run(context.Background(), quietCfg(dldir, newSource(day(k[1], 4), day(k[4], 3)), dl)); err != nil {
		t.Fatal(err)
	}
	lines = failedLines(t, dldir)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], k[2]) {
		t.Errorf("after clean run: %v", lines)
	}
}

func TestConsecutiveFailuresStopTheRun(t *testing.T) {
	dldir := t.TempDir()
	k := ids(10)
	var items []Item
	for i, id := range k {
		items = append(items, day(id, 10-i))
	}
	src := newSource(items...)
	dl := newDL(t, dldir)
	for _, id := range k {
		dl.errs[dlURL(id)] = dlmgr.ErrStartTimeout
	}
	cfg := quietCfg(dldir, src, dl)
	cfg.MaxFailures = 3
	sum, err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "3 consecutive") {
		t.Fatalf("want consecutive failure error, got %v", err)
	}
	if sum.Failed != 3 || len(dl.fetched) != 3 {
		t.Errorf("failed=%d fetched=%d, want 3", sum.Failed, len(dl.fetched))
	}
	if len(failedLines(t, dldir)) != 3 {
		t.Errorf(".failed: %v", failedLines(t, dldir))
	}
}

func TestSuccessResetsStreakAndPreviouslyFailedDontCount(t *testing.T) {
	dldir := t.TempDir()
	k := ids(8)
	var items []Item
	for i, id := range k {
		items = append(items, day(id, 10-i))
	}
	src := newSource(items...)
	dl := newDL(t, dldir)
	// fail, fail, ok, fail, fail, ok ...: never 3 in a row
	for _, i := range []int{0, 1, 3, 4, 6, 7} {
		dl.errs[dlURL(k[i])] = dlmgr.ErrStalled
	}
	cfg := quietCfg(dldir, src, dl)
	cfg.MaxFailures = 3
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("streak should have been reset: %v", err)
	}

	// All six are now in .failed: failing again does not count toward the cap.
	cfg = quietCfg(dldir, newSource(items...), dl)
	cfg.MaxFailures = 3
	sum, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("previously failed items must not trip the cap: %v", err)
	}
	if sum.Failed != 6 {
		t.Errorf("failed %d, want 6", sum.Failed)
	}
}

func TestLimitStopsAfterNNewItems(t *testing.T) {
	dldir := t.TempDir()
	k := ids(30)
	var items []Item
	for i, id := range k {
		items = append(items, day(id, 30-i))
	}
	src := newSource(items...)
	dl := newDL(t, dldir)
	placeholder(t, dldir, k[0], "have.jpg", "x")
	dl.errs[dlURL(k[1])] = dlmgr.ErrStalled // a failure gives its place back
	cfg := quietCfg(dldir, src, dl)
	cfg.Limit = 3
	sum, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Downloaded != 3 || sum.Failed != 1 || sum.New != 3 {
		t.Errorf("summary %+v", sum)
	}
	for _, id := range []string{k[2], k[3], k[4]} {
		if !exists(filepath.Join(dldir, id, id+".jpg")) {
			t.Errorf("%s not downloaded", id)
		}
	}
	if exists(filepath.Join(dldir, k[5])) {
		t.Error("downloaded beyond -n")
	}
	if src.pageCalls >= 12 {
		t.Errorf("listing did not stop early: %d pages", src.pageCalls)
	}
}

func TestLimitZeroDownloadsNothing(t *testing.T) {
	dldir := t.TempDir()
	src := newSource(day(ids(1)[0], 1))
	cfg := quietCfg(dldir, src, newDL(t, dldir))
	cfg.Limit = 0
	sum, err := Run(context.Background(), cfg)
	if err != nil || sum.Downloaded != 0 {
		t.Fatalf("%v %+v", err, sum)
	}
}

func TestFromToBoundsOnWallClockAndEarlyStop(t *testing.T) {
	dldir := t.TempDir()
	k := ids(8)
	// newest first
	items := []Item{
		item(k[0], time.Date(2026, 3, 22, 12, 0, 0, 0, time.UTC), 0), // after to
		item(k[1], time.Date(2026, 3, 21, 23, 30, 0, 0, time.UTC), 0),
		// 23:30 UTC on the 21st with +2h is 01:30 on the 22nd locally: after to
		item(k[2], time.Date(2026, 3, 21, 23, 30, 0, 0, time.UTC), 2*time.Hour),
		item(k[3], time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC), 0), // in
		// 23:30 UTC on the 19th with +2h is 01:30 on the 20th locally: in
		item(k[4], time.Date(2026, 3, 19, 23, 30, 0, 0, time.UTC), 2*time.Hour),
		// 00:30 UTC on the 20th with -2h is 22:30 on the 19th locally: before from
		item(k[5], time.Date(2026, 3, 20, 0, 30, 0, 0, time.UTC), -2*time.Hour),
		item(k[6], time.Date(2026, 3, 18, 12, 0, 0, 0, time.UTC), 0),
		item(k[7], time.Date(2026, 3, 17, 12, 0, 0, 0, time.UTC), 0),
	}
	src := newSource(items...)
	src.pageSize = 2
	dl := newDL(t, dldir)
	cfg := quietCfg(dldir, src, dl)
	cfg.From = time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)
	cfg.To = time.Date(2026, 3, 22, 0, 0, 0, 0, time.UTC) // -to 2026-03-21, inclusive day
	sum, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, id := range k {
		if exists(filepath.Join(dldir, id)) {
			got = append(got, id)
		}
	}
	want := []string{k[1], k[3], k[4]}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("downloaded %v, want %v", got, want)
	}
	if sum.Listed != 3 {
		t.Errorf("listed %d", sum.Listed)
	}
	// pages: [0,1] [2,3] [4,5] [6,7]; the page [6,7] is far below the lower
	// bound (slack included) so listing stops there or before, never past it
	if src.pageCalls > 4 {
		t.Errorf("page calls %d", src.pageCalls)
	}
	// an old-only window stops before reading the whole library
	src2 := newSource(items...)
	src2.pageSize = 1
	cfg2 := quietCfg(t.TempDir(), src2, newDL(t, cfg.DownloadDir))
	cfg2.DownloadDir = t.TempDir()
	cfg2.Downloader = newDL(t, cfg2.DownloadDir)
	cfg2.From = time.Date(2026, 3, 21, 0, 0, 0, 0, time.UTC)
	if _, err := Run(context.Background(), cfg2); err != nil {
		t.Fatal(err)
	}
	if src2.pageCalls >= 8 {
		t.Errorf("listing did not stop at the lower bound: %d calls", src2.pageCalls)
	}
}

func TestRunLevelErrorsAreFatalAndNotRecorded(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(*fakeSource, *fakeDL, string)
		is    error
	}{
		"signed out while listing": {func(s *fakeSource, _ *fakeDL, _ string) { s.listErr = gperr.ErrSignedOut }, gperr.ErrSignedOut},
		"signed out in details":    {func(s *fakeSource, _ *fakeDL, _ string) { s.detailsErr = gperr.ErrSignedOut }, gperr.ErrSignedOut},
		"blocked":                  {func(s *fakeSource, _ *fakeDL, _ string) { s.detailsErr = gperr.ErrBlocked }, gperr.ErrBlocked},
		"schema drift":             {func(s *fakeSource, _ *fakeDL, _ string) { s.listErr = fmt.Errorf("canary: %w", gperr.ErrSchemaDrift) }, gperr.ErrSchemaDrift},
		"disk full": {func(_ *fakeSource, d *fakeDL, id string) {
			d.errs[dlURL(id)] = fmt.Errorf("write: %w", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC})
		}, syscall.ENOSPC},
	} {
		t.Run(name, func(t *testing.T) {
			dldir := t.TempDir()
			id := ids(1)[0]
			src := newSource(day(id, 3))
			dl := newDL(t, dldir)
			tc.setup(src, dl, id)
			sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
			if !errors.Is(err, tc.is) {
				t.Fatalf("want %v, got %v", tc.is, err)
			}
			if sum.Failed != 0 || exists(filepath.Join(dldir, ".failed")) {
				t.Errorf("run-level error recorded as item failure: %+v", sum)
			}
			if exists(filepath.Join(dldir, id)) {
				t.Error("files written")
			}
		})
	}
	if msg := gperr.ErrSignedOut.Error(); !strings.HasPrefix(msg, "login failed") {
		t.Errorf("signed-out message %q", msg)
	}
}

func TestSignedOutMidRunStopsAndLeavesNothing(t *testing.T) {
	dldir := t.TempDir()
	k := ids(6)
	var items []Item
	for i, id := range k {
		items = append(items, day(id, 10-i))
	}
	src := newSource(items...)
	dl := newDL(t, dldir)
	dl.errs[dlURL(k[2])] = gperr.ErrSignedOut // the session dies while fetching the third item
	_, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if !errors.Is(err, gperr.ErrSignedOut) {
		t.Fatalf("got %v", err)
	}
	if !exists(filepath.Join(dldir, k[0])) || !exists(filepath.Join(dldir, k[1])) {
		t.Error("items before the sign-out are missing")
	}
	if exists(filepath.Join(dldir, k[2])) || exists(filepath.Join(dldir, k[3])) {
		t.Error("items after the sign-out were written")
	}
	if exists(filepath.Join(dldir, ".failed")) {
		t.Error("sign-out recorded in .failed")
	}
}

func TestCancellationLeavesNoFilesNorFailures(t *testing.T) {
	dldir := t.TempDir()
	k := ids(4)
	var items []Item
	for i, id := range k {
		items = append(items, day(id, 10-i))
	}
	src := newSource(items...)
	dl := newDL(t, dldir)
	started := make(chan struct{}, 4)
	dl.hook = func(ctx context.Context, url string) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cfg := quietCfg(dldir, src, dl)
	cfg.Workers = 2
	done := make(chan error, 1)
	go func() { _, err := Run(ctx, cfg); done <- err }()
	<-started
	<-started
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	for _, id := range k {
		if exists(filepath.Join(dldir, id)) {
			t.Errorf("%s written after cancel", id)
		}
	}
	if exists(filepath.Join(dldir, ".failed")) {
		t.Error("cancelled items recorded as failures")
	}
	if left := dl.tmpLeft(t); len(left) != 0 {
		t.Errorf("tmp: %v", left)
	}
}

func TestWorkersRunConcurrentlyUpToLimit(t *testing.T) {
	dldir := t.TempDir()
	k := ids(12)
	var items []Item
	for i, id := range k {
		items = append(items, day(id, 20-i))
	}
	dl := newDL(t, dldir)
	dl.hook = func(ctx context.Context, url string) error {
		time.Sleep(15 * time.Millisecond)
		return nil
	}
	cfg := quietCfg(dldir, newSource(items...), dl)
	cfg.Workers = 3
	sum, err := Run(context.Background(), cfg)
	if err != nil || sum.Downloaded != 12 {
		t.Fatalf("%v %+v", err, sum)
	}
	if m := dl.max.Load(); m < 2 || m > 3 {
		t.Errorf("max concurrent downloads %d, want 2..3", m)
	}
	cfg.Workers = 50
	cfg.DownloadDir = t.TempDir()
	dl2 := newDL(t, cfg.DownloadDir)
	dl2.hook = dl.hook
	cfg.Downloader = dl2
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if m := dl2.max.Load(); m > 8 {
		t.Errorf("workers not capped at 8: %d", m)
	}
}

func TestRemovedOnlyOnCompleteListing(t *testing.T) {
	setup := func(t *testing.T) (string, *fakeSource, *fakeDL) {
		dldir := t.TempDir()
		k := ids(3)
		placeholder(t, dldir, k[0], "a.jpg", "x")
		placeholder(t, dldir, k[1], "b.jpg", "x")
		placeholder(t, dldir, "AF1QipTESTgone", "c.jpg", "x") // not in the library any more
		return dldir, newSource(day(k[0], 3), day(k[1], 2)), newDL(t, dldir)
	}
	removedPath := func(d string) string { return filepath.Join(d, ".removed") }

	t.Run("complete listing", func(t *testing.T) {
		dldir, src, dl := setup(t)
		cfg := quietCfg(dldir, src, dl)
		cfg.Removed = true
		if _, err := Run(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, removedPath(dldir)); got != "AF1QipTESTgone" {
			t.Errorf(".removed = %q", got)
		}
		if !exists(filepath.Join(dldir, "AF1QipTESTgone", "c.jpg")) {
			t.Error("a local file was deleted")
		}
		// the stale list goes away once nothing is missing
		if err := os.RemoveAll(filepath.Join(dldir, "AF1QipTESTgone")); err != nil {
			t.Fatal(err)
		}
		if _, err := Run(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		if exists(removedPath(dldir)) {
			t.Error("stale .removed kept")
		}
	})
	for name, mod := range map[string]func(*Config){
		"from bound": func(c *Config) { c.From = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC) },
		"to bound":   func(c *Config) { c.To = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC) },
		"limit":      func(c *Config) { c.Limit = 5 },
		"album": func(c *Config) {
			c.Album = "ALBUMKEY1234"
			c.Source.(*fakeSource).albumItems = map[string][]Item{"ALBUMKEY1234": {day(ids(3)[0], 3)}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dldir, src, dl := setup(t)
			cfg := quietCfg(dldir, src, dl)
			cfg.Removed = true
			mod(&cfg)
			if _, err := Run(context.Background(), cfg); err != nil {
				t.Fatal(err)
			}
			if exists(removedPath(dldir)) {
				t.Errorf(".removed written for a partial listing")
			}
		})
	}
	t.Run("empty listing is drift, not mass removal", func(t *testing.T) {
		dldir, _, dl := setup(t)
		cfg := quietCfg(dldir, newSource(), dl)
		cfg.Removed = true
		if _, err := Run(context.Background(), cfg); !errors.Is(err, gperr.ErrSchemaDrift) {
			t.Fatalf("want drift, got %v", err)
		}
		if exists(removedPath(dldir)) {
			t.Error(".removed written")
		}
	})
	t.Run("not requested", func(t *testing.T) {
		dldir, src, dl := setup(t)
		if _, err := Run(context.Background(), quietCfg(dldir, src, dl)); err != nil {
			t.Fatal(err)
		}
		if exists(removedPath(dldir)) {
			t.Error(".removed written without -removed")
		}
	})
}

func TestUnsafeOrUnknownShapesAreDrift(t *testing.T) {
	for _, key := range []string{"../escape00", "a/b/c/d/e/f/g", "short", ".hidden0000", ""} {
		dldir := t.TempDir()
		src := newSource(day(key, 1))
		_, err := Run(context.Background(), quietCfg(dldir, src, newDL(t, dldir)))
		if !errors.Is(err, gperr.ErrSchemaDrift) {
			t.Errorf("key %q: want drift, got %v", key, err)
		}
	}
	// a cursor that never advances
	dldir := t.TempDir()
	loop := &loopSource{fakeSource: newSource(day(ids(1)[0], 1))}
	if _, err := Run(context.Background(), quietCfg(dldir, loop, newDL(t, dldir))); !errors.Is(err, gperr.ErrSchemaDrift) {
		t.Errorf("stuck cursor: %v", err)
	}
}

type loopSource struct{ *fakeSource }

func (l *loopSource) ListPage(ctx context.Context, cursor string, from, to time.Time) ([]Item, string, error) {
	return nil, "same", nil
}

func TestMissingDetailsIsAnItemFailure(t *testing.T) {
	dldir := t.TempDir()
	id := ids(1)[0]
	src := &noDetails{newSource(day(id, 1))}
	sum, err := Run(context.Background(), quietCfg(dldir, src, newDL(t, dldir)))
	if err != nil || sum.Failed != 1 {
		t.Fatalf("%v %+v", err, sum)
	}
	if exists(filepath.Join(dldir, id)) {
		t.Error("written")
	}
}

type noDetails struct{ *fakeSource }

func (n *noDetails) Details(ctx context.Context, keys []string) (map[string]Details, error) {
	return map[string]Details{}, nil
}

func TestUnexpectedNamesRejected(t *testing.T) {
	for name, tc := range map[string]struct {
		sugg, orig string
		ok         bool
		want       string
	}{
		"suggested wins": {"Real.jpg", "other.jpg", true, "Real.jpg"},
		"fallback":       {"download", "other.jpg", true, "other.jpg"},
		"traversal":      {"../../evil.jpg", "x.jpg", true, "evil.jpg"},
		"zip":            {"photos.zip", "x.jpg", false, ""},
		"nothing":        {"", "", false, ""},
		"nfc":            {"e\u0301.jpg", "x.jpg", true, "\u00e9.jpg"},
	} {
		names, err := finalNames([]Target{{FileName: tc.orig}}, []dlmgr.Result{{SuggestedFilename: tc.sugg}})
		if (err == nil) != tc.ok || (tc.ok && names[0] != tc.want) {
			t.Errorf("%s: %v %v", name, names, err)
		}
	}
	if _, err := finalNames(
		[]Target{{FileName: "a.jpg"}, {FileName: "a.jpg"}},
		[]dlmgr.Result{{}, {}}); err == nil {
		t.Error("two files with one name accepted")
	}
}

func TestListItemsAndAlbumsOutput(t *testing.T) {
	k := ids(3)
	a := day(k[0], 3)
	a.Favourite = true
	b := day(k[1], 2)
	b.IsVideo = true
	b.FileName = "VID.mp4"
	src := newSource(a, b, day(k[2], 1))
	src.albums = []Album{{Key: "ALBUMKEY1234", Title: "Trip", Count: 7, Shared: true}}
	src.albumItems = map[string][]Item{"ALBUMKEY1234": {b}}

	var out bytes.Buffer
	n, err := ListItems(context.Background(), ListConfig{Source: src, Limit: -1, Out: &out,
		From: time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)})
	if err != nil || n != 2 {
		t.Fatalf("%v %d", err, n)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var l0, l1 map[string]any
	_ = json.Unmarshal([]byte(lines[0]), &l0)
	_ = json.Unmarshal([]byte(lines[1]), &l1)
	if l0["id"] != k[0] || l0["favourite"] != true || l0["video"] != false || l0["capture_time"] != "2026-03-03T12:00:00Z" {
		t.Errorf("line 0: %v", l0)
	}
	if _, ok := l0["file_name"]; ok {
		t.Error("unknown file name must be omitted")
	}
	if l1["file_name"] != "VID.mp4" || l1["video"] != true {
		t.Errorf("line 1: %v", l1)
	}

	out.Reset()
	if n, _ := ListItems(context.Background(), ListConfig{Source: src, Limit: 1, Out: &out}); n != 1 {
		t.Errorf("limit: %d lines", n)
	}
	out.Reset()
	if n, _ := ListItems(context.Background(), ListConfig{Source: src, Album: "ALBUMKEY1234", Limit: -1, Out: &out}); n != 1 || !strings.Contains(out.String(), k[1]) {
		t.Errorf("album: %d %q", n, out.String())
	}

	out.Reset()
	if n, err := ListAlbums(context.Background(), src, &out); err != nil || n != 1 {
		t.Fatalf("%v %d", err, n)
	}
	var al map[string]any
	_ = json.Unmarshal(out.Bytes(), &al)
	if al["key"] != "ALBUMKEY1234" || al["title"] != "Trip" || al["count"] != float64(7) || al["shared"] != true {
		t.Errorf("album line: %v", al)
	}
}

// TestEngineWithRealManagerAttributesByURL drives the real download manager
// with a fake browser that reports its events out of order and with stale
// downloads mixed in: every item must end up with its own bytes.
func TestEngineWithRealManagerAttributesByURL(t *testing.T) {
	dldir := t.TempDir()
	tmp := filepath.Join(dldir, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	k := ids(8)
	var items []Item
	for i, id := range k {
		items = append(items, day(id, 20-i))
	}
	src := newSource(items...)
	src.targets = func(it Item) []Target {
		return []Target{{URL: "https://lh3.googleusercontent.com/pw/" + it.Key + "PADPADPADPADPADPAD=s0-d-I?authuser=0", FileName: it.FileName}}
	}

	nameOf := func(u string) string {
		i := strings.Index(u, "/pw/") + len("/pw/")
		return u[i:i+len(ids(1)[0])] + ".jpg"
	}
	var m *dlmgr.Manager
	m = dlmgr.New(dlmgr.Config{
		Dir: tmp, Slots: 4,
		Trigger: func(ctx context.Context, url string) error {
			// Chrome answers asynchronously; the GUID has nothing to do with the item.
			go func() {
				time.Sleep(time.Duration(len(url)%7) * time.Millisecond)
				guid := "G-" + fmt.Sprint(time.Now().UnixNano())
				// a stale download from an earlier, abandoned item shows up first
				stale := "STALE-" + guid
				_ = os.WriteFile(filepath.Join(tmp, stale), []byte("stale"), 0o600)
				m.HandleEvent(&browser.EventDownloadWillBegin{GUID: stale, URL: "https://lh3.googleusercontent.com/pw/OLDOLDOLDOLDOLDOLDOLDOLD=s0-d-I", SuggestedFilename: "stale.jpg"})
				// progress of our download arrives before its begin event
				data := "content-of " + url
				_ = os.WriteFile(filepath.Join(tmp, guid), []byte(data), 0o600)
				m.HandleEvent(&browser.EventDownloadProgress{GUID: guid, State: browser.DownloadProgressStateCompleted, ReceivedBytes: float64(len(data)), TotalBytes: float64(len(data))})
				m.HandleEvent(&browser.EventDownloadWillBegin{GUID: guid, URL: url, SuggestedFilename: nameOf(url)})
			}()
			return nil
		},
		Cancel:       func(context.Context, string) error { return nil },
		StartTimeout: 5 * time.Second,
		StallTimeout: 5 * time.Second,
	})
	cfg := quietCfg(dldir, src, m)
	cfg.Workers = 4
	sum, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Downloaded != len(k) {
		t.Fatalf("summary %+v", sum)
	}
	for _, id := range k {
		entries, _ := os.ReadDir(filepath.Join(dldir, id))
		if len(entries) != 1 {
			t.Fatalf("%s: %v", id, entries)
		}
		got := readFile(t, filepath.Join(dldir, id, entries[0].Name()))
		if !strings.Contains(got, "/pw/"+id+"PAD") {
			t.Errorf("%s holds the wrong bytes: %q", id, got)
		}
	}
	time.Sleep(50 * time.Millisecond)
	entries, _ := os.ReadDir(tmp)
	if len(entries) != 0 {
		t.Errorf("tmp not clean: %v", entries)
	}
}
