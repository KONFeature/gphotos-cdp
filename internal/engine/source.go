// Package engine is the api engine of gphotos-cdp: list the library through a
// Source, diff it with the download directory, fetch the missing originals
// through the download manager and write files, mtimes and sidecars.
package engine

import (
	"context"
	"errors"
	"time"

	"github.com/spraot/gphotos-cdp/internal/dlmgr"
)

// Item is one library entry. The list fields are filled by ListPage /
// AlbumItems; FileName, Size, Edited, Caption, Camera (and richer location
// data) come from Source.Details.
type Item struct {
	Key string // the AF1Qip... id of /photo/<id>; used as the directory name (album listings: album-scoped, see DedupKey)
	// DedupKey is stable across library and album listings: it is how an album
	// item is joined to its library item.
	DedupKey string
	// Album is set on an album item that is not in the library: Key is then
	// album-scoped and lookups must be made in the context of this album.
	Album string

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

// ErrAlbumPhotoUnfetchable is wrapped by a Source when it cannot resolve the download of a
// photo of a shared album that is not in the library (no share key, or the server refuses
// the lookup). The item fails like any other, but the run counts it as album_unfetchable and
// it does not count towards the failure streak: it would fail on every run.
var ErrAlbumPhotoUnfetchable = errors.New("album photo cannot be resolved")

// Target is one file to download for an item.
type Target struct {
	URL string
	// FileName is the name Chrome must announce for the download (the original's
	// file name from the details, without any _original suffix; the engine adds
	// that itself). Required: a download announcing another name fails the item.
	FileName   string
	IsOriginal bool // the original of an edited item: saved as <name>_original.<ext>
	IsEdited   bool // the edited version of an edited item (its extension may differ)
	IsVideo    bool
	Archived   bool // the item is archived (set on every target of the item)
	// IsArchive: the download is a zip (Google zips a motion photo: a still and a
	// video); its entries are extracted into the item's directory. The size is not
	// known in advance and Chrome announces "Photos.zip".
	IsArchive bool
	// Loose: the served file is a conversion of the original (a HEIC served as a jpeg:
	// another extension and size), so only the name without its extension is checked
	// and the size is not.
	Loose bool
	// NoSize: the size in the details is not the size of what is served, so it is not
	// checked; the server must announce the length instead (Chrome checks the bytes
	// received against it). Photos of other people's albums are served 257 bytes smaller than the
	// details say (observed on a joined album).
	NoSize bool
	// Resolve, when URL is empty, returns the URL at the last moment: the
	// worker calls it right before the download (video URLs are short-lived and
	// cost one paced request each).
	Resolve func(ctx context.Context) (string, error)
}

// Album is an album as listed by Source.Albums.
type Album struct {
	Key    string
	Title  string
	Count  int
	Shared bool
}

// Source reads the library. The gpweb package implements it on top of the web
// app's read-only RPCs. Errors wrapping gperr.ErrSchemaDrift, gperr.ErrSignedOut
// or gperr.ErrBlocked end the run (drift only for global problems: a canary, the
// shape of a listing); any other error is an item error, so return plain errors
// for the shape problems of single items. The Source paces its own requests.
type Source interface {
	// ListPage returns one page of the library, newest capture first, and the
	// cursor of the next page ("" at the end). cursor is "" for the first
	// page. from and to (zero = unbounded) are advisory capture-time bounds,
	// already widened by 14 h to cover every time zone; the engine filters
	// exactly. The listing includes archived items and fills DedupKey.
	// raw is the number of rows Google returned for the page, before any
	// filtering the Source did itself: only raw == 0 is an empty page, a page
	// whose items were all dropped by the bounds is not.
	ListPage(ctx context.Context, cursor string, from, to time.Time) (items []Item, raw int, next string, err error)
	// Details returns file name, size, camera, caption... for up to ~50 keys at
	// once. A key missing from the result is treated as an item failure.
	Details(ctx context.Context, keys []string) (map[string]Details, error)
	// DownloadTargets returns, for each item (details merged, ~50 at a time),
	// what to fetch: one target, or two for an edited photo (the edit, then
	// the original). Video URLs are short-lived: the engine asks again for
	// items whose targets got old before their turn.
	DownloadTargets(ctx context.Context, items []Item) (map[string][]Target, error)
	// Albums lists all the albums.
	Albums(ctx context.Context) ([]Album, error)
	// AlbumItems pages through an album's items (keys are album-scoped; fill
	// DedupKey); next == "" ends the listing.
	AlbumItems(ctx context.Context, albumKey, cursor string) (items []Item, next string, err error)
}

// Downloader fetches URLs through Chrome; *dlmgr.Manager implements it.
type Downloader interface {
	Fetch(ctx context.Context, req dlmgr.Request) (dlmgr.Result, error)
	Discard(dlmgr.Result)
}

var _ Downloader = (*dlmgr.Manager)(nil)
