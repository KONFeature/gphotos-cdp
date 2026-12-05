package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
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
