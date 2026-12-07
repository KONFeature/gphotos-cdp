package dlmgr

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/rs/zerolog"

	"github.com/spraot/gphotos-cdp/internal/gperr"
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
	onTrigger func(url string)
}

func newFake(t *testing.T, cfg Config) *fakeChrome {
	t.Helper()
	f := &fakeChrome{t: t, dir: t.TempDir()}
	cfg.Dir = f.dir
	if cfg.StartGate == 0 {
		cfg.StartGate = time.Millisecond // most tests trigger several downloads before any begins
	}
	cfg.Trigger = func(ctx context.Context, url string) error {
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
			f.onTrigger(url)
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
	urlA = "https://lh3.googleusercontent.com/pw/AAAAAAAAAAAAAAAAAAAAAAAA=s0-d-I?authuser=0"
	urlB = "https://lh3.googleusercontent.com/pw/BBBBBBBBBBBBBBBBBBBBBBBB=s0-d-I?authuser=0"
	urlC = "https://lh3.googleusercontent.com/pw/CCCCCCCCCCCCCCCCCCCCCCCC=s0-d-I?authuser=0"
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
		r, err := f.m.Fetch(ctx, Request{URL: url})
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
	f.begin("stale", "https://lh3.googleusercontent.com/pw/ZZZZZZZZZZZZZZZZZZZZZZZZ=s0-d-I", "other.jpg")
	waitFor(t, "stale cancel", func() bool { return f.wasCancelled("stale") })
	f.progress("stale", browser.DownloadProgressStateCompleted, 5, 5)

	out := <-ch
	if !errors.Is(out.err, ErrStartTimeout) {
		t.Fatalf("want ErrStartTimeout, got %+v", out)
	}
	waitFor(t, "tmp clean", func() bool { return len(f.tmpFiles()) == 0 })
}

func TestRedirectTargetOfPwuMatches(t *testing.T) {
	f := newFake(t, Config{})
	req := "https://lh3.google.com/pwu/TOKENTOKENTOKENTOKENTOKEN"
	got := "https://lh3.googleusercontent.com/rd-pwu/OTHERTOKENOTHERTOKEN=s0-d-U-I?authuser=0"
	ch := fetchAsync(f, context.Background(), req)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.begin("g1", got, "orig.jpg")
	f.complete("g1", "x")
	if out := <-ch; out.err != nil {
		t.Fatal(out.err)
	}
}

func TestMatchesExactAndPwuPattern(t *testing.T) {
	parse := func(s string) *url.URL { u, _ := url.Parse(s); return u }
	plain := &download{req: Request{URL: urlA}}
	if !plain.matches(parse(urlA)) || !plain.matches(parse("https://lh3.googleusercontent.com/pw/AAAAAAAAAAAAAAAAAAAAAAAA=s0-d-I")) {
		t.Error("same resource (query ignored) must match")
	}
	if plain.matches(parse(urlB)) {
		t.Error("another resource matched")
	}
	if plain.matches(parse("https://lh3.googleusercontent.com/rd-pwu/XXXXXXXXXXXXXXXX=s0-d-U-I")) {
		t.Error("a plain request must not match an rd-pwu event")
	}
	pwu := &download{req: Request{URL: "https://lh3.google.com/pwu/TOKENTOKENTOKENTOKENTOKEN"}, pwu: true}
	if !pwu.matches(parse("https://lh3.googleusercontent.com/rd-pwu/OTHERTOKEN=s0-d-U-I?authuser=0")) {
		t.Error("pwu request must match the rd-pwu redirect target")
	}
	if pwu.matches(parse("https://lh3.googleusercontent.com/pw/OTHERTOKEN=s0-d-I")) {
		t.Error("pwu request matched a non rd-pwu path")
	}
}

func TestValidateDownloadURL(t *testing.T) {
	ok := []string{
		urlA,
		"https://lh3.google.com/pwu/TOKEN",
		"https://video-downloads.googleusercontent.com/ADGPM2xyz?authuser=0",
		"https://LH3.GoogleUserContent.com/rd-pwu/x",
		"https://photos.fife.usercontent.google.com/pw/TOKEN=s0-d-I?authuser=0",
	}
	for _, u := range ok {
		if err := ValidateDownloadURL(u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	bad := []string{
		"javascript:alert(1)", "data:text/html,x", "blob:https://photos.google.com/x",
		"http://lh3.googleusercontent.com/pw/x",
		"https://evil.test/pw/x",
		"https://x.googleusercontent.com.evil.test/pw/x",
		"https://googleusercontent.com/pw/x",
		"https://usercontent.google.com/pw/x",
		"https://x.usercontent.google.com.evil.test/pw/x",
		"https://evilusercontent.google.com/pw/x",
		"https://user:pw@lh3.googleusercontent.com/pw/x",
		"https://lh3.googleusercontent.com:8443/pw/x",
		"https://photos.google.com/photo/x",
		"https://lh3.googleusercontent.com./pw/x",
		"//lh3.googleusercontent.com/pw/x",
		"",
	}
	for _, u := range bad {
		if err := ValidateDownloadURL(u); !errors.Is(err, ErrBadURL) {
			t.Errorf("%q accepted (%v)", u, err)
		}
	}
	f := newFake(t, Config{})
	if _, err := f.m.Fetch(context.Background(), Request{URL: "javascript:alert(1)"}); !errors.Is(err, ErrBadURL) {
		t.Errorf("Fetch: %v", err)
	}
	if f.triggeredCount() != 0 {
		t.Error("trigger called for a bad URL")
	}
}

func TestOffListHostDownloadCancelledEvenWithMatchingPath(t *testing.T) {
	f := newFake(t, Config{StartTimeout: 100 * time.Millisecond})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.write("g1", "x")
	f.begin("g1", "https://evil.test/pw/AAAAAAAAAAAAAAAAAAAAAAAA=s0-d-I", "a.jpg")
	waitFor(t, "cancel", func() bool { return f.wasCancelled("g1") })
	if out := <-ch; !errors.Is(out.err, ErrStartTimeout) {
		t.Fatalf("want start timeout, got %v", out.err)
	}
}

func TestPwuOriginalAttributedByRedirectPatternOneAtATime(t *testing.T) {
	f := newFake(t, Config{Slots: 4})
	p1 := "https://lh3.google.com/pwu/TOKENONETOKENONETOKENONE"
	p2 := "https://lh3.google.com/pwu/TOKENTWOTOKENTWOTOKENTWO"
	ch1 := fetchAsync(f, context.Background(), p1)
	waitFor(t, "first trigger", func() bool { return f.triggeredCount() == 1 })
	ch2 := fetchAsync(f, context.Background(), p2)
	time.Sleep(50 * time.Millisecond)
	if f.triggeredCount() != 1 {
		t.Fatal("a second pwu request was triggered while the first one is in flight")
	}
	f.begin("g1", "https://lh3.googleusercontent.com/rd-pwu/UNRELATEDONE=s0-d-U-I?authuser=0", "orig.jpg")
	f.complete("g1", "one")
	if out := <-ch1; out.err != nil || out.res.GUID != "g1" {
		t.Fatalf("%+v", out)
	}
	waitFor(t, "second trigger", func() bool { return f.triggeredCount() == 2 })
	f.begin("g2", "https://lh3.googleusercontent.com/rd-pwu/UNRELATEDTWO=s0-d-U-I?authuser=0", "orig2.jpg")
	f.complete("g2", "two")
	if out := <-ch2; out.err != nil || out.res.GUID != "g2" {
		t.Fatalf("%+v", out)
	}
}

func TestNameMismatchFailsAndCancels(t *testing.T) {
	f := newFake(t, Config{BackoffBase: time.Millisecond, BackoffMax: time.Millisecond})
	seq := 0
	run := func(req Request, announced string) fetchOut {
		seq++
		f.mu.Lock()
		f.triggered = nil
		f.mu.Unlock()
		ch := make(chan fetchOut, 1)
		go func() { r, err := f.m.Fetch(context.Background(), req); ch <- fetchOut{r, err} }()
		waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
		guid := "g" + strconv.Itoa(seq) + "-" + announced
		f.write(guid, "x")
		f.begin(guid, req.URL, announced)
		f.progress(guid, browser.DownloadProgressStateCompleted, 1, 1)
		return <-ch
	}
	out := run(Request{URL: urlA, ExpectName: "IMG_0001.jpg"}, "IMG_0002.jpg")
	if !errors.Is(out.err, ErrNameMismatch) {
		t.Fatalf("want ErrNameMismatch, got %v", out.err)
	}
	if !f.wasCancelled("g1-IMG_0002.jpg") || len(f.tmpFiles()) != 0 {
		t.Errorf("cancelled=%v tmp=%v", f.wasCancelled("g1-IMG_0002.jpg"), f.tmpFiles())
	}
	// Chrome's '_' substitution, NFC and an ignored extension are accepted.
	for _, c := range []struct {
		req  Request
		got  string
		want bool
	}{
		{Request{URL: urlB, ExpectName: "a:b.jpg"}, "a_b.jpg", true},
		{Request{URL: urlB, ExpectName: "e\u0301.jpg"}, "\u00e9.jpg", true},
		{Request{URL: urlB, ExpectName: "IMG_1.heic", AnyExt: true}, "IMG_1.jpg", true},
		{Request{URL: urlB, ExpectName: "IMG_1.heic"}, "IMG_1.jpg", false},
		{Request{URL: urlB, ExpectName: "IMG_1.jpg"}, "download", false},
		{Request{URL: urlB, ExpectName: "IMG_1.jpg"}, "", false},
		// a motion photo: the zip, or the photo alone
		{Request{URL: urlB, ExpectName: "Photos.zip", AltName: "IMG_1.jpg"}, "Photos.zip", true},
		{Request{URL: urlB, ExpectName: "Photos.zip", AltName: "IMG_1.jpg"}, "IMG_1.jpg", true},
		{Request{URL: urlB, ExpectName: "Photos.zip", AltName: "IMG_1.jpg"}, "IMG_2.jpg", false},
		{Request{URL: urlB, ExpectName: "Photos.zip", AltName: "IMG_1.heic"}, "IMG_1.jpg", false},
		{Request{URL: urlB, ExpectName: "Photos.zip", AltName: "IMG_1.heic", AltAnyExt: true}, "IMG_1.jpg", true},
		{Request{URL: urlB, ExpectName: "Photos.zip", AltName: "IMG_1.heic", AltAnyExt: true}, "Photos.jpg", false},
		// Chrome's "download" (no usable name): only with AllowUnnamed and a size, which then
		// must match (the fake file holds 1 byte)
		{Request{URL: urlB, ExpectName: "Capture d’écran.png", AllowUnnamed: true, ExpectSize: 1}, "download", true},
		{Request{URL: urlB, ExpectName: "Capture d’écran.png", AllowUnnamed: true, ExpectSize: 2}, "download", false},
		{Request{URL: urlB, ExpectName: "Capture d’écran.png", AllowUnnamed: true}, "download", false},
		{Request{URL: urlB, ExpectName: "Capture d’écran.png", ExpectSize: 1}, "download", false},
		// a converted file (another extension) is not held to the original's size; the
		// same name is
		{Request{URL: urlB, ExpectName: "x.jpg", AnyExt: true, ExpectSize: 5}, "x.png", true},
		{Request{URL: urlB, ExpectName: "x.jpg", AnyExt: true, ExpectSize: 5}, "x.jpg", false},
		{Request{URL: urlB, ExpectName: "x.jpg", AnyExt: true, ExpectSize: 1}, "x.jpg", true},
		// the extension's case is not a conversion: the size is checked
		{Request{URL: urlB, ExpectName: "x.JPG", AnyExt: true, ExpectSize: 5}, "x.jpg", false},
	} {
		out := run(c.req, c.got)
		if (out.err == nil) != c.want {
			t.Errorf("expect %q got %q: err=%v", c.req.ExpectName, c.got, out.err)
		}
	}
}

func TestTriggerFailureWhileRunAliveIsNotARunError(t *testing.T) {
	f := newFake(t, Config{})
	f.m.cfg.Trigger = func(ctx context.Context, url string) error { return context.DeadlineExceeded }
	_, err := f.m.Fetch(context.Background(), Request{URL: urlA})
	if !errors.Is(err, ErrStartTimeout) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestTrickleIsCancelled(t *testing.T) {
	f := newFake(t, Config{StallTimeout: 60 * time.Millisecond, MinBytesPerWindow: 1000})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.write("g1", "x")
	f.begin("g1", urlA, "a.jpg")
	for i := 1; ; i++ { // a byte every 20 ms: never stalled, always too slow
		select {
		case out := <-ch:
			if !errors.Is(out.err, ErrStalled) {
				t.Fatalf("want ErrStalled, got %v", out.err)
			}
			if !f.wasCancelled("g1") {
				t.Error("not cancelled")
			}
			return
		default:
		}
		f.progress("g1", browser.DownloadProgressStateInProgress, i, 100000)
		time.Sleep(20 * time.Millisecond)
		if i > 100 {
			t.Fatal("trickle never cancelled")
		}
	}
}

func TestPruneBoundsBookkeeping(t *testing.T) {
	f := newFake(t, Config{})
	old := time.Now().Add(-time.Hour)
	f.m.mu.Lock()
	f.m.dead["old"] = old
	f.m.early["old"] = earlyEvent{state: stateCompleted, at: old}
	for i := 0; i < mapCap+10; i++ {
		f.m.dead[strconv.Itoa(i)] = time.Now()
	}
	f.m.mu.Unlock()
	f.m.prune()
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	if len(f.m.dead) > mapCap || len(f.m.early) != 0 {
		t.Errorf("dead=%d early=%d", len(f.m.dead), len(f.m.early))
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
	f := newFake(t, Config{StallTimeout: 100 * time.Millisecond, MinBytesPerWindow: 1})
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
	if _, err := f.m.Fetch(context.Background(), Request{URL: urlA}); !errors.Is(err, ErrInFlight) {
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
	f.onTrigger = func(url string) {
		time.Sleep(20 * time.Millisecond)
		go func() {
			g := "g-" + url[len("https://lh3.googleusercontent.com/pw/"):][:1]
			f.begin(g, url, "x.jpg")
			f.complete(g, "x")
		}()
	}
	var urls []string
	for i := range 6 {
		urls = append(urls, "https://lh3.googleusercontent.com/pw/"+strconv.Itoa(i)+"XXXXXXXXXXXXXXXXXXXXXXXXXX=s0-d-I")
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
	if _, err := f.m.Fetch(context.Background(), Request{URL: urlA}); !errors.Is(err, ErrStartTimeout) {
		t.Fatalf("want start timeout, got %v", err)
	}
	start := time.Now()
	if _, err := f.m.Fetch(context.Background(), Request{URL: urlB}); !errors.Is(err, ErrStartTimeout) {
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
	if _, err := f.m.Fetch(context.Background(), Request{URL: urlB}); !errors.Is(err, ErrClosed) {
		t.Errorf("fetch after close: %v", err)
	}
}

func TestStartsAreSerialisedUntilTheBrowserReportsTheDownload(t *testing.T) {
	f := newFake(t, Config{Slots: 3, StartGate: 5 * time.Second})
	ctx := context.Background()
	chA := fetchAsync(f, ctx, urlA)
	waitFor(t, "first trigger", func() bool { return f.triggeredCount() == 1 })
	chB := fetchAsync(f, ctx, urlB)
	time.Sleep(150 * time.Millisecond)
	if f.triggeredCount() != 1 {
		t.Fatal("a second click was made before the first download began")
	}
	f.write("g1", "A")
	f.begin("g1", urlA, "a.jpg")
	f.complete("g1", "A")
	waitFor(t, "second trigger", func() bool { return f.triggeredCount() == 2 })
	f.write("g2", "B")
	f.begin("g2", urlB, "b.jpg")
	f.complete("g2", "B")
	for _, ch := range []<-chan fetchOut{chA, chB} {
		if out := <-ch; out.err != nil {
			t.Fatal(out.err)
		}
	}
}

func TestLostClickDoesNotBlockTheOthersForever(t *testing.T) {
	f := newFake(t, Config{Slots: 2, StartGate: 100 * time.Millisecond, StartTimeout: 5 * time.Second})
	ctx := context.Background()
	chA := fetchAsync(f, ctx, urlA)
	waitFor(t, "first trigger", func() bool { return f.triggeredCount() == 1 })
	chB := fetchAsync(f, ctx, urlB)
	waitFor(t, "second trigger after the gate", func() bool { return f.triggeredCount() == 2 })
	_ = chA
	_ = chB
}

func fetchReq(f *fakeChrome, ctx context.Context, req Request) <-chan fetchOut {
	ch := make(chan fetchOut, 1)
	go func() {
		r, err := f.m.Fetch(ctx, req)
		ch <- fetchOut{r, err}
	}()
	return ch
}

func TestExpectSizeIsCheckedOnTheCompletedFile(t *testing.T) {
	f := newFake(t, Config{})
	ch := fetchReq(f, context.Background(), Request{URL: urlA, ExpectSize: 5})
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.write("g1", "four")
	f.begin("g1", urlA, "a.jpg")
	f.complete("g1", "four")
	out := <-ch
	if !errors.Is(out.err, ErrSizeMismatch) {
		t.Fatalf("got %v", out.err)
	}
	if len(f.tmpFiles()) != 0 {
		t.Errorf("wrong-size file left behind: %v", f.tmpFiles())
	}

	ch = fetchReq(f, context.Background(), Request{URL: urlA, ExpectSize: 5})
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 2 })
	f.write("g2", "five!")
	f.begin("g2", urlA, "a.jpg")
	f.complete("g2", "five!")
	if out := <-ch; out.err != nil || out.res.Bytes != 5 {
		t.Fatalf("%+v", out)
	}
}

func TestAbortedPwuSlotIsQuarantined(t *testing.T) {
	f := newFake(t, Config{Slots: 4, StartTimeout: 60 * time.Millisecond, PwuQuarantine: 400 * time.Millisecond})
	p1 := "https://lh3.google.com/pwu/TOKENONETOKENONETOKENONE"
	p2 := "https://lh3.google.com/pwu/TOKENTWOTOKENTWOTOKENTWO"
	out := <-fetchReq(f, context.Background(), Request{URL: p1}) // never begins
	if !errors.Is(out.err, ErrStartTimeout) {
		t.Fatalf("got %v", out.err)
	}
	t0 := time.Now()
	ch := fetchReq(f, context.Background(), Request{URL: p2})
	time.Sleep(150 * time.Millisecond)
	if f.triggeredCount() != 1 {
		t.Fatal("the next pwu request was triggered during the quarantine")
	}
	waitFor(t, "second trigger after the quarantine", func() bool { return f.triggeredCount() == 2 })
	if time.Since(t0) < 350*time.Millisecond {
		t.Errorf("quarantine too short: %v", time.Since(t0))
	}
	<-ch

	// a pwu fetch that did bind a download releases the slot at once
	f2 := newFake(t, Config{StartTimeout: time.Second, PwuQuarantine: 5 * time.Second})
	ch = fetchReq(f2, context.Background(), Request{URL: p1})
	waitFor(t, "trigger", func() bool { return f2.triggeredCount() == 1 })
	f2.write("g1", "x")
	f2.begin("g1", "https://lh3.googleusercontent.com/rd-pwu/OTHER=s0-d-U-I", "o.jpg")
	f2.complete("g1", "x")
	if out := <-ch; out.err != nil {
		t.Fatal(out.err)
	}
	ch = fetchReq(f2, context.Background(), Request{URL: p2})
	waitFor(t, "second trigger", func() bool { return f2.triggeredCount() == 2 })
	f2.m.Close()
	<-ch
}

func TestTripEndsRunningAndLaterFetches(t *testing.T) {
	f := newFake(t, Config{})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.m.Trip(gperr.ErrBlocked)
	select {
	case out := <-ch:
		if !errors.Is(out.err, gperr.ErrBlocked) {
			t.Fatalf("got %v", out.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("running fetch not woken by the trip")
	}
	out := <-fetchAsync(f, context.Background(), urlB)
	if !errors.Is(out.err, gperr.ErrBlocked) || f.triggeredCount() != 1 {
		t.Fatalf("later fetch: %v (triggers %d)", out.err, f.triggeredCount())
	}
	f.m.Trip(gperr.ErrSignedOut) // the first stop wins
	if out := <-fetchAsync(f, context.Background(), urlB); !errors.Is(out.err, gperr.ErrBlocked) {
		t.Fatalf("got %v", out.err)
	}
}

func TestNavigationStopClassification(t *testing.T) {
	stops := map[string]error{
		"https://accounts.google.com/v3/signin/identifier?x=1": gperr.ErrSignedOut,
		"https://accounts.google.com/AccountChooser":           gperr.ErrSignedOut,
		"https://www.google.com/sorry/index?continue=x":        gperr.ErrBlocked,
		"https://www.google.com/recaptcha/api2/anchor":         gperr.ErrBlocked,
	}
	for u, want := range stops {
		if err := navigationStop(u); !errors.Is(err, want) {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{
		"https://accounts.google.com/ServiceLogin?passive=true&continue=x", // the cookie sync of every page load
		"https://photos.google.com/",
		"about:blank",
		"https://lh3.googleusercontent.com/pw/x",
	} {
		if err := navigationStop(u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
}

func TestInterruptedWithDiskLowIsReadBeforeTheFileIsRemoved(t *testing.T) {
	var f *fakeChrome
	sawFile := false
	f = newFake(t, Config{DiskLow: func() bool {
		sawFile = len(f.tmpFiles()) == 1 // the partial file is still there when the disk is read
		return true
	}})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.write("g1", "part")
	f.begin("g1", urlA, "a.jpg")
	f.progress("g1", browser.DownloadProgressStateCanceled, 4, 100)
	out := <-ch
	if !errors.Is(out.err, ErrInterrupted) || !errors.Is(out.err, syscall.ENOSPC) {
		t.Fatalf("got %v", out.err)
	}
	if !sawFile {
		t.Error("free space was read after the partial file was removed")
	}
}

func TestHardCapAndTrickleFloorDefaults(t *testing.T) {
	m := New(Config{Dir: t.TempDir(), Trigger: func(context.Context, string) error { return nil }})
	if m.cfg.MinBytesPerWindow != 1<<20 || m.cfg.StallTimeout != 90*time.Second || m.cfg.MaxDuration != 60*time.Minute {
		t.Errorf("defaults: %+v", m.cfg)
	}
	f := newFake(t, Config{MaxDuration: 80 * time.Millisecond, StallTimeout: time.Minute, StartTimeout: time.Minute})
	ch := fetchAsync(f, context.Background(), urlA)
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.write("g1", "x")
	f.begin("g1", urlA, "a.jpg")
	// bytes keep coming, but the download never ends
	stop := time.After(2 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	n := 1
	for {
		select {
		case out := <-ch:
			if !errors.Is(out.err, ErrStalled) {
				t.Fatalf("got %v", out.err)
			}
			return
		case <-tick.C:
			n++
			f.progress("g1", browser.DownloadProgressStateInProgress, n, 1000000)
		case <-stop:
			t.Fatal("hard cap not applied")
		}
	}
}

// watcherFixture runs frameWatcher confirmations synchronously.
type watcherFixture struct {
	w        *frameWatcher
	tripped  []error
	confirms int
}

func newWatcher(confirm func(context.Context) error) *watcherFixture {
	f := &watcherFixture{}
	var cf func(context.Context) error
	if confirm != nil {
		cf = func(c context.Context) error { f.confirms++; return confirm(c) }
	}
	f.w = newFrameWatcher(context.Background(), "main", func(err error) { f.tripped = append(f.tripped, err) }, cf, zerolog.Nop())
	f.w.spawn = func(fn func()) { fn() }
	return f
}

func TestBenignAccountsFramesNeverTrip(t *testing.T) {
	f := newWatcher(func(context.Context) error { return gperr.ErrSignedOut }) // would trip if it were asked
	for _, u := range []string{
		"https://accounts.google.com/RotateCookiesPage?origin=https%3A%2F%2Fphotos.google.com&yt_pid=1",
		"https://accounts.google.com/ListAccounts?gpsia=1&source=ChromiumBrowser&json=standard",
		"https://accounts.google.com/o/oauth2/iframe",
		"https://accounts.google.com/ServiceLogin?passive=true&continue=https%3A%2F%2Fwww.google.com%2Fgenerate_204",
		"https://accounts.google.com/bscframe",
		"https://photos.google.com/u/0/",
	} {
		f.w.navigation(false, u)
	}
	if len(f.tripped) != 0 || f.confirms != 0 {
		t.Fatalf("benign frames: tripped=%v confirms=%d", f.tripped, f.confirms)
	}
	for _, u := range []string{
		"https://accounts.google.com/RotateCookiesPage?origin=x",
		"https://accounts.google.com/ListAccounts",
		"https://accounts.google.com/o/oauth2/iframe",
		"https://accounts.google.com/ServiceLogin?passive=true",
	} {
		if err := childFrameStop(u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
}

func TestChildFrameSignInTripsOnlyWhenConfirmed(t *testing.T) {
	const signin = "https://accounts.google.com/v3/signin/identifier?continue=x"
	confirmed := newWatcher(func(context.Context) error { return fmt.Errorf("%w (confirmed)", gperr.ErrSignedOut) })
	confirmed.w.navigation(false, signin)
	if len(confirmed.tripped) != 1 || !errors.Is(confirmed.tripped[0], gperr.ErrSignedOut) || confirmed.confirms != 1 {
		t.Fatalf("confirmed: tripped=%v confirms=%d", confirmed.tripped, confirmed.confirms)
	}
	denied := newWatcher(func(context.Context) error { return nil })
	denied.w.navigation(false, signin)
	if len(denied.tripped) != 0 || denied.confirms != 1 {
		t.Fatalf("not confirmed: tripped=%v confirms=%d", denied.tripped, denied.confirms)
	}
	// without a confirmer a child frame is never a trip
	none := newWatcher(nil)
	none.w.navigation(false, signin)
	if len(none.tripped) != 0 {
		t.Fatalf("no confirmer: %v", none.tripped)
	}
	// the other real paths are suspects, and a sorry page is a block
	for u, want := range map[string]error{
		"https://accounts.google.com/ServiceLogin?service=photos": gperr.ErrSignedOut,
		"https://accounts.google.com/v3/signin/accountchooser":    gperr.ErrSignedOut,
		"https://accounts.google.com/signin/v2/challenge/pwd":     gperr.ErrSignedOut,
		"https://accounts.google.com/CheckCookie?continue=x":      gperr.ErrSignedOut,
		"https://accounts.google.com/AccountChooser":              gperr.ErrSignedOut,
		"https://www.google.com/sorry/index?continue=x":           gperr.ErrBlocked,
	} {
		if err := childFrameStop(u); !errors.Is(err, want) {
			t.Errorf("%s: %v", u, err)
		}
	}
}

func TestMainFrameNavigationTripsAtOnce(t *testing.T) {
	f := newWatcher(func(context.Context) error { return nil })
	f.w.navigation(true, "https://accounts.google.com/v3/signin/accountchooser?x=1")
	if len(f.tripped) != 1 || !errors.Is(f.tripped[0], gperr.ErrSignedOut) || f.confirms != 0 {
		t.Fatalf("tripped=%v confirms=%d", f.tripped, f.confirms)
	}
	// through the event handler: the main frame is known by the tab's target id
	g := newWatcher(nil)
	g.w.handle(&page.EventFrameRequestedNavigation{FrameID: "main", URL: "https://accounts.google.com/v3/signin/accountchooser"})
	g.w.handle(&page.EventFrameRequestedNavigation{FrameID: "child", URL: "https://accounts.google.com/v3/signin/accountchooser"})
	if len(g.tripped) != 1 {
		t.Fatalf("only the main frame trips without confirmation: %v", g.tripped)
	}
	h := newWatcher(nil)
	h.w.handle(&page.EventFrameNavigated{Frame: &cdp.Frame{ID: "main", URL: "https://www.google.com/sorry/index"}})
	if len(h.tripped) != 1 || !errors.Is(h.tripped[0], gperr.ErrBlocked) {
		t.Fatalf("committed main-frame sorry page: %v", h.tripped)
	}
}

// An out-of-process iframe is the root of its own session: it can be reported
// without a parent. Only the tab's own frame id makes a frame the main one.
func TestParentlessIframeIsNotTheMainFrame(t *testing.T) {
	f := newWatcher(func(context.Context) error { return nil })
	for _, u := range []string{
		"https://accounts.google.com/RotateCookiesPage?origin=x",
		"https://accounts.google.com/v3/signin/identifier?continue=x",
	} {
		f.w.handle(&page.EventFrameNavigated{Frame: &cdp.Frame{ID: "oopif", URL: u}})
	}
	if len(f.tripped) != 0 || f.confirms != 1 {
		t.Fatalf("parentless iframe: tripped=%v confirms=%d (want no trip, one confirmation)", f.tripped, f.confirms)
	}
	f.w.handle(&page.EventFrameNavigated{Frame: &cdp.Frame{ID: "main", URL: "https://accounts.google.com/v3/signin/accountchooser"}})
	if len(f.tripped) != 1 || !errors.Is(f.tripped[0], gperr.ErrSignedOut) {
		t.Fatalf("main frame: tripped=%v", f.tripped)
	}
	// unknown target id: the first parentless frame is the main one
	u := newWatcher(nil)
	u.w.mainID = ""
	u.w.handle(&page.EventFrameNavigated{Frame: &cdp.Frame{ID: "top", URL: "https://photos.google.com/"}})
	if !u.w.isMain("top") || u.w.isMain("other") {
		t.Fatal("first parentless frame not taken as main when the target id is unknown")
	}
}

func TestNeedTotalRefusesAFileWithNoAnnouncedLength(t *testing.T) {
	f := newFake(t, Config{})
	ch := fetchReq(f, context.Background(), Request{URL: urlA, ExpectName: "a.jpg", NeedTotal: true})
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 1 })
	f.begin("g1", urlA, "a.jpg")
	f.write("g1", "four")
	f.progress("g1", browser.DownloadProgressStateCompleted, 4, 0)
	if out := <-ch; !errors.Is(out.err, ErrBadFile) {
		t.Fatalf("got %+v", out)
	}
	if len(f.tmpFiles()) != 0 {
		t.Errorf("file left behind: %v", f.tmpFiles())
	}
	ch = fetchReq(f, context.Background(), Request{URL: urlA, ExpectName: "a.jpg", NeedTotal: true})
	waitFor(t, "trigger", func() bool { return f.triggeredCount() == 2 })
	f.begin("g2", urlA, "a.jpg")
	f.complete("g2", "five!")
	if out := <-ch; out.err != nil || out.res.Bytes != 5 {
		t.Fatalf("%+v", out)
	}
}
