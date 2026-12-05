package gpweb

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Geo is a position in degrees.
type Geo struct{ Lat, Lng float64 }

// Item is one row of a library or album listing (lcxiM, snAcKc).
type Item struct {
	Key        string // mediaKey; equals the id in /photo/<id> for library listings, album-scoped in album listings
	BaseURL    string // thumbnail base URL; "=s0-d-I?authuser=0" gives the download
	DedupKey   string // stable across library and album contexts
	Width      int
	Height     int
	CaptureMs  int64 // UTC instant, ms
	TZOffsetMs int64
	UploadMs   int64
	IsVideo    bool
	DurationMs int64
	Favourite  bool
	Geo        *Geo
}

// Taken is the capture instant.
func (i Item) Taken() time.Time { return time.UnixMilli(i.CaptureMs).UTC() }

// WallClock is the capture time as shown in the item's own time zone, expressed in UTC
// (use it for date filters like -from).
func (i Item) WallClock() time.Time { return time.UnixMilli(i.CaptureMs + i.TZOffsetMs).UTC() }

// Details is the fDcn4b answer for one item (the info panel).
type Details struct {
	Key         string
	Name        string // file name of the ORIGINAL
	Description string
	CaptureMs   int64
	TZOffsetMs  int64
	Size        int64 // bytes of the ORIGINAL
	Width       int
	Height      int
	DedupKey    string
	CameraMake  string
	CameraModel string
}

// Info is the VrseUb answer: download URLs and edit state of a photo.
type Info struct {
	Key         string
	DownloadURL string // edited version when Edited, else the original (suffix =s0-d-I)
	OriginalURL string // lh3.google.com/pwu/...: the original bytes (redirects)
	Edited      bool   // true when [0][1][4] is non-null
	Archived    bool
	Favourite   bool
	IsVideo     bool // video rows carry no download URLs: use pLFTfd
}

// Album is one row of the album list.
type Album struct {
	Key        string
	Title      string
	Count      int
	Shared     bool
	AuthKey    string
	CreatedMs  int64
	ModifiedMs int64
}

// Target is one file to download for an item.
type Target struct {
	Key        string
	URL        string
	FileName   string // expected name ("" when Details were not given); originals of edited items get "_original"
	IsOriginal bool   // the original of an edited item
	IsVideo    bool
	IsEdited   bool  // the file is the edited version
	Size       int64 // original size when known, 0 otherwise
}

// --- accessors over decoded JSON; every miss yields a SchemaError with the index path ---

type node struct {
	v    any
	rpc  string
	path string
}

func root(rpc string, raw json.RawMessage) (node, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return node{}, &SchemaError{RPC: rpc, Path: "", Want: "JSON"}
	}
	return node{v: v, rpc: rpc}, nil
}

func (n node) at(i int) node {
	arr, ok := n.v.([]any)
	c := node{rpc: n.rpc, path: fmt.Sprintf("%s[%d]", n.path, i)}
	if ok && i < len(arr) {
		c.v = arr[i]
	}
	return c
}

func (n node) key(k string) node {
	m, _ := n.v.(map[string]any)
	return node{v: m[k], rpc: n.rpc, path: n.path + "{" + k + "}"}
}

func (n node) last() node {
	arr, _ := n.v.([]any)
	if len(arr) == 0 {
		return node{rpc: n.rpc, path: n.path + "[last]"}
	}
	return node{v: arr[len(arr)-1], rpc: n.rpc, path: fmt.Sprintf("%s[%d]", n.path, len(arr)-1)}
}

func (n node) isNull() bool { return n.v == nil }

func (n node) list() ([]any, error) {
	a, ok := n.v.([]any)
	if !ok {
		return nil, n.bad("array")
	}
	return a, nil
}

func (n node) elems() ([]node, error) {
	a, err := n.list()
	if err != nil {
		return nil, err
	}
	out := make([]node, len(a))
	for i, v := range a {
		out[i] = node{v: v, rpc: n.rpc, path: fmt.Sprintf("%s[%d]", n.path, i)}
	}
	return out, nil
}

func (n node) bad(want string) error {
	return &SchemaError{RPC: n.rpc, Path: n.path, Want: want}
}

func (n node) str() (string, error) {
	s, ok := n.v.(string)
	if !ok {
		return "", n.bad("string")
	}
	return s, nil
}

func (n node) strOpt() string { s, _ := n.v.(string); return s }

func (n node) num() (int64, error) {
	f, ok := n.v.(float64)
	if !ok {
		return 0, n.bad("number")
	}
	return int64(f), nil
}

func (n node) numOpt() int64 { f, _ := n.v.(float64); return int64(f) }

func (n node) boolOpt() bool { b, _ := n.v.(bool); return b }

// --- parsers ---

// parseListRow parses a library/album row (lcxiM [0][i], snAcKc [1][i]).
func parseListRow(n node) (Item, error) {
	var it Item
	var err error
	if it.Key, err = n.at(0).str(); err != nil {
		return it, err
	}
	thumb := n.at(1)
	if it.BaseURL, err = thumb.at(0).str(); err != nil {
		return it, err
	}
	it.Width = int(thumb.at(1).numOpt())
	it.Height = int(thumb.at(2).numOpt())
	if it.CaptureMs, err = n.at(2).num(); err != nil {
		return it, err
	}
	it.DedupKey = n.at(3).strOpt()
	it.TZOffsetMs = n.at(4).numOpt()
	it.UploadMs = n.at(5).numOpt()
	ext := n.last()
	if _, ok := ext.v.(map[string]any); !ok {
		return it, ext.bad("object of extension fields")
	}
	if d := ext.key("76647426"); !d.isNull() {
		it.IsVideo = true
		it.DurationMs = d.at(0).numOpt()
	}
	it.Favourite = ext.key("163238866").at(0).boolOpt()
	if g := ext.key("129168200").at(1).at(0); !g.isNull() {
		lat, lng := g.at(0), g.at(1)
		if lat.v != nil && lng.v != nil {
			it.Geo = &Geo{Lat: float64(lat.numOpt()) / 1e7, Lng: float64(lng.numOpt()) / 1e7}
		}
	}
	return it, nil
}

func parseRows(n node) ([]Item, error) {
	if n.isNull() {
		return nil, nil
	}
	rows, err := n.elems()
	if err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(rows))
	for _, r := range rows {
		it, err := parseListRow(r)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, nil
}

// parseTimeline parses an lcxiM payload: items, next page id, last item timestamp (ms).
func parseTimeline(raw json.RawMessage) (items []Item, nextPage string, lastMs int64, err error) {
	r, err := root(RPCTimeline, raw)
	if err != nil {
		return nil, "", 0, err
	}
	if items, err = parseRows(r.at(0)); err != nil {
		return nil, "", 0, err
	}
	nextPage = r.at(1).strOpt()
	if s := r.at(2).strOpt(); s != "" {
		fmt.Sscan(s, &lastMs)
	} else {
		lastMs = r.at(2).numOpt()
	}
	if len(items) > 0 && lastMs == 0 {
		lastMs = items[len(items)-1].CaptureMs
	}
	return items, nextPage, lastMs, nil
}

func parseDetails(raw json.RawMessage) (Details, error) {
	var d Details
	r, err := root(RPCDetails, raw)
	if err != nil {
		return d, err
	}
	n := r.at(0)
	if d.Key, err = n.at(0).str(); err != nil {
		return d, err
	}
	d.Description = n.at(1).strOpt()
	if d.Name, err = n.at(2).str(); err != nil {
		return d, err
	}
	if d.CaptureMs, err = n.at(3).num(); err != nil {
		return d, err
	}
	d.TZOffsetMs = n.at(4).numOpt()
	if d.Size, err = n.at(5).num(); err != nil {
		return d, err
	}
	d.Width, d.Height = int(n.at(6).numOpt()), int(n.at(7).numOpt())
	d.DedupKey = n.at(11).strOpt()
	d.CameraMake = n.at(23).at(0).strOpt()
	d.CameraModel = n.at(23).at(1).strOpt()
	return d, nil
}

func parseInfo(raw json.RawMessage) (Info, error) {
	var in Info
	r, err := root(RPCItemInfo, raw)
	if err != nil {
		return in, err
	}
	item := r.at(0)
	if in.Key, err = item.at(0).str(); err != nil {
		return in, err
	}
	if _, err := item.at(1).list(); err != nil {
		return in, err
	}
	in.DownloadURL = r.at(1).strOpt()
	in.OriginalURL = r.at(7).strOpt()
	in.Edited = !item.at(1).at(4).isNull()
	in.Archived = item.at(13).boolOpt()
	ext := item.at(15)
	if _, ok := ext.v.(map[string]any); !ok {
		ext = item.last()
	}
	in.Favourite = ext.key("163238866").at(0).boolOpt()
	in.IsVideo = !ext.key("76647426").isNull()
	if !in.IsVideo && (in.DownloadURL == "" || in.OriginalURL == "") {
		return in, r.bad("download URLs ([1], [7]) on a photo")
	}
	return in, nil
}

// parseShareInfo reads the answer to the share-link shape of VrseUb: the item key at
// [0][0] and the page's download URL at [1] (lh3 =s0-d-ip for a photo, a
// video-downloads URL for a zip of a motion photo). The layout of the item block
// differs from the library's, so nothing else is read.
func parseShareInfo(raw json.RawMessage) (Info, error) {
	var in Info
	r, err := root(RPCItemInfo, raw)
	if err != nil {
		return in, err
	}
	if in.Key, err = r.at(0).at(0).str(); err != nil {
		return in, err
	}
	u, err := r.at(1).str()
	if err != nil {
		return in, err
	}
	if !strings.HasPrefix(u, "https://") {
		return in, r.at(1).bad("https download URL")
	}
	in.DownloadURL = u
	return in, nil
}

func parseAlbumRow(n node) (Album, error) {
	var a Album
	var err error
	if a.Key, err = n.at(0).str(); err != nil {
		return a, err
	}
	ext := n.last().key("72930366")
	if ext.isNull() {
		return a, n.last().bad("album block {72930366}")
	}
	a.Title = ext.at(1).strOpt()
	a.Count = int(ext.at(3).numOpt())
	a.Shared = ext.at(4).boolOpt()
	a.AuthKey = ext.at(5).strOpt()
	a.CreatedMs = ext.at(2).at(0).numOpt()
	a.ModifiedMs = ext.at(2).at(9).numOpt()
	return a, nil
}

func parseAlbums(raw json.RawMessage) ([]Album, string, error) {
	r, err := root(RPCAlbums, raw)
	if err != nil {
		return nil, "", err
	}
	var out []Album
	if !r.at(0).isNull() {
		rows, err := r.at(0).elems()
		if err != nil {
			return nil, "", err
		}
		for _, row := range rows {
			a, err := parseAlbumRow(row)
			if err != nil {
				return nil, "", err
			}
			out = append(out, a)
		}
	}
	return out, r.at(1).strOpt(), nil
}

func parseAlbumItems(raw json.RawMessage) ([]Item, string, error) {
	r, err := root(RPCAlbumItems, raw)
	if err != nil {
		return nil, "", err
	}
	items, err := parseRows(r.at(1))
	if err != nil {
		return nil, "", err
	}
	return items, r.at(2).strOpt(), nil
}

func parseVideoURL(raw json.RawMessage) (string, error) {
	r, err := root(RPCVideoURL, raw)
	if err != nil {
		return "", err
	}
	u, err := r.at(0).str()
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(u, "https://") {
		return "", r.at(0).bad("https URL")
	}
	return u, nil
}
