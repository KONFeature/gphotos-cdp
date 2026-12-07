// Package websource implements engine.Source on top of gpweb, the read-only
// client of the web app's own RPCs. Google is reached only through gpweb.
package websource

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spraot/gphotos-cdp/internal/engine"
	"github.com/spraot/gphotos-cdp/internal/gperr"
	"github.com/spraot/gphotos-cdp/internal/gpweb"
)

// Source adapts a gpweb.Client.
type Source struct {
	C *gpweb.Client

	mu     sync.Mutex
	shares map[string]string // album key -> share key, filled from the album list on first need
	// albums listed through their share link: the server refused the plain listing
	viaShare map[string]bool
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

// DownloadTargets implements engine.Source. Library photos are resolved with one
// batched VrseUb lookup; a video's URL is asked for (pLFTfd, one key per call) by
// the worker right before its download, through Target.Resolve. Photos of a shared
// album that are not in the library (album-scoped keys) are resolved with the
// share-link shape of VrseUb, which is what the page's own Download uses: the library
// and album shapes are refused for them.
func (s *Source) DownloadTargets(ctx context.Context, items []engine.Item) (map[string][]engine.Target, error) {
	// One lookup per context: the library, and each album for album-only photos.
	// Library videos are looked up too: only the archived flag is wanted from them.
	// Album-only videos are fetched with pLFTfd.
	libKeys := []string{}
	shareKeys := map[string][]string{}
	for _, it := range items {
		switch {
		case it.Album == "":
			libKeys = append(libKeys, it.Key)
		case !it.IsVideo:
			shareKeys[it.Album] = append(shareKeys[it.Album], it.Key)
		}
	}
	infos := map[string]gpweb.Info{}
	if len(libKeys) > 0 {
		m, err := s.C.ItemInfo(ctx, libKeys)
		if err != nil {
			return nil, mapErr(err, false)
		}
		for k, in := range m {
			infos[k] = in
		}
	}
	for album, keys := range shareKeys {
		share, err := s.shareKey(ctx, album)
		if err != nil {
			return nil, err
		}
		m, err := s.C.ItemInfoInShare(ctx, album, share, keys)
		if err != nil {
			var rpcErr *gpweb.ErrRPC
			if errors.As(err, &rpcErr) {
				// the server refused the lookup: the same answer on every run
				return nil, fmt.Errorf("%w: %v", engine.ErrAlbumPhotoUnfetchable, err)
			}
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
			in, ok := infos[key]
			if !ok {
				return nil, fmt.Errorf("no item info for album photo %s", key)
			}
			out[key] = []engine.Target{shareTarget(it, in)}
			continue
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
		first := classify(engine.Target{URL: in.DownloadURL, FileName: it.FileName, IsEdited: in.Edited, Archived: in.Archived})
		if in.Edited {
			out[key] = []engine.Target{
				first,
				{URL: in.OriginalURL, FileName: it.FileName, IsOriginal: true, Archived: in.Archived},
			}
		} else {
			out[key] = []engine.Target{first}
		}
	}
	return out, nil
}

// archiveHost serves the zips of motion photos.
const archiveHost = "video-downloads.googleusercontent.com"

// shareTarget is the download of a photo of a shared album, as the page starts it: the URL
// of the share-link lookup with authuser=0.
func shareTarget(it engine.Item, in gpweb.Info) engine.Target {
	return classify(engine.Target{URL: withAuthUser(in.DownloadURL), FileName: it.FileName, NoSize: true})
}

// classify marks what Google does to the file of a photo, as observed through the page's
// own Download (Shift+D) of library and shared-album photos:
//   - a motion photo (iPhone live photo) comes as a zip from the video-downloads host;
//   - a HEIC original (Samsung, iPhone) comes converted to a jpeg of the same name stem.
//
// Everything else keeps the exact name and, when the size is known, the exact size.
func classify(t engine.Target) engine.Target {
	if u, err := url.Parse(t.URL); err == nil && strings.EqualFold(u.Hostname(), archiveHost) {
		t.IsArchive = true
		return t
	}
	switch strings.ToLower(fileExt(t.FileName)) {
	case ".heic", ".heif":
		t.Loose = true
	}
	return t
}

func fileExt(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i:]
	}
	return ""
}

// withAuthUser adds authuser=0 like the page does when it starts the download.
func withAuthUser(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Query().Has("authuser") {
		return raw
	}
	q := u.Query()
	q.Set("authuser", "0")
	u.RawQuery = q.Encode()
	return u.String()
}

// shareKey returns the share key of an album (the key= of its /share/ link), read from the
// album list once; "" for an album without one (joined albums).
func (s *Source) shareKey(ctx context.Context, album string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shares == nil {
		shares := map[string]string{}
		seen := map[string]bool{}
		page := ""
		for range 1000 {
			albums, next, err := s.C.Albums(ctx, page)
			if err != nil {
				return "", mapErr(err, false)
			}
			for _, a := range albums {
				if a.AuthKey != "" {
					shares[a.Key] = a.AuthKey
				}
			}
			if next == "" || seen[next] {
				break
			}
			seen[next] = true
			page = next
		}
		s.shares = shares
	}
	// An album the account joined has no share key in the list: its photos are asked for
	// without one, as the page's /share/<albumKey>/photo/<key> view does.
	return s.shares[album], nil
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
// Some albums shared with the account are refused in the plain shape (RPC error):
// those are listed like the page's /share/ view does, with the album's share key.
func (s *Source) AlbumItems(ctx context.Context, albumKey, cursor string) ([]engine.Item, string, error) {
	s.mu.Lock()
	viaShare := s.viaShare[albumKey]
	s.mu.Unlock()
	var items []gpweb.Item
	var next string
	var err error
	if !viaShare {
		items, next, err = s.C.AlbumItems(ctx, albumKey, cursor)
		var rpcErr *gpweb.ErrRPC
		// Decided on the first page, for the rest of the run: the engine walks an
		// album from its first page, and a later refusal is an error like any other.
		if errors.As(err, &rpcErr) && cursor == "" {
			share, serr := s.shareKey(ctx, albumKey)
			if serr != nil {
				return nil, "", serr // the album list failed: sign-out, 429...
			}
			if share != "" { // a joined album has none: the server's refusal stands
				viaShare = true
				s.mu.Lock()
				if s.viaShare == nil {
					s.viaShare = map[string]bool{}
				}
				s.viaShare[albumKey] = true
				s.mu.Unlock()
			}
		}
	}
	if viaShare {
		share, serr := s.shareKey(ctx, albumKey)
		if serr != nil {
			return nil, "", serr
		}
		items, next, err = s.C.AlbumItemsInShare(ctx, albumKey, share, cursor)
	}
	if err != nil {
		return nil, "", mapErr(err, true)
	}
	return convertItems(items), next, nil
}
