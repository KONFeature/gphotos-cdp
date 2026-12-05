package dlmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"github.com/spraot/gphotos-cdp/internal/gperr"
)

// NewChrome sets up Chrome for allowAndName downloads into cfg.Dir (with
// events), starts listening to the browser's download events and returns a
// Manager whose trigger clicks a synthetic <a href=URL download> in the
// already loaded photos.google.com tab of ctx (no navigation, no helper tab).
// cfg.Trigger and cfg.Cancel are filled in. The event listener stays attached
// to the browser after Close, but the Manager ignores events once closed.
func NewChrome(ctx context.Context, cfg Config) (*Manager, error) {
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	c := chromedp.FromContext(ctx)
	if c == nil || c.Browser == nil {
		return nil, fmt.Errorf("dlmgr: context has no chromedp browser")
	}
	// Use the Browser executor so the command does not carry a sessionId.
	browserCtx := cdp.WithExecutor(ctx, c.Browser)
	if err := browser.SetDownloadBehavior(browser.SetDownloadBehaviorBehaviorAllowAndName).
		WithDownloadPath(cfg.Dir).WithEventsEnabled(true).Do(browserCtx); err != nil {
		return nil, fmt.Errorf("set download behavior: %w", err)
	}
	cfg.Cancel = func(cctx context.Context, guid string) error {
		return browser.CancelDownload(guid).Do(cdp.WithExecutor(cctx, c.Browser))
	}
	if cfg.StartGate <= 0 {
		cfg.StartGate = time.Millisecond // each click has its own frame: starts need no serialising
	}
	cfg.Trigger = func(tctx context.Context, rawURL string) error { return clickAnchor(ctx, tctx, rawURL) }
	m := New(cfg)
	chromedp.ListenBrowser(ctx, m.HandleEvent)
	return m, nil
}

// clickAnchor runs the click in the page of pageCtx, bounded by tctx, inside a
// hidden iframe of its own: a second click in the same frame cancels a
// navigation that has not committed yet (the download is lost), and a start can
// take a second or more, so top-frame clicks had to be serialised (3x slower
// on 120 photos). The URL is JSON-encoded into the expression (and was
// validated by Fetch). The
// click is evaluated with a user gesture so Chrome does not throttle
// repeated script-started downloads. The page location is read back: a dead
// session shows up as a sign-in page.
func clickAnchor(pageCtx, tctx context.Context, rawURL string) error {
	u, err := json.Marshal(rawURL)
	if err != nil {
		return err
	}
	js := `(function(u){const f=document.createElement('iframe');f.style.display='none';` +
		`(document.body||document.documentElement).appendChild(f);const d=f.contentDocument;` +
		`const a=d.createElement('a');a.href=u;a.download='';a.rel='noopener';d.body.appendChild(a);a.click();` +
		`setTimeout(()=>f.remove(),120000);return location.href})(` + string(u) + `)`

	runCtx, cancel := context.WithCancel(pageCtx)
	defer cancel()
	stop := context.AfterFunc(tctx, cancel)
	defer stop()

	var location string
	err = chromedp.Run(runCtx, chromedp.Evaluate(js, &location, func(p *runtime.EvaluateParams) *runtime.EvaluateParams {
		return p.WithUserGesture(true)
	}))
	if err != nil {
		return err
	}
	return gperr.ClassifyLocation(location)
}
