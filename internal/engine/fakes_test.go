package engine

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/spraot/gphotos-cdp/internal/dlmgr"
)

// item builds a synthetic item captured at t (UTC) with a +offset zone.
func item(key string, t time.Time, offset time.Duration) Item {
	return Item{
		Key:         key,
		DedupKey:    "DEDUP-" + key,
		CaptureMs:   t.UnixMilli(),
		TZOffsetMs:  offset.Milliseconds(),
		HasTZOffset: true,
		UploadMs:    t.Add(time.Hour).UnixMilli(),
		Width:       4000, Height: 3000,
	}
}

// day builds an item captured at noon UTC on 2026-03-d, zone UTC.
func day(key string, d int) Item {
	return item(key, time.Date(2026, 3, d, 12, 0, 0, 0, time.UTC), 0)
}

func ids(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "AF1QipTEST" + strconv.Itoa(1000+i)
	}
	return out
}

type fakeSource struct {
	mu       sync.Mutex
	items    []Item // newest first
	pageSize int
	details  map[string]Details
	targets  func(Item) []Target
	// calls
	detailsKeys [][]string
	targetCalls [][]string

	listErr    error
	detailsErr error
	targetsErr func(Item) error
	pageCalls  int

	albums     []Album
	albumItems map[string][]Item
}

func newSource(items ...Item) *fakeSource {
	return &fakeSource{items: items, pageSize: 2, details: map[string]Details{}}
}

func (s *fakeSource) page(all []Item, cursor string) ([]Item, string) {
	idx := 0
	if cursor != "" {
		idx, _ = strconv.Atoi(cursor)
	}
	end := min(idx+s.pageSize, len(all))
	next := ""
	if end < len(all) {
		next = strconv.Itoa(end)
	}
	return all[idx:end], next
}

func (s *fakeSource) ListPage(ctx context.Context, cursor string, from, to time.Time) ([]Item, int, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pageCalls++
	if s.listErr != nil {
		return nil, 0, "", s.listErr
	}
	items, next := s.page(s.items, cursor)
	return items, len(items), next, nil
}

func (s *fakeSource) Details(ctx context.Context, keys []string) (map[string]Details, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.detailsKeys = append(s.detailsKeys, append([]string(nil), keys...))
	if s.detailsErr != nil {
		return nil, s.detailsErr
	}
	out := map[string]Details{}
	for _, k := range keys {
		d, ok := s.details[k]
		if !ok {
			d = Details{FileName: k + ".jpg"}
		}
		out[k] = d
	}
	return out, nil
}

func (s *fakeSource) DownloadTargets(ctx context.Context, items []Item) (map[string][]Target, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]Target{}
	var keys []string
	for _, it := range items {
		keys = append(keys, it.Key)
		if s.targetsErr != nil {
			if err := s.targetsErr(it); err != nil {
				return nil, err
			}
		}
		if s.targets != nil {
			out[it.Key] = s.targets(it)
		} else {
			out[it.Key] = []Target{{URL: dlURL(it.Key), FileName: it.FileName}}
		}
	}
	s.targetCalls = append(s.targetCalls, keys)
	return out, nil
}

// dlURL is the test download URL of an item (an allowed Google host).
func dlURL(key string) string { return "https://lh3.googleusercontent.com/pw/" + key }

func (s *fakeSource) Albums(ctx context.Context) ([]Album, error) { return s.albums, nil }

func (s *fakeSource) AlbumItems(ctx context.Context, key, cursor string) ([]Item, string, error) {
	items, next := s.page(s.albumItems[key], cursor)
	return items, next, nil
}

// fakeDL writes completed "downloads" into the tmp dir like Chrome would.
type fakeDL struct {
	dir string

	mu        sync.Mutex
	n         int
	suggested map[string]string // url -> suggested file name
	errs      map[string]error  // url -> failure
	content   map[string][]byte // url -> bytes (default: "bytes of <url>")
	fetched   []string
	requests  []dlmgr.Request
	hook      func(ctx context.Context, url string) error // runs before the download completes

	cur, max atomic.Int32
}

func newDL(t *testing.T, dldir string) *fakeDL {
	t.Helper()
	dir := filepath.Join(dldir, "tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &fakeDL{dir: dir, suggested: map[string]string{}, errs: map[string]error{}}
}

func (d *fakeDL) Fetch(ctx context.Context, req dlmgr.Request) (dlmgr.Result, error) {
	url := req.URL
	n := d.cur.Add(1)
	defer d.cur.Add(-1)
	for {
		old := d.max.Load()
		if n <= old || d.max.CompareAndSwap(old, n) {
			break
		}
	}
	d.mu.Lock()
	d.n++
	guid := "guid-" + strconv.Itoa(d.n)
	d.fetched = append(d.fetched, url)
	d.requests = append(d.requests, req)
	err := d.errs[url]
	name := d.suggested[url]
	hook := d.hook
	d.mu.Unlock()
	if hook != nil {
		if herr := hook(ctx, url); herr != nil {
			return dlmgr.Result{}, herr
		}
	}
	if err != nil {
		return dlmgr.Result{}, err
	}
	path := filepath.Join(d.dir, guid)
	data := "bytes of " + url
	d.mu.Lock()
	if c, ok := d.content[url]; ok {
		data = string(c)
	}
	d.mu.Unlock()
	if werr := os.WriteFile(path, []byte(data), 0o600); werr != nil {
		return dlmgr.Result{}, werr
	}
	return dlmgr.Result{GUID: guid, SuggestedFilename: name, Path: path, Bytes: int64(len(data))}, nil
}

func (d *fakeDL) Discard(r dlmgr.Result) { _ = os.Remove(r.Path) }

func (d *fakeDL) tmpLeft(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func quietCfg(dldir string, src Source, dl Downloader) Config {
	return Config{
		DownloadDir: dldir,
		Source:      src,
		Downloader:  dl,
		Limit:       -1,
		Workers:     1,
		MaxFailures: 5,
		Sidecars:    true,
		Logger:      zerolog.Nop(),
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func placeholder(t *testing.T, dldir, id, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dldir, id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dldir, id, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func failedLines(t *testing.T, dldir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dldir, ".failed"))
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}
