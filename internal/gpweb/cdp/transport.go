// Package cdp implements gpweb.Transport with fetch() inside a signed-in photos.google.com
// page driven by chromedp. Only small JSON goes through it.
package cdp

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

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

// Session implements gpweb.Transport. It also applies the stop condition: the MAIN frame on
// accounts.google.com (sign-in, account chooser, verification) is gpweb.ErrSignedOut.
func (p *PageFetch) Session(ctx context.Context) (gpweb.Session, error) {
	var loc, title string
	if err := chromedp.Run(p.Ctx, chromedp.Location(&loc), chromedp.Title(&title)); err != nil {
		return gpweb.Session{}, err
	}
	if signedOutPage(loc, title) {
		return gpweb.Session{}, gpweb.ErrSignedOut
	}
	var r sessionResult
	if err := chromedp.Run(p.Ctx, chromedp.Evaluate(sessionJS, &r)); err != nil {
		return gpweb.Session{}, err
	}
	if r.Path == "" || r.SID == "" || r.BL == "" || r.At == "" {
		return gpweb.Session{}, &gpweb.SchemaError{RPC: "WIZ_global_data", Path: "eptZe/FdrFJe/cfb2h/SNlM0e", Want: "non-empty strings (is the tab on photos.google.com?)"}
	}
	return gpweb.Session{PathPrefix: r.Path, SourcePath: r.SP, FSID: r.SID, BL: r.BL, At: r.At, HL: r.HL}, nil
}

func signedOutPage(loc, title string) bool {
	l := strings.ToLower(loc)
	return strings.Contains(l, "accounts.google.com") || strings.Contains(l, "/signin") ||
		strings.Contains(l, "/sorry/") || strings.Contains(strings.ToLower(title), "verify it")
}

const fetchJS = `(async (u, b) => {
  const r = await fetch(u, {method: "POST", credentials: "include",
    headers: {"content-type": "application/x-www-form-urlencoded;charset=utf-8", "x-same-domain": "1"}, body: b});
  return {status: r.status, body: await r.text()};
})`

// Post implements gpweb.Transport.
func (p *PageFetch) Post(ctx context.Context, urlPath, body string) (int, string, error) {
	var res struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	js := fetchJS + "(" + jsString(urlPath) + "," + jsString(body) + ")"
	err := chromedp.Run(p.Ctx, chromedp.Evaluate(js, &res, func(ep *runtime.EvaluateParams) *runtime.EvaluateParams {
		return ep.WithAwaitPromise(true)
	}))
	return res.Status, res.Body, err
}

func jsString(s string) string {
	b, _ := json.Marshal(s) // JSON strings are valid JS string literals
	return string(b)
}
