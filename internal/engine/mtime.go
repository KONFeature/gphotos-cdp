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

// MTime is the file modification time: the capture instant, seconds kept. The
// dom engine reads the date shown in the UI with its GMT label, which is that
// instant (the UI does not show seconds, so its mtimes have them zeroed). The
// photo's own zone offset does not change the instant, so with or without a
// known offset the result is the same.
func (it Item) MTime() time.Time {
	return time.Unix(it.CaptureMs/1000, 0)
}
