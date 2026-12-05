// Package gpweb talks to the internal batchexecute RPCs of the Google Photos web
// app (photos.google.com). The core has no browser dependency: requests go through a
// Transport, implemented by an in-page fetch() in package gpweb/cdp. See docs/protocol.md.
package gpweb

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Session holds the page-bound values every request needs. They come from the page's
// WIZ_global_data and must be read live (f.sid changes per page load, at is tied to
// the signed-in session).
type Session struct {
	PathPrefix string // WIZ eptZe, e.g. "/_/PhotosUi/"
	SourcePath string // location.pathname of the page making the call
	FSID       string // WIZ FdrFJe -> f.sid
	BL         string // WIZ cfb2h -> bl
	At         string // WIZ SNlM0e -> at
	HL         string // page language
}

// Call is one RPC inside a batchexecute request.
type Call struct {
	RPC  string
	Data any    // marshalled to the JSON string the RPC expects
	ID   string // call id echoed back in the response; "generic" when alone
}

// Result is one wrb.fr entry of a response.
type Result struct {
	RPC     string
	ID      string
	ErrCode []int           // env[5], e.g. [3]; empty on success
	Payload json.RawMessage // decoded inner JSON, nil when the call failed
}

// BuildRequest returns the relative URL and the form body of a batchexecute POST.
func BuildRequest(s Session, calls []Call, reqID int) (urlPath, body string, err error) {
	if len(calls) == 0 {
		return "", "", errors.New("gpweb: no calls")
	}
	var ids []string
	seen := map[string]bool{}
	env := make([][]any, 0, len(calls))
	for _, c := range calls {
		if err := checkAllowed(c.RPC, c.Data); err != nil {
			return "", "", err
		}
		data, err := json.Marshal(c.Data)
		if err != nil {
			return "", "", err
		}
		id := c.ID
		if id == "" {
			id = "generic"
		}
		env = append(env, []any{c.RPC, string(data), nil, id})
		if !seen[c.RPC] {
			seen[c.RPC] = true
			ids = append(ids, c.RPC)
		}
	}
	freq, err := json.Marshal([][][]any{env})
	if err != nil {
		return "", "", err
	}
	q := url.Values{}
	q.Set("rpcids", strings.Join(ids, ","))
	q.Set("source-path", s.SourcePath)
	q.Set("f.sid", s.FSID)
	q.Set("bl", s.BL)
	if s.HL != "" {
		q.Set("hl", s.HL)
	}
	q.Set("soc-app", "165")
	q.Set("soc-platform", "1")
	q.Set("soc-device", "1")
	q.Set("_reqid", strconv.Itoa(reqID))
	q.Set("rt", "c")
	urlPath = s.PathPrefix + "data/batchexecute?" + q.Encode()
	form := url.Values{}
	form.Set("f.req", string(freq))
	form.Set("at", s.At)
	body = form.Encode() + "&"
	if err := CheckRequest(urlPath, body); err != nil {
		return "", "", err
	}
	return urlPath, body, nil
}

// ParseResponse extracts the wrb.fr entries of a batchexecute response. Like the public
// clients, it keeps only the lines containing wrb.fr and ignores the )]}' prefix and the
// byte-count lines.
func ParseResponse(body string) ([]Result, error) {
	var out []Result
	for _, line := range strings.Split(body, "\n") {
		if !strings.Contains(line, "wrb.fr") {
			continue
		}
		var entries [][]json.RawMessage
		if err := json.Unmarshal([]byte(line), &entries); err != nil {
			return nil, &SchemaError{RPC: "envelope", Path: "line", Want: "array of arrays: " + err.Error()}
		}
		for _, e := range entries {
			if len(e) < 3 {
				continue
			}
			var tag string
			if json.Unmarshal(e[0], &tag) != nil || tag != "wrb.fr" {
				continue
			}
			r := Result{}
			_ = json.Unmarshal(e[1], &r.RPC)
			if len(e) > 6 {
				_ = json.Unmarshal(e[6], &r.ID)
			}
			if len(e) > 5 && string(e[5]) != "null" {
				var codes []int
				if json.Unmarshal(e[5], &codes) == nil {
					r.ErrCode = codes
				} else {
					// error details can be nested arrays: keep the first number
					var nested []any
					if json.Unmarshal(e[5], &nested) == nil && len(nested) > 0 {
						if f, ok := nested[0].(float64); ok {
							r.ErrCode = []int{int(f)}
						}
					}
				}
			}
			var inner *string
			if err := json.Unmarshal(e[2], &inner); err != nil {
				return nil, &SchemaError{RPC: r.RPC, Path: "[2]", Want: "string or null"}
			}
			if inner != nil && *inner != "" {
				r.Payload = json.RawMessage(*inner)
			}
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil, &SchemaError{RPC: "envelope", Path: "", Want: "at least one wrb.fr entry"}
	}
	return out, nil
}

// SchemaError reports a response that does not have the expected shape: the schema drifted
// (or the call was rejected). Parsers fail closed with the index path that broke.
type SchemaError struct {
	RPC  string
	Path string
	Want string
}

func (e *SchemaError) Error() string {
	return fmt.Sprintf("gpweb: %s response schema drift at %s: want %s", e.RPC, e.Path, e.Want)
}
