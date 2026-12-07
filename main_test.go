package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/spraot/gphotos-cdp/internal/gperr"
)

func TestIsRunLevelError(t *testing.T) {
	live := context.Background()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"plain item error", live, errors.New("something odd on this item"), false},
		{"download start timeout", live, fmt.Errorf("timeout waiting for download to start for X"), false},
		{"download start timeout sentinel", live, fmt.Errorf("%w for X", errDownloadStartTimeout), false},
		{"per-item deadline", live, fmt.Errorf("%w: waiting for 2 jobs", errItemDeadline), false},
		{"unexpected download", live, fmt.Errorf("x: %w", errUnexpectedDownload), false},
		{"deadline exceeded on an item", live, fmt.Errorf("x: %w", context.DeadlineExceeded), false},
		{"context canceled", live, fmt.Errorf("x: %w", context.Canceled), true},
		{"worker context done", canceled, errors.New("whatever"), true},
		{"disk full", live, fmt.Errorf("write: %w", syscall.ENOSPC), true},
		{"signed out", live, fmt.Errorf("x: %w", errSignedOut), true},
		{"from date reached", live, errPhotoTakenBeforeFromDate, true},
		{"chromedp channel closed", live, fmt.Errorf("x: %w", chromedp.ErrChannelClosed), true},
		{"chromedp invalid target", live, chromedp.ErrInvalidTarget, true},
		{"websocket closed", live, errors.New("write: websocket: close 1006 (abnormal closure)"), true},
		{"target closed", live, errors.New("Target closed"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRunLevelError(tt.ctx, tt.err); got != tt.want {
				t.Errorf("isRunLevelError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestWrapStepError(t *testing.T) {
	err := wrapStepError("reading", fmt.Errorf("evaluate: %w", context.DeadlineExceeded))
	if !errors.Is(err, errCouldNotLoadPhoto) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("deadline should map to errCouldNotLoadPhoto and keep its cause, got %v", err)
	}
	other := errors.New("boom")
	err = wrapStepError("reading", other)
	if errors.Is(err, errCouldNotLoadPhoto) || !errors.Is(err, other) {
		t.Errorf("other errors must not be mapped, got %v", err)
	}
	err = wrapStepError("reading", context.Canceled)
	if errors.Is(err, errCouldNotLoadPhoto) || !isRunLevelError(context.Background(), err) {
		t.Errorf("cancellation must stay run-level, got %v", err)
	}
}

func TestIsSignedOutLocation(t *testing.T) {
	for loc, want := range map[string]bool{
		"https://accounts.google.com/v3/signin/identifier?x=1":    true,
		"https://photos.google.com/photo/AF1QipTEST":              false,
		"https://photos.google.com/?continue=accounts.google.com": false,
		"::bad": false,
	} {
		if got := isSignedOutLocation(loc); got != want {
			t.Errorf("isSignedOutLocation(%q) = %v, want %v", loc, got, want)
		}
	}
}

func TestFailureStreak(t *testing.T) {
	var f failureStreak
	for i := 1; i <= 3; i++ {
		if got := f.fail(); got != i {
			t.Fatalf("fail() = %d, want %d", got, i)
		}
	}
	f.reset()
	if got := f.fail(); got != 1 {
		t.Fatalf("fail() after reset = %d, want 1", got)
	}
}

func TestRecordFailedItem(t *testing.T) {
	dir := t.TempDir()
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := recordFailedItem(dir, "AF1QipTESTone", when, errors.New("first\nmultiline  error")); err != nil {
		t.Fatal(err)
	}
	if err := recordFailedItem(dir, "AF1QipTESTtwo", when, errors.New("second")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".failed"))
	if err != nil {
		t.Fatal(err)
	}
	want := "AF1QipTESTone\t2026-01-02T03:04:05Z\tfirst multiline error\n" +
		"AF1QipTESTtwo\t2026-01-02T03:04:05Z\tsecond\n"
	if string(data) != want {
		t.Errorf(".failed = %q, want %q", data, want)
	}
	if strings.Count(string(data), "\n") != 2 {
		t.Errorf("expected one line per failed item")
	}
}

func TestItemBudgetUnlimited(t *testing.T) {
	b := newItemBudget(-1)
	for range 100 {
		if !b.acquire() {
			t.Fatal("unlimited budget refused an item")
		}
		b.release(true)
	}
	if b.exhausted() {
		t.Error("unlimited budget is never exhausted")
	}
}

func TestItemBudgetSkippedItemsKeepTheirSlot(t *testing.T) {
	b := newItemBudget(2)
	// skipped and failed items give the slot back
	for range 3 {
		if !b.acquire() {
			t.Fatal("acquire refused")
		}
		b.release(false)
	}
	for range 2 {
		if !b.acquire() {
			t.Fatal("acquire refused")
		}
		b.release(true)
	}
	if !b.exhausted() {
		t.Error("budget should be exhausted after 2 downloaded items")
	}
	if b.acquire() {
		t.Error("acquire must refuse once the limit is reached")
	}
}

func TestItemBudgetWaitsForItemsInProgress(t *testing.T) {
	b := newItemBudget(1)
	if !b.acquire() {
		t.Fatal("first acquire refused")
	}
	got := make(chan bool)
	go func() { got <- b.acquire() }()
	select {
	case <-got:
		t.Fatal("second acquire must wait while the only slot is in progress")
	case <-time.After(50 * time.Millisecond):
	}
	b.release(false) // the first item failed: its slot is free again
	select {
	case ok := <-got:
		if !ok {
			t.Error("second acquire should get the freed slot")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second acquire never woke up")
	}
	b.release(true)
	if !b.exhausted() {
		t.Error("budget should be exhausted")
	}
}

func TestItemBudgetNeverExceedsLimitWithManyWorkers(t *testing.T) {
	const limit = 7
	b := newItemBudget(limit)
	var downloaded atomic.Int64
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; b.acquire(); i++ {
				ok := (i+w)%3 != 0 // some items fail
				if ok {
					downloaded.Add(1)
				}
				b.release(ok)
			}
		}()
	}
	wg.Wait()
	if got := downloaded.Load(); got != limit {
		t.Errorf("downloaded %d items, want exactly %d", got, limit)
	}
}

func TestIsSyncStop(t *testing.T) {
	if !isSyncStop(errItemLimitReached) || !isSyncStop(fmt.Errorf("x: %w", errPhotoTakenBeforeFromDate)) {
		t.Error("limit and from-date must stop the sync")
	}
	if isSyncStop(errors.New("other")) || isSyncStop(nil) {
		t.Error("other errors must not stop the sync cleanly")
	}
}

func TestAfterSkipDrainsStaleDownloads(t *testing.T) {
	s := &Session{}
	ch := make(chan NewDownload, 3)
	ch <- NewDownload{GUID: "a"}
	ch <- NewDownload{GUID: "b"}
	s.afterSkip(ch)
	if len(ch) != 0 {
		t.Errorf("%d stale downloads left", len(ch))
	}
}

func TestNoProgress(t *testing.T) {
	tests := []struct {
		name                               string
		lastSynced, synced, lastDown, down int
		lastFailed, failed                 uint64
		want                               bool
	}{
		{"enumeration moves", 10, 20, 0, 0, 0, 0, false},
		{"all existing items, nothing to do", 10, 50, 3, 3, 0, 0, false},
		{"downloads move", 10, 10, 3, 4, 0, 0, false},
		{"nothing moves", 10, 10, 3, 3, 0, 0, true},
		{"only skips: enumeration moves but every item fails", 10, 30, 3, 3, 5, 25, true},
		{"skips with a download", 10, 30, 3, 4, 5, 25, false},
	}
	for _, tt := range tests {
		if got := noProgress(tt.lastSynced, tt.synced, tt.lastDown, tt.down, tt.lastFailed, tt.failed); got != tt.want {
			t.Errorf("%s: noProgress = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestDOMStopPagesAreToldApart(t *testing.T) {
	signedOut := domStopError(gperr.ClassifyPage("https://accounts.google.com/v3/signin/identifier", ""))
	if !errors.Is(signedOut, errSignedOut) || !strings.HasPrefix(signedOut.Error(), "login failed") {
		t.Errorf("signed out: %v", signedOut)
	}
	for _, loc := range []string{"https://www.google.com/sorry/index", "https://www.google.com/recaptcha/api2/anchor"} {
		err := domStopError(gperr.ClassifyPage(loc, ""))
		if !errors.Is(err, errBlockedPage) || strings.Contains(err.Error(), "login failed") || !strings.Contains(err.Error(), "blocked by Google") {
			t.Errorf("%s: %v", loc, err)
		}
		if !isRunLevelError(context.Background(), err) {
			t.Errorf("%s: must end the run", loc)
		}
	}
	if domStopError(gperr.ClassifyPage("https://photos.google.com/", "Google Photos")) != nil {
		t.Error("a photos page is no stop page")
	}
}

func TestSplitAlbumFlag(t *testing.T) {
	for _, c := range []struct{ flag, typ, path, id string }{
		{"AF1QipTESTalbum1", "album", "/album/AF1QipTESTalbum1", "AF1QipTESTalbum1"},
		{"AF1QipTESTalbum1", "share", "/share/AF1QipTESTalbum1", "AF1QipTESTalbum1"},
		{"share/AF1QipTESTalbum1", "album", "/share/AF1QipTESTalbum1", "AF1QipTESTalbum1"},
		{"album/AF1QipTESTalbum1", "album", "/album/AF1QipTESTalbum1", "AF1QipTESTalbum1"},
		{"u/1/share/AF1QipTESTalbum1", "album", "/u/1/share/AF1QipTESTalbum1", "AF1QipTESTalbum1"},
		{"/share/AF1QipTESTalbum1/", "album", "/share/AF1QipTESTalbum1", "AF1QipTESTalbum1"},
		{"u/1/share/AF1QipTESTalbum1?hl=fr&key=ShareKeyTEST", "album", "/u/1/share/AF1QipTESTalbum1", "AF1QipTESTalbum1"},
		{"share/AF1QipTESTalbum1/#top", "album", "/share/AF1QipTESTalbum1", "AF1QipTESTalbum1"},
	} {
		path, id := splitAlbumFlag(c.flag, c.typ)
		if path != c.path || id != c.id {
			t.Errorf("%q: got %q %q", c.flag, path, id)
		}
	}
}
