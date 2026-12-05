package sidecar

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteContentsAndOmittedFields(t *testing.T) {
	dir := t.TempDir()
	off := int64(3600000)
	lat, lng := 48.5, 2.25
	err := Write(dir, Meta{
		ID:               "AF1QipTESTsidecar0001",
		Files:            []string{"IMG_0001.jpg", "IMG_0001_original.jpg"},
		CaptureTimeUTC:   "2026-01-02T03:04:05Z",
		CaptureTimeLocal: "2026-01-02T04:04:05+01:00",
		TimezoneOffsetMs: &off,
		Width:            4000, Height: 3000,
		Favourite: true, Edited: true,
		Latitude: &lat, Longitude: &lng, Place: "Testville",
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(Path(dir, "AF1QipTESTsidecar0001"))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["schema_version"] != float64(SchemaVersion) || got["id"] != "AF1QipTESTsidecar0001" {
		t.Errorf("header wrong: %v", got)
	}
	if got["timezone_offset_ms"] != float64(3600000) || got["latitude"] != 48.5 || got["place"] != "Testville" {
		t.Errorf("fields wrong: %v", got)
	}
	files := got["files"].([]any)
	if len(files) != 2 || files[1] != "IMG_0001_original.jpg" {
		t.Errorf("files wrong: %v", files)
	}
	for _, unknown := range []string{"caption", "camera", "upload_time_utc", "video_duration_ms"} {
		if _, ok := got[unknown]; ok {
			t.Errorf("unknown field %q must be omitted", unknown)
		}
	}
	// no temp file left behind, nothing but the sidecar in .meta
	entries, _ := os.ReadDir(filepath.Join(dir, DirName))
	if len(entries) != 1 {
		t.Errorf(".meta entries: %v", entries)
	}
	// rewrite replaces atomically
	if err := Write(dir, Meta{ID: "AF1QipTESTsidecar0001", Files: []string{"x.jpg"}}); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(Path(dir, "AF1QipTESTsidecar0001"))
	if !strings.Contains(string(raw), `"x.jpg"`) || strings.Contains(string(raw), "Testville") {
		t.Errorf("rewrite did not replace: %s", raw)
	}
}

func TestWriteRejectsUnsafeIDs(t *testing.T) {
	for _, id := range []string{"", "..", "a/b", `a\b`} {
		if err := Write(t.TempDir(), Meta{ID: id}); err == nil {
			t.Errorf("id %q accepted", id)
		}
	}
}
