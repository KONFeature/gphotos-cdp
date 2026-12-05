package gpweb

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
)

// RPC ids this package may send. Every id is read-only; unknown ids are refused at the
// call site (BuildRequest). Evidence for each id is in docs/protocol.md.
const (
	RPCTimeline   = "lcxiM"  // list items by capture time (UI: timeline load/scroll, photo view)
	RPCUploadList = "EzkLib" // list by upload date; only the fixed payload below
	RPCBulkInfo   = "EWgK9e" // bulk file name/size per public clients; payload shape not found, unused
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
	case RPCTimeline, RPCBulkInfo, RPCDetails, RPCAlbums, RPCAlbumItems:
		return nil
	case RPCItemInfo:
		// the two shapes the page sends: [key,null,null,1] (library) and
		// [key,albumKey,null,1,null,null,null,[1]] (inside an album)
		var got []any
		if err := roundTrip(data, &got); err != nil || (len(got) != 4 && len(got) != 8) {
			return &ErrNotAllowed{rpc, "payload must be [key,null|albumKey,null,1(,null,null,null,[1])]"}
		}
		if k, ok := got[0].(string); !ok || !mediaKeyRE.MatchString(k) {
			return &ErrNotAllowed{rpc, "payload[0] must be a media key"}
		}
		if a, ok := got[1].(string); got[1] != nil && (!ok || !mediaKeyRE.MatchString(a)) {
			return &ErrNotAllowed{rpc, "payload[1] must be null or an album key"}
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
