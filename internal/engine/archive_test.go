package engine

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func buildZip(t *testing.T, entries map[string]string, order ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if len(order) == 0 {
		for n := range entries {
			order = append(order, n)
		}
	}
	for _, n := range order {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(entries[n])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeZip(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "guid")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExtractArchiveWritesTheFilesWithTheItemsMTime(t *testing.T) {
	zp := writeZip(t, buildZip(t, map[string]string{"IMG_0981.jpg": "still", "IMG_0981.mov": "movie"}))
	dir := t.TempDir()
	mtime := time.Date(2026, 4, 5, 16, 6, 51, 0, time.UTC)
	names, err := extractArchive(zp, dir, mtime)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != "IMG_0981.jpg,IMG_0981.mov" {
		t.Fatalf("names %v", names)
	}
	for n, want := range map[string]string{"IMG_0981.jpg": "still", "IMG_0981.mov": "movie"} {
		if got := readFile(t, filepath.Join(dir, n)); got != want {
			t.Errorf("%s: %q", n, got)
		}
		st, _ := os.Stat(filepath.Join(dir, n))
		if !st.ModTime().Equal(mtime) {
			t.Errorf("%s mtime %v", n, st.ModTime())
		}
	}
}

func TestExtractArchiveRefusesBadZips(t *testing.T) {
	many := map[string]string{}
	for i := 0; i < maxArchiveEntries+1; i++ {
		many[string(rune('a'+i))+".jpg"] = "x"
	}
	for name, data := range map[string][]byte{
		"not a zip":     []byte("plain bytes"),
		"empty zip":     buildZip(t, nil),
		"empty entry":   buildZip(t, map[string]string{"a.jpg": ""}),
		"two same name": buildZip(t, map[string]string{"x/a.jpg": "1", "y/a.jpg": "2"}),
		"too many":      buildZip(t, many),
		"dots":          buildZip(t, map[string]string{"..": "x"}),
	} {
		dir := t.TempDir()
		if _, err := extractArchive(writeZip(t, data), dir, time.Now()); !errors.Is(err, errBadArchive) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestExtractArchiveCannotLeaveTheDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "stage")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	zp := writeZip(t, buildZip(t, map[string]string{"../../evil.jpg": "x", "/abs/evil2.mov": "y", `..\win.jpg`: "z"}))
	names, err := extractArchive(zp, dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != "evil.jpg,evil2.mov,win.jpg" {
		t.Errorf("names %v", names)
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 {
		t.Errorf("something was written outside the stage dir: %v", entries)
	}
}

func TestMotionPhotoZipOfAnAlbumOnlyPhotoIsExtractedAndPublished(t *testing.T) {
	dldir := t.TempDir()
	it := day("ALBUMSCOPED0009", 5)
	it.DedupKey = "DEDUP-NOT-IN-LIBRARY"
	src := newSource()
	src.albumItems = map[string][]Item{"ALBUMKEY1234": {it}}
	zipURL := "https://video-downloads.googleusercontent.com/ZIPZIPZIP"
	src.targets = func(it Item) []Target {
		return []Target{{URL: zipURL, FileName: "IMG_0981.HEIC", IsArchive: true}}
	}
	dl := newDL(t, dldir)
	dl.suggested[zipURL] = "Photos.zip"
	dl.content = map[string][]byte{zipURL: buildZip(t, map[string]string{"IMG_0981.jpg": "still", "IMG_0981.mov": "movie"})}
	cfg := quietCfg(dldir, src, dl)
	cfg.Album = "ALBUMKEY1234"
	sum, err := Run(context.Background(), cfg)
	if err != nil || sum.Downloaded != 1 || sum.Failed != 0 || sum.AlbumOnly != 1 {
		t.Fatalf("%+v %v", sum, err)
	}
	for n, want := range map[string]string{"IMG_0981.jpg": "still", "IMG_0981.mov": "movie"} {
		p := filepath.Join(dldir, "ALBUMSCOPED0009", n)
		if got := readFile(t, p); got != want {
			t.Errorf("%s: %q", n, got)
		}
		st, _ := os.Stat(p)
		if !st.ModTime().Equal(it.MTime()) {
			t.Errorf("%s mtime %v, want the capture instant %v", n, st.ModTime(), it.MTime())
		}
	}
	if exists(filepath.Join(dldir, "ALBUMSCOPED0009", "Photos.zip")) {
		t.Error("the zip itself must not be kept")
	}
	if left := dl.tmpLeft(t); len(left) != 0 {
		t.Errorf("tmp not clean: %v", left)
	}
	req := dl.requests[0]
	if req.ExpectName != "Photos.zip" || req.ExpectSize != 0 || req.AnyExt {
		t.Errorf("archive request %+v", req)
	}
	if !strings.Contains(readFile(t, filepath.Join(dldir, ".meta", "ALBUMSCOPED0009.json")), "IMG_0981.mov") {
		t.Error("the sidecar must list the extracted files")
	}
}

func TestBadZipFailsTheItemAndLeavesNothing(t *testing.T) {
	dldir := t.TempDir()
	it := day("ALBUMSCOPED0009", 5)
	it.DedupKey = "DEDUP-NOT-IN-LIBRARY"
	src := newSource()
	src.albumItems = map[string][]Item{"ALBUMKEY1234": {it}}
	zipURL := "https://video-downloads.googleusercontent.com/ZIPZIPZIP"
	src.targets = func(Item) []Target { return []Target{{URL: zipURL, FileName: "a.HEIC", IsArchive: true}} }
	dl := newDL(t, dldir)
	dl.suggested[zipURL] = "Photos.zip"
	dl.content = map[string][]byte{zipURL: []byte("this is not a zip")}
	cfg := quietCfg(dldir, src, dl)
	cfg.Album = "ALBUMKEY1234"
	sum, err := Run(context.Background(), cfg)
	if err != nil || sum.Failed != 1 || sum.Downloaded != 0 {
		t.Fatalf("%+v %v", sum, err)
	}
	if exists(filepath.Join(dldir, "ALBUMSCOPED0009")) || len(dl.tmpLeft(t)) != 0 {
		t.Error("files left behind")
	}
}

func TestLooseTargetsSkipTheSizeAndExtensionChecks(t *testing.T) {
	dldir := t.TempDir()
	it := day("ALBUMSCOPED0009", 5)
	it.DedupKey = "DEDUP-NOT-IN-LIBRARY"
	src := newSource()
	src.albumItems = map[string][]Item{"ALBUMKEY1234": {it}}
	u := "https://lh3.googleusercontent.com/pw/AAAA=s0-d-ip?authuser=0"
	src.targets = func(Item) []Target { return []Target{{URL: u, FileName: "IMG_1.HEIC", Loose: true}} }
	dl := newDL(t, dldir)
	dl.suggested[u] = "IMG_1.jpg"
	cfg := quietCfg(dldir, src, dl)
	cfg.Album = "ALBUMKEY1234"
	if sum, err := Run(context.Background(), cfg); err != nil || sum.Downloaded != 1 {
		t.Fatalf("%+v %v", sum, err)
	}
	if r := dl.requests[0]; !r.AnyExt || r.ExpectSize != 0 {
		t.Errorf("request %+v", r)
	}
	if !exists(filepath.Join(dldir, "ALBUMSCOPED0009", "IMG_1.jpg")) {
		t.Error("the announced name must be kept")
	}
}

func TestHasStem(t *testing.T) {
	for _, c := range []struct {
		names    []string
		expected string
		want     bool
	}{
		{[]string{"IMG_0001.jpg", "IMG_0001.mov"}, "IMG_0001.HEIC", true},
		{[]string{"IMG_0001.mov"}, "IMG_0001.HEIC", true},
		{[]string{"IMG_9999.jpg", "IMG_9999.mov"}, "IMG_0001.HEIC", false},
		{[]string{"IMG_0001 (1).jpg"}, "IMG_0001.HEIC", false},
		{[]string{"a_b.jpg"}, "a\u00e9b.HEIC", true}, // Chrome replaced a character by '_'
		{nil, "IMG_0001.HEIC", false},
	} {
		if got := hasStem(c.names, c.expected); got != c.want {
			t.Errorf("%v vs %q: %v", c.names, c.expected, got)
		}
	}
}

func libraryZipRun(t *testing.T, fileName string, zipEntries map[string]string, targets func(Item) []Target) (Summary, *fakeDL, string) {
	t.Helper()
	dldir := t.TempDir()
	k := ids(1)
	src := newSource(day(k[0], 1))
	zipURL := "https://video-downloads.googleusercontent.com/ZIPZIPZIP"
	src.targets = targets
	if src.targets == nil {
		src.targets = func(Item) []Target { return []Target{{URL: zipURL, FileName: fileName, IsArchive: true}} }
	}
	dl := newDL(t, dldir)
	dl.suggested[zipURL] = "Photos.zip"
	dl.content = map[string][]byte{zipURL: buildZip(t, zipEntries)}
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil {
		t.Fatal(err)
	}
	return sum, dl, filepath.Join(dldir, k[0])
}

func TestLibraryLivePhotoZipIsExtractedLikeAnAlbumOne(t *testing.T) {
	sum, dl, dir := libraryZipRun(t, "IMG_0001.HEIC", map[string]string{"IMG_0001.jpg": "still", "IMG_0001.mov": "movie"}, nil)
	if sum.Downloaded != 1 || sum.Failed != 0 {
		t.Fatalf("%+v", sum)
	}
	if readFile(t, filepath.Join(dir, "IMG_0001.jpg")) != "still" || readFile(t, filepath.Join(dir, "IMG_0001.mov")) != "movie" {
		t.Error("zip entries not published")
	}
	if left := dl.tmpLeft(t); len(left) != 0 {
		t.Errorf("tmp not clean: %v", left)
	}
}

// A Samsung motion photo: the zip URL serves the photo alone (the video is inside it).
func TestMotionPhotoServedAsThePhotoAloneIsSavedAsIs(t *testing.T) {
	dldir := t.TempDir()
	k := ids(1)
	src := newSource(day(k[0], 1))
	zipURL := "https://video-downloads.googleusercontent.com/ZIPZIPZIP"
	src.targets = func(Item) []Target { return []Target{{URL: zipURL, FileName: "20240101_120000.jpg", IsArchive: true}} }
	dl := newDL(t, dldir)
	dl.suggested[zipURL] = "20240101_120000.jpg"
	dl.content = map[string][]byte{zipURL: []byte("jpeg with a video inside")}
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil || sum.Downloaded != 1 || sum.Failed != 0 {
		t.Fatalf("%+v %v", sum, err)
	}
	if r := dl.requests[0]; r.ExpectName != "Photos.zip" || r.AltName != "20240101_120000.jpg" || r.AltAnyExt || r.ExpectSize != 0 {
		t.Errorf("request %+v", r)
	}
	p := filepath.Join(dldir, k[0], "20240101_120000.jpg")
	if readFile(t, p) != "jpeg with a video inside" {
		t.Error("photo not published as is")
	}
	if st, err := os.Stat(p); err != nil || !st.ModTime().Equal(day(k[0], 1).MTime()) {
		t.Errorf("mtime: %v %v", st, err)
	}
	if left := dl.tmpLeft(t); len(left) != 0 {
		t.Errorf("tmp not clean: %v", left)
	}
}

func TestZipOfAnotherNameFailsTheItem(t *testing.T) {
	sum, _, dir := libraryZipRun(t, "IMG_0001.HEIC", map[string]string{"IMG_7777.jpg": "x", "IMG_7777.mov": "y"}, nil)
	if sum.Failed != 1 || sum.Downloaded != 0 || exists(dir) {
		t.Errorf("%+v", sum)
	}
}

func TestEditedLivePhotoIsAPermanentFailureNotAStreak(t *testing.T) {
	dldir := t.TempDir()
	k := ids(8)
	var items []Item
	for i := range k {
		items = append(items, day(k[i], 8-i))
	}
	src := newSource(items...)
	zipURL := "https://video-downloads.googleusercontent.com/ZIPZIPZIP"
	src.targets = func(it Item) []Target {
		return []Target{
			{URL: zipURL, FileName: "IMG_1.HEIC", IsArchive: true, IsEdited: true},
			{URL: dlURL(it.Key), FileName: "IMG_1.HEIC", IsOriginal: true},
		}
	}
	dl := newDL(t, dldir)
	dl.suggested[zipURL] = "Photos.zip"
	dl.content = map[string][]byte{zipURL: buildZip(t, map[string]string{"IMG_1.jpg": "x"})}
	cfg := quietCfg(dldir, src, dl)
	cfg.MaxFailures = 2
	sum, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("the streak cap must not stop the run: %v", err)
	}
	if sum.Failed != 8 || sum.Downloaded != 0 {
		t.Errorf("%+v", sum)
	}
	if left := dl.tmpLeft(t); len(left) != 0 {
		t.Errorf("tmp not clean: %v", left)
	}
}

func TestLooseLibraryItemKeepsTheAnnouncedJpegName(t *testing.T) {
	dldir := t.TempDir()
	k := ids(1)
	src := newSource(day(k[0], 1))
	u := dlURL(k[0])
	src.targets = func(Item) []Target { return []Target{{URL: u, FileName: "20240101_120000.heic", Loose: true}} }
	dl := newDL(t, dldir)
	dl.suggested[u] = "20240101_120000.jpg"
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil || sum.Downloaded != 1 || sum.Failed != 0 {
		t.Fatalf("%+v %v", sum, err)
	}
	if r := dl.requests[0]; !r.AnyExt || r.ExpectSize != 0 {
		t.Errorf("request %+v", r)
	}
	if !exists(filepath.Join(dldir, k[0], "20240101_120000.jpg")) {
		t.Error("announced name not kept")
	}
}

// Google serves some photos in another format than their name (a png for a .jpg), and
// Chrome calls a file "download" when it cannot keep the name the server gives.
func TestPlainPhotoConvertedOrUnnamed(t *testing.T) {
	dldir := t.TempDir()
	k := ids(2)
	src := newSource(day(k[0], 1), day(k[1], 2))
	src.details[k[0]] = Details{FileName: "0b1c2d3e.jpg", Size: 10}
	src.details[k[1]] = Details{FileName: "Capture d\u2019\u00e9cran 2024-01-01 \u00e0 12.00.00.png", Size: 20}
	dl := newDL(t, dldir)
	dl.suggested[dlURL(k[0])] = "0b1c2d3e.png"
	dl.suggested[dlURL(k[1])] = "download"
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil || sum.Downloaded != 2 || sum.Failed != 0 {
		t.Fatalf("%+v %v", sum, err)
	}
	for _, r := range dl.requests {
		if !r.AnyExt || !r.AllowUnnamed || r.ExpectSize == 0 {
			t.Errorf("request %+v", r)
		}
	}
	if !exists(filepath.Join(dldir, k[0], "0b1c2d3e.png")) {
		t.Error("the announced format's name is not kept")
	}
	if !exists(filepath.Join(dldir, k[1], "Capture d\u2019\u00e9cran 2024-01-01 \u00e0 12.00.00.png")) {
		t.Error("an unnamed download is not saved under the expected name")
	}
}

func TestNoSizeTargetKeepsTheExactNameButNotTheSize(t *testing.T) {
	dldir := t.TempDir()
	k := ids(1)
	it := day(k[0], 1)
	it.Size = 123456 // the details' size, which the served file does not have
	src := newSource(it)
	u := dlURL(k[0])
	src.targets = func(Item) []Target { return []Target{{URL: u, FileName: "a.jpg", NoSize: true}} }
	dl := newDL(t, dldir)
	dl.suggested[u] = "a.jpg"
	sum, err := Run(context.Background(), quietCfg(dldir, src, dl))
	if err != nil || sum.Downloaded != 1 {
		t.Fatalf("%+v %v", sum, err)
	}
	if r := dl.requests[0]; r.ExpectSize != 0 || r.ExpectName != "a.jpg" || r.AllowUnnamed || !r.NeedTotal {
		t.Errorf("request %+v", r)
	}
}
