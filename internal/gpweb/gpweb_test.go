package gpweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

// --- synthetic fixtures mirroring the real shapes (invented keys, names, numbers) ---

const baseThumb = "https://photos.fife.usercontent.google.com/pw/TESTTOKEN"

func listRow(key string, ms, tz int64, ext map[string]any) []any {
	if ext == nil {
		ext = map[string]any{}
	}
	ext["15"] = 12345.0
	if _, ok := ext["163238866"]; !ok {
		ext["163238866"] = []any{false}
	}
	return []any{key, []any{baseThumb + key, 4000.0, 3000.0, nil, nil, nil, nil, nil, []any{1.0}, []any{12345678.0}},
		float64(ms), "dedup-" + key, float64(tz), float64(ms + 1000), nil, []any{[]any{1.0}}, 2.0, ext}
}

func timeline(rows [][]any, next string, lastMs int64) []any {
	r := make([]any, len(rows))
	for i := range rows {
		r[i] = rows[i]
	}
	var n any
	if next != "" {
		n = next
	}
	return []any{r, n, fmt.Sprint(lastMs)}
}

func detailsPayload(key, name string, size int64) []any {
	d := make([]any, 33)
	d[0], d[1], d[2], d[3], d[4], d[5], d[6], d[7] = key, "a caption", name, 1700000000000.0, 3600000.0, float64(size), 4000.0, 3000.0
	d[11] = "dedup-" + key
	d[23] = []any{"TestMake", "TestModel", nil, 1.0}
	return []any{d}
}

func infoPayload(key string, edited, video bool) []any {
	thumb := []any{baseThumb + key, 4000.0, 3000.0, nil, nil}
	if edited {
		thumb[4] = []any{[]any{2000.0, 1500.0}}
	}
	ext := map[string]any{"163238866": []any{false}}
	if video {
		ext["76647426"] = []any{5000.0}
	}
	item := make([]any, 16)
	item[0], item[1], item[13], item[15] = key, thumb, false, ext
	p := make([]any, 14)
	p[0] = item
	if !video {
		p[1] = baseThumb + key + "=s0-d-I"
		p[7] = "https://lh3.google.com/pwu/ORIG" + key
	}
	return p
}

func albumRow(key, title string, shared bool) []any {
	blk := []any{nil, title, []any{1.0, 2.0, nil, nil, 3.0, nil, nil, nil, nil, 9.0}, 7.0, nil, "authkey"}
	if shared {
		blk[4] = true
	}
	return []any{key, []any{"cover"}, nil, nil, nil, nil, []any{[]any{1.0}}, nil, map[string]any{"72930366": blk}}
}

// wrap makes a batchexecute response body with the given per-call payloads.
func wrap(t *testing.T, rpc string, ids []string, payloads []any) string {
	t.Helper()
	var entries []any
	for i, p := range payloads {
		var inner any
		var errc any
		if p == nil {
			errc = []any{3.0}
		} else {
			b, _ := json.Marshal(p)
			inner = string(b)
		}
		entries = append(entries, []any{"wrb.fr", rpc, inner, nil, nil, errc, ids[i]})
	}
	entries = append(entries, []any{"di", 42.0}, []any{"af.httprm", 42.0, "1", 11.0})
	line, _ := json.Marshal(entries)
	return ")]}'\n\n" + fmt.Sprint(len(line)) + "\n" + string(line) + "\n25\n[[\"e\",4,null,null,1336]]\n"
}

type fakeTransport struct {
	t        *testing.T
	sessions int
	requests []string // decoded f.req of each request
	handler  func(rpc string, calls []callIn) string
	status   int
}

type callIn struct {
	ID   string
	Data json.RawMessage
}

func (f *fakeTransport) Session(ctx context.Context) (Session, error) {
	f.sessions++
	return Session{PathPrefix: "/_/PhotosUi/", SourcePath: "/", FSID: "sid", BL: "boq_test", At: "tok:1", HL: "fr"}, nil
}

func (f *fakeTransport) Post(ctx context.Context, urlPath, body string) (int, string, error) {
	vals, _ := url.ParseQuery(strings.TrimSuffix(body, "&"))
	var freq [][][]any
	if err := json.Unmarshal([]byte(vals.Get("f.req")), &freq); err != nil {
		f.t.Fatalf("bad f.req: %v", err)
	}
	f.requests = append(f.requests, vals.Get("f.req"))
	if vals.Get("at") != "tok:1" {
		f.t.Fatalf("at missing")
	}
	var calls []callIn
	rpc := ""
	for _, c := range freq[0] {
		rpc = c[0].(string)
		calls = append(calls, callIn{ID: c[3].(string), Data: json.RawMessage(c[1].(string))})
	}
	st := f.status
	if st == 0 {
		st = 200
	}
	return st, f.handler(rpc, calls), nil
}

func newClient(t *testing.T, h func(rpc string, calls []callIn) string) (*Client, *fakeTransport) {
	ft := &fakeTransport{t: t, handler: h}
	c := New(ft)
	c.MinInterval = 0
	return c, ft
}

// --- tests ---

func TestAllowlistRefusesUnknownAndMutatingIDs(t *testing.T) {
	for _, rpc := range []string{"zy0IHe", "nMFwOc", "yCLA7", "dnv2s", "e9T5je", "F2A0H", "", "lcxiM ", "Z5xsfc,x"} {
		_, _, err := BuildRequest(Session{}, []Call{{RPC: rpc, Data: []any{}}}, 1)
		var na *ErrNotAllowed
		if !errors.As(err, &na) {
			t.Errorf("rpc %q: want ErrNotAllowed, got %v", rpc, err)
		}
	}
	// one refused call refuses the whole batch
	_, _, err := BuildRequest(Session{}, []Call{{RPC: RPCDetails, Data: []any{"k"}}, {RPC: "zy0IHe", Data: []any{nil}}}, 1)
	if err == nil {
		t.Fatal("mixed batch must be refused")
	}
}

func TestAllowlistPayloadRestrictions(t *testing.T) {
	ok := func(rpc string, data any) bool { return checkAllowed(rpc, data) == nil }
	if !ok(RPCUploadList, []any{"", []any{[]any{4, "ra", 0, 0}}, nil}) || !ok(RPCUploadList, []any{"", []any{[]any{4, "ra", 0, 0}}, "page"}) {
		t.Error("EzkLib upload-date listing must be allowed")
	}
	for _, bad := range []any{
		[]any{"Favorites", []any{[]any{5, "8", 0, 9}}, nil},
		[]any{"cat", nil, nil},
		[]any{"", []any{[]any{4, "ra", 0, 1}}, nil},
		[]any{"", []any{[]any{4, "ra", 0, 0}}, 5},
		[]any{"", []any{[]any{4, "ra", 0, 0}}},
	} {
		if ok(RPCUploadList, bad) {
			t.Errorf("EzkLib payload %v must be refused", bad)
		}
	}
	if !ok(RPCVideoURL, [][]string{{"AF1QipTESTVIDEOKEY"}}) {
		t.Error("pLFTfd exact shape must be allowed")
	}
	for _, bad := range []any{
		[]any{[]any{"AF1QipTESTVIDEOKEY"}, nil, nil, 1},
		[][]string{{"AF1QipTESTVIDEOKEY", "AF1QipTESTOTHERKEY"}},
		[][]string{{"AF1QipTESTVIDEOKEY"}, {"AF1QipTESTOTHERKEY"}},
		[]any{[]any{"AF1QipTESTVIDEOKEY"}, nil, "authkey"},
		[][]string{{"bad key with spaces"}},
		[][]string{{}},
		"AF1QipTESTVIDEOKEY",
	} {
		if ok(RPCVideoURL, bad) {
			t.Errorf("pLFTfd payload %v must be refused", bad)
		}
	}
}

func TestBuildRequestEnvelope(t *testing.T) {
	s := Session{PathPrefix: "/_/PhotosUi/", SourcePath: "/photo/AF1QipTEST", FSID: "123", BL: "boq_x", At: "tok:9", HL: "fr"}
	p, body, err := BuildRequest(s, []Call{{RPC: RPCDetails, Data: []any{"AF1QipA"}, ID: "1"}, {RPC: RPCDetails, Data: []any{"AF1QipB"}, ID: "2"}}, 200000)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(p)
	if u.Path != "/_/PhotosUi/data/batchexecute" {
		t.Errorf("path %q", u.Path)
	}
	q := u.Query()
	for k, want := range map[string]string{"rpcids": "fDcn4b", "source-path": "/photo/AF1QipTEST", "f.sid": "123", "bl": "boq_x", "hl": "fr", "rt": "c", "_reqid": "200000"} {
		if q.Get(k) != want {
			t.Errorf("%s=%q want %q", k, q.Get(k), want)
		}
	}
	form, _ := url.ParseQuery(body)
	if form.Get("at") != "tok:9" || !strings.HasSuffix(body, "&") {
		t.Errorf("at/trailing &: %q", body)
	}
	if got := form.Get("f.req"); got != `[[["fDcn4b","[\"AF1QipA\"]",null,"1"],["fDcn4b","[\"AF1QipB\"]",null,"2"]]]` {
		t.Errorf("f.req %s", got)
	}
}

func TestParseResponseKeepsWrbFrLinesAndErrors(t *testing.T) {
	body := wrap(t, "VrseUb", []string{"1", "2"}, []any{[]any{"x"}, nil})
	res, err := ParseResponse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 2 || res[0].ID != "1" || string(res[0].Payload) != `["x"]` {
		t.Fatalf("results %+v", res)
	}
	if len(res[1].ErrCode) != 1 || res[1].ErrCode[0] != 3 || res[1].Payload != nil {
		t.Fatalf("error entry %+v", res[1])
	}
	if _, err := ParseResponse(")]}'\n\n5\n[[\"e\"]]\n"); err == nil {
		t.Fatal("a response without wrb.fr must be an error")
	}
}

func TestListPageFiltersByWallClockAndStops(t *testing.T) {
	tz := int64(3600000)
	d := func(day int) int64 { return time.Date(2026, 3, day, 12, 0, 0, 0, time.UTC).UnixMilli() - tz }
	rows := [][]any{
		listRow("AF1QipTEST4", d(22), tz, nil),
		listRow("AF1QipTEST3", d(21), tz, map[string]any{"76647426": []any{61000.0}}),
		listRow("AF1QipTEST2", d(20), tz, map[string]any{"129168200": []any{nil, []any{[]any{482345678.0, 23456789.0}}}}),
		listRow("AF1QipTEST1", d(19), tz, nil),
	}
	c, ft := newClient(t, func(rpc string, calls []callIn) string {
		if rpc != RPCTimeline {
			t.Fatalf("rpc %s", rpc)
		}
		return wrap(t, rpc, []string{"generic"}, []any{timeline(rows, "next-page", d(19))})
	})
	from := time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 3, 22, 0, 0, 0, 0, time.UTC)
	items, next, done, err := c.ListPage(context.Background(), Cursor{}, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Key != "AF1QipTEST3" || items[1].Key != "AF1QipTEST2" {
		t.Fatalf("items %+v", items)
	}
	if !done || next != (Cursor{}) {
		t.Errorf("page reached items older than from: done=%v next=%+v", done, next)
	}
	if !items[0].IsVideo || items[0].DurationMs != 61000 {
		t.Errorf("video flag/duration: %+v", items[0])
	}
	if g := items[1].Geo; g == nil || g.Lat < 48.23 || g.Lat > 48.24 || g.Lng < 2.34 || g.Lng > 2.35 {
		t.Errorf("geo %+v", items[1].Geo)
	}
	if items[0].WallClock().Hour() != 12 || items[0].TZOffsetMs != tz {
		t.Errorf("wall clock %v", items[0].WallClock())
	}
	if !strings.Contains(ft.requests[0], `"[null,null,500,null,1,1]"`) {
		t.Errorf("first page payload: %s", ft.requests[0])
	}

	// unbounded walk continues with cursor = last ts - 1 and the page id
	items, next, done, err = c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{})
	if err != nil || len(items) != 4 || done || next.PageID != "next-page" || next.BeforeMs != d(19) {
		t.Fatalf("unbounded: %d items done=%v next=%+v err=%v", len(items), done, next, err)
	}
	if _, _, _, err = c.ListPage(context.Background(), next, time.Time{}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ft.requests[len(ft.requests)-1], fmt.Sprintf(`"[\"next-page\",%d,500,null,1,1]"`, d(19))) {
		t.Errorf("continuation payload: %s", ft.requests[len(ft.requests)-1])
	}
	if ft.sessions != 1 {
		t.Errorf("session must be cached, read %d times", ft.sessions)
	}
}

func TestSchemaDriftFailsClosedWithPath(t *testing.T) {
	bad := listRow("AF1QipTEST1", 1700000000000, 0, nil)
	bad[2] = "not a number"
	c, _ := newClient(t, func(rpc string, calls []callIn) string {
		return wrap(t, rpc, []string{"generic"}, []any{timeline([][]any{bad}, "", 0)})
	})
	_, _, _, err := c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{})
	var se *SchemaError
	if !errors.As(err, &se) || se.Path != "[0][0][2]" {
		t.Fatalf("want SchemaError at [0][0][2], got %v", err)
	}
	noExt := listRow("AF1QipTEST1", 1700000000000, 0, nil)
	noExt[9] = nil
	c, _ = newClient(t, func(rpc string, calls []callIn) string {
		return wrap(t, rpc, []string{"generic"}, []any{timeline([][]any{noExt}, "", 0)})
	})
	if _, _, _, err = c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{}); !errors.As(err, &se) {
		t.Fatalf("missing extension object must be drift, got %v", err)
	}
}

func TestDetailsBatchesAndChecksKeys(t *testing.T) {
	c, ft := newClient(t, func(rpc string, calls []callIn) string {
		ids := make([]string, len(calls))
		ps := make([]any, len(calls))
		for i, cl := range calls {
			var k []string
			json.Unmarshal(cl.Data, &k)
			ids[i], ps[i] = cl.ID, detailsPayload(k[0], "IMG_"+k[0]+".jpg", int64(100+i))
		}
		return wrap(t, rpc, ids, ps)
	})
	c.BatchSize = 2
	d, err := c.Details(context.Background(), []string{"AF1QipTESTa", "AF1QipTESTb", "AF1QipTESTc"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ft.requests) != 2 {
		t.Errorf("3 keys with batch 2 = 2 requests, got %d", len(ft.requests))
	}
	got := d["AF1QipTESTb"]
	if got.Name != "IMG_AF1QipTESTb.jpg" || got.Size != 101 || got.CameraMake != "TestMake" || got.CameraModel != "TestModel" || got.TZOffsetMs != 3600000 || got.Description != "a caption" {
		t.Errorf("details %+v", got)
	}

	c2, _ := newClient(t, func(rpc string, calls []callIn) string {
		return wrap(t, rpc, []string{"1"}, []any{detailsPayload("AF1QipTESTother", "x.jpg", 1)})
	})
	if _, err := c2.Details(context.Background(), []string{"AF1QipTESTa"}); err == nil {
		t.Fatal("a mismatching key must be refused")
	}
}

func TestDownloadTargetsPlainEditedVideo(t *testing.T) {
	c, _ := newClient(t, func(rpc string, calls []callIn) string {
		switch rpc {
		case RPCItemInfo:
			ids := make([]string, len(calls))
			ps := make([]any, len(calls))
			for i, cl := range calls {
				var k []any
				json.Unmarshal(cl.Data, &k)
				key := k[0].(string)
				ids[i], ps[i] = cl.ID, infoPayload(key, key == "AF1QipTESTedited", false)
			}
			return wrap(t, rpc, ids, ps)
		case RPCVideoURL:
			if string(calls[0].Data) != `[["AF1QipTESTvideo"]]` {
				t.Fatalf("pLFTfd payload %s", calls[0].Data)
			}
			return wrap(t, rpc, []string{"generic"}, []any{[]any{"https://video-downloads.googleusercontent.com/ADGPM2TEST"}})
		}
		t.Fatalf("unexpected rpc %s", rpc)
		return ""
	})
	items := []Item{{Key: "AF1QipTESTplain"}, {Key: "AF1QipTESTedited"}, {Key: "AF1QipTESTvideo", IsVideo: true}}
	det := map[string]Details{
		"AF1QipTESTplain":  {Name: "a.jpg", Size: 10},
		"AF1QipTESTedited": {Name: "b.jpg", Size: 20},
		"AF1QipTESTvideo":  {Name: "c.mp4", Size: 30},
	}
	got, err := c.DownloadTargets(context.Background(), items, det)
	if err != nil {
		t.Fatal(err)
	}
	if p := got["AF1QipTESTplain"]; len(p) != 1 || p[0].IsEdited || p[0].IsOriginal || p[0].FileName != "a.jpg" || !strings.HasSuffix(p[0].URL, "=s0-d-I") {
		t.Errorf("plain %+v", p)
	}
	e := got["AF1QipTESTedited"]
	if len(e) != 2 || !e[0].IsEdited || e[0].FileName != "b.jpg" || !e[1].IsOriginal || e[1].FileName != "b_original.jpg" || !strings.Contains(e[1].URL, "lh3.google.com/pwu/") || e[1].Size != 20 {
		t.Errorf("edited %+v", e)
	}
	v := got["AF1QipTESTvideo"]
	if len(v) != 1 || !v[0].IsVideo || v[0].URL != "https://video-downloads.googleusercontent.com/ADGPM2TEST?authuser=0" {
		t.Errorf("video %+v", v)
	}
}

func TestAlbumsAndAlbumItems(t *testing.T) {
	c, _ := newClient(t, func(rpc string, calls []callIn) string {
		switch rpc {
		case RPCAlbums:
			return wrap(t, rpc, []string{"generic"}, []any{[]any{[]any{albumRow("AF1QipTESTalbum1", "Trip", true), albumRow("AF1QipTESTalbum2", "Home", false)}, "more"}})
		case RPCAlbumItems:
			rows := []any{listRow("AF1QipTESTscoped", 1700000000000, 0, nil)}
			return wrap(t, rpc, []string{"generic"}, []any{[]any{nil, rows, "page2", []any{"hdr"}}})
		}
		return ""
	})
	albums, next, err := c.Albums(context.Background(), "")
	if err != nil || next != "more" || len(albums) != 2 {
		t.Fatalf("albums %+v next=%q err=%v", albums, next, err)
	}
	if a := albums[0]; a.Title != "Trip" || !a.Shared || a.Count != 7 || a.AuthKey != "authkey" || a.CreatedMs != 1 || a.ModifiedMs != 9 {
		t.Errorf("album %+v", a)
	}
	if albums[1].Shared {
		t.Errorf("unshared album flagged shared")
	}
	items, next, err := c.AlbumItems(context.Background(), "AF1QipTESTalbum1", "")
	if err != nil || next != "page2" || len(items) != 1 || items[0].DedupKey != "dedup-AF1QipTESTscoped" {
		t.Fatalf("album items %+v next=%q err=%v", items, next, err)
	}
}

func TestAlbumItemsShapesAllowlisted(t *testing.T) {
	ok := [][]any{
		{"AF1QipTESTalbum1", nil, nil, nil},
		{"AF1QipTESTalbum1", "page2", nil, nil},
		{"AF1QipTESTalbum1", nil, nil, "ShareKeyTEST0123456789", 1},
		{"AF1QipTESTalbum1", "page2", nil, "ShareKeyTEST0123456789", 1},
	}
	bad := [][]any{
		{"AF1QipTESTalbum1"},
		{"AF1QipTESTalbum1", nil, nil, "ShareKeyTEST0123456789"},
		{"AF1QipTESTalbum1", nil, nil, "ShareKeyTEST0123456789", 2},
		{"AF1QipTESTalbum1", nil, "x", nil},
		{"AF1QipTESTalbum1", 3, nil, nil},
		{"not a key!", nil, nil, nil},
		{"AF1QipTESTalbum1", nil, nil, nil, 1},
		{"AF1QipTESTalbum1", nil, nil, "bad key!", 1},
		{"AF1QipTESTalbum1", nil, nil, 7.0, 1},
		{"AF1QipTESTalbum1", nil, nil, nil, 0},
	}
	for _, d := range ok {
		if err := checkAllowed(RPCAlbumItems, d); err != nil {
			t.Errorf("%v refused: %v", d, err)
		}
	}
	for _, d := range bad {
		if err := checkAllowed(RPCAlbumItems, d); err == nil {
			t.Errorf("%v allowed", d)
		}
	}
}

func TestBlockedStatusesStop(t *testing.T) {
	for _, st := range []int{401, 403, 429} {
		c, ft := newClient(t, func(rpc string, calls []callIn) string { return "" })
		ft.status = st
		_, _, _, err := c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{})
		var b *ErrBlocked
		if !errors.As(err, &b) || b.Status != st {
			t.Errorf("status %d: %v", st, err)
		}
	}
}

func TestPacingSpacesRequests(t *testing.T) {
	c, ft := newClient(t, func(rpc string, calls []callIn) string {
		return wrap(t, rpc, []string{"generic"}, []any{timeline(nil, "", 0)})
	})
	c.MinInterval = 80 * time.Millisecond
	start := time.Now()
	for i := 0; i < 3; i++ {
		c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{})
	}
	if d := time.Since(start); d < 160*time.Millisecond {
		t.Errorf("3 requests took %v, want >= 160ms", d)
	}
	_ = ft
}

func TestOriginalName(t *testing.T) {
	for in, want := range map[string]string{"a.jpg": "a_original.jpg", "a.b.png": "a.b_original.png", "noext": "noext_original", "": ""} {
		if got := originalName(in); got != want {
			t.Errorf("%q -> %q want %q", in, got, want)
		}
	}
}

func TestItemInfoInAlbumSendsThePagesAlbumViewPayload(t *testing.T) {
	var got string
	c, _ := newClient(t, func(rpc string, calls []callIn) string {
		got = string(calls[0].Data)
		return wrap(t, rpc, []string{"1"}, []any{infoPayload("AF1QipTESTscoped", false, false)})
	})
	in, err := c.ItemInfoInAlbum(context.Background(), "AF1QipTESTalbum1", []string{"AF1QipTESTscoped"})
	if err != nil || in["AF1QipTESTscoped"].DownloadURL == "" {
		t.Fatalf("%+v %v", in, err)
	}
	if got != `["AF1QipTESTscoped","AF1QipTESTalbum1",null,1,null,null,null,[1]]` {
		t.Errorf("payload %s", got)
	}
	if _, err := c.ItemInfoInAlbum(context.Background(), "", []string{"AF1QipTESTscoped"}); err == nil {
		t.Error("empty album key accepted")
	}
	for _, bad := range []any{[]any{"short", nil, nil, 1}, []any{"AF1QipTESTscoped", "a b", nil, 1}, []any{"AF1QipTESTscoped"}, []any{"AF1QipTESTscoped", nil, nil, 1, 2}} {
		if err := checkAllowed(RPCItemInfo, bad); err == nil {
			t.Errorf("%v allowed", bad)
		}
	}
}

func TestListSourceSelectsLibraryOrArchivedToo(t *testing.T) {
	var got string
	c, _ := newClient(t, func(rpc string, calls []callIn) string {
		got = string(calls[0].Data)
		return wrap(t, rpc, []string{"generic"}, []any{timeline(nil, "", 0)})
	})
	if _, _, _, err := c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{}); err != nil || got != "[null,null,500,null,1,1]" {
		t.Fatalf("default payload %s %v", got, err)
	}
	c.ListSource = 3
	if _, _, _, err := c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{}); err != nil || got != "[null,null,500,null,1,3]" {
		t.Fatalf("with archived %s %v", got, err)
	}
}

func TestNewDefaults(t *testing.T) {
	c := New(&fakeTransport{})
	if c.MinInterval != 500*time.Millisecond || c.BatchSize != 50 || c.PageSize != 500 || c.ListSource != 1 {
		t.Errorf("defaults changed: %+v", c)
	}
}

func TestEmptyPageWithANextPageIsNotTheEnd(t *testing.T) {
	c, _ := newClient(t, func(rpc string, calls []callIn) string {
		return wrap(t, rpc, []string{"generic"}, []any{timeline(nil, "more", 1700000000000)})
	})
	items, next, done, err := c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{})
	if err != nil || len(items) != 0 || done || next.PageID != "more" || next.BeforeMs != 1700000000000 {
		t.Fatalf("%v %v %v %+v", items, done, err, next)
	}
	c2, _ := newClient(t, func(rpc string, calls []callIn) string {
		return wrap(t, rpc, []string{"generic"}, []any{timeline(nil, "", 0)})
	})
	if _, _, done, err := c2.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{}); err != nil || !done {
		t.Fatalf("done=%v %v", done, err)
	}
}

func TestBulkInfoRPCIsNotAllowedAnymore(t *testing.T) {
	if err := checkAllowed("EWgK9e", []any{"x"}); err == nil {
		t.Error("EWgK9e must be refused")
	}
}

func TestVrseUbOnlyTheTwoPageShapes(t *testing.T) {
	k, a := "AF1QipTESTscoped", "AF1QipTESTalbum1"
	ok := []any{
		[]any{k, nil, nil, 1},
		[]any{k, a, nil, 1, nil, nil, nil, []any{1}},
	}
	for _, p := range ok {
		if err := checkAllowed(RPCItemInfo, p); err != nil {
			t.Errorf("%v: %v", p, err)
		}
	}
	bad := []any{
		[]any{k, a, nil, 1},                            // album in the short shape
		[]any{k, nil, nil, 1, nil, nil, nil, []any{1}}, // no album in the long shape
		[]any{k, a, nil, 2, nil, nil, nil, []any{1}},   // wrong flag
		[]any{k, a, nil, 1, nil, nil, nil, []any{2}},   // wrong tail
		[]any{k, a, "x", 1, nil, nil, nil, []any{1}},   // third slot used
		[]any{k, a, nil, 1, nil, 5, nil, []any{1}},     // junk in the nulls
		[]any{k, nil, "x", 1},
		[]any{k, nil, nil, 2},
	}
	for _, p := range bad {
		if err := checkAllowed(RPCItemInfo, p); err == nil {
			t.Errorf("%v allowed", p)
		}
	}
}

func TestCheckRequestGate(t *testing.T) {
	s := Session{PathPrefix: "/_/PhotosUi/", SourcePath: "/", FSID: "s", BL: "b", At: "a"}
	path, body, err := BuildRequest(s, []Call{{RPC: RPCTimeline, Data: []any{nil, nil, 500, nil, 1, 1}, ID: "generic"}}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckRequest(path, body); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{
		"other path":        "/_/PhotosUi/data/other?rpcids=lcxiM",
		"absolute url":      "https://evil.test/_/PhotosUi/data/batchexecute?rpcids=lcxiM",
		"protocol-relative": "//evil.test/_/PhotosUi/data/batchexecute?rpcids=lcxiM",
		"no leading /_/":    "/PhotosUi/data/batchexecute?rpcids=lcxiM",
	} {
		if err := CheckRequest(p, body); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := CheckRequest(path+"&x=1", strings.Replace(body, "lcxiM", "zy0IHe", 1)); err == nil {
		t.Error("a mutating rpc id passed the gate")
	}
	if err := CheckRequest(strings.Replace(path, "rpcids=lcxiM", "rpcids=fDcn4b", 1), body); err == nil {
		t.Error("rpcids not matching the calls accepted")
	}
	if err := CheckRequest(path, "f.req=garbage&"); err == nil {
		t.Error("garbage body accepted")
	}
}

type checkingTransport struct {
	*fakeTransport
	pageErr error
	checks  int
}

func (c *checkingTransport) CheckPage(context.Context) error { c.checks++; return c.pageErr }

func TestHTTP400ReadsTheSessionOnceThenStops(t *testing.T) {
	ft := &fakeTransport{t: t, status: 400, handler: func(string, []callIn) string { return "" }}
	c := New(ft)
	c.MinInterval = 0
	_, _, _, err := c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{})
	if !errors.Is(err, ErrSessionRejected) {
		t.Fatalf("got %v", err)
	}
	if ft.sessions != 2 || len(ft.requests) != 2 {
		t.Errorf("sessions=%d requests=%d: want exactly one re-read and one retry", ft.sessions, len(ft.requests))
	}
}

func TestHTTP400ThenOKRecovers(t *testing.T) {
	n := 0
	ft := &fakeTransport{t: t}
	ft.handler = func(rpc string, calls []callIn) string {
		return wrap(t, rpc, []string{"generic"}, []any{timeline([][]any{listRow("AF1QipTESTok1", 1700000000000, 0, nil)}, "", 0)})
	}
	c := New(&flakyTransport{fakeTransport: ft, failFirst: 1, n: &n})
	c.MinInterval = 0
	items, _, _, err := c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{})
	if err != nil || len(items) != 1 || ft.sessions != 2 {
		t.Fatalf("%v %v sessions=%d", items, err, ft.sessions)
	}
}

type flakyTransport struct {
	*fakeTransport
	failFirst int
	n         *int
}

func (f *flakyTransport) Post(ctx context.Context, p, b string) (int, string, error) {
	*f.n++
	if *f.n <= f.failFirst {
		return 400, "", nil
	}
	return f.fakeTransport.Post(ctx, p, b)
}

func TestUnreadableResponseIsCheckedAgainstTheTabFirst(t *testing.T) {
	for name, want := range map[string]error{
		"signed out": ErrSignedOut,
		"blocked":    &ErrBlocked{Reason: "captcha"},
	} {
		ft := &fakeTransport{t: t}
		ft.handler = func(string, []callIn) string { return "<html>not batchexecute</html>" }
		ct := &checkingTransport{fakeTransport: ft, pageErr: want}
		c := New(ct)
		c.MinInterval = 0
		_, _, _, err := c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{})
		var b *ErrBlocked
		if !errors.Is(err, ErrSignedOut) && !errors.As(err, &b) {
			t.Errorf("%s: got %v", name, err)
		}
		var se *SchemaError
		if errors.As(err, &se) {
			t.Errorf("%s: a stop page was reported as schema drift", name)
		}
	}
	// healthy page: it is a schema error (after one retry with a fresh session)
	ft := &fakeTransport{t: t}
	ft.handler = func(string, []callIn) string { return "<html>x</html>" }
	ct := &checkingTransport{fakeTransport: ft}
	c := New(ct)
	c.MinInterval = 0
	_, _, _, err := c.ListPage(context.Background(), Cursor{}, time.Time{}, time.Time{})
	var se *SchemaError
	if !errors.As(err, &se) || ft.sessions != 2 {
		t.Errorf("got %v sessions=%d", err, ft.sessions)
	}
}

func TestVrseUbShareShapeIsAllowedExactly(t *testing.T) {
	k, a, s := "AF1QipTESTscoped", "AF1QipTESTalbum1", "ShareKeyTEST0123456789"
	if err := checkAllowed(RPCItemInfo, []any{k, nil, s, nil, a, nil, nil, []any{1}}); err != nil {
		t.Fatalf("the page's share shape refused: %v", err)
	}
	if err := checkAllowed(RPCItemInfo, []any{k, nil, nil, nil, a, nil, nil, []any{1}}); err != nil {
		t.Fatalf("the page's joined-album shape refused: %v", err)
	}
	for name, p := range map[string]any{
		"no album at all": []any{k, nil, nil, nil, nil, nil, nil, []any{1}},
		"bad share key":   []any{k, nil, "a b", nil, a, nil, nil, []any{1}},
		"no album":        []any{k, nil, s, nil, nil, nil, nil, []any{1}},
		"album in slot 1": []any{k, a, s, nil, a, nil, nil, []any{1}},
		"flag in slot 3":  []any{k, nil, s, 1, a, nil, nil, []any{1}},
		"junk slot 5":     []any{k, nil, s, nil, a, 1, nil, []any{1}},
		"wrong tail":      []any{k, nil, s, nil, a, nil, nil, []any{2}},
		"short":           []any{k, nil, s, nil, a},
		"bad item key":    []any{"x", nil, s, nil, a, nil, nil, []any{1}},
		"numeric album":   []any{k, nil, s, nil, 5, nil, nil, []any{1}},
		"extra element":   []any{k, nil, s, nil, a, nil, nil, []any{1}, 1},
	} {
		if err := checkAllowed(RPCItemInfo, p); err == nil {
			t.Errorf("%s: allowed", name)
		}
	}
}

func shareInfoPayload(key, url string) []any {
	// the item block of the share view has another layout than the library's: only [0][0] and [1] are read
	return []any{[]any{key, []any{"thumb", 4000.0, 3000.0}, nil, nil, nil, nil, nil, nil, nil, nil, map[string]any{"146008172": []any{}}}, url}
}

func TestItemInfoInShareSendsThePagesShareViewPayload(t *testing.T) {
	var got string
	c, _ := newClient(t, func(rpc string, calls []callIn) string {
		got = string(calls[0].Data)
		return wrap(t, rpc, []string{"1"}, []any{shareInfoPayload("AF1QipTESTscoped", "https://lh3.googleusercontent.com/pw/AAAA=s0-d-ip")})
	})
	in, err := c.ItemInfoInShare(context.Background(), "AF1QipTESTalbum1", "ShareKeyTEST0123456789", []string{"AF1QipTESTscoped"})
	if err != nil || in["AF1QipTESTscoped"].DownloadURL != "https://lh3.googleusercontent.com/pw/AAAA=s0-d-ip" {
		t.Fatalf("%+v %v", in, err)
	}
	if got != `["AF1QipTESTscoped",null,"ShareKeyTEST0123456789",null,"AF1QipTESTalbum1",null,null,[1]]` {
		t.Errorf("payload %s", got)
	}
	if _, err := c.ItemInfoInShare(context.Background(), "", "s", []string{"AF1QipTESTscoped"}); err == nil {
		t.Error("no album accepted")
	}
	// a joined album has no share key: the page sends null in that slot
	if _, err := c.ItemInfoInShare(context.Background(), "AF1QipTESTalbum1", "", []string{"AF1QipTESTscoped"}); err != nil {
		t.Fatal(err)
	}
	if got != `["AF1QipTESTscoped",null,null,null,"AF1QipTESTalbum1",null,null,[1]]` {
		t.Errorf("joined payload %s", got)
	}
}

func TestParseShareInfoRefusesOddAnswers(t *testing.T) {
	for name, p := range map[string]any{
		"no url":       []any{[]any{"AF1QipTESTscoped"}, nil},
		"http url":     shareInfoPayload("AF1QipTESTscoped", "http://x/y"),
		"url missing":  []any{[]any{"AF1QipTESTscoped"}},
		"key not text": []any{[]any{5.0}, "https://x/y"},
	} {
		raw, _ := json.Marshal(p)
		if _, err := parseShareInfo(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
