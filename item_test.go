package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// newTestSession returns a session on a temp dir whose browser steps are fakes.
func newTestSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	tmp := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmp, 0700); err != nil {
		t.Fatal(err)
	}
	s := &Session{downloadDir: dir, downloadDirTmp: tmp, failed: loadFailedList(dir)}
	s.getPhotoDataFn = func(ctx context.Context, log zerolog.Logger, imageId string) (PhotoData, error) {
		return PhotoData{date: time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC), filename: "IMG_0001.jpg"}, nil
	}
	return s
}

// fakeDownload writes a file in tmp as the browser would and returns a
// download that completes after delay.
func fakeDownload(t *testing.T, s *Session, guid, name string, delay time.Duration) (NewDownload, <-chan bool) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.downloadDirTmp, guid), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	progress := make(chan bool, 1)
	go func() {
		time.Sleep(delay)
		progress <- true
	}()
	return NewDownload{GUID: guid, suggestedFilename: name, progressChan: progress, began: time.Now()}, progress
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestDownloadAndProcessItemEditedAndOriginal(t *testing.T) {
	s := newTestSession(t)
	s.startDownloadFn = func(ctx context.Context, log zerolog.Logger, imageId string, isOriginal bool, hasOriginal *bool, ch <-chan NewDownload) (NewDownload, <-chan bool, error) {
		if hasOriginal != nil {
			*hasOriginal = true
		}
		guid := "guid-edited"
		if isOriginal {
			guid = "guid-original"
		}
		d, p := fakeDownload(t, s, guid, "IMG_0001.jpg", 10*time.Millisecond)
		return d, p, nil
	}
	if err := s.downloadAndProcessItem(context.Background(), zerolog.Nop(), "AF1QipTESTedited", nil); err != nil {
		t.Fatal(err)
	}
	got := dirEntries(t, filepath.Join(s.downloadDir, "AF1QipTESTedited"))
	if len(got) != 2 || got[0] != "IMG_0001.jpg" || got[1] != "IMG_0001_original.jpg" {
		t.Errorf("files = %v", got)
	}
}

// A failed item must not get files after the failure: the edited download
// completes while the original's request already failed.
func TestDownloadAndProcessItemNoFilesAfterFailure(t *testing.T) {
	s := newTestSession(t)
	s.startDownloadFn = func(ctx context.Context, log zerolog.Logger, imageId string, isOriginal bool, hasOriginal *bool, ch <-chan NewDownload) (NewDownload, <-chan bool, error) {
		if isOriginal {
			time.Sleep(50 * time.Millisecond)
			return NewDownload{}, nil, errCouldNotPressDownloadButton
		}
		*hasOriginal = true
		d, p := fakeDownload(t, s, "guid-edited", "IMG_0001.jpg", 200*time.Millisecond)
		return d, p, nil
	}
	err := s.downloadAndProcessItem(context.Background(), zerolog.Nop(), "AF1QipTESTfail", nil)
	if !errors.Is(err, errCouldNotPressDownloadButton) {
		t.Fatalf("err = %v, want errCouldNotPressDownloadButton", err)
	}
	time.Sleep(400 * time.Millisecond) // when the edited download would have completed
	if got := dirEntries(t, filepath.Join(s.downloadDir, "AF1QipTESTfail")); len(got) != 0 {
		t.Errorf("failed item has files: %v", got)
	}
	if _, err := os.Stat(filepath.Join(s.downloadDir, "AF1QipTESTfail")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("failed item has a folder (err=%v)", err)
	}
	if got := dirEntries(t, s.downloadDirTmp); len(got) != 0 {
		t.Errorf("abandoned download left in tmp: %v", got)
	}
}

func TestDownloadAndProcessItemWrongFileIsRejected(t *testing.T) {
	s := newTestSession(t)
	s.startDownloadFn = func(ctx context.Context, log zerolog.Logger, imageId string, isOriginal bool, hasOriginal *bool, ch <-chan NewDownload) (NewDownload, <-chan bool, error) {
		if hasOriginal != nil {
			*hasOriginal = true // edited version of an item that has an original
		}
		d, p := fakeDownload(t, s, "guid-"+time.Now().Format("150405.000000000"), "IMG_9999.jpg", 0)
		return d, p, nil
	}
	err := s.downloadAndProcessItem(context.Background(), zerolog.Nop(), "AF1QipTESTwrong", nil)
	if !errors.Is(err, errUnexpectedDownload) {
		t.Fatalf("err = %v, want errUnexpectedDownload", err)
	}
	if got := dirEntries(t, filepath.Join(s.downloadDir, "AF1QipTESTwrong")); len(got) != 0 {
		t.Errorf("another item's file was stored: %v", got)
	}
}

func TestWaitForDownloadObservesContext(t *testing.T) {
	s := &Session{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.waitForDownload(ctx, zerolog.Nop(), NewDownload{GUID: "g"}, make(chan bool), "AF1QipTEST")
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitForDownload ignores cancellation")
	}
}
