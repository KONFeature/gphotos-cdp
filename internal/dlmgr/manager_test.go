package dlmgr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto/browser"
)

// fakeChrome stands in for the browser: it receives triggers, and the test
// scripts the events Chrome would send.
type fakeChrome struct {
	t   *testing.T
	dir string
	m   *Manager

	mu        sync.Mutex
	triggered []string
	cancelled []string
	cur, max  atomic.Int32
	onTrigger func(slot int, url string)
}

func newFake(t *testing.T, cfg Config) *fakeChrome {
	t.Helper()
	f := &fakeChrome{t: t, dir: t.TempDir()}
	cfg.Dir = f.dir
	cfg.Trigger = func(ctx context.Context, slot int, url string) error {
		n := f.cur.Add(1)
		for {
			old := f.max.Load()
			if n <= old || f.max.CompareAndSwap(old, n) {
				break
			}
		}
		defer f.cur.Add(-1)
		f.mu.Lock()
		f.triggered = append(f.triggered, url)
		f.mu.Unlock()
		if f.onTrigger != nil {
			f.onTrigger(slot, url)
		}
		return nil
	}
	cfg.Cancel = func(ctx context.Context, guid string) error {
		f.mu.Lock()
		f.cancelled = append(f.cancelled, guid)
		f.mu.Unlock()
		return nil
	}
	f.m = New(cfg)
	return f
}

func (f *fakeChrome) write(guid, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, guid), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeChrome) begin(guid, url, name string) {
	f.m.HandleEvent(&browser.EventDownloadWillBegin{GUID: guid, URL: url, SuggestedFilename: name})
}

func (f *fakeChrome) progress(guid string, st browser.DownloadProgressState, recv, total int) {
	f.m.HandleEvent(&browser.EventDownloadProgress{GUID: guid, State: st, ReceivedBytes: float64(recv), TotalBytes: float64(total)})
}

func (f *fakeChrome) complete(guid, content string) {
	f.write(guid, content)
	f.progress(guid, browser.DownloadProgressStateCompleted, len(content), len(content))
}

func (f *fakeChrome) wasCancelled(guid string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, g := range f.cancelled {
		if g == guid {
			return true
		}
	}
	return false
}

func (f *fakeChrome) tmpFiles() []string {
	entries, _ := os.ReadDir(f.dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

const (
	urlA = "https://photos.example.test/pw/AAAAAAAAAAAAAAAAAAAAAAAA=s0-d-I?authuser=0"
	urlB = "https://photos.example.test/pw/BBBBBBBBBBBBBBBBBBBBBBBB=s0-d-I?authuser=0"
	urlC = "https://photos.example.test/pw/CCCCCCCCCCCCCCCCCCCCCCCC=s0-d-I?authuser=0"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func (f *fakeChrome) triggeredCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.triggered)
}

type fetchOut struct {
	res Result
	err error
}

func fetchAsync(f *fakeChrome, ctx context.Context, url string) <-chan fetchOut {
	ch := make(chan fetchOut, 1)
	go func() {
		r, err := f.m.Fetch(ctx, url)
		ch <- fetchOut{r, err}
	}()
	return ch
}

func TestAttributionOutOfOrderEvents(t *testing.T) {
	f := newFake(t, Config{Slots: 3})
	ctx := context.Background()
	chA := fetchAsync(f, ctx, urlA)
	chB := fetchAsync(f, ctx, urlB)
	chC := fetchAsync(f, ctx, urlC)
	waitFor(t, "3 triggers", func() bool { return f.triggeredCount() == 3 })

	// Chrome reports the downloads in the reverse order of the triggers, with
	// interleaved progress and completions in yet another order. GUIDs carry
	// no information about the order.
	f.begin("g3", urlC, "c.jpg")
	f.begin("g1", urlA, "a.jpg")
	f.progress("g1", browser.DownloadProgressStateInProgress, 1, 6)
	f.begin("g2", urlB, "b.jpg")
	f.complete("g2", "content-B")
	f.complete("g3", "content-C")
	f.complete("g1", "content-A")

	for name, c := range map[string]struct {
		ch      <-chan fetchOut
		content string
		file    string
	}{
		"A": {chA, "content-A", "a.jpg"},
		"B": {chB, "content-B", "b.jpg"},
		"C": {chC, "content-C", "c.jpg"},
	} {
		out := <-c.ch
		if out.err != nil {
			t.Fatalf("%s: %v", name, out.err)
		}
		data, err := os.ReadFile(out.res.Path)
		if err != nil || string(data) != c.content {
			t.Errorf("%s: file content %q (err %v), want %q", name, data, err, c.content)
		}
		if out.res.SuggestedFilename != c.file {
			t.Errorf("%s: suggested %q, want %q", name, out.res.SuggestedFilename, c.file)
		}
	}
}

func TestEventsBeforeWillBeginAreApplied(t *testing.T) {
	f := newFake(t, Config{})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	// Completion reaches the manager before the downloadWillBegin of the same GUID.
	f.complete("g1", "content-A")
	f.begin("g1", urlA, "a.jpg")
	out := <-ch
	if out.err != nil {
		t.Fatal(out.err)
	}
	if out.res.GUID != "g1" || out.res.Bytes != int64(len("content-A")) {
		t.Errorf("unexpected result %+v", out.res)
	}
}

func TestUnmatchedDownloadIsCancelledAndNeverAttributed(t *testing.T) {
	f := newFake(t, Config{StartTimeout: 150 * time.Millisecond})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })

	// A stale download of another item shows up first; it must not be taken
	// as ours even though it is the only one in flight.
	f.write("stale", "stale")
	f.begin("stale", "https://photos.example.test/pw/ZZZZZZZZZZZZZZZZZZZZZZZZ=s0-d-I", "other.jpg")
	waitFor(t, "stale cancel", func() bool { return f.wasCancelled("stale") })
	f.progress("stale", browser.DownloadProgressStateCompleted, 5, 5)

	out := <-ch
	if !errors.Is(out.err, ErrStartTimeout) {
		t.Fatalf("want ErrStartTimeout, got %+v", out)
	}
	waitFor(t, "tmp clean", func() bool { return len(f.tmpFiles()) == 0 })
}

func TestRedirectedURLMatchesByToken(t *testing.T) {
	f := newFake(t, Config{})
	req := "https://lh3.example.test/pwu/TOKENTOKENTOKENTOKENTOKEN"
	got := "https://lh3.example.test/rd-pwu/TOKENTOKENTOKENTOKENTOKEN=s0-d-U-I?authuser=0"
	ch := fetchAsync(f, context.Background(), req)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.begin("g1", got, "orig.jpg")
	f.complete("g1", "x")
	if out := <-ch; out.err != nil {
		t.Fatal(out.err)
	}
}

func TestMatchURL(t *testing.T) {
	cases := []struct {
		req, got string
		want     bool
	}{
		{urlA, urlA, true},
		{"https://v.example.test/ADGPM2verylongvideotokenvalue", "https://v.example.test/ADGPM2verylongvideotokenvalue?authuser=0", true},
		{urlA, urlB, false},
		{"https://a.example.test/pw/short=s0", "https://b.example.test/x/short=s0", false}, // token too short to be unique
		{"https://a.example.test/pw/AAAAAAAAAAAAAAAAAAAAAAAA", "https://a.example.test/pw/AAAAAAAAAAAAAAAAAAAAAAAB", false},
	}
	for i, c := range cases {
		if got := matchURL(c.req, c.got); got != c.want {
			t.Errorf("case %d: matchURL = %v, want %v", i, got, c.want)
		}
	}
}

func TestCancellationAbortsAndCleans(t *testing.T) {
	f := newFake(t, Config{})
	ctx, cancel := context.WithCancel(context.Background())
	ch := fetchAsync(f, ctx, urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.write("g1", "partial")
	f.begin("g1", urlA, "a.jpg")
	f.progress("g1", browser.DownloadProgressStateInProgress, 7, 100)
	time.Sleep(10 * time.Millisecond)
	cancel()
	out := <-ch
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", out.err)
	}
	if !f.wasCancelled("g1") {
		t.Error("Chrome download was not cancelled")
	}
	if n := len(f.tmpFiles()); n != 0 {
		t.Errorf("tmp not clean: %v", f.tmpFiles())
	}
	// Chrome's late completion of the cancelled download must neither
	// resurrect anything nor leave a file behind.
	f.complete("g1", "late")
	waitFor(t, "late file removed", func() bool { return len(f.tmpFiles()) == 0 })
}

func TestStallCancels(t *testing.T) {
	f := newFake(t, Config{StallTimeout: 80 * time.Millisecond})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.write("g1", "part")
	f.begin("g1", urlA, "a.jpg")
	f.progress("g1", browser.DownloadProgressStateInProgress, 4, 100)
	out := <-ch
	if !errors.Is(out.err, ErrStalled) {
		t.Fatalf("want ErrStalled, got %v", out.err)
	}
	if !f.wasCancelled("g1") || len(f.tmpFiles()) != 0 {
		t.Errorf("cancelled=%v tmp=%v", f.wasCancelled("g1"), f.tmpFiles())
	}
}

func TestProgressKeepsDownloadAlive(t *testing.T) {
	f := newFake(t, Config{StallTimeout: 100 * time.Millisecond})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.begin("g1", urlA, "a.jpg")
	for i := 1; i <= 6; i++ { // 180 ms in total, longer than the stall timeout
		time.Sleep(30 * time.Millisecond)
		f.progress("g1", browser.DownloadProgressStateInProgress, i*10, 1000)
	}
	f.complete("g1", "done")
	if out := <-ch; out.err != nil {
		t.Fatal(out.err)
	}
}

func TestInterruptedDownload(t *testing.T) {
	f := newFake(t, Config{})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.write("g1", "")
	f.begin("g1", urlA, "a.jpg")
	f.progress("g1", browser.DownloadProgressStateCanceled, 0, 0) // e.g. HTTP 403 surfaced by Chrome
	out := <-ch
	if !errors.Is(out.err, ErrInterrupted) {
		t.Fatalf("want ErrInterrupted, got %v", out.err)
	}
	if len(f.tmpFiles()) != 0 {
		t.Errorf("tmp not clean: %v", f.tmpFiles())
	}
}

func TestSizeMismatchAndEmptyFileRejected(t *testing.T) {
	f := newFake(t, Config{})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.begin("g1", urlA, "a.jpg")
	f.write("g1", "abc")
	f.progress("g1", browser.DownloadProgressStateCompleted, 3, 10)
	if out := <-ch; !errors.Is(out.err, ErrBadFile) {
		t.Fatalf("want ErrBadFile, got %v", out.err)
	}
	if len(f.tmpFiles()) != 0 {
		t.Errorf("tmp not clean: %v", f.tmpFiles())
	}

	f.triggered = nil
	ch = fetchAsync(f, context.Background(), urlB)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.begin("g2", urlB, "b.jpg")
	f.write("g2", "")
	f.progress("g2", browser.DownloadProgressStateCompleted, 0, 0)
	if out := <-ch; !errors.Is(out.err, ErrBadFile) {
		t.Fatalf("empty: want ErrBadFile, got %v", out.err)
	}
}

func TestSameURLInFlightRefused(t *testing.T) {
	f := newFake(t, Config{})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	if _, err := f.m.Fetch(context.Background(), urlA); !errors.Is(err, ErrInFlight) {
		t.Fatalf("want ErrInFlight, got %v", err)
	}
	f.begin("g1", urlA, "a.jpg")
	f.complete("g1", "x")
	if out := <-ch; out.err != nil {
		t.Fatal(out.err)
	}
}

func TestSlotsBoundConcurrency(t *testing.T) {
	f := newFake(t, Config{Slots: 2})
	f.onTrigger = func(slot int, url string) {
		if slot < 0 || slot > 1 {
			t.Errorf("slot %d out of range", slot)
		}
		time.Sleep(20 * time.Millisecond)
		go func() {
			g := "g-" + url[len("https://photos.example.test/pw/"):][:1]
			f.begin(g, url, "x.jpg")
			f.complete(g, "x")
		}()
	}
	var urls []string
	for i := range 6 {
		urls = append(urls, "https://photos.example.test/pw/"+strconv.Itoa(i)+"XXXXXXXXXXXXXXXXXXXXXXXXXX=s0-d-I")
	}
	var chs []<-chan fetchOut
	for _, u := range urls {
		chs = append(chs, fetchAsync(f, context.Background(), u))
	}
	for _, c := range chs {
		if out := <-c; out.err != nil {
			t.Fatal(out.err)
		}
	}
	if f.max.Load() > 2 {
		t.Errorf("max concurrent triggers %d > 2 slots", f.max.Load())
	}
}

func TestBackoffAfterConsecutiveFailures(t *testing.T) {
	f := newFake(t, Config{
		StartTimeout: 20 * time.Millisecond,
		BackoffAfter: 1,
		BackoffBase:  120 * time.Millisecond,
	})
	if _, err := f.m.Fetch(context.Background(), urlA); !errors.Is(err, ErrStartTimeout) {
		t.Fatalf("want start timeout, got %v", err)
	}
	start := time.Now()
	if _, err := f.m.Fetch(context.Background(), urlB); !errors.Is(err, ErrStartTimeout) {
		t.Fatalf("want start timeout, got %v", err)
	}
	if d := time.Since(start); d < 120*time.Millisecond {
		t.Errorf("second fetch took %v, expected the 120ms backoff first", d)
	}
}

func TestCloseCancelsActiveDownloads(t *testing.T) {
	f := newFake(t, Config{})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.write("g1", "part")
	f.begin("g1", urlA, "a.jpg")
	time.Sleep(10 * time.Millisecond)
	f.m.Close()
	out := <-ch
	if !errors.Is(out.err, ErrClosed) {
		t.Fatalf("want ErrClosed, got %v", out.err)
	}
	if !f.wasCancelled("g1") || len(f.tmpFiles()) != 0 {
		t.Errorf("cancelled=%v tmp=%v", f.wasCancelled("g1"), f.tmpFiles())
	}
	if _, err := f.m.Fetch(context.Background(), urlB); !errors.Is(err, ErrClosed) {
		t.Errorf("fetch after close: %v", err)
	}
}
