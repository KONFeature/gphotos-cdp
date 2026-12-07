# Google Photos web protocol notes

How the "api" engine reads a library through the web app's own internal RPCs, and downloads originals by URL
through Chrome's download manager. Everything here was observed on a signed-in photos.google.com page in
December 2026 and is **not a public API**: ids and index paths can change without notice (see "Schema
drift"). No personal data appears in this document; keys, tokens and URLs are placeholders.

The implementation is `internal/gpweb` (core, no browser dependency) and `internal/gpweb/cdp` (transport:
`fetch()` inside the page).

## Ground rules

- Google is only contacted by the signed-in Chromium, from a tab showing `https://photos.google.com/...`.
  RPCs are `fetch()` calls made inside that page (same origin, cookies included by the browser). Media bytes
  never go through CDP: they go through Chrome's download manager.
- Read-only. Every RPC id has to be on the allowlist below; `BuildRequest` refuses everything else, and a
  few ids are accepted only with one exact payload shape.
- Pace: at most about 2 requests/s (`Client.MinInterval`, 500 ms, global), at most 8 parallel downloads.
  HTTP 401/403/429 from the endpoint is `ErrBlocked`: stop the run at once, never retry, no backoff (a 429 is
  not waited out). A captcha, `www.google.com/sorry/` or "unusual traffic" page is `ErrBlocked` too. The main
  frame on accounts.google.com (sign-in, account chooser, challenge, verification) is `ErrSignedOut`: report
  "login failed". One classifier (`gperr.ClassifyPage`) is used by the transport (before every request), the
  download clicks, the session checks and the frame navigation watcher. A response that is not a
  batchexecute answer is first checked against the page, and is a schema error only when the page is fine.
  After an HTTP 400 (or an unreadable answer) the session values are read once more; a second failure stops the run for the listing and albums, and fails only the items for
  details, download targets and video URLs (the failure streak caps end the run if all are refused).
  The page title only counts on accounts.google.* and google.*/sorry/ pages (on photos.google.com it is a
  photo or album name). Frame navigations: the main frame going to a stop target trips at once; a child frame
  only when its path is a real sign-in, challenge or block page (ServiceLogin without `passive=true`,
  `/signin`, accountchooser, signinchooser, `/challenge`, `/CheckCookie`, `google.*/sorry/`) and then only
  if a re-check of the main tab or a session read confirms it. The hidden accounts.google.com frames of normal
  use (RotateCookiesPage, ListAccounts, o/oauth2/iframe, bscframe) are ignored and logged at debug level (path only).
- The transport refuses anything that is not a same-origin `/_/<App>/data/batchexecute?` POST whose calls are
  all on the allowlist with an allowed payload (`gpweb.CheckRequest`), and bounds each request to 60 s.
  A passive `accounts.google.com/ServiceLogin?passive=true&continue=.../generate_204` sub-request on every
  page load is a normal cookie refresh and is not a stop condition.

## Request envelope

```
POST https://photos.google.com{PATH}data/batchexecute
     ?rpcids=<id>[,<id>...]&source-path=<location.pathname>&f.sid=<F>&bl=<B>&hl=<lang>
     &soc-app=165&soc-platform=1&soc-device=1&_reqid=<n>&rt=c
content-type: application/x-www-form-urlencoded;charset=utf-8
x-same-domain: 1

f.req=<urlencoded JSON>&at=<urlencoded AT>&
```

- `f.req` = `[[ [rpcid, "<JSON string of the payload>", null, "<call id>"], ... ]]`. The call id is
  `"generic"` for a single call, or any string (`"1"`, `"2"`, ...) when several calls share a request; each
  result echoes it. `rpcids` lists the distinct ids of the request.
- Several calls of the **same** rpc id can be sent in one request (verified for `VrseUb` and `fDcn4b` with
  up to 500 calls; 50 per request is the sweet spot: about 1 s).
- Values come from `window.WIZ_global_data` of the page, read live (do not cache across page loads):

  | Parameter | WIZ key |
  |---|---|
  | `{PATH}` | `eptZe`, `"/_/PhotosUi/"` (note `Im6cmf` is the same without the trailing slash) |
  | `f.sid` | `FdrFJe` |
  | `bl` | `cfb2h` (shape `boq_photosuiserver_<date>.<n>_p<n>`) |
  | `at` | `SNlM0e` (XSRF token, tied to the session) |
  | `hl` | `document.documentElement.lang` |
  | `_reqid` | any increasing number |

## Response parsing

The body is `)]}'`, then chunks of a length line and a JSON line. Keep only lines containing `wrb.fr`:

```
[["wrb.fr","<rpcid>","<payload as JSON string>",null,null,<error>|null,"<call id>"],["di",..],["af.httprm",..]]
```

`payload` is itself JSON text; it is `null` and `<error>` is e.g. `[3]` when the call failed (bad payload
shape gave `[3]` or `[5]` in practice). Parsers fail closed: a missing or mistyped index is a
`SchemaError` naming the index path.

## RPC allowlist and evidence

All ids are called from the same page the user would use; "page" means the web app issued the call itself
during the named read-only UI action.

| id | Purpose | Payload | Evidence it is read-only |
|---|---|---|---|
| `lcxiM` | List items by capture time, newest first | `[pageId\|null, cursorMs\|null, 500, null, 1, 1]` | The page sends it when a photo is opened (`[null,<ms>,50,null,1,1,<ms>,null,null,1]`); public clients name it the library listing |
| `fDcn4b` | Item details (file name, size, camera, caption) | `[key]` | Page sends it on photo open / info panel |
| `VrseUb` | Item info: download URLs, edit state, archived | exactly `[key, null, null, 1]`, or inside an album `[key, albumKey, null, 1, null, null, null, [1]]`, or for a shared album opened through its link `[key, null, shareKey, null, albumKey, null, null, [1]]` | Page sends it on photo open (the shape depends on the view: `/photo/`, `/album/<key>/photo/` or `/share/<albumKey>/photo/<key>?key=<shareKey>`) |
| `Z5xsfc` | List albums (own and shared by link) | `[pageId\|null,null,null,null,1,null,null,100,[2],5]` | Page sends it on the Albums page |
| `snAcKc` | Album items, paged | exactly `[albumKey, pageId\|null, null, null]`, or, only when that is refused and the album list gives the album a share key, `[albumKey, pageId\|null, null, shareKey, 1]` | Page sends it when an album is opened (its `/share/` view adds the share key and a trailing number; the page's `[albumKey,null,null,null,0]` for joined albums is not on the allowlist: the 4-slot shape lists them) |
| `pLFTfd` | Download URL of a video | exactly `[["<key>"]]` | The page sends it on every video Download click (the stock engine already causes it); returns only a URL |
| `EzkLib` | List by upload date | exactly `["", [[4,"ra",0,0]], pageId\|null]` | Public clients name it a list; the same id also serves search/favourites, so only this payload is accepted |
| `EWgK9e` | Bulk file name/size per public clients | unknown shape | Not on the allowlist: every payload tried returned an error, `fDcn4b` replaces it |

Never call: trash and locked-folder lists (`zy0IHe`, `nMFwOc`), the prepared-archive flow (`yCLA7`, `dnv2s`,
which creates server-side state), and any id used by the web app or public clients for trash, restore,
archive, favourite, album add/remove/create, share or edit. Other ids seen during page loads (`l5andd`,
`rJ0tlb`, `ZSBAec`, `fYs1bd`, ...) were only observed, never replayed.

## Listing

`lcxiM` page: payload `[pageId, cursorMs, pageSize, null, 1, 1]`. First page: both `null`. Response
`[0]` rows, `[1]` next page id (absent at the end), `[2]` timestamp of the last row (string of ms).
Next page: `[resp[1], Number(resp[2]), pageSize, null, 1, 1]` (the last timestamp itself: items sharing that millisecond come again and are dropped by key; minus one would lose them). Rows are in descending capture time.
A page of 500 rows is about 300 KB and takes about 1 s. The server walks by cursor only; date bounds
(`-from`) are applied client-side on the row timestamp, and the walk stops when a page ends before the
bound. The library id of a row (`[0]`) **equals the id in `/photo/<id>`** (the first grid items equal the
first rows). Incremental sync: walk from the top until the newest already-known capture time is reached
(the listing is by capture time, so an item uploaded late with an old capture time is only seen by a full
walk or an upload-date walk).

Row layout (`[0]` of the payload; the last element is an object keyed by field number):

| Path | Field |
|---|---|
| `[0]` | media key (string) |
| `[1][0]` | base URL of the thumbnail (`https://photos.fife.usercontent.google.com/pw/<token>`) |
| `[1][1]`, `[1][2]` | width, height |
| `[2]` | capture instant, ms since epoch (UTC) |
| `[3]` | dedup key (stable across library and album contexts) |
| `[4]` | time zone offset, ms (wall clock = `[2] + [4]`) |
| `[5]` | upload time, ms |
| `[7]` | list of capability flags (not interpreted) |
| `{15}` | number (not interpreted) |
| `{76647426}` | present on **videos**; `[0]` = duration in ms |
| `{163238866}` | `[0]` = favourite |
| `{129168200}` | geo: `[1][0]` = `[lat, lng]` scaled by 1e7 (inferred from digit counts, not compared with the UI) |
| `{83148624}` | seen on Google-made creations (collage, pop-out); not interpreted |

The mtime of the stock mirror is the capture instant `[2]` with the seconds zeroed; the api engine sets the instant, seconds kept.
The listing has **no file name, no size and no edited flag**: those need `fDcn4b` / `VrseUb`.

## Details and item info

`fDcn4b` `[key]` -> `[0]`: `[0]` key, `[1]` caption, `[2]` file name **of the original**, `[3]` capture ms,
`[4]` tz offset ms, `[5]` size in bytes **of the original**, `[6]`/`[7]` width/height, `[11]` dedup key,
`[23]` camera `[make, model, ...]` (null for videos and items without EXIF). GPS fields were not present in
the sample, so the details parser does not read them; the listing row carries geo.

`VrseUb` `[key,null,null,1]` -> `[0]` item (same layout as a row, extension object at `[15]`, archived at
`[13]`), `[1]` download URL (`<base>=s0-d-I`), `[7]` original URL (`https://lh3.google.com/pwu/<token>`),
`[12]` thumbnail. For videos `[1]`/`[7]` are absent: use `pLFTfd`.

**Edited vs plain**: `VrseUb[0][1][4]` is a non-null array (two integers) for edited items and null for
plain ones (6 of 6 edited and 10 of 10 plain items of the sample agreed; no list-row field differs).
`fDcn4b[0][5]` and the file name describe the original.

## Download URL forms

All are fetched by Chrome's download manager (`Browser.setDownloadBehavior` allowAndName with events on,
GUID events as in the stock tool). Starting a download needs no navigation: from the already loaded
photos.google.com tab, create an `<a href="URL" download>` and click it (`Runtime.evaluate`). Responses are
`content-disposition: attachment` with an exact `content-length`.

| Item | URL | Notes |
|---|---|---|
| Photo, not edited | `<base>=s0-d-I?authuser=0` (the page's own request) or `VrseUb[1]` | bytes identical to the stock mirror |
| Photo, edited: edited version | same URL | `<name>.<ext>` |
| Photo, edited: original | `VrseUb[7]` = `lh3.google.com/pwu/<token>` | 302 to `lh3.googleusercontent.com/rd-pwu/<other token>=s0-d-U-I?authuser=0`; the token changes in the redirect, so match download events to requests by that pattern; store as `<name>_original.<ext>` |
| Video | `pLFTfd` `[["<key>"]]` -> `["https://video-downloads.googleusercontent.com/ADGPM2<long token>"]`, then append `?authuser=0` | identical to the stock mirror; the URL still worked after 8 minutes, fetch it right before the download anyway |
| Motion photo | not covered | none found in the first 2000 listed items; the stock tool unzips them |

Caveats found the hard way:
- A second anchor click in the same frame cancels a navigation that has not committed yet: downloads of
  small files (photos) started concurrently were aborted ("no download started"). Serialise the start
  (click until the begin event, about 0.2 s) and let the transfers run in parallel.
- Chrome writes to `<download dir>/<guid>`; rename into place (same file system, atomic) and set the mtime.

## Albums

`Z5xsfc` `[pageId|null,null,null,null,1,null,null,100,[2],5]` -> `[0]` rows, `[1]` next page id. The server
returned 78 rows on a page asked to hold 100, then 8 on the next: always follow `[1]`. Row: `[0]` album key,
`[1][0]` cover, and the last element is an object with key `72930366`: `[1]` title, `[2]` times
(`[0]` created, `[9]` modified, ms), `[3]` item count, `[4]` true when shared, `[5]` auth key. Own and
shared-by-link albums are in the same list; albums shared *with* the account (partner sharing) were not
looked at (that id is not allowlisted).

`snAcKc` `[albumKey, pageId|null, null, null]` -> `[1]` rows (list-row layout), `[2]` next page id (absent
on the last page), `[3]` header (`[1]` title, `[2]` times, `[5]` owner, `[9]` members). Pages held 256-300
rows; walked albums of 1419, 679 and 570 items matched their count field. **Album row keys are
album-scoped and do not equal library keys**: join on the dedup key `[3]`.

## Schema drift

Indexes are positional and undocumented. The package fails closed: any parser miss is a `SchemaError{RPC,
Path, Want}`; an unexpected video flag between list and `VrseUb` is refused; keys returned by batched calls
must match the keys asked. An engine should treat `SchemaError` as "fall back to the DOM engine", count
them, and keep a canary (first listing page and one `VrseUb`/`fDcn4b` parse) at start of every run.

## Known limits

- EWgK9e is unusable; file names come from `fDcn4b` (about 20 ms per item batched).
- No server-side "changes since" call was found; incremental listing is a cursor walk with a stop bound.
- Partner-shared albums, archived-only and trashed listings are not covered.
- Geo scaling and details GPS paths are unverified against the UI.

## Photos of shared albums that are not in the library

Observed in December 2026 on a shared album opened through the page's own UI path (album tile, then photo):

- The page's URL is `/share/<albumKey>/photo/<key>?key=<shareKey>` (`/album/<albumKey>` is a 404 for these). On open it sends
  `fDcn4b`, `snAcKc` `[albumKey, null, null, shareKey, N]`, `VMNXxc` `[[key],[albumKey],shareKey]` and
  `VrseUb` `[key, null, shareKey, null, albumKey, null, null, [1]]`. The library and album shapes of `VrseUb` are
  refused for these keys (code 5).
- Download (Shift+D, or the menu item): no further RPC; the page downloads `VrseUb[1]` plus `?authuser=0`.
  A plain photo: `lh3.googleusercontent.com/pw/<token>=s0-d-ip`, announced with the original name. A motion photo:
  `video-downloads.googleusercontent.com/<token>`, announced as `Photos.zip` with a still (.jpg) and a video
  (.mov), the zip entries dated at the capture instant.
- The share key is `Z5xsfc` album row `[11]{72930366}[5]` (`gpweb.Album.AuthKey`).

## HEIC photos and live photos of the library (Shift+D, observed December 2026)

- A Samsung HEIC (`20240101_120000.heic` in `fDcn4b`): the page's Download announces `20240101_120000.jpg` (a JPEG, smaller than the
  HEIC) from `photos.fife.usercontent.google.com/pw/<token>=s0-d-I?authuser=0`. The mirror of the stock tool holds no `.heic` either.
  The engine's `VrseUb[1]` download announces the same name, so nothing better is served: the name is checked by stem only.
- An iPhone live photo (`IMG_0001.HEIC`): `video-downloads.googleusercontent.com/<token>?authuser=0`, announced `Photos.zip`, holding
  `IMG_0001.jpg` and `IMG_0001.mov`.
- A Samsung motion photo (`20240101_120000.jpg`): its `VrseUb[1]` is also a `video-downloads.googleusercontent.com` URL, but
  the download announces the photo's own name and is the jpeg alone (the video is embedded in it). Seen in the nightly sync.
- No rpc besides the usual `VrseUb` (`[key,null,null,1,null,null,null,[1]]`) is sent around the download.

### Albums the account joined (no share key)

Observed December 2026 on `/share/<albumKey>` (no `?key=`) of an album whose `Z5xsfc` row has no `[11]{72930366}[5]`:
the page lists the album with `snAcKc` `[albumKey,null,null,null,0]`, and on opening a photo (`/share/<albumKey>/photo/<key>`) sends
`VMNXxc` `[[key],[albumKey]]` and `VrseUb` `[key,null,null,null,albumKey,null,null,[1]]`: the share-link shape with a **null** share key slot.
The answer has the share layout (`[0][0]` key, `[1]` download URL); Shift+D downloads it from `photos.fife.usercontent.google.com/pw/<token>=s0-d-I?authuser=0`
(the name of the photo, a jpeg). No share key exists anywhere in the page's requests.
The served file was 257 bytes smaller than the `fDcn4b` size, so the engine does not check the size of album-only
photos; it requires the server to announce the file's length instead, which Chrome checks the bytes received against.
