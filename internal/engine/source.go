// Package engine is the api engine of gphotos-cdp: list the library through a
// Source, diff it with the download directory, fetch the missing originals
// through the download manager and write files, mtimes and sidecars.
package engine

import (
	"context"
	"time"

	"github.com/spraot/gphotos-cdp/internal/dlmgr"
)

// Item is one library entry. The list fields are filled by ListPage /
// AlbumItems; FileName, Size, Edited, Caption, Camera (and richer location
// data) come from Source.Details.
type Item struct {
	Key string // the AF1Qip... id of /photo/<id>; used as the directory name

	CaptureMs   int64 // capture instant, UTC, ms since epoch
	TZOffsetMs  int64 // offset of the photo's own zone from UTC, ms (valid if HasTZOffset)
	HasTZOffset bool
	UploadMs    int64

	Width, Height int
	IsVideo       bool
	DurationMs    int64
	Favourite     bool
	Archived      bool
	Edited        bool

	Lat, Lng *float64
	Place    string

	FileName string // original file name, once Details were merged
	Size     int64  // original size in bytes, once Details were merged
	Caption  string
	Camera   string
}

// Details is what Source.Details adds to an Item. Zero values mean unknown.
type Details struct {
	FileName string
	Size     int64
	Edited   bool
	Caption  string
	Camera   string
	Place    string
	Lat, Lng *float64
}

func (it *Item) apply(d Details) {
	if d.FileName != "" {
		it.FileName = d.FileName
	}
	if d.Size > 0 {
		it.Size = d.Size
	}
	it.Edited = it.Edited || d.Edited
	if d.Caption != "" {
		it.Caption = d.Caption
	}
	if d.Camera != "" {
		it.Camera = d.Camera
	}
	if d.Place != "" {
		it.Place = d.Place
	}
	if d.Lat != nil && d.Lng != nil {
		it.Lat, it.Lng = d.Lat, d.Lng
	}
}

// Target is one file to download for an item.
type Target struct {
	URL        string
	FileName   string // name to use when Chrome announces none
	IsOriginal bool   // the original of an edited item: saved as <name>_original.<ext>
	IsVideo    bool
}

// Album is an album as listed by Source.Albums.
type Album struct {
	Key    string
	Title  string
	Count  int
	Shared bool
}

// Source reads the library. The gpweb package implements it on top of the web
// app's read-only RPCs; implementations return errors wrapping
// gperr.ErrSchemaDrift, gperr.ErrSignedOut or gperr.ErrBlocked when they apply.
type Source interface {
	// ListPage returns one page of the library, newest capture first, and the
	// cursor of the next page ("" at the end). cursor is "" for the first
	// page. from and to (zero = unbounded) are advisory capture-time bounds,
	// already widened by 14 h to cover every time zone; the engine filters
	// exactly. The listing includes archived items.
	ListPage(ctx context.Context, cursor string, from, to time.Time) (items []Item, next string, err error)
	// Details returns file name, size, edited flag... for the given keys. A
	// key missing from the result is treated as an item failure.
	Details(ctx context.Context, keys []string) (map[string]Details, error)
	// DownloadTargets returns what to fetch for an item (with Details merged):
	// one target, or two for an edited photo (the edit, then the original).
	DownloadTargets(ctx context.Context, item Item) ([]Target, error)
	// Albums lists the albums.
	Albums(ctx context.Context) ([]Album, error)
	// AlbumItems pages through an album's items; next == "" ends the listing.
	AlbumItems(ctx context.Context, albumKey, cursor string) (items []Item, next string, err error)
}

// Downloader fetches URLs through Chrome; *dlmgr.Manager implements it.
type Downloader interface {
	Fetch(ctx context.Context, url string) (dlmgr.Result, error)
	Discard(dlmgr.Result)
}

var _ Downloader = (*dlmgr.Manager)(nil)
