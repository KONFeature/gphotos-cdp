// Package cdp implements gpweb.Transport with fetch() inside a signed-in photos.google.com
// page driven by chromedp. Only small JSON goes through it.
package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"github.com/spraot/gphotos-cdp/internal/gperr"
	"github.com/spraot/gphotos-cdp/internal/gpweb"
)

// PageFetch runs requests in the page behind Ctx (a chromedp context whose tab shows
// https://photos.google.com/...). Do not navigate that tab while a call is running.
type PageFetch struct {
	Ctx context.Context
}

const sessionJS = `(() => {
  const g = window.WIZ_global_data || {};
  return {path: g.eptZe || "", sid: g.FdrFJe || "", bl: g.cfb2h || "", at: g.SNlM0e || "",
          sp: location.pathname, hl: document.documentElement.lang || "", host: location.hostname};
})()`

type sessionResult struct {
	Path string `json:"path"`
	SID  string `json:"sid"`
	BL   string `json:"bl"`
	At   string `json:"at"`
	SP   string `json:"sp"`
	HL   string `json:"hl"`
	Host string `json:"host"`
}

// requestTimeout bounds one RPC request, as seen by the Go side; fetchJS aborts the
// request in the page slightly earlier.
const requestTimeout = 60 * time.Second

// merged returns a context that ends when either p.Ctx (the browser tab) or ctx ends,
// or after the timeout. chromedp commands run on it.
func (p *PageFetch) merged(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	run, cancel := context.WithTimeout(p.Ctx, timeout)
	stop := context.AfterFunc(ctx, cancel)
	return run, func() { stop(); cancel() }
}

// pageState returns the main frame URL and title.
func (p *PageFetch) pageState(ctx context.Context) (location, title string, err error) {
	run, cancel := p.merged(ctx, 15*time.Second)
	defer cancel()
	var st [2]string
	if err := chromedp.Run(run, chromedp.Evaluate(`[location.href, document.title]`, &st)); err != nil {
		return "", "", err
	}
	return st[0], st[1], nil
}

// stopError maps the shared classifier's verdict to gpweb's errors.
func stopError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, gperr.ErrBlocked):
		return &gpweb.ErrBlocked{Reason: err.Error()}
	default:
		return fmt.Errorf("%w: %v", gpweb.ErrSignedOut, err)
	}
}

// CheckPage implements gpweb.PageChecker: sign-in, captcha and "unusual traffic" pages
// are gpweb.ErrSignedOut / gpweb.ErrBlocked.
func (p *PageFetch) CheckPage(ctx context.Context) error {
	loc, title, err := p.pageState(ctx)
	if err != nil {
		return nil // an unreadable page is not evidence of a stop page
	}
	return stopError(gperr.ClassifyPage(loc, title))
}

// Session implements gpweb.Transport. It also applies the stop condition: a sign-in,
// account chooser, verification, captcha or "unusual traffic" page in the main frame.
func (p *PageFetch) Session(ctx context.Context) (gpweb.Session, error) {
	loc, title, err := p.pageState(ctx)
	if err != nil {
		return gpweb.Session{}, err
	}
	if err := stopError(gperr.ClassifyPage(loc, title)); err != nil {
		return gpweb.Session{}, err
	}
	run, cancel := p.merged(ctx, 15*time.Second)
	defer cancel()
	var r sessionResult
	if err := chromedp.Run(run, chromedp.Evaluate(sessionJS, &r)); err != nil {
		return gpweb.Session{}, err
	}
	if r.Path == "" || r.SID == "" || r.BL == "" || r.At == "" {
		return gpweb.Session{}, &gpweb.SchemaError{RPC: "WIZ_global_data", Path: "eptZe/FdrFJe/cfb2h/SNlM0e", Want: "non-empty strings (is the tab on photos.google.com?)"}
	}
	return gpweb.Session{PathPrefix: r.Path, SourcePath: r.SP, FSID: r.SID, BL: r.BL, At: r.At, HL: r.HL}, nil
}

// fetchJS aborts the request in the page after 55 s so a hung connection cannot linger.
const fetchJS = `(async (u, b) => {
  const ac = new AbortController();
  const t = setTimeout(() => ac.abort(), 55000);
  try {
    const r = await fetch(u, {method: "POST", credentials: "include", signal: ac.signal,
      headers: {"content-type": "application/x-www-form-urlencoded;charset=utf-8", "x-same-domain": "1"}, body: b});
    return {status: r.status, body: await r.text()};
  } finally { clearTimeout(t); }
})`

// Post implements gpweb.Transport. Before anything leaves the page, the request is
// checked against the allowlist and the tab is checked for a stop page.
func (p *PageFetch) Post(ctx context.Context, urlPath, body string) (int, string, error) {
	if err := gpweb.CheckRequest(urlPath, body); err != nil {
		return 0, "", err
	}
	loc, title, err := p.pageState(ctx)
	if err != nil {
		return 0, "", err
	}
	if err := stopError(gperr.ClassifyPage(loc, title)); err != nil {
		return 0, "", err
	}
	var res struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	run, cancel := p.merged(ctx, requestTimeout)
	defer cancel()
	js := fetchJS + "(" + jsString(urlPath) + "," + jsString(body) + ")"
	err = chromedp.Run(run, chromedp.Evaluate(js, &res, func(ep *runtime.EvaluateParams) *runtime.EvaluateParams {
		return ep.WithAwaitPromise(true)
	}))
	if err != nil && ctx.Err() != nil {
		return 0, "", ctx.Err()
	}
	return res.Status, res.Body, err
}

func jsString(s string) string {
	b, _ := json.Marshal(s) // JSON strings are valid JS string literals
	return string(b)
}
