package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFailedListLifecycle(t *testing.T) {
	dir := t.TempDir()
	old := formatFailedLine("AF1QipTESTold", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "boom") +
		formatFailedLine("AF1QipTESTfixed", time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC), "boom")
	if err := os.WriteFile(filepath.Join(dir, ".failed"), []byte(old), 0644); err != nil {
		t.Fatal(err)
	}

	f := loadFailedList(dir)
	if !f.failedBefore("AF1QipTESTold") || f.failedBefore("AF1QipTESTnew") {
		t.Fatal("failedBefore does not reflect the file at start")
	}

	when := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	for range 3 { // the same item failing again is listed once
		if err := f.record("AF1QipTESTold", when, errors.New("still\nfailing")); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.record("AF1QipTESTnew", when.Add(time.Second), errors.New("new")); err != nil {
		t.Fatal(err)
	}
	f.clear("AF1QipTESTfixed") // downloaded this time
	if err := f.rewrite(); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(dir, ".failed"))
	if err != nil {
		t.Fatal(err)
	}
	want := "AF1QipTESTold\t2026-02-01T00:00:00Z\tstill failing\n" +
		"AF1QipTESTnew\t2026-02-01T00:00:01Z\tnew\n"
	if string(data) != want {
		t.Errorf(".failed = %q, want %q", data, want)
	}
	if _, err := os.Stat(filepath.Join(dir, ".failed.tmp")); err == nil {
		t.Error("temporary file left behind")
	}
}

func TestFailedListRemovedWhenEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".failed"), []byte(formatFailedLine("AF1QipTESTx", time.Now(), "e")), 0644); err != nil {
		t.Fatal(err)
	}
	f := loadFailedList(dir)
	f.clear("AF1QipTESTx")
	if err := f.rewrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".failed")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".failed should be gone, err=%v", err)
	}
}

func TestParseFailedToleratesJunk(t *testing.T) {
	got := parseFailed([]byte("\nAF1QipTESTa\n  \nAF1QipTESTb\tnot-a-time\tmsg with\ttab\n"))
	if len(got) != 2 {
		t.Fatalf("got %v", got)
	}
	if !strings.Contains(got["AF1QipTESTb"].msg, "msg with") {
		t.Errorf("msg = %q", got["AF1QipTESTb"].msg)
	}
}
