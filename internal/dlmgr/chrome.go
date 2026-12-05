package dlmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"

	"github.com/spraot/gphotos-cdp/internal/gperr"
)

// TriggerMode selects how a helper tab makes Chrome download a URL.
type TriggerMode string

const (
	// TriggerNavigate navigates the helper tab to the URL. The response is an
	// attachment, so Chrome turns the navigation into a download.
	TriggerNavigate TriggerMode = "navigate"
	// TriggerAnchor clicks a synthetic <a download> in the helper tab.
	TriggerAnchor TriggerMode = "anchor"
)

// NewChrome sets up Chrome for allowAndName downloads into cfg.Dir (with
// events), starts listening to the browser's download events and returns a
// Manager whose trigger drives one helper tab per slot, created from ctx.
// cfg.Trigger and cfg.Cancel are filled in. Close the Manager to detach it.
func NewChrome(ctx context.Context, cfg Config, mode TriggerMode) (*Manager, error) {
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
	tabs := &helperTabs{parent: ctx, mode: mode}
	cfg.Trigger = tabs.trigger
	cfg.OnClose = tabs.close
	m := New(cfg)
	chromedp.ListenBrowser(ctx, m.HandleEvent)
	return m, nil
}

// helperTabs lazily creates one tab per slot.
type helperTabs struct {
	parent context.Context
	mode   TriggerMode

	mu      sync.Mutex
	tabs    map[int]context.Context
	cancels []context.CancelFunc
}

func (h *helperTabs) tab(slot int) context.Context {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.tabs[slot]; ok {
		return t
	}
	if h.tabs == nil {
		h.tabs = map[int]context.Context{}
	}
	tctx, cancel := chromedp.NewContext(h.parent)
	h.tabs[slot] = tctx
	h.cancels = append(h.cancels, cancel)
	return tctx
}

func (h *helperTabs) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.cancels {
		c()
	}
	h.cancels, h.tabs = nil, nil
}

func (h *helperTabs) trigger(ctx context.Context, slot int, rawURL string) error {
	tab := h.tab(slot)
	// Tie the action to the caller's deadline as well as the tab's lifetime.
	rctx, cancel := context.WithCancel(tab)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()

	var location string
	err := chromedp.Run(rctx,
		chromedp.ActionFunc(func(ctx context.Context) error {
			switch h.mode {
			case TriggerAnchor:
				u, _ := json.Marshal(rawURL)
				js := `(()=>{const a=document.createElement('a');a.href=` + string(u) +
					`;a.download='';(document.body||document.documentElement).appendChild(a);a.click();a.remove();})()`
				return chromedp.Evaluate(js, nil).Do(ctx)
			default:
				_, _, errText, _, err := page.Navigate(rawURL).Do(ctx)
				if err != nil {
					return err
				}
				// A navigation that became a download reports ERR_ABORTED.
				if errText != "" && !strings.Contains(errText, "ERR_ABORTED") {
					return fmt.Errorf("navigate: %s", errText)
				}
				return nil
			}
		}),
		chromedp.Location(&location),
	)
	if err != nil {
		return err
	}
	// A dead session lands the helper tab on a sign-in page.
	return gperr.ClassifyLocation(location)
}
