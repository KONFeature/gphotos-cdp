// Package websource implements engine.Source on top of gpweb, the read-only
// client of the web app's own RPCs. Google is reached only through gpweb.
package websource

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spraot/gphotos-cdp/internal/engine"
	"github.com/spraot/gphotos-cdp/internal/gperr"
	"github.com/spraot/gphotos-cdp/internal/gpweb"
)

// Source adapts a gpweb.Client.
type Source struct {
	C *gpweb.Client
}

var _ engine.Source = (*Source)(nil)

// New wraps a client. With includeArchived the listing also returns archived
// items (the page's main grid hides them, and so did the stock tool).
func New(c *gpweb.Client, includeArchived bool) *Source {
	if includeArchived {
		c.ListSource = 3
	}
	return &Source{C: c}
}

// mapErr translates gpweb errors into the engine's classes. A shape error is
// schema drift only when global (a listing page, the album list); for the
// details of one batch it is a plain error, which fails those items only.
func mapErr(err error, global bool) error {
	if err == nil {
		return nil
	}
	var blocked *gpweb.ErrBlocked
	var schema *gpweb.SchemaError
	switch {
	case errors.Is(err, gpweb.ErrSignedOut):
		return fmt.Errorf("%w (%v)", gperr.ErrSignedOut, err)
	case errors.As(err, &blocked):
		if blocked.Status == 0 {
			return fmt.Errorf("%w: %s", gperr.ErrBlocked, blocked.Reason)
		}
		return fmt.Errorf("%w: HTTP %d", gperr.ErrBlocked, blocked.Status)
	case errors.Is(err, gpweb.ErrSessionRejected) && global:
		// Listing and albums: the whole run depends on them. For details, targets
		// and video URLs the error stays a plain item error (below): the items go
		// through the failure streak caps, which end the run when all are refused.
		return fmt.Errorf("%w: %v", gperr.ErrBlocked, err)
	case errors.As(err, &schema) && global:
		return fmt.Errorf("%w: %v", gperr.ErrSchemaDrift, err)
	}
	return err
}

// The listing cursor is "<beforeMs>|<pageID>".
func encodeCursor(c gpweb.Cursor) string {
	if c == (gpweb.Cursor{}) {
		return ""
	}
	return strconv.FormatInt(c.BeforeMs, 10) + "|" + c.PageID
}

func decodeCursor(s string) (gpweb.Cursor, error) {
	if s == "" {
		return gpweb.Cursor{}, nil
	}
	ms, page, ok := strings.Cut(s, "|")
	if !ok {
		return gpweb.Cursor{}, fmt.Errorf("bad listing cursor %q", s)
	}
	n, err := strconv.ParseInt(ms, 10, 64)
	if err != nil {
		return gpweb.Cursor{}, fmt.Errorf("bad listing cursor %q", s)
	}
	return gpweb.Cursor{BeforeMs: n, PageID: page}, nil
}

func convertItem(g gpweb.Item) engine.Item {
	it := engine.Item{
		Key: g.Key, DedupKey: g.DedupKey,
		CaptureMs: g.CaptureMs, TZOffsetMs: g.TZOffsetMs, HasTZOffset: true, UploadMs: g.UploadMs,
		Width: g.Width, Height: g.Height,
		IsVideo: g.IsVideo, DurationMs: g.DurationMs, Favourite: g.Favourite,
	}
	if g.Geo != nil {
		lat, lng := g.Geo.Lat, g.Geo.Lng
		it.Lat, it.Lng = &lat, &lng
	}
	return it
}

func convertItems(in []gpweb.Item) []engine.Item {
	out := make([]engine.Item, len(in))
	for i, g := range in {
		out[i] = convertItem(g)
	}
	return out
}

// ListPage implements engine.Source. The bounds are not handed to gpweb: it
// would drop whole pages, which the engine's pager reads as empty pages; the
// pager filters and stops at the lower bound itself.
func (s *Source) ListPage(ctx context.Context, cursor string, _, _ time.Time) ([]engine.Item, int, string, error) {
	cur, err := decodeCursor(cursor)
	if err != nil {
		return nil, 0, "", err
	}
	items, next, done, err := s.C.ListPage(ctx, cur, time.Time{}, time.Time{})
	if err != nil {
		return nil, 0, "", mapErr(err, true)
	}
	if done {
		return convertItems(items), len(items), "", nil
	}
	return convertItems(items), len(items), encodeCursor(next), nil
}

// Details implements engine.Source.
func (s *Source) Details(ctx context.Context, keys []string) (map[string]engine.Details, error) {
	m, err := s.C.Details(ctx, keys)
	if err != nil {
		return nil, mapErr(err, false)
	}
	out := make(map[string]engine.Details, len(m))
	for k, d := range m {
		out[k] = engine.Details{
			FileName: d.Name, Size: d.Size, Caption: d.Description,
			Camera: strings.TrimSpace(d.CameraMake + " " + d.CameraModel),
		}
	}
	return out, nil
}

// DownloadTargets implements engine.Source. Photos are resolved with one
// batched VrseUb lookup; a video's URL is asked for (pLFTfd, one key per call)
// by the worker right before its download, through Target.Resolve.
func (s *Source) DownloadTargets(ctx context.Context, items []engine.Item) (map[string][]engine.Target, error) {
	// One lookup per context: the library, and each album for album-only items.
	// Videos are looked up too: only the archived flag is wanted from them. Not
	// for album-only items (other people's items in a shared album): VrseUb
	// refuses their album-scoped keys (code 5, the page gets it too); their
	// videos are fetched with pLFTfd. The engine does not ask for their photos.
	photoKeys := map[string][]string{}
	for _, it := range items {
		if it.Album != "" {
			continue
		}
		photoKeys[it.Album] = append(photoKeys[it.Album], it.Key)
	}
	infos := map[string]gpweb.Info{}
	for album, keys := range photoKeys {
		var m map[string]gpweb.Info
		var err error
		if album == "" {
			m, err = s.C.ItemInfo(ctx, keys)
		} else {
			m, err = s.C.ItemInfoInAlbum(ctx, album, keys)
		}
		if err != nil {
			return nil, mapErr(err, false)
		}
		for k, in := range m {
			infos[k] = in
		}
	}
	out := make(map[string][]engine.Target, len(items))
	for _, it := range items {
		key := it.Key
		if it.Album != "" && !it.IsVideo {
			return nil, fmt.Errorf("album-only photo %s cannot be fetched through the api", key)
		}
		in, ok := infos[key]
		if !ok && it.Album == "" {
			return nil, fmt.Errorf("no item info for %s", key)
		}
		if it.IsVideo {
			out[key] = []engine.Target{{
				FileName: it.FileName, IsVideo: true, Archived: in.Archived,
				Resolve: func(ctx context.Context) (string, error) {
					u, err := s.C.VideoURL(ctx, key)
					return u, mapErr(err, false)
				},
			}}
			continue
		}
		if in.IsVideo {
			return nil, fmt.Errorf("item %s is listed as a photo but is a video", key)
		}
		if in.Edited {
			out[key] = []engine.Target{
				{URL: in.DownloadURL, FileName: it.FileName, IsEdited: true, Archived: in.Archived},
				{URL: in.OriginalURL, FileName: it.FileName, IsOriginal: true, Archived: in.Archived},
			}
		} else {
			out[key] = []engine.Target{{URL: in.DownloadURL, FileName: it.FileName, Archived: in.Archived}}
		}
	}
	return out, nil
}

// Albums implements engine.Source.
func (s *Source) Albums(ctx context.Context) ([]engine.Album, error) {
	var out []engine.Album
	seen := map[string]bool{}
	page := ""
	for range 1000 {
		albums, next, err := s.C.Albums(ctx, page)
		if err != nil {
			return nil, mapErr(err, true)
		}
		for _, a := range albums {
			out = append(out, engine.Album{Key: a.Key, Title: a.Title, Count: a.Count, Shared: a.Shared})
		}
		if next == "" {
			return out, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("%w: album list cursor did not advance", gperr.ErrSchemaDrift)
		}
		seen[next] = true
		page = next
	}
	return nil, fmt.Errorf("%w: album list did not end", gperr.ErrSchemaDrift)
}

// AlbumItems implements engine.Source.
func (s *Source) AlbumItems(ctx context.Context, albumKey, cursor string) ([]engine.Item, string, error) {
	items, next, err := s.C.AlbumItems(ctx, albumKey, cursor)
	if err != nil {
		return nil, "", mapErr(err, true)
	}
	return convertItems(items), next, nil
}
