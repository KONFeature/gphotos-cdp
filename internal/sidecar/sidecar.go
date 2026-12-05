// Package sidecar writes the per-item metadata files <dldir>/.meta/<id>.json.
// They live outside the <id>/ folders on purpose: a wrapper script hard-links every
// file of <id>/ into the user's photo folder.
package sidecar

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SchemaVersion is bumped when a field changes meaning or is removed.
const SchemaVersion = 1

// DirName is the sidecar directory inside the download dir.
const DirName = ".meta"

// Meta is the content of a sidecar file. Optional fields are omitted when
// unknown.
type Meta struct {
	SchemaVersion int      `json:"schema_version"`
	ID            string   `json:"id"`
	Files         []string `json:"files"`

	CaptureTimeUTC   string `json:"capture_time_utc,omitempty"`   // RFC3339, UTC
	CaptureTimeLocal string `json:"capture_time_local,omitempty"` // RFC3339 with the photo's own UTC offset
	TimezoneOffsetMs *int64 `json:"timezone_offset_ms,omitempty"`
	UploadTimeUTC    string `json:"upload_time_utc,omitempty"`

	Width           int   `json:"width,omitempty"`
	Height          int   `json:"height,omitempty"`
	Video           bool  `json:"video"`
	VideoDurationMs int64 `json:"video_duration_ms,omitempty"`

	Favourite bool `json:"favourite"`
	Archived  bool `json:"archived"`
	Edited    bool `json:"edited"`

	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
	Place     string   `json:"place,omitempty"`

	Caption string `json:"caption,omitempty"`
	Camera  string `json:"camera,omitempty"`
}

// Path returns the sidecar path of an item.
func Path(dldir, id string) string {
	return filepath.Join(dldir, DirName, id+".json")
}

// Write stores m atomically (temp file in the same directory, then rename).
func Write(dldir string, m Meta) error {
	if m.ID == "" || strings.ContainsAny(m.ID, `/\`) || m.ID == "." || m.ID == ".." {
		return fmt.Errorf("sidecar: invalid id %q", m.ID)
	}
	m.SchemaVersion = SchemaVersion
	if m.Files == nil {
		m.Files = []string{}
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	dir := filepath.Join(dldir, DirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+m.ID+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	serr := f.Sync() // a power loss must not leave an empty file after the rename
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, Path(dldir, m.ID)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
