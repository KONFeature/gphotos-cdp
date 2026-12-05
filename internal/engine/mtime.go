package engine

import (
	"time"
)

// wall returns the capture time as the wall clock shown to the user, labelled
// UTC: capture instant + the photo's zone offset (the local zone when the
// photo has no offset).
func (it Item) wall() time.Time {
	if !it.HasTZOffset {
		t := time.UnixMilli(it.CaptureMs).In(time.Local)
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	}
	return time.UnixMilli(it.CaptureMs + it.TZOffsetMs).UTC()
}

// MTime is the file modification time: the wall-clock capture time
// interpreted in time.Local, which is what the stock DOM engine does with the
// date shown in the UI (it adds seconds, which the UI does not show). Like
// stock, a wall time that does not exist in the local zone (spring-forward
// gap) is normalised forward. A photo without a zone offset has no wall clock
// of its own: its mtime is the capture instant.
func (it Item) MTime() time.Time {
	if !it.HasTZOffset {
		return time.Unix(it.CaptureMs/1000, 0)
	}
	w := it.wall()
	return time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), w.Second(), 0, time.Local)
}
