package websource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/spraot/gphotos-cdp/internal/engine"
	"github.com/spraot/gphotos-cdp/internal/gperr"
	"github.com/spraot/gphotos-cdp/internal/gpweb"
)

// fakeTransport answers batchexecute requests with synthetic payloads (invented
// keys and names).
type fakeTransport struct {
	status        int
	rpcs          []string
	videoReq      int
	timeline      []any // payload of lcxiM
	vrseuPayloads []string
	albums        []any // rows of Z5xsfc
	refuseShare   bool  // VrseUb in the share shape answers with an error code
	refusePlain   bool  // snAcKc in the plain album shape answers with an error code
	albumPayloads []string
}

func (f *fakeTransport) Session(context.Context) (gpweb.Session, error) {
	return gpweb.Session{PathPrefix: "/_/PhotosUi/", SourcePath: "/", FSID: "sid", BL: "bl", At: "at", HL: "fr"}, nil
}

func (f *fakeTransport) Post(_ context.Context, _, body string) (int, string, error) {
	if f.status != 0 {
		return f.status, "", nil
	}
	vals, _ := url.ParseQuery(strings.TrimSuffix(body, "&"))
	var freq [][][]any
	if err := json.Unmarshal([]byte(vals.Get("f.req")), &freq); err != nil {
		return 0, "", err
	}
	var entries []any
	for _, c := range freq[0] {
		rpc, id, data := c[0].(string), c[3].(string), c[1].(string)
		f.rpcs = append(f.rpcs, rpc)
		var payload any
		switch rpc {
		case gpweb.RPCTimeline:
			payload = f.timeline
		case gpweb.RPCDetails:
			var k []string
			_ = json.Unmarshal([]byte(data), &k)
			d := make([]any, 33)
			d[0], d[1], d[2], d[3], d[4], d[5] = k[0], "cap", "IMG_"+k[0]+".jpg", 1.7e12, 3.6e6, 100.0
			d[23] = []any{"Make", "Model"}
			payload = []any{d}
		case gpweb.RPCAlbums:
			payload = []any{f.albums, nil}
		case gpweb.RPCItemInfo:
			var k []any
			_ = json.Unmarshal([]byte(data), &k)
			f.vrseuPayloads = append(f.vrseuPayloads, data)
			key := k[0].(string)
			if len(k) == 8 && k[4] != nil { // the share-link shape of a shared album
				if f.refuseShare {
					entries = append(entries, []any{"wrb.fr", rpc, nil, nil, nil, []any{5.0}, id})
					continue
				}
				u := "https://lh3.googleusercontent.com/pw/" + key + "=s0-d-ip"
				if strings.Contains(key, "ZIP") {
					u = "https://video-downloads.googleusercontent.com/" + key
				}
				inner, _ := json.Marshal([]any{[]any{key, []any{"thumb"}}, u})
				entries = append(entries, []any{"wrb.fr", rpc, string(inner), nil, nil, nil, id})
				continue
			}
			thumb := []any{"https://photos.example/" + key, 1.0, 1.0, nil, nil}
			if strings.Contains(key, "EDITED") {
				thumb[4] = []any{[]any{1.0, 1.0}}
			}
			item := make([]any, 16)
			item[0], item[1], item[13], item[15] = key, thumb, strings.Contains(key, "ARCHIVED"), map[string]any{"163238866": []any{false}}
			p := make([]any, 14)
			p[0], p[1], p[7] = item, "https://lh3.googleusercontent.com/pw/"+key+"=s0-d-I", "https://lh3.google.com/pwu/ORIG"+key
			if strings.Contains(key, "LIVE") { // a live photo: the page's download is a zip
				p[1] = "https://video-downloads.googleusercontent.com/" + key
			}
			payload = p
		case gpweb.RPCAlbumItems:
			var k []any
			_ = json.Unmarshal([]byte(data), &k)
			f.albumPayloads = append(f.albumPayloads, data)
			if len(k) == 4 && f.refusePlain {
				entries = append(entries, []any{"wrb.fr", rpc, nil, nil, nil, []any{5.0}, id})
				continue
			}
			if k[1] == nil { // first page
				payload = []any{nil, []any{listRow("AF1QipTESTscoped1", 1700000000000)}, "page2", []any{"hdr"}}
			} else {
				payload = []any{nil, []any{listRow("AF1QipTESTscoped2", 1600000000000)}, nil, []any{"hdr"}}
			}
		case gpweb.RPCVideoURL:
			f.videoReq++
			payload = []any{"https://video-downloads.googleusercontent.com/ADGPM2TEST"}
		}
		inner, _ := json.Marshal(payload)
		entries = append(entries, []any{"wrb.fr", rpc, string(inner), nil, nil, nil, id})
	}
	line, _ := json.Marshal(entries)
	return 200, ")]}'\n\n" + fmt.Sprint(len(line)) + "\n" + string(line) + "\n", nil
}

func newSource(f *fakeTransport) *Source {
	c := gpweb.New(f)
	c.MinInterval = 0
	return New(c, false)
}

func listRow(key string, ms int64) []any {
	ext := map[string]any{"15": 1.0, "163238866": []any{false}}
	return []any{key, []any{"https://photos.example/" + key, 4000.0, 3000.0, nil, nil, nil, nil, nil, []any{1.0}, []any{12345678.0}},
		float64(ms), "dedup-" + key, 3600000.0, float64(ms + 1000), nil, []any{[]any{1.0}}, 2.0, ext}
}

func TestCursorRoundTrip(t *testing.T) {
	for _, c := range []gpweb.Cursor{{}, {PageID: "a|b|c", BeforeMs: 123}, {PageID: "x", BeforeMs: -5}} {
		got, err := decodeCursor(encodeCursor(c))
		if err != nil || got != c {
			t.Errorf("%+v -> %+v, %v", c, got, err)
		}
	}
	for _, bad := range []string{"nopipe", "xx|page"} {
		if _, err := decodeCursor(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestMapErr(t *testing.T) {
	if !errors.Is(mapErr(gpweb.ErrSignedOut, false), gperr.ErrSignedOut) {
		t.Error("signed out")
	}
	if !errors.Is(mapErr(&gpweb.ErrBlocked{Status: 429}, false), gperr.ErrBlocked) {
		t.Error("blocked")
	}
	if err := mapErr(&gpweb.ErrBlocked{Reason: "captcha at x"}, false); !errors.Is(err, gperr.ErrBlocked) || !strings.Contains(err.Error(), "captcha") {
		t.Errorf("page block: %v", err)
	}
	if !errors.Is(mapErr(gpweb.ErrSessionRejected, true), gperr.ErrBlocked) {
		t.Error("a twice-rejected session must stop the run for the listing and albums")
	}
	// details, targets and video URLs: an item-level failure, not a run-level one
	for _, global := range []bool{false} {
		err := mapErr(gpweb.ErrSessionRejected, global)
		if errors.Is(err, gperr.ErrBlocked) || errors.Is(err, gperr.ErrSignedOut) || errors.Is(err, gperr.ErrSchemaDrift) || !errors.Is(err, gpweb.ErrSessionRejected) {
			t.Errorf("item-level second 400 must stay a plain error, got %v", err)
		}
	}
	schema := &gpweb.SchemaError{RPC: "x", Path: "[0]", Want: "y"}
	if !errors.Is(mapErr(schema, true), gperr.ErrSchemaDrift) {
		t.Error("global shape error must be drift")
	}
	if errors.Is(mapErr(schema, false), gperr.ErrSchemaDrift) {
		t.Error("an item-level shape error must not end the run")
	}
	if mapErr(nil, true) != nil {
		t.Error("nil")
	}
}

func TestListPageConvertsItemsAndLeavesBoundsToTheEngine(t *testing.T) {
	// 2023-11-14 22:13:20 UTC: far older than the bound below; gpweb must not drop it.
	f := &fakeTransport{timeline: []any{[]any{listRow("AF1QipTEST0001", 1700000000000)}, nil, "1700000000000"}}
	s := newSource(f)
	items, raw, next, err := s.ListPage(context.Background(), "", time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), time.Time{})
	if err != nil || next != "" || len(items) != 1 || raw != 1 {
		t.Fatalf("%+v %q %v", items, next, err)
	}
	it := items[0]
	if it.Key != "AF1QipTEST0001" || it.DedupKey != "dedup-AF1QipTEST0001" || it.CaptureMs != 1700000000000 ||
		it.TZOffsetMs != 3600000 || !it.HasTZOffset || it.Width != 4000 {
		t.Errorf("%+v", it)
	}
}

func TestListPageShapeErrorIsDrift(t *testing.T) {
	bad := listRow("AF1QipTEST0001", 1700000000000)
	bad[2] = "no"
	s := newSource(&fakeTransport{timeline: []any{[]any{bad}, nil, "1"}})
	if _, _, _, err := s.ListPage(context.Background(), "", time.Time{}, time.Time{}); !errors.Is(err, gperr.ErrSchemaDrift) {
		t.Errorf("%v", err)
	}
}

func TestBlockedStatusStopsTheRun(t *testing.T) {
	s := newSource(&fakeTransport{status: 403})
	_, _, _, err := s.ListPage(context.Background(), "", time.Time{}, time.Time{})
	if !errors.Is(err, gperr.ErrBlocked) {
		t.Errorf("%v", err)
	}
}

func TestDetailsMapping(t *testing.T) {
	s := newSource(&fakeTransport{})
	m, err := s.Details(context.Background(), []string{"AF1QipTEST0001"})
	if err != nil {
		t.Fatal(err)
	}
	d := m["AF1QipTEST0001"]
	if d.FileName != "IMG_AF1QipTEST0001.jpg" || d.Size != 100 || d.Caption != "cap" || d.Camera != "Make Model" {
		t.Errorf("%+v", d)
	}
}

func TestDownloadTargetsPlainEditedVideo(t *testing.T) {
	f := &fakeTransport{}
	s := newSource(f)
	items := []engine.Item{
		{Key: "AF1QipTESTplain", FileName: "a.jpg"},
		{Key: "AF1QipTESTEDITED", FileName: "b.jpg"},
		{Key: "AF1QipTESTvideo", FileName: "c.mp4", IsVideo: true},
	}
	got, err := s.DownloadTargets(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	if f.videoReq != 0 {
		t.Error("the video URL must be asked for lazily")
	}
	if p := got["AF1QipTESTplain"]; len(p) != 1 || p[0].IsEdited || p[0].IsOriginal || p[0].FileName != "a.jpg" || !strings.HasSuffix(p[0].URL, "=s0-d-I") {
		t.Errorf("plain %+v", p)
	}
	e := got["AF1QipTESTEDITED"]
	if len(e) != 2 || !e[0].IsEdited || e[0].FileName != "b.jpg" || !e[1].IsOriginal || e[1].FileName != "b.jpg" ||
		!strings.HasPrefix(e[1].URL, "https://lh3.google.com/pwu/") {
		t.Errorf("edited %+v", e)
	}
	v := got["AF1QipTESTvideo"]
	if len(v) != 1 || !v[0].IsVideo || v[0].URL != "" || v[0].Resolve == nil || v[0].FileName != "c.mp4" {
		t.Fatalf("video %+v", v)
	}
	u, err := v[0].Resolve(context.Background())
	if err != nil || u != "https://video-downloads.googleusercontent.com/ADGPM2TEST?authuser=0" || f.videoReq != 1 {
		t.Errorf("%q %v", u, err)
	}
	for _, r := range f.rpcs {
		if r != gpweb.RPCItemInfo && r != gpweb.RPCVideoURL {
			t.Errorf("unexpected rpc %s", r)
		}
	}
}

func TestArchivedFlagReachesEveryTarget(t *testing.T) {
	f := &fakeTransport{}
	s := newSource(f)
	items := []engine.Item{
		{Key: "AF1QipTESTARCHIVEDedited", FileName: "a.jpg"},
		{Key: "AF1QipTESTplain", FileName: "b.jpg"},
		{Key: "AF1QipTESTARCHIVEDvideo", FileName: "c.mp4", IsVideo: true},
	}
	got, err := s.DownloadTargets(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	for _, tg := range got["AF1QipTESTARCHIVEDvideo"] {
		if !tg.Archived {
			t.Error("archived video not flagged")
		}
	}
	for _, tg := range got["AF1QipTESTplain"] {
		if tg.Archived {
			t.Error("plain item flagged")
		}
	}
	if len(got["AF1QipTESTARCHIVEDedited"]) != 1 || !got["AF1QipTESTARCHIVEDedited"][0].Archived {
		t.Errorf("%+v", got["AF1QipTESTARCHIVEDedited"])
	}
}

func TestAlbumOnlyVideoSkipsVrseUb(t *testing.T) {
	f := &fakeTransport{}
	s := newSource(f)
	got, err := s.DownloadTargets(context.Background(), []engine.Item{{Key: "AF1QipTESTscopedvid", FileName: "v.mp4", IsVideo: true, Album: "AF1QipTESTalbum1"}})
	if err != nil || len(got["AF1QipTESTscopedvid"]) != 1 || got["AF1QipTESTscopedvid"][0].Resolve == nil {
		t.Fatalf("%+v %v", got, err)
	}
	if len(f.rpcs) != 0 {
		t.Errorf("rpcs %v", f.rpcs)
	}
}

func TestSecondHTTP400IsAnItemFailureForDetailsAndRunLevelForTheListing(t *testing.T) {
	s := newSource(&fakeTransport{status: 400})
	_, err := s.Details(context.Background(), []string{"AF1QipTEST0001"})
	if err == nil || errors.Is(err, gperr.ErrBlocked) || errors.Is(err, gperr.ErrSchemaDrift) {
		t.Errorf("details: want a plain item error, got %v", err)
	}
	_, err = s.DownloadTargets(context.Background(), []engine.Item{{Key: "AF1QipTEST0001"}})
	if err == nil || errors.Is(err, gperr.ErrBlocked) || errors.Is(err, gperr.ErrSchemaDrift) {
		t.Errorf("targets: want a plain item error, got %v", err)
	}
	if _, _, _, err = s.ListPage(context.Background(), "", time.Time{}, time.Time{}); !errors.Is(err, gperr.ErrBlocked) {
		t.Errorf("listing: want ErrBlocked, got %v", err)
	}
	if _, err = s.Albums(context.Background()); !errors.Is(err, gperr.ErrBlocked) {
		t.Errorf("albums: want ErrBlocked, got %v", err)
	}
}

func shareAlbumRow(key, shareKey string) []any {
	blk := []any{nil, "T", []any{1.0}, 3.0, true, shareKey}
	return []any{key, []any{"cover"}, nil, nil, nil, nil, []any{[]any{1.0}}, nil, map[string]any{"72930366": blk}}
}

func TestAlbumOnlyPhotoIsResolvedWithTheShareLinkShape(t *testing.T) {
	f := &fakeTransport{albums: []any{shareAlbumRow("AF1QipTESTalbum1", "ShareKeyTEST0123456789")}}
	s := newSource(f)
	items := []engine.Item{
		{Key: "AF1QipTESTplain01", FileName: "a.jpg", Album: "AF1QipTESTalbum1"},
		{Key: "AF1QipTESTheic001", FileName: "b.HEIC", Album: "AF1QipTESTalbum1"},
		{Key: "AF1QipTESTZIPlive", FileName: "c.HEIC", Album: "AF1QipTESTalbum1"},
	}
	got, err := s.DownloadTargets(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	plain, heic, zipped := got["AF1QipTESTplain01"][0], got["AF1QipTESTheic001"][0], got["AF1QipTESTZIPlive"][0]
	if plain.URL != "https://lh3.googleusercontent.com/pw/AF1QipTESTplain01=s0-d-ip?authuser=0" || plain.Loose || plain.IsArchive || !plain.NoSize {
		t.Errorf("plain jpeg: %+v", plain)
	}
	if !heic.Loose || heic.IsArchive || !strings.HasSuffix(heic.URL, "authuser=0") {
		t.Errorf("converted original: %+v", heic)
	}
	if !zipped.IsArchive || !strings.HasPrefix(zipped.URL, "https://video-downloads.googleusercontent.com/") || !strings.HasSuffix(zipped.URL, "?authuser=0") {
		t.Errorf("motion photo: %+v", zipped)
	}
	for _, p := range f.vrseuPayloads {
		if !strings.Contains(p, `null,"ShareKeyTEST0123456789",null,"AF1QipTESTalbum1",null,null,[1]]`) {
			t.Errorf("not the share shape: %s", p)
		}
	}
	// the album list is read once for any number of lookups
	if _, err := s.DownloadTargets(context.Background(), items[:1]); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range f.rpcs {
		if r == gpweb.RPCAlbums {
			n++
		}
	}
	if n != 1 {
		t.Errorf("album list read %d times", n)
	}
}

func TestJoinedAlbumPhotoIsAskedForWithoutAShareKey(t *testing.T) {
	f := &fakeTransport{albums: []any{shareAlbumRow("AF1QipTESTother01", "ShareKeyTEST0123456789")}}
	got, err := newSource(f).DownloadTargets(context.Background(), []engine.Item{{Key: "AF1QipTESTplain01", FileName: "a.jpg", Album: "AF1QipTESTalbum1"}})
	if err != nil || len(got["AF1QipTESTplain01"]) != 1 || !strings.HasSuffix(got["AF1QipTESTplain01"][0].URL, "authuser=0") {
		t.Fatalf("%+v %v", got, err)
	}
	if len(f.vrseuPayloads) != 1 || f.vrseuPayloads[0] != `["AF1QipTESTplain01",null,null,null,"AF1QipTESTalbum1",null,null,[1]]` {
		t.Errorf("payloads %v", f.vrseuPayloads)
	}
}

func TestAlbumOnlyPhotoRefusedIsUnfetchable(t *testing.T) {
	var err error
	refused := newSource(&fakeTransport{albums: []any{shareAlbumRow("AF1QipTESTalbum1", "ShareKeyTEST0123456789")}, refuseShare: true})
	_, err = refused.DownloadTargets(context.Background(), []engine.Item{{Key: "AF1QipTESTplain01", FileName: "a.jpg", Album: "AF1QipTESTalbum1"}})
	if !errors.Is(err, engine.ErrAlbumPhotoUnfetchable) {
		t.Errorf("refused lookup: %v", err)
	}
	// a blocked or signed-out session is not "unfetchable": it stops the run
	blocked := newSource(&fakeTransport{status: 429})
	_, err = blocked.DownloadTargets(context.Background(), []engine.Item{{Key: "AF1QipTESTplain01", FileName: "a.jpg", Album: "AF1QipTESTalbum1"}})
	if !errors.Is(err, gperr.ErrBlocked) || errors.Is(err, engine.ErrAlbumPhotoUnfetchable) {
		t.Errorf("429: %v", err)
	}
}

func TestShareTargetHelpers(t *testing.T) {
	if got := withAuthUser("https://lh3.googleusercontent.com/pw/x=s0-d-ip"); got != "https://lh3.googleusercontent.com/pw/x=s0-d-ip?authuser=0" {
		t.Errorf("%s", got)
	}
	if got := withAuthUser("https://h/p?authuser=1"); got != "https://h/p?authuser=1" {
		t.Errorf("%s", got)
	}
	for in, want := range map[string]string{"a.JPG": ".JPG", "noext": "", "a.b.heic": ".heic"} {
		if got := fileExt(in); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}

func TestLibraryHEICAndLivePhotosAreMarkedLikeThePageServesThem(t *testing.T) {
	s := newSource(&fakeTransport{})
	items := []engine.Item{
		{Key: "AF1QipTESTsamsung", FileName: "20240101_120000.heic"},
		{Key: "AF1QipTESTplainjpg", FileName: "20240101_120001.jpg"},
		{Key: "AF1QipTESTpng", FileName: "shot.png"},
		{Key: "AF1QipTESTLIVEplain", FileName: "IMG_0001.HEIC"},
		{Key: "AF1QipTESTLIVEEDITED", FileName: "IMG_0002.HEIC"},
		{Key: "AF1QipTESTEDITEDheic", FileName: "IMG_0003.HEIC"},
	}
	got, err := s.DownloadTargets(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	if g := got["AF1QipTESTsamsung"]; len(g) != 1 || !g[0].Loose || g[0].IsArchive {
		t.Errorf("heic: %+v", g)
	}
	for _, k := range []string{"AF1QipTESTplainjpg", "AF1QipTESTpng"} {
		if g := got[k]; len(g) != 1 || g[0].Loose || g[0].IsArchive {
			t.Errorf("%s must stay strict: %+v", k, g)
		}
	}
	if g := got["AF1QipTESTLIVEplain"]; len(g) != 1 || !g[0].IsArchive || g[0].Loose || strings.Contains(g[0].URL, "authuser") {
		t.Errorf("live photo: %+v", g)
	}
	if g := got["AF1QipTESTLIVEEDITED"]; len(g) != 2 || !g[0].IsArchive || !g[0].IsEdited || g[1].IsArchive || !g[1].IsOriginal {
		t.Errorf("edited live photo: %+v", g)
	}
	// the original of an edited item is not a conversion that was observed: strict
	if g := got["AF1QipTESTEDITEDheic"]; len(g) != 2 || !g[0].Loose || g[1].Loose || !g[1].IsOriginal {
		t.Errorf("edited heic: %+v", g)
	}
}

func TestAlbumRefusedInThePlainShapeIsListedThroughItsShareLink(t *testing.T) {
	f := &fakeTransport{albums: []any{shareAlbumRow("AF1QipTESTalbum1", "ShareKeyTEST0123456789")}, refusePlain: true}
	s := newSource(f)
	items, next, err := s.AlbumItems(context.Background(), "AF1QipTESTalbum1", "")
	if err != nil || len(items) != 1 || next != "page2" {
		t.Fatalf("page 1: %+v %q %v", items, next, err)
	}
	items, next, err = s.AlbumItems(context.Background(), "AF1QipTESTalbum1", next)
	if err != nil || len(items) != 1 || next != "" {
		t.Fatalf("page 2: %+v %q %v", items, next, err)
	}
	want := []string{
		`["AF1QipTESTalbum1",null,null,null]`,
		`["AF1QipTESTalbum1",null,null,"ShareKeyTEST0123456789",1]`,
		`["AF1QipTESTalbum1","page2",null,"ShareKeyTEST0123456789",1]`,
	}
	if strings.Join(f.albumPayloads, " ") != strings.Join(want, " ") {
		t.Errorf("payloads %v", f.albumPayloads)
	}
	// an album without a share key keeps the server's refusal
	f2 := &fakeTransport{albums: []any{shareAlbumRow("AF1QipTESTother01", "ShareKeyTEST0123456789")}, refusePlain: true}
	s2 := newSource(f2)
	for range 2 { // and the share shape is not remembered for it
		var rpcErr *gpweb.ErrRPC
		if _, _, err := s2.AlbumItems(context.Background(), "AF1QipTESTalbum1", ""); !errors.As(err, &rpcErr) {
			t.Errorf("refusal hidden: %v", err)
		}
	}
	if len(f2.albumPayloads) != 2 || strings.Contains(strings.Join(f2.albumPayloads, " "), "ShareKey") {
		t.Errorf("payloads %v", f2.albumPayloads)
	}
}
