package gpweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Transport sends requests from inside a signed-in photos.google.com page. Implemented by
// package gpweb/cdp (fetch() in the page); tests use fakes.
type Transport interface {
	// Session reads the live WIZ values of the page. It must fail with ErrSignedOut when
	// the page's main frame is on a sign-in or challenge page.
	Session(ctx context.Context) (Session, error)
	// Post sends a form POST to a path relative to https://photos.google.com and returns
	// the HTTP status and body. Small JSON only: media bytes never go through here.
	Post(ctx context.Context, urlPath, body string) (status int, resp string, err error)
}

// Errors the engine must treat specially.
var (
	// ErrSignedOut: the main frame is on accounts.google.com, an account chooser or a
	// verification page. Report "login failed" and stop; never retry.
	ErrSignedOut = errors.New("gpweb: signed out (login failed)")
)

// ErrBlocked is an HTTP 401/403/429 from the RPC endpoint, or a captcha / "unusual
// traffic" page in the tab (Status 0, Reason set). Stop and report; never retry, no backoff.
type ErrBlocked struct {
	Status int
	Reason string
}

func (e *ErrBlocked) Error() string {
	if e.Status == 0 {
		return "gpweb: blocked: " + e.Reason + ": stop"
	}
	return fmt.Sprintf("gpweb: HTTP %d from batchexecute: stop", e.Status)
}

// ErrSessionRejected: the endpoint answered HTTP 400 again after the session values
// were read afresh from the page. Stop.
var ErrSessionRejected = errors.New("gpweb: the session values were rejected twice (HTTP 400): stop")

// PageChecker is implemented by transports that can look at the tab: it is consulted
// when a response is not what a healthy page returns, so that sign-in and block pages
// are reported as such before anything is called a schema error.
type PageChecker interface {
	CheckPage(ctx context.Context) error
}

// ErrRPC is a per-call failure reported by the server (wrb.fr with an error code).
type ErrRPC struct {
	RPC  string
	Code []int
}

func (e *ErrRPC) Error() string {
	return fmt.Sprintf("gpweb: rpc %s failed with code %v", e.RPC, e.Code)
}

// Client issues allowlisted read-only RPCs, paced.
type Client struct {
	T Transport
	// MinInterval is the minimum time between two requests (default 500 ms = 2 req/s).
	MinInterval time.Duration
	// BatchSize is the number of calls of one rpc id per request for Details/ItemInfo (default 50).
	BatchSize int
	// PageSize for timeline requests (default 500).
	PageSize int
	// ListSource is the "source" field of the timeline request: 1 = the library
	// as the main grid shows it (archived items hidden), 2 = archive, 3 = both.
	ListSource int

	mu    sync.Mutex
	sess  *Session
	last  time.Time
	reqID int
}

// New returns a client with the default pacing.
func New(t Transport) *Client {
	return &Client{T: t, MinInterval: 500 * time.Millisecond, BatchSize: 50, PageSize: 500, ListSource: 1}
}

// Invalidate drops the cached session so the next call reads fresh WIZ values (call after
// navigating the page or after an auth-looking error).
func (c *Client) Invalidate() {
	c.mu.Lock()
	c.sess = nil
	c.mu.Unlock()
}

// do sends one batch of calls, paced, and returns the results by call id. After an
// HTTP 400 or an unreadable response the session values are read afresh once.
func (c *Client) do(ctx context.Context, calls []Call) (map[string]Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock() // also serialises requests: pacing is global
	for attempt := 0; ; attempt++ {
		results, retry, err := c.attempt(ctx, calls)
		if err == nil {
			m := make(map[string]Result, len(results))
			for _, r := range results {
				id := r.ID
				if id == "" {
					id = "generic"
				}
				m[id] = r
			}
			return m, nil
		}
		if !retry {
			return nil, err
		}
		if attempt > 0 {
			var se *SchemaError
			if errors.As(err, &se) {
				return nil, err
			}
			return nil, ErrSessionRejected
		}
		c.sess = nil
	}
}

// attempt makes one request; retry reports a failure that a fresh session may cure.
func (c *Client) attempt(ctx context.Context, calls []Call) (results []Result, retry bool, err error) {
	if c.sess == nil {
		s, err := c.T.Session(ctx)
		if err != nil {
			return nil, false, err
		}
		c.sess = &s
	}
	if wait := c.MinInterval - time.Since(c.last); wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	c.reqID += 100000
	path, body, err := BuildRequest(*c.sess, calls, c.reqID)
	if err != nil {
		return nil, false, err
	}
	status, resp, err := c.T.Post(ctx, path, body)
	c.last = time.Now()
	if err != nil {
		return nil, false, err
	}
	switch status {
	case 200:
	case 401, 403, 429:
		return nil, false, &ErrBlocked{Status: status}
	case 400:
		if chk, ok := c.T.(PageChecker); ok {
			if cerr := chk.CheckPage(ctx); cerr != nil {
				return nil, false, cerr
			}
		}
		return nil, true, fmt.Errorf("gpweb: HTTP 400 from batchexecute")
	default:
		return nil, false, fmt.Errorf("gpweb: HTTP %d from batchexecute", status)
	}
	results, err = ParseResponse(resp)
	if err != nil {
		if chk, ok := c.T.(PageChecker); ok {
			if cerr := chk.CheckPage(ctx); cerr != nil {
				return nil, false, cerr
			}
		}
		return nil, true, err
	}
	return results, false, nil
}

func (c *Client) one(ctx context.Context, rpc string, data any) (Result, error) {
	m, err := c.do(ctx, []Call{{RPC: rpc, Data: data, ID: "generic"}})
	if err != nil {
		return Result{}, err
	}
	r, ok := m["generic"]
	if !ok {
		return Result{}, &SchemaError{RPC: rpc, Path: "wrb.fr", Want: "entry with id generic"}
	}
	if len(r.ErrCode) > 0 || r.Payload == nil {
		return r, &ErrRPC{RPC: rpc, Code: r.ErrCode}
	}
	return r, nil
}

// Cursor is the position of a timeline walk. The zero value starts at the newest item.
type Cursor struct {
	PageID   string // nextPageId of the previous page
	BeforeMs int64  // last item timestamp of the previous page (items at that ms come again)
}

// ListPage fetches one timeline page (newest first) and filters it client-side by wall-clock
// capture time: items before `from` or after `to` (zero values = unbounded) are dropped.
// done is true when the walk is finished: no next page, or the page reached items older than from.
func (c *Client) ListPage(ctx context.Context, cur Cursor, from, to time.Time) (items []Item, next Cursor, done bool, err error) {
	var pageID, before any
	if cur.PageID != "" {
		pageID = cur.PageID
	}
	if cur.BeforeMs != 0 {
		before = cur.BeforeMs
	}
	r, err := c.one(ctx, RPCTimeline, []any{pageID, before, c.PageSize, nil, 1, c.ListSource})
	if err != nil {
		return nil, cur, false, err
	}
	all, nextPage, lastMs, err := parseTimeline(r.Payload)
	if err != nil {
		return nil, cur, false, err
	}
	for _, it := range all {
		w := it.WallClock()
		if !from.IsZero() && w.Before(from) {
			continue
		}
		if !to.IsZero() && !w.Before(to) {
			continue
		}
		items = append(items, it)
	}
	reachedFrom := len(all) > 0 && !from.IsZero() && all[len(all)-1].WallClock().Before(from)
	if nextPage == "" || reachedFrom {
		return items, Cursor{}, true, nil
	}
	// BeforeMs is the last timestamp itself, not minus one: items sharing a millisecond
	// across the page boundary would be lost otherwise. The caller drops the repeats by key
	// and bounds empty and repeated pages.
	return items, Cursor{PageID: nextPage, BeforeMs: lastMs}, false, nil
}

// Details fetches file name, size, camera etc. for keys, BatchSize calls per request.
func (c *Client) Details(ctx context.Context, keys []string) (map[string]Details, error) {
	out := make(map[string]Details, len(keys))
	for _, chunk := range chunks(keys, c.BatchSize) {
		calls := make([]Call, len(chunk))
		for i, k := range chunk {
			calls[i] = Call{RPC: RPCDetails, Data: []any{k}, ID: strconv.Itoa(i + 1)}
		}
		m, err := c.do(ctx, calls)
		if err != nil {
			return nil, err
		}
		for i, k := range chunk {
			r, ok := m[strconv.Itoa(i+1)]
			if !ok || len(r.ErrCode) > 0 || r.Payload == nil {
				return nil, &ErrRPC{RPC: RPCDetails, Code: r.ErrCode}
			}
			d, err := parseDetails(r.Payload)
			if err != nil {
				return nil, err
			}
			if d.Key != k {
				return nil, &SchemaError{RPC: RPCDetails, Path: "[0][0]", Want: "the requested key"}
			}
			out[k] = d
		}
	}
	return out, nil
}

// ItemInfo fetches download URLs and edit state (VrseUb), BatchSize calls per request.
func (c *Client) ItemInfo(ctx context.Context, keys []string) (map[string]Info, error) {
	return c.itemInfo(ctx, "", keys)
}

// ItemInfoInAlbum is ItemInfo for album-scoped keys (items of an album that are not in
// the library, e.g. other people's photos in a shared album). The page sends the album key
// as second element when a photo is opened inside an album.
func (c *Client) ItemInfoInAlbum(ctx context.Context, albumKey string, keys []string) (map[string]Info, error) {
	if albumKey == "" {
		return nil, errors.New("gpweb: ItemInfoInAlbum needs an album key")
	}
	return c.itemInfo(ctx, albumKey, keys)
}

// ItemInfoInShare is ItemInfo for the items of a shared album opened through its share link
// (the page's /share/<albumKey>/photo/<key>?key=<shareKey> view). This is the only lookup
// the server answers for other people's photos that are not in the library: the answer
// carries the download URL the page's own Download uses, in DownloadURL. It may be a zip
// (a motion photo: a video-downloads URL). Only DownloadURL and Key are set.
//
// shareKey is empty for an album the account joined: its /share/<albumKey> page has no
// ?key= and the page then sends a null share key slot.
func (c *Client) ItemInfoInShare(ctx context.Context, albumKey, shareKey string, keys []string) (map[string]Info, error) {
	if albumKey == "" {
		return nil, errors.New("gpweb: ItemInfoInShare needs an album key")
	}
	var share any
	if shareKey != "" {
		share = shareKey
	}
	return c.lookupInfo(ctx, keys, func(k string) any {
		return []any{k, nil, share, nil, albumKey, nil, nil, []any{1}}
	}, parseShareInfo)
}

func (c *Client) itemInfo(ctx context.Context, albumKey string, keys []string) (map[string]Info, error) {
	return c.lookupInfo(ctx, keys, func(k string) any {
		// the page sends [key, null, null, 1] in the library view and
		// [key, albumKey, null, 1, null, null, null, [1]] inside an album
		if albumKey != "" {
			return []any{k, albumKey, nil, 1, nil, nil, nil, []any{1}}
		}
		return []any{k, nil, nil, 1}
	}, parseInfo)
}

func (c *Client) lookupInfo(ctx context.Context, keys []string, payload func(key string) any, parse func(json.RawMessage) (Info, error)) (map[string]Info, error) {
	out := make(map[string]Info, len(keys))
	for _, chunk := range chunks(keys, c.BatchSize) {
		calls := make([]Call, len(chunk))
		for i, k := range chunk {
			calls[i] = Call{RPC: RPCItemInfo, Data: payload(k), ID: strconv.Itoa(i + 1)}
		}
		m, err := c.do(ctx, calls)
		if err != nil {
			return nil, err
		}
		for i, k := range chunk {
			r, ok := m[strconv.Itoa(i+1)]
			if !ok || len(r.ErrCode) > 0 || r.Payload == nil {
				return nil, &ErrRPC{RPC: RPCItemInfo, Code: r.ErrCode}
			}
			in, err := parse(r.Payload)
			if err != nil {
				return nil, err
			}
			if in.Key != k {
				return nil, &SchemaError{RPC: RPCItemInfo, Path: "[0][0]", Want: "the requested key"}
			}
			out[k] = in
		}
	}
	return out, nil
}

// VideoURL asks for the download URL of one video (pLFTfd, one key per call, like the page).
// The URL is short-lived: download right after getting it.
func (c *Client) VideoURL(ctx context.Context, key string) (string, error) {
	r, err := c.one(ctx, RPCVideoURL, [][]string{{key}})
	if err != nil {
		return "", err
	}
	u, err := parseVideoURL(r.Payload)
	if err != nil {
		return "", err
	}
	return u + "?authuser=0", nil
}

// DownloadTargets returns the files to fetch for items. Photos need one ItemInfo lookup
// (batched) to tell edited from plain items; videos need one pLFTfd call each. details is
// optional and only used to fill FileName and Size.
func (c *Client) DownloadTargets(ctx context.Context, items []Item, details map[string]Details) (map[string][]Target, error) {
	var photoKeys []string
	for _, it := range items {
		if !it.IsVideo {
			photoKeys = append(photoKeys, it.Key)
		}
	}
	infos, err := c.ItemInfo(ctx, photoKeys)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]Target, len(items))
	for _, it := range items {
		d := details[it.Key]
		if it.IsVideo {
			u, err := c.VideoURL(ctx, it.Key)
			if err != nil {
				return nil, err
			}
			out[it.Key] = []Target{{Key: it.Key, URL: u, FileName: d.Name, IsVideo: true, Size: d.Size}}
			continue
		}
		in := infos[it.Key]
		if in.IsVideo { // listing said photo, info says video: refuse to guess
			return nil, &SchemaError{RPC: RPCItemInfo, Path: "[0][15]{76647426}", Want: "consistent video flag"}
		}
		ts := []Target{{Key: it.Key, URL: in.DownloadURL, FileName: d.Name, IsEdited: in.Edited}}
		if in.Edited {
			ts = append(ts, Target{Key: it.Key, URL: in.OriginalURL, FileName: originalName(d.Name), IsOriginal: true, Size: d.Size})
		} else {
			ts[0].Size = d.Size
		}
		out[it.Key] = ts
	}
	return out, nil
}

// originalName inserts _original before the extension.
func originalName(name string) string {
	if name == "" {
		return ""
	}
	if i := strings.LastIndex(name, "."); i > 0 {
		return name[:i] + "_original" + name[i:]
	}
	return name + "_original"
}

// Albums lists albums (own and shared by link), one page; pass the returned next id to continue.
func (c *Client) Albums(ctx context.Context, pageID string) ([]Album, string, error) {
	var pid any
	if pageID != "" {
		pid = pageID
	}
	r, err := c.one(ctx, RPCAlbums, []any{pid, nil, nil, nil, 1, nil, nil, 100, []any{2}, 5})
	if err != nil {
		return nil, "", err
	}
	return parseAlbums(r.Payload)
}

// AlbumItems lists one page of an album's items. Keys are album-scoped: join with the
// library on DedupKey. next is "" at the end.
func (c *Client) AlbumItems(ctx context.Context, albumKey, pageID string) ([]Item, string, error) {
	var pid any
	if pageID != "" {
		pid = pageID
	}
	// payload as the page sends it for the first page: [albumKey, null, null, null]; later pages carry the page id at [1]
	r, err := c.one(ctx, RPCAlbumItems, []any{albumKey, pid, nil, nil})
	if err != nil {
		return nil, "", err
	}
	return parseAlbumItems(r.Payload)
}

// AlbumItemsInShare is AlbumItems for a shared album opened through its share link:
// the page's /share/<albumKey>?key=<shareKey> view sends [albumKey, null, null, shareKey, 1]
// (later pages carry the page id at [1], as in the plain shape). The server refuses the
// plain shape for some albums shared with the account.
func (c *Client) AlbumItemsInShare(ctx context.Context, albumKey, shareKey, pageID string) ([]Item, string, error) {
	if albumKey == "" || shareKey == "" {
		return nil, "", errors.New("gpweb: AlbumItemsInShare needs an album key and a share key")
	}
	var pid any
	if pageID != "" {
		pid = pageID
	}
	r, err := c.one(ctx, RPCAlbumItems, []any{albumKey, pid, nil, shareKey, 1})
	if err != nil {
		return nil, "", err
	}
	return parseAlbumItems(r.Payload)
}

func chunks(s []string, n int) [][]string {
	if n < 1 {
		n = 1
	}
	var out [][]string
	for len(s) > 0 {
		k := min(n, len(s))
		out = append(out, s[:k])
		s = s[k:]
	}
	return out
}
