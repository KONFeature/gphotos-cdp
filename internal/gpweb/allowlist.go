package gpweb

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"strings"
)

// RPC ids this package may send. Every id is read-only; unknown ids are refused at the
// call site (BuildRequest). Evidence for each id is in docs/protocol.md.
const (
	RPCTimeline   = "lcxiM"  // list items by capture time (UI: timeline load/scroll, photo view)
	RPCUploadList = "EzkLib" // list by upload date; only the fixed payload below
	RPCDetails    = "fDcn4b" // item details (UI: info panel / photo view)
	RPCItemInfo   = "VrseUb" // item info with download URLs (UI: photo view)
	RPCAlbums     = "Z5xsfc" // list albums (UI: Albums page)
	RPCAlbumItems = "snAcKc" // album items (UI: opening an album)
	RPCVideoURL   = "pLFTfd" // download URL of a video (UI: the Download button; approved by the supervisor)
)

var mediaKeyRE = regexp.MustCompile(`^[A-Za-z0-9_-]{8,200}$`)

// ErrNotAllowed is returned for an RPC id or payload outside the read-only allowlist.
type ErrNotAllowed struct {
	RPC    string
	Reason string
}

func (e *ErrNotAllowed) Error() string {
	return fmt.Sprintf("gpweb: rpc %q refused: %s", e.RPC, e.Reason)
}

// checkAllowed enforces the allowlist; payload restrictions exist where the id is only
// safe with one specific shape.
func checkAllowed(rpc string, data any) error {
	switch rpc {
	case RPCTimeline, RPCDetails, RPCAlbums:
		return nil
	case RPCAlbumItems:
		// [albumKey, pageId|null, null, null] (an album) or [albumKey, pageId|null, null,
		// shareKey, 1] (a shared album through its share link, as the page's /share/ view)
		var got []any
		if err := roundTrip(data, &got); err != nil || (len(got) != 4 && len(got) != 5) {
			return &ErrNotAllowed{rpc, "payload must be [albumKey,pageId|null,null,null] or [albumKey,pageId|null,null,shareKey,1]"}
		}
		if k, ok := got[0].(string); !ok || !mediaKeyRE.MatchString(k) {
			return &ErrNotAllowed{rpc, "payload[0] must be an album key"}
		}
		if _, ok := got[1].(string); got[1] != nil && !ok {
			return &ErrNotAllowed{rpc, "payload[1] must be a page id or null"}
		}
		if got[2] != nil {
			return &ErrNotAllowed{rpc, "payload[2] must be null"}
		}
		if len(got) == 4 {
			if got[3] != nil {
				return &ErrNotAllowed{rpc, "payload[3] must be null in the album shape"}
			}
			return nil
		}
		if k, ok := got[3].(string); !ok || !mediaKeyRE.MatchString(k) || !reflect.DeepEqual(got[4], 1.0) {
			return &ErrNotAllowed{rpc, "the share shape is [albumKey,pageId|null,null,shareKey,1]"}
		}
		return nil
	case RPCItemInfo:
		// exactly the shapes the page sends: [key,null,null,1] (library),
		// [key,albumKey,null,1,null,null,null,[1]] (inside an album) and
		// [key,null,shareKey|null,null,albumKey,null,null,[1]] (a shared album opened through
		// its share link, /share/<albumKey>/photo/<key>?key=<shareKey>, or an album the account
		// joined, /share/<albumKey>/photo/<key> with no key: the share key slot is null)
		var got []any
		if err := roundTrip(data, &got); err != nil || (len(got) != 4 && len(got) != 8) {
			return &ErrNotAllowed{rpc, "payload must be one of the three shapes the page sends"}
		}
		if k, ok := got[0].(string); !ok || !mediaKeyRE.MatchString(k) {
			return &ErrNotAllowed{rpc, "payload[0] must be a media key"}
		}
		isKey := func(v any) bool { k, ok := v.(string); return ok && mediaKeyRE.MatchString(k) }
		switch {
		case len(got) == 4:
			if got[1] != nil || got[2] != nil || !reflect.DeepEqual(got[3], 1.0) {
				return &ErrNotAllowed{rpc, "the library shape is [key,null,null,1]"}
			}
		case got[1] != nil: // inside an album
			if !isKey(got[1]) || got[2] != nil || !reflect.DeepEqual(got[3], 1.0) ||
				got[4] != nil || got[5] != nil || got[6] != nil || !reflect.DeepEqual(got[7], []any{1.0}) {
				return &ErrNotAllowed{rpc, "the album shape is [key,albumKey,null,1,null,null,null,[1]]"}
			}
		default: // shared or joined album, in the page's /share/ view
			if (got[2] != nil && !isKey(got[2])) || got[3] != nil || !isKey(got[4]) || got[5] != nil || got[6] != nil || !reflect.DeepEqual(got[7], []any{1.0}) {
				return &ErrNotAllowed{rpc, "the share shape is [key,null,shareKey|null,null,albumKey,null,null,[1]]"}
			}
		}
		return nil
	case RPCUploadList:
		// EzkLib also serves search and favourites views: only the upload-date listing is allowed.
		var got []any
		if err := roundTrip(data, &got); err != nil || len(got) != 3 {
			return &ErrNotAllowed{rpc, "payload must be [\"\", [[4,\"ra\",0,0]], pageId]"}
		}
		if !reflect.DeepEqual(got[0], "") || !reflect.DeepEqual(got[1], []any{[]any{4.0, "ra", 0.0, 0.0}}) {
			return &ErrNotAllowed{rpc, "payload must be [\"\", [[4,\"ra\",0,0]], pageId]"}
		}
		switch got[2].(type) {
		case nil, string:
			return nil
		}
		return &ErrNotAllowed{rpc, "pageId must be a string or null"}
	case RPCVideoURL:
		// exactly what the page sends on Download: [["<key>"]]
		var got [][]string
		if err := roundTrip(data, &got); err != nil || len(got) != 1 || len(got[0]) != 1 || !mediaKeyRE.MatchString(got[0][0]) {
			return &ErrNotAllowed{rpc, `payload must be [["<mediaKey>"]]`}
		}
		return nil
	}
	return &ErrNotAllowed{rpc, "not on the read-only allowlist"}
}

func roundTrip(in any, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

var batchexecutePathRE = regexp.MustCompile(`^/_/[A-Za-z0-9]+/data/batchexecute\?`)

// CheckRequest is the last gate before a request leaves the process: the path must be
// a same-origin batchexecute URL, and every call of the form body must be on the
// allowlist with an allowed payload, with rpcids matching the calls.
func CheckRequest(urlPath, body string) error {
	if !batchexecutePathRE.MatchString(urlPath) {
		return &ErrNotAllowed{"", "path must be /_/<App>/data/batchexecute?..."}
	}
	u, err := url.Parse(urlPath)
	if err != nil || u.Host != "" || u.Scheme != "" {
		return &ErrNotAllowed{"", "request must stay same-origin"}
	}
	form, err := url.ParseQuery(strings.TrimSuffix(body, "&"))
	if err != nil {
		return &ErrNotAllowed{"", "unreadable form body"}
	}
	var freq [][][]any
	if err := json.Unmarshal([]byte(form.Get("f.req")), &freq); err != nil || len(freq) != 1 || len(freq[0]) == 0 {
		return &ErrNotAllowed{"", "f.req must be [[call,...]]"}
	}
	want := map[string]bool{}
	for _, c := range freq[0] {
		if len(c) < 2 {
			return &ErrNotAllowed{"", "malformed call"}
		}
		rpc, _ := c[0].(string)
		raw, _ := c[1].(string)
		var data any
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			return &ErrNotAllowed{rpc, "payload is not JSON"}
		}
		if err := checkAllowed(rpc, data); err != nil {
			return err
		}
		want[rpc] = true
	}
	got := map[string]bool{}
	for _, id := range strings.Split(u.Query().Get("rpcids"), ",") {
		got[id] = true
	}
	if !reflect.DeepEqual(want, got) {
		return &ErrNotAllowed{"", "rpcids do not match the calls"}
	}
	return nil
}
