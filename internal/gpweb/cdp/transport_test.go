package cdp

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/spraot/gphotos-cdp/internal/gperr"
	"github.com/spraot/gphotos-cdp/internal/gpweb"
)

func TestStopErrorMapsTheSharedClassifier(t *testing.T) {
	if stopError(nil) != nil {
		t.Error("nil")
	}
	if err := stopError(gperr.ClassifyPage("https://accounts.google.com/v3/signin", "")); !errors.Is(err, gpweb.ErrSignedOut) {
		t.Errorf("signed out: %v", err)
	}
	var b *gpweb.ErrBlocked
	if err := stopError(gperr.ClassifyPage("https://www.google.com/sorry/index", "")); !errors.As(err, &b) {
		t.Errorf("sorry page: %v", err)
	}
	if err := stopError(gperr.ClassifyPage("https://accounts.google.com/x", "unusual traffic from your network")); !errors.As(err, &b) {
		t.Errorf("unusual traffic: %v", err)
	}
	// on photos.google.com the title is an album or photo name
	if err := stopError(gperr.ClassifyPage("https://photos.google.com/album/AF1QipX", "unusual traffic")); err != nil {
		t.Errorf("album title: %v", err)
	}
}

func TestMergedContextEndsWithEitherSideOrTheDeadline(t *testing.T) {
	tab, tabCancel := context.WithCancel(context.Background())
	p := &PageFetch{Ctx: tab}

	call, callCancel := context.WithCancel(context.Background())
	run, cancel := p.merged(call, time.Minute)
	callCancel() // the caller gives up: a hung request must not outlive it
	select {
	case <-run.Done():
	case <-time.After(time.Second):
		t.Fatal("caller cancellation not honoured")
	}
	cancel()

	run, cancel = p.merged(context.Background(), time.Minute)
	defer cancel()
	tabCancel() // the tab is gone
	select {
	case <-run.Done():
	case <-time.After(time.Second):
		t.Fatal("tab cancellation not honoured")
	}

	p2 := &PageFetch{Ctx: context.Background()}
	run, cancel = p2.merged(context.Background(), 30*time.Millisecond)
	defer cancel()
	select {
	case <-run.Done():
	case <-time.After(time.Second):
		t.Fatal("deadline not applied")
	}
}

func TestPostRefusesRequestsOutsideTheAllowlistBeforeTouchingTheBrowser(t *testing.T) {
	p := &PageFetch{Ctx: context.Background()} // no browser: reaching it would fail differently
	_, _, err := p.Post(context.Background(), "https://evil.test/_/PhotosUi/data/batchexecute?rpcids=lcxiM", "f.req=x&")
	var na *gpweb.ErrNotAllowed
	if !errors.As(err, &na) {
		t.Fatalf("got %v", err)
	}
}
